package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// P4-d3: a draft's server copy. Swift's syncDraftToServer APPENDs the rendered draft to the account's Drafts
// folder with \Draft and records the UID and folder in the draft (recordServerDraft: serverDraftUID and
// serverDraftMailboxID in drafts.payload_json, not part of the content hash). The core does the same, and also
// keeps the copy's UIDVALIDITY (core_server_drafts), so the copy it replaces on a resave, and the copy of a draft
// that is sent (SendDraft deletes the draft) or discarded (DeleteDraft), is erased from the server by a
// serverDraftErase mutation: exactly that UID under that UIDVALIDITY, never another message after the folder was
// rebuilt. (Swift left every earlier copy on the server; the Node replaces its draft copy the same way.)

// ServerDraft is a draft's server copy.
type ServerDraft struct {
	DraftID     string `json:"draftID"`
	AccountID   string `json:"accountID"`
	MailboxPath string `json:"mailboxPath"`
	UIDValidity int64  `json:"uidValidity"`
	UID         int64  `json:"uid"`
}

func serverDraftRow(ctx context.Context, tx sqlTx, draftID string) (ServerDraft, bool, error) {
	sd := ServerDraft{DraftID: draftID}
	err := tx.QueryRowContext(ctx, `SELECT account_id, mailbox_path, uid_validity, uid FROM core_server_drafts WHERE draft_id = ?`, draftID).
		Scan(&sd.AccountID, &sd.MailboxPath, &sd.UIDValidity, &sd.UID)
	if errors.Is(err, sql.ErrNoRows) {
		return ServerDraft{}, false, nil
	}
	return sd, err == nil, err
}

// ServerDraftOf reads a draft's recorded server copy (tests and diagnostics).
func (d *DB) ServerDraftOf(ctx context.Context, draftID string) (ServerDraft, bool, error) {
	return serverDraftRow(ctx, d.db, draftID)
}

func enqueueServerDraftErase(ctx context.Context, tx sqlTx, sd ServerDraft) error {
	payload, err := json.Marshal(sd)
	if err != nil {
		return err
	}
	key := fmt.Sprintf("server-draft-erase:%s:%s:%d:%d", sd.AccountID, sd.MailboxPath, sd.UIDValidity, sd.UID)
	_, _, err = enqueueMutation(ctx, tx, Mutation{Kind: MutationServerDraftErase, AccountID: sd.AccountID, IdempotencyKey: key,
		PayloadJSON: string(payload), MaxAttempts: 5}, false)
	return err
}

// takeServerDraft forgets a deleted draft's server copy and queues its erase.
func takeServerDraft(ctx context.Context, tx sqlTx, draftID string) error {
	sd, found, err := serverDraftRow(ctx, tx, draftID)
	if err != nil || !found {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM core_server_drafts WHERE draft_id = ?`, draftID); err != nil {
		return err
	}
	return enqueueServerDraftErase(ctx, tx, sd)
}

// ServerDraftAppend is a copy SyncDraftToServer appended: uid 0 when the server didn't say (no APPENDUID).
type ServerDraftAppend struct {
	DraftID     string
	AccountID   string
	MailboxPath string
	UIDValidity uint32
	UID         int64
	// Revision is the copy's X-Plainpost-Draft-Revision: the draft's base from now on (draft_revisions.go), and the
	// recorded copy's revision.
	Revision int64
	// Replaces is the UID (in MailboxPath under UIDValidity) of the copy the append supersedes when that isn't the
	// recorded one (draft-sync-v1's replaces: the base's copy another writer left): queued for erasing too. 0: none.
	Replaces int64
	// Fence, when set, is the source the append was decided under (P6-e): checked in the recording transaction,
	// ErrSourceChanged and nothing recorded otherwise.
	Fence *SourceFence
}

// RecordServerDraft is recordServerDraft: the draft's payload gets serverDraftUID (left out when unknown) and
// serverDraftMailboxID, its other members as stored, and its base revision becomes the copy's; the copy it replaces
// is queued for erasing. A draft deleted
// while its copy was appended is ErrDraftNotFound, and the new copy is queued for erasing instead. It returns the
// draft's content hash and the change seq.
func (d *DB) RecordServerDraft(ctx context.Context, appended ServerDraftAppend) (string, int64, error) {
	if appended.Revision < 0 {
		return "", 0, Refused("Invalid draft revision.")
	}
	var hash string
	var seq int64
	gone := false
	next := ServerDraft{DraftID: appended.DraftID, AccountID: appended.AccountID, MailboxPath: appended.MailboxPath,
		UIDValidity: int64(appended.UIDValidity), UID: appended.UID}
	known := appended.UID > 0 && appended.UIDValidity > 0
	err := d.Update(ctx, func(tx *sql.Tx) error {
		if err := appended.Fence.check(ctx, tx); err != nil {
			return err
		}
		var payload string
		err := tx.QueryRowContext(ctx, `SELECT payload_json FROM drafts WHERE id = ?`, appended.DraftID).Scan(&payload)
		if errors.Is(err, sql.ErrNoRows) {
			gone = true
			if known {
				return enqueueServerDraftErase(ctx, tx, next)
			}
			return nil
		}
		if err != nil {
			return err
		}
		var members map[string]any
		decoder := json.NewDecoder(strings.NewReader(payload))
		decoder.UseNumber()
		if err := decoder.Decode(&members); err != nil {
			return err
		}
		if members["accountID"] != appended.AccountID {
			return Refused("This draft belongs to another account.")
		}
		if appended.UID > 0 {
			members["serverDraftUID"] = appended.UID
		} else {
			delete(members, "serverDraftUID")
		}
		members["serverDraftMailboxID"] = appended.MailboxPath
		encoded, err := json.Marshal(members)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE drafts SET payload_json = ?, base_revision = ? WHERE id = ?`, string(encoded), appended.Revision, appended.DraftID); err != nil {
			return err
		}
		previous, found, err := serverDraftRow(ctx, tx, appended.DraftID)
		if err != nil {
			return err
		}
		if found && previous != next {
			if err := enqueueServerDraftErase(ctx, tx, previous); err != nil {
				return err
			}
		}
		if replaced := (ServerDraft{DraftID: next.DraftID, AccountID: next.AccountID, MailboxPath: next.MailboxPath,
			UIDValidity: next.UIDValidity, UID: appended.Replaces}); appended.Replaces > 0 && replaced.UIDValidity > 0 &&
			replaced.UID != next.UID && (!found || replaced != previous) {
			if err := enqueueServerDraftErase(ctx, tx, replaced); err != nil {
				return err
			}
		}
		if known {
			_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO core_server_drafts (draft_id, account_id, mailbox_path, uid_validity, uid, revision) VALUES (?, ?, ?, ?, ?, ?)`,
				next.DraftID, next.AccountID, next.MailboxPath, next.UIDValidity, next.UID, appended.Revision)
		} else {
			_, err = tx.ExecContext(ctx, `DELETE FROM core_server_drafts WHERE draft_id = ?`, appended.DraftID)
		}
		if err != nil {
			return err
		}
		draft, _, err := loadDraft(ctx, tx, appended.DraftID)
		if err != nil {
			return err
		}
		hash = draft.ContentHash()
		seq, err = AppendChange(ctx, tx, ChangeDraftSaved, []string{appended.DraftID})
		return err
	})
	if err == nil && gone {
		err = ErrDraftNotFound
	}
	return hash, seq, err
}

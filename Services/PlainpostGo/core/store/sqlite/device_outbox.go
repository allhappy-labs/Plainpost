package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// Drafts and the outbox (P4-d2): SQLiteMailStore's drafts, +DirectSendIntent and send_requests writes, and
// recordSentMessage. drafts.payload_json stays Swift's Draft encoding (Sources/PlainpostCore/Drafts.swift), so
// Swift's reads through the attach keep working; DraftRecord is that encoding.

// DraftAttachment is DraftAttachment's encoding (data is standard base64, as Foundation's Data).
type DraftAttachment struct {
	ID       string `json:"id"`
	Filename string `json:"filename"`
	MIMEType string `json:"mimeType"`
	Data     []byte `json:"data"`
}

// DraftRecord is Swift's Draft as JSONEncoder writes it (Draft.encode(to:)): optional members are left out when
// nil, references and recipientNames when empty, repliesToAll unless true. Dates are Foundation's default
// encoding: seconds since 2001-01-01.
type DraftRecord struct {
	ID                   string            `json:"id"`
	AccountID            string            `json:"accountID"`
	From                 string            `json:"from"`
	To                   []string          `json:"to"`
	Cc                   []string          `json:"cc"`
	Bcc                  []string          `json:"bcc"`
	Subject              string            `json:"subject"`
	BodyPlain            string            `json:"bodyPlain"`
	BodyMarkdown         *string           `json:"bodyMarkdown,omitempty"`
	CreatedBy            string            `json:"createdBy"`
	AIGenerated          bool              `json:"aiGenerated"`
	SourceThreadID       *string           `json:"sourceThreadID,omitempty"`
	InReplyTo            *string           `json:"inReplyTo,omitempty"`
	References           []string          `json:"references,omitempty"`
	Attachments          []DraftAttachment `json:"attachments"`
	ServerDraftUID       *int64            `json:"serverDraftUID,omitempty"`
	ServerDraftMailboxID *string           `json:"serverDraftMailboxID,omitempty"`
	ScheduledSendAt      *float64          `json:"scheduledSendAt,omitempty"`
	FollowUpAt           *float64          `json:"followUpAt,omitempty"`
	FollowUpAlerts       *bool             `json:"followUpAlerts,omitempty"`
	RecipientNames       map[string]string `json:"recipientNames,omitempty"`
	RepliesToAll         bool              `json:"repliesToAll,omitempty"`
}

func (d *DraftRecord) normalize() {
	if d.To == nil {
		d.To = []string{}
	}
	if d.Cc == nil {
		d.Cc = []string{}
	}
	if d.Bcc == nil {
		d.Bcc = []string{}
	}
	if d.Attachments == nil {
		d.Attachments = []DraftAttachment{}
	}
	if len(d.RecipientNames) == 0 {
		d.RecipientNames = nil
	}
}

// ContentHash is Draft.contentHash (ComposeContentHash.hash): SHA-256, lower-case hex.
func (d DraftRecord) ContentHash() string {
	parts := []string{
		d.From, strings.Join(d.To, ","), strings.Join(d.Cc, ","), strings.Join(d.Bcc, ","), d.Subject, d.BodyPlain,
		strconv.FormatBool(d.AIGenerated), deref(d.SourceThreadID), deref(d.InReplyTo), strings.Join(d.References, " "),
	}
	if d.BodyMarkdown != nil {
		parts = append(parts, "markdown:"+*d.BodyMarkdown)
	}
	if len(d.RecipientNames) > 0 {
		keys := make([]string, 0, len(d.RecipientNames))
		for k := range d.RecipientNames {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		names := make([]string, len(keys))
		for i, k := range keys {
			names[i] = k + "=" + d.RecipientNames[k]
		}
		parts = append(parts, "names:"+strings.Join(names, "\u001e"))
	}
	for _, a := range d.Attachments {
		parts = append(parts, a.ID+"|"+a.Filename+"|"+a.MIMEType+"|"+base64.StdEncoding.EncodeToString(a.Data))
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\u001f")))
	return hex.EncodeToString(sum[:])
}

// ErrDraftConflict is DraftOptimisticUpdateError.conflict: the stored draft's hash isn't the expected one.
var ErrDraftConflict = errors.New("core store: the draft changed")

// ErrDraftNotFound: no draft has the id.
var ErrDraftNotFound = errors.New("core store: the draft was not found")

// LoadDraft reads a stored draft.
func (d *DB) LoadDraft(ctx context.Context, id string) (DraftRecord, bool, error) {
	return loadDraft(ctx, d.db, id)
}

func loadDraft(ctx context.Context, q sqlTx, id string) (DraftRecord, bool, error) {
	var payload string
	err := q.QueryRowContext(ctx, `SELECT payload_json FROM drafts WHERE id = ?`, id).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return DraftRecord{}, false, nil
	}
	if err != nil {
		return DraftRecord{}, false, err
	}
	var draft DraftRecord
	if err := json.Unmarshal([]byte(payload), &draft); err != nil {
		return DraftRecord{}, false, err
	}
	draft.normalize()
	return draft, true, nil
}

// SaveDraft is saveDraft / createSourceFencedDraft / updateDraft(expectedHash:): an upsert with the account as
// owner. A row owned by another account is refused; with expectedHash, the stored draft's hash must match (an
// unchanged draft writes nothing). It returns the saved draft's content hash.
func (d *DB) SaveDraft(ctx context.Context, draft DraftRecord, expectedHash *string) (string, int64, error) {
	return d.SaveDraftFenced(ctx, draft, expectedHash, nil)
}

// SaveDraftFenced is SaveDraft under a source fence (P6-e): saved only while fence's account is at its generation,
// checked in the save's transaction (ErrSourceChanged otherwise, nothing saved). A nil fence is none.
func (d *DB) SaveDraftFenced(ctx context.Context, draft DraftRecord, expectedHash *string, fence *SourceFence) (string, int64, error) {
	saved, err := d.SaveDraftChecked(ctx, draft, DraftSaveCheck{ExpectedHash: expectedHash, Fence: fence})
	return saved.Hash, saved.Seq, err
}

// DraftSaveCheck is what a save must find before it writes: the stored draft's content hash (ExpectedHash; the row
// must exist), its revision (BaseRevision; 0 is "no draft yet", so a create with 0 conflicts with a row another
// writer made), and the account's source generation (Fence). Each is unchecked when nil.
type DraftSaveCheck struct {
	ExpectedHash *string
	BaseRevision *int64
	Fence        *SourceFence
	// ServerBase is "keep my version" after a server or Node conflict: the draft's base becomes it in the save's
	// transaction (draft_revisions.go; 0 forgets it). nil leaves the base.
	ServerBase *int64
	// SendLaterJobID is an edit in place of a draft this device's Send Later holds (#96): the job must be the
	// account's directSendLater of this draft and unclaimed (scheduled, or waiting to retry after an attempt that
	// failed before the server took it, #106), and its pin (the payload's expectedHash) moves to the saved content in
	// the save's transaction, so it sends the edit at its time (or retry time). A job a claim took, or that ended,
	// refuses the save (repinHeldSend) and nothing is written. "" is none.
	SendLaterJobID string
}

// The copy of a refused edit of a held Send Later (DraftSaveCheck.SendLaterJobID).
const (
	HeldSendSendingMessage = "This message is already sending, so it can't be changed."
	HeldSendNotHeldMessage = "This message is no longer scheduled."
)

// DraftSaved is a save's answer: the content hash, the draft's revision after it, and the change seq.
type DraftSaved struct {
	Hash     string
	Revision int64
	Seq      int64
}

// SaveDraftChecked is SaveDraft with every check (DraftSaveCheck). The draft's revision (draft_revisions.go) is 1
// on its first save and goes up by one with each save that changes its content; an unchanged save keeps it. A
// stale BaseRevision is a *DraftRevisionConflict (errors.Is ErrDraftConflict) naming the stored revision, and
// nothing is written.
func (d *DB) SaveDraftChecked(ctx context.Context, draft DraftRecord, check DraftSaveCheck) (DraftSaved, error) {
	draft.normalize()
	saved := DraftSaved{Hash: draft.ContentHash()}
	err := d.Update(ctx, func(tx *sql.Tx) error {
		if err := check.Fence.check(ctx, tx); err != nil {
			return err
		}
		var owner sql.NullString
		var revision int64
		err := tx.QueryRowContext(ctx, `SELECT owner_account_id, revision FROM drafts WHERE id = ?`, draft.ID).Scan(&owner, &revision)
		exists := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if exists && owner.Valid && owner.String != draft.AccountID {
			return Refused("This draft belongs to another account.")
		}
		if check.BaseRevision != nil && *check.BaseRevision != revision {
			return &DraftRevisionConflict{Where: DraftConflictLocal, Current: revision}
		}
		if check.ServerBase != nil && *check.ServerBase < 0 {
			return Refused("Invalid draft revision.")
		}
		var storedHash string
		if exists {
			stored, _, err := loadDraft(ctx, tx, draft.ID)
			if err != nil {
				return err
			}
			storedHash = stored.ContentHash()
		}
		if check.ExpectedHash != nil {
			if !exists {
				return ErrDraftNotFound
			}
			if storedHash != *check.ExpectedHash {
				return ErrDraftConflict
			}
		}
		saved.Revision = nextDraftRevision(exists, revision, storedHash, saved.Hash)
		if check.SendLaterJobID != "" {
			if err := repinHeldSend(ctx, tx, check.SendLaterJobID, draft, saved.Hash); err != nil {
				return err
			}
		}
		payload, err := json.Marshal(draft)
		if err != nil {
			return err
		}
		// An upsert, not INSERT OR REPLACE: the row's revision columns are the core's and outlive the payload.
		if _, err := tx.ExecContext(ctx, `INSERT INTO drafts (id, payload_json, owner_account_id, ownership_kind, revision)
                VALUES (?, ?, ?, 'account', ?)
                ON CONFLICT(id) DO UPDATE SET payload_json = excluded.payload_json, owner_account_id = excluded.owner_account_id,
                    ownership_kind = excluded.ownership_kind, revision = excluded.revision`,
			draft.ID, string(payload), draft.AccountID, saved.Revision); err != nil {
			return err
		}
		if check.ServerBase != nil {
			if _, err := tx.ExecContext(ctx, `UPDATE drafts SET base_revision = ? WHERE id = ?`, *check.ServerBase, draft.ID); err != nil {
				return err
			}
		}
		if err := adoptServerDraft(ctx, tx, draft); err != nil {
			return err
		}
		saved.Seq, err = AppendChange(ctx, tx, ChangeDraftSaved, []string{draft.ID})
		return err
	})
	return saved, err
}

// repinHeldSend moves the pin of the Send Later jobID that holds draft to hash (DraftSaveCheck.SendLaterJobID): only
// an unclaimed directSendLater of the draft's account and ID. Its time, fence and job ID stay, and so do a retry's
// time and attempt count (#106: a job waiting to retry is scheduled with no send in flight, as ScheduledMail lists
// it; only a claim, state running, is sending). An earlier attempt's reservation of the old content goes (nothing
// was submitted under it); an intent for it past reserved (submitting, uncertain, sent) means it may have gone out,
// and the save is refused as sending.
func repinHeldSend(ctx context.Context, tx sqlTx, jobID string, draft DraftRecord, hash string) error {
	job, found, err := loadJob(ctx, tx, jobID)
	if err != nil {
		return err
	}
	var p UndoSendPayload
	if !found || job.Kind != JobKindDirectSendLater || job.AccountID != draft.AccountID ||
		json.Unmarshal(job.Payload, &p) != nil || p.DraftID != draft.ID {
		return Refused(HeldSendNotHeldMessage)
	}
	switch {
	case job.State == JobRunning:
		return Refused(HeldSendSendingMessage)
	case job.State != JobScheduled:
		return Refused(HeldSendNotHeldMessage)
	}
	if job.ExpectedSourceGeneration != nil {
		// A Direct→Node switch moved the account on (it hands the send to the Node with the draft as it was): the
		// job no longer holds this draft here.
		fence := SourceFence{AccountID: draft.AccountID, Generation: *job.ExpectedSourceGeneration}
		if err := fence.check(ctx, tx); errors.Is(err, ErrSourceChanged) {
			return Refused(HeldSendNotHeldMessage)
		} else if err != nil {
			return err
		}
	}
	if p.ExpectedHash == hash {
		return nil
	}
	intent, err := heldSendIntent(ctx, tx, p)
	if err != nil {
		return err
	}
	switch intent {
	case "":
	case SendReserved:
		if _, err := tx.ExecContext(ctx, `DELETE FROM direct_send_intents WHERE draft_id = ? AND content_hash = ? AND state = 'reserved'`,
			p.DraftID, p.ExpectedHash); err != nil {
			return err
		}
	default:
		return Refused(HeldSendSendingMessage)
	}
	p.ExpectedHash = hash
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE core_jobs SET payload_json = ? WHERE id = ? AND state = 'scheduled'`, string(raw), jobID)
	return err
}

// DeleteDraft is deleteDraft(id:expectedHash:): a missing row is ErrDraftNotFound. The draft's server copy, if the
// core appended one, is queued for erasing (P4-d3).
func (d *DB) DeleteDraft(ctx context.Context, id string, expectedHash *string) (int64, error) {
	var seq int64
	err := d.Update(ctx, func(tx *sql.Tx) error {
		stored, found, err := loadDraft(ctx, tx, id)
		if err != nil {
			return err
		}
		if !found {
			return ErrDraftNotFound
		}
		if expectedHash != nil && stored.ContentHash() != *expectedHash {
			return ErrDraftConflict
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM drafts WHERE id = ?`, id); err != nil {
			return err
		}
		if err := takeServerDraft(ctx, tx, id); err != nil {
			return err
		}
		seq, err = AppendChange(ctx, tx, ChangeDraftDeleted, []string{id})
		return err
	})
	return seq, err
}

// Direct send intent states (direct_send_intents.state).
const (
	SendReserved   = "reserved"
	SendSubmitting = "submitting"
	SendSent       = "sent"
	SendUncertain  = "uncertain"
)

// SendIntentError is DirectSendIntentError.alreadySubmitted(state): the (draft, hash) already went past reserved.
type SendIntentError struct{ State string }

func (e *SendIntentError) Error() string {
	return "core store: the send was already submitted (" + e.State + ")"
}

// ErrDraftMismatch is DirectSendIntentError.draftMismatch: the stored draft isn't the one being sent.
var ErrDraftMismatch = errors.New("core store: the draft doesn't match the send")

// SendIntentState reads the intent's state ("" when there is none).
func (d *DB) SendIntentState(ctx context.Context, draftID, hash string) (string, error) {
	var state string
	err := d.queryRow(ctx, `SELECT state FROM direct_send_intents WHERE draft_id = ? AND content_hash = ?`, draftID, hash).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return state, err
}

// ReserveDirectSend is reserveDirectSend: the stored draft must be the account's with this hash and the
// account's source eligible; an existing intent is returned as is (its state), else a reserved row is written.
func (d *DB) ReserveDirectSend(ctx context.Context, draftID, hash, accountID string, allowImplicit, allowNodeFallback bool) (string, error) {
	return d.ReserveDirectSendFenced(ctx, draftID, hash, accountID, allowImplicit, allowNodeFallback, nil)
}

// ReserveDirectSendFenced is ReserveDirectSend under a source fence (SendDraft's expectedSourceGeneration, an Undo
// Send job's generation; P6-j): with one, the account's source row must exist at the fence's generation and be
// Direct, whatever allowImplicit and allowNodeFallback say (no implicit or Node-fallback allowance, decision 13).
func (d *DB) ReserveDirectSendFenced(ctx context.Context, draftID, hash, accountID string, allowImplicit, allowNodeFallback bool, fence *SourceFence) (string, error) {
	var state string
	err := d.Update(ctx, func(tx *sql.Tx) error {
		var err error
		state, err = reserveDirectSend(ctx, tx, draftID, hash, accountID, allowImplicit, allowNodeFallback, fence)
		return err
	})
	return state, err
}

// reserveDirectSend is ReserveDirectSendFenced inside tx.
func reserveDirectSend(ctx context.Context, tx sqlTx, draftID, hash, accountID string, allowImplicit, allowNodeFallback bool, fence *SourceFence) (string, error) {
	if fence != nil {
		if fence.AccountID != accountID {
			return "", ErrSourceChanged
		}
		if err := fence.check(ctx, tx); err != nil {
			return "", err
		}
		allowImplicit, allowNodeFallback = false, false
	}
	draft, found, err := loadDraft(ctx, tx, draftID)
	if err != nil {
		return "", err
	}
	if !found || draft.AccountID != accountID || draft.ContentHash() != hash {
		return "", ErrDraftMismatch
	}
	source, err := accountDirectSource(ctx, tx, accountID)
	if err != nil {
		return "", err
	}
	if !source.Eligible(allowNodeFallback) || (!source.Present && !allowImplicit) {
		return "", ErrSourceChanged
	}
	var state, existingAccount string
	var existingGeneration sql.NullInt64
	err = tx.QueryRowContext(ctx, `SELECT state, account_id, source_generation FROM direct_send_intents WHERE draft_id = ? AND content_hash = ?`,
		draftID, hash).Scan(&state, &existingAccount, &existingGeneration)
	if err == nil {
		if existingAccount != accountID || existingGeneration.Valid != source.Present || (source.Present && existingGeneration.Int64 != source.Generation) {
			return "", ErrSourceChanged
		}
		return state, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	var generation any
	if source.Present {
		generation = source.Generation
	}
	now := nowSeconds()
	_, err = tx.ExecContext(ctx, `INSERT INTO direct_send_intents (draft_id, content_hash, account_id, state, created_at, updated_at, source_generation)
            VALUES (?, ?, ?, 'reserved', ?, ?, ?)`, draftID, hash, accountID, now, now, generation)
	if err != nil {
		return "", err
	}
	return SendReserved, nil
}

func transitionSend(ctx context.Context, tx sqlTx, draftID, hash, from, to string) error {
	result, err := tx.ExecContext(ctx, `UPDATE direct_send_intents SET state = ?, updated_at = ? WHERE draft_id = ? AND content_hash = ? AND state = ?`,
		to, nowSeconds(), draftID, hash, from)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n != 1 {
		var current string
		if err := tx.QueryRowContext(ctx, `SELECT state FROM direct_send_intents WHERE draft_id = ? AND content_hash = ?`, draftID, hash).Scan(&current); err != nil {
			current = SendUncertain
		}
		return &SendIntentError{State: current}
	}
	return nil
}

// MarkSendSubmitting is markDirectSendSubmitting (reserved → submitting) after re-checking the source.
func (d *DB) MarkSendSubmitting(ctx context.Context, draftID, hash, accountID string) error {
	return d.MarkSendSubmittingFenced(ctx, draftID, hash, accountID, nil)
}

// MarkSendSubmittingFenced is MarkSendSubmitting that, with expectedGeneration, also requires the account's source
// at that generation (SendDraft's expectedSourceGeneration, P6-j). The submitting row is the duplicate-send barrier,
// so it commits durably (synchronous=FULL) before SMTP DATA: a power loss can't roll it back to reserved, which the
// next claim would send again (STO-4).
func (d *DB) MarkSendSubmittingFenced(ctx context.Context, draftID, hash, accountID string, expectedGeneration *int64) error {
	return d.durableUpdate(ctx, func(tx *sql.Tx) error {
		if err := checkSource(ctx, tx, accountID, expectedGeneration); err != nil {
			return err
		}
		return transitionSend(ctx, tx, draftID, hash, SendReserved, SendSubmitting)
	})
}

// MarkSendUncertain is markDirectSendUncertain (submitting → uncertain).
func (d *DB) MarkSendUncertain(ctx context.Context, draftID, hash string) error {
	return d.Update(ctx, func(tx *sql.Tx) error { return transitionSend(ctx, tx, draftID, hash, SendSubmitting, SendUncertain) })
}

// ReleaseSend deletes the intent in state (reserved: releaseDirectSendBeforeSubmission; submitting:
// releaseDirectSendAfterProvenPreSubmissionFailure).
func (d *DB) ReleaseSend(ctx context.Context, draftID, hash, state string) error {
	_, err := d.db.ExecContext(ctx, `DELETE FROM direct_send_intents WHERE draft_id = ? AND content_hash = ? AND state = ?`, draftID, hash, state)
	return err
}

// SentRecord is what recordSentMessage writes.
type SentRecord struct {
	Draft DraftRecord
	// Copy is the sent message as a sync reads it (core/engine/device SentCopy: the exact bytes that went out, through
	// the sync's reader): what the local Sent copy's rows are written from, by the sync's own mapping.
	Copy        store.IncomingMessage
	MessageID   string
	SentMailbox string
	// ServerKey is the server's copy in SentMailbox (UIDVALIDITY, UID) when its APPEND named it (APPENDUID): the
	// copy's membership. nil, or a coordinate another message holds, gives it a local key (UIDVALIDITY 0, a negative
	// UID) that the next Sent sync replaces.
	ServerKey *[2]int64
	// RetryAppend, when set, is the durable retry of a Sent APPEND that failed (MutationSentCopy), queued in the same
	// transaction as the copy.
	RetryAppend *Mutation
	// DirectHash, when set, also moves the direct intent submitting → sent and deletes the draft if it still has
	// that hash (markDirectSendSent), in the same transaction.
	DirectHash string
	// RequestID, when set, moves that send request to sent in the same transaction (ApprovalSMTPService).
	RequestID string
}

// RecordSent is recordSentMessage (+ markDirectSendSent or the request's sent status): the local Sent copy under the
// canonical ID of its Message-ID, written from record.Copy through the sync's row mapping (writeMessageRow), with its
// membership and search row. It returns the change seq.
func (d *DB) RecordSent(ctx context.Context, record SentRecord, sentAt time.Time) (int64, error) {
	var seq int64
	err := d.Update(ctx, func(tx *sql.Tx) error {
		draft := record.Draft
		accountID := draft.AccountID
		sentSeconds := math.Floor(TimeSeconds(sentAt))
		message := record.Copy
		message.ID = record.MessageID
		if message.InternalDate == nil {
			message.InternalDate = &sentSeconds
		}
		// The server's copy may already be here (the mirror brought a Node send's copy before its confirmation was
		// recorded, or a sync ran first): it is what went out, so the local copy leaves it as it is. A copy with no
		// Message-ID (the sent bytes didn't read) isn't written either: the Sent sync brings the server's.
		var held int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM mailbox_messages WHERE message_id = ? AND account_id = ?
            AND mailbox_path = ? COLLATE NOCASE AND uid_validity > 0`, record.MessageID, accountID, record.SentMailbox).Scan(&held); err != nil {
			return err
		}
		changed := map[string]bool{}
		var err error
		if held == 0 && message.RFCMessageID != nil && *message.RFCMessageID != "" {
			if err := writeSentCopy(ctx, tx, record, message, changed); err != nil {
				return err
			}
		}
		if record.RetryAppend != nil {
			if _, _, err := enqueueMutation(ctx, tx, *record.RetryAppend, false); err != nil {
				return err
			}
		}
		kinds := [][2]string{}
		if record.DirectHash != "" {
			if err := checkSource(ctx, tx, accountID, nil); err != nil {
				return err
			}
			if err := transitionSend(ctx, tx, draft.ID, record.DirectHash, SendSubmitting, SendSent); err != nil {
				return err
			}
			stored, found, err := loadDraft(ctx, tx, draft.ID)
			if err != nil {
				return err
			}
			if found && stored.AccountID == accountID && stored.ContentHash() == record.DirectHash {
				if _, err := tx.ExecContext(ctx, `DELETE FROM drafts WHERE id = ?`, draft.ID); err != nil {
					return err
				}
				if err := takeServerDraft(ctx, tx, draft.ID); err != nil {
					return err
				}
				kinds = append(kinds, [2]string{ChangeDraftDeleted, draft.ID})
			}
		}
		if record.RequestID != "" {
			if err := updateSendRequestTx(ctx, tx, record.RequestID, func(p map[string]any) error {
				return transitionRequest(p, RequestSent)
			}); err != nil {
				return err
			}
			kinds = append(kinds, [2]string{ChangeSendRequests, record.RequestID})
		}
		ordered := make([]string, 0, len(changed))
		for id := range changed {
			ordered = append(ordered, id)
		}
		sort.Strings(ordered)
		if seq, err = AppendChange(ctx, tx, store.ChangeMailboxChanged, ordered); err != nil {
			return err
		}
		for _, entry := range kinds {
			if seq, err = AppendChange(ctx, tx, entry[0], []string{entry[1]}); err != nil {
				return err
			}
		}
		return nil
	})
	return seq, err
}

// writeSentCopy writes the local Sent copy (RecordSent): the Sent mailbox row, the message by the sync's mapping, its
// thread, membership and search row; changed collects the messages whose lists it touched.
func writeSentCopy(ctx context.Context, tx *sql.Tx, record SentRecord, message store.IncomingMessage, changed map[string]bool) error {
	accountID := record.Draft.AccountID
	mailboxID := "mbx_" + accountID + "_sent"
	changed[record.MessageID] = true
	var displacedAccount, displacedPath string
	err := tx.QueryRowContext(ctx, `SELECT account_id, path FROM mailboxes WHERE id = ?`, mailboxID).Scan(&displacedAccount, &displacedPath)
	if err == nil {
		ids, err := scanStringsQuery(ctx, tx, `SELECT DISTINCT message_id FROM mailbox_messages WHERE account_id = ? AND mailbox_path = ? COLLATE NOCASE`, displacedAccount, displacedPath)
		if err != nil {
			return err
		}
		for _, id := range ids {
			changed[id] = true
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// The copy's folder row, unless the account already lists the folder (a sync's listing, the Node mirror's): a
	// second row for the same folder showed it twice.
	var listed bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM mailboxes WHERE account_id = ? AND path = ? COLLATE NOCASE AND id <> ?)`,
		accountID, record.SentMailbox, mailboxID).Scan(&listed); err != nil {
		return err
	}
	if !listed {
		if _, err := tx.ExecContext(ctx, `INSERT INTO mailboxes (id, account_id, name, path, special_use) VALUES (?, ?, ?, ?, '\Sent')
            ON CONFLICT(id) DO UPDATE SET account_id = excluded.account_id, name = excluded.name, path = excluded.path, special_use = excluded.special_use`,
			mailboxID, accountID, record.SentMailbox, record.SentMailbox); err != nil {
			return err
		}
	}
	ids, err := scanStringsQuery(ctx, tx, `SELECT DISTINCT message_id FROM mailbox_messages WHERE account_id = ? AND mailbox_path = ? COLLATE NOCASE`, accountID, record.SentMailbox)
	if err != nil {
		return err
	}
	for _, id := range ids {
		changed[id] = true
	}
	// The copy's thread is the account's rule over the stored set it joins, as every other message's (threading.go),
	// not the draft's sourceThreadID: that one can be stale (an autosave writing back the composer's ID over
	// reconcileReplyDrafts' rewrite, a rethread while the send was in flight), which left the reply in a
	// conversation it had been split from, or on a merged-away thread with no row. It is written with its
	// committed thread (its stored one, else the header formula's) and then takes the rule's.
	t := newThreader(ctx, tx, accountID)
	before, err := t.storedRow(record.MessageID)
	if err != nil {
		return err
	}
	row := incomingThreadRow(message, accountID)
	thread := row.formula(accountID)
	header := validString(thread)
	if before != nil {
		if before.thread.Valid {
			thread = before.thread.String
		}
		if before.account == accountID {
			header = before.header
		}
	}
	// The sync's own mapping: the row, the body (HTML too), the Bcc and the attachments with their bytes. Filed in
	// Sent, it carries no "Sent" label: the label was Swift's stand-in from before folders, and beside the folder it
	// showed as a second "Sent" chip.
	attachments, err := writeMessageRow(ctx, tx, accountID, record.SentMailbox, message, thread, header)
	if err != nil {
		return err
	}
	moved, err := t.threadSentCopy(record.MessageID, before, thread)
	if err != nil {
		return err
	}
	for _, id := range moved {
		changed[id] = true
	}
	if err := recordSentMembership(ctx, tx, accountID, record.SentMailbox, record.MessageID, record.ServerKey, *message.InternalDate); err != nil {
		return err
	}
	if err := upsertSearch(ctx, tx, record.MessageID, &searchMetadata{to: message.To, cc: message.CC, bcc: message.BCC,
		attachments: attachments, identifiers: message.SearchIdentifiers}); err != nil {
		return err
	}
	for id := range changed {
		if id != record.MessageID {
			if err := refreshSearchIfIndexable(ctx, tx, id); err != nil {
				return err
			}
		}
	}
	return nil
}

// NodeSentMailbox is the Sent folder the Node mirror has shown for the account (a \Sent mailbox other than the local
// copy's own mbx_<account>_sent row), "" when it has shown none yet.
func (d *DB) NodeSentMailbox(ctx context.Context, accountID string) (string, error) {
	var path string
	err := d.queryRow(ctx, `SELECT path FROM mailboxes WHERE account_id = ? AND id <> ? AND special_use = '\Sent' COLLATE NOCASE
        ORDER BY path LIMIT 1`, accountID, "mbx_"+accountID+"_sent").Scan(&path)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return path, err
}

// recordSentMembership files the Sent copy in sentMailbox, seen: at the server's coordinate when its APPEND named one
// no other message holds (the local key it may have had goes), else under a local key, unless the copy already has a
// membership there (a sync, or an earlier record, got there first).
func recordSentMembership(ctx context.Context, tx sqlTx, accountID, sentMailbox, messageID string, key *[2]int64, internalDate float64) error {
	if key != nil {
		var owner string
		err := tx.QueryRowContext(ctx, `SELECT message_id FROM mailbox_messages WHERE account_id = ? AND mailbox_path = ? AND uid_validity = ? AND uid = ?`,
			accountID, sentMailbox, key[0], key[1]).Scan(&owner)
		switch {
		case err == nil && owner != messageID:
			key = nil
		case err != nil && !errors.Is(err, sql.ErrNoRows):
			return err
		}
	}
	if key != nil {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id, flags, internal_date)
            VALUES (?, ?, ?, ?, ?, '\seen', ?)`, accountID, sentMailbox, key[0], key[1], messageID, internalDate); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM mailbox_messages WHERE account_id = ? AND mailbox_path = ? COLLATE NOCASE
            AND message_id = ? AND uid_validity = 0`, accountID, sentMailbox, messageID)
		return err
	}
	var filed bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM mailbox_messages WHERE account_id = ? AND mailbox_path = ? COLLATE NOCASE
        AND message_id = ?)`, accountID, sentMailbox, messageID).Scan(&filed); err != nil || filed {
		return err
	}
	uid, err := allocateLocalMailboxUID(ctx, tx, accountID, sentMailbox)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id, flags, internal_date)
        VALUES (?, ?, 0, ?, ?, '\seen', ?)`, accountID, sentMailbox, uid, messageID, internalDate)
	return err
}

// BindSentCopy files the local Sent copy messageID at the server's coordinate in sentMailbox once a later APPEND (or
// a search for its Message-ID) named it: the local key goes. A copy already filed there, or a coordinate another
// message holds, is left as it is. It returns the change seq (0 when nothing changed).
func (d *DB) BindSentCopy(ctx context.Context, accountID, sentMailbox, messageID string, validity, uid int64) (int64, error) {
	var seq int64
	err := d.Update(ctx, func(tx *sql.Tx) error {
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM mailbox_messages WHERE account_id = ? AND mailbox_path = ? COLLATE NOCASE
            AND uid_validity = ? AND uid = ?)`, accountID, sentMailbox, validity, uid).Scan(&exists); err != nil || exists {
			return err
		}
		replaced, err := replacePlaceholderCopy(ctx, tx, accountID, messageID, sentMailbox, validity, uid)
		if err != nil || !replaced {
			return err
		}
		if err := refreshSearchIfIndexable(ctx, tx, messageID); err != nil {
			return err
		}
		seq, err = AppendChange(ctx, tx, store.ChangeMailboxChanged, []string{messageID})
		return err
	})
	return seq, err
}

// Send request statuses (SendRequestStatus).
const (
	RequestPending           = "pending"
	RequestApproved          = "approved"
	RequestSending           = "sending"
	RequestSent              = "sent"
	RequestDeliveryUncertain = "delivery_uncertain"
	RequestDenied            = "denied"
	RequestFailed            = "failed"
	RequestCancelled         = "cancelled"
	RequestExpired           = "expired"
)

// canonicalRequestTransitions is isCanonicalSendTransition.
var canonicalRequestTransitions = map[string][]string{
	RequestPending:  {RequestApproved, RequestDenied, RequestCancelled, RequestExpired},
	RequestApproved: {RequestSending, RequestFailed, RequestDeliveryUncertain},
	RequestSending:  {RequestSent, RequestFailed, RequestDeliveryUncertain},
}

// ErrRequestTransition: the request isn't in a state that allows the change.
type ErrRequestTransition struct{ From, To string }

func (e *ErrRequestTransition) Error() string {
	return "core store: a send request can't go from " + e.From + " to " + e.To
}

func transitionRequest(p map[string]any, to string) error {
	from, _ := p["status"].(string)
	for _, allowed := range canonicalRequestTransitions[from] {
		if allowed == to {
			p["status"] = to
			return nil
		}
	}
	return &ErrRequestTransition{From: from, To: to}
}

// SendRequest is the fields of a send_requests payload the core reads.
type SendRequest struct {
	ID                  string
	DraftID             string
	Status              string
	RequestedDraftHash  string
	ApprovedDraftHash   string
	DeliveryOperationID string
	OwnerAccountID      string
}

// LoadSendRequest reads a send request.
func (d *DB) LoadSendRequest(ctx context.Context, id string) (SendRequest, bool, error) {
	var payload string
	var owner sql.NullString
	err := d.queryRow(ctx, `SELECT payload_json, owner_account_id FROM send_requests WHERE id = ?`, id).Scan(&payload, &owner)
	if errors.Is(err, sql.ErrNoRows) {
		return SendRequest{}, false, nil
	}
	if err != nil {
		return SendRequest{}, false, err
	}
	var p map[string]any
	if err := json.Unmarshal([]byte(payload), &p); err != nil {
		return SendRequest{}, false, err
	}
	str := func(key string) string { v, _ := p[key].(string); return v }
	return SendRequest{ID: id, DraftID: str("draftID"), Status: str("status"), RequestedDraftHash: str("requestedDraftHash"),
		ApprovedDraftHash: str("approvedDraftHash"), DeliveryOperationID: str("deliveryOperationID"), OwnerAccountID: owner.String}, true, nil
}

func updateSendRequestTx(ctx context.Context, tx sqlTx, id string, change func(map[string]any) error) error {
	var payload string
	if err := tx.QueryRowContext(ctx, `SELECT payload_json FROM send_requests WHERE id = ?`, id).Scan(&payload); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Refused("Send request was not found.")
		}
		return err
	}
	var p map[string]any
	decoder := json.NewDecoder(strings.NewReader(payload))
	decoder.UseNumber()
	if err := decoder.Decode(&p); err != nil {
		return err
	}
	if err := change(p); err != nil {
		return err
	}
	encoded, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE send_requests SET payload_json = ? WHERE id = ?`, string(encoded), id)
	return err
}

// ClaimSendRequest is claimSendRequestForDelivery: the request must be pending (it becomes approved by actorID
// with the current hash) or approved with the current hash; it becomes sending, with operationID when given. The
// claim commits durably (STO-4): delivery follows it.
func (d *DB) ClaimSendRequest(ctx context.Context, id, actorID, currentHash, operationID string) (int64, error) {
	var seq int64
	err := d.durableUpdate(ctx, func(tx *sql.Tx) error {
		if err := updateSendRequestTx(ctx, tx, id, func(p map[string]any) error {
			status, _ := p["status"].(string)
			requested, _ := p["requestedDraftHash"].(string)
			if requested != currentHash {
				return Refused("The draft changed after the send was requested.")
			}
			switch status {
			case RequestPending:
				p["status"], p["approvedBy"], p["approvedDraftHash"] = RequestApproved, actorID, currentHash
			case RequestApproved:
				if approved, _ := p["approvedDraftHash"].(string); approved != currentHash {
					return Refused("The draft changed after the send was approved.")
				}
			default:
				return &ErrRequestTransition{From: status, To: RequestSending}
			}
			p["status"] = RequestSending
			if operationID != "" {
				p["deliveryOperationID"] = operationID
			}
			return nil
		}); err != nil {
			return err
		}
		var err error
		seq, err = AppendChange(ctx, tx, ChangeSendRequests, []string{id})
		return err
	})
	return seq, err
}

// SetSendRequestStatus is updateSendRequest with a canonical transition (deny sets approvedBy and clears
// approvedDraftHash, as ApprovalSMTPService.deny).
func (d *DB) SetSendRequestStatus(ctx context.Context, id, status, actorID string) (int64, error) {
	var seq int64
	err := d.Update(ctx, func(tx *sql.Tx) error {
		if err := updateSendRequestTx(ctx, tx, id, func(p map[string]any) error {
			if err := transitionRequest(p, status); err != nil {
				return err
			}
			if status == RequestDenied {
				p["approvedBy"] = actorID
				delete(p, "approvedDraftHash")
			}
			return nil
		}); err != nil {
			return err
		}
		var err error
		seq, err = AppendChange(ctx, tx, ChangeSendRequests, []string{id})
		return err
	})
	return seq, err
}

// SettleRoutedSendRequest is settleRoutedSendRequest (P4-f3): with operationID, only the request that claim made moves,
// and only sending → sent, failed or delivery_uncertain, or delivery_uncertain → sent or failed; without it, the
// canonical transition to status (a claim that didn't route). Answers whether the request moved; a request that isn't
// there is refused.
func (d *DB) SettleRoutedSendRequest(ctx context.Context, id, status, operationID string) (bool, int64, error) {
	var seq int64
	changed := false
	err := d.Update(ctx, func(tx *sql.Tx) error {
		var found bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM send_requests WHERE id = ?)`, id).Scan(&found); err != nil {
			return err
		}
		if !found {
			return Refused("Send request not found.")
		}
		if err := updateSendRequestTx(ctx, tx, id, func(p map[string]any) error {
			from, _ := p["status"].(string)
			if operationID != "" {
				if claimed, _ := p["deliveryOperationID"].(string); claimed != operationID {
					return errNoSettle
				}
				allowed := map[string][]string{
					RequestSending:           {RequestSent, RequestFailed, RequestDeliveryUncertain},
					RequestDeliveryUncertain: {RequestSent, RequestFailed},
				}[from]
				for _, to := range allowed {
					if to == status {
						p["status"] = status
						return nil
					}
				}
				return errNoSettle
			}
			if err := transitionRequest(p, status); err != nil {
				return errNoSettle
			}
			return nil
		}); err != nil {
			if errors.Is(err, errNoSettle) {
				return nil
			}
			return err
		}
		changed = true
		var err error
		seq, err = AppendChange(ctx, tx, ChangeSendRequests, []string{id})
		return err
	})
	return changed, seq, err
}

// errNoSettle: SettleRoutedSendRequest leaves the request as it is.
var errNoSettle = errors.New("send request not settled")

func newLowerUUID() string { return uuid.NewString() }

// heldSendIntent is the state of the send intent for the content a directSendLater's payload pins ("" when there is
// none). Past reserved (submitting, uncertain, sent) the content may have gone out, so the job is sending: an edit
// (repinHeldSend) and Change Time (RescheduleJob, #110) refuse it.
func heldSendIntent(ctx context.Context, tx sqlTx, p UndoSendPayload) (string, error) {
	var intent string
	if err := tx.QueryRowContext(ctx, `SELECT state FROM direct_send_intents WHERE draft_id = ? AND content_hash = ?`,
		p.DraftID, p.ExpectedHash).Scan(&intent); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	return intent, nil
}

package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// A conversation's drafts. A reply saved to the server (Plainpost's own Drafts copy, or a draft another device or
// app left there) is stored as an ordinary message of its thread, with its copies in the account's Drafts folder.
// The reader never shows it as a message of the conversation (ThreadDetail leaves it out); it offers it in the
// reply instead (ThreadDetailWithDrafts), and a reply that continues it takes its server copy over
// (adoptServerDraft), so the copy is replaced on the next save and erased on send or discard.

// ThreadDraft is one draft of a conversation: the message, and the server copy a reply continuing it replaces.
type ThreadDraft struct {
	Message     store.MessageSummary
	AccountID   string
	MailboxPath string
	UID         int64
	// DraftID is this device's draft whose server copy it is (a copy the core appended for it, or a Message-ID
	// `<draftID@plainpost.local>` of a stored draft); nil when no draft here owns it.
	DraftID *string
	// erasing: the copy is queued (or done) for erasing, so it's no longer offered; it stays out of the
	// conversation until the next sync drops it.
	erasing bool
}

// draftCopySQL is the SQL that holds when the mailbox_messages copy alias is a draft: in a folder its account marks
// \Drafts, flagged \Draft, or in a folder named as providers name Drafts while the account marks no folder \Drafts
// at all (a Node mirror's folders may have no rows). An account that has a \Drafts folder keeps a folder merely
// named Drafts as mail: Gmail users can have a label "Drafts" beside [Gmail]/Drafts.
func draftCopySQL(mm string) string {
	return `(LOWER(` + mm + `.flags) LIKE '%\draft%'
            OR EXISTS (SELECT 1 FROM mailboxes db WHERE db.account_id = ` + mm + `.account_id
                       AND db.path = ` + mm + `.mailbox_path COLLATE NOCASE AND db.special_use = '\Drafts' COLLATE NOCASE)
            OR (LOWER(` + mm + `.mailbox_path) IN ('drafts', '[gmail]/drafts', '[google mail]/drafts')
                AND NOT EXISTS (SELECT 1 FROM mailboxes db WHERE db.account_id = ` + mm + `.account_id
                                AND db.path = ` + mm + `.mailbox_path COLLATE NOCASE
                                AND COALESCE(db.special_use, '') <> '')
                AND NOT EXISTS (SELECT 1 FROM mailboxes dr WHERE dr.account_id = ` + mm + `.account_id
                                AND dr.special_use = '\Drafts' COLLATE NOCASE)))`
}

// threadDrafts are the drafts of accountID's thread other than selectedID, oldest first: its live messages that
// have a copy in the account and whose every copy there is a draft, those being erased too. With details, each
// message is read with its body and Bcc; without, only its ID is set.
func (d *DB) threadDrafts(ctx context.Context, threadID, accountID, selectedID string, details bool) ([]ThreadDraft, error) {
	rows, err := d.query(ctx, `SELECT m.id, mm.mailbox_path, mm.uid,
                COALESCE(
                    (SELECT s.draft_id FROM core_server_drafts s
                     WHERE s.account_id = mm.account_id AND s.mailbox_path = mm.mailbox_path COLLATE NOCASE
                       AND s.uid_validity = mm.uid_validity AND s.uid = mm.uid),
                    (SELECT dr.id FROM drafts dr
                     WHERE LOWER(m.rfc_message_id) = LOWER('<' || dr.id || '@plainpost.local>'))
                ) AS draft_id,
                EXISTS (SELECT 1 FROM core_mutations j
                        WHERE j.idempotency_key = 'server-draft-erase:' || mm.account_id || ':' || mm.mailbox_path
                                                  || ':' || mm.uid_validity || ':' || mm.uid
                          AND j.state IN ('queued', 'running', 'completed', 'uncertain')) AS erasing
            FROM messages m
            -- CROSS JOIN keeps the thread's messages outermost (messages_thread_id), not the account's copies.
            CROSS JOIN mailbox_messages mm ON mm.message_id = m.id AND mm.account_id = ?2
            WHERE m.thread_id = ?1 AND m.account_id = ?2 AND `+liveRow("m")+` AND m.id <> ?3
              AND NOT EXISTS (SELECT 1 FROM mailbox_messages o
                              WHERE o.message_id = m.id AND o.account_id = ?2 AND NOT `+draftCopySQL("o")+`)
            ORDER BY COALESCE(m.sent_at, 0) ASC, m.id ASC, mm.uid_validity DESC, mm.uid DESC`,
		threadID, accountID, selectedID)
	if err != nil {
		return nil, fmt.Errorf("core store: thread drafts: %w", err)
	}
	defer rows.Close()
	var drafts []ThreadDraft
	seen := map[string]bool{}
	for rows.Next() {
		var draft ThreadDraft
		var draftID sql.NullString
		if err := rows.Scan(&draft.Message.ID, &draft.MailboxPath, &draft.UID, &draftID, &draft.erasing); err != nil {
			return nil, fmt.Errorf("core store: thread drafts: %w", err)
		}
		// A message's first copy (its newest UIDVALIDITY) is the one a reply replaces.
		if seen[draft.Message.ID] {
			continue
		}
		seen[draft.Message.ID] = true
		draft.AccountID, draft.DraftID = accountID, nullString(draftID)
		drafts = append(drafts, draft)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: thread drafts: %w", err)
	}
	if !details || len(drafts) == 0 {
		return drafts, nil
	}
	ids := make([]string, len(drafts))
	for i, draft := range drafts {
		ids[i] = draft.Message.ID
	}
	// A draft's bodies always come whole, also to ConversationOpen: a reply continues them.
	summaries, err := d.querySummaries(wholeBodies(ctx), true, `SELECT `+summaryColumnsWithBcc+`
            FROM messages WHERE id IN (`+placeholders(len(ids))+`) AND `+visible(""), toArgs(ids)...)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]store.MessageSummary, len(summaries))
	for _, summary := range summaries {
		byID[summary.ID] = summary
	}
	for i := range drafts {
		if summary, ok := byID[drafts[i].Message.ID]; ok {
			drafts[i].Message = summary
		}
	}
	return drafts, nil
}

// adoptServerDraft takes over the server copy a saved draft's payload names (serverDraftUID in
// serverDraftMailboxID) when the core records none for the draft: a reply continuing a draft another device or app
// left in the account's Drafts names that copy, and once it is the draft's own, the draft's next server copy
// replaces it (RecordServerDraft) and its send or discard erases it (takeServerDraft). Only a live draft copy of a
// Direct account that no other draft owns is taken; anything else is left alone and the save goes on.
func adoptServerDraft(ctx context.Context, tx sqlTx, draft DraftRecord) error {
	if draft.ServerDraftUID == nil || *draft.ServerDraftUID <= 0 || draft.ServerDraftMailboxID == nil {
		return nil
	}
	if _, found, err := serverDraftRow(ctx, tx, draft.ID); err != nil || found {
		return err
	}
	source, err := accountDirectSource(ctx, tx, draft.AccountID)
	if err != nil {
		return err
	}
	if !source.Eligible(true) {
		return nil
	}
	var path string
	var validity int64
	err = tx.QueryRowContext(ctx, `SELECT mm.mailbox_path, mm.uid_validity FROM mailbox_messages mm
            JOIN messages m ON m.id = mm.message_id
            WHERE mm.account_id = ? AND mm.mailbox_path = ? COLLATE NOCASE AND mm.uid = ? AND mm.uid_validity > 0
              AND m.is_deleted = 0 AND `+draftCopySQL("mm")+`
              AND NOT EXISTS (SELECT 1 FROM core_server_drafts s
                              WHERE s.account_id = mm.account_id AND s.mailbox_path = mm.mailbox_path COLLATE NOCASE
                                AND s.uid_validity = mm.uid_validity AND s.uid = mm.uid)
            ORDER BY mm.uid_validity DESC LIMIT 1`,
		draft.AccountID, *draft.ServerDraftMailboxID, *draft.ServerDraftUID).Scan(&path, &validity)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO core_server_drafts (draft_id, account_id, mailbox_path, uid_validity, uid)
            VALUES (?, ?, ?, ?, ?)`, draft.ID, draft.AccountID, path, validity, *draft.ServerDraftUID)
	return err
}

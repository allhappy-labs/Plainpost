//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"database/sql"
	"slices"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// threadDraftsSeed is one conversation of acc-d holding every kind of draft and the messages that only look like one.
const threadDraftsSeed = `
INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id, provider_identity, generation, mode_changed_at)
    VALUES ('acc-d', 'direct', NULL, NULL, NULL, NULL, 1, 1700000000);
INSERT INTO mailboxes (id, account_id, name, path, special_use, is_selectable) VALUES
    ('mbx-d-inbox', 'acc-d', 'Inbox', 'INBOX', '\Inbox', 1),
    ('mbx-d-drafts', 'acc-d', 'Drafts', 'Drafts', '\Drafts', 1),
    ('mbx-d-sent', 'acc-d', 'Sent', 'Sent', '\Sent', 1),
    ('mbx-d-notes', 'acc-d', 'drafts', 'Projects/drafts', NULL, 1);
INSERT INTO threads (id, account_id, subject_normalized, participant_emails)
    VALUES ('thr_d', 'acc-d', 'tacit', 'laski@example.com');
INSERT INTO messages (id, thread_id, account_id, from_email, subject, preview, body_text, smart_category, is_seen,
    mailbox_path, sent_at, rfc_message_id, in_reply_to, to_emails, cc_emails, bcc_emails) VALUES
    ('d1', 'thr_d', 'acc-d', 'laski@example.com', 'Tacit', 'Hello', 'Hello', 'primary', 1, 'INBOX', 1700000100, '<d1@x>', NULL, 'me@example.com', '', ''),
    ('d2', 'thr_d', 'acc-d', 'me@example.com', 'Re: Tacit', 'Plainpost draft', 'Guten Tag', 'primary', 1, 'Drafts', 1700000200, '<drf_local@plainpost.local>', '<d1@x>', 'laski@example.com', '', 'boss@example.com'),
    ('d3', 'thr_d', 'acc-d', 'me@example.com', 'Re: Tacit', 'Web draft', 'Half written', 'primary', 1, 'Drafts', 1700000300, '<web@mail.example>', '<d1@x>', 'laski@example.com', 'cc@example.com', ''),
    ('d4', 'thr_d', 'acc-d', 'me@example.com', 'Re: Tacit', 'Erasing', 'Old copy', 'primary', 1, 'Drafts', 1700000400, '<drf_old@plainpost.local>', '<d1@x>', 'laski@example.com', '', ''),
    ('d5', 'thr_d', 'acc-d', 'me@example.com', 'Re: Tacit', 'Sent to self', 'Sent', 'primary', 1, 'INBOX', 1700000500, '<d5@x>', '<d1@x>', 'me@example.com', '', ''),
    ('d6', 'thr_d', 'acc-d', 'me@example.com', 'Re: Tacit', 'Gmail draft', 'Gmail draft', 'primary', 1, '[Gmail]/Drafts', 1700000600, '<g@x>', '<d1@x>', 'laski@example.com', '', ''),
    ('d7', 'thr_d', 'acc-d', 'me@example.com', 'Re: Tacit', 'Project notes', 'Notes', 'primary', 1, 'Projects/drafts', 1700000700, '<d7@x>', '<d1@x>', 'laski@example.com', '', ''),
    ('d8', 'thr_d', 'acc-d', 'me@example.com', 'Re: Tacit', 'Flagged draft', 'Flagged', 'primary', 1, 'Archive', 1700000800, '<d8@x>', '<d1@x>', 'laski@example.com', '', ''),
    ('d9', 'thr_d', 'acc-d', 'laski@example.com', 'Re: Tacit', 'Reply', 'Reply', 'primary', 0, 'INBOX', 1700000900, '<d9@x>', '<d5@x>', 'me@example.com', '', '');
INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id, flags) VALUES
    ('acc-d', 'INBOX', 1, 1, 'd1', '\Seen'),
    ('acc-d', 'Drafts', 7, 10, 'd2', '\Seen \Draft'),
    ('acc-d', 'Drafts', 7, 11, 'd3', '\Seen'),
    ('acc-d', 'Drafts', 7, 12, 'd4', '\Draft'),
    ('acc-d', 'Drafts', 7, 13, 'd5', '\Draft'),
    ('acc-d', 'INBOX', 1, 5, 'd5', '\Seen'),
    ('acc-d', '[Gmail]/Drafts', 3, 20, 'd6', ''),
    ('acc-d', 'Projects/drafts', 4, 30, 'd7', ''),
    ('acc-d', 'Archive', 5, 40, 'd8', '\Seen \Draft'),
    ('acc-d', 'INBOX', 1, 9, 'd9', '');
INSERT INTO drafts (id, payload_json, owner_account_id, ownership_kind)
    VALUES ('drf_local', '{"id":"drf_local","accountID":"acc-d"}', 'acc-d', 'account');
INSERT INTO core_mutations (id, kind, account_id, idempotency_key, payload_json, state, available_at, created_at, updated_at)
    VALUES ('mut_1', 'serverDraftErase', 'acc-d', 'server-draft-erase:acc-d:Drafts:7:12', '{}', 'queued', 0, 0, 0);
`

func threadDraftsStore(t *testing.T) *DB {
	t.Helper()
	db := openStore(t, t.TempDir(), store.Writer)
	if err := db.Update(context.Background(), func(tx *sql.Tx) error {
		return execAppScript(context.Background(), tx, threadDraftsSeed)
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	return db
}

// A conversation's drafts are not its messages: a message whose every copy is a draft (in \Drafts, a folder named
// Drafts that has no role, or flagged \Draft) is left out, unless it is the one opened. They come back as the
// conversation's drafts instead, oldest first, each with the copy a reply takes over and the draft here that owns it;
// one being erased is neither shown nor offered.
func TestThreadDetailLeavesDraftsOut(t *testing.T) {
	db := threadDraftsStore(t)
	ctx := context.Background()
	messages, err := db.ThreadDetail(ctx, "d1", store.AllAccounts())
	if err != nil {
		t.Fatal(err)
	}
	// d5 has an Inbox copy too, d7 is in a folder merely named drafts, d6 is in a folder named as Gmail names Drafts
	// in an account whose Drafts is elsewhere (a Gmail label "Drafts"): all three are mail.
	if got := summaryIDs(messages); !slices.Equal(got, []string{"d1", "d5", "d6", "d7", "d9"}) {
		t.Errorf("messages: %v", got)
	}
	withDrafts, drafts, err := db.ThreadDetailWithDrafts(ctx, "d9", store.AllAccounts())
	if err != nil {
		t.Fatal(err)
	}
	if got := summaryIDs(withDrafts); !slices.Equal(got, []string{"d1", "d5", "d6", "d7", "d9"}) {
		t.Errorf("messages with drafts: %v", got)
	}
	type offered struct {
		id, path string
		uid      int64
		draftID  string
	}
	var got []offered
	for _, draft := range drafts {
		owner := ""
		if draft.DraftID != nil {
			owner = *draft.DraftID
		}
		if draft.AccountID != "acc-d" {
			t.Errorf("%s: account %q", draft.Message.ID, draft.AccountID)
		}
		got = append(got, offered{draft.Message.ID, draft.MailboxPath, draft.UID, owner})
	}
	want := []offered{{"d2", "Drafts", 10, "drf_local"}, {"d3", "Drafts", 11, ""}, {"d8", "Archive", 40, ""}}
	if !slices.Equal(got, want) {
		t.Errorf("drafts: %+v, want %+v", got, want)
	}
	// Each draft is read whole, Bcc too, so a reply can continue it.
	if len(drafts) > 0 && (drafts[0].Message.Body != "Guten Tag" || !slices.Equal(drafts[0].Message.Bcc, []string{"boss@example.com"}) ||
		drafts[0].Message.InReplyTo == nil || *drafts[0].Message.InReplyTo != "<d1@x>") {
		t.Errorf("d2 = %+v", drafts[0].Message)
	}
	if len(drafts) > 1 && !slices.Equal(drafts[1].Message.Cc, []string{"cc@example.com"}) {
		t.Errorf("d3 = %+v", drafts[1].Message)
	}

	// Opened itself (from Drafts), a draft is shown, and isn't offered as well.
	opened, drafts, err := db.ThreadDetailWithDrafts(ctx, "d3", store.AllAccounts())
	if err != nil {
		t.Fatal(err)
	}
	if got := summaryIDs(opened); !slices.Equal(got, []string{"d1", "d3", "d5", "d6", "d7", "d9"}) {
		t.Errorf("opened draft: %v", got)
	}
	for _, draft := range drafts {
		if draft.Message.ID == "d3" {
			t.Error("the opened draft is offered too")
		}
	}
	// Outside the scope there is nothing, drafts included.
	if messages, drafts, err := db.ThreadDetailWithDrafts(ctx, "d1", store.OnlyAccounts("acc-x")); err != nil || len(messages)+len(drafts) != 0 {
		t.Errorf("outside the scope: %v %v %v", summaryIDs(messages), drafts, err)
	}
}

// The copy a draft here appended is that draft's (core_server_drafts), whatever its Message-ID.
func TestThreadDraftOwnedByItsRecordedCopy(t *testing.T) {
	db := threadDraftsStore(t)
	ctx := context.Background()
	if err := db.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO core_server_drafts (draft_id, account_id, mailbox_path, uid_validity, uid)
            VALUES ('drf_web', 'acc-d', 'Drafts', 7, 11)`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	_, drafts, err := db.ThreadDetailWithDrafts(ctx, "d1", store.AllAccounts())
	if err != nil {
		t.Fatal(err)
	}
	for _, draft := range drafts {
		if draft.Message.ID == "d3" && (draft.DraftID == nil || *draft.DraftID != "drf_web") {
			t.Errorf("d3's owner: %v", draft.DraftID)
		}
	}
}

// An account with no folder marked \Drafts (a Node mirror's folders have no rows) has its drafts in the folder
// providers name Drafts; an unflagged copy there is a draft all the same.
func TestThreadDraftsByNameOnlyWithoutADraftsFolder(t *testing.T) {
	db := openStore(t, t.TempDir(), store.Writer)
	ctx := context.Background()
	if err := db.Update(ctx, func(tx *sql.Tx) error {
		err := execAppScript(ctx, tx, `
INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id, provider_identity, generation, mode_changed_at)
    VALUES ('acc-m', 'direct', NULL, NULL, NULL, NULL, 1, 1700000000);
INSERT INTO threads (id, account_id, subject_normalized, participant_emails)
    VALUES ('thr_m', 'acc-m', 'plan', 'ana@example.com');
INSERT INTO messages (id, thread_id, account_id, from_email, subject, preview, body_text, smart_category, is_seen,
    mailbox_path, sent_at, rfc_message_id, in_reply_to, to_emails, cc_emails, bcc_emails) VALUES
    ('m1', 'thr_m', 'acc-m', 'ana@example.com', 'Plan', 'Hi', 'Hi', 'primary', 1, 'INBOX', 1700000100, '<m1@x>', NULL, 'me@example.com', '', ''),
    ('m2', 'thr_m', 'acc-m', 'me@example.com', 'Re: Plan', 'Draft', 'Draft', 'primary', 1, '[Gmail]/Drafts', 1700000200, '<m2@x>', '<m1@x>', 'ana@example.com', '', '');
INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id, flags) VALUES
    ('acc-m', 'INBOX', 1, 1, 'm1', '\Seen'),
    ('acc-m', '[Gmail]/Drafts', 2, 5, 'm2', '');`)
		return err
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	messages, drafts, err := db.ThreadDetailWithDrafts(ctx, "m1", store.AllAccounts())
	if err != nil {
		t.Fatal(err)
	}
	if got := summaryIDs(messages); !slices.Equal(got, []string{"m1"}) {
		t.Errorf("messages: %v", got)
	}
	if len(drafts) != 1 || drafts[0].Message.ID != "m2" {
		t.Errorf("drafts: %+v", drafts)
	}
}

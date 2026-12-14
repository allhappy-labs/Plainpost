package sqlite

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// A sentCopyAppend row carries the sent message's bytes (up to the size of a send) only while it may still run: a
// row that ends, however it ends, keeps its IDs and drops the bytes, and its account's removal takes the row.
func TestASentCopyRowsBytesGoWhenItEnds(t *testing.T) {
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	enqueue := func(id string) Mutation {
		t.Helper()
		row, _, err := db.EnqueueMutation(ctx, Mutation{Kind: MutationSentCopy, AccountID: "acc-1", MessageID: id,
			IdempotencyKey: "sent-copy:" + id, PayloadJSON: `{"messageID":"` + id + `","sentMailbox":"Sent","mime":"QUJD"}`,
			MaxAttempts: 10, AvailableAt: TimeSeconds(time.Unix(0, 0))}, false)
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	payload := func(id string) string {
		t.Helper()
		var out string
		if err := db.db.QueryRow(`SELECT payload_json FROM core_mutations WHERE id = ?`, id).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	queued := enqueue("m-queued")
	completed := enqueue("m-completed")
	failed := enqueue("m-failed")
	cancelled := enqueue("m-cancelled")
	if err := db.FinishMutation(ctx, completed.ID, MutationCompleted, ""); err != nil {
		t.Fatal(err)
	}
	if err := db.FinishMutation(ctx, failed.ID, MutationFailed, "refused"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(`UPDATE core_mutations SET state = 'cancelled' WHERE id = ?`, cancelled.ID); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload(queued.ID), `"mime"`) {
		t.Fatal("a queued row lost its bytes")
	}
	for _, row := range []Mutation{completed, failed, cancelled} {
		if got := payload(row.ID); strings.Contains(got, `"mime"`) || !strings.Contains(got, row.MessageID) {
			t.Fatalf("%s kept %s", row.MessageID, got)
		}
	}
	if _, err := purge(t, db, "acc-1", nil); err != nil {
		t.Fatal(err)
	}
	if n := mmScalar[int](t, db, `SELECT count(*) FROM core_mutations WHERE kind = 'sentCopyAppend'`); n != 0 {
		t.Fatalf("%d rows outlived their account", n)
	}
}

// The server's copy can be in Sent before the local one is recorded (a sync, or the Node mirror, got there first):
// it is what went out, so RecordSent leaves it as it is (no local key beside it) and still makes its transitions.
func TestRecordSentLeavesAServerCopyAlreadyInSent(t *testing.T) {
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	draft := DraftRecord{ID: "d-held", AccountID: threadAccount, From: "me@example.com", To: []string{"ann@example.com"},
		Subject: "Plans", BodyPlain: "local"}
	server := threadMessage(5, "<d-held@plainpost.local>", "", nil, "me@example.com")
	server.ID = "msg_sent_held"
	if _, err := db.CommitSyncPage(ctx, store.SyncPageCommit{AccountID: threadAccount, MailboxPath: "Sent", UIDValidity: 9,
		Messages: []store.IncomingMessage{server}, Cursor: store.MailboxSyncCursor{UIDValidity: 9}}, nil); err != nil {
		t.Fatal(err)
	}
	local := sentCopyOf(draft)
	local.Subject = "Local subject"
	if _, err := db.RecordSent(ctx, SentRecord{Draft: draft, Copy: local, MessageID: server.ID, SentMailbox: "Sent"}, time.Unix(1_800_000_000, 0)); err != nil {
		t.Fatal(err)
	}
	if subject := mmScalar[string](t, db, `SELECT subject FROM messages WHERE id = ?`, server.ID); subject != server.Subject {
		t.Fatalf("subject %q, want the server copy's", subject)
	}
	if n := mmScalar[int](t, db, `SELECT count(*) FROM mailbox_messages WHERE message_id = ?`, server.ID); n != 1 {
		t.Fatalf("%d memberships", n)
	}
}

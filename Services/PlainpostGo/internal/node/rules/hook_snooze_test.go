package rules

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type fakeSnoozeReturns struct {
	returned map[string]bool
	err      error
	asked    [][]string
}

func (f *fakeSnoozeReturns) ReturnedBySnooze(_ context.Context, _ pgx.Tx, _ identity.AccountID, ids []string) (map[string]bool, error) {
	f.asked = append(f.asked, ids)
	if f.err != nil {
		return nil, f.err
	}
	result := map[string]bool{}
	for _, id := range ids {
		if f.returned[id] {
			result[id] = true
		}
	}
	return result, nil
}

// A conversation snoozed before a block rule existed comes back to the Inbox: the rule leaves
// it alone (snooze spec §4.4: rules don't run on return), while new mail from the same sender
// is still junked and silenced.
func TestHookLeavesMailThatSnoozeReturnsAlone(t *testing.T) {
	store := &fakeHookStore{identity: "me@work.example", records: [][]byte{blockRecord}}
	snoozed := &fakeSnoozeReturns{returned: map[string]bool{"<back@x>": true}}
	hook := Hook{Store: store, Snoozed: snoozed}
	messages := []ingest.InboundMessage{
		{AccountID: testAccount, MailboxID: testLogical, MessageID: "m-back", RFCMessageID: "<back@x>", From: "bob@x.com", InInbox: true},
		{AccountID: testAccount, MailboxID: testLogical, MessageID: "m-new", RFCMessageID: "<new@x>", From: "bob@x.com", InInbox: true},
		{AccountID: testAccount, MailboxID: testLogical, MessageID: "m-bare", From: "bob@x.com", InInbox: true}, // no Message-ID: never asked about
	}
	effects, err := hook.OnInbound(context.Background(), nil, messages)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range store.inserted {
		if row.MessageID == "m-back" {
			t.Fatalf("a returned message got a rule action: %#v", row)
		}
	}
	if effects.SuppressNotification["m-back"] || !effects.SuppressNotification["m-new"] || !effects.SuppressNotification["m-bare"] {
		t.Fatalf("SuppressNotification = %v", effects.SuppressNotification)
	}
	if len(store.inserted) != 4 {
		t.Fatalf("inserted = %#v; want the two rows each for m-new and m-bare", store.inserted)
	}
	if len(snoozed.asked) != 1 || len(snoozed.asked[0]) != 2 {
		t.Fatalf("asked snooze about %v; want once, the two Message-IDs", snoozed.asked)
	}
}

// Accounts without rules never ask snooze anything, and an error reading it fails the hook
// (its savepoint rolls back; the notification path still checks the rules).
func TestHookAsksSnoozeOnlyWhenARuleCouldActAndReportsItsError(t *testing.T) {
	message := []ingest.InboundMessage{{AccountID: testAccount, MailboxID: testLogical, MessageID: "m1", RFCMessageID: "<m1@x>", From: "bob@x.com", InInbox: true}}
	snoozed := &fakeSnoozeReturns{}
	if _, err := (Hook{Store: &fakeHookStore{}, Snoozed: snoozed}).OnInbound(context.Background(), nil, message); err != nil || len(snoozed.asked) != 0 {
		t.Fatalf("no rules: %v, asked %v", err, snoozed.asked)
	}
	broken := &fakeSnoozeReturns{err: errors.New("database gone")}
	store := &fakeHookStore{identity: "me@work.example", records: [][]byte{blockRecord}}
	if _, err := (Hook{Store: store, Snoozed: broken}).OnInbound(context.Background(), nil, message); err == nil || len(store.inserted) != 0 {
		t.Fatalf("snooze unreadable: %v, inserted %v", err, store.inserted)
	}
}

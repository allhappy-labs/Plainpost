package rules

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type fakeHookStore struct {
	records    [][]byte
	identity   string
	inserted   []ActionRow
	decidedIDs map[string]bool // message IDs already decided
	decidedRFC map[string]bool // Message-ID headers already decided
	asked      []DecisionKey
}

func (s *fakeHookStore) RuleRecordsTx(context.Context, pgx.Tx, identity.AccountID) ([][]byte, error) {
	return s.records, nil
}
func (s *fakeHookStore) ProviderIdentityTx(context.Context, pgx.Tx, identity.AccountID, identity.LogicalMailboxID) (string, error) {
	return s.identity, nil
}
func (s *fakeHookStore) DecidedRuleMessagesTx(_ context.Context, _ pgx.Tx, _ identity.AccountID, _ identity.LogicalMailboxID, keys []DecisionKey) (map[string]bool, error) {
	s.asked = append(s.asked, keys...)
	decided := map[string]bool{}
	for _, key := range keys {
		if s.decidedIDs[key.MessageID] || (key.RFCMessageID != "" && s.decidedRFC[key.RFCMessageID]) {
			decided[key.MessageID] = true
		}
	}
	return decided, nil
}
func (s *fakeHookStore) InsertRuleActionsTx(_ context.Context, _ pgx.Tx, rows []ActionRow) error {
	s.inserted = append(s.inserted, rows...)
	return nil
}

const testAccount = "00000000-0000-0000-0000-000000000001"

var testLogical = identity.EncodeLogicalMailboxID(mustLogical([]byte("01234567890123456789012345678901")))

func mustLogical(raw []byte) identity.LogicalMailboxID {
	logical, err := identity.NewLogicalMailboxID(raw)
	if err != nil {
		panic(err)
	}
	return logical
}

var blockRecord = []byte(`{"kind":"mail_rule.v1","id":"block","name":"Blocked: bob@x.com","isEnabled":true,"scope":{"type":"account","accountID":"acc2_53a6bf8e3b928c568fb67a835c484ed6"},"conditions":[{"id":"c","field":"from","operator":"emailIs","value":"bob@x.com"}],"actions":["moveToJunk","suppressNotification"],"labelIDs":[],"createdAt":"2026-10-16T12:00:00Z","updatedAt":"2026-10-16T12:00:00Z"}`)

func TestHookJunksBlockedInboxMailAndSuppressesItsNotification(t *testing.T) {
	store := &fakeHookStore{
		identity: "me@work.example",
		records: [][]byte{
			blockRecord,
			[]byte(`{"kind":"mail_rule.v1","id":"broken","actions":["forward"]}`), // unreadable: skipped, never blocks the others
		},
	}
	hook := Hook{Store: store}
	messages := []ingest.InboundMessage{
		{AccountID: testAccount, MailboxID: testLogical, MessageID: "m-blocked", RFCMessageID: "<b@x.com>", From: "Bob@x.com", InInbox: true},
		{AccountID: testAccount, MailboxID: testLogical, MessageID: "m-friend", From: "amy@y.com", InInbox: true},
		{AccountID: testAccount, MailboxID: testLogical, MessageID: "m-sent", From: "bob@x.com", InInbox: false},
	}

	effects, err := hook.OnInbound(context.Background(), nil, messages)
	if err != nil {
		t.Fatal(err)
	}
	if hook.Name() != "rules" {
		t.Fatalf("Name() = %q", hook.Name())
	}
	if !effects.SuppressNotification["m-blocked"] || effects.SuppressNotification["m-friend"] || effects.SuppressNotification["m-sent"] {
		t.Fatalf("SuppressNotification = %v; want only m-blocked", effects.SuppressNotification)
	}
	if len(store.inserted) != 2 {
		t.Fatalf("inserted %d rows, want moveToJunk(pending)+suppressNotification(done): %#v", len(store.inserted), store.inserted)
	}
	for _, row := range store.inserted {
		want := StatePending
		if row.Action == ActionSuppressNotification {
			want = StateDone
		}
		if row.MessageID != "m-blocked" || row.RFCMessageID != "<b@x.com>" || row.State != want || len(row.RuleIDs) != 1 || row.RuleIDs[0] != "block" || row.RunID != "" {
			t.Fatalf("unexpected row %#v", row)
		}
	}
	if len(store.asked) != 2 {
		t.Fatalf("asked about %v; want the two Inbox messages only", store.asked)
	}

	again := &fakeHookStore{identity: store.identity, records: store.records}
	againEffects, err := (Hook{Store: again}).OnInbound(context.Background(), nil, messages)
	if err != nil || !reflect.DeepEqual(again.inserted, store.inserted) || !reflect.DeepEqual(againEffects, effects) {
		t.Fatalf("a retried transaction must produce the same rows: %#v, %v", again.inserted, err)
	}
}

// Mail a rule already acted on is never acted on again: not when Gmail adds the All
// Mail membership, not when the user moves it back from Junk (same message ID on
// Gmail, a new one on generic IMAP), so a rescued message stays in the Inbox. It
// still never notifies.
func TestHookNeverDecidesAgainForMailARuleAlreadyActedOn(t *testing.T) {
	store := &fakeHookStore{
		identity:   "me@work.example",
		records:    [][]byte{blockRecord},
		decidedIDs: map[string]bool{"m-gmail": true},
		decidedRFC: map[string]bool{"<rescued@x.com>": true},
	}
	messages := []ingest.InboundMessage{
		{AccountID: testAccount, MailboxID: testLogical, MessageID: "m-gmail", From: "bob@x.com", InInbox: true},
		{AccountID: testAccount, MailboxID: testLogical, MessageID: "m-generic-new-id", RFCMessageID: "<rescued@x.com>", From: "bob@x.com", InInbox: true},
		{AccountID: testAccount, MailboxID: testLogical, MessageID: "m-next", RFCMessageID: "<next@x.com>", From: "bob@x.com", InInbox: true},
	}
	effects, err := (Hook{Store: store}).OnInbound(context.Background(), nil, messages)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range store.inserted {
		if row.MessageID != "m-next" {
			t.Fatalf("a rescued message was decided again: %#v", row)
		}
	}
	if len(store.inserted) != 2 {
		t.Fatalf("the next message from the blocked sender: rows %#v", store.inserted)
	}
	// None of them notifies: a rescued copy of a blocked sender's mail stays silent too.
	for _, id := range []string{"m-gmail", "m-generic-new-id", "m-next"} {
		if !effects.SuppressNotification[id] {
			t.Fatalf("%s may notify: effects %v", id, effects.SuppressNotification)
		}
	}
}

func TestHookDoesNothingWithoutReadableEnabledRules(t *testing.T) {
	disabled := []byte(`{"kind":"mail_rule.v1","id":"off","name":"off","isEnabled":false,"scope":{"type":"allAccounts"},"conditions":[{"id":"c","field":"from","operator":"emailIs","value":"bob@x.com"}],"actions":[],"labelIDs":[],"createdAt":"2026-10-16T12:00:00Z","updatedAt":"2026-10-16T12:00:00Z"}`)
	store := &fakeHookStore{records: [][]byte{disabled, []byte(`not json`)}}
	messages := []ingest.InboundMessage{{AccountID: testAccount, MailboxID: testLogical, MessageID: "m", From: "bob@x.com", InInbox: true}}
	effects, err := (Hook{Store: store}).OnInbound(context.Background(), nil, messages)
	if err != nil || len(store.inserted) != 0 || len(store.asked) != 0 || len(effects.SuppressNotification) != 0 {
		t.Fatalf("no enabled rules: rows %#v, asked %v, effects %v, err %v", store.inserted, store.asked, effects, err)
	}
}

// An account-scoped rule runs only on the Node mailbox whose provider address is
// that account; an all-accounts rule runs on every Node mailbox.
func TestHookScopesRulesToTheMailboxProviderAccount(t *testing.T) {
	allAccounts := []byte(`{"kind":"mail_rule.v1","id":"all","name":"all","isEnabled":true,"scope":{"type":"allAccounts"},"conditions":[{"id":"c","field":"subject","operator":"contains","value":"news"}],"actions":["markAsRead","skipInbox"],"labelIDs":["label-1"],"createdAt":"2026-10-16T12:00:00Z","updatedAt":"2026-10-16T12:00:00Z"}`)
	messages := []ingest.InboundMessage{{AccountID: testAccount, MailboxID: testLogical, MessageID: "m", From: "bob@x.com", Subject: "Weekly NEWS", InInbox: true}}
	store := &fakeHookStore{identity: "someone-else@example.com", records: [][]byte{blockRecord, allAccounts}}
	effects, err := (Hook{Store: store}).OnInbound(context.Background(), nil, messages)
	if err != nil {
		t.Fatal(err)
	}
	var actions []Action
	for _, row := range store.inserted {
		actions = append(actions, row.Action)
		if !reflect.DeepEqual(row.RuleIDs, []string{"all"}) || row.State != StatePending {
			t.Fatalf("row %#v", row)
		}
	}
	if !reflect.DeepEqual(actions, []Action{ActionMarkAsRead, ActionSkipInbox}) || len(effects.SuppressNotification) != 0 {
		t.Fatalf("actions = %v, effects = %v; want the all-accounts rule only, and a notification", actions, effects.SuppressNotification)
	}
}

func TestHookSkipsRulesWhileTheTenantIsPaused(t *testing.T) {
	store := &fakeHookStore{identity: "me@work.example", records: [][]byte{threadRecord("threadIs", "root@x.com")}}
	messages := []ingest.InboundMessage{{AccountID: testAccount, MailboxID: testLogical, MessageID: "m", RFCMessageID: "<r@z.com>", InReplyTo: []string{"<root@x.com>"}, From: "new@y.com", InInbox: true}}
	hook := Hook{Store: store, Active: func(context.Context) (bool, error) { return false, nil }}
	effects, err := hook.OnInbound(context.Background(), nil, messages)
	if err != nil {
		t.Fatal(err)
	}
	if len(effects.SuppressNotification) != 0 || len(store.inserted) != 0 || len(store.asked) != 0 {
		t.Fatalf("a paused tenant's rules ran: %+v, inserted %v, asked %v", effects, store.inserted, store.asked)
	}
}

func TestHookRunsForAnActiveTenantBesideAPausedOne(t *testing.T) {
	store := &fakeHookStore{identity: "me@work.example", records: [][]byte{threadRecord("threadIs", "root@x.com")}}
	messages := []ingest.InboundMessage{{AccountID: testAccount, MailboxID: testLogical, MessageID: "m", RFCMessageID: "<r@z.com>", InReplyTo: []string{"<root@x.com>"}, From: "new@y.com", InInbox: true}}
	type key struct{}
	hook := Hook{Store: store, Active: func(ctx context.Context) (bool, error) { return ctx.Value(key{}) == "active", nil }}
	if _, err := hook.OnInbound(context.WithValue(context.Background(), key{}, "paused"), nil, messages); err != nil || len(store.inserted) != 0 {
		t.Fatalf("paused: %v, %v", err, store.inserted)
	}
	if _, err := hook.OnInbound(context.WithValue(context.Background(), key{}, "active"), nil, messages); err != nil || len(store.inserted) == 0 {
		t.Fatalf("active: %v, %v", err, store.inserted)
	}
}

func TestHookFailsTheBatchWhenLifecycleCannotBeRead(t *testing.T) {
	hook := Hook{Store: &fakeHookStore{}, Active: func(context.Context) (bool, error) { return false, errors.New("directory down") }}
	if _, err := hook.OnInbound(context.Background(), nil, nil); err == nil {
		t.Fatal("an unreadable lifecycle lets ingest commit without rules; it retries instead")
	}
}

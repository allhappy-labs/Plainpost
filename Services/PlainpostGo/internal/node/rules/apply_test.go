package rules

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type fakeApplyStore struct {
	requests   []ApplyRequest
	rule       []byte
	identities []MailboxIdentity
	inbox      map[identity.LogicalMailboxID][]Envelope
	recorded   map[string][]ActionRow
	ruleIDs    map[string]string
	olderThan  time.Time
}

func (s *fakeApplyStore) PendingApplyRequests(_ context.Context, _ identity.AccountID, olderThan time.Time, _ int) ([]ApplyRequest, error) {
	s.olderThan = olderThan
	return s.requests, nil
}
func (s *fakeApplyStore) RuleRecord(context.Context, identity.AccountID, string) ([]byte, bool, error) {
	return s.rule, s.rule != nil, nil
}
func (s *fakeApplyStore) MailboxIdentities(context.Context, identity.AccountID) ([]MailboxIdentity, error) {
	return s.identities, nil
}
func (s *fakeApplyStore) InboxEnvelopes(_ context.Context, _ identity.AccountID, logical identity.LogicalMailboxID, _ int) ([]Envelope, error) {
	return s.inbox[logical], nil
}
func (s *fakeApplyStore) RecordRuleRun(_ context.Context, _ identity.AccountID, runID, ruleID string, rows []ActionRow) error {
	s.recorded[runID] = rows
	s.ruleIDs[runID] = ruleID
	return nil
}

var (
	workLogical     = mustLogical([]byte("01234567890123456789012345678901"))
	personalLogical = mustLogical([]byte("abcdefghijabcdefghijabcdefghijab"))
)

func applyStore(rule string, requests ...ApplyRequest) *fakeApplyStore {
	store := &fakeApplyStore{
		requests: requests,
		identities: []MailboxIdentity{
			{Logical: workLogical, ProviderIdentity: "me@work.example"},
			{Logical: personalLogical, ProviderIdentity: "me@personal.example"},
		},
		inbox: map[identity.LogicalMailboxID][]Envelope{
			workLogical: {
				{MessageID: "m-1", RFCMessageID: "<m-1@x.com>", Message: Message{From: "a@x.com"}},
				{MessageID: "m-2", Message: Message{From: "b@mail.x.com"}},
				{MessageID: "m-3", Message: Message{From: "c@y.com"}},
			},
			personalLogical: {
				{MessageID: "p-1", Message: Message{From: "d@x.com"}},
			},
		},
		recorded: map[string][]ActionRow{},
		ruleIDs:  map[string]string{},
	}
	if rule != "" {
		store.rule = []byte(rule)
	}
	return store
}

func applyRequest(runID, ruleID string) ApplyRequest {
	return ApplyRequest{RunID: runID, Payload: []byte(`{"kind":"mail_rule_apply.v1","runID":"` + runID + `","ruleID":"` + ruleID + `","requestedAt":"2026-10-16T12:00:00Z"}`)}
}

const allAccountsBlock = `{"kind":"mail_rule.v1","id":"block","name":"Blocked: x.com","isEnabled":true,"scope":{"type":"allAccounts"},"conditions":[{"id":"c","field":"from","operator":"domainIs","value":"x.com"}],"actions":["moveToJunk","suppressNotification"],"labelIDs":[],"createdAt":"2026-10-16T12:00:00Z","updatedAt":"2026-10-16T12:00:00Z"}`

func TestApplyRequestsQueueJunkMovesForMatchingInboxMailOnly(t *testing.T) {
	store := applyStore(allAccountsBlock, applyRequest("run-1", "block"))
	now := time.Date(2026, 10, 16, 12, 1, 0, 0, time.UTC)
	if err := ProcessApplyRequests(context.Background(), identity.AccountID{1}, store, now); err != nil {
		t.Fatal(err)
	}
	if !store.olderThan.Equal(now.Add(-ApplyGrace)) {
		t.Errorf("requests younger than %v must wait for Undo", ApplyGrace)
	}
	rows := store.recorded["run-1"]
	want := []struct {
		logical identity.LogicalMailboxID
		id, rfc string
	}{{workLogical, "m-1", "<m-1@x.com>"}, {workLogical, "m-2", ""}, {personalLogical, "p-1", ""}}
	if len(rows) != len(want) {
		t.Fatalf("rows = %#v; want Junk moves for m-1, m-2 and p-1 only, no notification rows", rows)
	}
	for index, row := range rows {
		if row.Action != ActionMoveToJunk || row.RunID != "run-1" || row.State != StatePending || row.Logical != want[index].logical ||
			row.MessageID != want[index].id || row.RFCMessageID != want[index].rfc || len(row.RuleIDs) != 1 || row.RuleIDs[0] != "block" {
			t.Errorf("row %d = %#v", index, row)
		}
	}
	if store.ruleIDs["run-1"] != "block" {
		t.Errorf("run recorded for rule %q", store.ruleIDs["run-1"])
	}
}

func TestAnAccountScopedApplyRequestTouchesOnlyThatAccountsInbox(t *testing.T) {
	scoped := `{"kind":"mail_rule.v1","id":"block","name":"Blocked: x.com","isEnabled":true,"scope":{"type":"account","accountID":"acc2_a34228065c08c33a7fec54834937592d"},"conditions":[{"id":"c","field":"from","operator":"domainIs","value":"x.com"}],"actions":["moveToJunk","suppressNotification"],"labelIDs":[],"createdAt":"2026-10-16T12:00:00Z","updatedAt":"2026-10-16T12:00:00Z"}`
	store := applyStore(scoped, applyRequest("run-1", "block"))
	if err := ProcessApplyRequests(context.Background(), identity.AccountID{1}, store, time.Now()); err != nil {
		t.Fatal(err)
	}
	if rows := store.recorded["run-1"]; len(rows) != 1 || rows[0].MessageID != "p-1" || rows[0].Logical != personalLogical {
		t.Fatalf("rows = %#v; want only the personal account's message", rows)
	}
}

// A request can reach the Node before its rule (the rule's push failed and is retried):
// it stays open for MissingRuleWait after it arrived, then is closed.
func TestAnApplyRequestWaitsForItsRuleForABoundedTime(t *testing.T) {
	arrived := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	request := applyRequest("run-early", "block")
	request.ArrivedAt = arrived
	store := applyStore("", request)
	if err := ProcessApplyRequests(context.Background(), identity.AccountID{1}, store, arrived.Add(MissingRuleWait-time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.recorded["run-early"]; ok {
		t.Fatal("a request whose rule may still be on its way was closed")
	}
	store.rule = []byte(allAccountsBlock) // the rule arrives
	if err := ProcessApplyRequests(context.Background(), identity.AccountID{1}, store, arrived.Add(MissingRuleWait-time.Second)); err != nil {
		t.Fatal(err)
	}
	if rows := store.recorded["run-early"]; len(rows) != 3 {
		t.Fatalf("rows = %#v; want the run once its rule arrived", rows)
	}

	late := applyRequest("run-late", "gone")
	late.ArrivedAt = arrived
	store = applyStore("", late)
	if err := ProcessApplyRequests(context.Background(), identity.AccountID{1}, store, arrived.Add(MissingRuleWait)); err != nil {
		t.Fatal(err)
	}
	if rows, ok := store.recorded["run-late"]; !ok || len(rows) != 0 {
		t.Fatalf("recorded = %#v, %v; a rule still missing after the wait closes the request", rows, ok)
	}
}

func TestAnApplyRequestForADeletedRuleIsClosedWithNothingToDo(t *testing.T) {
	store := applyStore("", applyRequest("run-2", "gone"))
	if err := ProcessApplyRequests(context.Background(), identity.AccountID{1}, store, time.Now()); err != nil {
		t.Fatal(err)
	}
	if rows, ok := store.recorded["run-2"]; !ok || len(rows) != 0 {
		t.Fatalf("recorded = %#v, %v; want an empty run so it isn't retried", rows, ok)
	}
}

func TestAnUnreadableApplyRequestOrRuleIsClosedWithNothingToDo(t *testing.T) {
	store := applyStore(`{"kind":"mail_rule.v1","id":"block"}`,
		ApplyRequest{RunID: "run-3", Payload: []byte(`not json`)},
		ApplyRequest{RunID: "run-4", Payload: []byte(`{"kind":"mail_rule_apply.v1","runID":"another-run","ruleID":"block"}`)},
		applyRequest("run-5", "block"), // the rule record is one this Node can't read
	)
	if err := ProcessApplyRequests(context.Background(), identity.AccountID{1}, store, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, run := range []string{"run-3", "run-4", "run-5"} {
		if rows, ok := store.recorded[run]; !ok || len(rows) != 0 {
			t.Errorf("%s: recorded = %#v, %v; want closed with nothing to do", run, rows, ok)
		}
	}
}

func TestAnApplyRequestForADisabledRuleMovesNothing(t *testing.T) {
	disabled := `{"kind":"mail_rule.v1","id":"block","name":"Blocked: x.com","isEnabled":false,"scope":{"type":"allAccounts"},"conditions":[{"id":"c","field":"from","operator":"domainIs","value":"x.com"}],"actions":["moveToJunk","suppressNotification"],"labelIDs":[],"createdAt":"2026-10-16T12:00:00Z","updatedAt":"2026-10-16T12:00:00Z"}`
	store := applyStore(disabled, applyRequest("run-6", "block"))
	if err := ProcessApplyRequests(context.Background(), identity.AccountID{1}, store, time.Now()); err != nil {
		t.Fatal(err)
	}
	if rows, ok := store.recorded["run-6"]; !ok || len(rows) != 0 {
		t.Fatalf("recorded = %#v, %v; a rule turned off since the request moves nothing", rows, ok)
	}
}

// Existing-mail runs see each envelope's thread headers, so a thread rule finds the
// conversation's Inbox mail: the root, and replies by In-Reply-To or References.
func TestApplyRequestsMatchThreadRulesByEnvelopeHeaders(t *testing.T) {
	store := applyStore(string(threadRecord("threadIs", "root@x.com")), applyRequest("run-t", "mute"))
	store.inbox = map[identity.LogicalMailboxID][]Envelope{
		workLogical: {
			{MessageID: "m-root", RFCMessageID: "<root@x.com>", Message: Message{From: "a@x.com", RFCMessageID: "<root@x.com>"}},
			{MessageID: "m-reply", Message: Message{From: "b@y.com", InReplyTo: []string{"<root@x.com>"}}},
			{MessageID: "m-later", Message: Message{From: "c@y.com", References: []string{"<ROOT@x.com>", "<r1@y.com>"}}},
			{MessageID: "m-other", Message: Message{From: "a@x.com", RFCMessageID: "<other@x.com>"}},
		},
	}
	if err := ProcessApplyRequests(context.Background(), identity.AccountID{1}, store, time.Date(2026, 10, 16, 12, 1, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, row := range store.recorded["run-t"] {
		if row.Action == ActionSkipInbox {
			ids = append(ids, row.MessageID)
		}
	}
	if want := []string{"m-root", "m-reply", "m-later"}; !slices.Equal(ids, want) {
		t.Fatalf("skipInbox rows for %v; want %v", ids, want)
	}
}

package actions

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/mailactionsv1"
)

// Fakes of the executor's ports: messages by ID, every change confirmed at once unless fail names it.
type fakeStore struct {
	messages map[string]sqlite.ActionTargetState
	sources  map[string]sqlite.AccountMailSource
	claims   *claims
	fences   *[]*sqlite.SourceFence
	undo     map[string]*sqlite.UndoEntry
	intents  map[string]*sqlite.MailIntentRecord
	grants   map[string]*sqlite.AgentGrantRecord
	// revokeOnClaim revokes a grant between its load and its claim (a revoke racing a signed request).
	revokeOnClaim *float64
}

func (s fakeStore) AgentGrant(_ context.Context, id string) (*sqlite.AgentGrantRecord, error) {
	if g := s.grants[id]; g != nil {
		copied := *g
		return &copied, nil
	}
	return nil, nil
}

// ClaimAgentGrantSequence is the store's rule over the map (the store's own test pins the table).
func (s fakeStore) ClaimAgentGrantSequence(_ context.Context, id string, sequence int64, now float64) (sqlite.AgentGrantRecord, error) {
	g := s.grants[id]
	switch {
	case g == nil:
		return sqlite.AgentGrantRecord{}, sqlite.ErrAgentGrantNotFound
	case sequence <= g.LastSequence:
		return sqlite.AgentGrantRecord{}, sqlite.ErrAgentSequenceReplayed
	}
	g.LastSequence, g.LastUsedAt = sequence, &now
	if s.revokeOnClaim != nil {
		g.RevokedAt = s.revokeOnClaim
	}
	return *g, nil
}

// claims is ClaimActionRequest's rule over maps (the store's own test pins the table).
type claims struct {
	keys   map[string]string
	tokens map[string]string
}

func (s fakeStore) ClaimActionRequest(_ context.Context, c sqlite.ActionRequestClaim) error {
	if c.TokenHash != "" {
		if key, ok := s.claims.tokens[c.TokenHash]; ok && key != c.IdempotencyKey {
			return sqlite.ErrActionTokenSpent
		}
	}
	if print, ok := s.claims.keys[c.IdempotencyKey]; ok && print != c.Fingerprint {
		return sqlite.ErrActionKeyReused
	}
	s.claims.keys[c.IdempotencyKey] = c.Fingerprint
	if c.TokenHash != "" {
		s.claims.tokens[c.TokenHash] = c.IdempotencyKey
	}
	return nil
}

func (s fakeStore) UndoEntryByID(_ context.Context, id string) (*sqlite.UndoEntry, error) {
	return s.undo[id], nil
}

func (s fakeStore) ActionTargetStates(_ context.Context, ids []string) ([]sqlite.ActionTargetState, error) {
	var out []sqlite.ActionTargetState
	for _, id := range ids {
		if m, ok := s.messages[id]; ok {
			out = append(out, m)
		}
	}
	return out, nil
}

func (s fakeStore) AccountMailSourceOf(_ context.Context, account string) (sqlite.AccountMailSource, error) {
	if source, ok := s.sources[account]; ok {
		return source, nil
	}
	return sqlite.AccountMailSource{AccountID: account, Kind: "direct"}, nil
}

func (s fakeStore) MailIntent(_ context.Context, operationID string) (*sqlite.MailIntentRecord, error) {
	return s.intents[operationID], nil
}

func (s fakeStore) SetUserLabelFenced(_ context.Context, _, _ string, _ bool, fence *sqlite.SourceFence) (int64, error) {
	*s.fences = append(*s.fences, fence)
	return 1, nil
}

type fakeRouter struct {
	noBulk
	fail    map[string]error
	calls   []string
	undoers []string
	// titles: each undoable intent's undo title, in order.
	titles []string
}

// The fake router takes no bulk intents: every target goes per message (the bulk path is the router's, tested
// through ffi's PerformAction with a real router).
type noBulk struct{}

func (noBulk) BulkEligible(context.Context, string, sqlite.MailIntentKind, int) bool { return false }

func (noBulk) PerformBulkIntent(context.Context, router.BulkIntent) (router.BulkDispatch, error) {
	return router.BulkDispatch{}, router.ErrNotBulk
}

func (r *fakeRouter) Undo(_ context.Context, entryID string, actor *string) ([]router.UndoStep, error) {
	r.undoers = append(r.undoers, *actor)
	return []router.UndoStep{{OperationID: "op-1", Inverse: "inv-1"}}, nil
}

func (r *fakeRouter) PerformIntentWith(_ context.Context, kind sqlite.MailIntentKind, id string, folder *string, o router.IntentOptions) (router.Dispatch, error) {
	r.calls = append(r.calls, string(kind)+" "+id)
	if o.Undo {
		r.titles = append(r.titles, o.UndoTitle)
	}
	if err := r.fail[id]; err != nil {
		return router.Dispatch{}, err
	}
	return router.Dispatch{OperationID: o.OperationID, Outcome: router.OutcomeConfirmed}, nil
}

type fakeFolders map[string]device.AccountRoles

func (f fakeFolders) Roles(_ context.Context, account string) (device.AccountRoles, error) {
	return f[account], nil
}

// trashNames are the folders the fake reads as Trash beside each account's own (the device's name rank).
var trashNames = map[string]bool{"Trash": true, "Deleted Items": true, "[Gmail]/Trash": true}

func (f fakeFolders) IsTrash(_ context.Context, account, path string) (bool, bool, error) {
	roles := f[account]
	if !roles.Listed {
		return false, false, nil
	}
	return path == roles.Trash || trashNames[path], true, nil
}
func (fakeFolders) SpamDestination(context.Context, string, bool) (string, error) {
	return "", errors.New("This account has no Junk folder")
}

const (
	key      = "5f0c2a6e-8b1d-4c3e-9a7f-1e2d3c4b5a69"
	otherKey = "6a1d3b7f-9c2e-4d4f-8b80-2f3e4d5c6b7a"
	thirdKey = "7b2e4c80-ad3f-4e50-9c91-3f4e5d6c7b8a"
)

func newFake(now *time.Time, fail map[string]error) (*Executor, *fakeRouter) {
	store := fakeStore{messages: map[string]sqlite.ActionTargetState{
		"a1": {ID: "a1", AccountID: "acc-a", Mailbox: "INBOX"},
		"a2": {ID: "a2", AccountID: "acc-a", Mailbox: "Work"},
		"b1": {ID: "b1", AccountID: "acc-b", Mailbox: "INBOX"},
	}}
	store.claims = &claims{keys: map[string]string{}, tokens: map[string]string{}}
	store.fences = &[]*sqlite.SourceFence{}
	store.sources = map[string]sqlite.AccountMailSource{}
	store.undo = map[string]*sqlite.UndoEntry{}
	store.intents = map[string]*sqlite.MailIntentRecord{}
	store.grants = map[string]*sqlite.AgentGrantRecord{}
	store.messages["c1"] = sqlite.ActionTargetState{ID: "c1", AccountID: "acc-c", Mailbox: "INBOX"}
	r := &fakeRouter{fail: fail}
	folders := fakeFolders{"acc-a": {Inbox: "INBOX", Archive: "Archive", Trash: "Trash", Listed: true},
		"acc-b": {Inbox: "INBOX", Archive: "[Gmail]/All Mail", Trash: "[Gmail]/Trash", Listed: true},
		"acc-c": {Inbox: "INBOX"}} // never synced: no cached mailboxes
	return New(Config{Store: store, Router: r, Folders: folders, Now: func() time.Time { return *now }}), r
}

func archive(ids ...string) mailactionsv1.Action {
	return mailactionsv1.Action{Archive: &mailactionsv1.Archive{MessageIDs: ids}}
}

func human() api.ActionActor { return api.ActionActor{Origin: api.ActionActorOriginHuman} }

// An archive over two accounts undoes each account's copies to the folders they left, each with its own Archive.
func TestPerformInvertsPerAccount(t *testing.T) {
	now := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	e, r := newFake(&now, nil)
	result, err := e.Perform(context.Background(), api.PerformAction{Action: archive("a1", "b1", "a2"), Actor: human(),
		Context: api.ActionContext{Attended: true}, IdempotencyKey: key})
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != api.ActionResultStatusDone || len(r.calls) != 3 {
		t.Fatalf("result %+v, calls %v", result, r.calls)
	}
	got, _ := json.Marshal(result.Undo.Actions)
	want := `[{"kind":"mail.move","messageIDs":["a1"],"destination":"INBOX","shownIn":"Archive"},` +
		`{"kind":"mail.move","messageIDs":["a2"],"destination":"Work","shownIn":"Archive"},` +
		`{"kind":"mail.move","messageIDs":["b1"],"destination":"INBOX","shownIn":"[Gmail]/All Mail"}]`
	if string(got) != want {
		t.Fatalf("inverse %s\nwant %s", got, want)
	}
	if result.Undo.ExpiresAt != seconds(now.Add(600*time.Second)) || result.Undo.UndoEntryID != nil {
		t.Fatalf("undo %+v", result.Undo)
	}
}

// A target the router refuses fails on its own (partial), and leaves the inverse; all failing is failed.
func TestPerformComposesItsStatus(t *testing.T) {
	now := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	e, _ := newFake(&now, map[string]error{"a2": errors.New("Couldn't move to Archive: the folder no longer exists.")})
	result, err := e.Perform(context.Background(), api.PerformAction{Action: archive("a1", "a2"), Actor: human(),
		Context: api.ActionContext{Attended: true}, IdempotencyKey: key})
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != api.ActionResultStatusPartial || result.Targets[1].Outcome != api.ActionTargetResultOutcomeFailed ||
		*result.Targets[1].Failure != "Couldn't move to Archive: the folder no longer exists." || len(result.Undo.Actions) != 1 {
		t.Fatalf("result %+v", result)
	}
	spam, err := e.Perform(context.Background(), api.PerformAction{Action: mailactionsv1.Action{Spam: &mailactionsv1.Spam{MessageIDs: []string{"a1"}}},
		Actor: human(), Context: api.ActionContext{Attended: true}, IdempotencyKey: otherKey})
	if err != nil || spam.Status != api.ActionResultStatusFailed || spam.Undo != nil || *spam.Targets[0].Failure != "This account has no Junk folder" {
		t.Fatalf("spam %+v, %v", spam, err)
	}
}

// A card's token answers only within its 10 minutes.
func TestConfirmationTokenExpires(t *testing.T) {
	now := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	e, r := newFake(&now, nil)
	agent := api.ActionActor{Origin: api.ActionActorOriginAgent}
	trash := mailactionsv1.Action{Trash: &mailactionsv1.Trash{MessageIDs: []string{"a1"}}}
	asked, err := e.Perform(context.Background(), api.PerformAction{Action: trash, Actor: agent, Context: api.ActionContext{Attended: true}, IdempotencyKey: key})
	if err != nil || asked.Status != api.ActionResultStatusNeedsConfirmation || *asked.ConfirmationExpiresAt != seconds(now.Add(10*time.Minute)) {
		t.Fatalf("asked %+v, %v", asked, err)
	}
	now = now.Add(10 * time.Minute)
	late, err := e.Perform(context.Background(), api.PerformAction{Action: trash, Actor: agent, Context: api.ActionContext{Attended: true}, IdempotencyKey: key,
		Approval: &api.ActionApproval{ConfirmationToken: *asked.ConfirmationToken}})
	if err != nil || late.Status != api.ActionResultStatusDenied || *late.Reason != ReasonConfirmationExpired || len(r.calls) != 0 {
		t.Fatalf("late %+v, %v, calls %v", late, err, r.calls)
	}
	other := New(Config{Store: e.cfg.Store, Router: r, Folders: e.cfg.Folders, Now: e.cfg.Now})
	if reason, _ := other.checkToken(*asked.ConfirmationToken, trash, agent, now.Add(-time.Minute)); reason != ReasonConfirmationInvalid {
		t.Fatalf("another core's key: %q", reason)
	}
}

// ReadAction has nothing to read in this build; PerformAction refuses before reading what it can't validate.
func TestRefusalsBeforeAnyRead(t *testing.T) {
	now := time.Now()
	e, r := newFake(&now, nil)
	var invalid *InvalidError
	if _, err := e.Read(context.Background(), api.ReadAction{Action: archive("a1"), Actor: human()}); !errors.As(err, &invalid) {
		t.Fatalf("Read = %v", err)
	}
	if _, err := e.Perform(context.Background(), api.PerformAction{Action: archive("a1"), Actor: human(), IdempotencyKey: "nope"}); !errors.As(err, &invalid) {
		t.Fatalf("a bad key = %v", err)
	}
	if _, err := e.Perform(context.Background(), api.PerformAction{Action: archive("zz"), Actor: human(), IdempotencyKey: key}); !errors.Is(err, ErrNoTargets) {
		t.Fatalf("no target = %v", err)
	}
	if len(r.calls) != 0 {
		t.Fatalf("calls %v", r.calls)
	}
}

// expectedSources (#75): a stale generation on any stored target's account refuses the whole request before anything
// runs, as MailboxAction's expectedSourceGeneration did; the current one, or an account no target is on, runs.
func TestPerformRefusesAStaleSourceGeneration(t *testing.T) {
	now := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	e, r := newFake(&now, nil)
	e.cfg.Store.(fakeStore).sources["acc-b"] = sqlite.AccountMailSource{AccountID: "acc-b", Kind: "direct", Generation: 4}
	request := api.PerformAction{Action: archive("a1", "b1"), Actor: human(), Context: api.ActionContext{Attended: true},
		IdempotencyKey: key, ExpectedSources: []api.ExpectedMailSource{{AccountID: "acc-a", Generation: 0}, {AccountID: "acc-b", Generation: 3}}}
	_, err := e.Perform(context.Background(), request)
	var stale *StaleSourceError
	if !errors.As(err, &stale) || !errors.Is(err, sqlite.ErrSourceChanged) || stale.AccountID != "acc-b" || stale.Current != 4 || len(r.calls) != 0 {
		t.Fatalf("stale = %v, calls %v", err, r.calls)
	}
	request.ExpectedSources = []api.ExpectedMailSource{{AccountID: "acc-b", Generation: 4}, {AccountID: "acc-z", Generation: 9}}
	result, err := e.Perform(context.Background(), request)
	if err != nil || result.Status != api.ActionResultStatusDone || len(r.calls) != 2 {
		t.Fatalf("current = %+v, %v, calls %v", result, err, r.calls)
	}
}

// A target the router refuses carries the code it was refused with, so the caller patches its row (#75).
func TestPerformNamesEachTargetsFailureCode(t *testing.T) {
	now := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	e, _ := newFake(&now, map[string]error{"a2": errors.New("gone")})
	e.cfg.FailureCode = func(error) api.CoreErrorCode { return api.CoreErrorCodeNodeUnavailable }
	result, err := e.Perform(context.Background(), api.PerformAction{Action: archive("a1", "a2"), Actor: human(),
		Context: api.ActionContext{Attended: true}, IdempotencyKey: key})
	if err != nil || result.Targets[0].FailureCode != nil || result.Targets[1].FailureCode == nil ||
		*result.Targets[1].FailureCode != api.CoreErrorCodeNodeUnavailable {
		t.Fatalf("result %+v, %v", result, err)
	}
}

package switcher

import (
	"context"
	"errors"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The P6-sw follow-ups: the switcher behaves exactly as today's Swift (NodeAccountSwitchDiagnosis,
// NodePendingSwitchRunner, ServiceNodeAccounts.move, NodeAccountSwitch.attach).

// 1. A Node's answer reads as NodeSyncClient.map(_:) reads it; an error this list doesn't know stops at once.
func TestDiagnosisReadsTheNodesAnswersAsSwift(t *testing.T) {
	cases := []struct {
		err        error
		code       string
		transient  bool
		actionable bool
	}{
		{nodeAnswerError(404, "", ""), "node.notFound", false, true},
		{nodeAnswerError(404, "unavailable", ""), "node.notFound", false, true},
		{nodeAnswerError(503, "", ""), "node.unavailable", true, true},
		{nodeAnswerError(500, "", ""), "node.unavailable", true, true},
		{nodeAnswerError(400, "", ""), "node.invalidResponse", false, false},
		{nodeAnswerError(409, "conflict", ""), "node.conflict", true, true},
		{nodeAnswerError(409, "conflict", "provider_dns"), "node.conflict.provider_dns", true, true},
		{nodeAnswerError(400, "brand_new", ""), "node.unknown", false, false},
		{nodeAnswerError(400, "brand_new", "provider_dns"), "node.unknown.provider_dns", false, false},
		{nodeAnswerError(503, "brand_new", ""), "node.unavailable", true, true},
		{nodeAnswerError(403, "brand_new", ""), "node.unauthorized", false, true},
		{nodeAnswerError(409, "brand_new", "provider_dns"), "node.conflict", true, true},
		{nodeAnswerError(401, "unauthorized", ""), "node.unauthorized", false, true},
		{nodeAnswerError(409, "conflict", "brand_new_reason"), "node.conflict.unknown", true, true},
		{errors.New("a host error nobody listed"), "unexpected", false, false},
		{fmt.Errorf("wrapped: %w", context.DeadlineExceeded), "node.cancelled", true, false},
		{nodeclient.ErrAuthenticationRejected, "node.unauthorized", false, true},
		{ErrNoActiveSession, "session.noActiveSession", false, true},
		{ErrNoEnrolledNode, "session.noEnrolledNode", false, true},
		{RefusalNoMembership, "no_membership", false, false},
		{RefusalNoTrustedNode, "no_trusted_node", false, false},
		{RefusalStoredSessionMismatch, "session.unavailable", true, true},
		{RefusalNoTrustCommit, "session.unavailable", true, true},
		{&HostError{Err: errors.New("locked")}, "host.failed", true, false},
		{ErrSignInUnreadable, "host.signInUnreadable", true, true},
		{fmt.Errorf("x: %w", errors.New("database is locked")), "unexpected", true, false},
	}
	for _, c := range cases {
		if Code(c.err) != c.code || IsTransient(c.err) != c.transient || IsUserActionable(c.err) != c.actionable {
			t.Errorf("%v: got %s %t %t, want %s %t %t", c.err, Code(c.err), IsTransient(c.err), IsUserActionable(c.err),
				c.code, c.transient, c.actionable)
		}
	}
}

// 1. A switch that meets an error nobody listed stops at once with its code, instead of retrying for 300 s.
func TestAnUnrecognisedErrorStopsTheSwitchAtOnce(t *testing.T) {
	h := newHarness(t)
	h.direct("o", userA)
	h.facts.Fail("o", errors.New("something new"))
	must(t, pendingStore{store: h.db, key: pendingKey(membership)}.record(h.ctx, "o", h.clock.Now()))
	h.sw.Pass(h.ctx)
	entries := h.pendingEntries()
	if len(entries) != 1 || entries[0].Problem == nil || entries[0].Problem.Reason != ProblemRefused ||
		entries[0].Problem.Code != "unexpected" || !entries[0].Problem.ReportCode || entries[0].FailingSince != nil {
		t.Fatalf("stopped at once: %+v", entries)
	}
}

// 1. No membership, or a trust with no Sync Node, stops the switch at once (Swift's admission check).
func TestNoMembershipOrNoTrustedNodeStopsAtOnce(t *testing.T) {
	for _, c := range []struct {
		trust Trust
		code  string
	}{
		{Trust{NodeID: "", Membership: membership, TrustEpoch: 1, ReadWrite: true}, "session.noEnrolledNode"},
		{Trust{NodeID: "11111111-1111-4111-8111-111111111111", Membership: "", TrustEpoch: 1, ReadWrite: true}, "session.noActiveSession"},
	} {
		h := newHarness(t)
		h.direct("o", userA)
		h.sessions.trust = &c.trust
		store := pendingStore{store: h.db, key: pendingKey(c.trust.Membership)}
		must(t, store.record(h.ctx, "o", h.clock.Now()))
		h.sw.Pass(h.ctx)
		entries, err := store.load(h.ctx)
		if err != nil || len(entries) != 1 || entries[0].Problem == nil || entries[0].Problem.Code != c.code ||
			entries[0].Problem.ReportCode || entries[0].FailingSince != nil || h.kind("o") != "direct" {
			t.Fatalf("%s: %+v %v", c.code, entries, err)
		}
	}
}

// 2. An account this device doesn't have fails the attach; nothing is recorded.
func TestAttachingAnUnknownAccountFails(t *testing.T) {
	h := newHarness(t)
	result, err := h.sw.Attach(h.ctx, testSide, "nobody")
	if err != nil || result.Outcome != AttachFailed || result.Problem == nil || result.Problem.Reason != ProblemNotOnDevice ||
		result.Problem.Code != "switch.not_on_device" || len(h.pendingEntries()) != 0 {
		t.Fatalf("attach %+v %v %+v", result, err, h.pendingEntries())
	}
}

// 2. The admission is checked before the pending switch is recorded: a device not admitted read-write fails the
// move and leaves nothing behind for the passes.
func TestTheAdmissionIsCheckedBeforeAnythingIsRecorded(t *testing.T) {
	h := newHarness(t)
	h.direct("pat", userA)
	h.sessions.trust.ReadWrite = false
	result, err := h.sw.Attach(h.ctx, testSide, "pat")
	if err != nil || result.Outcome != AttachFailed || result.Problem == nil || result.Problem.Code != "session.notAdmitted" ||
		result.Problem.ReportCode || len(h.pendingEntries()) != 0 || h.kind("pat") != "direct" {
		t.Fatalf("attach %+v %v %+v", result, err, h.pendingEntries())
	}
}

// 2. An attach that finds a pass running answers pending at once (Swift's switchesRunning); the next pass
// switches it.
func TestAnAttachDuringAPassAnswersPendingAtOnce(t *testing.T) {
	h := newHarness(t)
	h.direct("pat", userA)
	h.sw.run.Lock() // a pass is running
	done := make(chan AttachResult, 1)
	go func() {
		result, err := h.sw.Attach(h.ctx, testSide, "pat")
		if err != nil {
			t.Error(err)
		}
		done <- result
	}()
	var result AttachResult
	select {
	case result = <-done:
	case <-time.After(5 * time.Second):
		h.sw.run.Unlock()
		t.Fatal("the attach waited behind the pass")
	}
	h.sw.run.Unlock()
	if result.Outcome != AttachPending || len(h.pendingEntries()) != 1 || h.kind("pat") != "direct" {
		t.Fatalf("attach %+v %+v", result, h.pendingEntries())
	}
	h.sw.Pass(h.ctx)
	if h.kind("pat") != "node_backed" || len(h.pendingEntries()) != 0 {
		t.Fatalf("the next pass switches it: %s %+v", h.kind("pat"), h.pendingEntries())
	}
}

// 3. A pass leaves every account alone while a move is giving the Node its copy; the move's own attach switches.
func TestAPassWaitsWhileAMoveGivesTheNodeItsCopy(t *testing.T) {
	h := newHarness(t)
	h.direct("pat", userA)
	h.direct("o", userB)
	moving := true
	h.sw = h.newSwitcher(func(cfg *Config) { cfg.CanSwitch = func(context.Context) bool { return !moving } })
	must(t, pendingStore{store: h.db, key: pendingKey(membership)}.record(h.ctx, "o", h.clock.Now()))
	h.sw.Pass(h.ctx)
	if h.kind("o") != "direct" {
		t.Fatal("a pass switched during a move")
	}
	result, err := h.sw.Attach(h.ctx, testSide, "pat")
	if err != nil || result.Outcome != AttachMoved || h.kind("pat") != "node_backed" {
		t.Fatalf("the move's attach switches its own account: %+v %v", result, err)
	}
	moving = false
	h.sw.Pass(h.ctx)
	if h.kind("o") != "node_backed" {
		t.Fatal("not switched after the move")
	}
}

// 4. Addresses compare as Swift's String == does: an NFD address matches the NFC one.
func TestAddressesCompareCanonicallyEquivalent(t *testing.T) {
	nfd, nfc := "José@Example.test", "josé@example.test"
	copy := catalogCopy(nfc, wire.MailAccountReady, "gmail", 1)
	if got, err := matchCopy(nfd, []wire.MailAccount{copy}); err != nil || got.ProviderIdentity != nfc {
		t.Fatalf("match %+v %v", got, err)
	}
	if !sameAddress(nfd, " "+nfc+" ") {
		t.Fatal("same address")
	}
	planned := Plan([]PendingSwitch{{AccountID: "o", RecordedAt: time.Unix(0, 0)}},
		[]PlannerAccount{{ID: "o", Email: nfd, Direct: true}}, []wire.MailAccount{copy}, time.Unix(1, 0), ListingGrace)
	if len(planned) != 1 || planned[0].Decision.Kind != DecideSwitchNow {
		t.Fatalf("plan %+v", planned)
	}
	if got := directOnNode([]LocalAccount{{ID: "o", Email: nfd}}, nil, []wire.MailAccount{copy}); len(got) != 1 {
		t.Fatalf("direct on node %v", got)
	}
	if _, err := propose(LocalAccount{ID: "o", Email: nfd}, sqliteDirect("o"), "11111111-1111-4111-8111-111111111111", copy); errors.Is(err, RefusalIdentityMismatch) {
		t.Fatal("identity mismatch on an NFD address")
	}
}

// 5. A hand-off whose job ID the Node holds as cancelled can't be taken again: the local job stays and returns
// here on time, and the hand-offs of it stop.
func TestAHandOffTheNodeCancelledStaysLocalAndStopsRetrying(t *testing.T) {
	h := newHarness(t)
	h.node.SetFeatures(wire.SnoozeCapability)
	h.direct("pat", userA)
	job := h.snooze("job-1", time.Hour, DirectSnooze)
	h.snoozes.set("pat", job)
	if result, err := h.sw.Attach(h.ctx, testSide, "pat"); err != nil || result.Outcome != AttachMoved {
		t.Fatalf("attach %+v %v", result, err)
	}
	// The Node cancels it (the user unsnoozed it elsewhere) while this device still holds its local copy.
	_, session, err := h.sessions.Session(h.ctx, "pat")
	must(t, err)
	copy := catalogAccount(t, h, userA)
	logical := copy.Logical
	session.SetAuthorityEpoch(logical, copy.AuthorityEpoch())
	variant, err := wire.CancelScheduledJobVariant("job-1")
	must(t, err)
	if outcome := mutate(h.ctx, session, logical, "cancel.job-1", variant); outcome != mutationAccepted {
		t.Fatalf("cancel %d", outcome)
	}
	h.snoozes.set("pat", job)
	h.clock.Advance(2 * time.Second)
	h.sw.Pass(h.ctx)
	if h.nodeJobs()["job-1"] != "cancelled" || len(h.snoozes.jobs("pat")) != 1 || len(h.snoozes.returned) != 0 {
		t.Fatalf("node %v local %v returned %v", h.nodeJobs(), h.snoozes.jobs("pat"), h.snoozes.returned)
	}
	posts := h.node.MutationPostCount()
	h.clock.Advance(time.Minute)
	h.sw.Pass(h.ctx)
	h.sw.Pass(h.ctx)
	if h.node.MutationPostCount() != posts || len(h.snoozes.jobs("pat")) != 1 {
		t.Fatalf("still retrying: %d posts after %d; local %v", h.node.MutationPostCount(), posts, h.snoozes.jobs("pat"))
	}
	// Once the local job is gone (it returned on time), the marker goes too.
	h.snoozes.set("pat")
	h.sw.Pass(h.ctx)
	if kept := h.sw.keptJobs(h.ctx); len(kept) != 0 {
		t.Fatalf("kept %v", kept)
	}
}

// 6. S1: a release never guesses an account's sign-in. Unreadable (or no answer) fails that release and keeps
// the account and its mail; the others still go.
func TestAReleaseNeverRemovesAnAccountWhoseSignInIsUnreadable(t *testing.T) {
	for _, signIn := range []SignIn{SignInUnreadable, ""} {
		h := newHarness(t)
		h.direct("pat", userA)
		if result, err := h.sw.Attach(h.ctx, testSide, "pat"); err != nil || result.Outcome != AttachMoved {
			t.Fatalf("attach %+v %v", result, err)
		}
		h.accounts.mu.Lock()
		h.accounts.accounts[0].SignIn = signIn
		h.accounts.mu.Unlock()
		result, err := h.sw.ReleaseNode(h.ctx, nodetest.VectorNode)
		must(t, err)
		if !errors.Is(result.Failed["pat"], ErrSignInUnreadable) || h.kind("pat") != "node_backed" || len(h.accounts.removed) != 0 {
			t.Fatalf("%q: %+v %s removed %v", signIn, result, h.kind("pat"), h.accounts.removed)
		}
		h.accounts.mu.Lock()
		h.accounts.accounts[0].SignIn = SignedInHere
		h.accounts.mu.Unlock()
		if result, err = h.sw.ReleaseNode(h.ctx, nodetest.VectorNode); err != nil || result.Released["pat"] != ReleaseKeptDirect {
			t.Fatalf("readable again: %+v %v", result, err)
		}
	}
}

// 7. Swift's stored pending switches come over once, with their state; the core's own entry wins.
func TestSwiftsPendingSwitchesAreImportedOnce(t *testing.T) {
	h := newHarness(t)
	h.sw.Pass(h.ctx) // learns the membership
	store := pendingStore{store: h.db, key: pendingKey(membership)}
	must(t, store.record(h.ctx, "mine", h.clock.Now()))
	since := h.clock.Now().Add(-time.Minute)
	missing, empty, other := "pending.missing_on_node", "", "store.schemaUnavailable"
	entries := []ImportedPendingSwitch{
		{AccountID: "mine", RecordedAt: time.Unix(1, 0)},
		{AccountID: "waiting", RecordedAt: time.Unix(2, 0), FailingSince: &since},
		{AccountID: "missing", RecordedAt: time.Unix(3, 0), ProblemCode: &missing},
		{AccountID: "worded", RecordedAt: time.Unix(4, 0), ProblemCode: &empty},
		{AccountID: "coded", RecordedAt: time.Unix(5, 0), ProblemCode: &other},
	}
	added, err := h.sw.ImportSwiftPendingSwitches(h.ctx, membership, entries)
	if err != nil || added != 4 {
		t.Fatalf("import %d %v", added, err)
	}
	if added, err = h.sw.ImportSwiftPendingSwitches(h.ctx, membership, entries); err != nil || added != 0 {
		t.Fatalf("import again %d %v", added, err)
	}
	byID := map[string]PendingSwitch{}
	for _, entry := range h.pendingEntries() {
		byID[entry.AccountID] = entry
	}
	if len(byID) != 5 || !byID["mine"].RecordedAt.Equal(h.clock.Now()) || byID["waiting"].FailingSince == nil ||
		byID["missing"].Problem.Reason != ProblemMissingOnNode || byID["worded"].Problem.Code != "imported" ||
		byID["worded"].Problem.ReportCode || byID["coded"].Problem.Code != other || !byID["coded"].Problem.ReportCode {
		t.Fatalf("imported %+v", byID)
	}
	// "device" is the store of a device without a membership.
	if added, err = h.sw.ImportSwiftPendingSwitches(h.ctx, "device", entries[:1]); err != nil || added != 1 {
		t.Fatalf("device %d %v", added, err)
	}
	if got, _ := (pendingStore{store: h.db, key: pendingKey("")}).load(h.ctx); len(got) != 1 {
		t.Fatalf("device store %+v", got)
	}
}

func sqliteDirect(id string) sqlite.AccountMailSource {
	return sqlite.AccountMailSource{AccountID: id, Kind: "direct", Generation: 1}
}

// catalogAccount is the Node's account for address.
func catalogAccount(t *testing.T, h *harness, address string) wire.MailAccount {
	t.Helper()
	_, session, err := h.sessions.Session(h.ctx, "")
	must(t, err)
	listed, err := catalog(h.ctx, session)
	must(t, err)
	for _, account := range listed.Accounts {
		if account.ProviderIdentity == address {
			return account
		}
	}
	t.Fatalf("no %s on the Node", address)
	return wire.MailAccount{}
}

// nodeAnswerError is the error the switcher's requests answer for a non-2xx status with a node-sync problem body
// (no body when category is "", no reason when reason is "").
func nodeAnswerError(status int, category, reason string) error {
	var body []byte
	if category != "" {
		text := `{"category":"` + category + `","kind":"node-sync.problem.v1"`
		if reason != "" {
			text += `,"reason":"` + reason + `"`
		}
		body = []byte(text + "}")
	}
	return wire.NewResponseError(nodeclient.Response{Status: status, Body: body})
}

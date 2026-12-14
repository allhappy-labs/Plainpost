package switcher

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The port of NodePendingSwitchTests (8): a moved account stays Direct, its mail on screen, until the Node's copy
// is ready; then it switches on its own. Several accounts at once, a Gmail one still syncing among them.

func catalogCopy(address string, state wire.MailAccountState, kind string, byte byte) wire.MailAccount {
	var logical identity.LogicalMailboxID
	for index := range logical {
		logical[index] = byte
	}
	return wire.MailAccount{Logical: logical, ProviderIdentity: address, ProviderKind: kind, State: state}
}

func TestRecordIfAbsentAddsOnlyNewAccounts(t *testing.T) {
	h := newHarness(t)
	store := pendingStore{store: h.db, key: pendingKey(membership)}
	now := h.clock.Now()
	must(t, store.record(h.ctx, "o", now))
	must(t, store.set(h.ctx, "o", func(entry *PendingSwitch) {
		entry.Problem = &Problem{Reason: ProblemRefused, Code: "provider_kind"}
	}))
	must(t, store.recordIfAbsent(h.ctx, []string{"o", "g"}, now.Add(time.Minute)))
	entries := h.pendingEntries()
	if len(entries) != 2 || entries[0].AccountID != "o" || entries[1].AccountID != "g" {
		t.Fatalf("entries %+v", entries)
	}
	if entries[0].Problem == nil || entries[0].Problem.Code != "provider_kind" || !entries[0].RecordedAt.Equal(now) {
		t.Fatalf("a stopped switch keeps its problem and time: %+v", entries[0])
	}
	if !entries[1].RecordedAt.Equal(now.Add(time.Minute)) {
		t.Fatalf("the new one's time: %+v", entries[1])
	}
	must(t, store.recordIfAbsent(h.ctx, []string{"g"}, now.Add(2*time.Minute)))
	if got := h.pendingEntries()[1].RecordedAt; !got.Equal(now.Add(time.Minute)) {
		t.Fatalf("one already waiting keeps its time: %v", got)
	}
}

func TestTheStoreKeepsPendingSwitchesPerPlainpostAccountWithoutAddresses(t *testing.T) {
	h := newHarness(t)
	store := pendingStore{store: h.db, key: pendingKey(membership)}
	other := pendingStore{store: h.db, key: pendingKey("pp-2")}
	now := h.clock.Now()
	must(t, store.record(h.ctx, "o", now))
	must(t, store.record(h.ctx, "g", now))
	if ids := h.pendingIDs(); strings.Join(ids, ",") != "o,g" {
		t.Fatalf("ids %v", ids)
	}
	if entries, _ := other.load(h.ctx); len(entries) != 0 {
		t.Fatal("another Plainpost account doesn't inherit them")
	}
	must(t, store.set(h.ctx, "o", func(entry *PendingSwitch) { entry.Problem = &Problem{Reason: ProblemRefused, Code: "provider_kind"} }))
	must(t, store.record(h.ctx, "o", now))
	for _, entry := range h.pendingEntries() {
		if entry.AccountID == "o" && entry.Problem != nil {
			t.Fatal("moving again clears the problem")
		}
	}
	raw, ok, err := h.db.ClientMetaValue(h.ctx, pendingKey(membership))
	if err != nil || !ok || strings.Contains(raw, "@") {
		t.Fatalf("no address is stored: %q %v %v", raw, ok, err)
	}
	must(t, store.clear(h.ctx, "o"))
	must(t, store.clear(h.ctx, "g"))
	if _, ok, _ := h.db.ClientMetaValue(h.ctx, pendingKey(membership)); ok {
		t.Fatal("an empty list leaves no value")
	}
}

func TestThePlannerSwitchesOnlyReadyCopies(t *testing.T) {
	now := time.Date(2027, 1, 15, 8, 0, 0, 0, time.UTC)
	olhapi := PlannerAccount{ID: "o", Email: "o@olhapi.example", Direct: true}
	gmail := PlannerAccount{ID: "g", Email: "Oleg@Gmail.example", Direct: true}
	decisions := Plan([]PendingSwitch{{AccountID: "o", RecordedAt: now}, {AccountID: "g", RecordedAt: now}}, []PlannerAccount{olhapi, gmail},
		[]wire.MailAccount{catalogCopy("o@olhapi.example", wire.MailAccountReady, "generic", 1), catalogCopy("oleg@gmail.example", wire.MailAccountDegraded, "gmail", 2)},
		now, ListingGrace)
	if decisions[0].Decision.Kind != DecideSwitchNow || decisions[1].Decision.Kind != DecideWait {
		t.Fatalf("the address matches case-insensitively; Gmail is still syncing: %+v", decisions)
	}
	decide := func(local []PlannerAccount, copies []wire.MailAccount, entry *PendingSwitch, at time.Time) Decision {
		if entry == nil {
			entry = &PendingSwitch{AccountID: "o", RecordedAt: now}
		}
		return Plan([]PendingSwitch{*entry}, local, copies, at, ListingGrace)[0].Decision
	}
	ready := []wire.MailAccount{catalogCopy("o@olhapi.example", wire.MailAccountReady, "generic", 1)}
	for _, state := range []wire.MailAccountState{wire.MailAccountAuthenticationRequired, wire.MailAccountUnknown} {
		if got := decide([]PlannerAccount{olhapi}, []wire.MailAccount{catalogCopy("o@olhapi.example", state, "generic", 1)}, nil, now); got.Kind != DecideWait {
			t.Fatalf("%s: its own row explains the wait: %+v", state, got)
		}
	}
	if got := decide(nil, ready, nil, now); got.Kind != DecideForget {
		t.Fatalf("the account was removed from this device: %+v", got)
	}
	if got := decide([]PlannerAccount{{ID: "o", Email: olhapi.Email}}, ready, nil, now); got.Kind != DecideForget {
		t.Fatalf("it switched already: %+v", got)
	}
	if got := decide([]PlannerAccount{olhapi}, nil, nil, now); got.Kind != DecideWait {
		t.Fatalf("right after the move the Node may not list it yet: %+v", got)
	}
	if got := decide([]PlannerAccount{olhapi}, nil, nil, now.Add(10*time.Minute)); got.Kind != DecideFail || got.Failure != ProblemMissingOnNode {
		t.Fatalf("missing: %+v", got)
	}
	if got := decide([]PlannerAccount{olhapi}, append(ready, catalogCopy("o@olhapi.example", wire.MailAccountReady, "generic", 3)), nil, now); got.Kind != DecideFail || got.Failure != ProblemAmbiguousOnNode {
		t.Fatalf("ambiguous: %+v", got)
	}
	stopped := &PendingSwitch{AccountID: "o", RecordedAt: now, Problem: &Problem{Reason: ProblemRefused, Code: "x"}}
	if got := decide([]PlannerAccount{olhapi}, ready, stopped, now); got.Kind != DecideStopped {
		t.Fatalf("a stopped switch waits for the user to move it again: %+v", got)
	}
}

func TestTheRunnerSwitchesReadyAccountsAndKeepsTheRestPending(t *testing.T) {
	h := newHarness(t)
	h.direct("o", userA)
	h.direct("g", userB)
	h.node.SetAccountListing(nodetest.AccountB, nodetest.AccountListing{State: "degraded"})
	store := pendingStore{store: h.db, key: pendingKey(membership)}
	must(t, store.record(h.ctx, "o", h.clock.Now()))
	must(t, store.record(h.ctx, "g", h.clock.Now()))
	var announced []string
	h.sw = h.newSwitcher(func(cfg *Config) {
		cfg.CanSwitch = func(context.Context) bool {
			announced = append(announced, "check")
			return true
		}
	})
	h.sw.run.Lock()
	report := h.sw.runPending(h.ctx, h.side(), "")
	h.sw.run.Unlock()
	if !report.switched["o"] || report.switched["g"] || len(report.switched) != 1 {
		t.Fatalf("switched %v", report.switched)
	}
	if h.kind("o") != "node_backed" || h.kind("g") != "direct" {
		t.Fatalf("sources o=%s g=%s", h.kind("o"), h.kind("g"))
	}
	if ids := h.pendingIDs(); strings.Join(ids, ",") != "g" {
		t.Fatalf("Gmail switches once the Node has caught up: %v", ids)
	}
	// A minute later the Node has caught up with Gmail too.
	h.clock.Advance(time.Minute)
	h.node.SetAccountListing(nodetest.AccountB, nodetest.AccountListing{State: "ready"})
	h.sw.run.Lock()
	report = h.sw.runPending(h.ctx, h.side(), "")
	h.sw.run.Unlock()
	if !report.switched["g"] || len(h.pendingEntries()) != 0 {
		t.Fatalf("later %v %v", report.switched, h.pendingEntries())
	}
}

func TestABlockedSwitchWaitsAndATransientFailureStaysPending(t *testing.T) {
	h := newHarness(t)
	h.direct("o", userA)
	store := pendingStore{store: h.db, key: pendingKey(membership)}
	must(t, store.record(h.ctx, "o", h.clock.Now()))
	h.sw = h.newSwitcher(func(cfg *Config) { cfg.CanSwitch = func(context.Context) bool { return false } })
	h.sw.Pass(h.ctx)
	if h.kind("o") != "direct" || len(h.facts.Reads()) != 0 {
		t.Fatal("nothing switches while something unsent is being written")
	}
	h.sw = h.newSwitcher(nil)
	h.facts.Set("o", nodeclientFacts(true))
	h.sw.Pass(h.ctx)
	entries := h.pendingEntries()
	if h.kind("o") != "direct" || len(entries) != 1 || entries[0].Problem != nil || entries[0].FailingSince == nil {
		t.Fatalf("it tries again on the next check: %+v", entries)
	}
}

// From an iPhone, 2026-11-03: the server had both accounts ready, and the switch failed on every check for over
// 14 minutes while the row still said the server was catching up. A switch that keeps failing stops with a
// problem the user can see and report.
func TestASwitchThatKeepsFailingStopsWithAProblemInsteadOfWaitingSilently(t *testing.T) {
	h := newHarness(t)
	h.direct("o", userA)
	h.facts.Set("o", nodeclientFacts(true))
	store := pendingStore{store: h.db, key: pendingKey(membership)}
	must(t, store.record(h.ctx, "o", h.clock.Now()))
	for offset := time.Duration(0); offset < FailingLimit; offset += RecheckInterval {
		h.sw.Pass(h.ctx)
		if entries := h.pendingEntries(); len(entries) != 1 || entries[0].Problem != nil {
			t.Fatalf("still worth retrying at %v: %+v", offset, entries)
		}
		h.clock.Advance(RecheckInterval)
	}
	h.sw.Pass(h.ctx)
	entries := h.pendingEntries()
	if len(entries) != 1 || entries[0].Problem == nil || entries[0].Problem.Reason != ProblemKeepsFailing ||
		entries[0].Problem.Code != "store.operationUnresolved" || !entries[0].Problem.ReportCode {
		t.Fatalf("stopped %+v", entries)
	}
	diagnosis, err := h.sw.Diagnosis(h.ctx)
	if err != nil || len(diagnosis.Pending) != 1 || diagnosis.Pending[0].State != SwitchProblem {
		t.Fatalf("diagnosis %+v %v", diagnosis, err)
	}
}

// While a switch waits, the client checks again often enough to switch within a minute.
func TestAPendingSwitchIsCheckedWellWithinAMinute(t *testing.T) {
	if RecheckInterval > 15*time.Second || FailingLimit > 300*time.Second {
		t.Fatal("recheck and failing limit")
	}
}

func TestAPermanentFailureStopsWithItsReasonAndCode(t *testing.T) {
	h := newHarness(t)
	h.direct("o", userA)
	// A provider kind outside gmail/generic is refused by the catalog reader itself (mailmode, as Swift's codec), so
	// the permanent refusal here is a folder list the admission refuses.
	h.node.SetAccountListing(nodetest.AccountA, nodetest.AccountListing{UnownedDrafts: true})
	result, err := h.sw.Attach(h.ctx, testSide, "o")
	if err != nil || result.Outcome != AttachFailed || result.Problem == nil || result.Problem.Code != "invalid_mailboxes.owner" ||
		!result.Problem.ReportCode {
		t.Fatalf("attach %+v %v", result, err)
	}
	reads := len(h.facts.Reads())
	h.node.SetAccountListing(nodetest.AccountA, nodetest.AccountListing{})
	h.sw.Pass(h.ctx)
	if h.kind("o") != "direct" || len(h.facts.Reads()) != reads {
		t.Fatal("a stopped switch isn't retried on its own")
	}
	// Moved again: it switches.
	if result, err = h.sw.Attach(h.ctx, testSide, "o"); err != nil || result.Outcome != AttachMoved {
		t.Fatalf("moved again %+v %v", result, err)
	}

	h.direct("g", "gone@example.test")
	store := pendingStore{store: h.db, key: pendingKey(membership)}
	must(t, store.record(h.ctx, "g", h.clock.Now()))
	h.clock.Advance(10 * time.Minute)
	h.sw.run.Lock()
	h.sw.runPending(h.ctx, h.side(), "g")
	h.sw.run.Unlock()
	for _, entry := range h.pendingEntries() {
		if entry.AccountID == "g" && (entry.Problem == nil || entry.Problem.Code != "pending.missing_on_node") {
			t.Fatalf("missing %+v", entry)
		}
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

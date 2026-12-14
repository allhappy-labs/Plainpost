package switcher

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

func nodeclientFacts(unresolved bool) nodeclient.AccountFacts {
	return nodeclient.AccountFacts{DeliveryJobsUnresolved: unresolved, JobsUnresolved: unresolved, DraftsMailboxPath: "Drafts"}
}

// The catalog cases of ServiceNodeAccountsTests.

func TestADirectAccountTheNodeServesSwitchesInPlaceAndANodeOnlyAccountIsAdded(t *testing.T) {
	h := newHarness(t)
	h.direct("pat", userA)
	result := h.sw.Pass(h.ctx)
	if !result.Reached || strings.Join(result.Switched, ",") != "pat" {
		t.Fatalf("pass %+v", result)
	}
	if h.kind("pat") != "node_backed" {
		t.Fatal("the matched Direct account switched in place")
	}
	if source, _ := h.source("pat"); source.Generation != 2 || *source.Mode != "node" || *source.NodeID != nodetest.VectorNode {
		t.Fatalf("source %+v", source)
	}
	if h.kind(idB) != "node_backed" || len(h.accounts.added) != 1 || h.accounts.added[0].AccountID != idB ||
		h.accounts.added[0].ProviderKind != "gmail" {
		t.Fatalf("the Node-only account was added: %+v", h.accounts.added)
	}
	if h.kind(idA) != "none" {
		t.Fatal("no second copy of Pat")
	}
	if diagnosis, _ := h.sw.Diagnosis(h.ctx); len(diagnosis.Pending) != 0 {
		t.Fatalf("the switch is done: %+v", diagnosis)
	}
	changes := h.changes.all()
	if len(changes) != 1 || strings.Join(changes[0].Accounts, ",") != strings.Join(sortedIDs("pat", idB), ",") {
		t.Fatalf("changes %+v", changes)
	}
	// Another pass changes nothing.
	h.sw.Pass(h.ctx)
	if len(h.accounts.added) != 1 || len(h.changes.all()) != 1 {
		t.Fatalf("second pass %+v %+v", h.accounts.added, h.changes.all())
	}
	if source, _ := h.source("pat"); source.Generation != 2 {
		t.Fatal("no second flip")
	}
}

// The owner's iPhone after a reconnect: its accounts were released to Direct while the membership was lost, and its
// mail kept syncing directly. Once the trust is back, the next pass switches each one back to the Node in place: the
// same account ID, the same message rows (none dropped, none added; the mirror then links the rows it already has,
// TestAWindowStillLinksEveryMessageTheDeviceAlreadyHeld), and no second account for the address.
func TestAReleasedAccountSwitchesBackInPlaceWithItsMessages(t *testing.T) {
	h := newHarness(t)
	h.direct("acc_o_olhapi_com", userA)
	h.sw.Pass(h.ctx)
	if h.kind("acc_o_olhapi_com") != "node_backed" {
		t.Fatal("setup: Node-backed")
	}
	if _, err := h.sw.ReleaseNode(h.ctx, nodetest.VectorNode); err != nil || h.kind("acc_o_olhapi_com") != "direct" {
		t.Fatalf("setup: released to Direct, %v", err)
	}
	h.exec(`INSERT INTO messages (id, from_email, subject, preview, smart_category, account_id)
		VALUES ('msg_rfc_1', 'a@example.test', 's', 'p', 'other', 'acc_o_olhapi_com'),
		       ('msg_rfc_2', 'a@example.test', 's', 'p', 'other', 'acc_o_olhapi_com')`)

	result := h.sw.Pass(h.ctx)
	if strings.Join(result.Switched, ",") != "acc_o_olhapi_com" || h.kind("acc_o_olhapi_com") != "node_backed" {
		t.Fatalf("switched back in place: %+v %s", result, h.kind("acc_o_olhapi_com"))
	}
	if got := h.value(`SELECT COUNT(*) FROM messages WHERE account_id = 'acc_o_olhapi_com'`); got != int64(2) {
		t.Fatalf("the rows stay as they were: %v", got)
	}
	if got := h.value(`SELECT group_concat(id) FROM (SELECT id FROM messages WHERE account_id = 'acc_o_olhapi_com' ORDER BY id)`); got != "msg_rfc_1,msg_rfc_2" {
		t.Fatalf("the same message IDs: %v", got)
	}
	sameAddress := 0
	for _, account := range h.accounts.accounts {
		if account.Email == userA {
			sameAddress++
		}
	}
	if h.kind(idA) != "none" || sameAddress != 1 {
		t.Fatalf("no second account for the address: %s, %d with it", h.kind(idA), sameAddress)
	}
}

func sortedIDs(ids ...string) []string {
	slices.Sort(ids)
	return ids
}

func TestASwitchThatCanWaitStaysPending(t *testing.T) {
	h := newHarness(t)
	h.direct("pat", userA)
	h.facts.Set("pat", nodeclientFacts(true))
	h.sw.Pass(h.ctx)
	if h.kind("pat") != "direct" {
		t.Fatal("unfinished work holds the switch")
	}
	diagnosis, err := h.sw.Diagnosis(h.ctx)
	if err != nil || len(diagnosis.Pending) != 1 || diagnosis.Pending[0].AccountID != "pat" || diagnosis.Pending[0].State != SwitchWaiting {
		t.Fatalf("waiting: %+v %v", diagnosis, err)
	}
	result, err := h.sw.Attach(h.ctx, testSide, "pat")
	if err != nil || result.Outcome != AttachPending {
		t.Fatalf("attach while held: %+v %v", result, err)
	}
	h.facts.Set("pat", nodeclientFacts(false))
	if result, err = h.sw.Attach(h.ctx, testSide, "pat"); err != nil || result.Outcome != AttachMoved {
		t.Fatalf("attach once free: %+v %v", result, err)
	}
	if result, err = h.sw.Attach(h.ctx, testSide, "pat"); err != nil || result.Outcome != AttachMoved {
		t.Fatalf("attach again: %+v %v", result, err)
	}
}

func TestReleaseAllKeepsAnAccountSignedInHereAndRemovesANodeOnlyOne(t *testing.T) {
	h := newHarness(t)
	h.direct("pat", userA)
	h.sw.Pass(h.ctx)
	if h.kind("pat") != "node_backed" || h.kind(idB) != "node_backed" {
		t.Fatal("setup")
	}
	result, err := h.sw.ReleaseNode(h.ctx, nodetest.VectorNode)
	if err != nil || len(result.Failed) != 0 || result.Released["pat"] != ReleaseKeptDirect || result.Released[idB] != ReleaseRemoved {
		t.Fatalf("release %+v %v", result, err)
	}
	if h.kind("pat") != "direct" || h.kind(idB) != "none" || strings.Join(h.accounts.removed, ",") != idB {
		t.Fatalf("pat %s, Node-only %s, removed %v", h.kind("pat"), h.kind(idB), h.accounts.removed)
	}
	if source, _ := h.source("pat"); source.Generation != 3 {
		t.Fatalf("one generation ahead: %+v", source)
	}
	if got := h.calendar.list(); strings.Join(got, ",") != "pat:direct→node,pat:node→direct" {
		t.Fatalf("calendar %v", got)
	}
}

// P5-h2: back to Direct, the Node's namespaced Gmail thread IDs go; a primary mailbox's raw ones stay.
func TestReleaseToDirectDropsTheNodesProviderThreads(t *testing.T) {
	h := newHarness(t)
	h.direct("pat", userA)
	h.sw.Pass(h.ctx)
	h.exec(`INSERT INTO messages (id, from_email, subject, preview, smart_category, account_id, provider_thread_id)
		VALUES ('m1', 'a@example.test', 's', 'p', 'other', 'pat', 'gm2.abc'), ('m2', 'a@example.test', 's', 'p', 'other', 'pat', '1789')`)
	if _, err := h.sw.ReleaseNode(h.ctx, nodetest.VectorNode); err != nil {
		t.Fatal(err)
	}
	if got := h.value(`SELECT provider_thread_id FROM messages WHERE id = 'm1'`); got != nil {
		t.Fatalf("namespaced thread kept: %v", got)
	}
	if got := h.value(`SELECT provider_thread_id FROM messages WHERE id = 'm2'`); got != "1789" {
		t.Fatalf("raw thread: %v", got)
	}
}

func TestARemovalReleasesTheNodesAccountsAtOnce(t *testing.T) {
	h := newHarness(t)
	h.direct("pat", userA)
	h.sw.Start(h.ctx)
	t.Cleanup(h.sw.Stop)
	waitUntil(t, "the first pass", func() bool { return h.kind("pat") == "node_backed" && h.kind(idB) == "node_backed" })
	h.sessions.mu.Lock()
	h.sessions.trust.NodeID = "" // removed from the Node account
	h.sessions.mu.Unlock()
	h.sessions.mu.Lock()
	h.sessions.fail = nodeclient.ErrNodeUnreachable // the old Node is gone too
	h.sessions.mu.Unlock()
	h.sw.Wake()
	waitUntil(t, "the release", func() bool { return h.kind("pat") == "direct" && h.kind(idB) == "none" })
}

// A Node replaced by another: the old Node's accounts go even though nothing lists it as left.
func TestAReplacedNodesAccountsAreReleased(t *testing.T) {
	h := newHarness(t)
	h.direct("pat", userA)
	h.sw.Pass(h.ctx)
	if h.kind("pat") != "node_backed" {
		t.Fatal("joined")
	}
	h.sessions.mu.Lock()
	h.sessions.trust.NodeID = "0b9c3f0e-5d36-4a63-9f40-6a8f9b3f6c11"
	h.sessions.fail = nodeclient.ErrNodeUnreachable
	h.sessions.mu.Unlock()
	h.sw.Pass(h.ctx)
	if h.kind("pat") != "direct" || h.kind(idB) != "none" {
		t.Fatalf("pat %s, %s %s", h.kind("pat"), idB, h.kind(idB))
	}
}

func waitUntil(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("no %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestAnAccountTheNodeNoLongerListsIsReleasedOrReportedUnlisted(t *testing.T) {
	h := newHarness(t)
	h.accounts.add(LocalAccount{ID: idB, Email: userB, SignIn: SignedInHere})
	h.sw.Pass(h.ctx)
	if h.kind(idB) != "node_backed" {
		t.Fatal("setup: the account's row came first, the catalog bound it")
	}
	h.node.SetListedAccounts(nodetest.AccountA)
	h.facts.Set(idB, nodeclient.AccountFacts{DeletionPending: true})
	result := h.sw.Pass(h.ctx)
	if strings.Join(result.Unlisted, ",") != idB || h.kind(idB) != "node_backed" {
		t.Fatalf("a release that can't run yet says so: %+v", result)
	}
	if diagnosis, _ := h.sw.Diagnosis(h.ctx); strings.Join(diagnosis.Unlisted, ",") != idB {
		t.Fatalf("diagnosis %+v", diagnosis)
	}
	h.facts.Set(idB, nodeclient.AccountFacts{})
	if result = h.sw.Pass(h.ctx); strings.Join(result.Unlisted, ",") != idB || h.kind(idB) != "node_backed" {
		t.Fatalf("one more catalog right after isn't enough: %+v %s", result, h.kind(idB))
	}
	h.clock.Advance(UnlistedGrace)
	if result = h.sw.Pass(h.ctx); len(result.Unlisted) != 0 || h.kind(idB) != "direct" {
		t.Fatalf("released %+v %s", result, h.kind(idB))
	}
}

// Absence alone never removes an account that is not signed in here (SW-3): a Node that cannot describe an account
// left it out, and the device took that for a removal and dropped the account with its mail. However long the
// catalog misses it, the account stays Node-backed and reads as unlisted, until the Node names it as removed.
func TestAnAccountOnlyMissingFromTheCatalogKeepsItsMail(t *testing.T) {
	h := newHarness(t)
	h.sw.Pass(h.ctx)
	if h.kind(idB) != "node_backed" {
		t.Fatal("setup: the Node-only account was added")
	}
	h.node.SetListedAccounts(nodetest.AccountA)
	for range 3 {
		h.clock.Advance(UnlistedGrace)
		if result := h.sw.Pass(h.ctx); strings.Join(result.Unlisted, ",") != idB || h.kind(idB) != "node_backed" {
			t.Fatalf("missing from the catalog: want it kept and unlisted, got %+v %s", result, h.kind(idB))
		}
	}
	if len(h.accounts.removed) != 0 {
		t.Fatalf("removed on absence alone: %v", h.accounts.removed)
	}

	// The Node says the account was removed from it: that releases it, at once.
	h.node.SetNamedAccounts([]identity.LogicalMailboxID{nodetest.AccountB}, nil)
	if result := h.sw.Pass(h.ctx); len(result.Unlisted) != 0 || h.kind(idB) != "none" {
		t.Fatalf("named as removed: want it released (removed, not signed in here), got %+v %s", result, h.kind(idB))
	}
}

// An account the Node holds but cannot describe (or serve) now is named as unavailable: it is neither released nor
// unlisted, and a listing that describes it again finds it as it was. The pass and the diagnosis name it while the
// Node does, so the apps can say it has a problem (issue #68): it gets no new mail.
func TestAnAccountTheNodeNamesAsUnavailableStays(t *testing.T) {
	h := newHarness(t)
	if result := h.sw.Pass(h.ctx); len(result.Unavailable) != 0 {
		t.Fatalf("every account described: %+v", result)
	}
	h.node.SetListedAccounts(nodetest.AccountA)
	h.node.SetNamedAccounts(nil, []identity.LogicalMailboxID{nodetest.AccountB})
	before := len(h.changes.all())
	for range 2 {
		h.clock.Advance(UnlistedGrace)
		result := h.sw.Pass(h.ctx)
		if len(result.Unlisted) != 0 || h.kind(idB) != "node_backed" {
			t.Fatalf("named as unavailable: want it kept and not unlisted, got %+v %s", result, h.kind(idB))
		}
		if strings.Join(result.Unavailable, ",") != idB {
			t.Fatalf("named as unavailable: the pass names %v, want %s", result.Unavailable, idB)
		}
		if diagnosis, _ := h.sw.Diagnosis(h.ctx); strings.Join(diagnosis.Unavailable, ",") != idB || len(diagnosis.Unlisted) != 0 {
			t.Fatalf("diagnosis %+v, want %s unavailable and nothing unlisted", diagnosis, idB)
		}
	}
	// The host is told once, when the Node first says it, to read its rows again; and again when it ends.
	if changes := h.changes.all()[before:]; len(changes) != 1 || strings.Join(changes[0].Accounts, ",") != idB {
		t.Fatalf("changes while unavailable: %+v, want one naming %s", changes, idB)
	}
	h.node.SetListedAccounts(nodetest.AccountA, nodetest.AccountB)
	h.node.SetNamedAccounts(nil, nil)
	if result := h.sw.Pass(h.ctx); len(result.Unlisted) != 0 || len(result.Unavailable) != 0 || h.kind(idB) != "node_backed" {
		t.Fatalf("described again: %+v %s", result, h.kind(idB))
	}
	if diagnosis, _ := h.sw.Diagnosis(h.ctx); len(diagnosis.Unavailable) != 0 {
		t.Fatalf("described again: the diagnosis still names %v", diagnosis.Unavailable)
	}
	if changes := h.changes.all()[before:]; len(changes) != 2 || strings.Join(changes[1].Accounts, ",") != idB {
		t.Fatalf("changes once described again: %+v, want a second naming %s", changes, idB)
	}
}

// One catalog that misses an account (a Node mid-restart, a partial answer) switches nothing back: an account signed
// in here goes back to Direct only once two catalogs at least UnlistedGrace apart miss it, and one that lists it in
// between starts over.
func TestAnAccountIsReleasedOnlyOnceTwoCatalogsApartMissIt(t *testing.T) {
	h := newHarness(t)
	h.accounts.add(LocalAccount{ID: idB, Email: userB, SignIn: SignedInHere})
	h.sw.Pass(h.ctx)
	if h.kind(idB) != "node_backed" {
		t.Fatal("setup: the account signed in here was bound to the Node's")
	}
	h.node.SetListedAccounts(nodetest.AccountA)
	if result := h.sw.Pass(h.ctx); strings.Join(result.Unlisted, ",") != idB || h.kind(idB) != "node_backed" {
		t.Fatalf("a first miss only reports it: %+v %s", result, h.kind(idB))
	}
	h.clock.Advance(UnlistedGrace / 2)
	h.node.SetListedAccounts(nodetest.AccountA, nodetest.AccountB)
	h.sw.Pass(h.ctx)
	h.node.SetListedAccounts(nodetest.AccountA)
	h.clock.Advance(UnlistedGrace / 2)
	if h.sw.Pass(h.ctx); h.kind(idB) != "node_backed" {
		t.Fatal("listed again in between: the wait starts over")
	}
	h.clock.Advance(UnlistedGrace)
	if h.sw.Pass(h.ctx); h.kind(idB) != "direct" {
		t.Fatalf("missing for the grace across two catalogs: released (back to Direct, signed in here), got %s", h.kind(idB))
	}
}

// An empty catalog is no sighting: an empty answer, then a partial one UnlistedGrace later, is a first miss, not a
// second.
func TestAnEmptyCatalogThenAPartialOneIsAFirstMiss(t *testing.T) {
	h := newHarness(t)
	h.accounts.add(LocalAccount{ID: idB, Email: userB, SignIn: SignedInHere})
	h.sw.Pass(h.ctx)
	if h.kind(idA) != "node_backed" || h.kind(idB) != "node_backed" {
		t.Fatal("setup: both of the Node's accounts are here")
	}
	h.node.SetListedAccounts()
	h.sw.Pass(h.ctx)
	h.clock.Advance(UnlistedGrace)
	h.node.SetListedAccounts(nodetest.AccountA)
	if result := h.sw.Pass(h.ctx); h.kind(idB) != "node_backed" || strings.Join(result.Unlisted, ",") != idB {
		t.Fatalf("released on one real miss: %+v %s", result, h.kind(idB))
	}
	h.clock.Advance(UnlistedGrace)
	if h.sw.Pass(h.ctx); h.kind(idB) != "direct" {
		t.Fatalf("a second miss the grace later releases: %s", h.kind(idB))
	}
}

// The first sighting outlives the process (core_store_meta): an iPhone whose process never lives UnlistedGrace still
// releases an account the Node dropped, and one listed again starts over in the next process too.
func TestTheFirstMissOutlivesTheProcess(t *testing.T) {
	h := newHarness(t)
	h.accounts.add(LocalAccount{ID: idB, Email: userB, SignIn: SignedInHere})
	h.sw.Pass(h.ctx)
	h.node.SetListedAccounts(nodetest.AccountA)
	h.sw.Pass(h.ctx)
	h.clock.Advance(UnlistedGrace)
	h.sw = h.newSwitcher(nil)
	if h.sw.Pass(h.ctx); h.kind(idB) != "direct" {
		t.Fatalf("a new process kept the first miss: want released, got %s", h.kind(idB))
	}

	h2 := newHarness(t)
	h2.sw.Pass(h2.ctx)
	h2.node.SetListedAccounts(nodetest.AccountA)
	h2.sw.Pass(h2.ctx)
	h2.node.SetListedAccounts(nodetest.AccountA, nodetest.AccountB)
	h2.sw = h2.newSwitcher(nil)
	h2.sw.Pass(h2.ctx)
	h2.clock.Advance(UnlistedGrace)
	h2.node.SetListedAccounts(nodetest.AccountA)
	h2.sw = h2.newSwitcher(nil)
	if h2.sw.Pass(h2.ctx); h2.kind(idB) != "node_backed" {
		t.Fatalf("listed again cleared the sighting: want kept, got %s", h2.kind(idB))
	}
}

// A catalog that lists nothing while this Node's accounts are here never releases them, however long it lasts.
func TestAnEmptyCatalogNeverReleasesThisNodesAccounts(t *testing.T) {
	h := newHarness(t)
	h.accounts.add(LocalAccount{ID: idB, Email: userB, SignIn: SignedInHere})
	h.sw.Pass(h.ctx)
	if h.kind(idA) != "node_backed" || h.kind(idB) != "node_backed" {
		t.Fatal("setup: both of the Node's accounts are here")
	}
	h.node.SetListedAccounts()
	for range 3 {
		result := h.sw.Pass(h.ctx)
		if h.kind(idA) != "node_backed" || h.kind(idB) != "node_backed" || len(result.Unlisted) != 2 {
			t.Fatalf("an empty catalog released: %+v A=%s B=%s", result, h.kind(idA), h.kind(idB))
		}
		h.clock.Advance(UnlistedGrace)
	}
}

// Calendar on a switch (owner decision 10): Direct→Node disconnects the device calendar right after the flip; the
// calendar's failure never undoes the mail switch.
func TestDirectToNodeDisconnectsTheCalendarAfterTheFlip(t *testing.T) {
	h := newHarness(t)
	h.direct("pat", userA)
	h.calendar.err = errScripted
	result, err := h.sw.Attach(h.ctx, testSide, "pat")
	if err != nil || result.Outcome != AttachMoved || h.kind("pat") != "node_backed" {
		t.Fatalf("attach %+v %v", result, err)
	}
	if got := h.calendar.list(); strings.Join(got, ",") != "pat:direct→node" {
		t.Fatalf("calendar %v", got)
	}
	// A refused flip changes no route: no calendar call.
	h.direct("sam", userB)
	h.facts.Set("sam", nodeclientFacts(true))
	if result, _ := h.sw.Attach(h.ctx, testSide, "sam"); result.Outcome != AttachPending || len(h.calendar.list()) != 1 {
		t.Fatalf("refused %+v %v", result, h.calendar.list())
	}
}

func TestTheAttachRefusesWhenTheTrustMovesWhileTheCatalogLoads(t *testing.T) {
	h := newHarness(t)
	h.direct("pat", userA)
	moved := *h.sessions.trust
	moved.TrustEpoch = 2
	first := *h.sessions.trust
	h.sessions.trustSeq = []*Trust{&first, &first, &first, &moved}
	result, err := h.sw.Attach(h.ctx, testSide, "pat")
	if err != nil || result.Outcome != AttachPending || h.kind("pat") != "direct" {
		t.Fatalf("attach %+v %v", result, err)
	}
	if entries := h.pendingEntries(); len(entries) != 1 || entries[0].FailingSince == nil || entries[0].Problem != nil {
		t.Fatalf("not admitted is transient: %+v", entries)
	}
}

func TestNothingSwitchesOrGoesWithoutTheTrust(t *testing.T) {
	h := newHarness(t)
	h.direct("pat", userA)
	h.sessions.trust = nil
	h.sw.Pass(h.ctx)
	if h.kind("pat") != "direct" {
		t.Fatal("switched without a trust")
	}
	// Swift's move checks the admission before it records anything: no trust read fails the move.
	result, err := h.sw.Attach(h.ctx, testSide, "pat")
	if err != nil || result.Outcome != AttachFailed || result.Problem == nil || result.Problem.Code != "session.unavailable" ||
		result.Problem.ReportCode || len(h.pendingEntries()) != 0 {
		t.Fatalf("attach %+v %v %+v", result, err, h.pendingEntries())
	}
}

// race: an attach and passes at once flip the account once.
func TestConcurrentAttachAndPassesFlipOnce(t *testing.T) {
	h := newHarness(t)
	h.direct("pat", userA)
	var wg sync.WaitGroup
	results := make(chan AttachResult, 4)
	for range 4 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			result, err := h.sw.Attach(h.ctx, testSide, "pat")
			if err != nil {
				t.Error(err)
			}
			results <- result
		}()
		go func() {
			defer wg.Done()
			h.sw.Pass(h.ctx)
			_, _ = h.sw.Diagnosis(h.ctx)
		}()
	}
	wg.Wait()
	close(results)
	for result := range results {
		// An attach that finds a pass running answers pending at once (Swift's switchesRunning).
		if result.Outcome != AttachMoved && result.Outcome != AttachPending {
			t.Fatalf("outcome %+v", result)
		}
	}
	h.sw.Pass(h.ctx)
	if h.kind("pat") != "node_backed" {
		t.Fatal("not switched")
	}
	if source, _ := h.source("pat"); source.Generation != 2 {
		t.Fatalf("flipped more than once: %+v", source)
	}
	if got := h.calendar.list(); len(got) != 1 {
		t.Fatalf("calendar %v", got)
	}
}

func TestDiagnosisCodes(t *testing.T) {
	cases := []struct {
		err        error
		code       string
		transient  bool
		actionable bool
	}{
		{sqlite.Refuse(sqlite.RefusalOperationUnresolved), "store.operationUnresolved", true, true},
		{sqlite.Refuse(sqlite.RefusalInvalidMailSource), "source.invalidSource", false, false},
		{RefusalProviderKind, "provider_kind", false, false},
		{RefusalNodeAccountNotReady, "node_account_not_ready", true, false},
		{InvalidMailboxes(MailboxInbox), "invalid_mailboxes.inbox", false, false},
		{ErrNotAdmitted, "session.notAdmitted", true, true},
		{nodeAnswerError(503, "unavailable", ""), "node.unavailable", true, true},
		{nodeAnswerError(400, "invalid_request", "provider_dns"), "node.invalid_request.provider_dns", false, true},
		{fmt.Errorf("wrapped: %w", nodeclient.ErrNodeUnreachable), "node.transport", true, true},
		{wire.ErrInvalid, "node.invalidResponse", false, false},
		{ErrAmbiguousAccount, "switch.ambiguous_account", false, true},
		{errors.New("other"), "unexpected", false, false},
	}
	for _, c := range cases {
		if Code(c.err) != c.code || IsTransient(c.err) != c.transient || IsUserActionable(c.err) != c.actionable {
			t.Errorf("%v: %s %t %t", c.err, Code(c.err), IsTransient(c.err), IsUserActionable(c.err))
		}
	}
	if ReportCode(sqlite.Refuse(sqlite.RefusalOperationUnresolved)) != "" || ReportCode(RefusalProviderKind) != "provider_kind" {
		t.Fatal("report code")
	}
}

func TestStableAccountIDAndMailboxChecks(t *testing.T) {
	if got := StableAccountID(" Oleg.V+x@Gmail.example "); got != "acc2_20c5e9d1f78a40790ad485c5f71c3ccc" {
		t.Fatalf("id %q", got)
	}
	owner := catalogCopy("a", wire.MailAccountReady, "gmail", 1).Logical
	other := catalogCopy("a", wire.MailAccountReady, "gmail", 2).Logical
	box := func(handle, role string) wire.Assignment {
		return wire.Assignment{MailboxHandle: handle, Role: role, Logical: &owner}
	}
	for _, c := range []struct {
		boxes []wire.Assignment
		want  MailboxProblem
	}{
		{nil, MailboxCount},
		{[]wire.Assignment{{MailboxHandle: "INBOX", Role: "inbox", Logical: &other}}, MailboxOwner},
		{[]wire.Assignment{box("INBOX", "spam")}, MailboxRole},
		{[]wire.Assignment{box(" INBOX", "inbox")}, MailboxHandle},
		{[]wire.Assignment{box("INBOX", "inbox"), box("INBOX", "other")}, MailboxDuplicateHandle},
		{[]wire.Assignment{box("Sent", "sent")}, MailboxInbox},
		{[]wire.Assignment{box("INBOX", "inbox"), box("S1", "sent"), box("S2", "sent")}, MailboxDuplicateRole},
		{[]wire.Assignment{box("INBOX", "inbox"), box("A", "other"), box("B", "other")}, ""},
	} {
		if got := mailboxProblem(c.boxes, owner); got != c.want {
			t.Errorf("%+v: %q want %q", c.boxes, got, c.want)
		}
	}
	_ = context.Background
}

// A pass whose catalog read was cancelled or whose lane was invalidated under it (a reattach, a lifecycle change)
// didn't fail: the loop tries again within seconds, not at the next Interval, so the paired Node's accounts appear
// promptly. A run of interrupted passes falls back to the Interval, so it never spins.
func TestAnInterruptedCatalogPassIsRetriedPromptly(t *testing.T) {
	for _, interruption := range []error{context.Canceled, nodeclient.ErrLaneInvalidated} {
		t.Run(interruption.Error(), func(t *testing.T) {
			h := newHarness(t)
			h.sessions.mu.Lock()
			h.sessions.fail = interruption
			h.sessions.mu.Unlock()
			h.sw.Start(h.ctx)
			t.Cleanup(h.sw.Stop)
			waitForTimer(t, h)
			if h.kind(idA) != "none" {
				t.Fatal("added through an interrupted pass")
			}
			h.sessions.mu.Lock()
			h.sessions.fail = nil
			h.sessions.mu.Unlock()
			h.clock.Advance(InterruptedRetryDelay)
			waitUntil(t, "the retried pass", func() bool { return h.kind(idA) == "node_backed" && h.kind(idB) == "node_backed" })
		})
	}
}

func TestInterruptedPassesFallBackToTheInterval(t *testing.T) {
	h := newHarness(t)
	h.sessions.mu.Lock()
	h.sessions.fail = context.Canceled
	h.sessions.mu.Unlock()
	h.sw.Start(h.ctx)
	t.Cleanup(h.sw.Stop)
	for range InterruptedRetryLimit {
		waitForTimer(t, h)
		h.clock.Advance(InterruptedRetryDelay)
	}
	waitForTimer(t, h)
	h.sessions.mu.Lock()
	h.sessions.fail = nil
	h.sessions.mu.Unlock()
	h.clock.Advance(InterruptedRetryDelay)
	time.Sleep(50 * time.Millisecond)
	if h.kind(idA) != "none" {
		t.Fatal("retried promptly past the limit")
	}
	h.clock.Advance(time.Minute)
	waitUntil(t, "the Interval's pass", func() bool { return h.kind(idA) == "node_backed" })
}

func waitForTimer(t *testing.T, h *harness) {
	t.Helper()
	ctx, cancel := context.WithTimeout(h.ctx, 10*time.Second)
	defer cancel()
	if err := h.clock.WaitForTimers(ctx, 1); err != nil {
		t.Fatal("the loop's timer: ", err)
	}
}

// countingStore counts the store ops a switcher applies.
type countingStore struct {
	*sqlite.DB
	mu      sync.Mutex
	applied []string
}

func (s *countingStore) ApplyOps(ctx context.Context, family sqlite.OpFamily, ops []json.RawMessage, now func() time.Time) ([]json.RawMessage, error) {
	s.mu.Lock()
	for _, raw := range ops {
		var op struct {
			Kind string `json:"kind"`
		}
		_ = json.Unmarshal(raw, &op)
		s.applied = append(s.applied, op.Kind)
	}
	s.mu.Unlock()
	return s.DB.ApplyOps(ctx, family, ops, now)
}

func (s *countingStore) reset() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	applied := s.applied
	s.applied = nil
	return applied
}

// SW-P2: a pass over a catalog that changed nothing writes nothing and announces nothing. Before, every pass ran
// the create op for each listed account (a write transaction each, though the account was bound) and the legacy
// folder cleanup, and the host reloaded its accounts for each.
func TestAPassOverAnUnchangedCatalogWritesAndAnnouncesNothing(t *testing.T) {
	h := newHarness(t)
	counting := &countingStore{DB: h.db}
	h.sw = h.newSwitcher(func(cfg *Config) { cfg.Store = counting })
	h.sw.Pass(h.ctx)
	if h.kind(idA) != "node_backed" || h.kind(idB) != "node_backed" {
		t.Fatalf("setup: the Node's accounts were added: %s %s", h.kind(idA), h.kind(idB))
	}
	if first := counting.reset(); len(first) == 0 {
		t.Fatal("setup: the first pass applied no op")
	}
	announced := len(h.changes.all())
	for range 3 {
		h.clock.Advance(time.Minute)
		h.sw.Pass(h.ctx)
	}
	if applied := counting.reset(); len(applied) != 0 {
		t.Fatalf("passes over an unchanged catalog applied %v", applied)
	}
	if got := len(h.changes.all()); got != announced {
		t.Fatalf("passes over an unchanged catalog announced %d changes", got-announced)
	}
	// A new account on the Node is still added.
	source, _ := h.source(idB)
	if err := h.accounts.RemoveNodeAccount(h.ctx, source); err != nil {
		t.Fatal(err)
	}
	h.exec(`DELETE FROM account_mail_sources WHERE account_id = ?`, idB)
	h.sw.Pass(h.ctx)
	if applied := counting.reset(); !slices.Contains(applied, "CreateNodeBackedAccount") || h.kind(idB) != "node_backed" {
		t.Fatalf("an account the device lacks: applied %v, source %s", applied, h.kind(idB))
	}
}

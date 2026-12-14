package userrecords

import (
	"bytes"
	"context"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// NodeUserRecordSyncTests, ported one for one (Tests/PlainpostAccountRuntimeTests/NodeUserRecords), plus the re-pull
// gap (decision 14).

const node = "30000000-0000-4000-8000-000000000003"

var ctx = context.Background()

func payload(text string) []byte { return []byte(`{"v":"` + text + `"}`) }

func clock() *manualClock { return &manualClock{now: time.Unix(1_900_000_000, 0)} }

func newEngine(state StateStore, consumers ...Consumer) *Engine {
	if state == nil {
		state = &MemoryState{}
	}
	e := New(Config{State: state, Clock: clock()})
	for _, c := range consumers {
		e.Register(c)
	}
	return e
}

func target(t Transport) Target { return Target{NodeID: node, Transport: t, Personal: true} }

// testURNode is target's Node as the store sees it.
var testURNode = sqlite.UserRecordNode{ID: node, Personal: true}

// storeConsumers is the core's consumer factory over db: each pass's consumers keep its Node's side.
func storeConsumers(db Store) func(context.Context, Target) ([]Consumer, error) {
	return func(ctx context.Context, t Target) ([]Consumer, error) {
		return StoreConsumers(ctx, db, sqlite.UserRecordNode{ID: t.NodeID, Personal: t.Personal})
	}
}

func TestAnEditOnOneDeviceReachesTheOther(t *testing.T) {
	server := newFakeServer()
	macRules, phoneRules := newConsumer("mail_rule.v1", nil), newConsumer("mail_rule.v1", nil)
	mac, phone := newEngine(nil, macRules), newEngine(nil, phoneRules)
	macRules.edit("rule-1", payload("mac"))
	if pushed := mac.Sync(ctx, target(server)); pushed.Pushed != 2 {
		t.Fatalf("pushed %d, want 2: the initial upload of rule-1, then the pending edit", pushed.Pushed)
	}
	phone.Sync(ctx, target(server))
	if got := phoneRules.Local()["rule-1"]; !bytes.Equal(got, payload("mac")) {
		t.Fatalf("phone has %s", got)
	}
	if pending, _ := macRules.PendingChanges(ctx); len(pending) != 0 {
		t.Fatal("not acknowledged after the Node accepted it")
	}
}

func TestLastArrivalWinsOnBothDevices(t *testing.T) {
	server := newFakeServer()
	a, b := newConsumer("template.v1", nil), newConsumer("template.v1", nil)
	deviceA, deviceB := newEngine(nil, a), newEngine(nil, b)
	deviceA.Sync(ctx, target(server))
	deviceB.Sync(ctx, target(server))
	a.edit("t", payload("from A"))
	b.edit("t", payload("from B"))
	deviceA.Sync(ctx, target(server)) // A arrives first
	deviceB.Sync(ctx, target(server)) // B arrives last: wins
	deviceA.Sync(ctx, target(server))
	if !bytes.Equal(a.Local()["t"], payload("from B")) || !bytes.Equal(b.Local()["t"], payload("from B")) {
		t.Fatalf("A %s, B %s", a.Local()["t"], b.Local()["t"])
	}
}

// Until the core keeps a base revision (slice 5 of the conversation-state design), the sync sends today's requests:
// member records, no expected revision, which every Node takes.
func TestTheSyncSendsNoScopeAndNoExpectedRevision(t *testing.T) {
	server := newFakeServer()
	rules := newConsumer("mail_rule.v1", nil)
	engine := newEngine(nil, rules)
	rules.edit("rule-1", payload("x"))
	engine.Sync(ctx, target(server))
	rules.edit("rule-1", nil)
	engine.Sync(ctx, target(server))
	scopes, options := server.sent()
	if len(scopes) == 0 || len(options) < 2 {
		t.Fatalf("scopes %v options %v", scopes, options)
	}
	for _, scope := range scopes {
		if scope != "" {
			t.Errorf("a changes request named scope %q", scope)
		}
	}
	for _, o := range options {
		if o != (wire.UserRecordWriteOptions{}) {
			t.Errorf("a write sent options %+v", o)
		}
	}
}

func TestDeletesTravelAsTombstones(t *testing.T) {
	server := newFakeServer()
	a, b := newConsumer("mail_rule.v1", nil), newConsumer("mail_rule.v1", nil)
	deviceA, deviceB := newEngine(nil, a), newEngine(nil, b)
	a.edit("r", payload("x"))
	deviceA.Sync(ctx, target(server))
	deviceB.Sync(ctx, target(server))
	a.edit("r", nil)
	deviceA.Sync(ctx, target(server))
	deviceB.Sync(ctx, target(server))
	if _, ok := b.Local()["r"]; ok {
		t.Fatal("the tombstone didn't reach B")
	}
}

func TestInitialUploadRunsOncePerKindAndNode(t *testing.T) {
	server := newFakeServer()
	rules := newConsumer("mail_rule.v1", map[string][]byte{"r": payload("x")})
	sync := newEngine(nil, rules)
	sync.Sync(ctx, target(server))
	sync.Sync(ctx, target(server))
	if uploads, _ := rules.counts(); uploads != 1 {
		t.Fatalf("uploads %d", uploads)
	}
}

func TestOlderNodeIsReportedUnsupportedAndNothingIsMarkedUploaded(t *testing.T) {
	server := newFakeServer()
	server.setUnsupported(true)
	state := &MemoryState{}
	sync := newEngine(state, newConsumer("mail_rule.v1", map[string][]byte{"r": payload("x")}))
	if report := sync.Sync(ctx, target(server)); !report.Unsupported {
		t.Fatalf("report %+v", report)
	}
	if state.Uploaded("mail_rule.v1", node) {
		t.Fatal("marked uploaded")
	}
}

func TestStaleCursorStartsOverAndUploadsAgain(t *testing.T) {
	server := newFakeServer()
	rules := newConsumer("mail_rule.v1", map[string][]byte{"r": payload("x")})
	sync := newEngine(nil, rules)
	sync.Sync(ctx, target(server))
	server.restoreToEmpty() // the Node came back from an older backup
	sync.Sync(ctx, target(server))
	if uploads, _ := rules.counts(); uploads != 2 {
		t.Fatalf("uploads %d: the device uploads its records to the restored Node", uploads)
	}
	if server.Head() != 1 {
		t.Fatalf("head %d", server.Head())
	}
}

// Issue #84: after a restore to an older backup, new writes on the Node can carry its head past a device's cursor
// before the device asks. The head alone can't tell: the device would skip the new timeline's records between the
// restored head and its cursor, and keep what the Node lost. The page's restore generation tells it: it starts over
// from 0 once, keeps every record, and uploads what the Node lost.
func restoredPastTheCursor(t *testing.T, sendsGeneration bool) (*fakeServer, *memoryConsumer, *memoryConsumer, *Engine, *MemoryState) {
	t.Helper()
	server := newFakeServer()
	if sendsGeneration {
		server.sendGeneration(4)
	}
	other := newConsumer("mail_rule.v1", nil)
	otherSync := newEngine(nil, other)
	// The backup holds r1 only.
	other.edit("r1", payload("one"))
	otherSync.Sync(ctx, Target{NodeID: node, Transport: server, Personal: true})
	saved := server.takeBackup()

	// This device syncs r1 and adds r2: its cursor is past the backup's head.
	state := &MemoryState{}
	rules := newConsumer("mail_rule.v1", nil)
	sync := newEngine(state, rules)
	sync.Sync(ctx, target(server))
	rules.edit("r2", payload("two"))
	sync.RequestSync()
	sync.Sync(ctx, target(server))
	cursor := state.Cursor(node)
	if cursor <= saved.head {
		t.Fatalf("cursor %d before the restore, want past the backup's head %d", cursor, saved.head)
	}

	// The Node is restored to the backup, and another device writes until the head is past the cursor again.
	server.restore(saved)
	for index := 3; server.Head() <= cursor; index++ {
		id := fmt.Sprintf("r%d", index)
		other.edit(id, payload(id))
		otherSync.RequestSync()
		otherSync.Sync(ctx, Target{NodeID: node, Transport: server, Personal: true})
	}
	return server, rules, other, sync, state
}

func TestARestoreUnderANewGenerationIsNoticedPastTheCursorAndRePulledOnce(t *testing.T) {
	server, rules, _, sync, state := restoredPastTheCursor(t, true)
	before := server.pullsFromStart()
	sync.RequestSync()
	sync.Sync(ctx, target(server))
	if got := server.pullsFromStart() - before; got != 1 {
		t.Fatalf("%d pulls from the start after the restore, want exactly 1", got)
	}
	local := rules.Local()
	for _, id := range []string{"r1", "r2", "r3"} {
		if local[id] == nil {
			t.Fatalf("the device lost %s: %v", id, local)
		}
	}
	// What the restore lost, this device uploads again; nothing is there twice.
	if r, ok := server.record("mail_rule.v1", "r2"); !ok || string(r.Payload) != string(payload("two")) {
		t.Fatalf("the Node lacks r2 after the re-pull: %+v %v", r, ok)
	}
	if uploads, resets := rules.counts(); uploads != 2 || resets != 2 {
		t.Fatalf("uploads %d resets %d: first connection, then the restored Node", uploads, resets)
	}
	if generation := storedGeneration(t, state); generation == nil || *generation != 5 {
		t.Fatalf("stored generation %v, want the restored Node's 5", generation)
	}
	// Exactly once: the next passes go on from the cursor.
	sync.RequestSync()
	sync.Sync(ctx, target(server))
	if got := server.pullsFromStart() - before; got != 1 {
		t.Fatalf("%d pulls from the start after a second pass, want still 1", got)
	}
}

// A Node that sends no generation keeps today's behaviour: the head alone decides, so this case is not noticed.
func TestANodeWithoutAGenerationIsReadAsBefore(t *testing.T) {
	server, rules, _, sync, state := restoredPastTheCursor(t, false)
	before := server.pullsFromStart()
	sync.RequestSync()
	sync.Sync(ctx, target(server))
	if got := server.pullsFromStart() - before; got != 0 {
		t.Fatalf("%d pulls from the start, want none: no generation to compare", got)
	}
	if storedGeneration(t, state) != nil {
		t.Fatal("a generation was stored from a Node that sends none")
	}
	if rules.Local()["r3"] != nil {
		t.Fatal("the head-only read was expected to skip revision 3 (the gap #84 closes with the generation)")
	}
}

// A device that first meets a Node's generation (an update of the app) adopts it without starting over.
func TestAFirstGenerationIsAdoptedWithoutStartingOver(t *testing.T) {
	server := newFakeServer()
	rules := newConsumer("mail_rule.v1", map[string][]byte{"r": payload("x")})
	state := &MemoryState{}
	sync := newEngine(state, rules)
	sync.Sync(ctx, target(server))
	server.sendGeneration(7)
	before := server.pullsFromStart()
	sync.RequestSync()
	sync.Sync(ctx, target(server))
	if got := server.pullsFromStart() - before; got != 0 {
		t.Fatalf("%d pulls from the start, want none", got)
	}
	if generation := storedGeneration(t, state); generation == nil || *generation != 7 {
		t.Fatalf("stored generation %v, want 7", generation)
	}
}

func storedGeneration(t *testing.T, state *MemoryState) *uint64 {
	t.Helper()
	s, err := state.LoadState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n := s.Nodes[node]; n != nil {
		return n.Generation
	}
	return nil
}

func TestConsumersResetOnFirstConnectionAndNotOnLaterPassesToTheSameNode(t *testing.T) {
	server := newFakeServer()
	rules := newConsumer("mail_rule.v1", nil)
	sync := newEngine(nil, rules)
	sync.Sync(ctx, target(server))
	sync.Sync(ctx, target(server))
	if _, resets := rules.counts(); resets != 1 {
		t.Fatalf("resets %d", resets)
	}
}

func TestAStaleCursorResetsConsumersAgain(t *testing.T) {
	server := newFakeServer()
	rules := newConsumer("mail_rule.v1", map[string][]byte{"r": payload("x")})
	sync := newEngine(nil, rules)
	sync.Sync(ctx, target(server))
	server.restoreToEmpty()
	sync.Sync(ctx, target(server))
	if _, resets := rules.counts(); resets != 2 {
		t.Fatalf("resets %d: first connection, then the restored Node", resets)
	}
}

// #76: each membership's Node keeps its own progress. A Node seen for the first time starts over (reset, initial
// upload); going back to one already synced doesn't, and its cursor is where it was.
func TestANewNodeStartsOverAndGoingBackToAnotherDoesNot(t *testing.T) {
	server, otherServer := newFakeServer(), newFakeServer()
	rules := newConsumer("mail_rule.v1", map[string][]byte{"r": payload("x")})
	state := &MemoryState{}
	sync := newEngine(state, rules)
	other := "40000000-0000-4000-8000-000000000004"
	sync.Sync(ctx, target(server))
	sync.Sync(ctx, Target{NodeID: other, Transport: otherServer})
	pulls := server.pullsFromStart()
	sync.RequestSync()
	sync.Sync(ctx, target(server)) // back to the first: its progress is its own
	if uploads, resets := rules.counts(); resets != 2 || uploads != 2 {
		t.Fatalf("resets %d uploads %d: one first connection per Node", resets, uploads)
	}
	if server.pullsFromStart() != pulls || state.Cursor(node) != server.Head() || state.Cursor(other) != otherServer.Head() {
		t.Fatalf("pulls from 0 %d → %d, cursors %d/%d", pulls, server.pullsFromStart(), state.Cursor(node), state.Cursor(other))
	}
}

func TestAConsumerThatCannotResetIsLeftOutAndRetriedWhileTheOthersSync(t *testing.T) {
	server := newFakeServer()
	rules := newConsumer("mail_rule.v1", map[string][]byte{"r": payload("x")})
	templates := newConsumer("template.v1", map[string][]byte{"t": payload("y")})
	templates.set(func(c *memoryConsumer) { c.failReset = true })
	sync := newEngine(nil, rules, templates)

	first := sync.Sync(ctx, target(server))
	if !reflect.DeepEqual(first.FailedKinds, []string{"template.v1"}) || first.Failed {
		t.Fatalf("first %+v: one consumer's reset doesn't fail the pass", first)
	}
	if ruleUploads, _ := rules.counts(); ruleUploads != 1 {
		t.Fatal("the other kind didn't sync")
	}
	if templateUploads, _ := templates.counts(); templateUploads != 0 {
		t.Fatal("the kind that couldn't reset uploaded")
	}

	templates.set(func(c *memoryConsumer) { c.failReset = false })
	second := sync.Sync(ctx, target(server))
	if len(second.FailedKinds) != 0 {
		t.Fatalf("second %+v", second)
	}
	ruleUploads, _ := rules.counts()
	templateUploads, templateResets := templates.counts()
	if ruleUploads != 1 || templateUploads != 1 || templateResets != 1 {
		t.Fatalf("rule uploads %d, template uploads %d, template resets %d", ruleUploads, templateUploads, templateResets)
	}
}

func TestAnInactiveConsumerIsSkippedAndItsInitialUploadIsNotMarkedDone(t *testing.T) {
	server := newFakeServer()
	state := &MemoryState{}
	templates := newConsumer("template.v1", map[string][]byte{"t": payload("mine")})
	templates.set(func(c *memoryConsumer) { c.inactive = true })
	templates.edit("t2", payload("edited"))
	sync := newEngine(state, templates)
	report := sync.Sync(ctx, target(server))
	uploads, _ := templates.counts()
	if report.Pushed != 0 || uploads != 0 || len(templates.applied) != 0 || server.Head() != 0 {
		t.Fatalf("report %+v uploads %d head %d", report, uploads, server.Head())
	}
	if state.Uploaded("template.v1", node) {
		t.Fatal("marked uploaded")
	}
}

func TestAConsumerThatBecomesActiveUploadsWhatItMadeAndAppliesWhatWasPulledMeanwhile(t *testing.T) {
	server := newFakeServer()
	// Another device already put a template on the Node.
	other := newConsumer("template.v1", nil)
	other.edit("from-other", payload("theirs"))
	newEngine(nil, other).Sync(ctx, target(server))

	templates := newConsumer("template.v1", map[string][]byte{"made-while-off": payload("mine")})
	templates.set(func(c *memoryConsumer) { c.inactive = true })
	sync := newEngine(nil, templates)
	sync.Sync(ctx, target(server))
	sync.Sync(ctx, target(server))
	if _, ok := templates.Local()["from-other"]; ok {
		t.Fatal("applied while inactive")
	}

	templates.set(func(c *memoryConsumer) { c.inactive = false })
	sync.Sync(ctx, target(server))
	if !bytes.Equal(templates.Local()["from-other"], payload("theirs")) {
		t.Fatal("not pulled again from the start")
	}
	if uploads, _ := templates.counts(); uploads != 1 {
		t.Fatalf("uploads %d", uploads)
	}
	fresh := newConsumer("template.v1", nil)
	newEngine(nil, fresh).Sync(ctx, target(server))
	if !bytes.Equal(fresh.Local()["made-while-off"], payload("mine")) || !bytes.Equal(fresh.Local()["from-other"], payload("theirs")) {
		t.Fatalf("fresh has %v", fresh.Local())
	}
}

func TestActivatingOneConsumerDoesNotUploadOrResetTheOthers(t *testing.T) {
	server := newFakeServer()
	rules := newConsumer("mail_rule.v1", map[string][]byte{"r": payload("x")})
	templates := newConsumer("template.v1", map[string][]byte{"t": payload("y")})
	templates.set(func(c *memoryConsumer) { c.inactive = true })
	sync := newEngine(nil, rules, templates)
	sync.Sync(ctx, target(server))
	templates.set(func(c *memoryConsumer) { c.inactive = false })
	sync.Sync(ctx, target(server))
	sync.Sync(ctx, target(server))
	ruleUploads, ruleResets := rules.counts()
	templateUploads, templateResets := templates.counts()
	if ruleUploads != 1 || ruleResets != 1 || templateUploads != 1 || templateResets != 2 || server.Head() != 2 {
		t.Fatalf("rules %d/%d templates %d/%d head %d", ruleUploads, ruleResets, templateUploads, templateResets, server.Head())
	}
}

func TestAConsumerThatStaysActiveIsNotResetByLaterPasses(t *testing.T) {
	server := newFakeServer()
	templates := newConsumer("template.v1", nil)
	sync := newEngine(nil, templates)
	for range 3 {
		sync.Sync(ctx, target(server))
	}
	if _, resets := templates.counts(); resets != 1 {
		t.Fatalf("resets %d", resets)
	}
}

func TestRejectedChangeDoesNotBlockTheOthers(t *testing.T) {
	server := newFakeServer()
	rules := newConsumer("mail_rule.v1", nil)
	sync := newEngine(nil, rules)
	sync.Sync(ctx, target(server))
	rules.edit("big", bytes.Repeat([]byte{0x20}, wire.MaxUserRecordPayloadBytes+1))
	rules.edit("ok", payload("fine"))
	report := sync.Sync(ctx, target(server))
	if len(report.RejectedOperationIDs) != 1 || report.Pushed != 1 {
		t.Fatalf("report %+v: the other change still goes", report)
	}
	if pending, _ := rules.PendingChanges(ctx); len(pending) != 0 {
		t.Fatal("the refused change wasn't dropped, or the other not acknowledged")
	}
}

// A change the Node refuses is never sent again: the next pass pushes nothing.
func TestARefusedChangeIsNotSentAgain(t *testing.T) {
	server := newFakeServer()
	rules := newConsumer("mail_rule.v1", nil)
	sync := newEngine(nil, rules)
	sync.Sync(ctx, target(server))
	rules.edit("big", bytes.Repeat([]byte{0x20}, wire.MaxUserRecordPayloadBytes+1))
	first := sync.Sync(ctx, target(server))
	second := sync.Sync(ctx, target(server))
	if len(first.RejectedOperationIDs) != 1 || len(second.RejectedOperationIDs) != 0 || second.Pushed != 0 || second.Failed {
		t.Fatalf("first %+v second %+v", first, second)
	}
}

func TestAFailingApplyKeepsTheCursorSoTheNextSyncRetries(t *testing.T) {
	server := newFakeServer()
	writer := newConsumer("mail_rule.v1", nil)
	newEngine(nil, writer).Sync(ctx, target(server))
	writer.edit("r", payload("x"))
	newEngine(nil, writer).Sync(ctx, target(server))
	state := &MemoryState{}
	reader := newConsumer("mail_rule.v1", nil)
	sync := newEngine(state, reader)
	reader.set(func(c *memoryConsumer) { c.failApply = true })
	failed := sync.Sync(ctx, target(server))
	if !reflect.DeepEqual(failed.FailedKinds, []string{"mail_rule.v1"}) || state.Cursor(node) != 0 {
		t.Fatalf("report %+v cursor %d", failed, state.Cursor(node))
	}
	reader.set(func(c *memoryConsumer) { c.failApply = false })
	sync.Sync(ctx, target(server))
	if !bytes.Equal(reader.Local()["r"], payload("x")) {
		t.Fatal("not retried")
	}
}

func TestSyncIfDueRespectsTheIntervalUnlessRequested(t *testing.T) {
	server := newFakeServer()
	c := clock()
	rules := newConsumer("mail_rule.v1", nil)
	sync := New(Config{State: &MemoryState{}, MinimumInterval: 60 * time.Second, Clock: c})
	sync.Register(rules)
	sync.SyncIfDue(ctx, target(server)) // the first run is always due
	rules.edit("r", payload("x"))
	sync.SyncIfDue(ctx, target(server)) // within 60 s: skipped
	if server.Head() != 0 {
		t.Fatalf("head %d: ran within the interval", server.Head())
	}
	sync.RequestSync()
	sync.SyncIfDue(ctx, target(server))
	if server.Head() != 1 {
		t.Fatalf("head %d", server.Head())
	}
	rules.edit("r2", payload("y"))
	c.advance(61 * time.Second)
	sync.SyncIfDue(ctx, target(server)) // the interval has passed
	if server.Head() != 2 {
		t.Fatalf("head %d: didn't run after the interval", server.Head())
	}
}

func TestUnknownKindsAreLeftOnTheNode(t *testing.T) {
	server := newFakeServer()
	if _, err := server.putAsOther(ctx, "future_thing.v2", "x", "op", []byte("{}")); err != nil {
		t.Fatal(err)
	}
	rules := newConsumer("mail_rule.v1", nil)
	report := newEngine(nil, rules).Sync(ctx, target(server))
	if report.Failed {
		t.Fatal("failed")
	}
	for _, applied := range rules.applied {
		if len(applied) != 0 {
			t.Fatal("applied a record of another kind")
		}
	}
}

// A device updated after another one synced a new kind pulled past that record while it had no consumer for it.
// Once updated, the new consumer must still see it, so it doesn't take the Node for empty and upload over it.
func TestAKindAddedByAnUpdatePullsWhatTheCursorAlreadyPassed(t *testing.T) {
	server := newFakeServer()
	if _, err := server.putAsOther(ctx, "writing_style.v1", "default", "op-mac", payload("mac")); err != nil {
		t.Fatal(err)
	}
	state := &MemoryState{}
	rules := newConsumer("mail_rule.v1", nil)
	newEngine(state, rules).Sync(ctx, target(server))

	style := newConsumer("writing_style.v1", map[string][]byte{"default": payload("phone")})
	newEngine(state, rules, style).Sync(ctx, target(server))
	if !bytes.Equal(style.Local()["default"], payload("mac")) {
		t.Fatalf("style has %s: the record synced before the update must reach the new consumer", style.Local()["default"])
	}
	if uploads, _ := rules.counts(); uploads != 1 {
		t.Fatal("a kind already synced uploaded again")
	}
}

// slowTransport is SlowCountingTransport: a slow changes page, counted puts.
type slowTransport struct {
	base *fakeServer
	mu   sync.Mutex
	puts int
}

func (s *slowTransport) Changes(ctx context.Context, scope string, since uint64, limit int) (wire.UserRecordChanges, error) {
	time.Sleep(30 * time.Millisecond)
	return s.base.Changes(ctx, scope, since, limit)
}

func (s *slowTransport) Put(ctx context.Context, kind, recordID, operationID string, p []byte, options wire.UserRecordWriteOptions) (wire.UserRecordResult, error) {
	s.mu.Lock()
	s.puts++
	s.mu.Unlock()
	return s.base.Put(ctx, kind, recordID, operationID, p, options)
}

func (s *slowTransport) Delete(ctx context.Context, kind, recordID, operationID string, options wire.UserRecordWriteOptions) (wire.UserRecordResult, error) {
	return s.base.Delete(ctx, kind, recordID, operationID, options)
}

func TestOverlappingSyncsRunOneInitialUploadAndKeepTheCursorMonotonic(t *testing.T) {
	server := newFakeServer()
	transport := &slowTransport{base: server}
	state := &MemoryState{}
	rules := newConsumer("mail_rule.v1", map[string][]byte{"r": payload("x")})
	engine := newEngine(state, rules)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() { defer wg.Done(); engine.Sync(ctx, target(transport)) }()
	}
	wg.Wait()
	if uploads, _ := rules.counts(); uploads != 1 {
		t.Fatalf("uploads %d", uploads)
	}
	if transport.puts != 1 {
		t.Fatalf("puts %d: the record is uploaded exactly once", transport.puts)
	}
	if !slices.IsSorted(state.writes) {
		t.Fatalf("cursor writes %v: the cursor moved backwards", state.writes)
	}
}

func TestAnOverlappingCallMakesTheRunningPassGoAroundAgain(t *testing.T) {
	server := newFakeServer()
	transport := &slowTransport{base: server}
	rules := newConsumer("mail_rule.v1", nil)
	sync := newEngine(nil, rules)
	sync.Sync(ctx, target(transport))
	done := make(chan Report)
	go func() { done <- sync.Sync(ctx, target(transport)) }()
	time.Sleep(10 * time.Millisecond)
	rules.edit("late", payload("edit made during the pass"))
	if overlapped := sync.Sync(ctx, target(transport)); !reflect.DeepEqual(overlapped, Report{}) {
		t.Fatalf("overlapping call did work of its own: %+v", overlapped)
	}
	<-done
	if server.Head() != 1 {
		t.Fatalf("head %d: the running pass didn't push the late edit", server.Head())
	}
}

func TestOneKindFailingToApplyDoesNotStarveTheOthers(t *testing.T) {
	server := newFakeServer()
	writer, writerTemplates := newConsumer("mail_rule.v1", nil), newConsumer("template.v1", nil)
	writerSync := newEngine(nil, writer, writerTemplates)
	writerSync.Sync(ctx, target(server))
	writer.edit("r", payload("rule"))
	writerTemplates.edit("t", payload("template"))
	writerSync.Sync(ctx, target(server))
	state := &MemoryState{}
	rules, templates := newConsumer("mail_rule.v1", nil), newConsumer("template.v1", nil)
	reader := newEngine(state, rules, templates)
	rules.set(func(c *memoryConsumer) { c.failApply = true })
	report := reader.Sync(ctx, target(server))
	if !reflect.DeepEqual(report.FailedKinds, []string{"mail_rule.v1"}) {
		t.Fatalf("report %+v", report)
	}
	if !bytes.Equal(templates.Local()["t"], payload("template")) {
		t.Fatal("the other kind didn't apply")
	}
	if state.Cursor(node) != 0 {
		t.Fatal("the cursor moved past a failed kind")
	}
	rules.set(func(c *memoryConsumer) { c.failApply = false })
	reader.Sync(ctx, target(server))
	if !bytes.Equal(rules.Local()["r"], payload("rule")) {
		t.Fatal("the failed kind wasn't offered again")
	}
}

// stuckTransport always says more without advancing.
type stuckTransport struct{}

func (stuckTransport) Changes(_ context.Context, _ string, since uint64, _ int) (wire.UserRecordChanges, error) {
	return wire.UserRecordChanges{Revision: since, More: true}, nil
}
func (stuckTransport) Put(context.Context, string, string, string, []byte, wire.UserRecordWriteOptions) (wire.UserRecordResult, error) {
	return wire.UserRecordResult{}, ErrUnsupported
}
func (stuckTransport) Delete(context.Context, string, string, string, wire.UserRecordWriteOptions) (wire.UserRecordResult, error) {
	return wire.UserRecordResult{}, ErrUnsupported
}

func TestAPageThatSaysMoreWithoutAdvancingEndsThePull(t *testing.T) {
	if report := newEngine(nil, newConsumer("mail_rule.v1", nil)).Sync(ctx, target(stuckTransport{})); report.Failed {
		t.Fatalf("report %+v", report)
	}
}

// The re-pull gap, ported as is and pinned (phase 6 plan, decision 14; NodeUserRecordSync.swift:93–101, :144–174):
// resetForNewNode keeps local records, so after a re-pull the initial upload pushes every record the pull didn't
// bring down. A record another device deleted, on a Node that no longer has its tombstone (restored from a backup),
// is uploaded again and comes back on every device. A fix needs the Node to keep tombstones; when it lands, this test
// changes visibly.
func TestARecordDeletedOnANodeWithoutItsTombstoneIsUploadedAgain(t *testing.T) {
	server := newFakeServer()
	mac := newConsumer("mail_rule.v1", map[string][]byte{"r": payload("x")})
	phone := newConsumer("mail_rule.v1", nil)
	macSync, phoneSync := newEngine(nil, mac), newEngine(nil, phone)
	macSync.Sync(ctx, target(server))
	phoneSync.Sync(ctx, target(server))
	phone.edit("r", nil) // the phone deletes the rule: a tombstone on the Node
	phoneSync.Sync(ctx, target(server))
	if r, _ := server.record("mail_rule.v1", "r"); !r.Deleted {
		t.Fatal("setup: the tombstone isn't on the Node")
	}

	server.restoreToEmpty() // the Node comes back from a backup that has neither the rule nor its tombstone
	macSync.Sync(ctx, target(server))

	r, ok := server.record("mail_rule.v1", "r")
	if !ok || r.Deleted || !bytes.Equal(r.Payload, payload("x")) {
		t.Fatalf("the Node has %+v (present %v): today the Mac uploads the deleted rule again", r, ok)
	}
	phoneSync.Sync(ctx, target(server))
	if !bytes.Equal(phone.Local()["r"], payload("x")) {
		t.Fatal("today the deleted rule comes back on the phone too")
	}
}

// NodeUserRecordSyncStateWriteTests: a pass that changes nothing stores nothing.
func TestUnchangedStateWritesNothing(t *testing.T) {
	server := newFakeServer()
	state := &MemoryState{}
	sync := newEngine(state, newConsumer("mail_rule.v1", nil))
	sync.Sync(ctx, target(server))
	writes := len(state.writes)
	sync.Sync(ctx, target(server))
	if len(state.writes) != writes {
		t.Fatalf("an unchanged pass stored the state %d times", len(state.writes)-writes)
	}
}

// failingSaves is a MemoryState whose saves fail once failing is set.
type failingSaves struct {
	MemoryState
	failing bool
}

func (f *failingSaves) SaveState(ctx context.Context, s State) error {
	if f.failing {
		return context.DeadlineExceeded
	}
	return f.MemoryState.SaveState(ctx, s)
}

// A pass whose activation state can't be stored stops there, as after every other save: nothing is pulled or pushed
// on a state that isn't kept.
func TestAPassStopsWhenTheActivationStateIsNotStored(t *testing.T) {
	server := newFakeServer()
	rulesHere := newConsumer("mail_rule.v1", nil)
	state := &failingSaves{}
	e := newEngine(state, rulesHere)
	rulesHere.set(func(c *memoryConsumer) { c.inactive = true })
	e.Sync(ctx, target(server))
	// Active again: the activation changes the state (reset, cursor 0), and that save fails.
	rulesHere.set(func(c *memoryConsumer) { c.inactive = false })
	rulesHere.edit("rule-1", payload("x"))
	state.failing = true
	pulls := server.pullCount()
	e.RequestSync()
	report := e.Sync(ctx, target(server))
	if !report.Failed || report.Pushed != 0 || server.pullCount() != pulls {
		t.Fatalf("report %+v, %d pulls after the failed save", report, server.pullCount()-pulls)
	}
}

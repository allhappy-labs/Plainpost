package userrecords

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
)

// Record is a record pulled from the Node (NodeUserRecord): Payload is nil when Deleted.
type Record struct {
	Kind     string
	RecordID string
	Revision int64
	Payload  []byte
	Deleted  bool
}

// Change is a local edit waiting for the Node (NodeUserRecordChange): OperationID is its idempotency key; Payload nil
// is a delete.
type Change struct {
	OperationID string
	RecordID    string
	Payload     []byte
}

// ErrNotReady is InitialUpload's answer while the host hasn't answered its first-upload request: the kind's initial
// upload stays not done, without failing the kind, and is asked again next pass.
var ErrNotReady = errors.New("userrecords: the initial upload waits for the host")

// Consumer is a feature's local store of one record kind (NodeUserRecordConsumer):
//   - ApplyRemote: last write wins per record; never overwrite a record with an unacknowledged local change. An error
//     means the local store failed: the page is offered again next time.
//   - InitialUpload: once per Node, after the first pull; only local-only records.
//   - Active: false while the feature can't sync with this Node. The sync skips it entirely and doesn't mark its
//     initial upload done; the first pass where it is active again starts it over (ResetForNewNode, cursor 0, initial
//     upload again), so a consumer skips revisions it already applied.
//   - ResetForNewNode: forget what is known about the Node's side; keep the local records and their waiting changes.
type Consumer interface {
	Kind() string
	Active(ctx context.Context) bool
	PendingChanges(ctx context.Context) ([]Change, error)
	Acknowledge(ctx context.Context, operationIDs []string) error
	ApplyRemote(ctx context.Context, records []Record) error
	InitialUpload(ctx context.Context) ([]Change, error)
	ResetForNewNode(ctx context.Context) error
}

// Report is one sync's outcome (NodeUserRecordSyncReport).
type Report struct {
	Pulled               int
	Pushed               int
	RejectedOperationIDs []string
	FailedKinds          []string
	// WaitingKinds are host kinds whose initial upload waits for the host (ErrNotReady).
	WaitingKinds []string
	// Unsupported: the Node predates user records (404). Nothing was pushed or marked.
	Unsupported bool
	// Failed: the Node could not be reached or answered unexpectedly (or the state couldn't be stored); the next
	// tick retries.
	Failed bool
}

func (r *Report) merge(other Report) {
	r.Pulled += other.Pulled
	r.Pushed += other.Pushed
	r.RejectedOperationIDs = append(r.RejectedOperationIDs, other.RejectedOperationIDs...)
	r.FailedKinds = append(r.FailedKinds, other.FailedKinds...)
	r.WaitingKinds = append(r.WaitingKinds, other.WaitingKinds...)
	r.Unsupported = r.Unsupported || other.Unsupported
	r.Failed = r.Failed || other.Failed
}

func (r *Report) failKind(kind string) { r.FailedKinds = append(r.FailedKinds, kind) }

// Target is the Node a pass runs against and the way to it: one membership's (#76). Personal: it is the person's
// personal membership's Node, which also carries the records that belong to no Node-backed account. Audience is the
// membership's ("personal" or "team"; "" when the caller doesn't know it), kept for its release (NodeState.Team).
// Since is the engine's Epoch when the caller chose this Node (0: when Sync is called): a pass against a Node that
// Forget released after that doesn't run, so a caller that picked the Node from a list of memberships taken before
// the release can't start it over as a first connection.
type Target struct {
	NodeID    string
	Transport Transport
	Personal  bool
	Audience  string
	Since     uint64
}

// Audiences of a Target.
const (
	AudiencePersonal = "personal"
	AudienceTeam     = "team"
)

// Config builds an Engine.
type Config struct {
	State StateStore
	// Consumers adds the consumers a pass against target syncs to the registered ones (a registered kind wins); nil
	// adds none. A consumer it gives keeps target's side apart from every other Node's; a registered one serves every
	// Node as one.
	Consumers func(ctx context.Context, target Target) ([]Consumer, error)
	// MinimumInterval is SyncIfDue's interval (default 60 s).
	MinimumInterval time.Duration
	Clock           nodeclient.Clock
}

// Engine is NodeUserRecordSync: one pass at a time, over every membership's Node (#76). Each Node has its own
// interval, request and stored progress; a pass runs against one Node.
type Engine struct {
	config Config

	mu        sync.Mutex
	consumers map[string]Consumer
	// lastSync is each Node's last pass; requested the Nodes asked again (a failed pass); requestedAt counts
	// RequestSync calls, and seen[node] is the count a Node's last pass started after.
	lastSync    map[string]time.Time
	requested   map[string]bool
	requestedAt uint64
	seen        map[string]uint64
	running     bool
	// rerun is the Nodes a call asked for while a pass ran, by Node (the newest target wins), run after it.
	rerun map[string]Target
	// passing serialises a pass against Forget.
	passing sync.Mutex
	// epoch counts Forget calls (from 1); released[node] is the epoch its last Forget made. A Target chosen before it
	// (Since < released[node]) is stale.
	epoch    uint64
	released map[string]uint64
}

// New makes an engine; the first SyncIfDue of each Node runs.
func New(config Config) *Engine {
	if config.MinimumInterval == 0 {
		config.MinimumInterval = 60 * time.Second
	}
	return &Engine{config: config, consumers: map[string]Consumer{}, lastSync: map[string]time.Time{},
		requested: map[string]bool{}, seen: map[string]uint64{}, requestedAt: 1, rerun: map[string]Target{}, epoch: 1,
		released: map[string]uint64{}}
}

// Epoch is the engine's release count, for Target.Since: a caller that chooses a Node to sync (from the running
// memberships) takes it first.
func (e *Engine) Epoch() uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.epoch
}

// stale is whether Forget released target's Node after the caller chose it. Call with e.mu held.
func (e *Engine) stale(target Target) bool { return target.Since < e.released[target.NodeID] }

// since is target with Since set to now when the caller left it 0. Call with e.mu held.
func (e *Engine) since(target Target) Target {
	if target.Since == 0 {
		target.Since = e.epoch
	}
	return target
}

// Register adds a consumer, one per kind; a later one replaces it.
func (e *Engine) Register(consumer Consumer) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.consumers[consumer.Kind()] = consumer
}

// RequestSync makes every Node's next SyncIfDue run regardless of the interval (a local edit, the app coming
// forward: the edit's membership is the store's to tell, so each Node looks).
func (e *Engine) RequestSync() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.requestedAt++
}

// requestNode makes node's next SyncIfDue run (its pass failed).
func (e *Engine) requestNode(node string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.requested[node] = true
}

// SyncIfDue runs a pass against target's Node when one was requested or its interval has passed since its last.
func (e *Engine) SyncIfDue(ctx context.Context, target Target) Report {
	e.mu.Lock()
	target = e.since(target)
	if e.stale(target) {
		e.mu.Unlock()
		return Report{}
	}
	node := target.NodeID
	last, synced := e.lastSync[node]
	due := e.requested[node] || e.seen[node] < e.requestedAt || !synced || e.config.Clock.Now().Sub(last) >= e.config.MinimumInterval
	e.mu.Unlock()
	if !due {
		return Report{}
	}
	return e.Sync(ctx, target)
}

// Sync runs passes until no call overlapped: a call made while a pass runs returns an empty report and makes the
// engine run a pass against its Node once the running one ends (the newest target per Node; the running Node goes
// around once more), so edits made meanwhile don't wait for the next tick.
func (e *Engine) Sync(ctx context.Context, target Target) Report {
	e.mu.Lock()
	target = e.since(target)
	if e.stale(target) {
		e.mu.Unlock()
		return Report{}
	}
	if e.running {
		e.rerun[target.NodeID] = target
		e.mu.Unlock()
		return Report{}
	}
	e.running = true
	e.mu.Unlock()
	var total Report
	for {
		e.mu.Lock()
		delete(e.rerun, target.NodeID)
		e.mu.Unlock()
		total.merge(e.pass(ctx, target))
		e.mu.Lock()
		if len(e.rerun) == 0 || ctx.Err() != nil {
			clear(e.rerun)
			e.running = false
			e.mu.Unlock()
			return total
		}
		nodes := make([]string, 0, len(e.rerun))
		for node := range e.rerun {
			nodes = append(nodes, node)
		}
		sort.Strings(nodes)
		next := nodes[0]
		if _, again := e.rerun[target.NodeID]; again {
			next = target.NodeID
		}
		target = e.rerun[next]
		e.mu.Unlock()
	}
}

// Forget removes node from the sync (its membership was released, #76): no pass runs meanwhile, release runs with
// whether the last pass knew it as a team membership's (NodeState.Team), then its stored progress goes. A Node the
// state doesn't know (no pass ever ran against it) reads as not a team's, failing safe: nothing says its records
// belong to a team, so they stay on this device as the person's rather than being deleted. A later call for the same
// Node starts it over as a first connection; a call whose Target was chosen before (Target.Since) doesn't run.
func (e *Engine) Forget(ctx context.Context, node string, release func(team bool) error) error {
	e.passing.Lock()
	defer e.passing.Unlock()
	s, err := loadState(ctx, e.config.State)
	if err != nil {
		return err
	}
	team := false
	if n := s.state.Nodes[node]; n != nil {
		team = n.Team
	}
	if release != nil {
		if err := release(team); err != nil {
			return err
		}
	}
	delete(s.state.Nodes, node)
	if s.state.LastNode == node {
		s.state.LastNode = ""
	}
	if err := s.save(ctx); err != nil {
		return err
	}
	e.mu.Lock()
	e.epoch++
	e.released[node] = e.epoch
	delete(e.lastSync, node)
	delete(e.requested, node)
	delete(e.seen, node)
	delete(e.rerun, node)
	e.mu.Unlock()
	return nil
}

// Nodes are the Nodes the stored progress names, sorted.
func (e *Engine) Nodes(ctx context.Context) ([]string, error) {
	s, err := e.config.State.LoadState(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(s.Nodes))
	for node := range s.Nodes {
		out = append(out, node)
	}
	sort.Strings(out)
	return out, nil
}

// ImportState merges a host's own sync state into the stored one (MergeImport; ImportUserRecordSyncState, P6-u4),
// between passes: false, with nothing changed, while a pass runs (its save would overwrite the merge). A pass can't
// start meanwhile: Sync waits for the engine's lock, held for the merge's two store calls. The next SyncIfDue runs.
func (e *Engine) ImportState(ctx context.Context, imported State, isHost func(kind string) bool) (bool, error) {
	e.mu.Lock()
	if e.running {
		e.mu.Unlock()
		return false, nil
	}
	err := func() error {
		s, err := e.config.State.LoadState(ctx)
		if err != nil {
			return err
		}
		before, err := json.Marshal(s)
		if err != nil {
			return err
		}
		MergeImport(&s, imported, isHost)
		after, err := json.Marshal(s)
		if err != nil || bytes.Equal(before, after) {
			return err
		}
		return e.config.State.SaveState(ctx, s)
	}()
	if err == nil {
		e.requestedAt++
	}
	e.mu.Unlock()
	return err == nil, err
}

func (e *Engine) all(ctx context.Context, target Target) ([]Consumer, error) {
	e.mu.Lock()
	byKind := make(map[string]Consumer, len(e.consumers))
	for kind, c := range e.consumers {
		byKind[kind] = c
	}
	e.mu.Unlock()
	if e.config.Consumers != nil {
		more, err := e.config.Consumers(ctx, target)
		if err != nil {
			return nil, err
		}
		for _, c := range more {
			if _, taken := byKind[c.Kind()]; !taken {
				byKind[c.Kind()] = c
			}
		}
	}
	kinds := make([]string, 0, len(byKind))
	for kind := range byKind {
		kinds = append(kinds, kind)
	}
	sort.Strings(kinds)
	out := make([]Consumer, len(kinds))
	for i, kind := range kinds {
		out[i] = byKind[kind]
	}
	return out, nil
}

// pass is one NodeUserRecordSync pass against target's Node.
func (e *Engine) pass(ctx context.Context, target Target) (report Report) {
	e.passing.Lock()
	defer e.passing.Unlock()
	node := target.NodeID
	e.mu.Lock()
	if e.stale(target) {
		// Forget ran between the call and this pass (a rerun queued, or a caller's list of memberships from before).
		e.mu.Unlock()
		return report
	}
	delete(e.requested, node)
	e.seen[node], e.lastSync[node] = e.requestedAt, e.config.Clock.Now()
	e.mu.Unlock()
	defer func() {
		if report.Failed {
			e.requestNode(node)
		}
	}()
	everyConsumer, err := e.all(ctx, target)
	if err != nil {
		report.Failed = true
		return report
	}
	if len(everyConsumer) == 0 {
		return report
	}
	s, err := loadState(ctx, e.config.State)
	if err != nil {
		report.Failed = true
		return report
	}
	cannotReset := map[string]bool{}
	if s.state.Nodes[node] == nil {
		// The first connection to this Node (a new membership, a replaced Node): what the consumers know of its side
		// belongs to no history they share with it. Start over. Another Node's progress stays: each keeps its own.
		s.reset(node)
		cannotReset = e.resetConsumers(ctx, everyConsumer, node, s, &report)
	}
	s.state.Version = max(s.state.Version, StateVersion)
	s.state.LastNode = node
	switch target.Audience {
	case AudiencePersonal:
		s.node(node).Team = false
	case AudienceTeam:
		s.node(node).Team = true
	default:
		s.node(node)
	}
	if s.save(ctx) != nil {
		report.Failed = true
		return report
	}
	registered, saved := e.activeConsumers(ctx, everyConsumer, cannotReset, node, s, &report)
	if !saved {
		report.Failed = true
		return report
	}
	err = e.pull(ctx, registered, target, s, &report)
	switch {
	case errors.Is(err, ErrUnsupported):
		report.Unsupported = true
		return report
	case errors.Is(err, ErrStaleCursor):
		// The Node came back from an older backup (its head is below the cursor, or its restore generation is not
		// the one the cursor was read under): start over and upload again.
		s.reset(node)
		failedReset := e.resetConsumers(ctx, everyConsumer, node, s, &report)
		registered = slices.DeleteFunc(registered, func(c Consumer) bool { return failedReset[c.Kind()] })
		if err := e.pull(ctx, registered, target, s, &report); err != nil {
			report.Failed = true
			return report
		}
	case err != nil:
		report.Failed = true
		return report
	}
	for _, consumer := range registered {
		kind := consumer.Kind()
		if s.uploaded(kind, node) || slices.Contains(report.FailedKinds, kind) {
			continue
		}
		changes, err := consumer.InitialUpload(ctx)
		if errors.Is(err, ErrNotReady) {
			report.WaitingKinds = append(report.WaitingKinds, kind)
			continue
		}
		if err != nil {
			report.failKind(kind)
			continue
		}
		if e.push(ctx, changes, consumer, target, &report) {
			s.markUploaded(kind, node)
			if s.save(ctx) != nil {
				report.Failed = true
				return report
			}
		}
	}
	for _, consumer := range registered {
		if slices.Contains(report.WaitingKinds, consumer.Kind()) {
			// The host decides its first upload before its waiting changes go (Swift's pass ran the first upload,
			// then pushed): a record it queued meanwhile goes once, with the answer, not twice.
			continue
		}
		changes, err := consumer.PendingChanges(ctx)
		if err != nil {
			report.failKind(consumer.Kind())
			continue
		}
		e.push(ctx, changes, consumer, target, &report)
	}
	if report.Pushed > 0 && len(report.FailedKinds) == 0 && !report.Failed {
		// Move the cursor past this device's own writes, so a later restore of the Node to an older backup shows up
		// as a stale cursor.
		_ = e.pull(ctx, registered, target, s, &report)
	}
	return report
}

// activeConsumers are the consumers whose feature syncs now (NodeUserRecordSync.activeConsumers). An inactive one is
// left out of the whole pass and remembered as inactive for this Node. One active again starts over for this Node:
// reset, its records pulled again from cursor 0 (the cursor is shared; other kinds skip revisions they applied),
// and its initial upload run again. One that can't reset is left out of this pass and stays inactive, so the next
// pass tries again. false: the state couldn't be stored, and the pass stops (as after every other save).
func (e *Engine) activeConsumers(ctx context.Context, all []Consumer, skipping map[string]bool, node string, s *stateHandle, report *Report) ([]Consumer, bool) {
	var active []Consumer
	for _, consumer := range all {
		kind := consumer.Kind()
		if skipping[kind] {
			continue
		}
		if !consumer.Active(ctx) {
			s.setInactive(true, kind, node)
			continue
		}
		if s.inactive(kind, node) {
			if err := consumer.ResetForNewNode(ctx); err != nil {
				report.failKind(kind)
				continue
			}
			s.clearUploaded(kind, node)
			s.setCursor(0, node)
			s.setInactive(false, kind, node)
		} else if !s.uploaded(kind, node) && s.cursor(node) > 0 && !awaitingHost(consumer) {
			// A kind this device didn't sync yet (one an update added, or whose first upload failed): the shared
			// cursor may be past its records. Pull from the start so it sees them before its initial upload decides
			// what the Node lacks. Once per request to the host: while the host hasn't answered, the records were
			// pulled already (the pass that asked rewound first), and pulling the whole history again each pass
			// would change nothing.
			s.setCursor(0, node)
		}
		active = append(active, consumer)
	}
	return active, s.save(ctx) == nil
}

// HostAwaiter is a consumer whose initial upload is answered by the host, asynchronously (a host kind of the core's
// store): AwaitingHost is true while a request is out.
type HostAwaiter interface {
	AwaitingHost() bool
}

func awaitingHost(c Consumer) bool {
	a, ok := c.(HostAwaiter)
	return ok && a.AwaitingHost()
}

// resetConsumers resets every consumer for the Node. One that can't is marked inactive, so the activation path
// retries it next pass, and is returned so this pass leaves it out.
func (e *Engine) resetConsumers(ctx context.Context, all []Consumer, node string, s *stateHandle, report *Report) map[string]bool {
	failed := map[string]bool{}
	for _, consumer := range all {
		if err := consumer.ResetForNewNode(ctx); err != nil {
			s.setInactive(true, consumer.Kind(), node)
			report.failKind(consumer.Kind())
			failed[consumer.Kind()] = true
		}
	}
	return failed
}

// pull applies pages after the cursor. A kind that fails to apply keeps the cursor where it was (the page is offered
// again; applying a record again is idempotent per revision), and the other kinds still apply.
func (e *Engine) pull(ctx context.Context, registered []Consumer, target Target, s *stateHandle, report *Report) error {
	byKind := make(map[string]Consumer, len(registered))
	for _, c := range registered {
		byKind[c.Kind()] = c
	}
	node := target.NodeID
	cursor := s.cursor(node)
	for {
		page, err := target.Transport.Changes(ctx, "", cursor, wire.UserRecordPageLimit)
		if err != nil {
			return err
		}
		// A page read under another restore generation than the cursor was (issue #84): the Node came back from an
		// older backup since. Its head may already be past this cursor again, so the cursor's revisions now name
		// another timeline's records: start over, as for a stale cursor, before applying anything.
		if stored := s.generation(node); page.Generation != nil && stored != nil && *stored != *page.Generation {
			return ErrStaleCursor
		}
		grouped := map[string][]Record{}
		for _, r := range page.Records {
			if _, ok := byKind[r.Kind]; !ok {
				continue
			}
			if r.Revision > wire.MaxUserRecordRevision {
				return wire.ErrInvalid
			}
			grouped[r.Kind] = append(grouped[r.Kind], Record{Kind: r.Kind, RecordID: r.RecordID, Revision: int64(r.Revision),
				Payload: r.Payload, Deleted: r.Deleted})
		}
		kinds := make([]string, 0, len(grouped))
		for kind := range grouped {
			kinds = append(kinds, kind)
		}
		sort.Strings(kinds)
		pageFailed := false
		for _, kind := range kinds {
			records := grouped[kind]
			sort.SliceStable(records, func(i, j int) bool { return records[i].Revision < records[j].Revision })
			if err := byKind[kind].ApplyRemote(ctx, records); err != nil {
				// One feature's store failing must not starve the others.
				report.failKind(kind)
				pageFailed = true
				continue
			}
			report.Pulled += len(records)
		}
		if pageFailed {
			return nil
		}
		advanced := page.Revision > cursor
		cursor = page.Revision
		s.setCursor(cursor, node)
		if page.Generation != nil {
			s.setGeneration(*page.Generation, node)
		}
		if err := s.save(ctx); err != nil {
			return err
		}
		if !page.More || !advanced {
			return nil
		}
	}
}

// push sends each change and acknowledges the accepted ones, and the refused ones too: the Node will never take a
// refused change as sent, so it is dropped instead of being sent again on every pass. True when no change is left to
// retry.
func (e *Engine) push(ctx context.Context, changes []Change, consumer Consumer, target Target, report *Report) bool {
	var accepted []string
	complete := true
	for _, change := range changes {
		var err error
		if change.Payload != nil {
			_, err = target.Transport.Put(ctx, consumer.Kind(), change.RecordID, change.OperationID, change.Payload, wire.UserRecordWriteOptions{})
		} else {
			_, err = target.Transport.Delete(ctx, consumer.Kind(), change.RecordID, change.OperationID, wire.UserRecordWriteOptions{})
		}
		switch {
		case err == nil:
			accepted = append(accepted, change.OperationID)
			report.Pushed++
		case refused(err):
			// This change can never be accepted as sent; the others still go.
			report.RejectedOperationIDs = append(report.RejectedOperationIDs, change.OperationID)
			accepted = append(accepted, change.OperationID)
		default:
			report.Failed = true
			complete = false
		}
		if !complete {
			break
		}
	}
	if len(accepted) > 0 {
		if err := consumer.Acknowledge(ctx, accepted); err != nil {
			report.failKind(consumer.Kind())
			complete = false
		}
	}
	return complete
}

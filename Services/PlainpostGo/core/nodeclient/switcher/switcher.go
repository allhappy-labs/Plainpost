package switcher

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/internal/safego"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Switcher is one writer core's Direct↔Node switch. Passes, attaches and releases run one at a time (Swift's
// switchesRunning and the service's MainActor), so a move's switch and a pass's never race for an account.
//
// The Node side is one Side per live membership (#76): each membership's Node client installs its own, so a pass
// syncs every live Node's catalog and runs each membership's pending switches, an attach names the membership whose
// Node gets the account, and a release names the Node whose accounts go. Releases keep the data-loss guard across
// sides: a former Node's account is released only once every side's trust is read, and an account not signed in
// here that another live Node lists stays, with its mail.
type Switcher struct {
	cfg Config

	run sync.Mutex // one pass, attach or release at a time
	// pendingMu serialises the pending-switch store's read-modify-writes: an attach records while a pass runs.
	pendingMu sync.Mutex

	// sides are the Node sides by key (the membership's Node account), swapped as each Node client starts and
	// stops (SetSide, RemoveSide); cfg.Sides are only the first ones. One Switcher lives as long as its core, so
	// run and pendingMu cover every pass, attach and release there is (SW-5).
	sidesMu sync.RWMutex
	sides   map[string]Side

	mu        sync.Mutex
	switching string
	// unlisted are each side's last catalog pass's unlisted accounts, by side key.
	unlisted map[string]map[string]bool
	// unavailable are each side's accounts here that its Node's last catalog named as unavailable, by side key.
	unavailable map[string]map[string]bool
	// memberships are each side's last trust read's membership, so Diagnosis never waits on the trust.
	memberships map[string]string
	loop        *loopState
	// legacyFoldersCleaned: this run's catalog pass removed the legacy handle folders already.
	legacyFoldersCleaned bool
}

// Side is one live membership's Node side.
type Side struct {
	// Key names the membership: its Node account (core-api nodeAccountID).
	Key string
	// NodeID is the Node the membership's client serves (its config's, lower-case): a source naming it belongs to
	// this side. The verified trust (Sessions.Trust) still decides an attach and a former Node's release.
	NodeID   string
	Sessions Sessions
}

// New is a switcher over cfg. Store, Facts, Accounts and Clock are required.
func New(cfg Config) (*Switcher, error) {
	if cfg.Store == nil || cfg.Facts == nil || cfg.Accounts == nil || cfg.Clock == nil {
		return nil, errors.New("switcher: Store, Facts, Accounts and Clock are required")
	}
	if cfg.Interval <= 0 {
		cfg.Interval = 60 * time.Second
	}
	s := &Switcher{cfg: cfg, sides: map[string]Side{}, unlisted: map[string]map[string]bool{}, unavailable: map[string]map[string]bool{}, memberships: map[string]string{}}
	for _, side := range cfg.Sides {
		s.SetSide(side)
	}
	return s, nil
}

// SetSide installs (or replaces) the Node side under side.Key; a nil Sessions removes it. A pass, attach or release
// already running reads the sides at each step: a side gone meanwhile ends its part as it does with no Node.
func (s *Switcher) SetSide(side Side) {
	if side.Sessions == nil {
		s.RemoveSide(side.Key)
		return
	}
	side.NodeID = strings.ToLower(side.NodeID)
	s.sidesMu.Lock()
	s.sides[side.Key] = side
	s.sidesMu.Unlock()
}

// RemoveSide removes key's side (its membership's client stopped).
func (s *Switcher) RemoveSide(key string) {
	s.sidesMu.Lock()
	delete(s.sides, key)
	s.sidesMu.Unlock()
	s.mu.Lock()
	delete(s.unlisted, key)
	delete(s.unavailable, key)
	s.mu.Unlock()
}

// HasSide: key's membership has a side installed (its client runs).
func (s *Switcher) HasSide(key string) bool {
	_, ok := s.side(key)
	return ok
}

// Sides is how many sides are installed.
func (s *Switcher) Sides() int {
	s.sidesMu.RLock()
	defer s.sidesMu.RUnlock()
	return len(s.sides)
}

func (s *Switcher) side(key string) (Side, bool) {
	s.sidesMu.RLock()
	defer s.sidesMu.RUnlock()
	side, ok := s.sides[key]
	return side, ok
}

// sortedSides is every installed side, by key.
func (s *Switcher) sortedSides() []Side {
	s.sidesMu.RLock()
	out := make([]Side, 0, len(s.sides))
	for _, side := range s.sides {
		out = append(out, side)
	}
	s.sidesMu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// sideFor is the side whose client serves nodeID (by its config's Node), if one is installed.
func (s *Switcher) sideFor(nodeID string) (Side, bool) {
	for _, side := range s.sortedSides() {
		if side.NodeID != "" && strings.EqualFold(side.NodeID, nodeID) {
			return side, true
		}
	}
	return Side{}, false
}

func (s *Switcher) logf(format string, args ...any) {
	if s.cfg.Logf != nil {
		s.cfg.Logf(format, args...)
	}
}

func (s *Switcher) changed(change Change) {
	if s.cfg.Changed != nil && len(change.Accounts) > 0 {
		sort.Strings(change.Accounts)
		change.Accounts = compactStrings(change.Accounts)
		s.cfg.Changed(change)
	}
}

func compactStrings(list []string) []string {
	out := list[:0]
	for index, value := range list {
		if index == 0 || value != list[index-1] {
			out = append(out, value)
		}
	}
	return out
}

func (s *Switcher) now() time.Time { return s.cfg.Clock.Now() }

// trust reads side's verified trust (nil while it can't be read).
func (s *Switcher) trust(ctx context.Context, side Side) (*Trust, error) {
	if side.Sessions == nil {
		return nil, nil
	}
	return side.Sessions.Trust(ctx)
}

// pending is side's membership's pending-switch store.
func (s *Switcher) pending(ctx context.Context, side Side) pendingStore {
	s.mu.Lock()
	membership := s.memberships[side.Key]
	s.mu.Unlock()
	if trust, err := s.trust(ctx, side); err == nil && trust != nil {
		membership = trust.Membership
		s.mu.Lock()
		s.memberships[side.Key] = membership
		s.mu.Unlock()
	}
	return pendingStore{store: s.cfg.Store, key: pendingKey(membership), mu: &s.pendingMu}
}

// sources are the stored sources by account.
func (s *Switcher) sources(ctx context.Context) (map[string]store.MailSource, error) {
	list, err := s.cfg.Store.MailSources(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]store.MailSource, len(list))
	for _, source := range list {
		out[source.AccountID] = source
	}
	return out, nil
}

func isDirect(sources map[string]store.MailSource, account string) bool {
	source, ok := sources[account]
	return !ok || source.Kind == "direct"
}

func opSource(source store.MailSource) sqlite.AccountMailSource {
	return sqlite.AccountMailSource{AccountID: source.AccountID, Kind: source.Kind, Mode: source.Mode, NodeID: source.NodeID,
		LogicalMailboxID: source.LogicalMailboxID, ProviderIdentity: source.ProviderIdentity, Generation: source.Generation}
}

// applyOp runs one store op and decodes its result into out (nil: ignored).
func (s *Switcher) applyOp(ctx context.Context, family sqlite.OpFamily, op any, out any) error {
	raw, err := json.Marshal(op)
	if err != nil {
		return err
	}
	results, err := s.cfg.Store.ApplyOps(ctx, family, []json.RawMessage{raw}, s.cfg.Clock.Now)
	if err != nil {
		return err
	}
	if out != nil && len(results) == 1 {
		return json.Unmarshal(results[0], out)
	}
	return nil
}

func (s *Switcher) sourceChanged(ctx context.Context, account string, from, to Route) {
	if s.cfg.SourceChanged == nil || from == to {
		return
	}
	if err := s.cfg.SourceChanged(ctx, account, from, to); err != nil {
		s.logf("switch %s: calendar %s→%s: %v", account, from, to, err)
	}
}

// catalog reads the Node's account list through session.
func catalog(ctx context.Context, session nodeclient.Session) (wire.MailCatalog, error) {
	body, err := get(ctx, session, http.MethodGet, "/v1/mail/accounts", nil)
	if err != nil {
		return wire.MailCatalog{}, err
	}
	return wire.DecodeMailCatalog(body)
}

// get sends one request and answers a 2xx body, or the Node's answer as a *wire.ResponseError.
func get(ctx context.Context, session nodeclient.Session, method, path string, body []byte) ([]byte, error) {
	response, err := session.Send(ctx, nodeclient.Request{Method: method, Path: path, Body: body})
	if err != nil {
		return nil, err
	}
	if response.Status < 200 || response.Status > 299 {
		return nil, wire.NewResponseError(response)
	}
	return response.Body, nil
}

// catalogSession opens side's membership's session and reads the catalog: the Node it answers for and its accounts.
func (s *Switcher) catalogSession(ctx context.Context, side Side) (string, nodeclient.Session, []wire.MailAccount, error) {
	nodeID, session, listed, err := s.wholeCatalog(ctx, side)
	return nodeID, session, listed.Accounts, err
}

// wholeCatalog is catalogSession with the accounts the Node names without describing (removed, unavailable).
func (s *Switcher) wholeCatalog(ctx context.Context, side Side) (string, nodeclient.Session, wire.MailCatalog, error) {
	sessions := side.Sessions
	if sessions == nil {
		return "", nil, wire.MailCatalog{}, ErrSessionUnavailable
	}
	nodeID, session, err := sessions.Session(ctx, "")
	if err != nil {
		return "", nil, wire.MailCatalog{}, err
	}
	listed, err := catalog(ctx, session)
	if err != nil {
		return "", nil, wire.MailCatalog{}, err
	}
	return strings.ToLower(nodeID), session, listed, nil
}

// MARK: Attach

// AttachOutcome is what AttachNodeAccount answers (Swift PlainpostNodeAccountReply.MoveOutcome's switch half).
type AttachOutcome string

const (
	// AttachMoved: the account is on the Node now.
	AttachMoved AttachOutcome = "moved"
	// AttachPending: it switches once the Node's copy is ready.
	AttachPending AttachOutcome = "switchPending"
	// AttachFailed: automatic switching stopped; Problem says why.
	AttachFailed AttachOutcome = "failed"
)

// AttachResult is Attach's answer.
type AttachResult struct {
	Outcome AttachOutcome
	Problem *Problem
}

// Attach is a move's switch (ServiceNodeAccounts.move after ensureNodeHasAccount) to key's membership's Node, in
// Swift's order: no side under key is ErrSessionUnavailable; an account this device doesn't have fails; one already
// on a Node answers moved; the admission is checked (a device that
// isn't admitted read-write fails, with the session's code) before anything is recorded; then the account gets a
// pending switch (re-recorded, clearing any problem) and switches now if the Node's copy is ready. While a pass
// runs (Swift's switchesRunning) it doesn't wait for it: it answers switchPending at once and asks for a pass
// right after the running one.
func (s *Switcher) Attach(ctx context.Context, key, account string) (AttachResult, error) {
	side, ok := s.side(key)
	if !ok {
		return AttachResult{}, ErrSessionUnavailable
	}
	locals, err := s.cfg.Accounts.LocalAccounts(ctx)
	if err != nil {
		return AttachResult{}, err
	}
	if !hasLocal(locals, account) {
		return AttachResult{Outcome: AttachFailed, Problem: &Problem{Reason: ProblemNotOnDevice, Code: "switch.not_on_device"}}, nil
	}
	sources, err := s.sources(ctx)
	if err != nil {
		return AttachResult{}, err
	}
	if !isDirect(sources, account) {
		return AttachResult{Outcome: AttachMoved}, nil
	}
	if _, err := s.admitted(ctx, side); err != nil {
		s.logf("%s", logLine("give", err))
		return AttachResult{Outcome: AttachFailed, Problem: refusedProblem(err)}, nil
	}
	pending := s.pending(ctx, side)
	if err := pending.record(ctx, account, s.now()); err != nil {
		return AttachResult{}, err
	}
	if !s.run.TryLock() {
		s.Wake()
		return AttachResult{Outcome: AttachPending}, nil
	}
	defer s.run.Unlock()
	report := s.runPending(ctx, side, account)
	result := AttachResult{}
	if sources, err = s.sources(ctx); err != nil {
		return AttachResult{}, err
	}
	if report.switched[account] || !isDirect(sources, account) {
		result.Outcome = AttachMoved
		return result, nil
	}
	entries, err := pending.load(ctx)
	if err != nil {
		return AttachResult{}, err
	}
	for _, entry := range entries {
		if entry.AccountID == account && entry.Problem != nil {
			result.Outcome, result.Problem = AttachFailed, entry.Problem
			return result, nil
		}
	}
	result.Outcome = AttachPending
	return result, nil
}

// refusedProblem is the problem of a failure waiting won't fix (or a move's admission refusal): the error's code,
// shown when the message alone doesn't say enough.
func refusedProblem(err error) *Problem {
	return &Problem{Reason: ProblemRefused, Code: Code(err), ReportCode: !IsUserActionable(err)}
}

// admitted reads the verified trust as Swift's admission check and VerifiedNodeAttachContextLoader do: no trust
// read (yet) or a healable context refusal is session.unavailable (it waits); no membership is
// session.noActiveSession and no trusted Node session.noEnrolledNode (both stop the switch at once, as in
// Swift); a device not admitted read-write is session.notAdmitted.
func (s *Switcher) admitted(ctx context.Context, side Side) (*Trust, error) {
	trust, err := s.trust(ctx, side)
	var refusal ContextRefusal
	switch {
	case errors.As(err, &refusal) && !refusal.healable():
		return nil, refusal
	case err != nil || trust == nil:
		return nil, ErrSessionUnavailable
	case trust.Membership == "":
		return nil, ErrNoActiveSession
	case trust.NodeID == "":
		return nil, ErrNoEnrolledNode
	case !trust.ReadWrite:
		return nil, ErrNotAdmitted
	}
	return trust, nil
}

// attach is NodeAccountSwitch.attach: proves the account, this device's Node membership and its verified head, and
// the Node's live catalog all agree, then flips the source with the store's CAS (ReplaceMailSource, with the
// host facts read right before). Nothing local changes before that write, and the write refuses while the
// account has unresolved sends or jobs. Then the calendar half and the snooze hand-off.
func (s *Switcher) attach(ctx context.Context, side Side, account LocalAccount) error {
	sources, err := s.sources(ctx)
	if err != nil {
		return err
	}
	stored, present := sources[account.ID]
	source := sqlite.AccountMailSource{AccountID: account.ID, Kind: "direct"}
	if present {
		source = opSource(stored)
	}
	if source.Kind != "direct" {
		return ErrNotAdmitted
	}
	before, err := s.admitted(ctx, side)
	if err != nil {
		return err
	}
	nodeID, _, accounts, err := s.catalogSession(ctx, side)
	if err != nil {
		return err
	}
	if nodeID != strings.ToLower(before.NodeID) {
		return ErrSessionUnavailable
	}
	copy, err := matchCopy(account.Email, accounts)
	if err != nil {
		return err
	}
	proposal, err := propose(account, source, before.NodeID, copy)
	if err != nil {
		return err
	}
	// The trust or the session may have moved while the catalog loaded.
	after, err := s.admitted(ctx, side)
	if err != nil {
		return err
	}
	if after.Membership != before.Membership || !strings.EqualFold(after.NodeID, before.NodeID) ||
		after.TrustEpoch != before.TrustEpoch {
		return ErrNotAdmitted
	}
	if sources, err = s.sources(ctx); err != nil {
		return err
	}
	if now, ok := sources[account.ID]; ok != present || (ok && opSource(now) != source) {
		return RefusalSourceChanged
	}
	facts, err := s.cfg.Facts.NodeHostFacts(ctx, account.ID)
	if err != nil {
		return err
	}
	var result sqlite.ReplaceMailSourceResult
	if err := s.applyOp(ctx, sqlite.FamilyJournal, struct {
		Kind string `json:"kind"`
		sqlite.ReplaceMailSourceOp
	}{"ReplaceMailSource", sqlite.ReplaceMailSourceOp{Source: proposal, ExpectedGeneration: source.Generation,
		DeliveryJobsUnresolved: facts.DeliveryJobsUnresolved, JobsUnresolved: facts.JobsUnresolved,
		DeletionPending: facts.DeletionPending}}, &result); err != nil {
		return err
	}
	s.sourceChanged(ctx, account.ID, RouteDirect, RouteNode)
	s.handOff(ctx, side, account.ID, copy, nodeID)
	return nil
}

// MARK: Pending switches

type runReport struct {
	switched map[string]bool
	ran      bool
}

// runPending is ServiceNodeAccounts.runPendingSwitches with NodePendingSwitchRunner.run: switches the accounts
// whose Node copy is ready, forgets the ones that no longer need it, and stops (with the reason) the ones that
// can't switch on their own. A switch that may work later stays pending. only limits it to one account. side's
// membership's switches run against side's Node.
func (s *Switcher) runPending(ctx context.Context, side Side, only string) runReport {
	report := runReport{switched: map[string]bool{}}
	pending := s.pending(ctx, side)
	entries, err := pending.load(ctx)
	if err != nil {
		s.logf("pending switches: %v", err)
		return report
	}
	var selected []PendingSwitch
	for _, entry := range entries {
		if only == "" || entry.AccountID == only {
			selected = append(selected, entry)
		}
	}
	if len(selected) == 0 {
		return report
	}
	_, _, accounts, err := s.catalogSession(ctx, side)
	if err != nil {
		// The Node is away: try again on the next pass.
		s.logf("%s", logLine("readiness", err))
		return report
	}
	locals, err := s.cfg.Accounts.LocalAccounts(ctx)
	if err != nil {
		s.logf("pending switches: local accounts: %v", err)
		return report
	}
	sources, err := s.sources(ctx)
	if err != nil {
		s.logf("pending switches: %v", err)
		return report
	}
	report.ran = true
	planner := make([]PlannerAccount, 0, len(locals))
	byID := map[string]LocalAccount{}
	for _, local := range locals {
		byID[local.ID] = local
		planner = append(planner, PlannerAccount{ID: local.ID, Email: local.Email, Direct: isDirect(sources, local.ID)})
	}
	now := s.now()
	for _, planned := range Plan(selected, planner, accounts, now, ListingGrace) {
		id := planned.AccountID
		var entry PendingSwitch
		for _, candidate := range selected {
			if candidate.AccountID == id {
				entry = candidate
			}
		}
		var err error
		switch planned.Decision.Kind {
		case DecideForget:
			err = pending.clear(ctx, id)
		case DecideWait:
			// The Node is catching up again: its own state explains the wait.
			err = pending.set(ctx, id, func(entry *PendingSwitch) { entry.FailingSince = nil })
		case DecideStopped:
		case DecideFail:
			s.logf("pending switch stopped: %s", failureProblem(planned.Decision.Failure).Code)
			err = pending.set(ctx, id, func(entry *PendingSwitch) { entry.Problem = failureProblem(planned.Decision.Failure) })
		case DecideSwitchNow:
			// A pass leaves an account alone while a move is giving the Node its copy; a move's attach switches
			// its own (Swift: only != nil || moving.isEmpty).
			if only == "" && s.cfg.CanSwitch != nil && !s.cfg.CanSwitch(ctx) {
				continue
			}
			s.mu.Lock()
			s.switching = id
			s.mu.Unlock()
			attachErr := s.attach(ctx, side, byID[id])
			s.mu.Lock()
			s.switching = ""
			s.mu.Unlock()
			if attachErr == nil {
				report.switched[id] = true
				err = pending.clear(ctx, id)
				break
			}
			s.logf("%s", logLine("switch", attachErr))
			switch {
			case !IsTransient(attachErr):
				problem := refusedProblem(attachErr)
				err = pending.set(ctx, id, func(entry *PendingSwitch) { entry.Problem = problem })
			case entry.FailingSince != nil && now.Sub(*entry.FailingSince) >= FailingLimit:
				// Retrying stopped helping: say so, with the reason's code to report.
				s.logf("pending switch stopped: pending.keeps_failing")
				problem := &Problem{Reason: ProblemKeepsFailing, Code: Code(attachErr), ReportCode: true}
				err = pending.set(ctx, id, func(entry *PendingSwitch) { entry.Problem = problem })
			case entry.FailingSince == nil:
				since := now.UTC()
				err = pending.set(ctx, id, func(entry *PendingSwitch) { entry.FailingSince = &since })
			}
		}
		if err != nil {
			s.logf("pending switch %s: %v", id, err)
		}
	}
	return report
}

// MARK: Pass

// PassResult is what one pass found.
type PassResult struct {
	// Reached: the Node's catalog was read.
	Reached bool
	// Unlisted are the Node-backed accounts the catalog no longer lists that couldn't be released yet.
	Unlisted []string
	// Unavailable are the Node-backed accounts the catalog names as unavailable: the Node holds them but can't
	// describe or serve them now, so they stay and get no new mail.
	Unavailable []string
	// Switched are the accounts switched to the Node by this pass.
	Switched []string
	// interrupted: the catalog read was cancelled or its lane invalidated while the pass's own context was live.
	interrupted bool
}

// Pass is ServiceNodeAccounts.pass over every side: release the accounts of a Node the device left, then for each
// live membership sync its Node's catalog (add the Node's accounts this device lacks, release the ones it no longer
// lists, give every Direct account the Node also serves a pending switch) and run its pending switches, then hand
// the joined accounts' local snoozes over. Without a side it does nothing.
func (s *Switcher) Pass(ctx context.Context) PassResult {
	s.run.Lock()
	defer s.run.Unlock()
	sides := s.sortedSides()
	if len(sides) == 0 {
		return PassResult{}
	}
	change := Change{}
	guard := s.newLiveGuard(sides)
	s.releaseFormer(ctx, sides, guard, &change)
	result := PassResult{}
	for _, side := range sides {
		one := s.syncCatalog(ctx, side, guard, &change)
		result.Reached = result.Reached || one.Reached
		result.interrupted = result.interrupted || one.interrupted
		result.Unlisted = append(result.Unlisted, one.Unlisted...)
		result.Unavailable = append(result.Unavailable, one.Unavailable...)
		report := s.runPending(ctx, side, "")
		for id := range report.switched {
			result.Switched = append(result.Switched, id)
			change.Accounts = append(change.Accounts, id)
		}
	}
	sort.Strings(result.Unlisted)
	sort.Strings(result.Unavailable)
	sort.Strings(result.Switched)
	s.retryHandOffs(ctx)
	s.changed(change)
	return result
}

// liveTrusts reads every side's verified trust: the Nodes they name (a side whose trust names none, a device its
// Node removed, adds nothing), or ok false while any can't be read.
func (s *Switcher) liveTrusts(ctx context.Context, sides []Side) (trusted map[string]bool, ok bool) {
	trusted = map[string]bool{}
	for _, side := range sides {
		trust, err := s.trust(ctx, side)
		if err != nil || trust == nil {
			return nil, false
		}
		if trust.NodeID != "" {
			trusted[strings.ToLower(trust.NodeID)] = true
		}
	}
	return trusted, true
}

// formerSources are the Node-backed sources whose Node no trusted set names (Swift's TrustedNode.hasLeft: no trusted
// Node, or another one: revoked, suspended, replaced).
func formerSources(sources []store.MailSource, trusted map[string]bool) []store.MailSource {
	var former []store.MailSource
	for _, source := range sources {
		if source.Kind == "node_backed" && (source.NodeID == nil || !trusted[strings.ToLower(*source.NodeID)]) {
			former = append(former, source)
		}
	}
	return former
}

// releaseFormer is releaseAccountsOfFormerNodes: the accounts of a Node no live membership's verified trust names
// go. Only the verified trusts decide; while any can't be read, nothing goes (an unread side may be the one that
// still trusts the Node). Done before the catalogs, so a new Node's account can take the address an old Node's
// account held.
func (s *Switcher) releaseFormer(ctx context.Context, sides []Side, guard *liveGuard, change *Change) {
	trusted, ok := s.liveTrusts(ctx, sides)
	if !ok {
		return
	}
	sources, err := s.cfg.Store.MailSources(ctx)
	if err != nil {
		return
	}
	if former := formerSources(sources, trusted); len(former) > 0 {
		outcomes, _ := s.release(ctx, former, true, guard)
		for id := range outcomes {
			change.Accounts = append(change.Accounts, id)
		}
	}
}

// syncCatalog is NodeAccountCatalogSync.syncCatalog for side's Node: a Node that can't be reached adds nothing now.
func (s *Switcher) syncCatalog(ctx context.Context, side Side, guard *liveGuard, change *Change) PassResult {
	nodeID, _, whole, err := s.wholeCatalog(ctx, side)
	accounts := whole.Accounts
	if err != nil {
		s.logf("%s", logLine("catalog", err))
		return PassResult{interrupted: ctx.Err() == nil && interrupted(err)}
	}
	result := PassResult{Reached: true}
	locals, err := s.cfg.Accounts.LocalAccounts(ctx)
	if err != nil {
		s.logf("catalog: local accounts: %v", err)
		return result
	}
	// bound: the Node mailboxes that already have their account here. Their create op would change nothing,
	// and running it anyway was a write transaction and an announcement per account on every pass (SW-P2).
	bound := map[string]string{}
	if sources, err := s.cfg.Store.MailSources(ctx); err == nil {
		for _, source := range sources {
			if source.Kind == "node_backed" && source.NodeID != nil && strings.EqualFold(*source.NodeID, nodeID) && source.LogicalMailboxID != nil {
				bound[*source.LogicalMailboxID] = source.AccountID
			}
		}
	}
	for _, copy := range accounts {
		if account, is := bound[encodeLogical(copy)]; is && hasLocal(locals, account) {
			continue
		}
		id := StableAccountID(copy.ProviderIdentity)
		exists := false
		for _, local := range locals {
			if local.ID == id || sameAddress(local.Email, copy.ProviderIdentity) {
				exists = true
			}
		}
		mode, node := "node", nodeID
		logical, provider := encodeLogical(copy), copy.ProviderIdentity
		source := sqlite.AccountMailSource{AccountID: id, Kind: "node_backed", Mode: &mode, NodeID: &node,
			LogicalMailboxID: &logical, ProviderIdentity: &provider, Generation: 1}
		var created sqlite.CreateNodeBackedAccountResult
		// An address already used by another account keeps that account as it is: a Direct one is reported
		// below and switches in place.
		if err := s.applyOp(ctx, sqlite.FamilyJournal, struct {
			Kind string `json:"kind"`
			sqlite.CreateNodeBackedAccountOp
		}{"CreateNodeBackedAccount", sqlite.CreateNodeBackedAccountOp{AccountID: id, Source: source, AccountExists: exists}}, &created); err != nil {
			continue
		}
		// Created, or bound by an earlier pass that crashed before the row: the host's write is idempotent.
		if created.Created || !hasLocal(locals, created.AccountID) {
			if err := s.cfg.Accounts.AddNodeAccount(ctx, NewNodeAccount{AccountID: created.AccountID,
				ProviderIdentity: copy.ProviderIdentity, ProviderKind: copy.ProviderKind}); err != nil {
				s.logf("catalog: add %s: %v", created.AccountID, err)
				continue
			}
			change.Accounts = append(change.Accounts, created.AccountID)
		}
	}
	// What the catalog says of each account of this Node that is here (SW-3):
	//
	//   - described, or named as unavailable (the Node holds it but can't describe or serve it now): it stays.
	//   - named as removed: it was removed from the Node, and it is released now. That is the only word that
	//     removes an account not signed in here, with its mail.
	//   - in none of them: the answer doesn't know it. A Node before the catalog named anything left out every
	//     account it couldn't describe, so absence proves nothing about the account's mail. It stays Node-backed
	//     and reads as unlisted; after UnlistedGrace an account signed in here goes back to Direct (its mail
	//     stays), and one that isn't stays until the person removes it or the Node says removed.
	listed, removedThere, unavailableThere := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, copy := range accounts {
		listed[encodeLogical(copy)] = true
	}
	for _, logical := range whole.Unavailable {
		listed[encodeLogicalID(logical)] = true
		unavailableThere[encodeLogicalID(logical)] = true
	}
	for _, logical := range whole.Removed {
		removedThere[encodeLogicalID(logical)] = true
	}
	sources, err := s.cfg.Store.MailSources(ctx)
	if err != nil {
		return result
	}
	var gone, removed, ofThisNode []store.MailSource
	unavailable := map[string]bool{}
	for _, source := range sources {
		if source.Kind != "node_backed" || source.NodeID == nil || !strings.EqualFold(*source.NodeID, nodeID) {
			continue
		}
		ofThisNode = append(ofThisNode, source)
		switch {
		case source.LogicalMailboxID != nil && listed[*source.LogicalMailboxID]:
			if unavailableThere[*source.LogicalMailboxID] {
				unavailable[source.AccountID] = true
				result.Unavailable = append(result.Unavailable, source.AccountID)
			}
		case source.LogicalMailboxID != nil && removedThere[*source.LogicalMailboxID]:
			removed = append(removed, source)
		default:
			gone = append(gone, source)
		}
	}
	if len(removed) > 0 {
		outcomes, _ := s.release(ctx, removed, true, guard)
		for id := range outcomes {
			change.Accounts = append(change.Accounts, id)
		}
	}
	// One catalog's word isn't enough even to switch an account back: it must be missing from two catalogs at
	// least UnlistedGrace apart, and never from a catalog that lists nothing while this Node's accounts are here
	// (an empty answer is no proof).
	confirmed := s.confirmAbsent(ctx, gone, ofThisNode, len(accounts) == 0 && len(ofThisNode) > 0)
	if len(confirmed) > 0 {
		outcomes, _ := s.release(ctx, confirmed, false, guard)
		for id := range outcomes {
			change.Accounts = append(change.Accounts, id)
		}
	}
	after, err := s.sources(ctx)
	if err != nil {
		return result
	}
	unlisted := map[string]bool{}
	for _, source := range gone {
		if now, ok := after[source.AccountID]; ok && now.Kind == "node_backed" {
			unlisted[source.AccountID] = true
			result.Unlisted = append(result.Unlisted, source.AccountID)
		}
	}
	sort.Strings(result.Unlisted)
	sort.Strings(result.Unavailable)
	s.mu.Lock()
	if previous := s.unlisted[side.Key]; !sameSet(unlisted, previous) {
		for id := range unlisted {
			change.Accounts = append(change.Accounts, id)
		}
		for id := range previous {
			change.Accounts = append(change.Accounts, id)
		}
		if _, live := s.side(side.Key); live {
			s.unlisted[side.Key] = unlisted
		}
	}
	// The same for the accounts the Node cannot serve: the host re-reads its rows when the set changes.
	if previous := s.unavailable[side.Key]; !sameSet(unavailable, previous) {
		for id := range unavailable {
			change.Accounts = append(change.Accounts, id)
		}
		for id := range previous {
			change.Accounts = append(change.Accounts, id)
		}
		if _, live := s.side(side.Key); live {
			s.unavailable[side.Key] = unavailable
		}
	}
	s.mu.Unlock()
	if locals, err = s.cfg.Accounts.LocalAccounts(ctx); err == nil {
		if direct := directOnNode(locals, after, accounts); len(direct) > 0 {
			if err := s.pending(ctx, side).recordIfAbsent(ctx, direct, s.now()); err != nil {
				s.logf("catalog: pending switches: %v", err)
			}
		}
	}
	// The account's folders come from its mirrored mail's folders. Rows an earlier build made from the catalog's
	// mailbox handles (which are not folder paths) go: once per run of the core, as nothing makes them any more.
	s.mu.Lock()
	cleaned := s.legacyFoldersCleaned
	s.mu.Unlock()
	if !cleaned {
		if err := s.applyOp(ctx, sqlite.FamilyMirror, struct {
			Kind string `json:"kind"`
		}{"RemoveLegacyNodeHandleMailboxes"}, nil); err != nil {
			s.logf("catalog: legacy folders: %v", err)
		} else {
			s.mu.Lock()
			s.legacyFoldersCleaned = true
			s.mu.Unlock()
		}
	}
	return result
}

// UnlistedGrace is how long an account must stay missing from this Node's catalog, across at least two catalog
// reads, before it is released.
const UnlistedGrace = 10 * time.Minute

// absentSinceKey is where the first sightings are kept (core_store_meta), so an iPhone whose process never lives
// UnlistedGrace still releases an account the Node really dropped. Lost with a reset, it only restarts the waits.
const absentSinceKey = "client.node-switch-absent-since.v1"

// confirmAbsent records when each of gone was first missing from its Node's catalog and answers the ones missing
// for UnlistedGrace since. An account of this Node (ofThisNode) listed again starts over; the sightings of other
// Nodes' accounts are theirs and stay as they are. A catalog that lists nothing while this Node's accounts
// are here (emptyCatalog) is no answer at all: it releases nothing and records nothing, so an empty catalog then a
// partial one is a first sighting, not a second. Runs under s.run (Pass), the only reader and writer.
func (s *Switcher) confirmAbsent(ctx context.Context, gone, ofThisNode []store.MailSource, emptyCatalog bool) []store.MailSource {
	if emptyCatalog {
		s.logf("catalog: lists no account while %d of this Node's are here; none released", len(gone))
		return nil
	}
	known, err := s.loadAbsentSince(ctx)
	if err != nil {
		// Without the sightings, nothing is confirmed now.
		s.logf("catalog: absent sightings: %v", err)
		return nil
	}
	// The sightings are wall-clock times (UnixNano), so they outlive the process: monotonic time doesn't. A clock
	// set back makes a wait longer (a sighting "from the future" is taken as now); one set forward can shorten
	// it, but a release still needs a second catalog that misses the account, never an empty one.
	now := s.now()
	for id, at := range known {
		if at.After(now) {
			known[id] = now
		}
	}
	next := map[string]time.Time{}
	mine := map[string]bool{}
	for _, source := range ofThisNode {
		mine[source.AccountID] = true
	}
	for id, at := range known {
		if !mine[id] {
			next[id] = at
		}
	}
	var confirmed []store.MailSource
	for _, source := range gone {
		first, seen := known[source.AccountID]
		if !seen {
			first = now
		}
		next[source.AccountID] = first
		if seen && now.Sub(first) >= UnlistedGrace {
			confirmed = append(confirmed, source)
		}
	}
	if !sameTimes(known, next) {
		if err := s.saveAbsentSince(ctx, next); err != nil {
			// A sighting that isn't kept can't be confirmed later: release nothing on it now either.
			s.logf("catalog: absent sightings not saved: %v", err)
			return nil
		}
	}
	return confirmed
}

func (s *Switcher) loadAbsentSince(ctx context.Context) (map[string]time.Time, error) {
	raw, ok, err := s.cfg.Store.ClientMetaValue(ctx, absentSinceKey)
	if err != nil {
		return nil, err
	}
	out := map[string]time.Time{}
	if !ok || raw == "" {
		return out, nil
	}
	var stored map[string]int64
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		// A damaged record restarts every wait (later, never sooner).
		return out, nil
	}
	for id, nanos := range stored {
		out[id] = time.Unix(0, nanos).UTC()
	}
	return out, nil
}

func (s *Switcher) saveAbsentSince(ctx context.Context, sightings map[string]time.Time) error {
	if len(sightings) == 0 {
		return s.cfg.Store.SetClientMetaValue(ctx, absentSinceKey, "")
	}
	stored := make(map[string]int64, len(sightings))
	for id, at := range sightings {
		stored[id] = at.UnixNano()
	}
	raw, err := json.Marshal(stored)
	if err != nil {
		return err
	}
	return s.cfg.Store.SetClientMetaValue(ctx, absentSinceKey, string(raw))
}

func sameTimes(a, b map[string]time.Time) bool {
	if len(a) != len(b) {
		return false
	}
	for id, at := range a {
		if other, ok := b[id]; !ok || !other.Equal(at) {
			return false
		}
	}
	return true
}

// interrupted is an error that says the request was cut off, not refused: cancelled (the host's request or the
// lane's), or the lane invalidated under it.
func interrupted(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, nodeclient.ErrLaneInvalidated)
}

func hasLocal(locals []LocalAccount, id string) bool {
	for _, local := range locals {
		if local.ID == id {
			return true
		}
	}
	return false
}

func sameSet(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for key := range a {
		if !b[key] {
			return false
		}
	}
	return true
}

// directOnNode is NodeAccountSwitch.directAccountsOnNode: the local Direct accounts (an account with no source
// row is Direct) the Node also serves, matched by address.
func directOnNode(locals []LocalAccount, sources map[string]store.MailSource, catalog []wire.MailAccount) []string {
	served := map[string]bool{}
	for _, copy := range catalog {
		served[normalized(copy.ProviderIdentity)] = true
	}
	var out []string
	for _, local := range locals {
		if isDirect(sources, local.ID) && served[normalized(local.Email)] {
			out = append(out, local.ID)
		}
	}
	return out
}

func encodeLogical(copy wire.MailAccount) string {
	return encodeLogicalID(copy.Logical)
}

// MARK: Release

// ReleaseOutcome is SyncNodeAccountRelease.Outcome.
type ReleaseOutcome string

const (
	// ReleaseKeptDirect: the account was signed in here; it syncs directly again.
	ReleaseKeptDirect ReleaseOutcome = "keptDirect"
	// ReleaseRemoved: it came only through the Node and left this device, with its mail.
	ReleaseRemoved ReleaseOutcome = "removed"
)

// ReleaseResult is ReleaseNode's answer.
type ReleaseResult struct {
	Released map[string]ReleaseOutcome
	// Failed names the accounts that couldn't be released now, with their error; the caller tries again.
	Failed map[string]error
}

// ReleaseNode is SyncNodeAccountRelease for one Node (#76): every account whose source names nodeID (a membership
// ended: the chain removed this device, it erased its Node, or the person stopped using it). With nodeID "" it
// releases every Node-backed account whose Node no side's verified trust names, and answers ErrSessionUnavailable
// while a side's trust can't be read. A side still serving nodeID only pulls the accounts' Node snoozes back; the
// caller stops its client. One account that can't be released now doesn't hold the others back.
func (s *Switcher) ReleaseNode(ctx context.Context, nodeID string) (ReleaseResult, error) {
	s.run.Lock()
	defer s.run.Unlock()
	sources, err := s.cfg.Store.MailSources(ctx)
	if err != nil {
		return ReleaseResult{}, err
	}
	sides := s.sortedSides()
	var chosen []store.MailSource
	if nodeID == "" {
		trusted, ok := s.liveTrusts(ctx, sides)
		if !ok {
			return ReleaseResult{}, ErrSessionUnavailable
		}
		chosen = formerSources(sources, trusted)
	} else {
		for _, source := range sources {
			if source.Kind == "node_backed" && source.NodeID != nil && strings.EqualFold(*source.NodeID, nodeID) {
				chosen = append(chosen, source)
			}
		}
	}
	outcomes, failed := s.release(ctx, chosen, true, s.newLiveGuard(sides))
	change := Change{}
	for id := range outcomes {
		change.Accounts = append(change.Accounts, id)
	}
	s.changed(change)
	return ReleaseResult{Released: outcomes, Failed: failed}, nil
}

// release is SyncNodeAccountRelease.release for each source: an account signed in here goes back to Direct (its
// Node snoozes pulled back first, then ReleaseNodeBackedAccountToDirect, which drops the Node's thread IDs), one
// that came only through the Node is removed by the host, with its mail, when mayRemove says the release was asked
// for in so many words: the device left the Node, the person stopped using it, or the Node named the account as
// removed. Without it (the account is only missing from the catalog) such an account fails with ErrAbsenceAlone
// and stays as it is. guard keeps one another live Node lists (ErrServedByLiveNode), or one whose other live Nodes
// couldn't all be read (ErrLiveNodeUnread).
func (s *Switcher) release(ctx context.Context, sources []store.MailSource, mayRemove bool, guard *liveGuard) (map[string]ReleaseOutcome, map[string]error) {
	outcomes, failed := map[string]ReleaseOutcome{}, map[string]error{}
	if len(sources) == 0 {
		return outcomes, failed
	}
	locals, err := s.cfg.Accounts.LocalAccounts(ctx)
	if err != nil {
		for _, source := range sources {
			failed[source.AccountID] = err
		}
		return outcomes, failed
	}
	for _, source := range sources {
		outcome, err := s.releaseOne(ctx, source, locals, mayRemove, guard)
		if errors.Is(err, ErrAbsenceAlone) {
			failed[source.AccountID] = err
			continue
		}
		if err != nil {
			s.logf("release %s: %s", source.AccountID, Code(err))
			failed[source.AccountID] = err
			continue
		}
		outcomes[source.AccountID] = outcome
	}
	return outcomes, failed
}

// liveGuard is the release's data-loss guard across memberships: whether a live Node other than the account's own
// lists the account's address, read from each other side's catalog once per release (or pass).
type liveGuard struct {
	s        *Switcher
	sides    []Side
	catalogs map[string][]wire.MailAccount
	unread   map[string]bool
}

func (s *Switcher) newLiveGuard(sides []Side) *liveGuard {
	return &liveGuard{s: s, sides: sides, catalogs: map[string][]wire.MailAccount{}, unread: map[string]bool{}}
}

// keeps answers ErrServedByLiveNode when a side serving another Node than source's lists address, and
// ErrLiveNodeUnread when none does but one of them couldn't be read; nil otherwise.
func (g *liveGuard) keeps(ctx context.Context, source store.MailSource, address string) error {
	if g == nil || address == "" {
		return nil
	}
	own := ""
	if source.NodeID != nil {
		own = strings.ToLower(*source.NodeID)
	}
	unread := false
	for _, side := range g.sides {
		if side.NodeID != "" && side.NodeID == own {
			continue
		}
		listed, read := g.catalogs[side.Key]
		if !read && !g.unread[side.Key] {
			nodeID, _, accounts, err := g.s.catalogSession(ctx, side)
			switch {
			case err != nil:
				g.unread[side.Key] = true
			case nodeID == own:
				// The side's session answers for the account's own Node: not another one.
				g.catalogs[side.Key] = nil
			default:
				g.catalogs[side.Key], listed = accounts, accounts
			}
		}
		if g.unread[side.Key] {
			unread = true
			continue
		}
		for _, copy := range listed {
			if sameAddress(copy.ProviderIdentity, address) {
				return ErrServedByLiveNode
			}
		}
	}
	if unread {
		return ErrLiveNodeUnread
	}
	return nil
}

// ErrServedByLiveNode: an account not signed in here that another live Node lists stays as it is, with its mail
// (release.served_by_live_node).
var ErrServedByLiveNode = errors.New("node switch: another live Node lists the account")

// ErrLiveNodeUnread: another live Node's catalog couldn't be read, so a release can't tell whether it lists the
// account; it stays and the release runs again (release.live_node_unread).
var ErrLiveNodeUnread = errors.New("node switch: another live Node's catalog couldn't be read")

// ErrAbsenceAlone: an account not signed in here is only missing from the Node's catalog; its mail stays (SW-3).
var ErrAbsenceAlone = errors.New("node switch: the account is only missing from the catalog")

func (s *Switcher) releaseOne(ctx context.Context, source store.MailSource, locals []LocalAccount, mayRemove bool, guard *liveGuard) (ReleaseOutcome, error) {
	if source.Kind != "node_backed" {
		return "", sqlite.Refuse(sqlite.RefusalGenerationConflict)
	}
	// S1: only a definitive answer releases. An account with no accounts row has no sign-in here (Swift's
	// wasSignedInHere answers false); one whose sign-in the host couldn't read stays, and the release runs again.
	signIn := NotSignedInHere
	address := ""
	if source.ProviderIdentity != nil {
		address = *source.ProviderIdentity
	}
	for _, local := range locals {
		if local.ID == source.AccountID {
			signIn = local.SignIn
			if local.Email != "" {
				address = local.Email
			}
		}
	}
	switch signIn {
	case SignedInHere, NotSignedInHere:
	default:
		return "", ErrSignInUnreadable
	}
	if signIn == NotSignedInHere {
		if !mayRemove {
			return "", ErrAbsenceAlone
		}
		// The person still has the account through another live Node: its row and mail stay.
		if err := guard.keeps(ctx, source, address); err != nil {
			return "", err
		}
		if err := s.cfg.Accounts.RemoveNodeAccount(ctx, source); err != nil {
			return "", err
		}
		return ReleaseRemoved, nil
	}
	s.pullBack(ctx, source)
	facts, err := s.cfg.Facts.NodeHostFacts(ctx, source.AccountID)
	if err != nil {
		return "", err
	}
	if err := s.applyOp(ctx, sqlite.FamilyJournal, struct {
		Kind string `json:"kind"`
		sqlite.ReleaseNodeBackedAccountToDirectOp
	}{"ReleaseNodeBackedAccountToDirect", sqlite.ReleaseNodeBackedAccountToDirectOp{Source: opSource(source),
		DeletionPending: facts.DeletionPending}}, nil); err != nil {
		return "", err
	}
	s.sourceChanged(ctx, source.AccountID, RouteNode, RouteDirect)
	return ReleaseKeptDirect, nil
}

// MARK: Diagnosis

// SwitchState is a pending switch's state for the account row.
type SwitchState string

const (
	SwitchWaiting   SwitchState = "waiting"
	SwitchSwitching SwitchState = "switching"
	SwitchProblem   SwitchState = "problem"
)

// DiagnosisEntry is one pending switch as the app shows it.
type DiagnosisEntry struct {
	PendingSwitch
	State SwitchState
}

// Diagnosis is the switch's state for the app (ServiceNodeAccounts.reply): the pending switches, the Node-backed
// accounts the Node no longer lists, and the ones it names as unavailable (it holds them but can't describe or serve
// them now).
type Diagnosis struct {
	Pending     []DiagnosisEntry
	Unlisted    []string
	Unavailable []string
}

// Diagnosis reads the current state from the store and memory: it waits for neither a running pass nor the trust
// (each side's membership is its last trust read's). It covers every live membership's pending switches and every
// live Node's unlisted accounts.
func (s *Switcher) Diagnosis(ctx context.Context) (Diagnosis, error) {
	keys := map[string]bool{}
	s.mu.Lock()
	for _, side := range s.sortedSides() {
		keys[pendingKey(s.memberships[side.Key])] = true
	}
	s.mu.Unlock()
	if len(keys) == 0 {
		keys[pendingKey("")] = true
	}
	ordered := make([]string, 0, len(keys))
	for key := range keys {
		ordered = append(ordered, key)
	}
	sort.Strings(ordered)
	var entries []PendingSwitch
	for _, key := range ordered {
		loaded, err := pendingStore{store: s.cfg.Store, key: key}.load(ctx)
		if err != nil {
			return Diagnosis{}, err
		}
		entries = append(entries, loaded...)
	}
	s.mu.Lock()
	switching := s.switching
	seen := map[string]bool{}
	unlisted := []string{}
	for _, ids := range s.unlisted {
		for id := range ids {
			if !seen[id] {
				seen[id] = true
				unlisted = append(unlisted, id)
			}
		}
	}
	seenUnavailable := map[string]bool{}
	unavailable := []string{}
	for _, ids := range s.unavailable {
		for id := range ids {
			if !seenUnavailable[id] {
				seenUnavailable[id] = true
				unavailable = append(unavailable, id)
			}
		}
	}
	s.mu.Unlock()
	sort.Strings(unlisted)
	sort.Strings(unavailable)
	out := Diagnosis{Pending: make([]DiagnosisEntry, 0, len(entries)), Unlisted: unlisted, Unavailable: unavailable}
	for _, entry := range entries {
		state := SwitchWaiting
		switch {
		case entry.Problem != nil:
			state = SwitchProblem
		case entry.AccountID == switching:
			state = SwitchSwitching
		}
		out.Pending = append(out.Pending, DiagnosisEntry{PendingSwitch: entry, State: state})
	}
	return out, nil
}

// MARK: Loop

type loopState struct {
	cancel context.CancelFunc
	done   chan struct{}
	wake   chan struct{}
}

// Start runs a pass now and then every Interval (every RecheckInterval while a switch waits, InterruptedRetryDelay
// after an interrupted catalog read) until Stop. A second Start does nothing.
func (s *Switcher) Start(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loop != nil {
		return
	}
	loopCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	state := &loopState{cancel: cancel, done: make(chan struct{}), wake: make(chan struct{}, 1)}
	s.loop = state
	safego.Go("node switcher: loop", safego.FaultFrom(loopCtx), func() { s.loopRun(loopCtx, state) })
}

// Wake runs a pass now (a removal the verified chain reported), or right after the one running.
func (s *Switcher) Wake() {
	s.mu.Lock()
	state := s.loop
	s.mu.Unlock()
	if state == nil {
		return
	}
	select {
	case state.wake <- struct{}{}:
	default:
	}
}

// Stop ends the loop and waits for a pass in flight.
func (s *Switcher) Stop() {
	s.mu.Lock()
	state := s.loop
	s.loop = nil
	s.mu.Unlock()
	if state == nil {
		return
	}
	state.cancel()
	<-state.done
}

func (s *Switcher) loopRun(ctx context.Context, state *loopState) {
	defer close(state.done)
	retries := 0
	for ctx.Err() == nil {
		// One pass under its own guard (FFI-1): a panic ends that pass, reported, and the next waits the Interval.
		var result PassResult
		_ = safego.Guard("node switcher: pass", safego.FaultFrom(ctx), func() error { result = s.Pass(ctx); return nil })
		interval := s.cfg.Interval
		if result.interrupted && retries < InterruptedRetryLimit {
			retries++
			interval = min(interval, InterruptedRetryDelay)
		} else if !result.interrupted {
			retries = 0
		}
		for _, side := range s.sortedSides() {
			if entries, err := s.pending(ctx, side).load(ctx); err == nil {
				for _, entry := range entries {
					if entry.Problem == nil {
						interval = min(interval, RecheckInterval)
						break
					}
				}
			}
		}
		timer := s.cfg.Clock.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-state.wake:
			timer.Stop()
		case <-timer.C():
		}
	}
}

// InterruptedRetryDelay is how soon the loop runs again after a pass whose catalog read was interrupted (cancelled,
// or its lane invalidated under it by a reattach) rather than refused: nothing failed, so the paired Node's accounts
// shouldn't wait for the next Interval.
const InterruptedRetryDelay = 2 * time.Second

// InterruptedRetryLimit is how many interrupted passes in a row are retried after InterruptedRetryDelay; past it
// the loop waits its Interval, so a lane that keeps being invalidated never spins.
const InterruptedRetryLimit = 3

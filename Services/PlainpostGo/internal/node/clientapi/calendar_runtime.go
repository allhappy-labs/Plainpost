package clientapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/admission"
	"github.com/allhappy-labs/plainpost/services/core/calendar/assembly"
	"github.com/allhappy-labs/plainpost/services/core/calendar/window"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodecalendarv1"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type calendarWindowReader interface {
	Refresh(context.Context, identity.AccountID, []calendar.CalendarID, calendar.Window) (calendar.WindowSnapshot, error)
	RefreshIfStale(context.Context, identity.AccountID, []calendar.CalendarID, calendar.Window) (calendar.WindowSnapshot, error)
	Read(context.Context, identity.AccountID, []calendar.CalendarID, calendar.Window) (calendar.WindowSnapshot, error)
	Stop(identity.AccountID, calendar.ConnectionID)
}

// CalendarRuntime is available exactly when Assembled reports every owner. An
// incomplete runtime hides the capability and rejects new setup and commands,
// while reads, receipt polling, exact replays of admitted work and durable
// workers (reconciliation) continue.
type CalendarRuntime struct {
	Reconciler   *calendar.InvitationReconciler
	Responses    *calendar.ResponseService
	Worker       *calendar.Worker
	workerMu     sync.Mutex
	workerCancel context.CancelFunc
	workerDone   <-chan struct{}

	// StartInvitations starts the durable calendar workers' lifetime for an
	// account; its channel is closed once ctx ended and they all stopped.
	StartInvitations func(context.Context, identity.AccountID) <-chan struct{}
	Store            calendar.Store
	Setup            calendar.SetupStore
	Prepare          func(context.Context, CalendarConnectionCommand) (CalendarPreparedSetup, error)
	Secrets          secrets.SecretStore
	// GoogleOAuth is the Node-configured Google Desktop-app client. It is not
	// an assembly owner: an unconfigured client hides only Google setup.
	GoogleOAuth CalendarOAuthConfig
	Coordinator calendarWindowReader
	// Future handlers are explicit capabilities. Nil never acknowledges a write.
	Command     func(context.Context, sessionauth.Principal, calendar.Command) (calendar.Receipt, error)
	Invitations func(context.Context, sessionauth.Principal, []string) ([]calendar.Invitation, error)
	setupMu     sync.Mutex

	creator       *calendar.CreateService
	sendingLimits SendingLimits
	meet          admission.MeetCache
}

func (s *Service) calendarAuthority(ctx context.Context, p sessionauth.Principal) error {
	if err := validatePrincipal(p); err != nil {
		return err
	}
	if s == nil || s.currentAuthority == nil {
		return serviceProblem(ProblemUnavailable)
	}
	if err := s.requireCurrentPolicyAuthority(ctx, p); err != nil {
		return err
	}
	if s.calendar == nil || s.calendar.Store == nil {
		return serviceProblem(ProblemUnavailable)
	}
	return nil
}

// Assembled reports whether every read, setup, edit and response owner is
// present. It is the only gate for the advertised capability and for new setup,
// command admission and invitation ingestion: a declared capability must never
// outlive a missing owner.
func (r *CalendarRuntime) Assembled() bool {
	if r == nil || r.Store == nil || r.Setup == nil || r.Prepare == nil || r.Secrets == nil || r.Coordinator == nil || r.Invitations == nil || r.Command == nil {
		return false
	}
	responses := r.Responses
	if responses == nil || responses.Store == nil || responses.ProviderFactory == nil || responses.PrepareReply == nil || responses.PrepareUpdate == nil || responses.InspectResponse == nil || responses.Authority == nil {
		return false
	}
	return r.Worker != nil && r.Worker.Service == responses && r.Worker.Mail != nil && r.StartInvitations != nil
}

// googleAvailability advertises the configured client ID only when a readable
// client secret completes the configuration; the secret never leaves the Node.
func (r *CalendarRuntime) googleAvailability() CalendarGoogleAvailability {
	if !r.GoogleOAuth.Configured() {
		return CalendarGoogleAvailability{}
	}
	id := r.GoogleOAuth.ClientID
	return CalendarGoogleAvailability{Configured: true, ClientID: &id}
}

func (s *Service) CalendarCapabilities(ctx context.Context, p sessionauth.Principal) (CalendarCapabilities, error) {
	if err := s.calendarAuthority(ctx, p); err != nil {
		return CalendarCapabilities{}, err
	}
	return CalendarCapabilities{Version: 1, Providers: []string{"google", "caldav"}, Enabled: s.calendar.Assembled(), Google: s.calendar.googleAvailability()}, nil
}
func (s *Service) CalendarConnections(ctx context.Context, p sessionauth.Principal) (CalendarConnectionsResult, error) {
	result := CalendarConnectionsResult{Connections: []CalendarConnection{}}
	if err := s.calendarAuthority(ctx, p); err != nil {
		return result, err
	}
	rows, err := s.calendar.Store.Connections(ctx, p.AccountID)
	if err != nil {
		return result, mapCalendarError(err)
	}
	cols, err := s.calendar.Store.Collections(ctx, p.AccountID, nil)
	if err != nil {
		return result, mapCalendarError(err)
	}
	meets := s.calendar.meet.Meets(ctx, rows)
	for _, c := range rows {
		if c.Account != p.AccountID {
			return result, serviceProblem(ProblemConflict)
		}
		// Disconnected, erased and superseded failed setup attempts are terminal
		// history: their UUIDs can never be configured again.
		if !c.Enabled && !c.SetupFailed {
			continue
		}
		out := redactCalendarConnection(c)
		meet := meets[c.ID]
		for _, col := range cols {
			if col.Connection == c.ID {
				col.Meet = meet[col.ProviderID]
				out.Calendars = append(out.Calendars, redactCalendarCollection(col))
			}
		}
		// Storage admission keeps both bounds; a violation fails closed rather than
		// dropping an active connection or truncating its catalog.
		if len(out.Calendars) > calendar.MaxConnectionCalendars {
			return CalendarConnectionsResult{Connections: []CalendarConnection{}}, serviceProblem(ProblemUnavailable)
		}
		result.Connections = append(result.Connections, out)
	}
	if len(result.Connections) > calendar.MaxCatalogConnections {
		return CalendarConnectionsResult{Connections: []CalendarConnection{}}, serviceProblem(ProblemUnavailable)
	}
	return result, nil
}
func (s *Service) calendarConnection(ctx context.Context, p sessionauth.Principal, id string, generation uint64) (calendar.Connection, error) {
	if !validIdentifier(id) || generation == 0 || generation > nodecalendarv1.CounterMaximum {
		return calendar.Connection{}, serviceProblem(ProblemInvalidRequest)
	}
	rows, err := s.calendar.Store.Connections(ctx, p.AccountID)
	if err != nil {
		return calendar.Connection{}, mapCalendarError(err)
	}
	for _, c := range rows {
		if string(c.ID) == id && c.Account == p.AccountID && c.Enabled && c.Generation == generation {
			return c, nil
		}
	}
	return calendar.Connection{}, serviceProblem(ProblemConflict)
}
func (s *Service) DisconnectCalendar(ctx context.Context, p sessionauth.Principal, q CalendarDisconnectCommand) (CalendarConnectionResult, error) {
	if err := s.calendarAuthority(ctx, p); err != nil {
		return CalendarConnectionResult{}, err
	}
	if !validIdentifierBound(q.OperationID, 128) || !validCanonicalUUID(q.ConnectionID) || q.ExpectedGeneration == 0 || q.ExpectedGeneration >= nodecalendarv1.CounterMaximum {
		return CalendarConnectionResult{}, serviceProblem(ProblemInvalidRequest)
	}
	if s.calendar.Setup == nil {
		return CalendarConnectionResult{}, serviceProblem(ProblemUnavailable)
	}
	if s.calendar.Coordinator != nil {
		s.calendar.Coordinator.Stop(p.AccountID, calendar.ConnectionID(q.ConnectionID))
	}
	body, _ := EncodeCalendarJSON(q)
	op := calendar.SetupRecord{Account: p.AccountID, Connection: calendar.ConnectionID(q.ConnectionID), ExpectedGeneration: q.ExpectedGeneration, Generation: q.ExpectedGeneration + 1, TrustEpoch: p.TrustEpoch.Uint64(), OperationID: q.OperationID, Digest: sha256.Sum256(body)}
	c, err := s.calendar.Setup.DisconnectCalendar(ctx, op)
	if err != nil {
		return CalendarConnectionResult{}, mapCalendarError(err)
	}
	s.calendar.meet.Forget(p.AccountID, calendar.ConnectionID(q.ConnectionID))
	return CalendarConnectionResult{Connection: redactCalendarConnection(c), OperationID: q.OperationID, State: "confirmed"}, nil
}
func (s *Service) CalendarWindow(ctx context.Context, p sessionauth.Principal, q CalendarWindowRequest) (CalendarWindowResult, error) {
	if err := s.calendarAuthority(ctx, p); err != nil {
		return CalendarWindowResult{}, err
	}
	if calendar.ValidateWindow(q.Window) != nil || !validCursor(q.Cursor) {
		return CalendarWindowResult{}, serviceProblem(ProblemInvalidRequest)
	}
	if s.calendar.Coordinator == nil {
		return CalendarWindowResult{}, serviceProblem(ProblemUnavailable)
	}
	var snapshot calendar.WindowSnapshot
	var err error
	if q.Cursor == "" && q.Refresh {
		// Throttled per connection; concurrent refreshes share one flight.
		snapshot, err = s.calendar.Coordinator.RefreshIfStale(ctx, p.AccountID, nil, q.Window)
	} else {
		snapshot, err = s.calendar.Coordinator.Read(ctx, p.AccountID, nil, q.Window)
	}
	// Coordinator preserves per-connection failures alongside usable cached data.
	if err != nil && snapshot.Events == nil {
		return CalendarWindowResult{}, mapCalendarError(err)
	}
	result := CalendarWindowResult{Events: []CalendarEvent{}, Window: snapshot.Window, Coverage: snapshot.Coverage, RefreshedAt: snapshot.RefreshedAt.UTC().Format(time.RFC3339), Failures: map[string]string{}}
	for id, failure := range snapshot.Failures {
		// Bounded, provider-free codes: a connection either failed to refresh or
		// had individual resources skipped while the rest stayed visible.
		result.Failures[string(id)] = window.FailureCode(failure)
	}
	for _, event := range snapshot.Events {
		if event.Key.Account != p.AccountID {
			return CalendarWindowResult{}, serviceProblem(ProblemConflict)
		}
		result.Events = append(result.Events, redactCalendarEvent(event))
	}
	return paginateCalendar(result, q, p)
}
func (s *Service) CalendarEvent(ctx context.Context, p sessionauth.Principal, q CalendarEventRequest) (CalendarEventResult, error) {
	if err := s.calendarAuthority(ctx, p); err != nil {
		return CalendarEventResult{}, err
	}
	if !validIdentifier(q.EventID) {
		return CalendarEventResult{}, serviceProblem(ProblemInvalidRequest)
	}
	if s.calendar.Setup == nil {
		return CalendarEventResult{}, serviceProblem(ProblemUnavailable)
	}
	event, err := s.calendar.Setup.CalendarEvent(ctx, p.AccountID, calendar.EventID(q.EventID))
	if err != nil {
		return CalendarEventResult{}, mapCalendarError(err)
	}
	if event.Key.Account != p.AccountID || string(event.ID) != q.EventID {
		return CalendarEventResult{}, serviceProblem(ProblemConflict)
	}
	return CalendarEventResult{Event: redactCalendarEvent(event)}, nil
}
func (s *Service) CalendarInvitations(ctx context.Context, p sessionauth.Principal, q CalendarInvitationReadRequest) (CalendarInvitationReadResult, error) {
	if err := s.calendarAuthority(ctx, p); err != nil {
		return CalendarInvitationReadResult{}, err
	}
	if !calendarIDsValid(q.MessageIDs) {
		return CalendarInvitationReadResult{}, serviceProblem(ProblemInvalidRequest)
	}
	// Invitation ingestion and discovery are new calendar work: only an
	// assembled runtime serves them. Receipt reads and admitted work stay
	// available.
	if !s.calendar.Assembled() {
		return CalendarInvitationReadResult{}, serviceProblem(ProblemUnavailable)
	}
	if s.calendar.Invitations == nil {
		return CalendarInvitationReadResult{}, serviceProblem(ProblemUnavailable)
	}
	rows, err := s.calendar.Invitations(ctx, p, q.MessageIDs)
	if err != nil {
		return CalendarInvitationReadResult{}, mapCalendarError(err)
	}
	native, err := s.nativeInvitations(ctx, p.AccountID, rows)
	return CalendarInvitationReadResult{Invitations: native}, mapCalendarError(err)
}

// nativeInvitations is assembly.NativeInvitations over the runtime's store and coordinator.
func (s *Service) nativeInvitations(ctx context.Context, a identity.AccountID, rows []calendar.Invitation) ([]CalendarInvitation, error) {
	projector, _ := s.calendar.Coordinator.(assembly.InvitationEventProjector)
	return assembly.NativeInvitations(ctx, s.calendar.Store, projector, a, rows)
}
func (s *Service) SubmitCalendar(ctx context.Context, p sessionauth.Principal, q CalendarCommandRequest) (CalendarCommandResult, error) {
	if err := s.calendarAuthority(ctx, p); err != nil {
		return CalendarCommandResult{}, err
	}
	if calendar.ValidateCommand(q.Command) != nil {
		return CalendarCommandResult{}, serviceProblem(ProblemInvalidRequest)
	}
	if !s.calendar.Assembled() {
		return s.replayUnassembledCalendarCommand(ctx, p, q.Command)
	}
	if _, err := s.calendarConnection(ctx, p, string(q.Command.Connection), q.Command.Generation); err != nil {
		return CalendarCommandResult{}, err
	}
	if s.calendar.Command != nil {
		// A deduped response or edit answers with the canonical operation's receipt: its ID is the dedupe signal.
		receipt, err := s.calendar.Command(ctx, p, q.Command)
		return CalendarCommandResult{Receipt: receipt}, mapCalendarError(err)
	}
	// A create names no event to look up; only its own handler can admit it.
	if s.calendar.Setup == nil || q.Command.Create != nil {
		return CalendarCommandResult{}, serviceProblem(ProblemUnavailable)
	}
	e, err := s.calendar.Setup.CalendarEvent(ctx, p.AccountID, q.Command.Event)
	if err != nil {
		return CalendarCommandResult{}, mapCalendarError(err)
	}
	if e.Key.Account != p.AccountID || e.Key.Connection != q.Command.Connection {
		return CalendarCommandResult{}, serviceProblem(ProblemConflict)
	}
	if s.calendar.Command == nil {
		return CalendarCommandResult{}, serviceProblem(ProblemUnavailable)
	}
	receipt, err := s.calendar.Command(ctx, p, q.Command)
	return CalendarCommandResult{Receipt: receipt}, mapCalendarError(err)
}

// replayUnassembledCalendarCommand serves only an exact retry of an operation
// the account already admitted, so a client settling ambiguity reads its durable
// receipt. Anything else is a new command and is unavailable until every owner
// is assembled.
func (s *Service) replayUnassembledCalendarCommand(ctx context.Context, p sessionauth.Principal, q calendar.Command) (CalendarCommandResult, error) {
	prior, err := s.calendar.Store.Operation(ctx, p.AccountID, q.OperationID)
	if errors.Is(err, calendar.ErrNotFound) {
		return CalendarCommandResult{}, serviceProblem(ProblemUnavailable)
	}
	if err != nil {
		return CalendarCommandResult{}, mapCalendarError(err)
	}
	body, err := json.Marshal(q)
	if err != nil || prior.Account != p.AccountID || prior.Digest != sha256.Sum256(body) {
		return CalendarCommandResult{}, serviceProblem(ProblemConflict)
	}
	return CalendarCommandResult{Receipt: prior.Receipt}, nil
}

func (s *Service) CalendarReceipts(ctx context.Context, p sessionauth.Principal, q CalendarOperationReadRequest) (CalendarOperationReadResult, error) {
	result := CalendarOperationReadResult{Receipts: []CalendarReceipt{}, UnknownOperationIDs: []string{}}
	if err := s.calendarAuthority(ctx, p); err != nil {
		return result, err
	}
	if !calendarIDsValid(q.OperationIDs) {
		return result, serviceProblem(ProblemInvalidRequest)
	}
	for _, id := range q.OperationIDs {
		record, err := s.calendar.Store.Operation(ctx, p.AccountID, id)
		if errors.Is(err, calendar.ErrNotFound) {
			result.UnknownOperationIDs = append(result.UnknownOperationIDs, id)
			continue
		}
		if err != nil {
			return result, mapCalendarError(err)
		}
		if record.Account != p.AccountID {
			return result, serviceProblem(ProblemConflict)
		}
		// Keep the requested alias on the wire; the durable journal retains the canonical ID.
		receipt := record.Receipt
		receipt.OperationID = id
		result.Receipts = append(result.Receipts, receipt)
	}
	return result, nil
}
func calendarIDsValid(ids []string) bool {
	// operationIDs and messageIDs share the bound (TestGeneratedBoundsAgree).
	if len(ids) > nodecalendarv1.OperationReadRequestOperationIDsMaxItems {
		return false
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if !validIdentifier(id) || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}
func mapCalendarError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, calendar.ErrTargetCalendarRequired):
		return errors.Join(serviceProblem(ProblemConflict), calendar.ErrTargetCalendarRequired)
	case errors.Is(err, calendar.ErrIndexPending):
		return errors.Join(serviceProblem(ProblemConflict), calendar.ErrIndexPending)
	case errors.Is(err, calendar.ErrConflict), errors.Is(err, calendar.ErrStaleGeneration), errors.Is(err, calendar.ErrNotFound), errors.Is(err, calendar.ErrCalendarLimit),
		errors.Is(err, calendar.ErrRemapRequired), errors.Is(err, calendar.ErrTrustChanged):
		return serviceProblem(ProblemConflict)
	case errors.Is(err, calendar.ErrInvalid):
		return serviceProblem(ProblemInvalidRequest)
	default:
		return serviceProblem(ProblemUnavailable)
	}
}
func redactCalendarConnection(c calendar.Connection) CalendarConnection { return window.Connection(c) }
func redactCalendarEvent(e calendar.Event) CalendarEvent                { return window.Event(e) }

// errCalendarSnapshotChanged refines a conflict: the window's events changed
// between pages, and the client restarts from the first page.
var errCalendarSnapshotChanged = window.ErrSnapshotChanged

func paginateCalendar(snapshot CalendarWindowResult, q CalendarWindowRequest, p sessionauth.Principal) (CalendarWindowResult, error) {
	window.SortByID(snapshot.Events, func(e CalendarEvent) string { return e.ID })
	digest := window.SnapshotDigest(p.AccountID, p.TrustEpoch.Uint64(), snapshot.Window, snapshot.Events)
	all := snapshot.Events
	metadata := func() (int, error) {
		snapshot.Events = []CalendarEvent{}
		snapshot.NextCursor = ""
		raw, err := encodeCalendarFamily("window-result", snapshot)
		return len(raw), err
	}
	page, next, err := window.Page(all, digest, q.Cursor, metadata, func(e CalendarEvent) ([]byte, error) { return EncodeCalendarJSON(e) }, CalendarWindowBytes)
	switch {
	case errors.Is(err, window.ErrInvalidCursor):
		return CalendarWindowResult{}, serviceProblem(ProblemInvalidRequest)
	case errors.Is(err, window.ErrSnapshotChanged):
		return CalendarWindowResult{}, errors.Join(serviceProblem(ProblemConflict), errCalendarSnapshotChanged)
	case err != nil:
		return CalendarWindowResult{}, serviceProblem(ProblemUnavailable)
	}
	snapshot.Events = page
	snapshot.NextCursor = next
	return snapshot, nil
}

var _ CalendarService = (*Service)(nil)

// redactCalendarCollection fits display-only provider metadata to the closed nativeCollection schema
// (window.Collection).
func redactCalendarCollection(c calendar.Collection) CalendarCollection { return window.Collection(c) }

// StartWorkers runs the durable calendar workers for one runtime lifetime.
// Deferred or test-only runtimes without a worker lifetime start nothing.
func (r *CalendarRuntime) StartWorkers(ctx context.Context, a identity.AccountID) {
	if r == nil || ctx == nil || a.IsZero() {
		return
	}
	r.workerMu.Lock()
	defer r.workerMu.Unlock()
	if r.workerDone != nil {
		return
	}
	run, cancel := context.WithCancel(ctx)
	var done <-chan struct{}
	if r.StartInvitations != nil {
		done = r.StartInvitations(run, a)
	} else {
		closed := make(chan struct{})
		close(closed)
		done = closed
	}
	r.workerCancel, r.workerDone = cancel, done
}

func (r *CalendarRuntime) StopWorkers(ctx context.Context) error {
	if r == nil {
		return nil
	}
	r.workerMu.Lock()
	done, cancel := r.workerDone, r.workerCancel
	r.workerMu.Unlock()
	if cancel == nil {
		return nil
	}
	cancel()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// PauseCalendarWorkers keeps the durable calendar workers from claiming more work,
// or lets them again, without touching what is running: a hand-over's reversible
// drain. A cancelled invitation submission would be recorded as uncertain.
func (s *Service) PauseCalendarWorkers(paused bool) {
	if s == nil || s.calendar == nil {
		return
	}
	s.calendar.Worker.Pause(paused)
	s.calendar.Reconciler.Pause(paused)
}

// CalendarWorkersInFlight counts the calendar worker passes under way.
func (s *Service) CalendarWorkersInFlight() int {
	if s == nil || s.calendar == nil {
		return 0
	}
	return int(s.calendar.Worker.InFlight() + s.calendar.Reconciler.InFlight())
}

// StopCalendarWorkers cancels the worker lifetime and waits, bounded by ctx, for
// any admitted phase transition to be recorded.
func (s *Service) StopCalendarWorkers(ctx context.Context) error {
	if s == nil || s.calendar == nil {
		return nil
	}
	return s.calendar.StopWorkers(ctx)
}

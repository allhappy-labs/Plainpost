package clientapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// assembledCalendarRuntime builds the production runtime graph over stubs:
// read (store, setup, coordinator, invitations), edit (command) and response
// (response service, delivery authority, worker lifetime) owners.
func assembledCalendarRuntime(t *testing.T) *CalendarRuntime {
	t.Helper()
	store := &invitationAPIStore{}
	runtime := NewCalendarRuntime(store, &store.calendarAPIStoreStub, &calendarSecretStub{}, CalendarOAuthConfig{})
	assembleCalendarOwners(t, runtime, clientAPIHTTPPrincipalForPolicy().AccountID)
	return runtime
}

// assembleCalendarOwners binds the delivery owners (and a secret store when a
// test composed none) so a runtime built by NewCalendarRuntime is assembled.
func assembleCalendarOwners(t *testing.T, runtime *CalendarRuntime, account identity.AccountID) {
	t.Helper()
	if runtime.Secrets == nil {
		runtime.Secrets = &calendarSecretStub{values: map[secrets.SecretRef][]byte{}}
	}
	ConfigureCalendarDelivery(runtime, account, nil, nil, nil, func(context.Context) error { return nil })
	if !runtime.Assembled() {
		t.Fatal("calendar runtime is missing an owner")
	}
}

// completeCalendarOwners assembles a focused test runtime: every owner the test
// left unset becomes an inert owner that refuses work, so the test exercises
// only the owners it composed while the runtime still admits new work.
func completeCalendarOwners(r *CalendarRuntime) *CalendarRuntime {
	if r.Setup == nil {
		r.Setup = inertCalendarSetupStore{}
	}
	if r.GoogleOAuth.ClientID == "" && r.GoogleOAuth.ClientSecret == nil {
		// Focused setup tests compose a fake Prepare for the fixture client "client".
		r.GoogleOAuth = CalendarOAuthConfig{ClientID: "client", ClientSecret: func() ([]byte, error) { return []byte("fixture-desktop-secret"), nil }}
	}
	if r.Secrets == nil {
		r.Secrets = &calendarSecretStub{values: map[secrets.SecretRef][]byte{}}
	}
	if r.Prepare == nil {
		r.Prepare = func(context.Context, CalendarConnectionCommand) (CalendarPreparedSetup, error) {
			return CalendarPreparedSetup{}, errCalendarOwnerInert
		}
	}
	if r.Coordinator == nil {
		r.Coordinator = inertCalendarWindowReader{}
	}
	if r.Invitations == nil {
		r.Invitations = func(context.Context, sessionauth.Principal, []string) ([]calendar.Invitation, error) {
			return nil, errCalendarOwnerInert
		}
	}
	if r.Command == nil {
		r.Command = func(context.Context, sessionauth.Principal, calendar.Command) (calendar.Receipt, error) {
			return calendar.Receipt{}, errCalendarOwnerInert
		}
	}
	production := NewCalendarRuntime(r.Store, r.Setup, r.Secrets, CalendarOAuthConfig{}).Responses
	if r.Responses == nil {
		r.Responses = production
	}
	// A test-composed response service keeps its own owners; production
	// preparation fills only the ones it left unset.
	if r.Responses.ProviderFactory == nil {
		r.Responses.ProviderFactory = production.ProviderFactory
	}
	if r.Responses.PrepareReply == nil {
		r.Responses.PrepareReply = production.PrepareReply
	}
	if r.Responses.PrepareUpdate == nil {
		r.Responses.PrepareUpdate = production.PrepareUpdate
	}
	if r.Responses.InspectResponse == nil {
		r.Responses.InspectResponse = production.InspectResponse
	}
	if r.Responses.Authority == nil {
		r.Responses.Authority = func(context.Context, identity.AccountID, uint64, calendar.Connection, bool) error {
			return errCalendarOwnerInert
		}
	}
	if r.Worker == nil {
		r.Worker = &calendar.Worker{Service: r.Responses, Mail: inertCalendarMail{}, Reconcile: reconcileCalendarResponse}
	}
	if r.StartInvitations == nil {
		r.StartInvitations = func(ctx context.Context, _ identity.AccountID) <-chan struct{} { return ctx.Done() }
	}
	if !r.Assembled() {
		panic("focused calendar runtime is missing an owner")
	}
	return r
}

var errCalendarOwnerInert = errors.New("calendar owner not composed by this test")

type inertCalendarWindowReader struct{}

func (inertCalendarWindowReader) Refresh(context.Context, identity.AccountID, []calendar.CalendarID, calendar.Window) (calendar.WindowSnapshot, error) {
	return calendar.WindowSnapshot{}, errCalendarOwnerInert
}
func (inertCalendarWindowReader) RefreshIfStale(context.Context, identity.AccountID, []calendar.CalendarID, calendar.Window) (calendar.WindowSnapshot, error) {
	return calendar.WindowSnapshot{}, errCalendarOwnerInert
}
func (inertCalendarWindowReader) Read(context.Context, identity.AccountID, []calendar.CalendarID, calendar.Window) (calendar.WindowSnapshot, error) {
	return calendar.WindowSnapshot{}, errCalendarOwnerInert
}
func (inertCalendarWindowReader) Stop(identity.AccountID, calendar.ConnectionID) {}

type inertCalendarSetupStore struct{}

func (inertCalendarSetupStore) BeginCalendarSetup(context.Context, calendar.SetupRecord, calendar.Connection) (calendar.SetupRecord, error) {
	return calendar.SetupRecord{}, errCalendarOwnerInert
}
func (inertCalendarSetupStore) CalendarSetup(context.Context, identity.AccountID, string) (calendar.SetupRecord, error) {
	return calendar.SetupRecord{}, errCalendarOwnerInert
}
func (inertCalendarSetupStore) AdvanceCalendarSetup(context.Context, calendar.SetupRecord, calendar.StepState, calendar.StepState) error {
	return errCalendarOwnerInert
}
func (inertCalendarSetupStore) CompleteCalendarSetup(context.Context, calendar.SetupRecord, calendar.Connection, []calendar.Collection) error {
	return errCalendarOwnerInert
}
func (inertCalendarSetupStore) CalendarEvent(context.Context, identity.AccountID, calendar.EventID) (calendar.Event, error) {
	return calendar.Event{}, errCalendarOwnerInert
}
func (inertCalendarSetupStore) DisconnectCalendar(context.Context, calendar.SetupRecord) (calendar.Connection, error) {
	return calendar.Connection{}, errCalendarOwnerInert
}

type inertCalendarMail struct{}

func (inertCalendarMail) Submit(context.Context, identity.AccountID, identity.LogicalMailboxID, calendar.MailSubmission) (provider.OperationOutcome, error) {
	return provider.OperationOutcome{}, errCalendarOwnerInert
}

// No operator switch gates calendar: the capability is advertised exactly when
// every read, setup, edit and response owner is assembled.
func TestCalendarCapabilityEnabledExactlyWhenEveryOwnerIsAssembled(t *testing.T) {
	p := clientAPIHTTPPrincipalForPolicy()
	capability := func(runtime *CalendarRuntime) bool {
		t.Helper()
		s := calendarTestService()
		s.calendar = runtime
		got, err := s.CalendarCapabilities(context.Background(), p)
		if err != nil {
			t.Fatal(err)
		}
		if got.Version != 1 || len(got.Providers) != 2 {
			t.Fatalf("capability metadata changed: %+v", got)
		}
		return got.Enabled
	}
	if !capability(assembledCalendarRuntime(t)) {
		t.Fatal("fully assembled runtime hid calendar")
	}
	for name, drop := range map[string]func(*CalendarRuntime){
		"store":              func(r *CalendarRuntime) { r.Store = nil },
		"setup":              func(r *CalendarRuntime) { r.Setup = nil },
		"setup preparation":  func(r *CalendarRuntime) { r.Prepare = nil },
		"secrets":            func(r *CalendarRuntime) { r.Secrets = nil },
		"window reader":      func(r *CalendarRuntime) { r.Coordinator = nil },
		"invitation reader":  func(r *CalendarRuntime) { r.Invitations = nil },
		"edit command":       func(r *CalendarRuntime) { r.Command = nil },
		"response service":   func(r *CalendarRuntime) { r.Responses = nil },
		"response authority": func(r *CalendarRuntime) { r.Responses.Authority = nil },
		"worker":             func(r *CalendarRuntime) { r.Worker = nil },
		"worker delivery":    func(r *CalendarRuntime) { r.Worker.Mail = nil },
		"worker lifetime":    func(r *CalendarRuntime) { r.StartInvitations = nil },
	} {
		t.Run(name, func(t *testing.T) {
			runtime := assembledCalendarRuntime(t)
			drop(runtime)
			if runtime.Assembled() {
				t.Fatal("incomplete runtime reported assembled")
			}
			if runtime.Store == nil {
				// Without a store the authority boundary is unavailable.
				s := calendarTestService()
				s.calendar = runtime
				if _, err := s.CalendarCapabilities(context.Background(), p); ProblemCategory(err) != ProblemUnavailable {
					t.Fatalf("storeless capability = %v", err)
				}
				return
			}
			if capability(runtime) {
				t.Fatal("capability exposed without every owner")
			}
		})
	}
}

// An assembled runtime admits new commands, setup and invitation reads with no
// operator switch in front of them.
func TestCalendarAssembledRuntimeAdmitsCommandsSetupAndInvitations(t *testing.T) {
	p := clientAPIHTTPPrincipalForPolicy()
	store := &calendarAdmissionStore{invitationAPIStore: invitationAPIStore{calendarAPIStoreStub: calendarAPIStoreStub{connection: calendar.Connection{ID: "10000000-0000-4000-8000-000000000001", Account: p.AccountID, Generation: 1, Enabled: true}}}}
	runtime := NewCalendarRuntime(store, store, &calendarSecretStub{values: map[secrets.SecretRef][]byte{}}, CalendarOAuthConfig{})
	assembleCalendarOwners(t, runtime, p.AccountID)
	commands := 0
	runtime.Command = func(_ context.Context, _ sessionauth.Principal, q calendar.Command) (calendar.Receipt, error) {
		commands++
		return calendar.Receipt{OperationID: q.OperationID, Owner: "provider", Calendar: "pending", Delivery: "not_applicable", Event: q.Event}, nil
	}
	s := calendarTestService()
	s.calendar = runtime
	capabilities, err := s.CalendarCapabilities(context.Background(), p)
	if err != nil || !capabilities.Enabled {
		t.Fatalf("assembled capabilities = %+v, %v", capabilities, err)
	}
	edit := calendar.Command{OperationID: "new-op", Connection: store.connection.ID, Generation: 1, Event: "e", Revision: "r", Scope: "series", Edit: &calendar.Edit{Title: "edit"}}
	if result, err := s.SubmitCalendar(context.Background(), p, CalendarCommandRequest{Command: edit}); err != nil || commands != 1 || result.Receipt.OperationID != edit.OperationID {
		t.Fatalf("assembled runtime refused a new command: %+v %v calls=%d", result, err, commands)
	}
	setup := CalendarConnectionCommand{OperationID: "setup-admitted", Kind: "caldav", Configuration: CalendarConfiguration{CalDAV: &CalendarCalDAVConfiguration{Endpoint: "https://calendar.example.test", Username: "u", Password: "p", ApprovedRedirectOrigins: []string{}}}}
	if _, err := s.ConfigureCalendar(context.Background(), p, setup); ProblemCategory(err) != ProblemConflict || store.begins != 1 {
		t.Fatalf("assembled runtime did not admit setup to durable storage: %v begins=%d", err, store.begins)
	}
	if _, err := s.CalendarInvitations(context.Background(), p, CalendarInvitationReadRequest{MessageIDs: []string{"m"}}); err != nil {
		t.Fatalf("assembled runtime refused an invitation read: %v", err)
	}
}

// An incompletely assembled runtime (an old or partial composition) admits no
// new commands or setup while receipt reads remain available for admitted work.
func TestCalendarUnassembledRuntimeRejectsNewCommandsAndKeepsReceiptReads(t *testing.T) {
	p := clientAPIHTTPPrincipalForPolicy()
	store := &calendarReceiptStore{calendarAPIStoreStub: calendarAPIStoreStub{connection: calendar.Connection{ID: "10000000-0000-4000-8000-000000000001", Account: p.AccountID, Generation: 1, Enabled: true}}}
	s := calendarTestService()
	s.calendar = &CalendarRuntime{Store: store, Setup: store, Secrets: &calendarSecretStub{}}
	commands, prepares := 0, 0
	s.calendar.Command = func(context.Context, sessionauth.Principal, calendar.Command) (calendar.Receipt, error) {
		commands++
		return calendar.Receipt{}, nil
	}
	s.calendar.Prepare = func(context.Context, CalendarConnectionCommand) (CalendarPreparedSetup, error) {
		prepares++
		return CalendarPreparedSetup{}, nil
	}
	if s.calendar.Assembled() {
		t.Fatal("partial runtime reported assembled")
	}
	edit := calendar.Command{OperationID: "new-op", Connection: store.connection.ID, Generation: 1, Event: "e", Revision: "r", Scope: "series", Edit: &calendar.Edit{Title: "edit"}}
	if _, err := s.SubmitCalendar(context.Background(), p, CalendarCommandRequest{Command: edit}); ProblemCategory(err) != ProblemUnavailable || commands != 0 {
		t.Fatalf("unassembled runtime admitted a new command: %v calls=%d", err, commands)
	}
	setup := CalendarConnectionCommand{OperationID: "setup-unassembled", Kind: "caldav", Configuration: CalendarConfiguration{CalDAV: &CalendarCalDAVConfiguration{Endpoint: "https://calendar.example.test", Username: "u", Password: "p", ApprovedRedirectOrigins: []string{}}}}
	if _, err := s.ConfigureCalendar(context.Background(), p, setup); ProblemCategory(err) != ProblemUnavailable || prepares != 0 {
		t.Fatalf("unassembled runtime admitted setup: %v prepares=%d", err, prepares)
	}
	if _, err := s.CalendarInvitations(context.Background(), p, CalendarInvitationReadRequest{MessageIDs: []string{"m"}}); ProblemCategory(err) != ProblemUnavailable {
		t.Fatalf("unassembled runtime served an invitation read: %v", err)
	}
	// An exact retry of an admitted operation reads its durable receipt.
	admitted := edit
	admitted.OperationID = "admitted-op"
	store.put(t, p, admitted, calendar.Receipt{OperationID: admitted.OperationID, Owner: "email", Calendar: "confirmed", Delivery: "uncertain", Code: "acceptance_unknown", Event: admitted.Event})
	replay, err := s.SubmitCalendar(context.Background(), p, CalendarCommandRequest{Command: admitted})
	if err != nil || replay.Receipt.Delivery != "uncertain" || commands != 0 {
		t.Fatalf("exact replay while unassembled = %+v %v calls=%d", replay, err, commands)
	}
	changed := admitted
	changed.Edit = &calendar.Edit{Title: "different"}
	if _, err := s.SubmitCalendar(context.Background(), p, CalendarCommandRequest{Command: changed}); ProblemCategory(err) != ProblemConflict || commands != 0 {
		t.Fatalf("changed replay while unassembled = %v calls=%d", err, commands)
	}
	read, err := s.CalendarReceipts(context.Background(), p, CalendarOperationReadRequest{OperationIDs: []string{admitted.OperationID, "never"}})
	if err != nil || len(read.Receipts) != 1 || read.Receipts[0].Delivery != "uncertain" || len(read.UnknownOperationIDs) != 1 {
		t.Fatalf("receipt read while unassembled = %+v %v", read, err)
	}
	if _, err := s.CalendarConnections(context.Background(), p); err != nil {
		t.Fatalf("connection read while unassembled = %v", err)
	}
}

// calendarAdmissionStore records whether new setup reached durable admission.
type calendarAdmissionStore struct {
	invitationAPIStore
	begins int
}

func (s *calendarAdmissionStore) CalendarSetup(context.Context, identity.AccountID, string) (calendar.SetupRecord, error) {
	return calendar.SetupRecord{}, calendar.ErrNotFound
}

func (s *calendarAdmissionStore) BeginCalendarSetup(_ context.Context, record calendar.SetupRecord, _ calendar.Connection) (calendar.SetupRecord, error) {
	s.begins++
	return record, calendar.ErrConflict
}

type calendarReceiptStore struct {
	calendarAPIStoreStub
	operations map[string]calendar.OperationRecord
}

func (s *calendarReceiptStore) put(t *testing.T, p sessionauth.Principal, q calendar.Command, receipt calendar.Receipt) {
	t.Helper()
	body, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	if s.operations == nil {
		s.operations = map[string]calendar.OperationRecord{}
	}
	s.operations[q.OperationID] = calendar.OperationRecord{Account: p.AccountID, Command: q, Digest: sha256.Sum256(body), RequestBody: body, Receipt: receipt, Generation: q.Generation}
}

func (s *calendarReceiptStore) Operation(_ context.Context, a identity.AccountID, id string) (calendar.OperationRecord, error) {
	record, ok := s.operations[id]
	if !ok || record.Account != a {
		return calendar.OperationRecord{}, calendar.ErrNotFound
	}
	return record, nil
}

func (s *calendarReceiptStore) CalendarSetup(context.Context, identity.AccountID, string) (calendar.SetupRecord, error) {
	return calendar.SetupRecord{}, calendar.ErrNotFound
}

package calendar

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// creatingProvider is a provider that accepts new events by identity. It models
// an applied write whose reply is lost, and refuses a second write of an identity.
type creatingProvider struct {
	*responseProvider
	creates  int
	loseNext bool
	refuse   error
	// existsOnWrite models a 412: the identity is already there, from another write.
	existsOnWrite bool
	rewrite       func([]byte) []byte
}

func (p *creatingProvider) Create(ctx context.Context, _ Collection, r Resource) (Resource, error) {
	if err := CheckDispatchFence(ctx); err != nil {
		return Resource{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.creates++
	if p.refuse != nil {
		return Resource{}, p.refuse
	}
	if p.existsOnWrite {
		r.Revision = "existing"
		p.resources[r.ProviderID] = r
		return r, ErrAlreadyCreated
	}
	if _, exists := p.resources[r.ProviderID]; exists {
		return Resource{}, ErrConflict
	}
	r.Revision = "created-1"
	if p.rewrite != nil {
		r.Data = p.rewrite(r.Data)
	}
	p.resources[r.ProviderID] = r
	if p.loseNext {
		p.loseNext = false
		return Resource{}, errors.New("connection closed after acceptance")
	}
	return r, nil
}

func TestCreateFinalReadFailsThePendingInvitation(t *testing.T) {
	h := caldavCreateFixture(t, false)
	h.withGuests("ada@example.test")
	h.submitCreate(t, h.command)
	h.created.refuse = errors.New("reset")
	h.drain(t, 1)
	h.store.mu.Lock()
	h.store.ops[journalKey(h.store.account, "create-op")].ReconcileAttempts = MaxReconcileAttempts - 1
	h.store.mu.Unlock()
	h.created.refuse = errors.New("reset")
	h.drain(t, 1)
	got := h.store.op("create-op").Receipt
	if got.Calendar != "uncertain" || got.Delivery != "failed" {
		t.Fatalf("%+v", got)
	}
}

type createHarness struct {
	*responseHarness
	creator *CreateService
	created *creatingProvider
	command Command
	inspect string
}

// createEpoch is the workers' "now" in the create tests: a day before validCreateForTest's event (25 October
// 2031, Zürich), so its invitation is never past whatever the wall clock says (#15).
var createEpoch = time.Date(2031, 10, 24, 9, 0, 0, 0, time.UTC)

// pinnedNow is the wall clock moved to start at an epoch: time still passes (leases run as they would), but the
// dates the worker judges against are the test's.
func pinnedNow(epoch time.Time) func() time.Time {
	offset := time.Until(epoch)
	return func() time.Time { return time.Now().Add(offset) }
}

func createFixture(t *testing.T, conn func(*Connection), col func(*Collection)) *createHarness {
	t.Helper()
	h := responseFixture(t)
	h.worker.Now = pinnedNow(createEpoch)
	c := &h.store.connections[0]
	c.Kind, c.Delivery = "google", "google"
	h.store.collections[0].Meet = false
	stored := &h.store.collections[0]
	stored.ProviderID = "me@example.test"
	stored.Scheduling = true
	current := *stored
	current.Meet = true
	if conn != nil {
		conn(c)
	}
	if col != nil {
		col(&current)
	}
	h.provider.cols = []Collection{current}
	created := &creatingProvider{responseProvider: h.provider}
	factory := func(context.Context, Connection) (Provider, error) { return created, nil }
	h.service.ProviderFactory = factory
	out := &createHarness{responseHarness: h, created: created}
	inspect := func(_ context.Context, _ Connection, _ Collection, r Resource, o OperationRecord) (CreatedEvent, bool) {
		return CreatedEvent{ID: EventID("projected-" + r.ProviderID), Code: out.inspect}, r.ProviderID == o.Frozen.Prepared.ProviderID
	}
	h.worker.Reconcile = func(r Resource, o OperationRecord) bool { return r.ProviderID == o.Frozen.Prepared.ProviderID }
	h.worker.InspectCreate = inspect
	h.service.PrepareInvite = func(Resource) (MailSubmission, error) {
		return MailSubmission{From: "me@example.test", To: []string{"ada@example.test"}, MIME: []byte("Content-Type: text/calendar; method=REQUEST\r\n\r\nBEGIN:VCALENDAR")}, nil
	}
	out.creator = &CreateService{Durable: h.service, Store: h.store, ProviderFactory: factory, Inspect: inspect,
		PrepareCreate: func(_ context.Context, _ Connection, _ Collection, e NewEvent, _ time.Time) (PreparedCreate, error) {
			return PreparedCreate{Resource: Resource{Data: []byte("frozen " + e.ProviderID)}, Event: EventID("planned-" + e.ProviderID)}, nil
		}}
	create := validCreateForTest()
	create.Guests = []string{}
	out.command = Command{OperationID: "create-op", Connection: "conn", Generation: 1, Scope: "occurrence", Create: &create}
	return out
}

func (h *createHarness) submitCreate(t *testing.T, q Command) Receipt {
	t.Helper()
	r, err := h.creator.SubmitCreate(responseContext(), h.store.account, q)
	if err != nil {
		t.Fatal("admission", err)
	}
	return r
}

func TestCreateSeedIsStablePerAccountAndOperation(t *testing.T) {
	a, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	b, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000002")
	if CreateSeed(a, "op") != CreateSeed(a, "op") {
		t.Fatal("seed isn't stable")
	}
	if CreateSeed(a, "op") == CreateSeed(a, "op2") || CreateSeed(a, "op") == CreateSeed(b, "op") {
		t.Fatal("seed collides across operations or accounts")
	}
}

func TestGoogleEventIDAlphabetAndLength(t *testing.T) {
	a, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	id := GoogleEventID(CreateSeed(a, "op"))
	if !regexp.MustCompile(`^[0-9a-v]{26}$`).MatchString(id) {
		t.Fatalf("event id %q", id)
	}
}

func TestCreateRepeatPresetsBuildRRULE(t *testing.T) {
	start := CalendarTime{Kind: "date_time", Value: "2026-10-28T23:30:00", Timezone: "America/Los_Angeles"} // a Wednesday there
	for preset, want := range map[string]string{
		"none": "", "daily": "FREQ=DAILY", "weekdays": "FREQ=WEEKLY;BYDAY=MO,TU,WE,TH,FR",
		"weekly": "FREQ=WEEKLY;BYDAY=WE", "monthly": "FREQ=MONTHLY;BYMONTHDAY=28", "yearly": "FREQ=YEARLY",
	} {
		if got, err := RepeatRule(preset, start); err != nil || got != want {
			t.Errorf("%s = %q %v", preset, got, err)
		}
	}
	allDay := CalendarTime{Kind: "date", Value: "2026-11-01", Timezone: "UTC"} // a Sunday
	if got, _ := RepeatRule("weekly", allDay); got != "FREQ=WEEKLY;BYDAY=SU" {
		t.Errorf("all-day weekly = %q", got)
	}
	if _, err := RepeatRule("hourly", start); err == nil {
		t.Error("unknown preset accepted")
	}
}

func TestCreateAdmitsWithoutAWriteAndNamesTheEvent(t *testing.T) {
	h := createFixture(t, nil, nil)
	r := h.submitCreate(t, h.command)
	want := EventID("planned-" + GoogleEventID(CreateSeed(h.store.account, "create-op")))
	if r.Calendar != "pending" || r.Delivery != "not_needed" || r.Owner != "google" || r.Event != want || r.Revision != "" {
		t.Fatalf("receipt %+v", r)
	}
	if h.created.creates != 0 {
		t.Fatal("admission wrote")
	}
	frozen := h.store.op("create-op").Frozen
	if frozen == nil || string(frozen.Prepared.Data) == "" || frozen.Source.Revision != "" || frozen.Target.ID != "cal" {
		t.Fatalf("frozen %+v", frozen)
	}
}

func TestCreateExactRetryReturnsStoredReceipt(t *testing.T) {
	h := createFixture(t, nil, nil)
	first := h.submitCreate(t, h.command)
	if again := h.submitCreate(t, h.command); again != first {
		t.Fatalf("retry %+v, first %+v", again, first)
	}
	h.drain(t, 1)
	confirmed := h.submitCreate(t, h.command)
	if confirmed.Calendar != "confirmed" || h.created.creates != 1 {
		t.Fatalf("after work %+v, creates %d", confirmed, h.created.creates)
	}
	h.drain(t, 2)
	if h.created.creates != 1 {
		t.Fatalf("confirmed create written again: %d", h.created.creates)
	}
}

func TestCreateRetryOutlivesAChangedConnection(t *testing.T) {
	h := createFixture(t, nil, nil)
	first := h.submitCreate(t, h.command)
	h.store.connections[0].Generation = 2
	if again := h.submitCreate(t, h.command); again != first {
		t.Fatalf("receipt lost with its connection: %+v", again)
	}
}

func TestCreateDigestMismatchConflicts(t *testing.T) {
	h := createFixture(t, nil, nil)
	h.submitCreate(t, h.command)
	other := h.command
	changed := *other.Create
	changed.Title = "Something else"
	other.Create = &changed
	if _, err := h.creator.SubmitCreate(responseContext(), h.store.account, other); !errors.Is(err, ErrConflict) {
		t.Fatalf("same operation, other event: %v", err)
	}
}

func TestCreateIdenticalEventsAreTwoIntents(t *testing.T) {
	h := createFixture(t, nil, nil)
	first := h.submitCreate(t, h.command)
	other := h.command
	other.OperationID = "create-op-2"
	second := h.submitCreate(t, other)
	if first.Event == second.Event || second.OperationID != "create-op-2" {
		t.Fatalf("second identical event was folded into the first: %+v", second)
	}
}

func TestCreateGoogleRetryAfterLostReplyMakesOneEvent(t *testing.T) {
	h := createFixture(t, nil, nil)
	h.created.loseNext = true
	admitted := h.submitCreate(t, h.command)
	h.drain(t, 1)
	got := h.submitCreate(t, h.command)
	id := GoogleEventID(CreateSeed(h.store.account, "create-op"))
	if h.created.creates != 1 || len(h.created.resources) != 2 { // the fixture's own event and this one
		t.Fatalf("creates %d, resources %d", h.created.creates, len(h.created.resources))
	}
	if got.Calendar != "confirmed" || got.Revision != "created-1" || got.Event != EventID("projected-"+id) || admitted.OperationID != got.OperationID {
		t.Fatalf("receipt %+v", got)
	}
	h.drain(t, 3)
	if h.created.creates != 1 {
		t.Fatal("reconciled create written again")
	}
}

// A crash between the claim and the provider leaves an unprovable write. While
// reads find nothing it stays uncertain; after repeated reads the derived identity
// makes one more write safe, and it is the only one that lands.
func TestCreateCrashBeforeWriteRecoversAfterRepeatedReads(t *testing.T) {
	h := createFixture(t, nil, nil)
	h.submitCreate(t, h.command)
	h.worker.Checkpoint = func(at string) error {
		if at == "before_provider" {
			return errors.New("injected process loss")
		}
		return nil
	}
	if err := h.worker.RunOnce(context.Background()); err == nil {
		t.Fatal("crash not injected")
	}
	h.drain(t, createRedispatchAfterReads-1)
	if got := h.store.op("create-op").Receipt; got.Calendar != "uncertain" || h.created.creates != 0 {
		t.Fatalf("too early: %+v, creates %d", got, h.created.creates)
	}
	if got := h.submitCreate(t, h.command); got.Calendar != "uncertain" || h.created.creates != 0 {
		t.Fatalf("check again wrote: %+v, creates %d", got, h.created.creates)
	}
	h.drain(t, 1)
	if got := h.store.op("create-op").Receipt; got.Calendar != "confirmed" || h.created.creates != 1 {
		t.Fatalf("not recovered: %+v, creates %d", got, h.created.creates)
	}
	h.drain(t, 3)
	if h.created.creates != 1 {
		t.Fatal("recovered create written again")
	}
}

// A 5xx that created nothing recovers the same way.
func TestCreateServerErrorThatCreatedNothingRecovers(t *testing.T) {
	h := createFixture(t, nil, nil)
	h.submitCreate(t, h.command)
	h.created.refuse = errors.New("google_calendar_backoff status 503")
	h.drain(t, 1)
	if got := h.store.op("create-op").Receipt; got.Calendar != "uncertain" || h.created.creates != 1 {
		t.Fatalf("%+v, creates %d", got, h.created.creates)
	}
	h.created.refuse = nil
	h.drain(t, createRedispatchAfterReads-1)
	if h.created.creates != 1 {
		t.Fatalf("re-sent too early: %d", h.created.creates)
	}
	h.drain(t, 1)
	if got := h.store.op("create-op").Receipt; got.Calendar != "confirmed" || h.created.creates != 2 {
		t.Fatalf("%+v, creates %d", got, h.created.creates)
	}
}

// The event may land after the reads that missed it: the re-dispatch finds it.
func TestCreateRedispatchFindsAnEventThatLandedLate(t *testing.T) {
	h := createFixture(t, nil, nil)
	h.submitCreate(t, h.command)
	h.created.refuse = errors.New("reset")
	h.drain(t, 1)
	h.created.refuse = nil
	h.drain(t, createRedispatchAfterReads-1)
	id := h.store.op("create-op").Frozen.Prepared
	id.Revision = "late"
	h.created.resources[id.ProviderID] = id
	h.drain(t, 1)
	if got := h.store.op("create-op").Receipt; got.Calendar != "confirmed" || got.Revision != "late" || h.created.creates != 1 {
		t.Fatalf("%+v, creates %d", got, h.created.creates)
	}
}

// Edits and responses never re-dispatch from uncertain.
func TestResponseNeverRedispatchesFromUncertain(t *testing.T) {
	h := responseFixture(t)
	h.submit(t, h.command)
	h.provider.failWrite = errors.New("reset")
	h.drain(t, 1)
	writes := h.provider.writes
	h.provider.failWrite, h.provider.getErr = nil, ErrNotFound
	h.drain(t, 2*createRedispatchAfterReads)
	if got := h.store.op("op").Receipt; got.Calendar != "uncertain" || h.provider.writes != writes {
		t.Fatalf("%+v, writes %d then %d", got, writes, h.provider.writes)
	}
}

func TestCreateRejectionLeftPendingFinishesOnReplay(t *testing.T) {
	h := createFixture(t, nil, func(c *Collection) { c.Meet = false })
	h.command.Create.Conference = "google_meet"
	got := h.submitCreate(t, h.command)
	h.store.mu.Lock()
	row := h.store.ops[journalKey(h.store.account, "create-op")]
	row.Receipt.Calendar = "pending" // the process died between the two records
	h.store.mu.Unlock()
	if again := h.submitCreate(t, h.command); again.Calendar != "failed" || again.Code != got.Code {
		t.Fatalf("%+v", again)
	}
}

func TestCreateCapsGuestsBeforeWrite(t *testing.T) {
	h := createFixture(t, nil, nil)
	guests := make([]string, MaxCreateInvitees+1)
	for i := range guests {
		guests[i] = "g" + strconv.Itoa(i) + "@example.test"
	}
	h.command.Create.Guests = guests
	if got := h.submitCreate(t, h.command); got.Calendar != "failed" || got.Code != CreateCodeTooManyGuests {
		t.Fatalf("%+v", got)
	}
	h.command.OperationID = "create-op-2"
	h.command.Create.Guests = guests[:MaxCreateInvitees]
	if got := h.submitCreate(t, h.command); got.Calendar != "pending" {
		t.Fatalf("%+v", got)
	}
}

func TestCreateUnpreparablePayloadIsInvalid(t *testing.T) {
	h := createFixture(t, nil, nil)
	h.creator.PrepareCreate = func(context.Context, Connection, Collection, NewEvent, time.Time) (PreparedCreate, error) {
		return PreparedCreate{}, errors.New("calendar_line_limit")
	}
	if _, err := h.creator.SubmitCreate(responseContext(), h.store.account, h.command); !errors.Is(err, ErrInvalid) {
		t.Fatalf("%v", err)
	}
}

// "Check again" finds an uncertain create at once, without waiting for a lease.
func TestCreateCheckAgainConfirmsAnUncertainWrite(t *testing.T) {
	h := createFixture(t, nil, nil)
	h.submitCreate(t, h.command)
	h.worker.Checkpoint = func(at string) error {
		if at == "after_provider" {
			return errors.New("injected process loss")
		}
		return nil
	}
	if err := h.worker.RunOnce(context.Background()); err == nil {
		t.Fatal("crash not injected")
	}
	h.store.mu.Lock()
	h.store.ops[journalKey(h.store.account, "create-op")].Receipt.Calendar = "uncertain"
	h.store.mu.Unlock()
	got := h.submitCreate(t, h.command)
	if got.Calendar != "confirmed" || h.created.creates != 1 {
		t.Fatalf("receipt %+v, creates %d", got, h.created.creates)
	}
}

func TestCreateMeetFailureKeepsEventAndReportsCode(t *testing.T) {
	h := createFixture(t, nil, nil)
	h.command.Create.Conference = "google_meet"
	h.inspect = CreateCodeMeetUnavailable
	h.submitCreate(t, h.command)
	h.drain(t, 1)
	got := h.store.op("create-op").Receipt
	if got.Calendar != "confirmed" || got.Code != CreateCodeMeetUnavailable || h.created.creates != 1 {
		t.Fatalf("receipt %+v, creates %d", got, h.created.creates)
	}
}

func TestCreateMeetOnCalendarWithoutMeetRejectedBeforeWrite(t *testing.T) {
	h := createFixture(t, nil, func(c *Collection) { c.Meet = false })
	h.command.Create.Conference = "google_meet"
	got := h.submitCreate(t, h.command)
	if got.Calendar != "failed" || got.Code != CreateCodeMeetUnavailable || got.Event == "" {
		t.Fatalf("receipt %+v", got)
	}
	h.drain(t, 2)
	if h.created.creates != 0 {
		t.Fatal("rejected create was written")
	}
	if again := h.submitCreate(t, h.command); again != got {
		t.Fatalf("retry %+v", again)
	}
}

func TestCreateReadOnlyCalendarConflicts(t *testing.T) {
	h := createFixture(t, nil, func(c *Collection) { c.Writable = false })
	if _, err := h.creator.SubmitCreate(responseContext(), h.store.account, h.command); !errors.Is(err, ErrConflict) {
		t.Fatalf("read-only calendar: %v", err)
	}
	if h.store.ops[journalKey(h.store.account, "create-op")] != nil {
		t.Fatal("journaled a create on a read-only calendar")
	}
}

func TestCreateUnknownCalendarIsNotFound(t *testing.T) {
	h := createFixture(t, nil, nil)
	h.command.Create.Calendar = "elsewhere"
	if _, err := h.creator.SubmitCreate(responseContext(), h.store.account, h.command); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown calendar: %v", err)
	}
}

func TestCreateLostTrustBeforeDispatchNeverWrites(t *testing.T) {
	h := createFixture(t, nil, nil)
	h.submitCreate(t, h.command)
	h.service.Authority = func(context.Context, identity.AccountID, uint64, Connection, bool) error { return ErrTrustChanged }
	h.drain(t, 2)
	got := h.store.op("create-op").Receipt
	if got.Calendar != "failed" || got.Code != "trust_changed" || h.created.creates != 0 {
		t.Fatalf("receipt %+v, creates %d", got, h.created.creates)
	}
}

func TestCreateDefiniteRefusalFailsAndUnsentRefusalRetries(t *testing.T) {
	h := createFixture(t, nil, nil)
	h.created.refuse = errors.Join(ErrConflict, errors.New("google_calendar_permission_denied"))
	h.submitCreate(t, h.command)
	h.drain(t, 2)
	if got := h.store.op("create-op").Receipt; got.Calendar != "failed" || h.created.creates != 1 {
		t.Fatalf("receipt %+v, creates %d", got, h.created.creates)
	}

	h = createFixture(t, nil, nil)
	h.created.refuse = &NotDispatchedError{Err: errors.New("google_calendar_backoff")}
	h.submitCreate(t, h.command)
	h.drain(t, 1)
	if got := h.store.op("create-op").Receipt; got.Calendar != "pending" {
		t.Fatalf("receipt %+v", got)
	}
	h.created.refuse = nil
	h.drain(t, 1)
	if got := h.store.op("create-op").Receipt; got.Calendar != "confirmed" {
		t.Fatalf("receipt %+v", got)
	}
}

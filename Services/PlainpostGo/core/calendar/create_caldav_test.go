package calendar

import (
	"bytes"
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/limit"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func caldavCreateFixture(t *testing.T, scheduling bool) *createHarness {
	t.Helper()
	h := createFixture(t, nil, nil)
	c := &h.store.connections[0]
	c.Kind, c.Delivery = "caldav", "email"
	stored := &h.store.collections[0]
	stored.ProviderID, stored.Scheduling, stored.Meet = "https://dav.example.test/cal/", scheduling, false
	h.provider.cols = []Collection{*stored}
	return h
}

func (h *createHarness) withGuests(guests ...string) {
	create := *h.command.Create
	create.Guests = guests
	h.command.Create = &create
}

func TestCreateCalDAVDerivesItsResource(t *testing.T) {
	h := caldavCreateFixture(t, false)
	var event NewEvent
	prepare := h.creator.PrepareCreate
	h.creator.PrepareCreate = func(ctx context.Context, c Connection, col Collection, e NewEvent, now time.Time) (PreparedCreate, error) {
		event = e
		return prepare(ctx, c, col, e, now)
	}
	r := h.submitCreate(t, h.command)
	seed := CreateSeed(h.store.account, "create-op")
	if event.UID != CalDAVUID(seed) || !strings.HasSuffix(event.UID, "@plainpost") {
		t.Fatalf("uid %q", event.UID)
	}
	if event.ProviderID != "https://dav.example.test/cal/"+CalDAVResourceName(seed) {
		t.Fatalf("resource %q", event.ProviderID)
	}
	if event.Organizer != "me@example.test" || r.Owner != "email" || r.Delivery != "not_needed" {
		t.Fatalf("%+v %+v", event, r)
	}
}

func TestCreateBasicCalDAVWithoutGuestsNeedsNoMailbox(t *testing.T) {
	h := caldavCreateFixture(t, false)
	h.store.connections[0].SendingMailbox = identity.LogicalMailboxID{}
	mailChecked := false
	h.service.Authority = func(_ context.Context, _ identity.AccountID, _ uint64, _ Connection, mail bool) error {
		mailChecked = mailChecked || mail
		return nil
	}
	h.submitCreate(t, h.command)
	h.drain(t, 2)
	got := h.store.op("create-op").Receipt
	if got.Calendar != "confirmed" || got.Delivery != "not_needed" || h.mail.calls != 0 || mailChecked {
		t.Fatalf("%+v, mail %d, checked %v", got, h.mail.calls, mailChecked)
	}
}

func TestCreateCalDAVRetryAfterLostReplyMakesOneEvent(t *testing.T) {
	h := caldavCreateFixture(t, false)
	h.created.loseNext = true
	h.submitCreate(t, h.command)
	h.drain(t, 1)
	got := h.submitCreate(t, h.command)
	if got.Calendar != "confirmed" || h.created.creates != 1 {
		t.Fatalf("%+v, creates %d", got, h.created.creates)
	}
	h.drain(t, 3)
	if h.created.creates != 1 {
		t.Fatal("reconciled create written again")
	}
}

func TestCreateSchedulingServerOwnsDeliveryAndSendsNoMail(t *testing.T) {
	h := caldavCreateFixture(t, true)
	h.store.connections[0].SendingMailbox = identity.LogicalMailboxID{}
	h.withGuests("ada@example.test")
	r := h.submitCreate(t, h.command)
	if r.Owner != "caldav_server" || r.Delivery != "not_needed" {
		t.Fatalf("%+v", r)
	}
	h.drain(t, 2)
	got := h.store.op("create-op")
	if got.Receipt.Calendar != "confirmed" || h.mail.calls != 0 || len(got.Frozen.Mail.MIME) != 0 {
		t.Fatalf("%+v, mail %d", got.Receipt, h.mail.calls)
	}
}

func TestCreateBasicCalDAVWithGuestsRequiresIdentity(t *testing.T) {
	for name, breakIdentity := range map[string]func(*createHarness){
		"no mailbox": func(h *createHarness) { h.store.connections[0].SendingMailbox = identity.LogicalMailboxID{} },
		"no address": func(h *createHarness) { h.store.connections[0].AttendeeAddress = "" },
		"mailbox unmapped": func(h *createHarness) {
			h.service.Authority = func(_ context.Context, _ identity.AccountID, _ uint64, _ Connection, mail bool) error {
				if mail {
					return ErrRemapRequired
				}
				return nil
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := caldavCreateFixture(t, false)
			breakIdentity(h)
			h.withGuests("ada@example.test")
			got := h.submitCreate(t, h.command)
			if got.Calendar != "failed" || got.Code != CreateCodeIdentityRequired {
				t.Fatalf("%+v", got)
			}
			h.drain(t, 2)
			if h.created.creates != 0 || h.mail.calls != 0 {
				t.Fatalf("creates %d, mail %d", h.created.creates, h.mail.calls)
			}
		})
	}
}

func TestCreateOrganizerAloneIsNoGuest(t *testing.T) {
	h := caldavCreateFixture(t, false)
	h.withGuests("me@example.test")
	r := h.submitCreate(t, h.command)
	if r.Delivery != "not_needed" {
		t.Fatalf("%+v", r)
	}
}

// The event and its invitation are frozen together; a process loss at any boundary
// never sends the mail twice, and never before the write is proven.
func TestCreateBasicCalDAVInvitationSentOnceAcrossRestart(t *testing.T) {
	want := map[string]struct {
		creates, mails    int
		calendar, deliver StepState
	}{
		"before_provider": {1, 1, "confirmed", "confirmed"},
		"after_provider":  {1, 1, "confirmed", "confirmed"},
		"before_mail":     {1, 0, "confirmed", "uncertain"},
		"after_mail":      {1, 1, "confirmed", "uncertain"},
	}
	for point, expected := range want {
		t.Run(point, func(t *testing.T) {
			h := caldavCreateFixture(t, false)
			h.withGuests("ada@example.test")
			r := h.submitCreate(t, h.command)
			if r.Owner != "email" || r.Delivery != "pending" || h.created.creates != 0 || h.mail.calls != 0 {
				t.Fatalf("admission %+v", r)
			}
			frozen := h.store.op("create-op").Frozen
			if !bytes.Contains(frozen.Mail.MIME, []byte("method=REQUEST")) || !strings.HasPrefix(string(frozen.Mail.MIME), "Message-ID: ") {
				t.Fatalf("mail not frozen: %s", frozen.Mail.MIME)
			}
			h.worker.Checkpoint = func(at string) error {
				if at == point {
					return errors.New("injected process loss")
				}
				return nil
			}
			if err := h.worker.RunOnce(context.Background()); err == nil {
				t.Fatal("crash not injected")
			}
			h.drain(t, 4)
			got := h.store.op("create-op")
			if h.created.creates != expected.creates || h.mail.calls != expected.mails || got.Receipt.Calendar != expected.calendar || got.Receipt.Delivery != expected.deliver {
				t.Fatalf("%+v, creates %d, mail %d", got.Receipt, h.created.creates, h.mail.calls)
			}
			if h.mail.calls == 1 && !bytes.Equal(h.mail.messages[0].MIME, frozen.Mail.MIME) {
				t.Fatal("MIME regenerated across restart")
			}
		})
	}
}

// A journal whose allowance is used up, as BeginOperation finds under its lock.
type fullJournal struct{ *journalStore }

func (s *fullJournal) BeginOperation(ctx context.Context, o OperationRecord) (OperationRecord, error) {
	if o.Frozen != nil && len(o.Frozen.Mail.To) > 0 {
		return OperationRecord{}, ErrCreateInvitationAllowance
	}
	return s.journalStore.BeginOperation(ctx, o)
}

func TestCreateDailyInvitationAllowance(t *testing.T) {
	h := caldavCreateFixture(t, false)
	full := &fullJournal{journalStore: h.store}
	h.creator.Store = full
	h.service.Store = full
	h.withGuests("ada@example.test")
	if got := h.submitCreate(t, h.command); got.Calendar != "failed" || got.Code != CreateCodeInvitationLimit {
		t.Fatalf("%+v", got)
	}
	// Mail Plainpost doesn't send doesn't count.
	h.command.OperationID = "create-op-2"
	h.withGuests()
	if got := h.submitCreate(t, h.command); got.Calendar != "pending" {
		t.Fatalf("%+v", got)
	}
}

// A retry after retention admits the operation afresh and finds the event its first
// life made, whose guests were already invited: confirm, and mail nobody again.
func TestCreateFindingAnEarlierWriteSendsNoMail(t *testing.T) {
	h := caldavCreateFixture(t, false)
	h.withGuests("ada@example.test")
	h.submitCreate(t, h.command)
	prepared := h.store.op("create-op").Frozen.Prepared
	prepared.Revision = "earlier-life"
	h.created.resources[prepared.ProviderID] = prepared
	h.drain(t, 3)
	got := h.store.op("create-op").Receipt
	if got.Calendar != "confirmed" || got.Delivery != "not_needed" || got.Code != CreateCodeInvitationEarlier || h.mail.calls != 0 || h.created.creates != 0 {
		t.Fatalf("%+v, mail %d, creates %d", got, h.mail.calls, h.created.creates)
	}
}

// The same life's first write meeting a 412 is the same story.
func TestCreateFirstWriteRefusedAsExistingSendsNoMail(t *testing.T) {
	h := caldavCreateFixture(t, false)
	h.withGuests("ada@example.test")
	h.submitCreate(t, h.command)
	h.created.existsOnWrite = true
	h.drain(t, 3)
	got := h.store.op("create-op").Receipt
	if got.Calendar != "confirmed" || got.Delivery != "not_needed" || got.Code != CreateCodeInvitationEarlier || h.mail.calls != 0 {
		t.Fatalf("%+v, mail %d", got, h.mail.calls)
	}
}

// A re-dispatch meeting a 412 found this life's own lost write: its mail is still owed.
func TestCreateRedispatchRefusedAsExistingStillSendsMail(t *testing.T) {
	h := caldavCreateFixture(t, false)
	h.withGuests("ada@example.test")
	h.submitCreate(t, h.command)
	h.created.refuse = errors.New("reset")
	h.drain(t, 1)
	h.created.refuse = nil
	h.drain(t, createRedispatchAfterReads-1)
	h.created.existsOnWrite = true
	h.drain(t, 1)
	if got := h.store.op("create-op").Receipt; got.Delivery != "confirmed" || h.mail.calls != 1 {
		t.Fatalf("%+v, mail %d", got, h.mail.calls)
	}
}

// A server that normalises DTSTAMP on its stored copy still gets the invitation.
func TestCreateServerRewritingItsCopyStillSendsMail(t *testing.T) {
	h := caldavCreateFixture(t, false)
	h.withGuests("ada@example.test")
	h.created.rewrite = func(data []byte) []byte { return append([]byte("rewritten "), data...) }
	h.submitCreate(t, h.command)
	h.drain(t, 2)
	if got := h.store.op("create-op").Receipt; got.Calendar != "confirmed" || got.Delivery != "confirmed" || h.mail.calls != 1 {
		t.Fatalf("%+v, mail %d", got, h.mail.calls)
	}
}

func TestCreateHeldToATenantsLimits(t *testing.T) {
	h := caldavCreateFixture(t, false)
	h.creator.GuestLimit = limit.Fixed(1)
	h.withGuests("ada@example.test", "bob@example.test")
	if got := h.submitCreate(t, h.command); got.Calendar != "failed" || got.Code != CreateCodeTooManyGuests {
		t.Fatalf("%+v", got)
	}
	// A limit above the Node's own doesn't raise it.
	h = caldavCreateFixture(t, false)
	h.creator.GuestLimit = limit.Fixed(MaxCreateInvitees * 2)
	guests := make([]string, MaxCreateInvitees+1)
	for i := range guests {
		guests[i] = "g" + strconv.Itoa(i) + "@example.test"
	}
	h.withGuests(guests...)
	if got := h.submitCreate(t, h.command); got.Code != CreateCodeTooManyGuests {
		t.Fatalf("%+v", got)
	}
	// The daily cap reaches the journal with the admission.
	h = caldavCreateFixture(t, false)
	h.service.DailyInvitationLimit = limit.Fixed(7)
	h.withGuests("ada@example.test")
	h.service.PrepareInvite = func(Resource) (MailSubmission, error) {
		return MailSubmission{From: "me@example.test", To: []string{"ada@example.test"}, MIME: []byte("x")}, nil
	}
	h.submitCreate(t, h.command)
	if got := h.store.op("create-op").InvitationAllowance; got != 7 {
		t.Fatalf("allowance %d", got)
	}
}

// Mail past the tenant's limit, frozen before the limit fell, fails unsent.
func TestRecipientLimitFailsTheDeliveryUnsent(t *testing.T) {
	h := caldavCreateFixture(t, false)
	h.withGuests("ada@example.test")
	h.submitCreate(t, h.command)
	h.mail.err = &NotDispatchedError{Err: ErrRecipientLimit}
	h.drain(t, 2)
	if got := h.store.op("create-op").Receipt; got.Calendar != "confirmed" || got.Delivery != "failed" || got.Code != "recipient_limit" {
		t.Fatalf("%+v", got)
	}
}

// This operation's own write, read back, still sends its one invitation.
func TestCreateFindingItsOwnWriteStillSendsMail(t *testing.T) {
	h := caldavCreateFixture(t, false)
	h.withGuests("ada@example.test")
	h.created.loseNext = true
	h.submitCreate(t, h.command)
	h.drain(t, 3)
	if got := h.store.op("create-op").Receipt; got.Delivery != "confirmed" || h.mail.calls != 1 {
		t.Fatalf("%+v, mail %d", got, h.mail.calls)
	}
}

func TestCreateRefusesGuestAddressMailCannotCarry(t *testing.T) {
	h := caldavCreateFixture(t, false)
	h.withGuests("zoë@example.test")
	if got := h.submitCreate(t, h.command); got.Calendar != "failed" || got.Code != CreateCodeGuestAddressUnsupported {
		t.Fatalf("%+v", got)
	}
	if h.created.creates != 0 {
		t.Fatal("wrote")
	}
	// A server that schedules for itself is its own judge.
	h = caldavCreateFixture(t, true)
	h.withGuests("zoë@example.test")
	if got := h.submitCreate(t, h.command); got.Calendar != "pending" {
		t.Fatalf("%+v", got)
	}
}

func TestCreateSkipsInvitationForAnEventAlreadyPast(t *testing.T) {
	h := caldavCreateFixture(t, false)
	h.withGuests("ada@example.test")
	h.submitCreate(t, h.command)
	h.worker.Now = func() time.Time { return time.Date(2031, 10, 25, 7, 0, 0, 0, time.UTC) } // before it starts
	h.drain(t, 1)
	if got := h.store.op("create-op").Receipt; got.Delivery != "confirmed" || h.mail.calls != 1 {
		t.Fatalf("%+v, mail %d", got, h.mail.calls)
	}

	h = caldavCreateFixture(t, false)
	h.withGuests("ada@example.test")
	h.submitCreate(t, h.command)
	h.worker.Now = func() time.Time { return time.Date(2031, 10, 26, 0, 0, 0, 0, time.UTC) }
	h.drain(t, 1)
	got := h.store.op("create-op").Receipt
	if got.Calendar != "confirmed" || got.Delivery != "not_needed" || got.Code != CreateCodeInvitationPast || h.mail.calls != 0 {
		t.Fatalf("%+v, mail %d", got, h.mail.calls)
	}

	// A series goes on, so its invitation does too.
	h = caldavCreateFixture(t, false)
	h.withGuests("ada@example.test")
	h.command.Create.Repeat = "weekly"
	h.submitCreate(t, h.command)
	h.worker.Now = func() time.Time { return time.Date(2031, 10, 26, 0, 0, 0, 0, time.UTC) }
	h.drain(t, 1)
	if got := h.store.op("create-op").Receipt; got.Delivery != "confirmed" || h.mail.calls != 1 {
		t.Fatalf("%+v, mail %d", got, h.mail.calls)
	}
}

func TestCreateBasicCalDAVUncertainSubmissionIsNotRetried(t *testing.T) {
	h := caldavCreateFixture(t, false)
	h.withGuests("ada@example.test")
	h.submitCreate(t, h.command)
	h.mail.err = errors.New("connection lost after DATA")
	h.drain(t, 4)
	got := h.store.op("create-op").Receipt
	if got.Calendar != "confirmed" || got.Delivery != "uncertain" || h.mail.calls != 1 {
		t.Fatalf("%+v, mail %d", got, h.mail.calls)
	}
}

func TestCreateFailedWriteSendsNoInvitation(t *testing.T) {
	h := caldavCreateFixture(t, false)
	h.withGuests("ada@example.test")
	h.submitCreate(t, h.command)
	h.created.refuse = ErrConflict
	h.drain(t, 3)
	got := h.store.op("create-op").Receipt
	if got.Calendar != "failed" || got.Delivery != "not_needed" || h.mail.calls != 0 {
		t.Fatalf("%+v, mail %d", got, h.mail.calls)
	}
}

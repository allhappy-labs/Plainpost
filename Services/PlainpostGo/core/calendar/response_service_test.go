package calendar

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestUncertainEmailCannotBeAutomaticallyResent(t *testing.T) {
	for _, state := range []StepState{"in_flight", "confirmed", "uncertain"} {
		if CanDispatch(state) {
			t.Fatalf("unsafe resend from %s", state)
		}
	}
	if !CanDispatch("pending") {
		t.Fatal("new pending send blocked")
	}
}

// journalStore models the durable journal contract enforced by PostgreSQL:
// account-scoped operations, same-intent aliases, receipt CAS with the allowed
// step transitions, write-once frozen payloads, and leased claims that turn
// expired in-flight work into reconciliation work. Providers and SMTP are
// synthetic boundary doubles.
type journalStore struct {
	*memorySyncStore
	mu          sync.Mutex
	source      Event
	ops         map[string]*OperationRecord
	order       []string
	aliases     map[string]string
	leases      map[string]time.Time
	invitations map[InvitationID]Invitation
	byInvite    map[InvitationID]Event
}

func journalKey(a identity.AccountID, id string) string { return a.String() + "/" + id }

func (s *journalStore) EventResource(_ context.Context, a identity.AccountID, id EventID) (Event, Resource, error) {
	if a != s.account || id != s.source.ID {
		return Event{}, Resource{}, ErrNotFound
	}
	return s.source, s.resources["cal"]["provider"], nil
}
func (s *journalStore) ResponseEvent(_ context.Context, a identity.AccountID, _ ConnectionID, v Invitation) (Event, Resource, error) {
	e, ok := s.byInvite[v.ID]
	if a != s.account || !ok {
		return Event{}, Resource{}, ErrNotFound
	}
	return e, s.resources["cal"]["provider"], nil
}
func (s *journalStore) ResponseInvitation(_ context.Context, a identity.AccountID, id InvitationID) (Invitation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.invitations[id]
	if a != s.account || !ok {
		return Invitation{}, ErrNotFound
	}
	return v, nil
}
func (s *journalStore) setInvitation(v Invitation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.invitations[v.ID] = v
}
func (s *journalStore) lookup(a identity.AccountID, id string) (*OperationRecord, [32]byte, bool) {
	key := journalKey(a, id)
	if canonical, ok := s.aliases[key]; ok {
		op := s.ops[journalKey(a, canonical)]
		return op, op.Digest, true
	}
	op, ok := s.ops[key]
	if !ok {
		return nil, [32]byte{}, false
	}
	return op, op.Digest, true
}
func (s *journalStore) Operation(_ context.Context, a identity.AccountID, id string) (OperationRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	op, digest, ok := s.lookup(a, id)
	if !ok {
		return OperationRecord{}, ErrNotFound
	}
	out := *op
	out.Digest = digest
	return out, nil
}
func (s *journalStore) op(id string) OperationRecord {
	o, _ := s.Operation(context.Background(), s.account, id)
	return o
}
func (s *journalStore) BeginOperation(_ context.Context, o OperationRecord) (OperationRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if o.Receipt.Calendar != "pending" || o.Receipt.Delivery != "pending" && o.Receipt.Delivery != "not_needed" {
		return o, ErrInvalid
	}
	if prior, _, ok := s.lookup(o.Account, o.Command.OperationID); ok {
		if s.aliases[journalKey(o.Account, o.Command.OperationID)] == "" && prior.Digest != o.Digest {
			return *prior, ErrConflict
		}
		return *prior, nil
	}
	if o.Frozen != nil {
		for _, key := range s.order {
			prior := s.ops[key]
			if prior.Account == o.Account && sameIntent(prior, o) && prior.Receipt.Calendar != "failed" && prior.Receipt.Delivery != "failed" {
				s.aliases[journalKey(o.Account, o.Command.OperationID)] = prior.Command.OperationID
				return *prior, nil
			}
		}
	}
	stored := o
	s.ops[journalKey(o.Account, o.Command.OperationID)] = &stored
	s.order = append(s.order, journalKey(o.Account, o.Command.OperationID))
	return stored, nil
}
func sameIntent(a *OperationRecord, b OperationRecord) bool {
	x, y := a.Command, b.Command
	x.OperationID, y.OperationID = "", ""
	if x.Create != nil || y.Create != nil {
		return false // Two identical new events are two intents.
	}
	return x.Connection == y.Connection && x.Generation == y.Generation && x.Event == y.Event && x.Invitation == y.Invitation && x.Revision == y.Revision && x.Scope == y.Scope &&
		(x.Response == nil) == (y.Response == nil) && (x.Response == nil || *x.Response == *y.Response) && (x.Edit == nil) == (y.Edit == nil) && (x.Edit == nil || *x.Edit == *y.Edit) &&
		a.Frozen != nil && a.Frozen.InvitationRevision == b.Frozen.InvitationRevision
}
func stepTransition(from, to StepState) bool {
	if from == to {
		return true
	}
	switch from {
	case "pending":
		return to == "in_flight" || to == "failed" || to == "not_needed"
	case "in_flight":
		return to == "confirmed" || to == "failed" || to == "uncertain" || to == "pending"
	case "uncertain":
		return to == "confirmed" || to == "failed"
	}
	return false
}
func (s *journalStore) AdvanceOperation(_ context.Context, a identity.AccountID, id string, old, next Receipt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	op, _, ok := s.lookup(a, id)
	if !ok {
		return ErrStaleGeneration
	}
	if op.Receipt != old {
		return ErrConflict
	}
	createRetry := op.Command.Create != nil && old.Calendar == "uncertain" && next.Calendar == "pending"
	if !createRetry && !stepTransition(old.Calendar, next.Calendar) || !stepTransition(old.Delivery, next.Delivery) || old.Owner != next.Owner {
		return ErrConflict
	}
	op.Receipt = next
	return nil
}
func (s *journalStore) SavePrepared(_ context.Context, a identity.AccountID, id string, r Resource, m MailSubmission) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	op, _, ok := s.lookup(a, id)
	if !ok || op.Frozen == nil {
		return ErrNotFound
	}
	if !bytes.Equal(op.Frozen.Prepared.Data, r.Data) || !bytes.Equal(op.Frozen.Mail.MIME, m.MIME) || op.Frozen.Mail.MessageID != m.MessageID {
		return ErrConflict
	}
	return nil
}
func (s *journalStore) ClaimPending(_ context.Context, worker string, now time.Time) ([]OperationRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if worker == "" {
		return nil, ErrInvalid
	}
	for _, key := range s.order {
		op := s.ops[key]
		if op.Frozen == nil || now.Before(s.leases[key]) {
			continue
		}
		enabled := false
		for _, c := range s.connections {
			enabled = enabled || c.ID == op.Command.Connection && c.Enabled && c.Generation == op.Generation
		}
		if !enabled {
			continue
		}
		if op.Receipt.Calendar == "in_flight" {
			op.Receipt.Calendar, op.Receipt.Code = "uncertain", "reconciliation_required"
		}
		if op.Receipt.Delivery == "in_flight" {
			op.Receipt.Delivery, op.Receipt.Code, op.Receipt.SentCopy = "uncertain", "acceptance_unknown", "unknown"
		}
		work := op.Receipt.Calendar == "pending" || op.Receipt.Calendar == "uncertain" || op.Receipt.Calendar == "confirmed" && op.Receipt.Delivery == "pending"
		if !work {
			continue
		}
		s.leases[key] = now.Add(time.Minute)
		if op.Receipt.Calendar == "uncertain" {
			op.ReconcileAttempts++
		} else {
			op.Attempts++
		}
		return []OperationRecord{*op}, nil
	}
	return nil, nil
}

// expire models a process restart after every lease has elapsed.
func (s *journalStore) expire() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.leases = map[string]time.Time{}
}

type responseProvider struct {
	store      *journalStore
	mu         sync.Mutex
	cols       []Collection
	resources  map[string]Resource
	writes     int
	responds   int
	lost       bool
	failWrite  error
	getErr     error
	beforeSend func()
	revision   int
}

func (p *responseProvider) Collections(context.Context) ([]Collection, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]Collection(nil), p.cols...), nil
}
func (p *responseProvider) Get(_ context.Context, _ Collection, id string) (Resource, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.getErr != nil {
		return Resource{}, p.getErr
	}
	r, ok := p.resources[id]
	if !ok {
		return Resource{}, ErrNotFound
	}
	return r, nil
}
func (p *responseProvider) Put(ctx context.Context, _ Collection, r Resource, expected string) (Resource, error) {
	if p.beforeSend != nil {
		p.beforeSend()
	}
	// Real adapters run the fence after blocking discovery, immediately before I/O.
	if e := CheckDispatchFence(ctx); e != nil {
		return Resource{}, e
	}
	claimed := false
	for _, key := range p.store.order {
		op := p.store.op(strings.SplitN(key, "/", 2)[1])
		claimed = claimed || op.Frozen != nil && op.Frozen.Prepared.ProviderID == r.ProviderID && op.Receipt.Calendar == "in_flight"
	}
	if !claimed {
		panic("provider write without durable in-flight claim")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.writes++
	if p.failWrite != nil {
		return Resource{}, p.failWrite
	}
	current, exists := p.resources[r.ProviderID]
	if expected == "" && exists || expected != "" && (!exists || current.Revision != expected) {
		return Resource{}, ErrConflict
	}
	p.revision++
	r.Revision = "written-" + string(rune('0'+p.revision))
	p.resources[r.ProviderID] = r
	if p.lost {
		return Resource{}, errors.New("connection closed after acceptance")
	}
	return r, nil
}
func (p *responseProvider) Respond(context.Context, Collection, Resource, string, Participation) (Resource, error) {
	panic("coordinator must use the frozen prepared response")
}
func (p *responseProvider) Fetch(context.Context, Collection, string) (Batch, error) {
	return Batch{}, ErrInvalid
}

type ownedResponseProvider struct{ *responseProvider }

func (p ownedResponseProvider) RespondPrepared(ctx context.Context, col Collection, source, prepared Resource, _ string, _ Participation) (Resource, error) {
	p.mu.Lock()
	p.responds++
	p.mu.Unlock()
	return p.Put(ctx, col, prepared, source.Revision)
}

type responseMail struct {
	store      *journalStore
	calls      int
	messages   []MailSubmission
	outcome    provider.OperationOutcome
	err        error
	beforeSend func()
}

func (m *responseMail) Submit(ctx context.Context, a identity.AccountID, box identity.LogicalMailboxID, v MailSubmission) (provider.OperationOutcome, error) {
	if m.beforeSend != nil {
		m.beforeSend()
	}
	if e := CheckDispatchFence(ctx); e != nil {
		return provider.OperationOutcome{}, e
	}
	op := m.store.op(v.ID)
	if a != m.store.account || box != m.store.connections[0].SendingMailbox || op.Receipt.Calendar != "confirmed" || op.Receipt.Delivery != "in_flight" || !bytes.Equal(op.Frozen.Mail.MIME, v.MIME) {
		panic("mail dispatched without durable authority")
	}
	m.calls++
	m.messages = append(m.messages, v)
	return m.outcome, m.err
}

type responseHarness struct {
	service  *ResponseService
	worker   *Worker
	store    *journalStore
	provider *responseProvider
	mail     *responseMail
	command  Command
	mailbox  identity.LogicalMailboxID
}

func responseFixture(t *testing.T) *responseHarness {
	t.Helper()
	base, _ := syncFixture()
	box, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{1}, 32))
	base.connections[0] = Connection{Account: base.account, ID: "conn", Generation: 1, Enabled: true, Kind: "caldav", Delivery: "email", AttendeeAddress: "me@example.test", SendingMailbox: box}
	base.collections[0] = Collection{ID: "cal", Connection: "conn", ProviderID: "/cal/", Writable: true}
	source := Resource{Account: base.account, Connection: "conn", Calendar: "cal", Kind: "caldav", ProviderID: "/cal/event.ics", Revision: "v1", Data: []byte("original")}
	base.resources["cal"] = map[string]Resource{"provider": source}
	s := &journalStore{memorySyncStore: base, ops: map[string]*OperationRecord{}, aliases: map[string]string{}, leases: map[string]time.Time{}, invitations: map[InvitationID]Invitation{}, byInvite: map[InvitationID]Event{}}
	s.source = Event{ID: "event", Key: EventKey{Account: base.account, Connection: "conn", Calendar: "cal", ProviderID: source.ProviderID, UID: "uid", Organizer: "host@example.test"}, Revision: "v1", CanRespond: true}
	s.setInvitation(Invitation{ID: "invite", Event: "invite-event", UID: "uid", Organizer: "host@example.test", AttendeeAddress: "me@example.test", Method: "REQUEST", Revision: "invite-v1", State: "actionable", Payload: []byte("invitation payload")})
	p := &responseProvider{store: s, cols: []Collection{base.collections[0]}, resources: map[string]Resource{source.ProviderID: source}}
	status := Participation("accepted")
	q := Command{OperationID: "op", Connection: "conn", Generation: 1, Event: "event", Invitation: "invite", Revision: "v1", Scope: "occurrence", Response: &status}
	v := &ResponseService{Store: s, ProviderFactory: func(context.Context, Connection) (Provider, error) { return p, nil },
		Authority: func(context.Context, identity.AccountID, uint64, Connection, bool) error { return nil },
		PrepareReply: func(r Resource, i Invitation, status Participation) (Resource, MailSubmission, error) {
			r.Data = append(append([]byte(nil), r.Data...), []byte(" PARTSTAT="+string(status))...)
			return r, MailSubmission{From: i.AttendeeAddress, To: []string{i.Organizer}, MIME: []byte("Content-Type: text/calendar; method=REPLY\r\n\r\nMETHOD:REPLY " + string(status))}, nil
		},
		InspectResponse: func(Resource, Invitation) error { return nil }}
	m := &responseMail{store: s, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeAccepted, SentCopy: provider.SentCopyMissing}}
	w := &Worker{Service: v, Mail: m, Reconcile: func(r Resource, o OperationRecord) bool { return bytes.Equal(r.Data, o.Frozen.Prepared.Data) }}
	return &responseHarness{service: v, worker: w, store: s, provider: p, mail: m, command: q, mailbox: box}
}

func responseContext() context.Context { return WithTrustEpoch(context.Background(), 1) }

func (h *responseHarness) submit(t *testing.T, q Command) Receipt {
	t.Helper()
	r, err := h.service.SubmitResponse(responseContext(), h.store.account, q)
	if err != nil {
		t.Fatal("admission", err)
	}
	return r
}

// drain runs a fresh worker lifetime after every lease expired, like a restart.
func (h *responseHarness) drain(t *testing.T, times int) {
	t.Helper()
	for i := 0; i < times; i++ {
		h.store.expire()
		restarted := *h.worker
		restarted.Checkpoint = nil
		_ = restarted.RunOnce(context.Background())
	}
}

func TestResponseFreezesBeforeEffectsAndRepeatedClicks(t *testing.T) {
	h := responseFixture(t)
	first := h.submit(t, h.command)
	frozen := h.store.op("op").Frozen
	if first.Calendar != "pending" || first.Delivery != "pending" || first.Owner != "email" || h.provider.writes != 0 || h.mail.calls != 0 {
		t.Fatal("admission performed effects", first, h.provider.writes, h.mail.calls)
	}
	if frozen == nil || !bytes.HasPrefix(frozen.Mail.MIME, []byte("Message-ID: "+frozen.Mail.MessageID+"\r\n")) || frozen.Mail.ID != "op" || frozen.Mail.From != "me@example.test" || len(frozen.Mail.To) != 1 || frozen.Mail.To[0] != "host@example.test" || frozen.Target.ID != "cal" || frozen.Source.Revision != "v1" || !bytes.HasSuffix(frozen.Prepared.Data, []byte("PARTSTAT=accepted")) {
		t.Fatalf("frozen outputs incomplete: %+v", frozen)
	}
	for i := 0; i < 3; i++ {
		if r := h.submit(t, h.command); r != first {
			t.Fatal("replay changed receipt", r)
		}
	}
	click := h.command
	click.OperationID = "second-click"
	if r := h.submit(t, click); r != first || len(h.store.ops) != 1 {
		t.Fatal("same intent under a new click became a second operation", r, len(h.store.ops))
	}
	h.drain(t, 1)
	got := h.store.op("op")
	if got.Receipt.Calendar != "confirmed" || got.Receipt.Delivery != "confirmed" || got.Receipt.SentCopy != "missing" || got.Receipt.Code != "submission_accepted" || h.provider.writes != 1 || h.mail.calls != 1 {
		t.Fatal(got.Receipt, h.provider.writes, h.mail.calls)
	}
	h.drain(t, 3)
	if h.provider.writes != 1 || h.mail.calls != 1 {
		t.Fatal("terminal phases replayed", h.provider.writes, h.mail.calls)
	}
	if polled := h.store.op("second-click"); polled.Receipt != got.Receipt {
		t.Fatal("aliased click does not poll durable truth", polled.Receipt)
	}
	changed := h.command
	declined := Participation("declined")
	changed.Response = &declined
	if _, err := h.service.SubmitResponse(responseContext(), h.store.account, changed); !errors.Is(err, ErrConflict) {
		t.Fatal("changed body reused an operation ID", err)
	}
}

func TestResponseChangedResponseIsNewIntent(t *testing.T) {
	h := responseFixture(t)
	accepted := h.submit(t, h.command)
	declined := Participation("declined")
	change := h.command
	change.OperationID, change.Response = "decline", &declined
	if r := h.submit(t, change); r.OperationID != "decline" || len(h.store.ops) != 2 || r == accepted {
		t.Fatal("changed response must be a new intent", r, len(h.store.ops))
	}
	h.drain(t, 2)
	if a, d := h.store.op("op").Receipt, h.store.op("decline").Receipt; a.Calendar != "confirmed" || d.Calendar != "failed" || d.Code != "conflict" || d.Delivery != "not_needed" || h.provider.writes != 1 || h.mail.calls != 1 {
		t.Fatal("stale second intent must fail its revision precondition without mail", a, d, h.provider.writes, h.mail.calls)
	}
	retry := change
	retry.OperationID = "decline-retry"
	if _, err := h.service.SubmitResponse(responseContext(), h.store.account, retry); !errors.Is(err, ErrConflict) {
		t.Fatal("stale revision retry admitted", err)
	}
}

func TestResponseRejectsStaleForeignAndUnverifiedIntent(t *testing.T) {
	other, _ := identity.ParseAccountID("20000000-0000-0000-0000-000000000002")
	for _, mode := range []string{"revision", "foreign-account", "cancelled", "superseded", "unresolved", "attendee", "generation", "trust", "mailbox", "organizer", "unseen-google", "no-epoch", "provider-identity"} {
		t.Run(mode, func(t *testing.T) {
			h := responseFixture(t)
			a, ctx := h.store.account, responseContext()
			q := h.command
			v := h.store.invitations["invite"]
			switch mode {
			case "revision":
				q.Revision = "old"
			case "foreign-account":
				a = other
			case "cancelled", "superseded", "unresolved":
				v.State = mode
			case "attendee":
				v.AttendeeAddress = "other@example.test"
			case "generation":
				h.store.connections[0].Generation++
			case "trust":
				h.service.Authority = func(context.Context, identity.AccountID, uint64, Connection, bool) error { return ErrTrustChanged }
			case "mailbox":
				h.service.Authority = func(_ context.Context, _ identity.AccountID, _ uint64, _ Connection, mail bool) error {
					if mail {
						return ErrRemapRequired
					}
					return nil
				}
			case "organizer":
				v.Organizer = "intruder@example.test"
			case "unseen-google":
				h.store.connections[0].Kind = "google"
				q.Event, q.Revision = "unseen", v.Revision
			case "no-epoch":
				ctx = context.Background()
			case "provider-identity":
				replaced := h.provider.resources["/cal/event.ics"]
				replaced.Revision = "replaced"
				h.provider.resources["/cal/event.ics"] = replaced
			}
			h.store.setInvitation(v)
			_, err := h.service.SubmitResponse(ctx, a, q)
			if err == nil || h.provider.writes != 0 || h.mail.calls != 0 || len(h.store.ops) != 0 {
				t.Fatal("unsafe admission", err, h.store.ops)
			}
			if mode == "mailbox" && !errors.Is(err, ErrRemapRequired) {
				t.Fatal("removed mailbox must require remapping", err)
			}
		})
	}
}

func TestResponseCrossAccountCannotReadOrReplayOperation(t *testing.T) {
	h := responseFixture(t)
	h.submit(t, h.command)
	other, _ := identity.ParseAccountID("20000000-0000-0000-0000-000000000002")
	if _, err := h.store.Operation(context.Background(), other, "op"); !errors.Is(err, ErrNotFound) {
		t.Fatal("operation visible across accounts", err)
	}
	if _, err := h.service.SubmitResponse(responseContext(), other, h.command); err == nil {
		t.Fatal("foreign account replayed another account's command")
	}
}

func TestResponseProviderOwnersNeverSubmitMail(t *testing.T) {
	for _, owner := range []DeliveryOwner{"google", "caldav_server"} {
		t.Run(string(owner), func(t *testing.T) {
			h := responseFixture(t)
			h.store.connections[0].Delivery = owner
			if owner == "google" {
				h.store.connections[0].Kind = "google"
			} else {
				h.store.collections[0].Scheduling = true
				h.provider.cols[0].Scheduling = true
			}
			owned := ownedResponseProvider{h.provider}
			h.service.ProviderFactory = func(context.Context, Connection) (Provider, error) { return owned, nil }
			var mailAuthority bool
			h.service.Authority = func(_ context.Context, _ identity.AccountID, _ uint64, _ Connection, mail bool) error {
				mailAuthority = mailAuthority || mail
				return nil
			}
			r := h.submit(t, h.command)
			h.drain(t, 3)
			got := h.store.op("op")
			if r.Delivery != "not_needed" || h.mail.calls != 0 || mailAuthority || h.provider.writes != 1 || h.provider.responds != 1 || got.Receipt.Owner != owner || got.Receipt.Calendar != "confirmed" || got.Receipt.Delivery != "not_needed" || len(got.Frozen.Mail.MIME) != 0 {
				t.Fatal(got.Receipt, h.mail.calls, h.provider.writes, h.provider.responds, mailAuthority)
			}
		})
	}
}

func TestResponseUnseenDeclineStoresHiddenCopyOnce(t *testing.T) {
	h := responseFixture(t)
	declined := Participation("declined")
	q := h.command
	q.Event, q.Revision, q.Response = "invite-event", "invite-v1", &declined
	r := h.submit(t, q)
	f := h.store.op("op").Frozen
	if r.Calendar != "pending" || !f.Hidden || f.Source.Revision != "" || !strings.HasPrefix(f.Prepared.ProviderID, "/cal/") || f.Prepared.ProviderID == "/cal/event.ics" || !bytes.HasPrefix(f.Prepared.Data, []byte("invitation payload")) {
		t.Fatalf("unseen decline not frozen as hidden create-if-absent copy: %+v", f)
	}
	h.drain(t, 3)
	got := h.store.op("op").Receipt
	if got.Calendar != "confirmed" || got.Delivery != "confirmed" || h.provider.writes != 1 || h.mail.calls != 1 {
		t.Fatal(got, h.provider.writes, h.mail.calls)
	}
	// A later response to the same unseen invitation updates that copy by ETag.
	accepted := Participation("accepted")
	again := q
	again.OperationID, again.Response = "accept-later", &accepted
	h.submit(t, again)
	if f := h.store.op("accept-later").Frozen; f.Hidden || f.Source.Revision != got.Revision || f.Prepared.ProviderID != h.store.op("op").Frozen.Prepared.ProviderID {
		t.Fatalf("existing attendee copy not conditionally updated: %+v", f)
	}
}

// An actionable invitation is not organizer-authenticated. A spoofed REQUEST
// with the same organizer and UID must never replace the content of an existing
// attendee copy; a response only changes this attendee's participation.
func TestResponseUntrustedPayloadNeverReplacesExistingCopyContent(t *testing.T) {
	h := responseFixture(t)
	declined := Participation("declined")
	q := h.command
	q.Event, q.Revision, q.Response = "invite-event", "invite-v1", &declined
	h.submit(t, q)
	h.drain(t, 3)
	copyID := h.store.op("op").Frozen.Prepared.ProviderID
	existing := h.provider.resources[copyID]
	if h.store.op("op").Receipt.Calendar != "confirmed" || !h.store.op("op").Frozen.Hidden {
		t.Fatal("hidden declined copy not written", h.store.op("op").Receipt)
	}
	spoofed := h.store.invitations["invite"]
	spoofed.ID, spoofed.Revision, spoofed.Payload = "spoofed", "spoofed-v1", []byte("SPOOFED organizer content: new location and agenda")
	h.store.setInvitation(spoofed)
	accepted := Participation("accepted")
	again := Command{OperationID: "spoof-accept", Connection: "conn", Generation: 1, Event: "invite-event", Invitation: "spoofed", Revision: "spoofed-v1", Scope: "occurrence", Response: &accepted}
	h.submit(t, again)
	f := h.store.op("spoof-accept").Frozen
	if f.Source.Revision != existing.Revision || !bytes.Equal(f.Source.Data, existing.Data) || !bytes.HasPrefix(f.Prepared.Data, existing.Data) || bytes.Contains(f.Prepared.Data, []byte("SPOOFED")) {
		t.Fatalf("untrusted payload replaced existing copy content: %q", f.Prepared.Data)
	}
	h.drain(t, 3)
	if written := h.provider.resources[copyID]; bytes.Contains(written.Data, []byte("SPOOFED")) {
		t.Fatalf("spoofed content written to the calendar: %q", written.Data)
	}
}

func TestResponseThreadInvitationResolvesStoredEventWithoutDuplicate(t *testing.T) {
	h := responseFixture(t)
	h.store.byInvite["invite"] = h.store.source
	q := h.command
	q.Event, q.Revision = "invite-event", "invite-v1"
	h.submit(t, q)
	if f := h.store.op("op").Frozen; f.Hidden || f.Prepared.ProviderID != "/cal/event.ics" || f.Source.Revision != "v1" {
		t.Fatalf("thread response imported a duplicate instead of updating the stored event: %+v", f)
	}
}

func TestResponseOriginalRecurrenceIdentityMatchesInvitation(t *testing.T) {
	h := responseFixture(t)
	h.store.source.Key.RecurrenceID = "20260915T110000"
	h.store.source.Start.Timezone = "Europe/Zurich"
	v := h.store.invitations["invite"]
	v.RecurrenceID = "2026-09-15T09:00:00Z"
	h.store.setInvitation(v)
	prepare := h.service.PrepareReply
	h.service.PrepareReply = func(r Resource, i Invitation, p Participation) (Resource, MailSubmission, error) {
		if i.RecurrenceID != "20260915T110000" {
			t.Fatal("original recurrence identity replaced", i.RecurrenceID)
		}
		return prepare(r, i, p)
	}
	h.submit(t, h.command)
}

func TestResponseOrganizerUpdateUsesDurableDelivery(t *testing.T) {
	for _, mode := range []string{"authorized", "no-mailbox", "not-organizer", "remap"} {
		t.Run(mode, func(t *testing.T) {
			h := responseFixture(t)
			h.store.connections[0].AttendeeAddress = "host@example.test"
			switch mode {
			case "no-mailbox":
				h.store.connections[0].SendingMailbox = identity.LogicalMailboxID{}
			case "not-organizer":
				h.store.source.Key.Organizer = "someone@example.test"
			case "remap":
				h.service.Authority = func(_ context.Context, _ identity.AccountID, _ uint64, _ Connection, mail bool) error {
					if mail {
						return ErrRemapRequired
					}
					return nil
				}
			}
			h.service.PrepareUpdate = func(old, next Resource) (MailSubmission, error) {
				if !bytes.Equal(old.Data, []byte("original")) || !bytes.Equal(next.Data, []byte("Changed")) {
					t.Fatal("update must be prepared from the re-read resource and exact write")
				}
				return MailSubmission{From: "host@example.test", To: []string{"guest@example.test"}, MIME: []byte("Content-Type: text/calendar; method=REQUEST\r\n\r\nMETHOD:REQUEST SEQUENCE:5")}, nil
			}
			edit := &EditService{Durable: h.service, Store: h.store, ProviderFactory: h.service.ProviderFactory,
				PrepareEdit: func(r Resource, _ string, _ Scope, e Edit) (Resource, error) { r.Data = []byte(e.Title); return r, nil },
				InspectEdit: func(_ Connection, _ Collection, r Resource, _ string, _ Scope) (Event, int, error) {
					e := h.store.source
					e.CanEditOccurrence, e.Revision = true, r.Revision
					return e, 1, nil
				},
				Refresh: func(context.Context, Connection, Collection, Resource, Event) error { return nil }}
			q := Command{OperationID: "update", Connection: "conn", Generation: 1, Event: "event", Revision: "v1", Scope: "occurrence", Edit: &Edit{Title: "Changed"}}
			r, err := edit.SubmitEdit(responseContext(), h.store.account, q)
			if mode != "authorized" {
				if err == nil || len(h.store.ops) != 0 || h.provider.writes != 0 {
					t.Fatal("organizer update admitted without an authorized mapped organizer mailbox", err, r)
				}
				return
			}
			if err != nil || r.Calendar != "pending" || r.Delivery != "pending" || h.provider.writes != 0 || h.mail.calls != 0 {
				t.Fatal("admission performed effects", r, err)
			}
			if replay, err := edit.SubmitEdit(responseContext(), h.store.account, q); err != nil || replay != r {
				t.Fatal("organizer update replay", replay, err)
			}
			h.drain(t, 3)
			got := h.store.op("update")
			if h.provider.writes != 1 || h.mail.calls != 1 || got.Receipt.Calendar != "confirmed" || got.Receipt.Delivery != "confirmed" || h.mail.messages[0].To[0] != "guest@example.test" || !bytes.Contains(h.mail.messages[0].MIME, []byte("METHOD:REQUEST")) {
				t.Fatal(got.Receipt, h.provider.writes, h.mail.calls)
			}
		})
	}
}

// A Google event the provider lets its attendee answer (Google's `self`, `canRespond`) answers without its invitation
// email: Google owns the reply. Any other provider, an event Google doesn't let them answer, or a stale revision still
// needs the invitation.
func TestResponseGoogleAttendeeAnswersWithoutInvitation(t *testing.T) {
	setup := func(t *testing.T) (*responseHarness, Command) {
		h := responseFixture(t)
		h.store.connections[0].Kind, h.store.connections[0].Delivery = "google", "google"
		h.store.source.AttendeeAddress = "me@example.test"
		owned := ownedResponseProvider{h.provider}
		h.service.ProviderFactory = func(context.Context, Connection) (Provider, error) { return owned, nil }
		h.service.PrepareReply = func(r Resource, _ Invitation, status Participation) (Resource, MailSubmission, error) {
			r.Data = append(append([]byte(nil), r.Data...), []byte(" PARTSTAT="+string(status))...)
			return r, MailSubmission{}, nil
		}
		h.service.InspectResponse = func(_ Resource, v Invitation) error {
			if v.UID != "uid" || v.Organizer != "host@example.test" || v.AttendeeAddress != "me@example.test" {
				t.Fatalf("inspected against %+v", v)
			}
			return nil
		}
		q := h.command
		q.Invitation = ""
		return h, q
	}
	t.Run("answers", func(t *testing.T) {
		h, q := setup(t)
		r := h.submit(t, q)
		h.drain(t, 3)
		got := h.store.op("op")
		if r.Owner != "google" || r.Delivery != "not_needed" || h.mail.calls != 0 || h.provider.writes != 1 || got.Receipt.Calendar != "confirmed" || len(got.Frozen.Mail.MIME) != 0 {
			t.Fatal(r, got.Receipt, h.mail.calls, h.provider.writes)
		}
	})
	for _, mode := range []string{"caldav", "cannot-respond", "revision", "cancelled", "own-event", "target"} {
		t.Run(mode, func(t *testing.T) {
			h, q := setup(t)
			switch mode {
			case "caldav":
				h.store.connections[0].Kind, h.store.connections[0].Delivery = "caldav", "email"
			case "cannot-respond":
				h.store.source.CanRespond = false
			case "revision":
				q.Revision = "v0"
			case "cancelled":
				h.store.source.Cancelled = true
			case "own-event":
				h.store.source.AttendeeAddress = "host@example.test"
			case "target":
				target := CalendarID("cal")
				q.TargetCalendar = &target
			}
			if _, err := h.service.SubmitResponse(responseContext(), h.store.account, q); err == nil {
				t.Fatal("admitted", mode)
			}
			if h.provider.writes != 0 || h.mail.calls != 0 {
				t.Fatal("effects", mode)
			}
		})
	}
}

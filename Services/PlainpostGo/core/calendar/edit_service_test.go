package calendar

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// This provider boundary models a real conditional write: a 412 rejects the
// mutation, while a lost acknowledgement can occur after the resource changed.
type editProvider struct {
	Provider
	current                   Resource
	writes                    int
	conflict, lost, forbidden bool
	beforePut                 func()
	store                     *editStore
}

func (p *editProvider) Collections(context.Context) ([]Collection, error) {
	return []Collection{p.store.collections[0]}, nil
}
func (p *editProvider) Get(context.Context, Collection, string) (Resource, error) {
	return p.current, nil
}
func (p *editProvider) Put(ctx context.Context, _ Collection, r Resource, expected string) (Resource, error) {
	if p.store.op.Receipt.Calendar != "in_flight" {
		panic("write before journal claim")
	}
	if p.beforePut != nil {
		p.beforePut()
	}
	p.writes++
	if p.conflict || expected != p.current.Revision {
		return Resource{}, ErrConflict
	}
	p.current = r
	p.current.Revision = "v2"
	if p.lost {
		return Resource{}, errors.New("connection closed after acceptance")
	}
	return p.current, nil
}

type editStore struct {
	*memorySyncStore
	opMu   sync.Mutex
	op     OperationRecord
	source Event
}

func (s *editStore) EventResource(ctx context.Context, a identity.AccountID, id EventID) (Event, Resource, error) {
	if a != s.account || id != s.source.ID {
		return Event{}, Resource{}, ErrNotFound
	}
	return s.source, s.resources["cal"]["provider"], nil
}
func (s *editStore) Operation(_ context.Context, a identity.AccountID, id string) (OperationRecord, error) {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if s.op.Command.OperationID != id || a != s.account {
		return OperationRecord{}, ErrNotFound
	}
	return s.op, nil
}
func (s *editStore) BeginOperation(_ context.Context, o OperationRecord) (OperationRecord, error) {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if s.op.Command.OperationID != "" {
		if s.op.Digest != o.Digest {
			return s.op, ErrConflict
		}
		return s.op, nil
	}
	s.op = o
	return o, nil
}
func (s *editStore) AdvanceOperation(_ context.Context, _ identity.AccountID, _ string, old, next Receipt) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if !s.connections[0].Enabled {
		return ErrStaleGeneration
	}
	if s.op.Receipt != old {
		return ErrConflict
	}
	s.op.Receipt = next
	return nil
}
func editFixture() (*EditService, *editStore, *editProvider, Command) {
	base, _ := syncFixture()
	base.connections[0].Delivery = "google"
	base.collections[0].Writable = true
	r := syncResource(base, "provider")
	r.Data = []byte("Original")
	base.resources["cal"] = map[string]Resource{"provider": r}
	e := Event{ID: "opaque", Key: EventKey{Account: base.account, Connection: "conn", Calendar: "cal", ProviderID: "provider", UID: "uid"}, Revision: "v1", Title: "Original", Start: CalendarTime{"date", "2026-09-14", "UTC"}, End: CalendarTime{"date", "2026-09-15", "UTC"}, CanEditOccurrence: true, CanEditSeries: true}
	s := &editStore{memorySyncStore: base, source: e}
	p := &editProvider{current: r, store: s}
	service := &EditService{Authority: func(context.Context, identity.AccountID, uint64, Connection, bool) error { return nil }, Store: s, ProviderFactory: func(context.Context, Connection) (Provider, error) { return p, nil }, PrepareEdit: func(r Resource, _ string, _ Scope, e Edit) (Resource, error) { r.Data = []byte(e.Title); return r, nil }, InspectEdit: func(_ Connection, _ Collection, r Resource, _ string, _ Scope) (Event, int, error) {
		v := e
		v.Title = string(r.Data)
		v.Revision = r.Revision
		v.CanEditOccurrence = !p.forbidden
		return v, 0, nil
	}, Refresh: func(_ context.Context, _ Connection, _ Collection, r Resource, _ Event) error {
		s.source.Title = string(r.Data)
		s.source.Revision = r.Revision
		return nil
	}}
	q := Command{OperationID: "op", Connection: "conn", Generation: 1, Event: "opaque", Revision: "v1", Scope: "occurrence", Edit: &Edit{Title: "Changed"}}
	return service, s, p, q
}
func TestEditRevisionConflictPreservesSource(t *testing.T) {
	v, s, p, q := editFixture()
	p.conflict = true
	receipt, err := v.SubmitEdit(responseContext(), s.account, q)
	if !errors.Is(err, ErrConflict) || s.source.Title != "Original" || receipt.Calendar == "confirmed" || p.writes != 1 {
		t.Fatalf("412 must preserve source and reject receipt: %+v %v source=%s writes=%d", receipt, err, s.source.Title, p.writes)
	}
}
func TestEditLostAcknowledgementReconcilesWithoutDuplicate(t *testing.T) {
	v, s, p, q := editFixture()
	p.lost = true
	r, err := v.SubmitEdit(responseContext(), s.account, q)
	if err != nil || r.Calendar != "confirmed" || s.source.Title != "Changed" {
		t.Fatal(r, err, s.source)
	}
	r, err = v.SubmitEdit(responseContext(), s.account, q)
	if err != nil || r.Calendar != "confirmed" || p.writes != 1 {
		t.Fatal("replayed write", r, err, p.writes)
	}
}
func TestEditCurrentPermissionAndGeneration(t *testing.T) {
	for _, mode := range []string{"attendee", "disconnect", "revision"} {
		t.Run(mode, func(t *testing.T) {
			v, s, p, q := editFixture()
			switch mode {
			case "attendee":
				p.forbidden = true
			case "disconnect":
				s.connections[0].Enabled = false
			case "revision":
				p.current.Revision = "v3"
			}
			r, err := v.SubmitEdit(responseContext(), s.account, q)
			if err == nil || r.Calendar == "confirmed" || p.writes != 0 {
				t.Fatal(r, err, p.writes)
			}
		})
	}
}
func TestEditNeedsEmail(t *testing.T) {
	for _, tc := range []struct {
		owner DeliveryOwner
		n     int
		want  bool
	}{{"email", 1, true}, {"email", 0, false}, {"google", 3, false}, {"caldav_server", 3, false}} {
		if EditNeedsEmail(tc.owner, tc.n) != tc.want {
			t.Fatal(tc)
		}
	}
}
func TestEditBasicCalDAVWithAttendeesDisabled(t *testing.T) {
	v, s, p, q := editFixture()
	s.connections[0].Kind = "caldav"
	s.connections[0].Delivery = "email"
	inspect := v.InspectEdit
	v.InspectEdit = func(c Connection, col Collection, r Resource, rid string, scope Scope) (Event, int, error) {
		e, _, err := inspect(c, col, r, rid, scope)
		return e, 1, err
	}
	if _, err := v.SubmitEdit(responseContext(), s.account, q); err == nil || p.writes != 0 {
		t.Fatal("email worker unavailable", err, p.writes)
	}
}

func TestEditTitleOnlyNativeTimeSentinel(t *testing.T) {
	v, s, _, q := editFixture()
	q.Edit.Start = CalendarTime{Kind: "date_time"}
	q.Edit.End = CalendarTime{Kind: "date_time"}
	r, err := v.SubmitEdit(responseContext(), s.account, q)
	if err != nil || r.Calendar != "confirmed" {
		t.Fatal(r, err)
	}
}

func TestEditAllDayReconciliationUsesCalendarDates(t *testing.T) {
	v, s, _, q := editFixture()
	q.Edit.Start = CalendarTime{"date", "2026-09-14", "Pacific/Auckland"}
	q.Edit.End = CalendarTime{"date", "2026-09-15", "Pacific/Auckland"}
	r, err := v.SubmitEdit(responseContext(), s.account, q)
	if err != nil || r.Calendar != "confirmed" {
		t.Fatal("provider DATE has no timezone", r, err)
	}
}
func TestEditCurrentIdentityCannotBeReplaced(t *testing.T) {
	v, s, p, q := editFixture()
	inspect := v.InspectEdit
	v.InspectEdit = func(c Connection, col Collection, r Resource, rid string, scope Scope) (Event, int, error) {
		e, n, err := inspect(c, col, r, rid, scope)
		e.Key.UID = "replacement"
		return e, n, err
	}
	if _, err := v.SubmitEdit(responseContext(), s.account, q); err == nil || p.writes != 0 {
		t.Fatal("identity replacement edited", err, p.writes)
	}
}

func TestEditConcurrentReplayReconcilesOneWrite(t *testing.T) {
	v, s, p, q := editFixture()
	entered := make(chan struct{})
	release := make(chan struct{})
	p.beforePut = func() { close(entered); <-release }
	done := make(chan error, 1)
	go func() { _, err := v.SubmitEdit(responseContext(), s.account, q); done <- err }()
	<-entered
	second, err := v.SubmitEdit(responseContext(), s.account, q)
	if err != nil || second.Calendar != "uncertain" {
		t.Fatal(second, err)
	}
	close(release)
	if err = <-done; err != nil {
		t.Fatal("concurrent reconciliation masqueraded as source conflict", err)
	}
	third, err := v.SubmitEdit(responseContext(), s.account, q)
	if err != nil || third.Calendar != "confirmed" || p.writes != 1 {
		t.Fatal(third, err, p.writes)
	}
}
func TestEditLostAcknowledgementNeverConfirmsReplacedIdentity(t *testing.T) {
	v, s, p, q := editFixture()
	p.lost = true
	inspect := v.InspectEdit
	v.InspectEdit = func(c Connection, col Collection, r Resource, rid string, scope Scope) (Event, int, error) {
		e, n, err := inspect(c, col, r, rid, scope)
		if r.Revision == "v2" {
			e.Key.UID = "replacement"
		}
		return e, n, err
	}
	r, err := v.SubmitEdit(responseContext(), s.account, q)
	if r.Calendar == "confirmed" {
		t.Fatal("confirmed replacement", r, err)
	}
}

func TestEditConfirmedReplayRetriesFailedRefreshWithoutWriting(t *testing.T) {
	v, s, p, q := editFixture()
	refresh := v.Refresh
	fail := true
	v.Refresh = func(ctx context.Context, c Connection, col Collection, r Resource, e Event) error {
		if fail {
			return errors.New("refresh offline")
		}
		return refresh(ctx, c, col, r, e)
	}
	r, err := v.SubmitEdit(responseContext(), s.account, q)
	if err == nil || r.Calendar != "confirmed" {
		t.Fatal(r, err)
	}
	fail = false
	r, err = v.SubmitEdit(responseContext(), s.account, q)
	if err != nil || s.source.Title != "Changed" || p.writes != 1 {
		t.Fatal("confirmed replay skipped refresh", r, err, s.source, p.writes)
	}
}

func TestEditFoldReconciliationAcceptsUnambiguousUTCEncoding(t *testing.T) {
	// The second occurrence, the one with no local form.
	v := Edit{Title: "Fold", Start: CalendarTime{"date_time", "2026-10-25T02:30:00+01:00", "Europe/Zurich"}, End: CalendarTime{"date_time", "2026-10-25T02:45:00+01:00", "Europe/Zurich"}}
	e := Event{Title: "Fold", Start: CalendarTime{"date_time", "2026-10-25T01:30:00Z", "UTC"}, End: CalendarTime{"date_time", "2026-10-25T01:45:00Z", "UTC"}}
	if !editMatches(e, v) {
		t.Fatal("UTC disambiguation lost confirmed fold edit")
	}
}

func TestEditLegacyJournalWithoutIdentityDoesNotBecomeNewIntent(t *testing.T) {
	service, store, provider, command := editFixture()
	original, err := service.SubmitEdit(responseContext(), store.account, command)
	if err != nil {
		t.Fatal(err)
	}
	store.op.ResolvedEvent = nil
	store.source.ID = "mapping-removed"
	receipt, err := service.SubmitEdit(responseContext(), store.account, command)
	if !errors.Is(err, ErrSchedulingUnavailable) || receipt != original || provider.writes != 1 {
		t.Fatal("legacy recovery lost frozen operation or redispatched", receipt, err, provider.writes)
	}
}

// An edit rechecks account trust and the connection generation immediately
// before the synchronous provider write, like responses do.
func TestEditRechecksTrustBeforeProviderWrite(t *testing.T) {
	v, s, p, q := editFixture()
	checks := 0
	v.Authority = func(context.Context, identity.AccountID, uint64, Connection, bool) error {
		checks++
		if checks > 1 {
			return ErrTrustChanged
		}
		return nil
	}
	receipt, err := v.SubmitEdit(responseContext(), s.account, q)
	if !errors.Is(err, ErrTrustChanged) || p.writes != 0 || receipt.Calendar != "failed" || receipt.Code != "trust_changed" {
		t.Fatalf("stale trust edit = %+v, %v, writes=%d", receipt, err, p.writes)
	}
	unsigned, s2, p2, q2 := editFixture()
	if _, err := unsigned.SubmitEdit(context.Background(), s2.account, q2); err == nil || p2.writes != 0 {
		t.Fatalf("edit without a signed trust epoch = %v, writes=%d", err, p2.writes)
	}
}

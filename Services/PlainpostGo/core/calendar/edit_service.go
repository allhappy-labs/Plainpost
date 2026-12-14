package calendar

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type PrepareEdit func(Resource, string, Scope, Edit) (Resource, error)

// EditService never trusts projected permission flags. InspectEdit interprets a
// fresh provider resource; Refresh publishes authoritative state through sync.
// Both are injected to keep provider codecs outside the domain package.
type EditService struct {
	Durable         *ResponseService
	Store           Store
	ProviderFactory ProviderFactory
	PrepareEdit     PrepareEdit
	InspectEdit     func(Connection, Collection, Resource, string, Scope) (Event, int, error)
	Refresh         func(context.Context, Connection, Collection, Resource, Event) error
	// Authority rechecks current account trust for the signed request's epoch.
	// Nil uses the durable response service's authority.
	Authority func(ctx context.Context, account identity.AccountID, trustEpoch uint64, connection Connection, mail bool) error
}

func (s *EditService) authority() func(context.Context, identity.AccountID, uint64, Connection, bool) error {
	if s.Authority != nil {
		return s.Authority
	}
	if s.Durable != nil {
		return s.Durable.Authority
	}
	return nil
}

func EditNeedsEmail(owner DeliveryOwner, attendeeCount int) bool {
	return owner == "email" && attendeeCount > 0
}
func (s *EditService) SubmitEdit(ctx context.Context, a identity.AccountID, q Command) (Receipt, error) {
	if a.IsZero() || ValidateCommand(q) != nil || q.Edit == nil {
		return Receipt{}, ErrInvalid
	}
	if s.Store == nil || s.ProviderFactory == nil || s.PrepareEdit == nil || s.InspectEdit == nil || s.Refresh == nil {
		return Receipt{}, ErrSchedulingUnavailable
	}
	conn, err := s.connection(ctx, a, q)
	if err != nil {
		return Receipt{}, err
	}
	epoch := TrustEpochFromContext(ctx)
	authority := s.authority()
	if authority == nil {
		return Receipt{}, ErrSchedulingUnavailable
	}
	if epoch == 0 {
		return Receipt{}, ErrConflict
	}
	if err = authority(ctx, a, epoch, conn, false); err != nil {
		return Receipt{}, err
	}
	body, _ := json.Marshal(q)
	digest := sha256.Sum256(body)
	prior, lookup := s.Store.Operation(ctx, a, q.OperationID)
	if lookup == nil {
		if prior.Digest != digest || prior.Account != a {
			return Receipt{}, ErrConflict
		}
		if prior.Frozen != nil {
			return prior.Receipt, nil
		}
		if prior.Receipt.Calendar == "failed" {
			return prior.Receipt, ErrConflict
		}
	} else if !errors.Is(lookup, ErrNotFound) {
		return Receipt{}, lookup
	}
	var source Event
	var stored Resource
	if lookup == nil {
		if prior.ResolvedEvent == nil {
			// Old rows without a recoverable migration snapshot must not be
			// mistaken for a new intent or lose the client's frozen command.
			return prior.Receipt, ErrSchedulingUnavailable
		}
		source = *prior.ResolvedEvent
		if source.ID != q.Event || source.Key.Account != a || source.Key.Connection != q.Connection || source.Revision != q.Revision || source.Key.Calendar == "" || source.Key.ProviderID == "" || source.Key.UID == "" {
			return prior.Receipt, ErrSchedulingUnavailable
		}
		stored = Resource{Account: a, Connection: q.Connection, Calendar: source.Key.Calendar, ProviderID: source.Key.ProviderID, Kind: conn.Kind, Revision: q.Revision}
	} else {
		source, stored, err = s.Store.EventResource(ctx, a, q.Event)
		if err != nil {
			return Receipt{}, err
		}
	}
	if source.Key.Account != a || source.Key.Connection != q.Connection || stored.Account != a || stored.Connection != q.Connection || source.Key.ProviderID != stored.ProviderID {
		return Receipt{}, ErrConflict
	}
	provider, err := s.ProviderFactory(ctx, conn)
	if err != nil {
		return Receipt{}, err
	}
	// Capabilities may have changed since the last sync, including collection ACLs.
	cols, err := provider.Collections(ctx)
	if err != nil {
		return Receipt{}, err
	}
	storedCols, err := s.Store.Collections(ctx, a, []CalendarID{stored.Calendar})
	if err != nil || len(storedCols) != 1 {
		return Receipt{}, ErrNotFound
	}
	col := storedCols[0]
	found := false
	for _, current := range cols {
		if current.ProviderID == col.ProviderID {
			col.Writable = current.Writable
			col.Scheduling = current.Scheduling
			found = true
		}
	}
	if !found || !col.Writable {
		return Receipt{}, ErrConflict
	}
	current, err := provider.Get(ctx, col, stored.ProviderID)
	if err != nil {
		return Receipt{}, err
	}
	if current.ProviderID != stored.ProviderID || (!current.Account.IsZero() && current.Account != a) {
		return Receipt{}, ErrConflict
	}
	current.Account = a
	current.Connection = conn.ID
	current.Calendar = col.ID
	current.Kind = conn.Kind
	if lookup == nil && prior.Receipt.Calendar == "confirmed" {
		return prior.Receipt, s.Refresh(ctx, conn, col, current, source)
	}
	owner := conn.Delivery
	if conn.Kind == "google" {
		owner = "google"
	} else if col.Scheduling {
		owner = "caldav_server"
	} else {
		owner = "email"
	}
	receipt := Receipt{OperationID: q.OperationID, Owner: owner, Calendar: "pending", Delivery: "not_needed", Event: q.Event, Revision: q.Revision}
	if lookup == nil {
		receipt = prior.Receipt
	}
	actual, count, err := s.InspectEdit(conn, col, current, source.Key.RecurrenceID, q.Scope)
	if err != nil {
		return receipt, err
	}
	if actual.Key.UID != source.Key.UID || actual.Key.Organizer != source.Key.Organizer || current.Deleted || actual.Cancelled {
		return receipt, ErrConflict
	}
	// An already claimed operation is reconciled only. Never dispatch it again:
	// its original request could still be running at the provider.
	if lookup == nil && (receipt.Calendar == "in_flight" || receipt.Calendar == "uncertain") {
		return s.reconcile(ctx, a, q, conn, col, current, source, actual, receipt)
	}
	if source.Revision != q.Revision || current.Revision != q.Revision {
		_ = s.Refresh(ctx, conn, col, current, source)
		return receipt, ErrConflict
	}
	if !CanEdit(actual, q.Scope) || EditNeedsEmail(owner, count) && s.Durable == nil {
		return receipt, ErrConflict
	}
	prepared, err := s.PrepareEdit(current, source.Key.RecurrenceID, q.Scope, *q.Edit)
	if err != nil {
		return receipt, err
	}
	if prepared.ProviderID != current.ProviderID || prepared.Revision != q.Revision {
		return receipt, ErrConflict
	}
	if EditNeedsEmail(owner, count) {
		return s.Durable.SubmitOrganizerUpdate(ctx, a, q, conn, col, source, current, prepared)
	}
	// Preserve the resolved resource coordinates before dispatch, without copying
	// presentation text or original provider bytes into the operation journal.
	resolved := Event{ID: source.ID, Key: source.Key, Revision: q.Revision, Start: source.Start, End: source.End, Recurring: source.Recurring}
	record, err := s.Store.BeginOperation(ctx, OperationRecord{Account: a, Command: q, Digest: digest, Receipt: receipt, Generation: q.Generation, RequestBody: body, ResolvedEvent: &resolved})
	if err != nil {
		return receipt, err
	}
	receipt = record.Receipt
	if receipt.Calendar != "pending" {
		return receipt, nil
	}
	claimed := receipt
	claimed.Calendar = "in_flight"
	if err = s.Store.AdvanceOperation(ctx, a, q.OperationID, receipt, claimed); err != nil {
		if errors.Is(err, ErrConflict) {
			if latest, readErr := s.Store.Operation(ctx, a, q.OperationID); readErr == nil {
				return latest.Receipt, nil
			}
		}
		return receipt, err
	}
	receipt = claimed
	// The same final fence responses use: current trust for the signed epoch
	// and the connection generation, rechecked immediately before the write.
	ctx = WithDispatchFence(WithTrustEpoch(ctx, epoch), func(ctx context.Context) error {
		current, e := s.connection(ctx, a, q)
		if e != nil {
			return e
		}
		return authority(ctx, a, epoch, current, false)
	})
	if e := CheckDispatchFence(ctx); e != nil {
		return s.notDispatched(ctx, a, q, receipt, e)
	}
	written, writeErr := provider.Put(ctx, col, prepared, q.Revision)
	if _, ok := undispatched(writeErr); ok {
		return s.notDispatched(ctx, a, q, receipt, writeErr)
	}
	if errors.Is(writeErr, ErrConflict) {
		next := receipt
		next.Calendar = "failed"
		next.Code = "conflict"
		if err = s.Store.AdvanceOperation(ctx, a, q.OperationID, receipt, next); err != nil {
			return receipt, err
		}
		if fresh, e := provider.Get(ctx, col, current.ProviderID); e == nil {
			fresh.Account = a
			_ = s.Refresh(ctx, conn, col, fresh, source)
		}
		return next, ErrConflict
	}
	// Always read back authoritative provider state, including after a lost reply.
	fresh, readErr := provider.Get(ctx, col, current.ProviderID)
	if readErr == nil {
		fresh.Account = a
		fresh.Connection = conn.ID
		fresh.Calendar = col.ID
		fresh.Kind = conn.Kind
		actual, _, inspectErr := s.InspectEdit(conn, col, fresh, source.Key.RecurrenceID, q.Scope)
		if inspectErr == nil && (writeErr != nil || written.Revision == fresh.Revision) {
			return s.reconcile(ctx, a, q, conn, col, fresh, source, actual, receipt)
		}
	}
	next := receipt
	next.Calendar = "uncertain"
	next.Code = "confirmation_pending"
	if err = s.Store.AdvanceOperation(ctx, a, q.OperationID, receipt, next); err != nil {
		return receipt, err
	}
	return next, nil
}

// notDispatched settles a claimed edit whose provider write provably never
// started: lost trust or generation fails it; a transient cause returns it to
// pending so an exact retry can proceed.
func (s *EditService) notDispatched(ctx context.Context, a identity.AccountID, q Command, claimed Receipt, err error) (Receipt, error) {
	cause, _ := undispatched(err)
	next := claimed
	switch {
	case errors.Is(cause, ErrTrustChanged):
		next.Calendar, next.Code = "failed", "trust_changed"
	case errors.Is(cause, ErrStaleGeneration):
		next.Calendar, next.Code = "failed", "stale_generation"
	case errors.Is(cause, ErrConflict):
		next.Calendar, next.Code = "failed", "conflict"
	default:
		next.Calendar = "pending"
	}
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), workerRecordTimeout)
	defer cancel()
	if e := s.Store.AdvanceOperation(settle, a, q.OperationID, claimed, next); e != nil {
		return claimed, e
	}
	if cause == nil {
		cause = err
	}
	return next, cause
}

func (s *EditService) connection(ctx context.Context, a identity.AccountID, q Command) (Connection, error) {
	rows, err := s.Store.Connections(ctx, a)
	if err != nil {
		return Connection{}, err
	}
	for _, c := range rows {
		if c.ID == q.Connection && c.Account == a && c.Enabled && c.Generation == q.Generation {
			return c, nil
		}
	}
	return Connection{}, ErrStaleGeneration
}
func (s *EditService) reconcile(ctx context.Context, a identity.AccountID, q Command, c Connection, col Collection, r Resource, source, actual Event, prior Receipt) (Receipt, error) {
	next := prior
	if r.Revision != "" && r.Revision != q.Revision && r.ProviderID == source.Key.ProviderID &&
		actual.Key.UID == source.Key.UID && actual.Key.Organizer == source.Key.Organizer &&
		!r.Deleted && !actual.Cancelled && editMatches(actual, *q.Edit) {
		next.Calendar = "confirmed"
		next.Revision = r.Revision
		next.Code = ""
	} else {
		next.Calendar = "uncertain"
		next.Code = "confirmation_pending"
	}
	if err := s.Store.AdvanceOperation(ctx, a, q.OperationID, prior, next); err != nil {
		if !errors.Is(err, ErrConflict) {
			return prior, err
		}
		latest, readErr := s.Store.Operation(ctx, a, q.OperationID)
		if readErr != nil {
			return prior, readErr
		}
		if latest.Receipt.Calendar == "confirmed" {
			return latest.Receipt, nil
		}
		if latest.Receipt.Calendar == "failed" {
			return latest.Receipt, ErrConflict
		}
		// Another replay may have marked the same in-flight step uncertain.
		// Keep its operation identity and reconcile; a CAS race is not an
		// event revision conflict that should prompt a new user command.
		if err = s.Store.AdvanceOperation(ctx, a, q.OperationID, latest.Receipt, next); err != nil {
			if errors.Is(err, ErrConflict) {
				return latest.Receipt, nil
			}
			return latest.Receipt, err
		}
	}
	if err := s.Refresh(ctx, c, col, r, source); err != nil {
		return next, err
	}
	return next, nil
}
func editMatches(e Event, v Edit) bool {
	if e.Title != v.Title || e.Location != v.Location || e.Notes != v.Notes {
		return false
	}
	if v.Start.Value == "" && v.End.Value == "" {
		return true
	}
	needsUTC := func(v CalendarTime) bool {
		t, dateOnly, err := parseCalendarTime(v)
		if err != nil || dateOnly {
			return false
		}
		return !WallInstant(t, t.Location()).Equal(t)
	}
	// iCalendar must use UTC for a fold instant its local TZID form cannot
	// distinguish. Projection uses DTSTART's zone for the complete interval.
	utcFold := needsUTC(v.Start) || needsUTC(v.End)
	same := func(a, b CalendarTime) bool {
		if a.Kind == "date" && b.Kind == "date" {
			return a.Value == b.Value
		}
		x, xd, xe := parseCalendarTime(a)
		y, yd, ye := parseCalendarTime(b)
		return xe == nil && ye == nil && xd == yd && x.Equal(y) && (a.Timezone == b.Timezone || utcFold && a.Timezone == "UTC")
	}
	return same(e.Start, v.Start) && same(e.End, v.End)
}

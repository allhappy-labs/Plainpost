package calendar

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode"

	"github.com/allhappy-labs/plainpost/services/core/limit"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Create failures a client tells apart. A receipt carries them.
const (
	CreateCodeIdentityRequired = "identity_required"
	CreateCodeMeetUnavailable  = "meet_unavailable"
	// CreateCodeTooManyGuests: more guests than MaxCreateInvitees. Nothing written.
	CreateCodeTooManyGuests = "too_many_guests"
	// CreateCodeGuestAddressUnsupported: Plainpost would mail a guest whose address
	// isn't ASCII, and the sending path has no SMTPUTF8. Nothing written.
	CreateCodeGuestAddressUnsupported = "guest_address_unsupported"
	// CreateCodeInvitationLimit: the account's daily invitation allowance is used.
	CreateCodeInvitationLimit = "invitation_limit"
	// CreateCodeInvitationPast: the event had ended when delivery could run, so no
	// invitation was sent; the event stands.
	CreateCodeInvitationPast = "invitation_past_event"
	// CreateCodeInvitationEarlier: the event was already there from an earlier life of
	// this operation, pruned from the journal, so its guests were invited then.
	CreateCodeInvitationEarlier = "invitation_already_sent"

	// MaxCreateInvitees caps one new event's guests.
	MaxCreateInvitees = 50
	// MaxDailyInvitations caps the invitation recipients Plainpost mails for one
	// account in 24 hours. Google and scheduling servers police their own.
	MaxDailyInvitations = 500
)

// ErrCreateInvitationAllowance is BeginOperation's refusal of an invitation past the
// account's daily allowance, counted under the connection lock.
// ErrRecipientLimit refuses mail with more recipients than the tenant allows.
var ErrRecipientLimit = errors.New("calendar_recipient_limit")

// ErrAlreadyCreated accompanies the resource when a create's identity was already
// there (a provider's 409 or 412 on the event this create names).
var ErrAlreadyCreated = errors.New("calendar_create_already_there")

var ErrCreateInvitationAllowance = errors.New("calendar_create_invitation_allowance")

// NewEvent is a provider-neutral new event with its derived identity. Guests
// exclude the organizer.
type NewEvent struct {
	OperationID string
	// ProviderID is the Google event id or the CalDAV resource URL.
	ProviderID string
	// UID is the CalDAV UID; Google assigns its own from the id.
	UID string
	// Organizer is the CalDAV organizer address; Google's is the calendar.
	Organizer string
	Title     string
	Location  string
	Notes     string
	Start     CalendarTime
	End       CalendarTime
	// Rule is the RRULE value, or empty.
	Rule   string
	Guests []string
	Meet   bool
}

// PreparedCreate is the exact provider payload frozen at admission and the
// opaque ID the event will project to: its first occurrence's, when it repeats.
type PreparedCreate struct {
	Resource Resource
	Event    EventID
}

// CreatedEvent is what a provider read-back says about a created event.
type CreatedEvent struct {
	ID EventID
	// Code is CreateCodeMeetUnavailable when the event stands without its
	// requested conference.
	Code string
}

// CreateInspector proves a read-back is the frozen create; false stays unproven.
type CreateInspector func(context.Context, Connection, Collection, Resource, OperationRecord) (CreatedEvent, bool)

// CreateService admits new events. Like a response, it makes no external effect:
// the intent and the exact provider payload are frozen first, and Worker makes
// the single write, reconciles it across restarts and sends any invitation mail.
type CreateService struct {
	// Durable freezes METHOD:REQUEST mail when Plainpost owns delivery.
	Durable         *ResponseService
	Store           Store
	ProviderFactory ProviderFactory
	PrepareCreate   func(context.Context, Connection, Collection, NewEvent, time.Time) (PreparedCreate, error)
	Inspect         CreateInspector
	// Refresh publishes a confirmed create, best effort, for an exact retry.
	Refresh func(context.Context, OperationRecord) error
	// Authority rechecks current account trust for the signed request's epoch.
	// Nil uses the durable response service's authority.
	Authority func(ctx context.Context, account identity.AccountID, trustEpoch uint64, connection Connection, mail bool) error
	Now       func() time.Time
	// GuestLimit is a tenant's recipient limit, read at each create; nil, zero
	// or a larger one leaves MaxCreateInvitees.
	GuestLimit limit.Cap
}

func (s *CreateService) authority() func(context.Context, identity.AccountID, uint64, Connection, bool) error {
	if s.Authority != nil {
		return s.Authority
	}
	if s.Durable != nil {
		return s.Durable.Authority
	}
	return nil
}

func (s *CreateService) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// SubmitCreate admits one create, or answers an exact retry from its journal.
func (s *CreateService) SubmitCreate(ctx context.Context, a identity.AccountID, q Command) (Receipt, error) {
	if a.IsZero() || q.Create == nil || ValidateCommand(q) != nil {
		return Receipt{}, ErrInvalid
	}
	authority := s.authority()
	if s.Store == nil || s.ProviderFactory == nil || s.PrepareCreate == nil || authority == nil {
		return Receipt{}, ErrSchedulingUnavailable
	}
	body, err := json.Marshal(q)
	if err != nil {
		return Receipt{}, ErrInvalid
	}
	digest := sha256.Sum256(body)
	prior, lookup := s.Store.Operation(ctx, a, q.OperationID)
	if lookup == nil {
		if prior.Digest != digest || prior.Account != a {
			return Receipt{}, ErrConflict
		}
		return s.replay(ctx, a, q, prior)
	}
	if !errors.Is(lookup, ErrNotFound) {
		return Receipt{}, lookup
	}
	conn, err := s.connection(ctx, a, q)
	if err != nil {
		return Receipt{}, err
	}
	epoch := TrustEpochFromContext(ctx)
	if epoch == 0 {
		return Receipt{}, ErrConflict
	}
	if err = authority(ctx, a, epoch, conn, false); err != nil {
		return Receipt{}, err
	}
	provider, err := s.ProviderFactory(ctx, conn)
	if err != nil {
		return Receipt{}, err
	}
	col, err := s.target(ctx, a, conn, provider, q.Create.Calendar)
	if err != nil {
		return Receipt{}, err
	}
	seed := CreateSeed(a, q.OperationID)
	reject := func(code string) (Receipt, error) {
		return s.reject(ctx, a, q, conn, body, digest, seed, code)
	}
	wantsMeet := q.Create.Conference == "google_meet"
	if wantsMeet && (conn.Kind != "google" || !col.Meet) {
		return reject(CreateCodeMeetUnavailable)
	}
	organizer := conn.AttendeeAddress
	guests := createGuests(q.Create.Guests, conn, col)
	guestLimit := MaxCreateInvitees
	if tenantLimit := s.GuestLimit.At(ctx); tenantLimit > 0 && tenantLimit < guestLimit {
		guestLimit = tenantLimit
	}
	if len(guests) > guestLimit {
		return reject(CreateCodeTooManyGuests)
	}
	owner := deliveryOwner(conn, col)
	needsMail := owner == "email" && len(guests) > 0
	if len(guests) > 0 && conn.Kind != "google" && organizer == "" {
		return reject(CreateCodeIdentityRequired)
	}
	if needsMail {
		if conn.SendingMailbox == (identity.LogicalMailboxID{}) || s.Durable == nil {
			return reject(CreateCodeIdentityRequired)
		}
		if err = authority(ctx, a, epoch, conn, true); errors.Is(err, ErrRemapRequired) {
			return reject(CreateCodeIdentityRequired)
		} else if err != nil {
			return Receipt{}, err
		}
		for _, guest := range guests {
			if strings.IndexFunc(guest, func(r rune) bool { return r > unicode.MaxASCII }) >= 0 {
				return reject(CreateCodeGuestAddressUnsupported)
			}
		}
	}
	rule, err := RepeatRule(q.Create.Repeat, q.Create.Start)
	if err != nil {
		return Receipt{}, ErrInvalid
	}
	event := NewEvent{OperationID: q.OperationID, Organizer: organizer, Title: q.Create.Title, Location: q.Create.Location, Notes: q.Create.Notes, Start: q.Create.Start, End: q.Create.End, Rule: rule, Guests: guests, Meet: wantsMeet}
	if conn.Kind == "google" {
		event.ProviderID = GoogleEventID(seed)
	} else {
		event.ProviderID = strings.TrimRight(col.ProviderID, "/") + "/" + CalDAVResourceName(seed)
		event.UID = CalDAVUID(seed)
	}
	prepared, err := s.PrepareCreate(ctx, conn, col, event, s.now())
	if err != nil {
		// What the schema admits but a provider payload can't carry is the request's fault.
		if ctx.Err() != nil {
			return Receipt{}, ctx.Err()
		}
		return Receipt{}, ErrInvalid
	}
	prepared.Resource.Account, prepared.Resource.Connection, prepared.Resource.Calendar, prepared.Resource.Kind = a, conn.ID, col.ID, conn.Kind
	prepared.Resource.ProviderID, prepared.Resource.Revision = event.ProviderID, ""
	if len(prepared.Resource.Data) == 0 || prepared.Event == "" {
		return Receipt{}, ErrInvalid
	}
	if needsMail {
		receipt, err := s.Durable.SubmitOrganizerInvite(ctx, a, q, conn, col, prepared.Resource, guests, prepared.Event)
		if errors.Is(err, ErrCreateInvitationAllowance) {
			return reject(CreateCodeInvitationLimit)
		}
		return receipt, err
	}
	source := prepared.Resource
	source.Data = nil
	frozen := &FrozenOperation{Source: source, Prepared: prepared.Resource, Target: col, TrustEpoch: epoch, SendingMailbox: conn.SendingMailbox, Attendee: conn.AttendeeAddress}
	receipt := Receipt{OperationID: q.OperationID, Owner: owner, Calendar: "pending", Delivery: "not_needed", Event: prepared.Event}
	record, err := s.Store.BeginOperation(ctx, OperationRecord{Account: a, Command: q, Digest: digest, Receipt: receipt, Generation: q.Generation, RequestBody: body, Frozen: frozen})
	if err != nil {
		return record.Receipt, err
	}
	return record.Receipt, nil
}

// replay answers an exact retry. It never writes: only an uncertain write is
// read back by its derived identity, ahead of the worker's backoff.
func (s *CreateService) replay(ctx context.Context, a identity.AccountID, q Command, prior OperationRecord) (Receipt, error) {
	switch prior.Receipt.Calendar {
	case "pending":
		// A rejection recorded with its code but stopped before it failed.
		if prior.Frozen == nil && prior.Receipt.Code != "" {
			next := prior.Receipt
			next.Calendar = "failed"
			if err := s.Store.AdvanceOperation(ctx, a, q.OperationID, prior.Receipt, next); err != nil {
				return prior.Receipt, err
			}
			return next, nil
		}
	case "confirmed":
		if s.Refresh != nil {
			_ = s.Refresh(ctx, prior)
		}
	case "uncertain":
		if s.Inspect == nil || prior.Frozen == nil {
			break
		}
		conn, err := s.connection(ctx, a, q)
		if err != nil {
			break
		}
		provider, err := s.ProviderFactory(ctx, conn)
		if err != nil {
			break
		}
		current, err := provider.Get(ctx, prior.Frozen.Target, prior.Frozen.Prepared.ProviderID)
		if err != nil || current.Deleted {
			break
		}
		created, ok := s.Inspect(ctx, conn, prior.Frozen.Target, current, prior)
		if !ok {
			break
		}
		next := prior.Receipt
		next.Calendar, next.Revision, next.Code = "confirmed", current.Revision, created.Code
		if created.ID != "" {
			next.Event = created.ID
		}
		if err = s.Store.AdvanceOperation(ctx, a, q.OperationID, prior.Receipt, next); err != nil {
			// The worker got there first; its record is the answer.
			if latest, readErr := s.Store.Operation(ctx, a, q.OperationID); readErr == nil {
				return latest.Receipt, nil
			}
			return prior.Receipt, err
		}
		if s.Refresh != nil {
			_ = s.Refresh(ctx, prior)
		}
		return next, nil
	}
	return prior.Receipt, nil
}

// reject journals a create that can't start, so the code reaches the client as a
// receipt and an exact retry reads the same answer. Nothing was written.
func (s *CreateService) reject(ctx context.Context, a identity.AccountID, q Command, conn Connection, body []byte, digest [32]byte, seed [32]byte, code string) (Receipt, error) {
	pending := Receipt{OperationID: q.OperationID, Owner: conn.Delivery, Calendar: "pending", Delivery: "not_needed", Code: code, Event: EventID(hex.EncodeToString(seed[:]))}
	record, err := s.Store.BeginOperation(ctx, OperationRecord{Account: a, Command: q, Digest: digest, Receipt: pending, Generation: q.Generation, RequestBody: body})
	if err != nil {
		return record.Receipt, err
	}
	next := record.Receipt
	next.Calendar = "failed"
	if err = s.Store.AdvanceOperation(ctx, a, q.OperationID, record.Receipt, next); err != nil {
		return record.Receipt, err
	}
	return next, nil
}

func (s *CreateService) connection(ctx context.Context, a identity.AccountID, q Command) (Connection, error) {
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

// target resolves the chosen calendar and re-reads its ACL, scheduling and Meet
// availability from the provider; a projected flag is never trusted.
func (s *CreateService) target(ctx context.Context, a identity.AccountID, conn Connection, provider Provider, id CalendarID) (Collection, error) {
	stored, err := s.Store.Collections(ctx, a, []CalendarID{id})
	if err != nil {
		return Collection{}, err
	}
	if len(stored) != 1 || stored[0].Connection != conn.ID {
		return Collection{}, ErrNotFound
	}
	col := stored[0]
	current, err := provider.Collections(ctx)
	if err != nil {
		return Collection{}, err
	}
	for _, candidate := range current {
		if candidate.ProviderID != col.ProviderID {
			continue
		}
		// The worker fences on the stored delivery owner: a change of owner since
		// the last sync isn't something to write through.
		if !candidate.Writable || deliveryOwner(conn, candidate) != deliveryOwner(conn, col) {
			return Collection{}, ErrConflict
		}
		col.Writable, col.Scheduling, col.Meet = candidate.Writable, candidate.Scheduling, candidate.Meet
		return col, nil
	}
	return Collection{}, ErrConflict
}

// createGuests drops the organizer: nobody is invited to their own event.
func createGuests(guests []string, conn Connection, col Collection) []string {
	out := make([]string, 0, len(guests))
	for _, guest := range guests {
		if strings.EqualFold(guest, conn.AttendeeAddress) || conn.Kind == "google" && strings.EqualFold(guest, col.ProviderID) {
			continue
		}
		out = append(out, guest)
	}
	return out
}

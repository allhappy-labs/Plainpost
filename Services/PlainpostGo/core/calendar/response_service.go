package calendar

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/limit"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// FrozenOperation is immutable admission evidence. Recovery uses these exact
// bytes and coordinates, never a regenerated codec result or a new mail owner.
type FrozenOperation struct {
	// Source is the provider resource the prepared write is conditioned on. An
	// empty Revision means create-if-absent for a new attendee copy.
	Source   Resource
	Prepared Resource
	Target   Collection
	// Mail is empty unless Plainpost email owns delivery.
	Mail               MailSubmission
	TrustEpoch         uint64
	SendingMailbox     identity.LogicalMailboxID
	Attendee           string
	InvitationRevision string
	// Hidden marks a declined copy of an invitation that was not yet visible.
	Hidden bool
}

// ResponseService admits RSVP and organizer-update intents. It performs no
// external effect: all provider writes and SMTP submissions belong to Worker.
type ResponseService struct {
	Store           Store
	ProviderFactory ProviderFactory
	PrepareReply    func(Resource, Invitation, Participation) (Resource, MailSubmission, error)
	PrepareUpdate   func(Resource, Resource) (MailSubmission, error)
	// PrepareInvite freezes METHOD:REQUEST to a new event's guests.
	PrepareInvite   func(Resource) (MailSubmission, error)
	InspectResponse func(Resource, Invitation) error
	// DailyInvitationLimit is a tenant's cap on mailed invitation recipients, read
	// at each response; nil or zero leaves MaxDailyInvitations.
	DailyInvitationLimit limit.Cap
	// Authority checks current account/trust and, when mail is required, the
	// mapped mail identity. It is repeated before every external action.
	Authority func(ctx context.Context, account identity.AccountID, trustEpoch uint64, connection Connection, mail bool) error
}

// ResponseInvitationStore resolves private invitation evidence by account and
// opaque ID, applying the same public state derivation as invitation reads.
type ResponseInvitationStore interface {
	ResponseInvitation(context.Context, identity.AccountID, InvitationID) (Invitation, error)
}

// ResponseEventStore optionally resolves an already stored event for an
// invitation identity, so a thread response never imports a duplicate copy.
type ResponseEventStore interface {
	ResponseEvent(context.Context, identity.AccountID, ConnectionID, Invitation) (Event, Resource, error)
}

// InvitationDetails are display-only values derived from an invitation's own
// untrusted payload. They never grant authority or select a provider resource.
type InvitationDetails struct {
	Title, Location string
	Start, End      *CalendarTime
	MeetingURL      *string
}

func (s *ResponseService) connection(ctx context.Context, a identity.AccountID, q Command) (Connection, error) {
	if err := ctx.Err(); err != nil {
		return Connection{}, err
	}
	rows, e := s.Store.Connections(ctx, a)
	if e != nil {
		return Connection{}, e
	}
	for _, c := range rows {
		if c.ID == q.Connection && c.Account == a && c.Enabled && c.Generation == q.Generation {
			return c, nil
		}
	}
	return Connection{}, ErrStaleGeneration
}

func (s *ResponseService) invitation(ctx context.Context, a identity.AccountID, q Command) (Invitation, error) {
	store, ok := s.Store.(ResponseInvitationStore)
	if !ok {
		return Invitation{}, ErrSchedulingUnavailable
	}
	v, e := store.ResponseInvitation(ctx, a, q.Invitation)
	if e != nil {
		return v, e
	}
	if v.ID != q.Invitation || v.State != "actionable" || v.Method != "REQUEST" || !validMailAddress(v.Organizer) || !validMailAddress(v.AttendeeAddress) {
		return v, ErrConflict
	}
	return v, nil
}

// providerAttendee stands in for the invitation of a Google event answered without its email: the stored event's
// own attendee (Google's `self`, the connection's address) on an event the provider lets them answer. Google owns
// the reply, so no mail is frozen; the provider copy is re-read and inspected against it like any invitation.
// Another provider's event still answers through its invitation email.
func (s *ResponseService) providerAttendee(ctx context.Context, a identity.AccountID, q Command, c Connection) (Invitation, error) {
	if c.Kind != "google" {
		return Invitation{}, ErrConflict
	}
	source, _, e := s.Store.EventResource(ctx, a, q.Event)
	if e != nil {
		return Invitation{}, e
	}
	if source.Key.Connection != c.ID || !source.CanRespond || source.Cancelled || source.Revision != q.Revision ||
		!validMailAddress(source.Key.Organizer) || !validMailAddress(source.AttendeeAddress) || strings.EqualFold(source.Key.Organizer, source.AttendeeAddress) {
		return Invitation{}, ErrConflict
	}
	return Invitation{Event: source.ID, UID: source.Key.UID, Organizer: source.Key.Organizer, AttendeeAddress: source.AttendeeAddress,
		RecurrenceID: source.Key.RecurrenceID, Revision: source.Revision, State: "actionable", Method: "REQUEST"}, nil
}

func deliveryOwner(c Connection, col Collection) DeliveryOwner {
	if c.Kind == "google" {
		return "google"
	}
	if col.Scheduling {
		return "caldav_server"
	}
	return "email"
}

func (s *ResponseService) ready() bool {
	return s != nil && s.Store != nil && s.PrepareReply != nil && s.ProviderFactory != nil && s.Authority != nil && s.InspectResponse != nil
}

func (s *ResponseService) SubmitResponse(ctx context.Context, a identity.AccountID, q Command) (Receipt, error) {
	if a.IsZero() || ValidateCommand(q) != nil || q.Response == nil {
		return Receipt{}, ErrInvalid
	}
	if !s.ready() {
		return Receipt{}, ErrSchedulingUnavailable
	}
	body, _ := json.Marshal(q)
	digest := sha256.Sum256(body)
	if prior, e := s.Store.Operation(ctx, a, q.OperationID); e == nil {
		if prior.Account != a || prior.Digest != digest {
			return Receipt{}, ErrConflict
		}
		return prior.Receipt, nil
	} else if !errors.Is(e, ErrNotFound) {
		return Receipt{}, e
	}
	c, e := s.connection(ctx, a, q)
	if e != nil {
		return Receipt{}, e
	}
	epoch := TrustEpochFromContext(ctx)
	if epoch == 0 {
		return Receipt{}, ErrConflict
	}
	if e = s.Authority(ctx, a, epoch, c, false); e != nil {
		return Receipt{}, e
	}
	var v Invitation
	if q.Invitation == "" {
		v, e = s.providerAttendee(ctx, a, q, c)
	} else {
		v, e = s.invitation(ctx, a, q)
	}
	if e != nil {
		return Receipt{}, e
	}
	if !strings.EqualFold(v.AttendeeAddress, c.AttendeeAddress) {
		return Receipt{}, ErrConflict
	}
	source, r, mode, e := s.resolveEvent(ctx, a, q, c, v)
	if e != nil {
		return Receipt{}, e
	}
	unseen := mode == resolvedUnseen
	var col Collection
	if unseen {
		if col, e = s.unseenCollection(ctx, a, c, q.TargetCalendar); e != nil {
			return Receipt{}, e
		}
		r = Resource{Account: a, Connection: c.ID, Calendar: col.ID, Kind: c.Kind, ProviderID: attendeeCopyPath(col, a, v)}
		source = Event{ID: q.Event, Key: EventKey{Account: a, Connection: c.ID, Calendar: col.ID, ProviderID: r.ProviderID, UID: v.UID, Organizer: v.Organizer, RecurrenceID: v.RecurrenceID}, Revision: q.Revision}
	} else {
		// An existing event is updated where it is: a different destination is
		// never a reason to write a second copy.
		if q.TargetCalendar != nil && *q.TargetCalendar != r.Calendar {
			return Receipt{}, ErrConflict
		}
		cols, err := s.Store.Collections(ctx, a, []CalendarID{r.Calendar})
		if err != nil || len(cols) != 1 || cols[0].Connection != c.ID {
			return Receipt{}, ErrConflict
		}
		col = cols[0]
	}
	p, e := s.ProviderFactory(ctx, c)
	if e != nil {
		return Receipt{}, e
	}
	if col, e = currentCollection(ctx, p, col); e != nil {
		return Receipt{}, e
	}
	current, e := p.Get(ctx, col, r.ProviderID)
	switch {
	case unseen && errors.Is(e, ErrNotFound):
		// Create-if-absent: the frozen source has no revision.
		r.Data = v.Payload
	case unseen && e == nil:
		// A previously written deterministic copy is updated conditionally from its
		// own content: the untrusted invitation payload never replaces
		// organizer-owned data; only this attendee's participation changes.
		if current.ProviderID != r.ProviderID || current.Deleted || !current.Account.IsZero() && current.Account != a {
			return Receipt{}, ErrConflict
		}
		r.Revision, r.ScheduleTag, r.Data = current.Revision, current.ScheduleTag, current.Data
	case e != nil:
		return Receipt{}, e
	default:
		if current.ProviderID != r.ProviderID || current.Deleted || !current.Account.IsZero() && current.Account != a {
			return Receipt{}, ErrConflict
		}
		if mode == resolvedByEvent && current.Revision != q.Revision {
			return Receipt{}, ErrConflict
		}
		r = current
		if source.OccurrenceOfSeries && c.Kind == "google" {
			// A generated Google occurrence is its own provider instance: respond to
			// that instance, never to the whole series master.
			instances, ok := p.(InstanceProvider)
			if !ok {
				return Receipt{}, ErrConflict
			}
			instance, e := instances.ResolveInstance(ctx, col, r, source.Key.RecurrenceID, v.AttendeeAddress)
			if e != nil {
				if errors.Is(e, ErrNotFound) {
					return Receipt{}, ErrConflict
				}
				return Receipt{}, e
			}
			if instance.ProviderID == "" || instance.Deleted || !instance.Account.IsZero() && instance.Account != a {
				return Receipt{}, ErrConflict
			}
			r = instance
			source.Key.ProviderID = instance.ProviderID
		}
	}
	if unseen && (c.Kind != "caldav" || len(r.Data) == 0 || q.Revision != v.Revision) {
		return Receipt{}, ErrConflict
	}
	r.Account, r.Connection, r.Calendar, r.Kind = a, c.ID, col.ID, c.Kind
	if e = s.InspectResponse(r, v); e != nil {
		return Receipt{}, e
	}
	if !unseen {
		v.RecurrenceID = source.Key.RecurrenceID
	}
	prepared, m, e := s.PrepareReply(r, v, *q.Response)
	if e != nil {
		return Receipt{}, e
	}
	owner := deliveryOwner(c, col)
	if owner != "email" {
		// Google and CalDAV scheduling servers own delivery; never freeze mail.
		m = MailSubmission{}
	} else if !strings.EqualFold(m.From, v.AttendeeAddress) || len(m.To) != 1 || !strings.EqualFold(m.To[0], v.Organizer) {
		return Receipt{}, ErrConflict
	}
	return s.admit(ctx, a, q, c, col, source, r, prepared, m, owner, epoch, v.Revision, unseen && *q.Response == "declined")
}

type responseResolution int

const (
	resolvedByEvent responseResolution = iota
	resolvedByInvitation
	resolvedUnseen
)

// resolveEvent finds the stored event a response applies to. A command naming
// the projected event must match its revision; a thread command naming the
// invitation identity must match the invitation revision instead, and the
// provider's current revision becomes the write precondition.
func (s *ResponseService) resolveEvent(ctx context.Context, a identity.AccountID, q Command, c Connection, v Invitation) (Event, Resource, responseResolution, error) {
	mode := resolvedByEvent
	source, r, e := s.Store.EventResource(ctx, a, q.Event)
	if errors.Is(e, ErrNotFound) {
		lookup, ok := s.Store.(ResponseEventStore)
		if !ok {
			return Event{}, Resource{}, resolvedUnseen, nil
		}
		source, r, e = lookup.ResponseEvent(ctx, a, c.ID, v)
		if errors.Is(e, ErrNotFound) {
			return Event{}, Resource{}, resolvedUnseen, nil
		}
		mode = resolvedByInvitation
	}
	if e != nil {
		return Event{}, Resource{}, mode, e
	}
	// The UID index already matched the invitation's recurrence identity as an
	// instant or date; a directly named event is compared here.
	if source.Key.Account != a || source.Key.Connection != c.ID || r.Account != a || r.Connection != c.ID || r.ProviderID != source.Key.ProviderID ||
		source.Cancelled || source.Key.UID != v.UID || !strings.EqualFold(source.Key.Organizer, v.Organizer) || mode == resolvedByEvent && !sameResponseOccurrence(source, v) {
		return Event{}, Resource{}, mode, ErrConflict
	}
	if mode == resolvedByInvitation {
		if q.Revision != v.Revision {
			return Event{}, Resource{}, mode, ErrConflict
		}
		source.ID = q.Event
		source.Revision = q.Revision
	} else if source.Revision != q.Revision {
		return Event{}, Resource{}, mode, ErrConflict
	}
	return source, r, mode, nil
}

// unseenCollection selects the destination of a new attendee copy: the chosen
// target, which must be an eligible writable basic CalDAV calendar of this
// connection, or the only eligible calendar. More than one eligible calendar
// without a choice is ErrTargetCalendarRequired; nothing is guessed.
func (s *ResponseService) unseenCollection(ctx context.Context, a identity.AccountID, c Connection, target *CalendarID) (Collection, error) {
	if c.Kind != "caldav" {
		return Collection{}, ErrConflict
	}
	cols, err := s.Store.Collections(ctx, a, nil)
	if err != nil {
		return Collection{}, err
	}
	var eligible []Collection
	for _, candidate := range cols {
		if candidate.Connection == c.ID && candidate.Writable && !candidate.Scheduling {
			eligible = append(eligible, candidate)
		}
	}
	if target != nil {
		for _, candidate := range eligible {
			if candidate.ID == *target {
				return candidate, nil
			}
		}
		return Collection{}, ErrConflict
	}
	switch len(eligible) {
	case 0:
		return Collection{}, ErrConflict
	case 1:
		return eligible[0], nil
	}
	return Collection{}, ErrTargetCalendarRequired
}

func attendeeCopyPath(col Collection, a identity.AccountID, v Invitation) string {
	id := sha256.Sum256([]byte(a.String() + "\x00" + strings.ToLower(v.Organizer) + "\x00" + v.UID))
	return strings.TrimRight(col.ProviderID, "/") + "/" + fmt.Sprintf("%x.ics", id)
}

// currentCollection re-reads provider ACL and scheduling capability.
func currentCollection(ctx context.Context, p Provider, col Collection) (Collection, error) {
	cols, e := p.Collections(ctx)
	if e != nil {
		return col, e
	}
	found := false
	for _, current := range cols {
		if current.ProviderID == col.ProviderID {
			col.Writable = current.Writable
			col.Scheduling = current.Scheduling
			found = true
		}
	}
	if !found || !col.Writable {
		return col, ErrConflict
	}
	return col, nil
}

func (s *ResponseService) admit(ctx context.Context, a identity.AccountID, q Command, c Connection, col Collection, source Event, r, prepared Resource, m MailSubmission, owner DeliveryOwner, epoch uint64, invRevision string, hidden bool) (Receipt, error) {
	if prepared.Account != a || prepared.Connection != c.ID || prepared.Calendar != col.ID || prepared.ProviderID != r.ProviderID || prepared.Revision != r.Revision || len(prepared.Data) == 0 {
		return Receipt{}, ErrConflict
	}
	receipt := Receipt{OperationID: q.OperationID, Owner: owner, Calendar: "pending", Delivery: "not_needed", Event: q.Event, Revision: q.Revision}
	if q.Create != nil {
		// A create names no event; the receipt names the one it will make.
		receipt.Event = source.ID
	}
	if owner == "email" {
		if e := validateSubmission(m); e != nil {
			return Receipt{}, e
		}
		m.ID = q.OperationID
		m.MessageID = messageID(a, q.OperationID, m.From)
		// The codec builds the calendar MIME entity; the single deterministic
		// message identity is added once, before the journal becomes claimable.
		m.MIME = append([]byte("Message-ID: "+m.MessageID+"\r\n"), m.MIME...)
		receipt.Delivery = "pending"
	}
	if e := s.Authority(ctx, a, epoch, c, owner == "email"); e != nil {
		return Receipt{}, e
	}
	if _, e := s.connection(ctx, a, q); e != nil {
		return Receipt{}, e
	}
	body, _ := json.Marshal(q)
	// The journal keeps only identity, revision and timing of the resolved event.
	var resolved *Event
	if q.Create == nil {
		resolved = &Event{ID: source.ID, Key: source.Key, Revision: q.Revision, Start: source.Start, End: source.End, Recurring: source.Recurring}
	}
	frozen := &FrozenOperation{Source: r, Prepared: prepared, Target: col, Mail: m, TrustEpoch: epoch, SendingMailbox: c.SendingMailbox, Attendee: c.AttendeeAddress, InvitationRevision: invRevision, Hidden: hidden}
	op, e := s.Store.BeginOperation(ctx, OperationRecord{Account: a, Command: q, Digest: sha256.Sum256(body), RequestBody: body, Receipt: receipt, Generation: q.Generation, ResolvedEvent: resolved, Frozen: frozen, InvitationAllowance: s.invitationAllowance(ctx)})
	if e != nil {
		return op.Receipt, e
	}
	if op.Frozen == nil {
		return op.Receipt, ErrConflict
	}
	// Write-once verification: a replay or aliased intent can never replace the
	// frozen payload that the worker will dispatch.
	if e = s.Store.SavePrepared(ctx, a, op.Command.OperationID, op.Frozen.Prepared, op.Frozen.Mail); e != nil {
		return op.Receipt, e
	}
	return op.Receipt, nil
}

func (s *ResponseService) invitationAllowance(ctx context.Context) int {
	if allowance := s.DailyInvitationLimit.At(ctx); allowance > 0 {
		return allowance
	}
	return MaxDailyInvitations
}

func messageID(a identity.AccountID, operationID, from string) string {
	domain := "plainpost.invalid"
	if at := strings.LastIndexByte(from, '@'); at > 0 && at < len(from)-1 {
		domain = strings.ToLower(from[at+1:])
	}
	return fmt.Sprintf("<calendar-%x@%s>", sha256.Sum256([]byte(a.String()+"\x00"+operationID)), domain)
}

// SubmitOrganizerUpdate admits an organizer's significant update to existing
// verified guests of a basic CalDAV meeting. EditService has already re-read and
// prepared the conditional provider write.
func (s *ResponseService) SubmitOrganizerUpdate(ctx context.Context, a identity.AccountID, q Command, c Connection, col Collection, source Event, old, prepared Resource) (Receipt, error) {
	if a.IsZero() || ValidateCommand(q) != nil || q.Edit == nil {
		return Receipt{}, ErrInvalid
	}
	if s == nil || s.Store == nil || s.PrepareUpdate == nil || s.Authority == nil {
		return Receipt{}, ErrSchedulingUnavailable
	}
	if deliveryOwner(c, col) != "email" || c.SendingMailbox == (identity.LogicalMailboxID{}) || !strings.EqualFold(source.Key.Organizer, c.AttendeeAddress) || source.Cancelled || source.Revision != q.Revision || old.Revision != q.Revision {
		return Receipt{}, ErrConflict
	}
	body, _ := json.Marshal(q)
	if prior, e := s.Store.Operation(ctx, a, q.OperationID); e == nil {
		if prior.Account != a || prior.Digest != sha256.Sum256(body) {
			return Receipt{}, ErrConflict
		}
		return prior.Receipt, nil
	} else if !errors.Is(e, ErrNotFound) {
		return Receipt{}, e
	}
	epoch := TrustEpochFromContext(ctx)
	if epoch == 0 {
		return Receipt{}, ErrConflict
	}
	m, e := s.PrepareUpdate(old, prepared)
	if e != nil {
		return Receipt{}, e
	}
	if !strings.EqualFold(m.From, c.AttendeeAddress) {
		return Receipt{}, ErrConflict
	}
	for _, to := range m.To {
		if strings.EqualFold(to, m.From) {
			return Receipt{}, ErrConflict
		}
	}
	return s.admit(ctx, a, q, c, col, source, old, prepared, m, "email", epoch, "", false)
}

// SubmitOrganizerInvite admits a new event on a basic CalDAV server with its
// invitation mail: the event payload and METHOD:REQUEST are frozen together, the
// worker writes the event once and mails the guests only after that write is
// proven. created is the payload to write, not yet a provider resource.
func (s *ResponseService) SubmitOrganizerInvite(ctx context.Context, a identity.AccountID, q Command, c Connection, col Collection, created Resource, guests []string, event EventID) (Receipt, error) {
	if a.IsZero() || q.Create == nil || ValidateCommand(q) != nil {
		return Receipt{}, ErrInvalid
	}
	if s == nil || s.Store == nil || s.PrepareInvite == nil || s.Authority == nil {
		return Receipt{}, ErrSchedulingUnavailable
	}
	if deliveryOwner(c, col) != "email" || c.SendingMailbox == (identity.LogicalMailboxID{}) {
		return Receipt{}, ErrConflict
	}
	epoch := TrustEpochFromContext(ctx)
	if epoch == 0 {
		return Receipt{}, ErrConflict
	}
	m, e := s.PrepareInvite(created)
	if e != nil {
		return Receipt{}, ErrInvalid
	}
	if !strings.EqualFold(m.From, c.AttendeeAddress) || len(m.To) != len(guests) {
		return Receipt{}, ErrConflict
	}
	wanted := make(map[string]bool, len(guests))
	for _, guest := range guests {
		wanted[strings.ToLower(guest)] = true
	}
	for _, to := range m.To {
		if !wanted[strings.ToLower(to)] {
			return Receipt{}, ErrConflict
		}
	}
	source := created
	source.Data = nil
	return s.admit(ctx, a, q, c, col, Event{ID: event}, source, created, m, "email", epoch, "", false)
}

func sameResponseOccurrence(source Event, v Invitation) bool {
	if source.Key.RecurrenceID == v.RecurrenceID || RecurrenceKey(source.Key.RecurrenceID) == RecurrenceKey(v.RecurrenceID) {
		return true
	}
	incoming, e := time.Parse(time.RFC3339, v.RecurrenceID)
	if e != nil {
		return false
	}
	rid := source.Key.RecurrenceID
	if t, e := time.Parse("20060102T150405Z", rid); e == nil {
		return t.Equal(incoming)
	}
	zone, e := time.LoadLocation(source.Start.Timezone)
	if e != nil {
		return false
	}
	t, e := time.ParseInLocation("20060102T150405", rid, zone)
	return e == nil && t.Equal(incoming)
}

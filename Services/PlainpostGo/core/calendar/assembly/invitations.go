package assembly

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/admission"
	ical "github.com/allhappy-labs/plainpost/services/core/calendar/ical"
	"github.com/allhappy-labs/plainpost/services/core/calendar/wire"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// InvitationEventProjector projects a resolved invitation's event on demand (the coordinator's, when its store
// keeps the UID index).
type InvitationEventProjector interface {
	ProjectInvitationEvent(context.Context, identity.AccountID, calendar.InvitationMatch, string, *time.Time) (calendar.EventID, error)
}

// NativeInvitations is the invitation read's wire answer (moved from clientapi's nativeInvitations, body unchanged,
// so the Node's route and the device engine answer alike): payload display details, and the single stored resource
// on the account's enabled connections for the invitation's attendee identity, resolved through the UID index
// independent of browsed windows. The resolved event is projected on demand so it can be read and shown; absent or
// ambiguous matches stay null.
func NativeInvitations(ctx context.Context, store calendar.Store, projector InvitationEventProjector, a identity.AccountID, rows []calendar.Invitation) ([]wire.CalendarInvitation, error) {
	out := make([]wire.CalendarInvitation, 0, len(rows))
	index, _ := store.(calendar.InvitationIndexStore)
	batch, _ := store.(calendar.InvitationBatchIndexStore)
	eligible := func(v calendar.Invitation) bool {
		return index != nil && v.UID != "" && v.AttendeeAddress != "" && v.State != "informational" && (v.Method == "REQUEST" || v.Method == "CANCEL")
	}
	var connections []calendar.Connection
	loaded := false
	load := func() error {
		if !loaded {
			var err error
			if connections, err = store.Connections(ctx, a); err != nil {
				return err
			}
			loaded = true
		}
		return nil
	}
	attends := func(c calendar.Connection, v calendar.Invitation) bool {
		return c.Account == a && c.Enabled && strings.EqualFold(c.AttendeeAddress, v.AttendeeAddress)
	}
	// With a batch index, each connection resolves its invitations in one read (G5) before the per-invitation pass,
	// which then reads the same answers ResolveInvitation would give, in the same order.
	type resolution struct {
		match calendar.InvitationMatch
		err   error
	}
	var resolved map[int]map[calendar.ConnectionID]resolution
	if batch != nil && slices.ContainsFunc(rows, eligible) {
		if err := load(); err != nil {
			return nil, err
		}
		resolved = map[int]map[calendar.ConnectionID]resolution{}
		for _, c := range connections {
			var picked []int
			var invitations []calendar.Invitation
			for i, v := range rows {
				if eligible(v) && attends(c, v) {
					picked, invitations = append(picked, i), append(invitations, v)
				}
			}
			if len(picked) == 0 {
				continue
			}
			matches, errs, err := batch.ResolveInvitations(ctx, a, c.ID, invitations)
			if err != nil {
				return nil, err
			}
			for j, i := range picked {
				if resolved[i] == nil {
					resolved[i] = map[calendar.ConnectionID]resolution{}
				}
				resolved[i][c.ID] = resolution{matches[j], errs[j]}
			}
		}
	}
	for i, v := range rows {
		n := wire.CalendarInvitation{ID: v.ID, Event: v.Event, MessageID: v.MessageID, UID: v.UID, Organizer: v.Organizer, AttendeeAddress: v.AttendeeAddress, RecurrenceID: v.RecurrenceID, Method: v.Method, Revision: v.Revision, State: v.State, Sequence: v.Sequence, Stamp: v.Stamp}
		if len(v.Payload) > 0 {
			if d, err := ical.InvitationDetails(v); err == nil {
				n.Title, n.Location, n.Start, n.End, n.MeetingURL = d.Title, d.Location, d.Start, d.End, d.MeetingURL
			}
		}
		if eligible(v) {
			if err := load(); err != nil {
				return nil, err
			}
			var match *calendar.InvitationMatch
			ambiguous, pending := false, false
			for _, c := range connections {
				if !attends(c, v) {
					continue
				}
				var m calendar.InvitationMatch
				var err error
				if resolved != nil {
					r := resolved[i][c.ID]
					m, err = r.match, r.err
				} else {
					m, err = index.ResolveInvitation(ctx, a, c.ID, v)
				}
				switch {
				case errors.Is(err, calendar.ErrNotFound):
				case errors.Is(err, calendar.ErrIndexPending):
					pending = true
				case errors.Is(err, calendar.ErrConflict):
					ambiguous = true
				case err != nil:
					return nil, err
				case match != nil:
					ambiguous = true
				default:
					match = &m
				}
			}
			if pending && n.State == "actionable" {
				// Not answerable until the calendar finishes syncing; the read is
				// re-requested and becomes actionable after the index is built.
				n.State, n.Revision = "unresolved", calendar.InvitationIndexPending
				match = nil
			}
			if match != nil && !ambiguous && !pending && !match.Identity.Cancelled {
				if err := index.LinkInvitation(ctx, a, *match, v); err != nil && !errors.Is(err, calendar.ErrInvalid) {
					return nil, err
				}
				if projector != nil {
					var anchor *time.Time
					if n.Start != nil {
						if instant, err := admission.EditInstant(*n.Start); err == nil {
							anchor = &instant
						}
					}
					// A concurrent publication or an event outside every candidate
					// window leaves the reference null for this read.
					if id, err := projector.ProjectInvitationEvent(ctx, a, *match, v.UID, anchor); err == nil {
						n.CalendarEventID = &id
					} else if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
						return nil, err
					}
				}
			}
		}
		out = append(out, n)
	}
	return out, nil
}

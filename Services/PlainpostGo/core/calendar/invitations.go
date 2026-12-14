package calendar

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodecalendarv1"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"strings"
	"time"
)

type MessageProvenance struct {
	From                        string
	Recipients, VerifiedAliases []string
	AuthenticatedOrganizer      bool
}
type InvitationStore interface {
	UpsertInvitations(context.Context, identity.AccountID, string, []Invitation) error
	Invitations(context.Context, identity.AccountID, []string) ([]Invitation, error)
}

// The store atomically schedules reconciliation with its upsert. This service has
// no SMTP or provider capability; parsing an email cannot write an event.
type InvitationService struct {
	Store            InvitationStore
	ParseInvitations func([]byte) ([]Invitation, error)
	MessageIdentity  func(context.Context, identity.AccountID, string) (MessageProvenance, error)
}

func (s *InvitationService) IngestInvitation(ctx context.Context, account identity.AccountID, id string, raw []byte) ([]Invitation, error) {
	if account.IsZero() || id == "" || len(id) > 512 || len(raw) == 0 || len(raw) > 2<<20 || s == nil || s.Store == nil || s.ParseInvitations == nil || s.MessageIdentity == nil {
		return nil, ErrInvalid
	}
	provenance, err := s.MessageIdentity(ctx, account, id)
	if err != nil {
		return nil, err
	}
	rows, err := s.ParseInvitations(raw)
	if err != nil {
		return nil, ErrInvalid
	}
	rows = groupMessageInvitations(rows)
	if len(rows) > MaxInvitationsPerRead {
		return nil, ErrInvitationLimit
	}
	unique := map[string]bool{}
	out := []Invitation{}
	for _, v := range rows {
		if v.UID == "" || len(v.UID) > 512 || v.Sequence > nodecalendarv1.CounterMaximum {
			return nil, ErrInvalid
		}
		if stamp, err := time.Parse(time.RFC3339, v.Stamp); err == nil {
			v.Stamp = stamp.UTC().Format(time.RFC3339)
		} else {
			return nil, ErrInvalid
		}
		v.Organizer = invitationAddress(v.Organizer)
		v.MessageID = id
		v.State = "informational"
		v.ReviewReason = ""
		v.AttendeeAddress = ""
		fromMatches := invitationAddress(provenance.From) == v.Organizer
		v.Trusted = fromMatches && provenance.AuthenticatedOrganizer
		for _, a := range v.Attendees {
			if containsAddress(provenance.VerifiedAliases, a) && containsAddress(provenance.Recipients, a) && fromMatches {
				if v.AttendeeAddress != "" && v.AttendeeAddress != invitationAddress(a) {
					v.AttendeeAddress = ""
					break
				}
				v.AttendeeAddress = invitationAddress(a)
			}
		}
		switch v.Method {
		case "REQUEST":
			v.State = "unresolved"
			if v.AttendeeAddress != "" {
				v.State = "actionable"
			}
		case "CANCEL":
			v.State = "unresolved"
			if v.Trusted && v.AttendeeAddress != "" {
				v.State = "cancelled"
			}
		case "REPLY":
			v.State = "unresolved" // Reconciliation requires an outstanding organizer event.
			v.ReviewReason = "target_pending"
			v.Trusted = provenance.AuthenticatedOrganizer && containsAddress(v.Attendees, provenance.From) && containsAddress(provenance.VerifiedAliases, v.Organizer) && containsAddress(provenance.Recipients, v.Organizer)
			if v.Trusted {
				v.AttendeeAddress = invitationAddress(provenance.From)
			}
		}
		key := v.Organizer + "\x00" + v.UID + "\x00" + v.RecurrenceID
		v.ID = InvitationID(fmt.Sprintf("%x", sha256.Sum256([]byte(key+"\x00"+v.Revision))))
		v.Event = EventID(fmt.Sprintf("%x", sha256.Sum256([]byte(key))))
		if unique[string(v.ID)] {
			continue
		}
		unique[string(v.ID)] = true
		out = append(out, v)
	}
	if err := s.Store.UpsertInvitations(ctx, account, id, out); err != nil {
		return nil, err
	}
	return s.Store.Invitations(ctx, account, []string{id})
}

// ErrInvitationLimit reports a calendar message with more individually
// actionable invitations than one invitation read can carry.
var ErrInvitationLimit = errors.New("calendar_invitation_limit")

// groupMessageInvitations keeps one invitation per series (UID and organizer)
// in a message: exceptions carried with their series master are answered with
// the series and are not listed separately. An occurrence without its master in
// the message stays individually actionable.
func groupMessageInvitations(rows []Invitation) []Invitation {
	masters := map[string]bool{}
	for _, v := range rows {
		if v.RecurrenceID == "" {
			masters[invitationAddress(v.Organizer)+"\x00"+v.UID+"\x00"+v.Method] = true
		}
	}
	out := make([]Invitation, 0, len(rows))
	for _, v := range rows {
		if v.RecurrenceID != "" && masters[invitationAddress(v.Organizer)+"\x00"+v.UID+"\x00"+v.Method] {
			continue
		}
		out = append(out, v)
	}
	return out
}

func invitationAddress(s string) string {
	return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(s), "mailto:"))
}
func containsAddress(list []string, a string) bool {
	for _, s := range list {
		if invitationAddress(s) == invitationAddress(a) {
			return true
		}
	}
	return false
}
func NewerInvitation(a, b Invitation) bool {
	if a.Sequence != b.Sequence {
		return a.Sequence > b.Sequence
	}
	return a.Stamp > b.Stamp
}
func sameInvitationIdentity(a, b Invitation) bool {
	return a.Organizer == b.Organizer && a.UID == b.UID && a.RecurrenceID == b.RecurrenceID
}

// MergeInvitations recomputes message-specific supersession independent of arrival
// order. Trusted cancellations remain tombstones, including across late requests.
func MergeInvitations(existing, incoming []Invitation) []Invitation {
	rows := append([]Invitation(nil), existing...)
	for _, v := range incoming {
		found := false
		for k, old := range rows {
			if old.MessageID == v.MessageID && old.ID == v.ID && old.Revision == v.Revision {
				// A re-ingest of the same message: what it decided now (trust, the attendee address against the
				// verified addresses) replaces the earlier ingest's; the states below are recomputed either way.
				rows[k], found = v, true
			}
		}
		if !found {
			rows = append(rows, v)
		}
	}
	// The states are recomputed only against the rows that exist now, and only when something is ingested. Accepted
	// edges: if the superseding message's rows were erased (a device ForgetMessages), a re-ingest of the older one
	// makes it actionable again; and an address change that makes a REPLY untrusted recomputes nothing for rows
	// that aren't re-ingested.
	for i := range rows {
		a := &rows[i]
		if !schedulingMethod(a.Method) || a.State == "informational" {
			continue
		}
		if !a.Trusted {
			for j, b := range rows {
				if i != j && schedulingMethod(b.Method) && b.State != "informational" && sameInvitationIdentity(*a, b) && a.Revision != b.Revision {
					a.State = "unresolved"
				}
			}
		}
		for j, b := range rows {
			if i == j || !schedulingMethod(b.Method) || b.State == "informational" || !b.Trusted || b.Organizer != a.Organizer || b.UID != a.UID {
				continue
			}
			if b.Method == "CANCEL" && (b.RecurrenceID == "" || b.RecurrenceID == a.RecurrenceID) && a.Method != "CANCEL" {
				a.State = "superseded"
				break
			}
			if a.Method == "CANCEL" && b.Method != "CANCEL" {
				continue
			}
			if b.Method == "REPLY" && (a.Method != "REPLY" || a.AttendeeAddress != b.AttendeeAddress) {
				continue
			}
			if !sameInvitationIdentity(*a, b) {
				continue
			}
			if NewerInvitation(b, *a) {
				a.State = "superseded"
				break
			}
			if a.Method == b.Method && a.Sequence == b.Sequence && a.Stamp == b.Stamp && a.Revision != b.Revision {
				a.State = "unresolved"
				a.ReviewReason = "semantic_conflict"
			}
		}
	}
	return rows
}

func schedulingMethod(method string) bool {
	return method == "REQUEST" || method == "CANCEL" || method == "REPLY"
}

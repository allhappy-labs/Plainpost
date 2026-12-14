package calendar

import (
	"context"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// ResourceIdentity is one scheduling identity carried by a stored provider
// resource: a series master (empty RecurrenceKey) or an exception. The UID index
// is built from complete resources at batch publication, independent of the
// bounded windows readers happen to browse.
type ResourceIdentity struct {
	UID       string
	Organizer string
	// RecurrenceKey is the canonical original recurrence identity: "" for a
	// master, "D:yyyymmdd" for a date, "T:<RFC3339 UTC>" for an instant, or
	// "F:yyyymmddThhmmss" for a floating local time.
	RecurrenceKey string
	// NativeRecurrenceID is the provider codec's own form of the identity (the
	// raw iCalendar RECURRENCE-ID value, or Google's original start identity).
	NativeRecurrenceID string
	Recurring          bool
	Cancelled          bool
}

// InvitationMatch is the single stored resource an invitation resolves to on
// one account connection.
type InvitationMatch struct {
	Connection ConnectionID
	Calendar   CalendarID
	ProviderID string
	Kind       ProviderKind
	Revision   string
	// Identity is the matched master or exception row.
	Identity ResourceIdentity
	// RecurrenceKey is the invitation's canonical recurrence identity.
	RecurrenceKey string
	// Occurrence marks a recurrence identity resolved through its series master
	// (a generated occurrence without its own exception component or resource).
	Occurrence bool
}

// InvitationIndexStore resolves invitations through the UID index. Absence of
// the UID on the connection is ErrNotFound; any other failure to find exactly
// one safe target (ambiguity, an existing resource without a matching
// identity) is ErrConflict, so a response never creates a second copy.
// InvitationBatchIndexStore resolves many invitations on one connection in one read (G5: CalendarInvitations with
// 200 IDs): results[i] and errs[i] are what ResolveInvitation answers for invitations[i]; err fails the whole read.
type InvitationBatchIndexStore interface {
	ResolveInvitations(context.Context, identity.AccountID, ConnectionID, []Invitation) (results []InvitationMatch, errs []error, err error)
}

type InvitationIndexStore interface {
	ResolveInvitation(context.Context, identity.AccountID, ConnectionID, Invitation) (InvitationMatch, error)
	// LinkInvitation durably links an invitation message to its resolved resource.
	LinkInvitation(context.Context, identity.AccountID, InvitationMatch, Invitation) error
	// UIDResources returns the stored, untombstoned resources of one calendar
	// that carry a UID, used to project a resolved event on demand.
	UIDResources(context.Context, identity.AccountID, ConnectionID, CalendarID, string) ([]Resource, error)
}

// EventLink is the latest invitation message linked to a resource identity.
type EventLink struct {
	ProviderID         string
	UID                string
	RecurrenceKey      string
	NativeRecurrenceID string
	ThreadID           string
	MessageID          string
	Sequence           uint64
	Stamp              string
}

// EventLinkStore annotates projected events with their related mail thread.
type EventLinkStore interface {
	CalendarEventLinks(context.Context, identity.AccountID, ConnectionID, CalendarID) ([]EventLink, error)
}

// InstanceProvider resolves the provider-owned instance resource of a
// generated occurrence of a stored series master (Google Calendar instances).
type InstanceProvider interface {
	ResolveInstance(ctx context.Context, col Collection, master Resource, recurrenceID, recipient string) (Resource, error)
}

// RecurrenceKey canonicalizes an invitation or provider recurrence identity.
// Invitation parsing emits yyyymmdd for dates, yyyymmddThhmmss for floating
// times and RFC3339 UTC for zoned instants; Google uses yyyy-mm-dd dates.
func RecurrenceKey(rid string) string {
	switch {
	case rid == "":
		return ""
	case len(rid) == 8 && digits(rid):
		return "D:" + rid
	case len(rid) == 10 && rid[4] == '-' && rid[7] == '-' && digits(rid[:4]+rid[5:7]+rid[8:]):
		return "D:" + rid[:4] + rid[5:7] + rid[8:]
	case len(rid) == 15 && rid[8] == 'T' && digits(rid[:8]+rid[9:]):
		return "F:" + rid
	case len(rid) == 16 && rid[8] == 'T' && rid[15] == 'Z' && digits(rid[:8]+rid[9:15]):
		if t, err := time.Parse("20060102T150405Z", rid); err == nil {
			return "T:" + t.UTC().Format(time.RFC3339)
		}
	}
	if t, err := time.Parse(time.RFC3339, rid); err == nil {
		return "T:" + t.UTC().Format(time.RFC3339)
	}
	return "X:" + rid
}

func digits(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}

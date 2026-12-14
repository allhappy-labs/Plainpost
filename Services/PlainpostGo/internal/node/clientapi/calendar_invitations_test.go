package clientapi

import (
	"context"
	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"strings"
	"testing"
)

type invitationAPIStore struct {
	calendarAPIStoreStub
	rows []calendar.Invitation
}

func (s *invitationAPIStore) UpsertInvitations(context.Context, identity.AccountID, string, []calendar.Invitation) error {
	return nil
}
func (s *invitationAPIStore) Invitations(_ context.Context, a identity.AccountID, ids []string) ([]calendar.Invitation, error) {
	if a != clientAPIHTTPPrincipalForPolicy().AccountID {
		return nil, calendar.ErrNotFound
	}
	return s.rows, nil
}
func (s *invitationAPIStore) InvitationParts(context.Context, identity.AccountID, string) ([]mail.CalendarPart, provider.ProviderMessageRef, error) {
	return nil, provider.ProviderMessageRef{}, nil
}
func (s *invitationAPIStore) SaveInvitationParts(context.Context, identity.AccountID, string, []mail.CalendarPart) error {
	return nil
}
func (s *invitationAPIStore) InvitationMessageIdentity(context.Context, identity.AccountID, string) (calendar.MessageProvenance, error) {
	return calendar.MessageProvenance{}, nil
}
func TestInvitationProductionReadCodecAndAccount(t *testing.T) {
	store := &invitationAPIStore{rows: []calendar.Invitation{{ID: "i", Event: "e", MessageID: "m", UID: "u", Method: "REQUEST", State: "unresolved", Revision: "r", Payload: []byte("private-body"), Attendees: []string{"private-alias"}, Trusted: true}}}
	runtime := NewCalendarRuntime(store, &store.calendarAPIStoreStub, nil, CalendarOAuthConfig{})
	if runtime.Invitations == nil {
		t.Fatal("production invitation route unavailable")
	}
	s := calendarTestService()
	s.calendar = runtime
	p := clientAPIHTTPPrincipalForPolicy()
	assembleCalendarOwners(t, runtime, p.AccountID)
	result, err := s.CalendarInvitations(context.Background(), p, CalendarInvitationReadRequest{MessageIDs: []string{"m"}})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := encodeCalendarFamily("invitation-read-result", result)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "private") || strings.Contains(string(raw), "Trusted") {
		t.Fatal("private evidence leaked")
	}
	p.AccountID = identity.AccountID{9}
	if _, err := s.CalendarInvitations(context.Background(), p, CalendarInvitationReadRequest{MessageIDs: []string{"m"}}); err == nil {
		t.Fatal("cross-account read")
	}
}

// A full 200-invitation read whose display fields are at their schema bounds
// (two-byte text) and whose identifiers have Node-issued sizes stays within
// the invitations route's 1 MiB response ceiling.
func TestCalendarInvitationReadAtDisplayBoundsFitsResponseCeiling(t *testing.T) {
	at := calendar.CalendarTime{Kind: "date_time", Value: "2026-10-25T09:00:00-03:00", Timezone: "America/Argentina/Buenos_Aires"}
	link := "https://meet.example.test/" + strings.Repeat("u", 1024-len("https://meet.example.test/"))
	resolved := calendar.EventID(strings.Repeat("e", 64))
	result := CalendarInvitationReadResult{Invitations: []CalendarInvitation{}}
	for i := 0; i < 200; i++ {
		result.Invitations = append(result.Invitations, CalendarInvitation{
			ID: calendar.InvitationID(strings.Repeat("i", 64)), Event: calendar.EventID(strings.Repeat("v", 64)), MessageID: strings.Repeat("m", 128),
			UID: strings.Repeat("u", 256), Organizer: strings.Repeat("o", 254), AttendeeAddress: strings.Repeat("a", 254), RecurrenceID: "2026-10-25T12:00:00Z",
			Method: "REQUEST", Revision: strings.Repeat("r", 64), State: "actionable", Sequence: 9007199254740991, Stamp: "20261025T070000Z",
			Title: strings.Repeat("é", 512), Location: strings.Repeat("é", 512), Start: &at, End: &at, MeetingURL: &link, CalendarEventID: &resolved,
		})
	}
	raw, err := encodeCalendarFamily("invitation-read-result", result)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > 1<<20 {
		t.Fatalf("invitation read at display bounds = %d bytes, over the 1 MiB ceiling", len(raw))
	}
	over := result
	over.Invitations = append([]CalendarInvitation{}, result.Invitations...)
	over.Invitations[0].Title += "é"
	if _, err := encodeCalendarFamily("invitation-read-result", over); err == nil {
		t.Fatal("Node emitted an invitation title over the schema bound")
	}
}

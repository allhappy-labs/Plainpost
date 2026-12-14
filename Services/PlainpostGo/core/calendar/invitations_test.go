package calendar

import (
	"context"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"testing"
)

type invitationMemory struct{ rows []Invitation }

func (m *invitationMemory) UpsertInvitations(_ context.Context, _ identity.AccountID, id string, rows []Invitation) error {
	m.rows = MergeInvitations(m.rows, rows)
	return nil
}
func (m *invitationMemory) Invitations(_ context.Context, _ identity.AccountID, ids []string) ([]Invitation, error) {
	return m.rows, nil
}
func TestInvitationIdentityAndNoMutationIngest(t *testing.T) {
	for _, tc := range []struct {
		name, from string
		aliases    []string
		want       string
		address    string
	}{{"owned", "org@example.test", []string{"me@example.test"}, "actionable", "me@example.test"}, {"forwarded", "forwarder@example.test", []string{"me@example.test"}, "unresolved", ""}, {"alias", "org@example.test", []string{"alias@example.test"}, "actionable", "alias@example.test"}, {"unknown", "org@example.test", nil, "unresolved", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			store := &invitationMemory{}
			s := InvitationService{Store: store, ParseInvitations: func([]byte) ([]Invitation, error) {
				return []Invitation{{UID: "u", Organizer: "org@example.test", Method: "REQUEST", Sequence: 1, Stamp: "2026-09-13T08:00:00Z", Revision: "r1", Attendees: []string{"me@example.test", "alias@example.test"}}}, nil
			}, MessageIdentity: func(context.Context, identity.AccountID, string) (MessageProvenance, error) {
				return MessageProvenance{From: tc.from, Recipients: []string{"me@example.test", "alias@example.test"}, VerifiedAliases: tc.aliases}, nil
			}}
			got, err := s.IngestInvitation(context.Background(), identity.AccountID{1}, "m", []byte("fixture"))
			if err != nil || len(got) != 1 || got[0].State != tc.want || got[0].AttendeeAddress != tc.address {
				t.Fatalf("%+v %v", got, err)
			}
		})
	}
}

// A re-ingest of the same message (same bytes) against the account's identity now replaces what the earlier ingest
// decided: an alias verified since turns the invitation actionable, and one removed turns it back.
func TestInvitationReingestFollowsTheIdentity(t *testing.T) {
	store := &invitationMemory{}
	aliases := []string{"me@example.test"}
	s := InvitationService{Store: store, ParseInvitations: func([]byte) ([]Invitation, error) {
		return []Invitation{{UID: "u", Organizer: "org@example.test", Method: "REQUEST", Sequence: 1, Stamp: "2026-09-13T08:00:00Z", Revision: "r1", Attendees: []string{"alias@example.test"}}}, nil
	}, MessageIdentity: func(context.Context, identity.AccountID, string) (MessageProvenance, error) {
		return MessageProvenance{From: "org@example.test", Recipients: []string{"alias@example.test"}, VerifiedAliases: aliases}, nil
	}}
	for _, step := range []struct {
		aliases []string
		want    string
	}{{[]string{"me@example.test"}, "unresolved"}, {[]string{"me@example.test", "alias@example.test"}, "actionable"}, {[]string{"me@example.test"}, "unresolved"}} {
		aliases = step.aliases
		got, err := s.IngestInvitation(context.Background(), identity.AccountID{1}, "m", []byte("fixture"))
		if err != nil || len(got) != 1 || got[0].State != step.want {
			t.Fatalf("aliases %v: %+v %v, want %s", step.aliases, got, err, step.want)
		}
	}
}

func TestInvitationVersionsConflictCancelTombstones(t *testing.T) {
	base := Invitation{ID: "i", MessageID: "m1", UID: "u", Organizer: "org", Method: "REQUEST", Sequence: 1, Stamp: "2026-09-13T08:00:00Z", Revision: "r1", State: "actionable", Trusted: true}
	newer := base
	newer.MessageID = "m2"
	newer.Sequence = 2
	newer.Revision = "r2"
	rows := MergeInvitations([]Invitation{base}, []Invitation{newer})
	if rows[0].State != "superseded" || rows[1].State != "actionable" {
		t.Fatalf("%+v", rows)
	}
	conflict := newer
	conflict.MessageID = "m3"
	conflict.Revision = "different"
	rows = MergeInvitations(rows, []Invitation{conflict})
	if rows[1].State != "unresolved" || rows[2].State != "unresolved" {
		t.Fatalf("conflict %+v", rows)
	}
	cancel := newer
	cancel.MessageID = "m4"
	cancel.Sequence = 3
	cancel.Method = "CANCEL"
	cancel.Revision = "cancel"
	cancel.State = "cancelled"
	rows = MergeInvitations(rows, []Invitation{cancel})
	late := newer
	late.MessageID = "m5"
	rows = MergeInvitations(rows, []Invitation{late})
	if rows[len(rows)-1].State != "superseded" {
		t.Fatalf("resurrection %+v", rows)
	}
	instance := newer
	instance.MessageID = "m6"
	instance.RecurrenceID = "2026-09-14T09:00:00Z"
	rows = MergeInvitations(rows, []Invitation{instance})
	if rows[len(rows)-1].State != "superseded" {
		t.Fatalf("series tombstone %+v", rows)
	}
	untrusted := newer
	untrusted.MessageID = "bad"
	untrusted.Sequence = 100
	untrusted.Trusted = false
	untrusted.State = "unresolved"
	rows = MergeInvitations([]Invitation{base}, []Invitation{untrusted})
	if rows[0].State != "actionable" {
		t.Fatal("untrusted replaced event")
	}
}

func TestInvitationUnverifiedNewerUpdateNeedsReview(t *testing.T) {
	a := Invitation{ID: "a", UID: "u", Organizer: "org", MessageID: "old", Method: "REQUEST", Sequence: 1, Revision: "r1", Stamp: "2026-09-13T08:00:00Z", State: "actionable", Trusted: true}
	b := a
	b.ID = "b"
	b.MessageID = "new"
	b.Sequence = 2
	b.Revision = "r2"
	b.Trusted = false
	rows := MergeInvitations([]Invitation{a}, []Invitation{b})
	if rows[0].State != "actionable" || rows[1].State != "unresolved" {
		t.Fatalf("unverified supersession %+v", rows)
	}
}
func TestInvitationSameRevisionDuplicatesKeepSemanticLink(t *testing.T) {
	a := Invitation{ID: "a", UID: "u", Organizer: "org", MessageID: "old", Revision: "r1", State: "actionable"}
	b := a
	b.MessageID = "new"
	rows := MergeInvitations([]Invitation{a}, []Invitation{b})
	if len(rows) != 2 || rows[0].ID != rows[1].ID {
		t.Fatalf("message linkage %+v", rows)
	}
}

func TestInvitationReplyRequiresOwnedOrganizerAndAuthenticatedAttendee(t *testing.T) {
	for _, trusted := range []bool{false, true} {
		store := &invitationMemory{}
		s := InvitationService{Store: store, ParseInvitations: func([]byte) ([]Invitation, error) {
			return []Invitation{{UID: "u", Organizer: "me@example.test", Method: "REPLY", Sequence: 1, Stamp: "2026-09-13T08:00:00Z", Revision: "r", Attendees: []string{"guest@example.test"}}}, nil
		}, MessageIdentity: func(context.Context, identity.AccountID, string) (MessageProvenance, error) {
			return MessageProvenance{From: "guest@example.test", Recipients: []string{"me@example.test"}, VerifiedAliases: []string{"me@example.test"}, AuthenticatedOrganizer: trusted}, nil
		}}
		got, err := s.IngestInvitation(context.Background(), identity.AccountID{1}, "m", []byte("payload"))
		if err != nil || got[0].Trusted != trusted || (trusted && got[0].AttendeeAddress != "guest@example.test") {
			t.Fatalf("reply %+v %v", got, err)
		}
	}
}

func TestInvitationLateHigherSequenceCannotResurrectCancel(t *testing.T) {
	cancel := Invitation{ID: "c", MessageID: "cancel", UID: "u", Organizer: "org", Method: "CANCEL", Sequence: 2, Revision: "c", Trusted: true, State: "cancelled"}
	request := cancel
	request.ID = "r"
	request.MessageID = "late"
	request.Method = "REQUEST"
	request.Sequence = 3
	request.Revision = "r"
	request.State = "actionable"
	rows := MergeInvitations([]Invitation{cancel}, []Invitation{request})
	if rows[1].State != "superseded" || rows[0].State != "cancelled" {
		t.Fatalf("resurrection %+v", rows)
	}
}
func TestInvitationRepliesDoNotSupersedeOrganizerRequest(t *testing.T) {
	request := Invitation{ID: "r", MessageID: "request", UID: "u", Organizer: "org", Method: "REQUEST", Sequence: 2, Stamp: "2026-09-13T08:00:00Z", Revision: "r", Trusted: true, State: "actionable"}
	reply := request
	reply.ID = "a"
	reply.MessageID = "reply"
	reply.Method = "REPLY"
	reply.Stamp = "2026-09-13T09:00:00Z"
	reply.Revision = "reply"
	rows := MergeInvitations([]Invitation{request}, []Invitation{reply})
	if rows[0].State != "actionable" {
		t.Fatalf("reply superseded request %+v", rows)
	}
}

func TestInvitationInformationalMethodsNeverSupersedeScheduling(t *testing.T) {
	for _, method := range []string{"", "PUBLISH", "X-UNKNOWN"} {
		old := Invitation{ID: "old", MessageID: "m1", UID: "u", Organizer: "org", Method: "REQUEST", Revision: "r1", Sequence: 1, State: "actionable", Trusted: true}
		next := old
		next.ID = "new"
		next.MessageID = "m2"
		next.Method = method
		next.Sequence = 99
		next.Revision = "r2"
		next.State = "informational"
		for _, trusted := range []bool{false, true} {
			old.Trusted = trusted
			rows := MergeInvitations([]Invitation{old}, []Invitation{next})
			if rows[0].State != "actionable" || rows[1].State != "informational" {
				t.Fatalf("method=%q trusted=%v changed scheduling %+v", method, trusted, rows)
			}
		}
	}
}

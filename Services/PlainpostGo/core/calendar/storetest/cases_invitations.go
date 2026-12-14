package storetest

import (
	"bytes"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/mail"
)

func testInvitationsFollowMessagePresence(t *testing.T, f Fixture) {
	s, a := f.Store, f.Account
	f.AddMessage(t, "m-1", "thread-1", "org@example.test", []string{"me@example.test"})
	f.AddMessage(t, "m-2", "thread-1", "org@example.test", []string{"me@example.test"})
	must(t, "upsert m-1", s.UpsertInvitations(t.Context(), a, "m-1", []calendar.Invitation{invitation("m-1", false)}))
	must(t, "upsert m-2", s.UpsertInvitations(t.Context(), a, "m-2", []calendar.Invitation{invitation("m-2", false)}))
	wantErr(t, "message mismatch", s.UpsertInvitations(t.Context(), a, "m-1", []calendar.Invitation{invitation("m-2", false)}), calendar.ErrInvalid)
	got, err := s.Invitations(t.Context(), a, []string{"m-1", "m-2", "absent"})
	must(t, "Invitations", err)
	if len(got) != 2 || got[0].MessageID != "m-1" || got[0].UID != eventUID || got[0].State != "actionable" || got[0].Trusted || len(got[0].Attendees) != 1 {
		t.Fatalf("invitations = %+v", got)
	}
	if other, err := s.Invitations(t.Context(), f.Other, []string{"m-1"}); err != nil || len(other) != 0 {
		t.Fatalf("other account = %+v %v", other, err)
	}
	_, err = s.Invitations(t.Context(), a, nil)
	wantErr(t, "no ids", err, calendar.ErrInvalid)
	v, err := s.ResponseInvitation(t.Context(), a, "inv-1")
	must(t, "ResponseInvitation", err)
	if v.State != "actionable" || v.MessageID != "m-1" {
		t.Fatalf("response invitation = %+v", v)
	}
	// An erased message's invitation is gone from every read.
	f.RemoveMessage(t, "m-1")
	if got, _ := s.Invitations(t.Context(), a, []string{"m-1"}); len(got) != 0 {
		t.Fatalf("erased message still answers: %+v", got)
	}
	v, err = s.ResponseInvitation(t.Context(), a, "inv-1")
	must(t, "ResponseInvitation after erase", err)
	if v.MessageID != "m-2" {
		t.Fatalf("response invitation after erase = %+v", v)
	}
	f.RemoveMessage(t, "m-2")
	_, err = s.ResponseInvitation(t.Context(), a, "inv-1")
	wantErr(t, "no present copy", err, calendar.ErrNotFound)
	// Provenance comes from the message.
	f.AddMessage(t, "m-3", "thread-3", "org@example.test", []string{"me@example.test", "you@example.test"})
	p, err := s.InvitationMessageIdentity(t.Context(), a, "m-3")
	must(t, "InvitationMessageIdentity", err)
	if p.From != "org@example.test" || len(p.Recipients) != 2 {
		t.Fatalf("provenance = %+v", p)
	}
}

func testInvitationJobs(t *testing.T, f Fixture) {
	s, a := f.Store, f.Account
	f.AddMessage(t, "m-1", "thread-1", "org@example.test", []string{"me@example.test"})
	must(t, "upsert", s.UpsertInvitations(t.Context(), a, "m-1", []calendar.Invitation{invitation("m-1", true)}))
	jobs, err := s.PendingInvitationJobs(t.Context(), a)
	must(t, "PendingInvitationJobs", err)
	if len(jobs) != 1 || jobs[0].ID != "inv-1" || !jobs[0].Trusted {
		t.Fatalf("jobs = %+v", jobs)
	}
	v, claimed, err := s.ClaimInvitationJob(t.Context(), a, "inv-1")
	if err != nil || !claimed || v.ID != "inv-1" {
		t.Fatalf("claim = %+v %v %v", v, claimed, err)
	}
	// Claimed work is uncertain: the public read shows the invitation unresolved.
	got, _ := s.Invitations(t.Context(), a, []string{"m-1"})
	if len(got) != 1 || got[0].State != "unresolved" {
		t.Fatalf("while claimed = %+v", got)
	}
	if _, again, err := s.ClaimInvitationJob(t.Context(), a, "inv-1"); err != nil || again {
		t.Fatalf("claimed twice: %v %v", again, err)
	}
	wantErr(t, "result with review", s.FinishInvitationJob(t.Context(), a, "inv-1", "review", &calendar.InvitationResult{}), calendar.ErrInvalid)
	must(t, "finish", s.FinishInvitationJob(t.Context(), a, "inv-1", "done", nil))
	wantErr(t, "finish twice", s.FinishInvitationJob(t.Context(), a, "inv-1", "done", nil), calendar.ErrConflict)
	got, _ = s.Invitations(t.Context(), a, []string{"m-1"})
	if len(got) != 1 || got[0].State != "actionable" {
		t.Fatalf("after finish = %+v", got)
	}
	if jobs, _ := s.PendingInvitationJobs(t.Context(), a); len(jobs) != 0 {
		t.Fatalf("finished job pending: %+v", jobs)
	}
}

func testPartsAndDiscovery(t *testing.T, f Fixture) {
	s, a := f.Store, f.Account
	f.AddMessage(t, "m-1", "thread-1", "org@example.test", []string{"me@example.test"})
	// The Node marks a message it imported with its descriptors "described"; the device's import hook (P7-i1) may
	// not have run. Either way nothing was attempted yet.
	marker, err := s.InvitationDiscovery(t.Context(), a, "m-1")
	if err != nil || marker.Attempts != 0 || (marker.State != "" && marker.State != "described") {
		t.Fatalf("no marker = %+v %v", marker, err)
	}
	must(t, "attempt", s.RecordInvitationAttempt(t.Context(), a, "m-1"))
	must(t, "attempt again", s.RecordInvitationAttempt(t.Context(), a, "m-1"))
	marker, _ = s.InvitationDiscovery(t.Context(), a, "m-1")
	if marker.State == "discovered" || marker.State == "" || marker.Attempts != 2 || marker.AttemptedAt.IsZero() {
		t.Fatalf("attempted = %+v", marker)
	}
	descriptor := mail.CalendarPart{Path: "2", Method: "REQUEST", ContentType: "text/calendar; method=REQUEST"}
	must(t, "discovered", s.RecordInvitationDiscovered(t.Context(), a, "m-1", []mail.CalendarPart{descriptor}))
	marker, _ = s.InvitationDiscovery(t.Context(), a, "m-1")
	if marker.State != "discovered" {
		t.Fatalf("discovered = %+v", marker)
	}
	parts, ref, err := s.InvitationParts(t.Context(), a, "m-1")
	must(t, "InvitationParts", err)
	if len(parts) != 1 || parts[0].Method != "REQUEST" || len(parts[0].Bytes) != 0 || ref.RawID == "" {
		t.Fatalf("parts = %+v ref %+v", parts, ref)
	}
	// A fetched payload fills the descriptor; a later descriptor without bytes keeps it.
	withBytes := descriptor
	withBytes.Bytes = []byte(eventICS)
	must(t, "save payload", s.SaveInvitationParts(t.Context(), a, "m-1", []mail.CalendarPart{withBytes}))
	must(t, "save descriptor", s.SaveInvitationParts(t.Context(), a, "m-1", []mail.CalendarPart{descriptor}))
	parts, _, _ = s.InvitationParts(t.Context(), a, "m-1")
	if len(parts) != 1 || !bytes.Equal(parts[0].Bytes, []byte(eventICS)) {
		t.Fatalf("payload = %+v", parts)
	}
	wantErr(t, "bad part", s.SaveInvitationParts(t.Context(), a, "m-1", []mail.CalendarPart{{Path: ""}}), calendar.ErrInvalid)
	// Nothing is recorded for a message that isn't present.
	if err := s.SaveInvitationParts(t.Context(), a, "absent", []mail.CalendarPart{descriptor}); err == nil {
		t.Fatal("parts saved for an absent message")
	}
	must(t, "attempt absent", s.RecordInvitationAttempt(t.Context(), a, "absent"))
	if marker, _ := s.InvitationDiscovery(t.Context(), a, "absent"); marker.State != "" {
		t.Fatalf("absent marker = %+v", marker)
	}
	_, _, err = s.InvitationParts(t.Context(), a, "absent")
	wantErr(t, "absent parts", err, mail.ErrNotFound)
}

func testUIDIndexResolution(t *testing.T, f Fixture) {
	s, a := f.Store, f.Account
	connected(t, s, a, connA, "email", calOne)
	r := res(a, connA, calOne, resource1, "etag-1", eventICS)
	synced(t, s, a, connA, calOne, "c-1", r)
	v := invitation("m-1", true)
	match, err := s.ResolveInvitation(t.Context(), a, connA, v)
	must(t, "ResolveInvitation", err)
	if match.Calendar != calOne || match.ProviderID != resource1 || match.Revision != "etag-1" || match.Identity.Organizer != "org@example.test" || match.Occurrence {
		t.Fatalf("match = %+v", match)
	}
	unknown := v
	unknown.UID = "other@example.test"
	_, err = s.ResolveInvitation(t.Context(), a, connA, unknown)
	wantErr(t, "unknown uid", err, calendar.ErrNotFound)
	forged := v
	forged.Organizer = "someone@example.test"
	_, err = s.ResolveInvitation(t.Context(), a, connA, forged)
	wantErr(t, "other organizer", err, calendar.ErrConflict)
	uid, err := s.UIDResources(t.Context(), a, connA, calOne, eventUID)
	if err != nil || len(uid) != 1 || uid[0].ProviderID != resource1 {
		t.Fatalf("UIDResources = %+v %v", uid, err)
	}
	ev, source, err := s.ResponseEvent(t.Context(), a, connA, v)
	must(t, "ResponseEvent", err)
	if ev.Key.ProviderID != resource1 || ev.Revision != "etag-1" || source.Revision != "etag-1" {
		t.Fatalf("response event = %+v", ev)
	}
	// A link makes the event a reconciliation target and carries the message's thread.
	f.AddMessage(t, "m-1", "thread-1", "org@example.test", []string{"me@example.test"})
	must(t, "LinkInvitation", s.LinkInvitation(t.Context(), a, match, v))
	links, err := s.CalendarEventLinks(t.Context(), a, connA, calOne)
	must(t, "CalendarEventLinks", err)
	if len(links) != 1 || links[0].MessageID != "m-1" || links[0].ThreadID != "thread-1" || links[0].UID != eventUID {
		t.Fatalf("links = %+v", links)
	}
	target, err := s.InvitationTarget(t.Context(), a, v)
	must(t, "InvitationTarget", err)
	if target.Connection.ID != connA || target.Collection.ID != calOne || target.Resource.ProviderID != resource1 {
		t.Fatalf("target = %+v", target)
	}
	f.RemoveMessage(t, "m-1")
	if links, _ := s.CalendarEventLinks(t.Context(), a, connA, calOne); len(links) != 0 {
		t.Fatalf("erased message's link = %+v", links)
	}
	// A reconciled write replaces the resource's bytes at its revision and re-indexes them.
	f.AddMessage(t, "m-2", "thread-2", "org@example.test", []string{"me@example.test"})
	update := invitation("m-2", true)
	update.ID = "inv-2"
	update.Revision = "r2"
	must(t, "upsert", s.UpsertInvitations(t.Context(), a, "m-2", []calendar.Invitation{update}))
	_, claimed, err := s.ClaimInvitationJob(t.Context(), a, "inv-2")
	if err != nil || !claimed {
		t.Fatalf("claim = %v %v", claimed, err)
	}
	next := r
	next.Revision, next.Data = "etag-2", []byte(eventICS)
	stale := calendar.InvitationResult{Target: target, Resource: next}
	stale.Target.Resource.Revision = "etag-0"
	wantErr(t, "stale reconciled write", s.FinishInvitationJob(t.Context(), a, "inv-2", "done", &stale), calendar.ErrConflict)
	must(t, "reconciled write", s.FinishInvitationJob(t.Context(), a, "inv-2", "done", &calendar.InvitationResult{Target: target, Resource: next}))
	got, _ := s.Resources(t.Context(), a, []calendar.CalendarID{calOne})
	if len(got) != 1 || got[0].Revision != "etag-2" {
		t.Fatalf("reconciled resource = %+v", got)
	}
	if match, err := s.ResolveInvitation(t.Context(), a, connA, v); err != nil || match.Revision != "etag-2" {
		t.Fatalf("re-indexed = %+v %v", match, err)
	}
}

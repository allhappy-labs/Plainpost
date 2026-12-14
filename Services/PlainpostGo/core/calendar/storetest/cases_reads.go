package storetest

import (
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
)

// The UID-index reads beside the resolution case: what UIDResources, ResponseEvent, LinkInvitation and
// InvitationTarget answer for an unknown UID, another account, a tombstone, a linkless invitation and a disabled
// connection.
func testUIDReadsEdges(t *testing.T, f Fixture) {
	s, a, b := f.Store, f.Account, f.Other
	connected(t, s, a, connA, "email", calOne)
	r := res(a, connA, calOne, resource1, "etag-1", eventICS)
	synced(t, s, a, connA, calOne, "c-1", r)
	v := invitation("m-1", true)
	f.AddMessage(t, "m-1", "thread-1", "org@example.test", []string{"me@example.test"})

	// UIDResources: an unknown UID, another account or another calendar has none.
	for name, got := range map[string]func() ([]calendar.Resource, error){
		"unknown uid": func() ([]calendar.Resource, error) {
			return s.UIDResources(t.Context(), a, connA, calOne, "other@example.test")
		},
		"other account": func() ([]calendar.Resource, error) { return s.UIDResources(t.Context(), b, connA, calOne, eventUID) },
		"other calendar": func() ([]calendar.Resource, error) {
			return s.UIDResources(t.Context(), a, connA, calTwo, eventUID)
		},
	} {
		if rs, err := got(); err != nil || len(rs) != 0 {
			t.Fatalf("UIDResources %s = %+v %v", name, rs, err)
		}
	}
	_, err := s.UIDResources(t.Context(), a, connA, calOne, "")
	wantErr(t, "UIDResources empty uid", err, calendar.ErrInvalid)

	// ResponseEvent: an unknown UID isn't stored; another account sees nothing of this one's.
	unknown := v
	unknown.UID = "other@example.test"
	_, _, err = s.ResponseEvent(t.Context(), a, connA, unknown)
	wantErr(t, "ResponseEvent unknown uid", err, calendar.ErrNotFound)
	_, _, err = s.ResponseEvent(t.Context(), b, connA, v)
	wantErr(t, "ResponseEvent other account", err, calendar.ErrNotFound)

	// InvitationTarget: only a link grants a target.
	_, err = s.InvitationTarget(t.Context(), a, v)
	wantErr(t, "InvitationTarget without a link", err, calendar.ErrNotFound)
	match, err := s.ResolveInvitation(t.Context(), a, connA, v)
	must(t, "ResolveInvitation", err)
	bad := v
	bad.MessageID = ""
	wantErr(t, "LinkInvitation without a message", s.LinkInvitation(t.Context(), a, match, bad), calendar.ErrInvalid)
	must(t, "LinkInvitation", s.LinkInvitation(t.Context(), a, match, v))
	must(t, "LinkInvitation again", s.LinkInvitation(t.Context(), a, match, v))
	if links, err := s.CalendarEventLinks(t.Context(), a, connA, calOne); err != nil || len(links) != 1 {
		t.Fatalf("links after a repeated link = %+v %v", links, err)
	}
	_, err = s.InvitationTarget(t.Context(), b, v)
	wantErr(t, "InvitationTarget other account", err, calendar.ErrNotFound)
	if target, err := s.InvitationTarget(t.Context(), a, v); err != nil || target.Resource.Revision != "etag-1" {
		t.Fatalf("InvitationTarget = %+v %v", target, err)
	}

	// A tombstone leaves UIDResources, and a link to a tombstoned resource isn't made.
	gone := r
	gone.Data, gone.Deleted, gone.Revision = nil, true, "etag-2"
	synced(t, s, a, connA, calOne, "c-2", gone)
	if rs, err := s.UIDResources(t.Context(), a, connA, calOne, eventUID); err != nil || len(rs) != 0 {
		t.Fatalf("UIDResources after tombstone = %+v %v", rs, err)
	}
	f.AddMessage(t, "m-2", "thread-2", "org@example.test", []string{"me@example.test"})
	late := v
	late.MessageID, late.ID = "m-2", "inv-2"
	must(t, "LinkInvitation to a tombstone", s.LinkInvitation(t.Context(), a, match, late))
	if links, _ := s.CalendarEventLinks(t.Context(), a, connA, calOne); len(links) != 1 || links[0].MessageID != "m-1" {
		t.Fatalf("links after linking a tombstone = %+v", links)
	}
	_, err = s.InvitationTarget(t.Context(), a, v)
	wantErr(t, "InvitationTarget to a tombstone", err, calendar.ErrNotFound)

	// A disconnected connection answers nothing.
	synced(t, s, a, connA, calOne, "c-3", res(a, connA, calOne, resource1, "etag-3", eventICS))
	must(t, "disconnect", s.Disconnect(t.Context(), a, connA, 1))
	if rs, err := s.UIDResources(t.Context(), a, connA, calOne, eventUID); err != nil || len(rs) != 0 {
		t.Fatalf("UIDResources after disconnect = %+v %v", rs, err)
	}
	_, err = s.InvitationTarget(t.Context(), a, v)
	wantErr(t, "InvitationTarget after disconnect", err, calendar.ErrNotFound)
}

// RefreshedAt and CalendarHiddenResources beside the window cases.
func testWindowReadsEdges(t *testing.T, f Fixture) {
	s, a, b := f.Store, f.Account, f.Other
	connected(t, s, a, connA, "caldav_server", calOne, calTwo)
	// Never synchronized, an unknown calendar or another account: no time, no error.
	for name, at := range map[string]func() (time.Time, error){
		"unsynced":      func() (time.Time, error) { return s.RefreshedAt(t.Context(), a, calOne) },
		"unknown":       func() (time.Time, error) { return s.RefreshedAt(t.Context(), a, "nope") },
		"other account": func() (time.Time, error) { return s.RefreshedAt(t.Context(), b, calOne) },
	} {
		if got, err := at(); err != nil || !got.IsZero() {
			t.Fatalf("RefreshedAt %s = %v %v", name, got, err)
		}
	}
	r := res(a, connA, calOne, resource1, "etag-1", eventICS)
	synced(t, s, a, connA, calOne, "c-1", r)
	first, err := s.RefreshedAt(t.Context(), a, calOne)
	if err != nil || first.IsZero() {
		t.Fatalf("RefreshedAt = %v %v", first, err)
	}
	if other, err := s.RefreshedAt(t.Context(), a, calTwo); err != nil || !other.IsZero() {
		t.Fatalf("RefreshedAt of the other calendar = %v %v", other, err)
	}
	// A new generation hasn't synchronized yet.
	next := connection(a, connA, "caldav_server")
	next.Generation = 2
	must(t, "generation 2", s.PutConnection(t.Context(), next, 1))
	if stale, err := s.RefreshedAt(t.Context(), a, calOne); err != nil || !stale.IsZero() {
		t.Fatalf("RefreshedAt at an old generation = %v %v", stale, err)
	}

	// CalendarHiddenResources: nothing until a declined copy is confirmed; only this connection's.
	connected(t, s, a, connB, "caldav_server", "calendar-3")
	conns, err := s.Connections(t.Context(), a)
	must(t, "Connections", err)
	var cB calendar.Connection
	for _, c := range conns {
		if c.ID == connB {
			cB = c
		}
	}
	synced(t, s, a, connB, "calendar-3", "c-1", res(a, connB, "calendar-3", resource1, "etag-1", eventICS))
	if hidden, err := s.CalendarHiddenResources(t.Context(), cB, "calendar-3"); err != nil || len(hidden) != 0 {
		t.Fatalf("hidden before any decline = %v %v", hidden, err)
	}
	decline := responseOperation(a, connB, "decline", true)
	decline.Frozen.Target = collection("calendar-3", connB)
	decline.Frozen.Source.Calendar, decline.Frozen.Prepared.Calendar = "calendar-3", "calendar-3"
	decline = withBody(decline)
	op, err := s.BeginOperation(t.Context(), decline)
	must(t, "begin decline", err)
	op = advanceTo(t, s, op, func(r *calendar.Receipt) { r.Calendar = "in_flight" })
	if hidden, err := s.CalendarHiddenResources(t.Context(), cB, "calendar-3"); err != nil || len(hidden) != 0 {
		t.Fatalf("hidden while in flight = %v %v", hidden, err)
	}
	advanceTo(t, s, op, func(r *calendar.Receipt) { r.Calendar, r.Revision = "confirmed", "etag-1" })
	hidden, err := s.CalendarHiddenResources(t.Context(), cB, "calendar-3")
	if err != nil || len(hidden) != 1 || !hidden[resource1]["etag-1"] || hidden[resource1]["etag-2"] {
		t.Fatalf("hidden after the decline = %v %v", hidden, err)
	}
	other := cB
	other.Account = b
	if none, err := s.CalendarHiddenResources(t.Context(), other, "calendar-3"); err != nil || len(none) != 0 {
		t.Fatalf("hidden of another account = %v %v", none, err)
	}
}

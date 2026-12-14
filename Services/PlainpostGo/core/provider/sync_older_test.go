package provider

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// SyncOlder (scroll past the window, decision 3): a device that kept a mailbox's newest messages reads one page below
// its floor at a time, newest first; a UID it holds only moves the floor, and the cursor stays the steady state's.
func TestSyncOlderReadsOnePageBelowTheFloor(t *testing.T) {
	server := newSteadyServer(t, true, false)
	server.add(12, 100)
	session, mailbox := server.open(t)
	first, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 50, Newest: 4})
	if err != nil || first.HasMore || first.Floor != 8 {
		t.Fatalf("first sync: floor %d, more %t, %v; want floor 8", first.Floor, first.HasMore, err)
	}
	held := uidRange(9, 12)
	held = append([]uint32{6}, held...) // 6 came in some other way: held, so it is not read again
	page, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncOlder, Cursor: first.NextCursor,
		Floor: first.Floor, PageSize: 3, Membership: membershipOf(rawIDs(held))})
	if err != nil {
		t.Fatal(err)
	}
	if got := changesByKind(page.Changes); !reflect.DeepEqual(got, map[ChangeKind][]string{ChangeUpsert: {"7", "8"}}) {
		t.Fatalf("older page = %v, want 7 and 8 read (6 held)", got)
	}
	if page.Floor != 5 || page.HasMore || page.NextCursor != first.NextCursor || page.Remaining != 5 {
		t.Fatalf("older page: floor %d, more %t, remaining %d, cursor moved %t; want floor 5, 5 left, the cursor kept",
			page.Floor, page.HasMore, page.Remaining, page.NextCursor != first.NextCursor)
	}
	server.expunge(3)
	last, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncOlder, Cursor: first.NextCursor,
		Floor: page.Floor, PageSize: 50, Membership: membershipOf(rawIDs(uidRange(6, 12)))})
	if err != nil {
		t.Fatal(err)
	}
	if got := changesByKind(last.Changes); !reflect.DeepEqual(got, map[ChangeKind][]string{ChangeUpsert: {"1", "2", "4", "5"}}) || last.Floor != 0 {
		t.Fatalf("last older page = %v, floor %d; want 1, 2, 4, 5 and nothing left", got, last.Floor)
	}
}

// A SyncOlder needs the steady state's cursor, a floor and the caller's membership.
func TestSyncOlderRequestsAreChecked(t *testing.T) {
	server := newSteadyServer(t, true, false)
	server.add(3, 100)
	session, mailbox := server.open(t)
	first, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 50, Newest: 1})
	if err != nil {
		t.Fatal(err)
	}
	membership := membershipOf(rawIDs(uidRange(3, 3)))
	for name, request := range map[string]SyncRequest{
		"no cursor":     {Mailbox: mailbox, Mode: SyncOlder, Floor: 2, PageSize: 50, Membership: membership},
		"no floor":      {Mailbox: mailbox, Mode: SyncOlder, Cursor: first.NextCursor, PageSize: 50, Membership: membership},
		"no membership": {Mailbox: mailbox, Mode: SyncOlder, Cursor: first.NextCursor, Floor: 2, PageSize: 50},
	} {
		if _, err := session.Synchronize(context.Background(), request); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
}

// A page below the floor of a big mailbox searches only a span below it, not every UID from 1, and widens the span
// while it holds no more than a page (an expunged stretch); the page is the one a whole search would give.
func TestSyncOlderSearchesASpanBelowTheFloor(t *testing.T) {
	server := newSteadyServer(t, true, false)
	server.add(20_000, 10)
	for uid := uint32(19_500); uid <= 19_890; uid++ {
		server.expunge(uid) // a stretch moved out: the span must widen past it
	}
	session, mailbox := server.open(t)
	first, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 50, Newest: 100})
	if err != nil || first.Floor != 19_900 {
		t.Fatalf("first sync: floor %d, %v; want 19900", first.Floor, err)
	}
	commandsBefore, sentBefore, _, _, _ := server.stats()
	page, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncOlder, Cursor: first.NextCursor,
		Floor: first.Floor, PageSize: 50, Membership: membershipOf(rawIDs(uidRange(19_901, 20_000)))})
	if err != nil {
		t.Fatal(err)
	}
	want := append(uidRange(19_460, 19_499), uidRange(19_891, 19_900)...)
	if got := changesByKind(page.Changes); !reflect.DeepEqual(got, map[ChangeKind][]string{ChangeUpsert: rawIDs(want)}) {
		t.Fatalf("older page = %v, want %v", got, want)
	}
	if page.Floor != 19_459 {
		t.Fatalf("older page's floor = %d; want 19459", page.Floor)
	}
	commands, sent, _, _, _ := server.stats()
	t.Logf("the older page: %d bytes sent", sent-sentBefore)
	var searches []string
	for _, command := range commands[len(commandsBefore):] {
		if _, criteria, ok := strings.Cut(command, "UID SEARCH "); ok {
			searches = append(searches, criteria)
		}
	}
	if len(searches) == 0 || slices.ContainsFunc(searches, func(criteria string) bool { return strings.HasPrefix(criteria, "UID 1:") }) {
		t.Fatalf("searches %q; want spans below the floor", searches)
	}
	t.Logf("searches %q", searches)
	// A whole search answers 19,609 UIDs (the page sent 133 KB with it); the spans answer about 1,300.
	if sent-sentBefore > 50_000 {
		t.Fatalf("the page sent %d bytes", sent-sentBefore)
	}
}

// A view's SyncOlder (device views page too) searches every UID from 1 below the view's floor with its criteria and
// reads the page size's highest matches; the page's floor is the highest match left below them.
func TestSyncOlderReadsAViewsPageBelowItsFloor(t *testing.T) {
	server := newSteadyServer(t, true, false)
	server.add(12, 100)
	for _, uid := range []uint32{2, 3, 6, 7, 10} {
		server.setFlags(uid, `\Flagged`)
	}
	session, mailbox := server.open(t)
	first, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 50, Newest: 4})
	if err != nil || first.Floor != 8 {
		t.Fatalf("first sync: floor %d, %v; want 8", first.Floor, err)
	}
	commandsBefore, _, _, _, _ := server.stats()
	held := append([]uint32{6}, uidRange(9, 12)...)
	page, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncOlder, Cursor: first.NextCursor,
		Floor: first.Floor, PageSize: 2, Membership: membershipOf(rawIDs(held)), OlderSearch: &OlderSearch{Flagged: true}})
	if err != nil {
		t.Fatal(err)
	}
	if got := changesByKind(page.Changes); !reflect.DeepEqual(got, map[ChangeKind][]string{ChangeUpsert: {"7"}}) {
		t.Fatalf("view page = %v, want 7 read (6 held)", got)
	}
	if page.Floor != 3 || page.NextCursor != first.NextCursor || page.HasMore {
		t.Fatalf("view page: floor %d, cursor moved %t; want floor 3, the cursor kept", page.Floor, page.NextCursor != first.NextCursor)
	}
	commands, _, _, _, _ := server.stats()
	if searches := searchesOf(commands[len(commandsBefore):]); !slices.Equal(searches, []string{"UID 1:8 FLAGGED"}) {
		t.Fatalf("searches %q; want one from UID 1", searches)
	}
	last, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncOlder, Cursor: first.NextCursor,
		Floor: page.Floor, PageSize: 2, Membership: membershipOf(rawIDs(append([]uint32{6, 7}, uidRange(9, 12)...))),
		OlderSearch: &OlderSearch{Flagged: true}})
	if err != nil {
		t.Fatal(err)
	}
	if got := changesByKind(last.Changes); !reflect.DeepEqual(got, map[ChangeKind][]string{ChangeUpsert: {"2", "3"}}) || last.Floor != 0 {
		t.Fatalf("last view page = %v, floor %d; want 2 and 3 and nothing left", got, last.Floor)
	}
}

// A muted view's search names each root in Message-ID, In-Reply-To and References, ORed, 16 roots a search, and joins
// the answers; a root that can't be a quoted string is left out.
func TestSyncOlderSearchesAMutedViewsRootsInBatches(t *testing.T) {
	server := newSteadyServer(t, true, false)
	server.add(30, 10)
	server.setHeader(9, "In-Reply-To: <m2@example.invalid>")
	server.setHeader(12, "References: <x@example.invalid> <m25@example.invalid>")
	session, mailbox := server.open(t)
	first, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 50, Newest: 10})
	if err != nil || first.Floor != 20 {
		t.Fatalf("first sync: floor %d, %v; want 20", first.Floor, err)
	}
	roots := []string{"m2@example.invalid", `bad"quote@x`, `bad\slash@x`, "naïve@x", "m25@example.invalid"}
	for index := range 16 {
		roots = append(roots, fmt.Sprintf("other%d@example.invalid", index))
	}
	roots = append(roots, "m5@example.invalid")
	commandsBefore, _, _, _, _ := server.stats()
	page, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncOlder, Cursor: first.NextCursor,
		Floor: first.Floor, PageSize: 50, Membership: membershipOf(rawIDs(uidRange(21, 30))), OlderSearch: &OlderSearch{HeaderRoots: roots}})
	if err != nil {
		t.Fatal(err)
	}
	if got := changesByKind(page.Changes); !reflect.DeepEqual(got, map[ChangeKind][]string{ChangeUpsert: {"2", "5", "9", "12"}}) || page.Floor != 0 {
		t.Fatalf("muted page = %v, floor %d; want 2, 5, 9 and 12 (m25 is above the floor) and nothing left", got, page.Floor)
	}
	commands, _, _, _, _ := server.stats()
	searches := searchesOf(commands[len(commandsBefore):])
	if len(searches) != 2 || strings.Count(searches[0], "HEADER ") != 48 || strings.Count(searches[1], "HEADER ") != 9 {
		t.Fatalf("searches %q; want 16 roots and then 3", searches)
	}
	for _, search := range searches {
		if strings.Contains(search, "bad") || strings.Contains(search, "naïve") || !strings.HasPrefix(search, "UID 1:20 OR HEADER Message-ID ") {
			t.Fatalf("search %q", search)
		}
	}
}

// An OlderSearch is a SyncOlder's only, and names something to search.
func TestSyncOlderSearchesAreChecked(t *testing.T) {
	server := newSteadyServer(t, true, false)
	server.add(3, 100)
	session, mailbox := server.open(t)
	first, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 50, Newest: 1})
	if err != nil {
		t.Fatal(err)
	}
	membership := membershipOf(rawIDs(uidRange(3, 3)))
	for name, request := range map[string]SyncRequest{
		"nothing to search": {Mailbox: mailbox, Mode: SyncOlder, Cursor: first.NextCursor, Floor: 2, PageSize: 50, Membership: membership,
			OlderSearch: &OlderSearch{}},
		"too many roots": {Mailbox: mailbox, Mode: SyncOlder, Cursor: first.NextCursor, Floor: 2, PageSize: 50, Membership: membership,
			OlderSearch: &OlderSearch{HeaderRoots: make([]string, MaxOlderSearchRoots+1)}},
		"not older": {Mailbox: mailbox, Mode: SyncReconcile, Cursor: first.NextCursor, PageSize: 50, Membership: membership,
			OlderSearch: &OlderSearch{Flagged: true}},
	} {
		if _, err := session.Synchronize(context.Background(), request); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
}

func searchesOf(commands []string) []string {
	var searches []string
	for _, command := range commands {
		if _, criteria, ok := strings.Cut(command, "UID SEARCH "); ok {
			searches = append(searches, criteria)
		}
	}
	return searches
}

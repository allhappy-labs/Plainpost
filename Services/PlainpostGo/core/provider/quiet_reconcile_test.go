package provider

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// countingMembership is a reconcile's Membership loader that records how
// often the page asked for it: the database read a poll must not make when
// nothing changed.
type countingMembership struct {
	mu     sync.Mutex
	values []string
	loads  int
}

func (membership *countingMembership) set(values []string) {
	membership.mu.Lock()
	defer membership.mu.Unlock()
	membership.values = append([]string(nil), values...)
}

func (membership *countingMembership) load(context.Context) ([]string, error) {
	membership.mu.Lock()
	defer membership.mu.Unlock()
	membership.loads++
	return append([]string(nil), membership.values...), nil
}

func (membership *countingMembership) takeLoads() int {
	membership.mu.Lock()
	defer membership.mu.Unlock()
	loads := membership.loads
	membership.loads = 0
	return loads
}

// quietFixture is a caught-up mailbox: its first sync and first reconcile
// are done, so its cursor carries a verified observation.
type quietFixture struct {
	server     *steadyServer
	session    ProviderSession
	mailbox    MailboxRef
	membership *countingMembership
	cursor     ProviderCursor
}

func newQuietFixture(t *testing.T, condstore bool, messages int) *quietFixture {
	t.Helper()
	server := newSteadyServer(t, condstore, false)
	server.add(messages, 100)
	session, mailbox := server.open(t)
	cursor, _ := syncToEnd(t, session, SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 100})
	fixture := &quietFixture{server: server, session: session, mailbox: mailbox, membership: &countingMembership{}, cursor: cursor}
	fixture.membership.set(rawIDs(uidRange(1, uint32(messages))))
	// A cursor from a first sync has no observation yet: its first reconcile
	// compares with the membership once and records one.
	page := fixture.reconcile(t, false)
	if len(page.Changes) != 0 || page.HasMore {
		t.Fatalf("first reconcile after the first sync = %d changes more=%t", len(page.Changes), page.HasMore)
	}
	if loads := fixture.membership.takeLoads(); loads != 1 {
		t.Fatalf("first reconcile read the membership %d times, want once", loads)
	}
	checkpoint, _, err := parseCursorCheckpoint(page.NextCursor, ProviderGeneric, mailbox)
	if err != nil || !checkpoint.seen() || checkpoint.SeenExists != uint32(messages) || checkpoint.SeenUIDNext != uint32(messages)+1 {
		t.Fatalf("first reconcile cursor = %#v, %v; want the verified observation", checkpoint, err)
	}
	return fixture
}

// reconcile runs one poll's reconcile page and advances the cursor, as the
// runtime does once it commits the page.
func (fixture *quietFixture) reconcile(t *testing.T, compare bool) SyncPage {
	t.Helper()
	fixture.server.reset()
	page, err := fixture.session.Synchronize(context.Background(), SyncRequest{Mailbox: fixture.mailbox, Mode: SyncReconcile, Cursor: fixture.cursor, PageSize: 100, Membership: fixture.membership.load, CompareMembership: compare})
	if err != nil {
		t.Fatalf("reconcile = %v", err)
	}
	fixture.cursor = page.NextCursor
	return page
}

// A poll of a caught-up mailbox where nothing changed is one SELECT, reads
// no membership, and returns the cursor it was given: nothing to commit.
func TestQuietReconcileReadsNoMembershipAndKeepsItsCursor(t *testing.T) {
	for _, condstore := range []bool{true, false} {
		t.Run(map[bool]string{true: "condstore", false: "no-condstore"}[condstore], func(t *testing.T) {
			fixture := newQuietFixture(t, condstore, 20)
			before := fixture.cursor
			for range 3 {
				page := fixture.reconcile(t, false)
				commands, _, _, _, _ := fixture.server.stats()
				if len(page.Changes) != 0 || page.HasMore || page.NextCursor != before {
					t.Fatalf("quiet reconcile = %d changes more=%t cursor changed=%t", len(page.Changes), page.HasMore, page.NextCursor != before)
				}
				if len(commands) != 1 || !strings.HasPrefix(commands[0], "SELECT ") {
					t.Fatalf("quiet reconcile commands = %q, want one SELECT", commands)
				}
				if loads := fixture.membership.takeLoads(); loads != 0 {
					t.Fatalf("quiet reconcile read the membership %d times, want none", loads)
				}
			}
		})
	}
}

// Every change a poll used to find is still found: new mail, an expunge, an
// expunge hidden by an append (same EXISTS, new UIDNEXT), and with CONDSTORE
// a flag change.
func TestQuietReconcileStillFindsEveryChange(t *testing.T) {
	for _, condstore := range []bool{true, false} {
		name := map[bool]string{true: "condstore", false: "no-condstore"}[condstore]
		t.Run(name+"/new-mail", func(t *testing.T) {
			fixture := newQuietFixture(t, condstore, 20)
			fixture.server.add(1, 100)
			page := fixture.reconcile(t, false)
			if got := changesByKind(page.Changes); !reflect.DeepEqual(got, map[ChangeKind][]string{ChangeUpsert: {"21"}}) {
				t.Fatalf("reconcile after new mail = %v", got)
			}
			// The counts answer that nothing else moved: no membership read.
			if loads := fixture.membership.takeLoads(); loads != 0 {
				t.Fatalf("new mail read the membership %d times, want none", loads)
			}
			fixture.membership.set(rawIDs(uidRange(1, 21)))
			if page := fixture.reconcile(t, false); len(page.Changes) != 0 || fixture.membership.takeLoads() != 0 {
				t.Fatalf("reconcile after the new mail was read = %d changes, want a quiet page", len(page.Changes))
			}
		})
		t.Run(name+"/expunge", func(t *testing.T) {
			fixture := newQuietFixture(t, condstore, 20)
			fixture.server.expunge(5)
			page := fixture.reconcile(t, false)
			if got := changesByKind(page.Changes); !reflect.DeepEqual(got, map[ChangeKind][]string{ChangeMembershipRemoved: {"5"}}) {
				t.Fatalf("reconcile after an expunge = %v", got)
			}
			if loads := fixture.membership.takeLoads(); loads != 1 {
				t.Fatalf("expunge read the membership %d times, want once", loads)
			}
			fixture.membership.set(append(rawIDs(uidRange(1, 4)), rawIDs(uidRange(6, 20))...))
			if page := fixture.reconcile(t, false); len(page.Changes) != 0 || fixture.membership.takeLoads() != 0 {
				t.Fatalf("reconcile after the removal committed = %d changes, want a quiet page", len(page.Changes))
			}
		})
		t.Run(name+"/expunge-and-append", func(t *testing.T) {
			fixture := newQuietFixture(t, condstore, 20)
			fixture.server.expunge(7)
			fixture.server.add(1, 100)
			page := fixture.reconcile(t, false)
			if got := changesByKind(page.Changes); !reflect.DeepEqual(got, map[ChangeKind][]string{ChangeUpsert: {"21"}, ChangeMembershipRemoved: {"7"}}) {
				t.Fatalf("reconcile after an expunge and an append (EXISTS unchanged) = %v", got)
			}
			if loads := fixture.membership.takeLoads(); loads != 1 {
				t.Fatalf("expunge and append read the membership %d times, want once", loads)
			}
		})
	}
	t.Run("condstore/flags", func(t *testing.T) {
		fixture := newQuietFixture(t, true, 20)
		fixture.server.setFlags(3, `\Seen`)
		page := fixture.reconcile(t, false)
		if got := changesByKind(page.Changes); !reflect.DeepEqual(got, map[ChangeKind][]string{ChangeMetadata: {"3"}}) {
			t.Fatalf("reconcile after a flag change = %v", got)
		}
		if loads := fixture.membership.takeLoads(); loads != 0 {
			t.Fatalf("a CHANGEDSINCE flag read loaded the membership %d times, want none", loads)
		}
		if page := fixture.reconcile(t, false); len(page.Changes) != 0 {
			t.Fatalf("reconcile after the flag change was read = %d changes, want a quiet page", len(page.Changes))
		}
	})
}

// Without CONDSTORE a flag change is invisible to SELECT, as it was to the
// poll before: only the scheduled sweep (verifyIntervalWithoutModSeq) reads
// flags, and it still runs on schedule with nothing else changed.
func TestQuietReconcileKeepsTheVerificationSchedule(t *testing.T) {
	for _, condstore := range []bool{true, false} {
		t.Run(map[bool]string{true: "condstore", false: "no-condstore"}[condstore], func(t *testing.T) {
			fixture := newQuietFixture(t, condstore, 20)
			if !condstore {
				fixture.server.setFlags(3, `\Flagged`)
				if page := fixture.reconcile(t, false); len(page.Changes) != 0 {
					t.Fatalf("a reconcile before the sweep is due = %d changes, want none (as before)", len(page.Changes))
				}
			}
			// The check falls due.
			interval := &verifyIntervalWithModSeq
			if !condstore {
				interval = &verifyIntervalWithoutModSeq
			}
			previous := *interval
			*interval = 0
			t.Cleanup(func() { *interval = previous })
			page := fixture.reconcile(t, false)
			commands, _, _, _, _ := fixture.server.stats()
			if commandsNamed(commands, "UID SEARCH ALL") != 1 {
				t.Fatalf("due verification commands = %q, want UID SEARCH ALL", commands)
			}
			if loads := fixture.membership.takeLoads(); loads != 1 {
				t.Fatalf("due verification read the membership %d times, want once", loads)
			}
			kinds := changesByKind(page.Changes)
			if condstore && len(page.Changes) != 0 {
				t.Fatalf("due verification with CONDSTORE = %v, want no change", kinds)
			}
			if !condstore && (len(kinds) != 1 || len(kinds[ChangeMetadata]) != 20) {
				t.Fatalf("due sweep without CONDSTORE = %v, want 20 flag rows", kinds)
			}
			checkpoint, _, err := parseCursorCheckpoint(page.NextCursor, ProviderGeneric, fixture.mailbox)
			if err != nil || checkpoint.VerifiedAt == 0 || !checkpoint.seen() {
				t.Fatalf("cursor after verification = %#v, %v", checkpoint, err)
			}
			*interval = previous
			if page := fixture.reconcile(t, false); len(page.Changes) != 0 || fixture.membership.takeLoads() != 0 {
				t.Fatalf("reconcile after the verification = %d changes, want a quiet page", len(page.Changes))
			}
		})
	}
}

// A reconcile the Node asked for after its own move compares with the
// membership even when the counts look unchanged; and an incremental page
// that could not verify the counts leaves no observation behind.
func TestQuietReconcileComparesWhenAskedAndAfterUnverifiedPages(t *testing.T) {
	fixture := newQuietFixture(t, true, 20)
	if page := fixture.reconcile(t, true); len(page.Changes) != 0 {
		t.Fatalf("asked-for reconcile = %d changes, want none", len(page.Changes))
	}
	if loads := fixture.membership.takeLoads(); loads != 1 {
		t.Fatalf("asked-for reconcile read the membership %d times, want once", loads)
	}

	// An expunge seen by IDLE syncs incrementally, which does not compare
	// counts: the observation is dropped, and the next poll compares.
	fixture.server.expunge(9)
	fixture.server.reset()
	page, err := fixture.session.Synchronize(context.Background(), SyncRequest{Mailbox: fixture.mailbox, Mode: SyncIncremental, Cursor: fixture.cursor, PageSize: 100})
	if err != nil {
		t.Fatal(err)
	}
	checkpoint, _, err := parseCursorCheckpoint(page.NextCursor, ProviderGeneric, fixture.mailbox)
	if err != nil || checkpoint.seen() {
		t.Fatalf("incremental page after an expunge kept its observation: %#v, %v", checkpoint, err)
	}
	fixture.cursor = page.NextCursor
	reconciled := fixture.reconcile(t, false)
	if got := changesByKind(reconciled.Changes); !reflect.DeepEqual(got, map[ChangeKind][]string{ChangeMembershipRemoved: {"9"}}) {
		t.Fatalf("poll after the incremental page = %v, want the removal", got)
	}
	if loads := fixture.membership.takeLoads(); loads != 1 {
		t.Fatalf("poll after the incremental page read the membership %d times, want once", loads)
	}
}

// A reconcile must carry a Membership loader, and no other mode may carry
// one or ask for a comparison.
func TestSyncRequestMembershipBelongsToReconciles(t *testing.T) {
	fixture := newQuietFixture(t, true, 2)
	requests := []SyncRequest{
		{Mailbox: fixture.mailbox, Mode: SyncReconcile, Cursor: fixture.cursor, PageSize: 10},
		{Mailbox: fixture.mailbox, Mode: SyncIncremental, Cursor: fixture.cursor, PageSize: 10, Membership: fixture.membership.load},
		{Mailbox: fixture.mailbox, Mode: SyncIncremental, Cursor: fixture.cursor, PageSize: 10, CompareMembership: true},
		{Mailbox: fixture.mailbox, Mode: SyncBaseline, PageSize: 10, Membership: fixture.membership.load},
	}
	for index, request := range requests {
		var providerErr *ProviderError
		if _, err := fixture.session.Synchronize(context.Background(), request); !errors.As(err, &providerErr) || providerErr.Tag != TagInvalid {
			t.Fatalf("request %d = %v, want invalid", index, err)
		}
	}
}

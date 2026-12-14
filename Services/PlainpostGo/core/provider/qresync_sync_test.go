package provider

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// membershipNeverRead is a reconcile's Membership loader that fails the test when it is read: the page was
// supposed to cost what changed, not the mailbox.
func membershipNeverRead(t *testing.T) func(context.Context) ([]string, error) {
	return func(context.Context) ([]string, error) {
		t.Error("the page read the whole membership")
		return nil, errors.New("membership read")
	}
}

func newQResyncServer(t *testing.T, messages int) (*steadyServer, ProviderSession, MailboxRef, ProviderCursor) {
	t.Helper()
	server := newSteadyServer(t, true, false)
	server.qresync = true
	server.add(messages, 100)
	session, mailbox := server.open(t)
	cursor, _ := syncToEnd(t, session, SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 100})
	// The first reconcile counts what the Node holds once; from then on the cursor carries the counts.
	settled, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncReconcile, Cursor: cursor, PageSize: 100, Membership: membershipOf(rawIDs(uidRange(1, uint32(messages))))})
	if err != nil || len(settled.Changes) != 0 || settled.HasMore {
		t.Fatalf("first reconcile = %d changes more=%t, %v", len(settled.Changes), settled.HasMore, err)
	}
	return server, session, mailbox, settled.NextCursor
}

// With QRESYNC the server names what was expunged since the cursor (NS-P3). Finding a removal used to cost the
// mailbox: the Node's whole membership from its database and a UID SEARCH ALL. Now it is one FETCH that carries
// the flag changes too, on an incremental page as well as on a reconcile.
func TestSteadySyncWithQResyncReadsRemovalsWithoutTheMembership(t *testing.T) {
	for _, mode := range []SyncMode{SyncIncremental, SyncReconcile} {
		t.Run(string(mode), func(t *testing.T) {
			server, session, mailbox, cursor := newQResyncServer(t, 200)
			server.expunge(5)
			server.expunge(17)
			server.setFlags(7, `\Seen`)
			server.reset()
			request := SyncRequest{Mailbox: mailbox, Mode: mode, Cursor: cursor, PageSize: 100}
			if mode == SyncReconcile {
				request.Membership = membershipNeverRead(t)
			}
			page, err := session.Synchronize(context.Background(), request)
			if err != nil {
				t.Fatal(err)
			}
			commands, _, _, bodies, _ := server.stats()
			want := map[ChangeKind][]string{ChangeMembershipRemoved: {"5", "17"}, ChangeMetadata: {"7"}}
			if got := changesByKind(page.Changes); !reflect.DeepEqual(got, want) || page.HasMore || page.ReconcileNeeded || len(bodies) != 0 {
				t.Fatalf("changes = %v more=%t reconcile=%t bodies=%v, want %v and nothing more; commands %q", got, page.HasMore, page.ReconcileNeeded, bodies, want, commands)
			}
			if commandsNamed(commands, "UID SEARCH ALL") != 0 || commandsNamed(commands, "UID FETCH 1:200 (UID FLAGS) (CHANGEDSINCE") != 1 || !strings.HasSuffix(commands[len(commands)-1], " VANISHED)") {
				t.Fatalf("commands = %q, want one FETCH with VANISHED and no UID SEARCH ALL", commands)
			}
			// The page left the Node holding exactly the mailbox: the next one is its SELECT alone.
			server.reset()
			quiet, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncReconcile, Cursor: page.NextCursor, PageSize: 100, Membership: membershipNeverRead(t)})
			if err != nil {
				t.Fatal(err)
			}
			if commands, _, _, _, _ := server.stats(); len(quiet.Changes) != 0 || quiet.HasMore || len(commands) != 1 {
				t.Fatalf("the page after = %d changes more=%t commands %q, want one SELECT", len(quiet.Changes), quiet.HasMore, commands)
			}
		})
	}
}

// The highest message of the mailbox is expunged: "*" no longer reaches its UID, so the pass asks by number.
func TestSteadySyncWithQResyncSeesTheHighestMessageGo(t *testing.T) {
	server, session, mailbox, cursor := newQResyncServer(t, 20)
	server.expunge(20)
	page, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncIncremental, Cursor: cursor, PageSize: 100})
	if err != nil {
		t.Fatal(err)
	}
	if got := changesByKind(page.Changes); !reflect.DeepEqual(got, map[ChangeKind][]string{ChangeMembershipRemoved: {"20"}}) || page.ReconcileNeeded {
		t.Fatalf("changes = %v reconcile=%t, want the removal of 20", got, page.ReconcileNeeded)
	}
}

// A cursor written before the membership's modseq was kept says nothing about expunges. Its first removal is
// found the old way, and that comparison is what the next one starts from.
func TestSteadySyncWithQResyncStartsFromAComparedMembership(t *testing.T) {
	server, session, mailbox, cursor := newQResyncServer(t, 20)
	checkpoint, validity, err := parseCursorCheckpoint(cursor, ProviderGeneric, mailbox)
	if err != nil {
		t.Fatal(err)
	}
	checkpoint.MemberModSeq = 0
	if cursor, err = newCursorWithCheckpoint(ProviderGeneric, mailbox, validity, checkpoint); err != nil {
		t.Fatal(err)
	}
	server.expunge(5)
	server.reset()
	page, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncReconcile, Cursor: cursor, PageSize: 100, Membership: membershipOf(rawIDs(uidRange(1, 20)))})
	if err != nil {
		t.Fatal(err)
	}
	commands, _, _, _, _ := server.stats()
	if got := changesByKind(page.Changes); !reflect.DeepEqual(got, map[ChangeKind][]string{ChangeMembershipRemoved: {"5"}}) || commandsNamed(commands, "UID SEARCH ALL") != 1 {
		t.Fatalf("legacy cursor: changes %v, commands %q; want the removal of 5 by UID SEARCH ALL", got, commands)
	}
	server.expunge(9)
	server.reset()
	next, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncReconcile, Cursor: page.NextCursor, PageSize: 100, Membership: membershipNeverRead(t)})
	if err != nil {
		t.Fatal(err)
	}
	commands, _, _, _, _ = server.stats()
	if got := changesByKind(next.Changes); !reflect.DeepEqual(got, map[ChangeKind][]string{ChangeMembershipRemoved: {"9"}}) || commandsNamed(commands, "UID SEARCH ALL") != 0 {
		t.Fatalf("after the comparison: changes %v, commands %q; want the removal of 9 by VANISHED", got, commands)
	}
}

// A server may name every UID that is gone, not only the ones since the cursor. More than a page of them is
// not read in pages of removals of nothing: the membership is compared whole, once.
func TestSteadySyncWithQResyncComparesWhenTheServerNamesTooMuch(t *testing.T) {
	server := newSteadyServer(t, true, false)
	server.qresync, server.forgetful = true, true
	server.add(600, 10)
	for uid := uint32(1); uid <= 550; uid++ {
		server.expunge(uid)
	}
	session, mailbox := server.open(t)
	cursor, _ := syncToEnd(t, session, SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 100})
	server.expunge(560)
	server.reset()

	incremental, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncIncremental, Cursor: cursor, PageSize: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(incremental.Changes) != 0 || !incremental.ReconcileNeeded {
		t.Fatalf("incremental page = %d changes reconcile=%t, want none and a reconcile asked for", len(incremental.Changes), incremental.ReconcileNeeded)
	}
	held := append(uidRange(551, 559), uidRange(560, 600)...)
	_, changes := syncToEnd(t, session, SyncRequest{Mailbox: mailbox, Mode: SyncReconcile, Cursor: incremental.NextCursor, PageSize: 100, Membership: membershipOf(rawIDs(held))})
	commands, _, _, _, _ := server.stats()
	if got := changesByKind(changes); !reflect.DeepEqual(got, map[ChangeKind][]string{ChangeMembershipRemoved: {"560"}}) || commandsNamed(commands, "UID SEARCH ALL") != 1 {
		t.Fatalf("reconcile: changes %v, commands %q; want the removal of 560 from one UID SEARCH ALL", got, commands)
	}
}

// A server that expunges a message and never names it leaves the counts short of its answer. The answer is not
// trusted then: the membership is compared whole.
func TestSteadySyncWithQResyncComparesWhenTheCountsDoNotFit(t *testing.T) {
	for _, name := range []string{"counted from the cursor", "counted from what the Node holds"} {
		t.Run(name, func(t *testing.T) {
			server, session, mailbox, cursor := newQResyncServer(t, 20)
			if name == "counted from what the Node holds" {
				// A cursor without the counts, as a first sync leaves it.
				checkpoint, validity, err := parseCursorCheckpoint(cursor, ProviderGeneric, mailbox)
				if err != nil {
					t.Fatal(err)
				}
				checkpoint.SeenUIDNext, checkpoint.SeenExists = 0, 0
				if cursor, err = newCursorWithCheckpoint(ProviderGeneric, mailbox, validity, checkpoint); err != nil {
					t.Fatal(err)
				}
			}
			server.expungeUnrecorded(5)
			server.reset()
			_, changes := syncToEnd(t, session, SyncRequest{Mailbox: mailbox, Mode: SyncReconcile, Cursor: cursor, PageSize: 100, Membership: membershipOf(rawIDs(uidRange(1, 20)))})
			commands, _, _, _, _ := server.stats()
			if got := changesByKind(changes); !reflect.DeepEqual(got, map[ChangeKind][]string{ChangeMembershipRemoved: {"5"}}) || commandsNamed(commands, "UID SEARCH ALL") != 1 {
				t.Fatalf("changes %v, commands %q; want the removal of 5 from one UID SEARCH ALL", got, commands)
			}
		})
	}
}

// More flag changes and removals than a page holds are read in pages, in UID order, and the pass ends with the
// Node holding exactly the mailbox.
func TestSteadySyncWithQResyncPagesALongPass(t *testing.T) {
	server, session, mailbox, cursor := newQResyncServer(t, 700)
	for uid := uint32(1); uid <= 700; uid++ {
		switch uid {
		case 3, 400, 699:
			server.expunge(uid)
		default:
			server.setFlags(uid, `\Seen`)
		}
	}
	server.reset()
	final, changes := syncToEnd(t, session, SyncRequest{Mailbox: mailbox, Mode: SyncIncremental, Cursor: cursor, PageSize: 100})
	got := changesByKind(changes)
	commands, _, _, _, _ := server.stats()
	if !reflect.DeepEqual(got[ChangeMembershipRemoved], []string{"3", "400", "699"}) || len(got[ChangeMetadata]) != 697 || commandsNamed(commands, "UID SEARCH ALL") != 0 {
		t.Fatalf("removals %v, %d flag changes, commands %q; want 3 removals and 697 flag changes without UID SEARCH ALL", got[ChangeMembershipRemoved], len(got[ChangeMetadata]), commands)
	}
	// A pass over several pages has no counts to end on; the next reconcile counts what the Node holds, with no
	// command but its SELECT, and the one after that needs nothing.
	var held []uint32
	for uid := uint32(1); uid <= 700; uid++ {
		if uid != 3 && uid != 400 && uid != 699 {
			held = append(held, uid)
		}
	}
	for _, membership := range []func(context.Context) ([]string, error){membershipOf(rawIDs(held)), membershipNeverRead(t)} {
		server.reset()
		quiet, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncReconcile, Cursor: final, PageSize: 100, Membership: membership})
		if err != nil {
			t.Fatal(err)
		}
		if commands, _, _, _, _ := server.stats(); len(quiet.Changes) != 0 || quiet.HasMore || len(commands) != 1 {
			t.Fatalf("the page after = %d changes more=%t commands %q, want one SELECT", len(quiet.Changes), quiet.HasMore, commands)
		}
		final = quiet.NextCursor
	}
}

func TestCursorKeepsTheMembershipModSeq(t *testing.T) {
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x76}, 32))
	mailbox := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: 9}
	checkpoint := cursorCheckpoint{LastUID: 40, ModSeq: 90, MemberModSeq: 70, FlagPass: flagPassVanished, FlagUID: 12, FlagModSeq: 95}
	cursor, err := newCursorWithCheckpoint(ProviderGeneric, mailbox, 9, checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	if parsed, validity, err := parseCursorCheckpoint(cursor, ProviderGeneric, mailbox); err != nil || validity != 9 || parsed != checkpoint {
		t.Fatalf("parseCursorCheckpoint() = %+v, %d, %v; want %+v", parsed, validity, err, checkpoint)
	}
	// A cursor without the field keeps the encoding it had before the field existed.
	checkpoint.MemberModSeq, checkpoint.FlagPass = 0, flagPassChangedSince
	plain, err := newCursorWithCheckpoint(ProviderGeneric, mailbox, 9, checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	if decoded, _ := base64.RawURLEncoding.DecodeString(string(plain)); bytes.Contains(decoded, []byte(`"d"`)) {
		t.Fatalf("cursor without a membership modseq = %s", decoded)
	}
	checkpoint.FlagPass = flagPassVanished + 1
	if _, err := newCursorWithCheckpoint(ProviderGeneric, mailbox, 9, checkpoint); err == nil {
		t.Fatal("a cursor with an unknown flag pass was written")
	}
}

// A device's view pages ("Device views page too") hold messages below the mailbox's floor without moving it. The
// server naming one of them as expunged is a removal the device has to apply; a UID below the floor the device never
// held is still nothing to it, when the page can tell (a reconcile carries the membership). An incremental page has
// no membership: it reports the removal, and the device ignores a UID it doesn't hold.
func TestSteadySyncWithQResyncRemovesAHeldMessageBelowTheFloor(t *testing.T) {
	for _, mode := range []SyncMode{SyncIncremental, SyncReconcile} {
		t.Run(string(mode), func(t *testing.T) {
			server, session, mailbox, cursor := newQResyncServer(t, 200)
			server.expunge(30)  // below the floor, never held
			server.expunge(50)  // below the floor, held (a view page)
			server.expunge(150) // in the window
			server.reset()
			request := SyncRequest{Mailbox: mailbox, Mode: mode, Cursor: cursor, PageSize: 100, Floor: 100}
			want := []string{"30", "50", "150"}
			if mode == SyncReconcile {
				request.Membership = membershipOf(rawIDs(append([]uint32{50, 60}, uidRange(101, 200)...)))
				want = []string{"50", "150"}
			}
			page, err := session.Synchronize(context.Background(), request)
			if err != nil {
				t.Fatal(err)
			}
			commands, _, _, _, _ := server.stats()
			if got := changesByKind(page.Changes); !reflect.DeepEqual(got[ChangeMembershipRemoved], want) || page.ReconcileNeeded || commandsNamed(commands, "UID SEARCH ALL") != 0 {
				t.Fatalf("changes = %v reconcile=%t commands %q, want the removals %v from VANISHED", got, page.ReconcileNeeded, commands, want)
			}
		})
	}
}

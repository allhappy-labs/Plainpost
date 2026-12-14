package provider

import (
	"bytes"
	"context"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
)

func rawIDs(values []uint32) []string {
	result := make([]string, 0, len(values))
	for _, value := range values {
		result = append(result, strconv.FormatUint(uint64(value), 10))
	}
	return result
}

// membershipOf is a reconcile's Membership loader over a fixed membership.
func membershipOf(values []string) func(context.Context) ([]string, error) {
	values = append([]string(nil), values...)
	return func(context.Context) ([]string, error) { return append([]string(nil), values...), nil }
}

func uidRange(first, last uint32) []uint32 {
	var result []uint32
	for uid := first; uid <= last; uid++ {
		result = append(result, uid)
	}
	return result
}

func changesByKind(changes []ProviderMessageChange) map[ChangeKind][]string {
	result := map[ChangeKind][]string{}
	for _, change := range changes {
		result[change.Kind] = append(result[change.Kind], change.Ref.RawID)
	}
	return result
}

// After a completed first sync, one new message and one flag change cost one
// message's header and body plus a flags row: the other messages' bodies are
// never read again. With CONDSTORE the flag change is found by CHANGEDSINCE,
// and a sync after which nothing changed is one SELECT.
func TestSteadySyncWithCondstoreReadsOnlyWhatChanged(t *testing.T) {
	const messages = 200
	server := newSteadyServer(t, true, true)
	server.add(messages, 4000)
	session, mailbox := server.open(t)
	cursor, _ := syncToEnd(t, session, SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 100})
	_, baselineBytes, _, baselineBodies, _ := server.stats()
	if len(baselineBodies) != messages {
		t.Fatalf("first sync read %d bodies, want %d", len(baselineBodies), messages)
	}

	server.add(1, 4000)
	server.setFlags(7, `\Seen`, `\Flagged`)
	server.reset()
	page, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncIncremental, Cursor: cursor, PageSize: 100})
	if err != nil {
		t.Fatal(err)
	}
	commands, sent, logins, bodies, headers := server.stats()
	t.Logf("incremental: %d commands, %d bytes (first sync %d bytes): %q", len(commands), sent, baselineBytes, commands)
	if got := changesByKind(page.Changes); !reflect.DeepEqual(got, map[ChangeKind][]string{ChangeUpsert: {"201"}, ChangeMetadata: {"7"}}) || page.HasMore {
		t.Fatalf("incremental changes = %v more=%t, want the new message and one flag change", got, page.HasMore)
	}
	if !reflect.DeepEqual(sortedKeys(bodies), []uint32{201}) || !reflect.DeepEqual(sortedKeys(headers), []uint32{201}) {
		t.Fatalf("incremental read bodies %v and headers %v, want only the new message's", sortedKeys(bodies), sortedKeys(headers))
	}
	for _, change := range page.Changes {
		if change.Kind == ChangeMetadata && !reflect.DeepEqual(change.Flags, []MessageFlag{FlagFlagged, FlagSeen}) {
			t.Fatalf("flag change = %#v", change)
		}
	}
	if logins != 0 {
		t.Fatalf("incremental logged in %d times, want the session's connection", logins)
	}
	if sent > baselineBytes/messages*3 {
		t.Fatalf("incremental downloaded %d bytes, want about one message (%d)", sent, baselineBytes/messages)
	}
	if commandsNamed(commands, "UID FETCH 1:* (UID FLAGS) (CHANGEDSINCE") != 1 {
		t.Fatalf("incremental did not read flag changes with CHANGEDSINCE: %q", commands)
	}

	server.reset()
	quiet, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncReconcile, Cursor: page.NextCursor, PageSize: 100, Membership: membershipOf(rawIDs(uidRange(1, messages+1)))})
	if err != nil {
		t.Fatal(err)
	}
	commands, sent, _, _, _ = server.stats()
	if len(quiet.Changes) != 0 || quiet.HasMore || len(commands) != 1 || !strings.HasPrefix(commands[0], "SELECT ") {
		t.Fatalf("reconcile with nothing changed = %d changes more=%t commands %q, want one SELECT", len(quiet.Changes), quiet.HasMore, commands)
	}
	t.Logf("reconcile with nothing changed: %d bytes", sent)
}

// Without CONDSTORE a reconcile whose check is due sweeps every message's
// flags, never a body, on go-imap's in-memory server: one new message and
// one flag change still read exactly one body.
func TestSteadySyncWithoutCondstoreSweepsFlagsNotBodies(t *testing.T) {
	session, mailbox, counter, user := openMemoryIMAPFixture(t, imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapUIDPlus: {}})
	cursor, baseline := syncToEnd(t, session, SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 100})
	if len(baseline) != 24 {
		t.Fatalf("first sync = %d changes, want 24", len(baseline))
	}
	raw := []byte("Message-ID: <new@example.invalid>\r\nSubject: new\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nnew mail\r\n")
	if _, err := user.Append("Archive", literalBytes{bytes.NewReader(raw)}, &imap.AppendOptions{}); err != nil {
		t.Fatal(err)
	}
	ref := ProviderMessageRef{Mailbox: mailbox, RawID: "3"}
	if _, err := session.Apply(context.Background(), Operation{ID: "flag-3", Kind: OperationSetFlags, SetFlags: &SetFlagsOperation{Ref: ref, Add: []MessageFlag{FlagFlagged}}}); err != nil {
		t.Fatal(err)
	}

	// A change signal reads the new message alone.
	counter.reset()
	page, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncIncremental, Cursor: cursor, PageSize: 100})
	if err != nil {
		t.Fatal(err)
	}
	if got := changesByKind(page.Changes); !reflect.DeepEqual(got, map[ChangeKind][]string{ChangeUpsert: {"25"}}) {
		t.Fatalf("incremental changes = %v, want the new message", got)
	}
	if lines := counter.matching("BODY.PEEK["); len(lines) != 2 || !strings.Contains(lines[0], "UID FETCH 25 ") || !strings.Contains(lines[1], "UID FETCH 25 ") {
		t.Fatalf("incremental body reads = %q, want the new message's header and body", lines)
	}

	// A due reconcile sweeps the flags without reading a body.
	previous := verifyIntervalWithoutModSeq
	verifyIntervalWithoutModSeq = 0
	t.Cleanup(func() { verifyIntervalWithoutModSeq = previous })
	counter.reset()
	sweep, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncReconcile, Cursor: page.NextCursor, PageSize: 100, Membership: membershipOf(rawIDs(uidRange(1, 25)))})
	if err != nil {
		t.Fatal(err)
	}
	if lines := counter.matching("BODY"); len(lines) != 0 {
		t.Fatalf("flag sweep read bodies: %q", lines)
	}
	kinds := changesByKind(sweep.Changes)
	if len(kinds) != 1 || len(kinds[ChangeMetadata]) != 25 || sweep.HasMore {
		t.Fatalf("flag sweep = %v more=%t, want 25 flag rows", kinds, sweep.HasMore)
	}
	for _, change := range sweep.Changes {
		flagged := change.Ref.RawID == "3"
		if (len(change.Flags) == 1 && change.Flags[0] == FlagFlagged) != flagged {
			t.Fatalf("flag row %s = %v", change.Ref.RawID, change.Flags)
		}
	}
	t.Logf("flag sweep: %d commands, %d bytes", counter.count(""), counter.bytes())

	// Not due again: nothing is read but the SELECT.
	verifyIntervalWithoutModSeq = previous
	counter.reset()
	quiet, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncReconcile, Cursor: sweep.NextCursor, PageSize: 100, Membership: membershipOf(rawIDs(uidRange(1, 25)))})
	if err != nil || len(quiet.Changes) != 0 || counter.count("") != 1 {
		t.Fatalf("quiet reconcile = %d changes, %d commands, %v; want one SELECT", len(quiet.Changes), counter.count(""), err)
	}
}

// New mail is found newest first: a page of a backlog starts at the highest
// UID, and mail that arrives in the middle of the sweep comes next.
func TestSteadySyncReadsNewMailNewestFirst(t *testing.T) {
	server := newSteadyServer(t, true, false)
	server.add(10, 100)
	session, mailbox := server.open(t)
	cursor, _ := syncToEnd(t, session, SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 100})
	server.add(5, 100)
	request := SyncRequest{Mailbox: mailbox, Mode: SyncIncremental, Cursor: cursor, PageSize: 2}
	var order [][]string
	for index := 0; index < 5; index++ {
		page, err := session.Synchronize(context.Background(), request)
		if err != nil {
			t.Fatal(err)
		}
		order = append(order, changesByKind(page.Changes)[ChangeUpsert])
		if index == 0 {
			server.add(1, 100)
		}
		request.Cursor = page.NextCursor
		if !page.HasMore {
			break
		}
	}
	want := [][]string{{"15", "14"}, {"16", "13"}, {"12", "11"}}
	if !reflect.DeepEqual(order, want) {
		t.Fatalf("new mail order = %v, want %v", order, want)
	}
	validity, last, err := ParseCursor(request.Cursor, ProviderGeneric, mailbox)
	if err != nil || validity != 9 || last != 16 {
		t.Fatalf("cursor after the sweep = %d/%d, %v", validity, last, err)
	}
}

// A stray EXPUNGE (another client's) inside the flag sweep's answer doesn't
// fail the read: UIDs don't move, so every row it answered still counts
// (imap-transcripts `stray-expunge-during-flag-read-keeps-the-page`; the apps'
// one-command flags read ignores it too).
func TestSteadyReconcileFlagSweepSurvivesAStrayExpunge(t *testing.T) {
	server := newSteadyServer(t, false, false)
	server.add(6, 100)
	session, mailbox := server.open(t)
	cursor, _ := syncToEnd(t, session, SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 100})
	server.setFlags(2, "\\Flagged")
	server.mu.Lock()
	server.strayExpunge = true
	server.mu.Unlock()
	previous := verifyIntervalWithoutModSeq
	verifyIntervalWithoutModSeq = 0
	t.Cleanup(func() { verifyIntervalWithoutModSeq = previous })
	server.reset()
	page, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncReconcile, Cursor: cursor, PageSize: 100, Membership: membershipOf(rawIDs(uidRange(1, 6)))})
	if err != nil {
		t.Fatalf("reconcile with a stray EXPUNGE = %v", err)
	}
	commands, _, _, _, _ := server.stats()
	if !slices.ContainsFunc(commands, func(command string) bool { return strings.Contains(command, "(UID FLAGS)") }) {
		t.Fatalf("reconcile read no flags: %q", commands)
	}
	if got := changesByKind(page.Changes)[ChangeMetadata]; len(got) != 6 {
		t.Fatalf("flag sweep rows = %v, want all six", changesByKind(page.Changes))
	}
}

// An expunge shows as a smaller EXISTS than the Node's count; only then is
// the whole membership read, and no body.
func TestSteadyReconcileFindsExpungesByCount(t *testing.T) {
	server := newSteadyServer(t, true, false)
	server.add(20, 100)
	session, mailbox := server.open(t)
	cursor, _ := syncToEnd(t, session, SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 100})
	server.expunge(5)
	server.reset()
	page, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncReconcile, Cursor: cursor, PageSize: 100, Membership: membershipOf(rawIDs(uidRange(1, 20)))})
	if err != nil {
		t.Fatal(err)
	}
	commands, _, _, bodies, _ := server.stats()
	if got := changesByKind(page.Changes); !reflect.DeepEqual(got, map[ChangeKind][]string{ChangeMembershipRemoved: {"5"}}) || len(bodies) != 0 {
		t.Fatalf("reconcile after an expunge = %v, bodies %v, commands %q", got, bodies, commands)
	}
	if commandsNamed(commands, "UID SEARCH ALL") != 1 {
		t.Fatalf("reconcile did not read the membership: %q", commands)
	}
}

// A cursor from before modseqs were kept (production's, at upgrade) sweeps
// every message's flags once on its first reconcile, reads no body, and
// keeps the HIGHESTMODSEQ for every sync after it.
func TestSteadyReconcileMigratesALegacyCursorWithoutBodies(t *testing.T) {
	server := newSteadyServer(t, true, false)
	server.add(30, 2000)
	session, mailbox := server.open(t)
	legacy, err := NewCursor(ProviderGeneric, mailbox, 9, 30)
	if err != nil {
		t.Fatal(err)
	}
	server.setFlags(4, `\Seen`)
	server.reset()
	page, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncReconcile, Cursor: legacy, PageSize: 100, Membership: membershipOf(rawIDs(uidRange(1, 30)))})
	if err != nil {
		t.Fatal(err)
	}
	_, sent, _, bodies, headers := server.stats()
	if kinds := changesByKind(page.Changes); len(kinds) != 1 || len(kinds[ChangeMetadata]) != 30 || len(bodies)+len(headers) != 0 || page.HasMore {
		t.Fatalf("legacy reconcile = %v bodies %v headers %v more=%t", kinds, bodies, headers, page.HasMore)
	}
	t.Logf("legacy flag sweep of 30 messages: %d bytes", sent)
	checkpoint, _, err := parseCursorCheckpoint(page.NextCursor, ProviderGeneric, mailbox)
	if err != nil || checkpoint.ModSeq == 0 || checkpoint.FlagPass != 0 {
		t.Fatalf("migrated cursor = %#v, %v", checkpoint, err)
	}
	server.reset()
	quiet, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncIncremental, Cursor: page.NextCursor, PageSize: 100})
	if commands, _, _, _, _ := server.stats(); err != nil || len(quiet.Changes) != 0 || len(commands) != 1 {
		t.Fatalf("incremental after migration = %d changes, commands %q, %v", len(quiet.Changes), commands, err)
	}
}

// A server that advertises CONDSTORE but refuses SELECT's CONDSTORE
// parameter is synced without modseqs: the refusal costs one command, once.
func TestSteadySyncFallsBackWhenCondstoreSelectIsRefused(t *testing.T) {
	server := newSteadyServer(t, true, false)
	server.refuseCondstoreSelect = true
	server.add(5, 100)
	session, mailbox := server.open(t)
	cursor, _ := syncToEnd(t, session, SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 100})
	server.add(1, 100)
	page, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncIncremental, Cursor: cursor, PageSize: 100})
	if err != nil || !reflect.DeepEqual(changesByKind(page.Changes), map[ChangeKind][]string{ChangeUpsert: {"6"}}) {
		t.Fatalf("incremental after a refused CONDSTORE SELECT = %v, %v", changesByKind(page.Changes), err)
	}
	commands, _, _, _, _ := server.stats()
	if refused := commandsNamed(commands, `SELECT "INBOX" (CONDSTORE)`); refused != 1 {
		t.Fatalf("CONDSTORE SELECT tried %d times, want once: %q", refused, commands)
	}
}

// A session caches part descriptors for its most recently synced messages
// only: a first sync of any size holds at most partDescriptorCacheMessages,
// the newest, and an older message's part still opens by reading its
// BODYSTRUCTURE again.
func TestPartDescriptorCacheKeepsTheNewestMessagesOnly(t *testing.T) {
	const messages = partDescriptorCacheMessages + 44
	server := newSteadyServer(t, true, false)
	server.add(messages, 100)
	opened, mailbox := server.open(t)
	syncToEnd(t, opened, SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 100})
	runtime := opened.(*session).runtime.(*liveRuntime)
	runtime.mu.Lock()
	cached, order := len(runtime.partDescriptors), len(runtime.partDescriptorOrder)
	_, newest := runtime.partDescriptors[ProviderMessageRef{Mailbox: mailbox, RawID: strconv.Itoa(messages)}]
	_, oldest := runtime.partDescriptors[ProviderMessageRef{Mailbox: mailbox, RawID: "1"}]
	runtime.mu.Unlock()
	if cached != partDescriptorCacheMessages || order != cached || oldest {
		t.Fatalf("descriptor cache = %d messages (%d in order), oldest cached %t; want %d", cached, order, oldest, partDescriptorCacheMessages)
	}
	if !newest {
		t.Fatal("the newest message's descriptors were not cached")
	}
}

// A session that synced nothing for partDescriptorIdleRelease drops its
// descriptor cache at its next wait; a part opened after that still reads.
func TestPartDescriptorCacheIsReleasedWhenTheSessionIsIdle(t *testing.T) {
	server := newSteadyServer(t, true, false)
	server.add(5, 100)
	opened, mailbox := server.open(t)
	cursor, _ := syncToEnd(t, opened, SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 100})
	runtime := opened.(*session).runtime.(*liveRuntime)
	cached := func() int {
		runtime.mu.Lock()
		defer runtime.mu.Unlock()
		return len(runtime.partDescriptors)
	}
	check := ChangeRequest{Mailbox: mailbox, Cursor: cursor, MaximumWait: 3 * time.Second, Check: true}
	clock := time.Now()
	runtime.mu.Lock()
	runtime.now = func() time.Time { return clock }
	runtime.partDescriptorsAt = clock
	runtime.mu.Unlock()
	if _, err := opened.WaitForChange(context.Background(), check); err != nil {
		t.Fatalf("WaitForChange() = %v", err)
	}
	if got := cached(); got != 5 {
		t.Fatalf("descriptor cache after a wait right after the sync = %d messages, want 5", got)
	}
	runtime.mu.Lock()
	runtime.now = func() time.Time { return clock.Add(partDescriptorIdleRelease) }
	runtime.mu.Unlock()
	if _, err := opened.WaitForChange(context.Background(), check); err != nil {
		t.Fatalf("WaitForChange() = %v", err)
	}
	runtime.mu.Lock()
	released := runtime.partDescriptors == nil && runtime.partDescriptorOrder == nil
	runtime.mu.Unlock()
	if !released {
		t.Fatalf("descriptor cache after %s idle = %d messages, want it released", partDescriptorIdleRelease, cached())
	}
}

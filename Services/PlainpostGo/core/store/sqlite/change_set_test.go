package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// Client-runtime B1: change entries name the accounts and threads they touched, an entry over the bound overflows,
// and ChangeSetSince reduces the log by ID. The reduction's rules are pinned through the ABI by
// Protocol/core-api-v1/fixtures/calls-changes.json (core/ffi's TestVectorCoreAPICalls); here: the real writers'
// entries, the bound's edge, and G6 (no full scan; a 50-message entry and set within 2 ms).

func appendInTx(t testing.TB, db *DB, kind string, ids []string) store.Change {
	t.Helper()
	var seq int64
	if err := db.Update(context.Background(), func(tx *sql.Tx) error {
		var err error
		seq, err = AppendChange(context.Background(), tx, kind, ids)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	changes, err := db.ChangesSince(context.Background(), seq-1, 1)
	if err != nil || len(changes) != 1 {
		t.Fatalf("entry %d: %v %v", seq, changes, err)
	}
	return changes[0]
}

func TestChangeEntryOverTheBoundOverflows(t *testing.T) {
	db := openStore(t, t.TempDir(), store.Writer)
	if _, err := db.SeedChanges(context.Background(), []SeedMessage{{ID: "id-1", AccountID: "acc", ThreadID: "t1"}}, nil); err != nil {
		t.Fatal(err)
	}
	ids := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("id-%d", i+1)
		}
		return out
	}
	at := appendInTx(t, db, store.ChangeMailboxChanged, ids(store.ChangeIDsBound))
	if at.Overflow || len(at.IDs) != store.ChangeIDsBound || !reflect.DeepEqual(at.AccountIDs, []string{"acc"}) ||
		!reflect.DeepEqual(at.ThreadIDs, []string{"t1"}) {
		t.Errorf("at the bound: overflow %v, %d ids, accounts %v, threads %v", at.Overflow, len(at.IDs), at.AccountIDs, at.ThreadIDs)
	}
	over := appendInTx(t, db, store.ChangeMailboxChanged, ids(store.ChangeIDsBound+1))
	if !over.Overflow || len(over.IDs) != 0 || over.AccountIDs != nil || over.ThreadIDs != nil {
		t.Errorf("over the bound: %+v", over)
	}
}

// TestSyncPageEntriesNameTheirAccountsAndThreads: a device sync page's entries carry the page's account and its
// messages' threads; a rethread its old and new thread.
func TestSyncPageEntriesNameTheirAccountsAndThreads(t *testing.T) {
	db := openStore(t, t.TempDir(), store.Writer)
	a := threadMessage(1, "<a@x>", "", nil, "ann@example.com")
	c := threadMessage(3, "<c@x>", "<b@x>", []string{"<b@x>"}, "carol@example.com")
	commitThreadPage(t, db, a, c)
	changes, err := db.ChangesSince(context.Background(), 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var page *store.Change
	for i := range changes {
		if changes[i].Kind == store.ChangeMailboxChanged {
			page = &changes[i]
		}
	}
	threads := uniqueSorted([]string{threadOfMessage(t, db, a.ID), threadOfMessage(t, db, c.ID)})
	if page == nil || !reflect.DeepEqual(page.AccountIDs, []string{threadAccount}) || !reflect.DeepEqual(page.ThreadIDs, threads) {
		t.Fatalf("page entry %+v, want account %s and threads %v", page, threadAccount, threads)
	}

	// b arrives: c (a reply to b) joins b's thread, which a rethreaded entry logs with both threads.
	old := threadOfMessage(t, db, c.ID)
	before := changes[len(changes)-1].Seq
	commitThreadPage(t, db, threadMessage(2, "<b@x>", "<a@x>", []string{"<a@x>"}, "bob@example.com"))
	changes, err = db.ChangesSince(context.Background(), before, 100)
	if err != nil {
		t.Fatal(err)
	}
	moved := false
	for _, change := range changes {
		if change.Kind == store.ChangeRethreaded && slices.Contains(change.IDs, c.ID) {
			moved = true
			want := uniqueSorted([]string{old, threadOfMessage(t, db, c.ID)})
			if !reflect.DeepEqual(change.ThreadIDs, want) || !reflect.DeepEqual(change.AccountIDs, []string{threadAccount}) {
				t.Errorf("rethread %+v, want threads %v", change, want)
			}
		}
	}
	if !moved {
		t.Fatalf("no rethread of %s in %+v", c.ID, changes)
	}

	// The set names the moved message's conversation; its old one is gone with its thread row (no account then).
	set, err := db.ChangeSetSince(context.Background(), before, 100)
	if err != nil {
		t.Fatal(err)
	}
	gone := store.ChangedConversation{ThreadID: old, Removed: true}
	if !slices.Contains(set.Conversations, gone) {
		t.Errorf("conversations %+v lack the emptied %s", set.Conversations, old)
	}
}

// TestJournalWritesLogIntentChanged: every journal write logs intentChanged with its operation IDs beside the mailbox
// entry, both with the row's account and its message's thread.
func TestJournalWritesLogIntentChanged(t *testing.T) {
	db := openStore(t, t.TempDir(), store.Writer)
	if _, err := db.SeedChanges(context.Background(), []SeedMessage{{ID: "m1", AccountID: "acc", ThreadID: "t1"}}, nil); err != nil {
		t.Fatal(err)
	}
	journalOne(t, db, 1, MailIntentMarkRead, 10)
	mustJournal(t, db, "RefuseUnroutedMailIntent", map[string]any{"operationID": jOpID(1), "now": 11})
	var intents []store.Change
	for _, change := range changeKinds(t, db) {
		switch change.Kind {
		case ChangeIntentChanged:
			intents = append(intents, change)
		case ChangeMailbox:
			if !reflect.DeepEqual(change.AccountIDs, []string{"acc"}) || !reflect.DeepEqual(change.ThreadIDs, []string{"t1"}) {
				t.Errorf("mailbox entry %+v", change)
			}
		}
	}
	if len(intents) != 2 {
		t.Fatalf("intentChanged entries %+v, want one per write", intents)
	}
	for _, change := range intents {
		if !reflect.DeepEqual(change.IDs, []string{jOpID(1)}) || !reflect.DeepEqual(change.AccountIDs, []string{"acc"}) ||
			!reflect.DeepEqual(change.ThreadIDs, []string{"t1"}) {
			t.Errorf("intentChanged %+v", change)
		}
	}
	set, err := db.ChangeSetSince(context.Background(), 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(set.Intents, []string{jOpID(1)}) || len(set.Unnamed) != 0 {
		t.Errorf("set intents %v, unnamed %v", set.Intents, set.Unnamed)
	}
}

func TestSourceAndDraftEntriesNameTheirAccounts(t *testing.T) {
	db := openStore(t, t.TempDir(), store.Writer)
	ctx := context.Background()
	if err := db.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO drafts (id, payload_json, owner_account_id, ownership_kind) VALUES ('d1', '{}', 'acc-d', 'account')`); err != nil {
			return err
		}
		if _, err := AppendChange(ctx, tx, ChangeDraftSaved, []string{"d1", "d-gone"}); err != nil {
			return err
		}
		_, err := AppendSourceChange(ctx, tx, store.SourceChange{Account: "acc-s", To: "direct", Generation: 1})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	changes, err := db.ChangesSince(ctx, 0, 10)
	if err != nil || len(changes) != 2 {
		t.Fatalf("%v %v", changes, err)
	}
	if !reflect.DeepEqual(changes[0].AccountIDs, []string{"acc-d"}) || changes[0].ThreadIDs != nil {
		t.Errorf("draft entry %+v", changes[0])
	}
	if !reflect.DeepEqual(changes[1].AccountIDs, []string{"acc-s"}) {
		t.Errorf("source entry %+v", changes[1])
	}
	set, err := db.ChangeSetSince(ctx, 0, 10)
	if err != nil || !reflect.DeepEqual(set.Accounts, []string{"acc-s"}) || !reflect.DeepEqual(set.Drafts, []string{"d-gone", "d1"}) {
		t.Errorf("set %+v %v", set, err)
	}
}

// TestChangeSetOverItsBoundUnnamesTheMailbox: a set naming more than ChangeSetIDsBound messages names none.
func TestChangeSetOverItsBoundUnnamesTheMailbox(t *testing.T) {
	db := openStore(t, t.TempDir(), store.Writer)
	var changes []SeedChange
	for n := 0; n*store.ChangeIDsBound <= store.ChangeSetIDsBound; n++ {
		ids := make([]string, store.ChangeIDsBound)
		for i := range ids {
			ids[i] = fmt.Sprintf("m-%d-%d", n, i)
		}
		changes = append(changes, SeedChange{Kind: store.ChangeMailboxChanged, IDs: ids, Created: 1})
	}
	if _, err := db.SeedChanges(context.Background(), nil, changes); err != nil {
		t.Fatal(err)
	}
	set, err := db.ChangeSetSince(context.Background(), 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(set.Messages) != 0 || len(set.Conversations) != 0 || !reflect.DeepEqual(set.Unnamed, []string{store.ScopeMailbox}) {
		t.Errorf("%d messages, %d conversations, unnamed %v", len(set.Messages), len(set.Conversations), set.Unnamed)
	}
}

// changeLogScans are the tables G6 forbids a full scan of in the change log's statements.
var changeLogScans = regexp.MustCompile(`^SCAN (messages|m|threads|t|mail_intent_journal|i|drafts|d|core_changes)\b`)

// TestChangeLogUsesItsIndexes is G6's "no full scan": changeTouches' statements walk their tables' primary keys, and
// every statement of ChangeSetSince the primary keys and messages_thread_id.
func TestChangeLogUsesItsIndexes(t *testing.T) {
	requireSQLite(t)
	db := scaleStore(t)
	ids := scaleIDs(50)
	check := func(name, query string, args ...any) {
		for _, step := range explain(t, db, query, args) {
			if changeLogScans.MatchString(step) {
				t.Errorf("%s: %q in the plan of:\n%s", name, step, query)
			}
		}
	}
	for name, query := range map[string]string{"messages": touchedByMessages, "drafts": touchedByDrafts, "operations": touchedByOperations} {
		check("touched by "+name, query, jsonList(ids))
	}
	last, err := db.SeedChanges(context.Background(), nil, []SeedChange{{Kind: store.ChangeMailboxChanged, IDs: ids, Created: 1}})
	if err != nil {
		t.Fatal(err)
	}
	// Explained after the read: its transaction holds the pool's connection while it runs.
	type traced struct {
		query string
		args  []any
	}
	var statements []traced
	db.trace = func(query string, args []any) { statements = append(statements, traced{query, args}) }
	set, err := db.ChangeSetSince(context.Background(), last-1, 1)
	db.trace = nil
	if err != nil {
		t.Fatal(err)
	}
	if len(statements) < 4 || len(set.Messages) != 50 || len(set.Conversations) == 0 {
		t.Fatalf("%d statements traced; %d messages, %d conversations", len(statements), len(set.Messages), len(set.Conversations))
	}
	for _, s := range statements {
		check("ChangeSetSince", s.query, s.args...)
	}
}

// scaleIDs are n of the scale store's messages, spread over it.
func scaleIDs(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("msg_%05d", i*(scaleMessages/n))
	}
	return ids
}

var errRollBack = errors.New("roll back")

// appendTiming is the median of 21 appends of kind over ids in a transaction that is rolled back (the commit's
// fsync is the change's own cost, not the entry's).
func appendTiming(t testing.TB, db *DB, kind string, ids []string) time.Duration {
	t.Helper()
	var samples []time.Duration
	for range 21 {
		err := db.Update(context.Background(), func(tx *sql.Tx) error {
			start := time.Now()
			if _, err := AppendChange(context.Background(), tx, kind, ids); err != nil {
				return err
			}
			samples = append(samples, time.Since(start))
			return errRollBack
		})
		if !errors.Is(err, errRollBack) {
			t.Fatal(err)
		}
	}
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	return samples[len(samples)/2]
}

// TestChangeLogTiming is G6 per call over the 10,000-message store: a 50-message entry appends, and a set naming 50
// messages reads, within 2 ms (median of 21); it logs what the account and thread lookups add to an append of the
// same size. Under -race the times mean nothing, so it skips.
func TestChangeLogTiming(t *testing.T) {
	requireSQLite(t)
	if raceEnabled {
		t.Skip("timing is meaningless under -race; run without it: go test -tags \"libsqlite3 sqlite_omit_load_extension\" -run TestChangeLogTiming ./core/store/sqlite")
	}
	db := scaleStore(t)
	const budget = 2 * time.Millisecond
	ids := scaleIDs(50)
	plain := appendTiming(t, db, "unlookedUp", ids)
	named := appendTiming(t, db, store.ChangeMailboxChanged, ids)
	last, err := db.SeedChanges(context.Background(), nil, []SeedChange{{Kind: store.ChangeMailboxChanged, IDs: ids, Created: 1}})
	if err != nil {
		t.Fatal(err)
	}
	var samples []time.Duration
	for range 21 {
		start := time.Now()
		if _, err := db.ChangeSetSince(context.Background(), last-1, 1); err != nil {
			t.Fatal(err)
		}
		samples = append(samples, time.Since(start))
	}
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	read := samples[len(samples)/2]
	t.Logf("G6: append of 50 message ids %v (%v without the lookups); ChangeSetSince naming 50 messages %v", named, plain, read)
	if named > budget || read > budget {
		t.Errorf("over G6's %v: append %v, set %v", budget, named, read)
	}
}

// BenchmarkChangeLog is B1's append cost (G6): an entry of n ids of each kind class over the 10,000-message store,
// against an entry of a kind that looks nothing up, and ChangeSetSince over one entry of n messages.
func BenchmarkChangeLog(b *testing.B) {
	db := scaleStore(b)
	for _, n := range []int{1, 50, 500} {
		ids := scaleIDs(n)
		for _, kind := range []string{"unlookedUp", store.ChangeMailboxChanged, ChangeIntentChanged} {
			b.Run(fmt.Sprintf("append/%s/%d", kind, n), func(b *testing.B) {
				for range b.N {
					err := db.Update(context.Background(), func(tx *sql.Tx) error {
						if _, err := AppendChange(context.Background(), tx, kind, ids); err != nil {
							return err
						}
						return errRollBack
					})
					if !errors.Is(err, errRollBack) {
						b.Fatal(err)
					}
				}
			})
		}
	}
	b.Run("append/overflow/5000", func(b *testing.B) {
		ids := scaleIDs(5000)
		for range b.N {
			_ = db.Update(context.Background(), func(tx *sql.Tx) error {
				if _, err := AppendChange(context.Background(), tx, store.ChangeMailboxChanged, ids); err != nil {
					b.Fatal(err)
				}
				return errRollBack
			})
		}
	})
	for _, n := range []int{50, 500} {
		b.Run(fmt.Sprintf("set/%d", n), func(b *testing.B) {
			last, err := db.SeedChanges(context.Background(), nil, []SeedChange{{Kind: store.ChangeMailboxChanged, IDs: scaleIDs(n), Created: 1}})
			if err != nil {
				b.Fatal(err)
			}
			b.ResetTimer()
			for range b.N {
				set, err := db.ChangeSetSince(context.Background(), last-1, 1)
				if err != nil || len(set.Messages) != n {
					b.Fatalf("%d messages, %v", len(set.Messages), err)
				}
			}
		})
	}
}

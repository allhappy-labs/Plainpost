package device

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail/identity"
	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// R4 go-core 1: Checkpoint waits while begin keeps adding. With a sync.WaitGroup this panicked ("WaitGroup is
// reused before previous Wait has returned"); the run counter must take it.
func TestCheckpointRacesBeginWithoutPanic(t *testing.T) {
	e := New(Config{})
	defer e.Close()
	stop := make(chan struct{})
	var workers sync.WaitGroup
	for range 8 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				_, done, err := e.begin(context.Background())
				if err != nil {
					t.Error(err)
					return
				}
				done()
				_, done, err = e.beginCommit(context.Background())
				if err != nil {
					t.Error(err)
					return
				}
				done()
			}
		}()
	}
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		e.Checkpoint(time.Millisecond)
		e.Checkpoint(0)
	}
	close(stop)
	workers.Wait()
	if !e.Checkpoint(time.Second) {
		t.Fatal("Checkpoint timed out with nothing running")
	}
}

// R4 go-core 2: a Checkpoint stops passes, never the user's commits, and doesn't wait for them.
func TestCheckpointLeavesCommitsRunning(t *testing.T) {
	e := New(Config{})
	defer e.Close()
	pass, passDone, err := e.begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	commit, commitDone, err := e.beginCommit(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		<-pass.Done()
		passDone()
	}()
	if !e.Checkpoint(time.Second) {
		t.Fatal("Checkpoint waited on a commit")
	}
	if !errors.Is(context.Cause(pass), ErrCheckpointed) {
		t.Fatalf("pass cause = %v", context.Cause(pass))
	}
	if commit.Err() != nil {
		t.Fatalf("Checkpoint cancelled a commit: %v", context.Cause(commit))
	}
	commitDone()
	// Close still ends commits.
	commit, commitDone, err = e.beginCommit(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	closed := make(chan struct{})
	go func() { e.Close(); close(closed) }()
	<-commit.Done()
	if !errors.Is(context.Cause(commit), ErrClosed) {
		t.Fatalf("commit cause = %v", context.Cause(commit))
	}
	commitDone()
	<-closed
}

// R4 go-core 3: a read pushed while offline for longer than its attempts last (4+8+16+32 s) fails, and is pushed
// again once the server is back, instead of the intent overriding the server's \Seen for good.
func TestSeenPushedOfflineIsRetriedWhenOnline(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<off@example.test>", "a@example.test", "Offline", "x")), Condstore: true}, nil)
	id := identity.CanonicalMessageID(testAccount, "<off@example.test>")
	var clockMu sync.Mutex
	now := time.Now()
	clock := func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return now }
	advance := func(d time.Duration) { clockMu.Lock(); now = now.Add(d); clockMu.Unlock() }
	runner := New(Config{Store: f.store, Accounts: f.accounts, Now: clock})
	t.Cleanup(runner.Close)

	f.server.SetDown(true)
	if _, err := runner.PerformAction(context.Background(), ActionRequest{AccountID: testAccount, MessageID: id, Action: ActionMarkRead}); err != nil {
		t.Fatal(err)
	}
	for range 10 {
		runner.RunJournal()
		advance(2 * time.Minute)
	}
	if n := f.count(`SELECT count(*) FROM core_mutations WHERE kind = 'seen' AND state = 'failed'`); n != 1 {
		t.Fatalf("failed seen jobs = %d, want 1 (states %v)", n, f.rows(`SELECT state, attempt FROM core_mutations`))
	}
	if n := f.count(`SELECT count(*) FROM message_seen_intents WHERE message_id = ?`, id); n != 1 {
		t.Fatal("intent dropped")
	}

	// Online again: the next pass queues it again (the same row), and the journal pushes it.
	f.server.SetDown(false)
	if err := runner.enqueuePending(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	runner.RunJournal()
	if !slices.Contains(serverFlags(f, "INBOX", "<off@example.test>"), `\Seen`) {
		t.Fatalf("server flags %v", serverFlags(f, "INBOX", "<off@example.test>"))
	}
	if n := f.count(`SELECT count(*) FROM core_mutations WHERE kind = 'seen'`); n != 1 {
		t.Fatalf("seen rows = %d, want the one row reused", n)
	}
	if n := f.count(`SELECT count(*) FROM core_mutations WHERE kind = 'seen' AND state = 'completed'`); n != 1 {
		t.Fatal("seen job not completed")
	}
	// A completed push isn't queued again.
	if err := runner.enqueuePending(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM core_mutations WHERE kind = 'seen' AND state = 'queued'`); n != 0 {
		t.Fatal("a completed push was queued again")
	}
}

// R4 go-core 5: an action a crash left running, re-run by the journal, that hits a transient error is retried
// (up to its attempts), not failed on the first try.
func TestRecoveredActionIsRetriedAfterATransientError(t *testing.T) {
	f := actionFixture(t, providertest.Options{Mailboxes: inboxOf(rawMessage("<retry@example.test>", "a@example.test", "x", "x"))}, nil)
	id := identity.CanonicalMessageID(testAccount, "<retry@example.test>")
	payload := `{"accountID":"` + testAccount + `","messageID":"` + id + `","action":"archive"}`
	if _, _, err := f.store.EnqueueMutation(context.Background(), sqlite.Mutation{Kind: sqlite.MutationAction, AccountID: testAccount, MessageID: id,
		IdempotencyKey: "action:crashed", PayloadJSON: payload, State: sqlite.MutationRunning, MaxAttempts: 2}, false); err != nil {
		t.Fatal(err)
	}
	var clockMu sync.Mutex
	now := time.Now()
	clock := func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return now }
	restarted := New(Config{Store: f.store, Accounts: f.accounts, Now: clock})
	t.Cleanup(restarted.Close)
	f.server.SetDown(true)
	if err := restarted.StartJournal(context.Background()); err != nil {
		t.Fatal(err)
	}
	restarted.Checkpoint(time.Second) // the loop stays out of the way: the test drives the journal
	restarted.RunJournal()
	if state := f.rows(`SELECT state FROM core_mutations WHERE idempotency_key = 'action:crashed'`)[0]["state"]; state != "queued" {
		t.Fatalf("after a transient failure the row is %v, want queued", state)
	}
	f.server.SetDown(false)
	clockMu.Lock()
	now = now.Add(time.Minute)
	clockMu.Unlock()
	restarted.RunJournal()
	if serverHas(f, "Archive", "<retry@example.test>") != 1 {
		t.Fatal("the retried archive didn't reach the server")
	}
	if n := f.count(`SELECT count(*) FROM core_mutations WHERE idempotency_key = 'action:crashed' AND state = 'completed'`); n != 1 {
		t.Fatalf("row %v", f.rows(`SELECT state, attempt, last_error FROM core_mutations WHERE idempotency_key = 'action:crashed'`))
	}
}

// R4 M7: after a reset that wiped the caches, the re-imported Inbox (mail that arrived before the reset) doesn't
// run the current rules or alert; mail that arrives afterwards does both.
func TestAResetStoreDoesntRunRulesOnReimportedMail(t *testing.T) {
	old := providertest.Message{Raw: rawMessage("<old-news@example.test>", "news@example.test", "Old", "o"), InternalDate: time.Now().Add(-time.Hour)}
	f := newFixture(t, defaultMailboxes([]providertest.Message{old}, nil))
	dir := t.TempDir()
	first, err := sqlite.Open(context.Background(), dir, store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	_ = first.Close()
	reset, err := sqlite.OpenWriterReset(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reset.Close() })
	events := &recorder{}
	engine := New(Config{Store: reset, Accounts: f.accounts, Events: events.events()})
	t.Cleanup(engine.Close)
	setRules(t, reset, []rules.Rule{{Kind: rules.RecordKind, ID: "rule-1", Name: "Read news", IsEnabled: true,
		Scope:      rules.Scope{Type: "allAccounts"},
		Conditions: []rules.Condition{{ID: "c1", Field: "from", Operator: "emailIs", Value: "news@example.test"}},
		Actions:    []rules.Action{rules.ActionMarkAsRead}}})
	if err := engine.SyncNow(context.Background(), Request{AccountID: testAccount}); err != nil {
		t.Fatal(err)
	}
	rows := func(query string, args ...any) []map[string]any {
		out, err := reset.DumpRows(context.Background(), query, args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	oldID := identity.CanonicalMessageID(testAccount, "<old-news@example.test>")
	if len(rows(`SELECT 1 FROM messages WHERE id = ?`, oldID)) != 1 {
		t.Fatal("the old message wasn't re-imported")
	}
	if got := rows(`SELECT count(*) AS n FROM mail_rule_message_actions`)[0]["n"]; got != int64(0) {
		t.Fatalf("rules ran on re-imported mail: %d actions", got)
	}
	f.server.Deliver("INBOX", rawMessage("<new-news@example.test>", "news@example.test", "New", "n"))
	if err := engine.SyncNow(context.Background(), Request{AccountID: testAccount, Trigger: TriggerChange}); err != nil {
		t.Fatal(err)
	}
	newID := identity.CanonicalMessageID(testAccount, "<new-news@example.test>")
	if got := rows(`SELECT count(*) AS n FROM mail_rule_message_actions WHERE message_id = ?`, newID)[0]["n"]; got != int64(1) {
		t.Fatalf("the rule didn't run on new mail: %d actions", got)
	}
	events.mu.Lock()
	defer events.mu.Unlock()
	if len(events.newMail) != 1 || !slices.Equal(events.newMail[0], []string{newID}) {
		t.Fatalf("alerts %v, want only the new message", events.newMail)
	}
}

// R4 swift-parity M5: an account that joined its Sync Node while a pass ran gets no more Direct writes: each sync
// write checks the source in its transaction, and the pass stops quietly.
func TestASyncWriteRefusesAnAccountThatLeftDirect(t *testing.T) {
	f := newFixture(t, defaultMailboxes([]providertest.Message{{Raw: rawMessage("<first@example.test>", "a@example.test", "First", "x")}}, nil))
	f.sync(Request{})
	logical := strings.Repeat("a", 43)
	if err := f.store.ExecForTest(context.Background(), `INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id,
        provider_identity, generation, mode_changed_at) VALUES (?, 'node_backed', 'node', 'node-1', ?, 'imap:me', 1, 0)`, testAccount, logical); err != nil {
		t.Fatal(err)
	}
	f.server.Deliver("INBOX", rawMessage("<after@example.test>", "a@example.test", "After", "y"))
	if err := f.engine.SyncNow(context.Background(), Request{AccountID: testAccount, Trigger: TriggerChange}); err != nil {
		t.Fatalf("SyncNow = %v, want a quiet stop", err)
	}
	if n := f.count(`SELECT count(*) FROM messages WHERE id = ?`, identity.CanonicalMessageID(testAccount, "<after@example.test>")); n != 0 {
		t.Fatal("a Direct page was written into a Node-backed account")
	}
	f.events.mu.Lock()
	last := f.events.states[len(f.events.states)-1]
	f.events.mu.Unlock()
	if last.Phase != "stopped" {
		t.Fatalf("last state %+v, want stopped", last)
	}
	// Direct again (fallback mode runs Direct sync): the next pass writes.
	if err := f.store.ExecForTest(context.Background(), `UPDATE account_mail_sources SET mode = 'fallback', generation = 2 WHERE account_id = ?`, testAccount); err != nil {
		t.Fatal(err)
	}
	f.sync(Request{Trigger: TriggerChange})
	if n := f.count(`SELECT count(*) FROM messages WHERE id = ?`, identity.CanonicalMessageID(testAccount, "<after@example.test>")); n != 1 {
		t.Fatal("fallback mode didn't sync")
	}
}

package postgres

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type recordingHook struct {
	name     string
	seen     [][]ingest.InboundMessage
	suppress bool
	err      error
	write    bool
	// writeValid inserts a valid suppression row and then returns err (or nil).
	writeValid bool
	// failFirst is returned by the first call only (after any writes).
	failFirst error
	panics    bool
	calls     int
}

func (h *recordingHook) Name() string { return h.name }
func (h *recordingHook) OnInbound(ctx context.Context, tx ingest.Tx, msgs []ingest.InboundMessage) (ingest.Effects, error) {
	h.seen = append(h.seen, msgs)
	h.calls++
	if h.panics {
		panic("hook bug")
	}
	if h.writeValid {
		for _, m := range msgs {
			if _, err := tx.Exec(ctx, "INSERT INTO node_ingest_notification_suppressions(account_id,message_id,hook) VALUES($1,$2,$3)", m.AccountID, m.MessageID, h.name); err != nil {
				return ingest.Effects{}, err
			}
		}
	}
	if h.failFirst != nil && h.calls == 1 {
		return ingest.Effects{}, h.failFirst
	}
	if h.write {
		if _, err := tx.Exec(ctx, "INSERT INTO node_ingest_notification_suppressions(account_id,message_id,hook) VALUES($1,'x','')", msgs[0].AccountID); err != nil {
			return ingest.Effects{}, err // violates the hook CHECK: a SQL error inside the savepoint
		}
	}
	if h.err != nil {
		return ingest.Effects{}, h.err
	}
	effects := ingest.Effects{SuppressNotification: map[string]bool{}}
	if h.suppress {
		for _, m := range msgs {
			effects.SuppressNotification[m.MessageID] = true
		}
	}
	return effects, nil
}

func ingestFixture(t *testing.T, hooks ...ingest.Hook) (*Repository, identity.LogicalMailboxID) {
	t.Helper()
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureProviderMailboxRole(ctx, liveAccount, logical, "inbox", 1, provider.SpecialUseInbox); err != nil {
		t.Fatal(err)
	}
	baseline := testDelta(logical, 1, "m0", "t0", "r0", "zero", 0)
	baseline.BaselineComplete = true
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, baseline); err != nil {
		t.Fatal(err)
	}
	registry := ingest.NewRegistry()
	for _, hook := range hooks {
		registry.Register(hook)
	}
	repository.SetIngestRegistry(registry)
	return repository, logical
}

func TestLiveIngestHooksSeeNewInboxMailAndCanSuppressItsPush(t *testing.T) {
	hook := &recordingHook{name: "rules", suppress: true}
	repository, logical := ingestFixture(t, hook)
	ctx := context.Background()
	committed, err := repository.CommitProjectionDelta(ctx, liveAccount, testDelta(logical, 1, "m1", "t1", "r1", "one", 1))
	if err != nil {
		t.Fatal(err)
	}
	if len(hook.seen) != 1 || len(hook.seen[0]) != 1 {
		t.Fatalf("hook saw %v", hook.seen)
	}
	got := hook.seen[0][0]
	if got.MessageID != "m1" || got.ThreadID != "t1" || !got.InInbox || got.From != "sender@example.test" || got.AccountID != liveAccount.String() || got.MailboxID != identity.EncodeLogicalMailboxID(logical) || got.To == nil || got.CC == nil {
		t.Fatalf("inbound = %#v", got)
	}
	_, eligible, err := repository.NotificationContentEvidence(ctx, liveAccount, committed.Changes[0])
	if err != nil || eligible {
		t.Fatalf("a suppressed message must not notify: eligible=%v err=%v", eligible, err)
	}
}

func TestLiveBaselinePagesNeverRunHooks(t *testing.T) {
	hook := &recordingHook{name: "rules"}
	repository, logical := liveRepository(t)
	ctx := context.Background()
	_ = repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1)
	registry := ingest.NewRegistry()
	registry.Register(hook)
	repository.SetIngestRegistry(registry)
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, testDelta(logical, 1, "m1", "t1", "r1", "one", 0)); err != nil {
		t.Fatal(err)
	}
	if len(hook.seen) != 0 {
		t.Fatalf("baseline page ran hooks: %v", hook.seen)
	}
}

func TestLiveFailingIngestHookNeverBlocksTheCommit(t *testing.T) {
	broken := &recordingHook{name: "broken", write: true}
	failing := &recordingHook{name: "failing", err: errors.New("rule decode failed")}
	healthy := &recordingHook{name: "healthy"}
	repository, logical := ingestFixture(t, broken, failing, healthy)
	ctx := context.Background()
	committed, err := repository.CommitProjectionDelta(ctx, liveAccount, testDelta(logical, 1, "m1", "t1", "r1", "one", 1))
	if err != nil {
		t.Fatalf("a failing hook blocked ingest: %v", err)
	}
	if len(healthy.seen) != 1 {
		t.Fatal("a later hook did not run after an earlier one failed")
	}
	_, eligible, err := repository.NotificationContentEvidence(ctx, liveAccount, committed.Changes[0])
	if err != nil || !eligible {
		t.Fatalf("new mail must still notify: eligible=%v err=%v", eligible, err)
	}
}

func TestLiveNewInboxMembershipOfAKnownMessageIsInbound(t *testing.T) {
	hook := &recordingHook{name: "rules"}
	repository, logical := ingestFixture(t, hook)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "all", 1); err != nil {
		t.Fatal(err)
	}
	allMail := testDelta(logical, 1, "m1", "t1", "a1", "one", 0)
	allMail.Provider.ID, allMail.Memberships[0].Provider.ID = "all", "all"
	allMail.BaselineComplete = true
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, allMail); err != nil {
		t.Fatal(err)
	}
	hook.seen = nil
	inboxOnly := testDelta(logical, 1, "m1", "t1", "r1", "one", 1)
	inboxOnly.Messages = nil // the message is already stored; only its Inbox membership is new
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, inboxOnly); err != nil {
		t.Fatal(err)
	}
	if len(hook.seen) != 1 || !hook.seen[0][0].InInbox || hook.seen[0][0].MessageID != "m1" {
		t.Fatalf("hook saw %#v", hook.seen)
	}
}

func TestLiveIngestHookGetsBareStructuredAddresses(t *testing.T) {
	hook := &recordingHook{name: "rules"}
	repository, logical := ingestFixture(t, hook)
	delta := testDelta(logical, 1, "m1", "t1", "r1", "one", 1)
	delta.Messages[0].From = []mail.Address{{DisplayName: "Ada", Mailbox: "ada@example.test"}, {Mailbox: "other@example.test"}}
	delta.Messages[0].To = []mail.Address{{DisplayName: "Me", Mailbox: "me@example.test"}}
	delta.Messages[0].CC = []mail.Address{{Mailbox: "cc@example.test"}}
	if _, err := repository.CommitProjectionDelta(context.Background(), liveAccount, delta); err != nil {
		t.Fatal(err)
	}
	if len(hook.seen) != 1 || len(hook.seen[0]) != 1 {
		t.Fatalf("hook saw %v", hook.seen)
	}
	got := hook.seen[0][0]
	if got.From != "ada@example.test" || len(got.To) != 1 || got.To[0] != "me@example.test" || len(got.CC) != 1 || got.CC[0] != "cc@example.test" {
		t.Fatalf("inbound = %#v", got)
	}
}

// Reply detection (follow-ups) and snooze match by the message's own headers.
func TestLiveIngestHookGetsTheMessageIDInReplyToAndReferences(t *testing.T) {
	hook := &recordingHook{name: "follow_up_replies"}
	repository, logical := ingestFixture(t, hook)
	delta := testDelta(logical, 1, "m1", "t1", "r1", "one", 1)
	delta.Messages[0].RFCMessageID = "<m1@x>"
	delta.Messages[0].InReplyTo = []string{"<p@x>"}
	delta.Messages[0].References = []string{"<root@x>", "<p@x>"}
	plain := testDelta(logical, 1, "m2", "t2", "r2", "two", 2) // no headers at all
	if _, err := repository.CommitProjectionDelta(context.Background(), liveAccount, delta); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.CommitProjectionDelta(context.Background(), liveAccount, plain); err != nil {
		t.Fatal(err)
	}
	if len(hook.seen) != 2 || len(hook.seen[0]) != 1 || len(hook.seen[1]) != 1 {
		t.Fatalf("hook saw %v", hook.seen)
	}
	got := hook.seen[0][0]
	if got.RFCMessageID != "<m1@x>" || fmt.Sprint(got.InReplyTo) != "[<p@x>]" || fmt.Sprint(got.References) != "[<root@x> <p@x>]" {
		t.Fatalf("inbound = %#v", got)
	}
	if bare := hook.seen[1][0]; bare.RFCMessageID != "" || len(bare.InReplyTo) != 0 || len(bare.References) != 0 {
		t.Fatalf("a message without the headers = %#v", bare)
	}
}

// A message in the mailbox's Sent is the user's own: hooks see InSent.
func TestLiveIngestHookSeesWhetherAMessageIsInSent(t *testing.T) {
	hook := &recordingHook{name: "follow_up_replies"}
	repository, logical := ingestFixture(t, hook)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "sent", 1); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureProviderMailboxRole(ctx, liveAccount, logical, "sent", 1, provider.SpecialUseSent); err != nil {
		t.Fatal(err)
	}
	baseline := testDelta(logical, 1, "s0", "ts0", "rs0", "sent zero", 0)
	baseline.Provider.ID, baseline.Memberships[0].Provider.ID, baseline.BaselineComplete = "sent", "sent", true
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, baseline); err != nil {
		t.Fatal(err)
	}
	sent := testDelta(logical, 1, "s1", "ts1", "rs1", "sent one", 1)
	sent.Provider.ID, sent.Memberships[0].Provider.ID = "sent", "sent"
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, sent); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, testDelta(logical, 1, "m1", "t1", "r1", "one", 1)); err != nil {
		t.Fatal(err)
	}
	if len(hook.seen) != 2 || !hook.seen[0][0].InSent || hook.seen[0][0].InInbox || hook.seen[1][0].InSent || !hook.seen[1][0].InInbox {
		t.Fatalf("hook saw %#v", hook.seen)
	}
}

func suppressionRows(t *testing.T, repository *Repository) int {
	t.Helper()
	var count int
	if err := repository.pool.QueryRow(context.Background(), "SELECT count(*) FROM node_ingest_notification_suppressions WHERE account_id=$1", liveAccount.String()).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestLiveHookThatWritesThenFailsLeavesNoSuppressionAndTheMessageStillNotifies(t *testing.T) {
	hook := &recordingHook{name: "rules", writeValid: true, err: errors.New("decode failed")}
	repository, logical := ingestFixture(t, hook)
	ctx := context.Background()
	committed, err := repository.CommitProjectionDelta(ctx, liveAccount, testDelta(logical, 1, "m1", "t1", "r1", "one", 1))
	if err != nil {
		t.Fatal(err)
	}
	if hook.calls != 1 || suppressionRows(t, repository) != 0 {
		t.Fatalf("calls=%d suppression rows=%d, want 1 and 0", hook.calls, suppressionRows(t, repository))
	}
	if _, eligible, err := repository.NotificationContentEvidence(ctx, liveAccount, committed.Changes[0]); err != nil || !eligible {
		t.Fatalf("new mail must still notify: eligible=%v err=%v", eligible, err)
	}
}

func TestLiveHookSerializationFailureRetriesTheWholeCommit(t *testing.T) {
	hook := &recordingHook{name: "rules", writeValid: true, suppress: true, failFirst: &pgconn.PgError{Code: "40001", Message: "could not serialize"}}
	repository, logical := ingestFixture(t, hook)
	ctx := context.Background()
	committed, err := repository.CommitProjectionDelta(ctx, liveAccount, testDelta(logical, 1, "m1", "t1", "r1", "one", 1))
	if err != nil {
		t.Fatalf("a retryable hook failure must retry the commit: %v", err)
	}
	if hook.calls != 2 || len(hook.seen[1]) != 1 || hook.seen[1][0].MessageID != "m1" {
		t.Fatalf("calls=%d seen=%v: the retry must present the message again", hook.calls, hook.seen)
	}
	if suppressionRows(t, repository) != 1 {
		t.Fatalf("suppression rows = %d, want only the committed attempt's row", suppressionRows(t, repository))
	}
	if _, eligible, err := repository.NotificationContentEvidence(ctx, liveAccount, committed.Changes[0]); err != nil || eligible {
		t.Fatalf("the retried hook suppressed the message: eligible=%v err=%v", eligible, err)
	}
}

func TestLivePanickingHookNeverBlocksTheCommitOrLaterHooks(t *testing.T) {
	panicking := &recordingHook{name: "panics", panics: true}
	healthy := &recordingHook{name: "healthy", suppress: true}
	repository, logical := ingestFixture(t, panicking, healthy)
	ctx := context.Background()
	committed, err := repository.CommitProjectionDelta(ctx, liveAccount, testDelta(logical, 1, "m1", "t1", "r1", "one", 1))
	if err != nil {
		t.Fatalf("a panicking hook blocked ingest: %v", err)
	}
	if len(healthy.seen) != 1 {
		t.Fatal("a later hook did not run after a panic")
	}
	if _, eligible, err := repository.NotificationContentEvidence(ctx, liveAccount, committed.Changes[0]); err != nil || eligible {
		t.Fatalf("the healthy hook's suppression must hold: eligible=%v err=%v", eligible, err)
	}
}

func TestLiveBaselineCompletingPageRunsNoHooks(t *testing.T) {
	hook := &recordingHook{name: "rules"}
	repository, logical := liveRepository(t)
	ctx := context.Background()
	_ = repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1)
	registry := ingest.NewRegistry()
	registry.Register(hook)
	repository.SetIngestRegistry(registry)
	page := testDelta(logical, 1, "m1", "t1", "r1", "one", 0)
	page.BaselineComplete = true
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, page); err != nil {
		t.Fatal(err)
	}
	if hook.calls != 0 {
		t.Fatalf("the page that completes the baseline ran hooks: %v", hook.seen)
	}
}

var _ = mail.ProjectionUpsert

// CAL-7: hooks see whether a message is auto-submitted (an out-of-office reply), and the stored fact is sticky: a
// later copy read without its headers doesn't clear it.
func TestLiveIngestHookSeesAutoSubmittedAndItSticks(t *testing.T) {
	hook := &recordingHook{name: "follow_up_replies"}
	repository, logical := ingestFixture(t, hook)
	ctx := context.Background()
	away := testDelta(logical, 1, "m1", "t1", "r1", "one", 1)
	away.Messages[0].AutoSubmitted = true
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, away); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, testDelta(logical, 1, "m2", "t2", "r2", "two", 2)); err != nil {
		t.Fatal(err)
	}
	if len(hook.seen) != 2 || !hook.seen[0][0].AutoSubmitted || hook.seen[1][0].AutoSubmitted {
		t.Fatalf("hook saw %#v", hook.seen)
	}
	again := testDelta(logical, 1, "m1", "t1", "r1", "one", 3)
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, again); err != nil {
		t.Fatal(err)
	}
	var stored bool
	if err := repository.pool.QueryRow(ctx, "SELECT auto_submitted FROM node_messages WHERE account_id=$1 AND id='m1'", liveAccount.String()).Scan(&stored); err != nil || !stored {
		t.Fatalf("auto_submitted = %v, %v", stored, err)
	}
}

func hookRetryRows(t *testing.T, repository *Repository) int {
	t.Helper()
	var count int
	if err := repository.pool.QueryRow(context.Background(), "SELECT count(*) FROM node_ingest_hook_retries WHERE account_id=$1", liveAccount.String()).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// NS-6: a hook that failed inside the page's commit was rolled back alone and
// never ran on those messages again. The page leaves a retry; the hook runs on
// the same messages once the retry is due, and its decisions land then.
func TestLiveAFailedIngestHookRunsAgainOnItsMessages(t *testing.T) {
	hook := &recordingHook{name: "rules", failFirst: errors.New("a transient hook failure"), suppress: true}
	healthy := &recordingHook{name: "healthy"}
	repository, logical := ingestFixture(t, hook, healthy)
	var retried []identity.AccountID
	repository.OnIngestHookRetry(func(_ tenant.ID, account identity.AccountID) { retried = append(retried, account) })
	ctx := context.Background()
	committed, err := repository.CommitProjectionDelta(ctx, liveAccount, testDelta(logical, 1, "m1", "t1", "r1", "one", 1))
	if err != nil {
		t.Fatal(err)
	}
	if hook.calls != 1 || healthy.calls != 1 || hookRetryRows(t, repository) != 1 {
		t.Fatalf("after the page: calls=%d healthy=%d retries=%d", hook.calls, healthy.calls, hookRetryRows(t, repository))
	}
	// The page told the process, so its retry worker wakes.
	if len(retried) != 1 || retried[0] != liveAccount {
		t.Fatalf("the page's retry was not told: %v", retried)
	}
	// Not due yet: nothing runs, and the worker is told when to come back.
	before := time.Now()
	if next, err := repository.RetryIngestHooks(ctx, liveAccount, before); err != nil || hook.calls != 1 ||
		next.Before(before) || next.After(before.Add(2*ingestHookRetryFirst)) {
		t.Fatalf("before the retry is due: next=%v calls=%d err=%v", next, hook.calls, err)
	}
	next, err := repository.RetryIngestHooks(ctx, liveAccount, time.Now().Add(2*ingestHookRetryFirst))
	if err != nil || !next.IsZero() {
		t.Fatalf("the due retry: next=%v err=%v", next, err)
	}
	if hook.calls != 2 || len(hook.seen[1]) != 1 || hook.seen[1][0].MessageID != "m1" || healthy.calls != 1 {
		t.Fatalf("calls=%d seen=%v healthy=%d: only the failed hook runs again, on its message", hook.calls, hook.seen, healthy.calls)
	}
	if hookRetryRows(t, repository) != 0 {
		t.Fatal("the retry that ran is still waiting")
	}
	if _, eligible, err := repository.NotificationContentEvidence(ctx, liveAccount, committed.Changes[0]); err != nil || eligible {
		t.Fatalf("the retried hook's decision did not land: eligible=%v err=%v", eligible, err)
	}
}

// A hook that keeps failing waits longer each time and is given up after a
// bounded number of attempts: a broken hook never grows the table for good.
func TestLiveAnIngestHookThatKeepsFailingIsGivenUp(t *testing.T) {
	hook := &recordingHook{name: "rules", panics: true}
	repository, logical := ingestFixture(t, hook)
	ctx := context.Background()
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, testDelta(logical, 1, "m1", "t1", "r1", "one", 1)); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for attempt := 1; attempt <= ingestHookRetryAttempts; attempt++ {
		now = now.Add(2 * ingestHookRetryCeiling)
		next, err := repository.RetryIngestHooks(ctx, liveAccount, now)
		if err != nil {
			t.Fatal(err)
		}
		if want := attempt < ingestHookRetryAttempts; next.IsZero() == want {
			t.Fatalf("attempt %d: next=%v, want waiting=%v", attempt, next, want)
		}
		if want := now.Add(ingestHookRetryDelay(attempt)); attempt < ingestHookRetryAttempts && (next.Sub(want) > time.Millisecond || want.Sub(next) > time.Millisecond) {
			t.Fatalf("attempt %d: next=%v, want %v (the back-off)", attempt, next, want)
		}
	}
	if hook.calls != 1+ingestHookRetryAttempts || hookRetryRows(t, repository) != 0 {
		t.Fatalf("calls=%d retries=%d", hook.calls, hookRetryRows(t, repository))
	}
}

package device

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
)

// A user waiter goes before a background one, and a background holder is asked to yield.
func TestLaneAdmitsTheUserFirst(t *testing.T) {
	l := newLane()
	release, err := l.acquire(context.Background(), priorityBackground)
	if err != nil {
		t.Fatal(err)
	}
	if l.yieldWanted() {
		t.Fatal("yield wanted with nobody waiting")
	}
	order := make(chan string, 2)
	go func() {
		r, err := l.acquire(context.Background(), priorityBackground)
		if err == nil {
			order <- "background"
			r()
		}
	}()
	time.Sleep(20 * time.Millisecond) // the background waiter queues first
	go func() {
		r, err := l.acquire(context.Background(), priorityUser)
		if err == nil {
			order <- "user"
			time.Sleep(10 * time.Millisecond)
			r()
		}
	}()
	deadline := time.Now().Add(time.Second)
	for !l.yieldWanted() {
		if time.Now().After(deadline) {
			t.Fatal("the holder was never asked to yield")
		}
		time.Sleep(time.Millisecond)
	}
	release()
	if first, second := <-order, <-order; first != "user" || second != "background" {
		t.Fatalf("order %s, %s", first, second)
	}
}

// A waiter whose context ends leaves the queue at once, and a background waiter it held back goes.
func TestLaneWaitHonoursTheContext(t *testing.T) {
	l := newLane()
	release, _ := l.acquire(context.Background(), priorityUser)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := l.acquire(ctx, priorityUser); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("acquire = %v", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("the cancelled wait took %v", elapsed)
	}
	release()
	r, err := l.acquire(context.Background(), priorityBackground)
	if err != nil {
		t.Fatal(err)
	}
	r()
}

// slowSession delays every page of one mailbox, so a pass of it runs long.
type slowSession struct {
	provider.ProviderSession
	mailbox string
	delay   time.Duration
	pages   *atomic.Int64
}

func (s slowSession) Synchronize(ctx context.Context, request provider.SyncRequest) (provider.SyncPage, error) {
	if request.Mailbox.Provider.ID == s.mailbox {
		s.pages.Add(1)
		select {
		case <-time.After(s.delay):
		case <-ctx.Done():
			return provider.SyncPage{}, ctx.Err()
		}
	}
	return s.ProviderSession.Synchronize(ctx, request)
}

func numbered(prefix string, n int) []providertest.Message {
	messages := make([]providertest.Message, n)
	for i := range messages {
		messages[i] = providertest.Message{Raw: rawMessage(fmt.Sprintf("<%s%d@example.test>", prefix, i), "s@example.test", fmt.Sprintf("%s %d", prefix, i), "x")}
	}
	return messages
}

// The owner's case: a long download runs (Sent's whole history), and the user pulls to refresh. The refresh doesn't
// wait for the download: the download yields at its next page, the refresh brings the new Inbox mail in and returns,
// and the download then goes on from its cursor to the end.
func TestRefreshCompletesWhileABackfillRuns(t *testing.T) {
	f := newFixture(t, defaultMailboxes(numbered("in", 3), numbered("sent", 1000)))
	var pages atomic.Int64
	engine, _ := guardedEngine(t, f, func(ctx context.Context, account accounts.Account, credential string, xoauth2 bool) (provider.ProviderSession, error) {
		session, err := openSession(ctx, account, credential, xoauth2)
		if err != nil {
			return nil, err
		}
		return slowSession{ProviderSession: session, mailbox: "Sent", delay: 60 * time.Millisecond, pages: &pages}, nil
	})
	if err := engine.SyncNow(context.Background(), Request{AccountID: testAccount}); err != nil {
		t.Fatal(err)
	}
	engine.WaitContinuations()
	recent := f.count(`SELECT count(*) FROM mailbox_messages WHERE mailbox_path = 'Sent'`)
	if recent != 100 {
		t.Fatalf("Sent after the first sync: %d, want the recent 100", recent)
	}

	historical := make(chan error, 1)
	go func() {
		historical <- engine.SyncNow(context.Background(), Request{AccountID: testAccount, Historical: true, Mailbox: "Sent"})
	}()
	deadline := time.Now().Add(10 * time.Second)
	for f.count(`SELECT count(*) FROM mailbox_messages WHERE mailbox_path = 'Sent'`) <= recent {
		if time.Now().After(deadline) {
			t.Fatal("the backfill never committed a page")
		}
		time.Sleep(5 * time.Millisecond)
	}

	f.server.Deliver("INBOX", rawMessage("<fresh@example.test>", "new@example.test", "Fresh", "x"))
	start := time.Now()
	if err := engine.SyncNow(context.Background(), Request{AccountID: testAccount, Trigger: TriggerRefresh}); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	select {
	case err := <-historical:
		t.Fatalf("the backfill ended (%v) before the refresh returned: the refresh waited for it", err)
	default:
	}
	if n := f.count(`SELECT count(*) FROM messages WHERE subject = 'Fresh'`); n != 1 {
		t.Fatalf("the refresh didn't bring the new mail in (%d)", n)
	}
	if sent := f.count(`SELECT count(*) FROM mailbox_messages WHERE mailbox_path = 'Sent'`); sent >= 1000 {
		t.Fatalf("Sent has %d already: the backfill finished inside the refresh", sent)
	}
	t.Logf("refresh took %v", elapsed)

	if err := <-historical; err != nil {
		t.Fatalf("the backfill after the refresh: %v", err)
	}
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE mailbox_path = 'Sent'`); n != 1000 {
		t.Fatalf("Sent after the backfill resumed: %d, want 1000", n)
	}
}

// A refresh reads one page of a mailbox's long first download and leaves the rest to the background continuation,
// which finishes it.
func TestRefreshDefersALongFirstDownload(t *testing.T) {
	f := newFixture(t, defaultMailboxes(numbered("in", 3), numbered("sent", 90)))
	if err := f.engine.SyncNow(context.Background(), Request{AccountID: testAccount, Trigger: TriggerRefresh}); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE mailbox_path = 'INBOX'`); n != 3 {
		t.Fatalf("INBOX after the refresh: %d", n)
	}
	f.engine.WaitContinuations()
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE mailbox_path = 'Sent'`); n != 90 {
		t.Fatalf("Sent after the continuation: %d, want 90", n)
	}
}

// failingSession fails every page of one mailbox.
type failingSession struct {
	provider.ProviderSession
	mailbox string
}

func (s failingSession) Synchronize(ctx context.Context, request provider.SyncRequest) (provider.SyncPage, error) {
	if request.Mailbox.Provider.ID == s.mailbox {
		return provider.SyncPage{}, provider.NewError(provider.TagProtocol, provider.RetryNever, 0, nil)
	}
	return s.ProviderSession.Synchronize(ctx, request)
}

// A mailbox that fails doesn't stop the ones after it; the pass still reports the failure.
func TestAFailingMailboxDoesNotStopTheOthers(t *testing.T) {
	f := newFixture(t, defaultMailboxes(numbered("in", 2), numbered("sent", 2)))
	engine, _ := guardedEngine(t, f, func(ctx context.Context, account accounts.Account, credential string, xoauth2 bool) (provider.ProviderSession, error) {
		session, err := openSession(ctx, account, credential, xoauth2)
		if err != nil {
			return nil, err
		}
		return failingSession{ProviderSession: session, mailbox: "INBOX"}, nil
	})
	err := engine.SyncNow(context.Background(), Request{AccountID: testAccount, Trigger: TriggerBackground})
	if err == nil || !strings.Contains(err.Error(), "INBOX") {
		t.Fatalf("SyncNow = %v, want INBOX's failure", err)
	}
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE mailbox_path = 'Sent'`); n != 2 {
		t.Fatalf("Sent after INBOX failed: %d, want 2", n)
	}
}

// The running pass names its mailbox for the status line, and the record drops it when the pass ends.
func TestActivityNamesTheMailboxWhileAPassRuns(t *testing.T) {
	f := newFixture(t, defaultMailboxes(numbered("in", 3), numbered("sent", 3)))
	var pages atomic.Int64
	seen := make(chan string, 16)
	engine, _ := guardedEngine(t, f, func(ctx context.Context, account accounts.Account, credential string, xoauth2 bool) (provider.ProviderSession, error) {
		session, err := openSession(ctx, account, credential, xoauth2)
		if err != nil {
			return nil, err
		}
		return activitySession{slowSession{ProviderSession: session, mailbox: "Sent", delay: 0, pages: &pages}, f, seen}, nil
	})
	if err := engine.SyncNow(context.Background(), Request{AccountID: testAccount}); err != nil {
		t.Fatal(err)
	}
	engine.WaitContinuations()
	close(seen)
	var kinds []string
	for kind := range seen {
		kinds = append(kinds, kind)
	}
	if len(kinds) == 0 || kinds[0] != "INBOX downloading" {
		t.Fatalf("activities seen: %v", kinds)
	}
	record, ok, err := f.store.SyncHealth(context.Background(), testAccount)
	if err != nil || !ok || record.Activity != nil || record.State != healthOK {
		t.Fatalf("record after the pass: %+v %v %v", record, ok, err)
	}
}

// activitySession reads the account's activity as each page starts.
type activitySession struct {
	slowSession
	f    *fixture
	seen chan string
}

func (s activitySession) Synchronize(ctx context.Context, request provider.SyncRequest) (provider.SyncPage, error) {
	if record, ok, _ := s.f.store.SyncHealth(ctx, testAccount); ok && record.Activity != nil {
		select {
		case s.seen <- record.Activity.MailboxPath + " " + record.Activity.Kind:
		default:
		}
	}
	return s.slowSession.Synchronize(ctx, request)
}

// A cursor an older build left mid-history (floor 0 stored with the first historical page, history incomplete): a
// refresh leaves it to the continuation, INBOX included, instead of downloading the rest of the history before it
// returns; the continuation reads it as a historical sync, so the history completes and later refreshes check the
// mailbox again.
func TestRefreshLeavesAnUnfinishedHistoryToTheContinuation(t *testing.T) {
	f := newFixture(t, defaultMailboxes(numbered("h", 130), nil))
	f.sync(Request{})
	f.engine.WaitContinuations()
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE mailbox_path = 'INBOX'`); n != 100 {
		t.Fatalf("first sync kept %d", n)
	}
	if err := f.store.ExecForTest(context.Background(), `UPDATE core_sync_cursors SET floor = 0, history_complete = 0, baseline = 0
        WHERE mailbox_path = 'INBOX'`); err != nil {
		t.Fatal(err)
	}
	f.server.Deliver("INBOX", rawMessage("<new1@example.test>", "n@example.test", "New one", "x"))
	if err := f.engine.SyncNow(context.Background(), Request{AccountID: testAccount, Trigger: TriggerRefresh}); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE mailbox_path = 'INBOX'`); n > 101 {
		t.Fatalf("the refresh read the history itself: %d memberships", n)
	}
	f.engine.WaitContinuations()
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE mailbox_path = 'INBOX'`); n != 131 {
		t.Fatalf("after the continuation: %d, want 131", n)
	}
	cursor, _, _ := f.store.SyncCursor(context.Background(), testAccount, "INBOX")
	if !cursor.HistoryComplete {
		t.Fatalf("the continuation left the history incomplete: %+v", cursor)
	}
	// The next refresh checks INBOX itself again.
	f.server.Deliver("INBOX", rawMessage("<new2@example.test>", "n@example.test", "New two", "x"))
	if err := f.engine.SyncNow(context.Background(), Request{AccountID: testAccount, Trigger: TriggerRefresh}); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM messages WHERE subject = 'New two'`); n != 1 {
		t.Fatal("the refresh after the history completed didn't check INBOX")
	}
}

// A mailbox the server won't let the account open (a SELECT's NOPERM) is that mailbox's problem: the pass succeeds
// for the others and the account stays healthy.
func TestAMailboxPermissionFailureSkipsOnlyThatMailbox(t *testing.T) {
	f := newFixture(t, defaultMailboxes(numbered("in", 2), numbered("sent", 2)))
	engine, _ := guardedEngine(t, f, func(ctx context.Context, account accounts.Account, credential string, xoauth2 bool) (provider.ProviderSession, error) {
		session, err := openSession(ctx, account, credential, xoauth2)
		if err != nil {
			return nil, err
		}
		return permissionSession{ProviderSession: session, mailbox: "Sent"}, nil
	})
	if err := engine.SyncNow(context.Background(), Request{AccountID: testAccount, Trigger: TriggerBackground}); err != nil {
		t.Fatalf("SyncNow = %v", err)
	}
	if n := f.count(`SELECT count(*) FROM mailbox_messages WHERE mailbox_path = 'INBOX'`); n != 2 {
		t.Fatalf("INBOX: %d", n)
	}
	record, _, _ := f.store.SyncHealth(context.Background(), testAccount)
	if record.State != healthOK {
		t.Fatalf("health: %+v", record)
	}
}

type permissionSession struct {
	provider.ProviderSession
	mailbox string
}

func (s permissionSession) Synchronize(ctx context.Context, request provider.SyncRequest) (provider.SyncPage, error) {
	if request.Mailbox.Provider.ID == s.mailbox {
		return provider.SyncPage{}, provider.NewError(provider.TagPermission, provider.RetryNever, 0, nil)
	}
	return s.ProviderSession.Synchronize(ctx, request)
}

package sync

import (
	"context"
	stdsync "sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
)

// meteredFirstSyncSession downloads bytesPerPage for every first-sync page,
// as a Gmail first sync does, and counts it the way the live session counts bytes.
type meteredFirstSyncSession struct {
	*firstSyncSession
	bytesPerPage uint64
	downloaded   atomic.Uint64
}

func (session *meteredFirstSyncSession) Synchronize(ctx context.Context, request provider.SyncRequest) (provider.SyncPage, error) {
	page, err := session.firstSyncSession.Synchronize(ctx, request)
	if err == nil && request.Mode == provider.SyncBaseline {
		session.downloaded.Add(session.bytesPerPage)
	}
	return page, err
}

func (session *meteredFirstSyncSession) DownloadedBytes() uint64 { return session.downloaded.Load() }

type testClock struct {
	mu  stdsync.Mutex
	now time.Time
}

func (clock *testClock) Now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return clock.now
}

func (clock *testClock) advance(by time.Duration) {
	clock.mu.Lock()
	clock.now = clock.now.Add(by)
	clock.mu.Unlock()
}

// A Gmail first sync pauses once its account's rolling 24-hour IMAP download
// reaches the daily budget, well before Gmail's own limit would lock every
// client of the account out, and goes on once the oldest hours leave the
// window. The pause is not a failure, and a caught-up folder of the same
// account still waits for new mail meanwhile.
func TestRuntimePausesAFirstSyncAtTheDailyDownloadBudget(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000097")
	logical := testLogical(t, 97)
	inbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	all := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "ALL", Epoch: 1}}
	store := newMultiCheckpointStore(inbox, all)
	state := store.states["INBOX"]
	state.Cursor, state.Revision, state.BaselineComplete = "caught-up", 1, true
	store.states["INBOX"] = state
	session := &meteredFirstSyncSession{firstSyncSession: newFirstSyncSession("ALL"), bytesPerPage: 4 << 20}
	owner := testSessionOwner(t, logical, session)
	clock := &testClock{now: time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)}
	hooks := runtimeHooks{now: clock.Now, sleep: func(ctx context.Context, _ time.Duration) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Millisecond):
			return nil
		}
	}}
	runtime, err := newRuntimeWithHooks(store, []Worker{{Account: account, Mailbox: inbox, Owner: owner}, {Account: account, Mailbox: all, Owner: owner}}, nil, Options{DailyDownloadBudget: 10 << 20}, hooks)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runtime.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("Runtime.Run() did not stop")
		}
	})

	// Three pages download 12 MiB, past the 10 MiB budget: no fourth page.
	waitFor(t, func() bool { return runtime.baselinePaused(Worker{Account: account, Mailbox: all}) }, "the first sync to pause at its budget")
	pages := session.pageCount("ALL")
	if pages != 3 {
		t.Fatalf("first sync ran %d pages before pausing, want 3 (12 MiB past a 10 MiB budget)", pages)
	}
	used, err := runtime.downloadedToday(ctx, Worker{Account: account, Mailbox: all})
	if err != nil || used < 10<<20 {
		t.Fatalf("download booked = %d, %v; want at least the budget", used, err)
	}
	// The caught-up INBOX is not held off its steady-state wait.
	deadline := time.After(5 * time.Second)
	for waiting := false; !waiting; {
		select {
		case request := <-session.waits:
			waiting = request.Mailbox == inbox && request.MaximumWait == time.Minute
		case <-deadline:
			t.Fatal("a paused first sync held its account's caught-up INBOX off its wait")
		}
	}
	time.Sleep(50 * time.Millisecond)
	if after := session.pageCount("ALL"); after != pages {
		t.Fatalf("paused first sync ran %d more pages", after-pages)
	}
	state, err = store.Load(ctx, account, logical, "ALL")
	if err != nil || state.FailureCount != 0 || state.NextAttemptAt != nil {
		t.Fatalf("paused mailbox = %#v, %v; want no failure recorded", state, err)
	}

	// A day later the hours that spent the budget have left the window.
	clock.advance(25 * time.Hour)
	waitFor(t, func() bool { return session.pageCount("ALL") > pages }, "the first sync to resume under its budget")
	close(session.finish)
}

// A generic account has no budget unless one is configured, so its first
// sync never pauses for one.
func TestDailyDownloadBudgetDefaults(t *testing.T) {
	if got := DailyDownloadBudget(0, provider.ProviderGmail); got != 1500<<20 {
		t.Fatalf("Gmail default = %d", got)
	}
	if got := DailyDownloadBudget(0, provider.ProviderGeneric); got != 0 {
		t.Fatalf("generic default = %d, want none", got)
	}
	if got := DailyDownloadBudget(700<<20, provider.ProviderGeneric); got != 700<<20 {
		t.Fatalf("configured generic = %d", got)
	}
}

func tenantBudgetRuntime(t *testing.T, options Options) (*Runtime, []Worker, *testClock) {
	t.Helper()
	clock := &testClock{now: time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)}
	var workers []Worker
	var checkpoints []provider.MailboxRef
	// A runtime serves one account; its mail accounts are logical mailboxes.
	account := testAccount(t, "10000000-0000-4000-8000-000000000091")
	for index := range 2 {
		logical := testLogical(t, byte(91+index))
		ref := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
		checkpoints = append(checkpoints, ref)
		owner := testSessionOwner(t, logical, &meteredFirstSyncSession{firstSyncSession: newFirstSyncSession("INBOX")})
		workers = append(workers, Worker{Account: account, Mailbox: ref, Owner: owner})
	}
	runtime, err := newRuntimeWithHooks(newMultiCheckpointStore(checkpoints...), workers, nil, options, runtimeHooks{now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	return runtime, workers, clock
}

// The tenant budget sums every mail account of the tenant: neither account is
// near its own budget, but together they reach the tenant's.
func TestTenantBudgetPausesAcrossMailAccounts(t *testing.T) {
	runtime, workers, clock := tenantBudgetRuntime(t, Options{TenantDailyDownloadBudget: 100 << 20})
	ctx := context.Background()
	for _, worker := range workers {
		if _, paused, err := runtime.baselineBudgetPause(ctx, worker); err != nil || paused {
			t.Fatalf("empty ledger: paused=%t, %v", paused, err)
		}
	}
	for _, worker := range workers[:1] {
		if err := runtime.downloadLedger().RecordProviderDownload(ctx, worker.Account, worker.Mailbox.Logical, clock.Now(), 60<<20); err != nil {
			t.Fatal(err)
		}
	}
	if _, paused, err := runtime.baselineBudgetPause(ctx, workers[1]); err != nil || paused {
		t.Fatalf("60 MB of 100 MB: paused=%t, %v", paused, err)
	}
	if err := runtime.downloadLedger().RecordProviderDownload(ctx, workers[1].Account, workers[1].Mailbox.Logical, clock.Now(), 60<<20); err != nil {
		t.Fatal(err)
	}
	for _, worker := range workers {
		until, paused, err := runtime.baselineBudgetPause(ctx, worker)
		if err != nil || !paused || !until.Equal(clock.Now().Add(downloadBudgetRecheck)) {
			t.Fatalf("120 MB of 100 MB: paused=%t until=%v, %v", paused, until, err)
		}
		if !runtime.baselinePaused(worker) {
			t.Fatal("paused state not recorded")
		}
	}
	// The window moves on: the hours leave and the first syncs resume.
	clock.advance(25 * time.Hour)
	if _, paused, err := runtime.baselineBudgetPause(ctx, workers[0]); err != nil || paused {
		t.Fatalf("a day later: paused=%t, %v", paused, err)
	}
}

// A zero tenant budget leaves today's per-account decisions untouched.
func TestTenantBudgetZeroKeepsTodaysBehaviour(t *testing.T) {
	for _, test := range []struct {
		name   string
		budget uint64
		paused bool
	}{{"no account budget", 0, false}, {"account budget under use", 200 << 20, false}, {"account budget reached", 50 << 20, true}} {
		t.Run(test.name, func(t *testing.T) {
			runtime, workers, clock := tenantBudgetRuntime(t, Options{DailyDownloadBudget: test.budget})
			ctx := context.Background()
			for _, worker := range workers {
				if err := runtime.downloadLedger().RecordProviderDownload(ctx, worker.Account, worker.Mailbox.Logical, clock.Now(), 60<<20); err != nil {
					t.Fatal(err)
				}
			}
			if _, paused, err := runtime.baselineBudgetPause(ctx, workers[0]); err != nil || paused != test.paused {
				t.Fatalf("paused=%t, %v; want %t", paused, err, test.paused)
			}
		})
	}
}

// countingSession is a session whose downloaded bytes a test sets.
type countingSession struct {
	scriptedSession
	downloaded atomic.Uint64
}

func (session *countingSession) DownloadedBytes() uint64 { return session.downloaded.Load() }

// A poll's few hundred bytes are booked together, not one ledger write per
// poll; a first-sync page books at once, and nothing waits past the
// interval.
func TestDownloadLedgerBooksSmallAmountsTogether(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000304")
	logical := testLogical(t, 34)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Archive", Epoch: 1}}
	session := &countingSession{}
	worker := Worker{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, session)}
	clock := &testClock{now: time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)}
	runtime, err := newRuntimeWithHooks(&memoryProjection{}, []Worker{worker}, nil, Options{}, runtimeHooks{now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	booked := func() uint64 {
		total, err := runtime.downloadedToday(ctx, worker)
		if err != nil {
			t.Fatal(err)
		}
		return total
	}
	session.downloaded.Store(300)
	runtime.recordDownload(ctx, worker, false)
	if got := booked(); got != 300 {
		t.Fatalf("first booking = %d, want 300", got)
	}
	for range 10 {
		session.downloaded.Add(300)
		runtime.recordDownload(ctx, worker, false)
	}
	if got := booked(); got != 300 {
		t.Fatalf("ten polls booked %d bytes, want them held back", got)
	}
	session.downloaded.Add(1000)
	runtime.recordDownload(ctx, worker, true)
	if got := booked(); got != 4300 {
		t.Fatalf("first-sync page booked %d bytes in all, want 4300", got)
	}
	session.downloaded.Add(300)
	clock.advance(downloadBookInterval)
	runtime.recordDownload(ctx, worker, false)
	if got := booked(); got != 4600 {
		t.Fatalf("after the interval %d bytes are booked, want 4600", got)
	}
	session.downloaded.Add(downloadBookBytes)
	runtime.recordDownload(ctx, worker, false)
	if got := booked(); got != 4600+downloadBookBytes {
		t.Fatalf("a large amount booked %d bytes in all, want it at once", got)
	}
}

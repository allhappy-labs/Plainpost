package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/policy/schedule"
	"github.com/allhappy-labs/plainpost/services/core/provider/failure"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The runner on a fake clock (P6-j's gate): due, late by hours (no cap), cancelled, a generation mismatch
// (JobFailed with the draft kept), and crashes between the claim and the send (DirectSendIntent states: it sends
// once). The sends go through a real device outbox to a fixture SMTP server, so the intent states are the outbox's.

const (
	testAccount  = "acc_jobs"
	testEmail    = "me@example.test"
	testPassword = "fixture-pass"
)

var epoch = time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type memorySecrets struct {
	mu     sync.Mutex
	values map[host.SecretRef][]byte
}

func (m *memorySecrets) Put(_ context.Context, ref host.SecretRef, value []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.values[ref] = append([]byte(nil), value...)
	return nil
}

func (m *memorySecrets) Get(_ context.Context, ref host.SecretRef) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	value, ok := m.values[ref]
	if !ok {
		return nil, host.ErrSecretNotFound
	}
	return append([]byte(nil), value...), nil
}

func (m *memorySecrets) Delete(_ context.Context, ref host.SecretRef) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.values, ref)
	return nil
}

// scriptedOutbox answers the next scripted errors without sending, then sends through the real outbox.
type scriptedOutbox struct {
	real Outbox
	mu   sync.Mutex
	errs []error
	sent int
	// before, when set, runs at the start of each send.
	before func()
}

func (o *scriptedOutbox) SendDraft(ctx context.Context, request device.SendRequest) (device.SendResult, error) {
	if o.before != nil {
		o.before()
	}
	o.mu.Lock()
	if len(o.errs) > 0 {
		err := o.errs[0]
		o.errs = o.errs[1:]
		o.mu.Unlock()
		return device.SendResult{}, err
	}
	o.sent++
	o.mu.Unlock()
	return o.real.SendDraft(ctx, request)
}

type events struct {
	mu     sync.Mutex
	late   []Late
	failed []Failed
}

func (e *events) all() Events {
	return Events{
		Late:   func(l Late) { e.mu.Lock(); e.late = append(e.late, l); e.mu.Unlock() },
		Failed: func(f Failed) { e.mu.Lock(); e.failed = append(e.failed, f); e.mu.Unlock() },
	}
}

type fixture struct {
	t       *testing.T
	server  *providertest.Server
	store   *sqlite.DB
	engine  *device.Engine
	outbox  *scriptedOutbox
	clock   *fakeClock
	events  *events
	nudges  int
	runner  *Runner
	draftID string
	hash    string
	// deviceJobs is the platform's Config.DeviceJobs for newRunner (CR-11's kinds).
	deviceJobs []string
	accounts   *accounts.Engine
	// nodeHold is the runner's Config.NodeHold (nil: none).
	nodeHold func(ctx context.Context, account, jobID string) schedule.NodeHold
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	server := providertest.Start(t, providertest.Options{Password: testPassword})
	imap, smtp := server.Endpoints()
	db, err := sqlite.Open(context.Background(), t.TempDir(), store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	secrets := &memorySecrets{values: map[host.SecretRef][]byte{}}
	imapRef, _ := host.NewDeviceSecretRef(testAccount, host.SecretKindIMAPPassword)
	smtpRef, _ := host.NewDeviceSecretRef(testAccount, host.SecretKindSMTPPassword)
	_ = secrets.Put(context.Background(), imapRef, []byte(testPassword))
	_ = secrets.Put(context.Background(), smtpRef, []byte(testPassword))
	accountsEngine := accounts.New(accounts.Deps{Secrets: secrets})
	if err := accountsEngine.Register(accounts.Account{ID: testAccount, Email: testEmail, Username: testEmail,
		IMAP: accounts.Endpoint{Host: imap.Host, Port: imap.Port, Security: accounts.IMAPSecuritySSL},
		SMTP: accounts.Endpoint{Host: smtp.Host, Port: smtp.Port, Security: accounts.IMAPSecuritySTARTTLS},
		Auth: accounts.AuthPassword, IMAPPassword: imapRef, SMTPPassword: smtpRef}); err != nil {
		t.Fatal(err)
	}
	engine := device.New(device.Config{Store: db, Accounts: accountsEngine})
	t.Cleanup(engine.Close)
	f := &fixture{t: t, server: server, store: db, engine: engine, outbox: &scriptedOutbox{real: engine},
		clock: &fakeClock{now: epoch}, events: &events{}, accounts: accountsEngine}
	f.journal("CacheAccountSetup", map[string]any{"accountID": testAccount, "directSource": true,
		"inbox": map[string]any{"id": "mbx_" + testAccount + "_inbox", "name": "INBOX", "path": "INBOX", "specialUse": `\Inbox`}})
	f.runner = f.newRunner()
	f.draftID = "drf_undo"
	f.hash = f.saveDraft(f.draftID)
	return f
}

// newRunner is a runner on the fixture's store, as a restarted process makes.
func (f *fixture) newRunner() *Runner {
	return New(Config{Store: f.store, Outbox: f.outbox, Now: f.clock.Now, Events: f.events.all(),
		Nudge: func() { f.nudges++ }, TrustAnchorsDER: [][]byte{f.server.CertificateDER()}, DeviceJobs: f.deviceJobs, NodeHold: f.nodeHold})
}

func (f *fixture) journal(kind string, args map[string]any) {
	f.t.Helper()
	op := map[string]any{"kind": kind}
	for k, v := range args {
		op[k] = v
	}
	raw, _ := json.Marshal(op)
	if _, err := f.store.ApplyOps(context.Background(), sqlite.FamilyJournal, []json.RawMessage{raw}, f.clock.Now); err != nil {
		f.t.Fatalf("%s: %v", kind, err)
	}
}

// flipToNode moves the account from Direct (generation 1) to a Node (generation 2), as P6-sw's switch does.
func (f *fixture) flipToNode() {
	f.journal("ReplaceMailSource", map[string]any{"expectedGeneration": 1, "deliveryJobsUnresolved": false, "jobsUnresolved": false,
		"deletionPending": false, "source": map[string]any{"accountID": testAccount, "kind": "node_backed", "mode": "node",
			"nodeID": "6f1c2a8e-4b7d-4c1e-9a3f-2d5e8b9c0a1f", "logicalMailboxID": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", "providerIdentity": "imap:me@example.test",
			"generation": 2}})
}

func (f *fixture) saveDraft(id string) string {
	f.t.Helper()
	hash, _, err := f.store.SaveDraft(context.Background(), sqlite.DraftRecord{ID: id, AccountID: testAccount, From: testEmail,
		To: []string{"friend@example.test"}, Subject: "Undo me", BodyPlain: "Hi!", CreatedBy: "user"}, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	return hash
}

func generation(g int64) *int64 { return &g }

// schedule writes the undoSend job id for the fixture's draft, due in after now, decided at generation 1.
func (f *fixture) schedule(id string, in time.Duration) sqlite.Job {
	f.t.Helper()
	job, created, err := f.runner.Schedule(context.Background(), f.undoSend(id, in))
	if err != nil || !created {
		f.t.Fatalf("schedule %s: created %v, %v", id, created, err)
	}
	return job
}

func (f *fixture) undoSend(id string, in time.Duration) ScheduleRequest {
	return ScheduleRequest{ID: id, Kind: sqlite.JobKindUndoSend, AccountID: testAccount, DueAt: f.clock.Now().Add(in),
		ExpectedSourceGeneration: generation(1), UndoSend: &sqlite.UndoSendPayload{DraftID: f.draftID, ExpectedHash: f.hash}}
}

func (f *fixture) job(id string) sqlite.Job {
	f.t.Helper()
	job, found, err := f.store.LoadJob(context.Background(), id)
	if err != nil || !found {
		f.t.Fatalf("job %s: found %v, %v", id, found, err)
	}
	return job
}

func (f *fixture) submissions() int { return len(f.server.Submissions()) }

func (f *fixture) draftKept() bool {
	_, found, err := f.store.LoadDraft(context.Background(), f.draftID)
	if err != nil {
		f.t.Fatal(err)
	}
	return found
}

func (f *fixture) intent() string {
	state, err := f.store.SendIntentState(context.Background(), f.draftID, f.hash)
	if err != nil {
		f.t.Fatal(err)
	}
	return state
}

func TestUndoSendRunsAtItsDueTime(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.schedule("job-1", 10*time.Second)
	if f.nudges != 1 {
		t.Fatalf("nudges = %d, want 1 (a new job wakes the loop)", f.nudges)
	}
	// Before its due time the pass sends nothing and asks for the next pass at the due time.
	if again := f.runner.Pass(ctx); again != 10*time.Second {
		t.Fatalf("again = %v, want 10s (the job's due time)", again)
	}
	if f.submissions() != 0 || f.job("job-1").State != sqlite.JobScheduled {
		t.Fatal("the job ran before its due time")
	}
	f.clock.advance(10 * time.Second)
	if again := f.runner.Pass(ctx); again != 0 {
		t.Fatalf("again = %v, want no wish (nothing else waits)", again)
	}
	job := f.job("job-1")
	if job.State != sqlite.JobDone || job.Attempts != 1 || job.ClaimedAt == nil || !job.ClaimedAt.Equal(epoch.Add(10*time.Second)) {
		t.Fatalf("job = %+v", job)
	}
	if f.submissions() != 1 || f.draftKept() || f.intent() != sqlite.SendSent {
		t.Fatalf("submissions %d, draft kept %v, intent %q", f.submissions(), f.draftKept(), f.intent())
	}
	if len(f.events.late) != 0 || len(f.events.failed) != 0 {
		t.Fatalf("events: late %v, failed %v (an on-time Undo Send reports nothing)", f.events.late, f.events.failed)
	}
	// A second pass sends nothing more.
	f.runner.Pass(ctx)
	if f.submissions() != 1 {
		t.Fatal("the job was sent twice")
	}
}

// The device was off: the job runs at the next window however late, and is reported late.
func TestUndoSendHoursLateStillSendsAndIsReported(t *testing.T) {
	f := newFixture(t)
	f.schedule("job-late", 10*time.Second)
	f.clock.advance(5 * time.Hour)
	f.runner.Pass(context.Background())
	if f.job("job-late").State != sqlite.JobDone || f.submissions() != 1 {
		t.Fatal("a job hours late did not send")
	}
	if len(f.events.late) != 1 {
		t.Fatalf("late events = %v, want one", f.events.late)
	}
	late := f.events.late[0]
	if late.JobID != "job-late" || late.Kind != sqlite.JobKindUndoSend || late.AccountID != testAccount ||
		late.By != 5*time.Hour-10*time.Second || !late.DueAt.Equal(epoch.Add(10*time.Second)) {
		t.Fatalf("late = %+v", late)
	}
}

func TestCancelledUndoSendNeverSends(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.schedule("job-cancel", 10*time.Second)
	if cancelled, state, err := f.runner.Cancel(ctx, "job-cancel"); err != nil || !cancelled || state != "" {
		t.Fatalf("cancel = %v %q %v", cancelled, state, err)
	}
	f.clock.advance(time.Minute)
	if again := f.runner.Pass(ctx); again != 0 {
		t.Fatalf("again = %v after the only job was cancelled", again)
	}
	if f.submissions() != 0 || !f.draftKept() || f.intent() != "" {
		t.Fatal("a cancelled job sent")
	}
	if _, found, _ := f.store.LoadJob(ctx, "job-cancel"); found {
		t.Fatal("the cancelled job stayed")
	}
	// Nothing to cancel any more; a finished job isn't cancelled either.
	if cancelled, state, err := f.runner.Cancel(ctx, "job-cancel"); err != nil || cancelled || state != "" {
		t.Fatalf("second cancel = %v %q %v", cancelled, state, err)
	}
	f.schedule("job-done", time.Second)
	f.clock.advance(time.Second)
	f.runner.Pass(ctx)
	if cancelled, state, err := f.runner.Cancel(ctx, "job-done"); err != nil || cancelled || state != sqlite.JobDone {
		t.Fatalf("cancel after the send = %v %q %v", cancelled, state, err)
	}
}

// The account joined a Node during the window: the job fails with sourceChanged and the draft stays in Drafts.
func TestUndoSendGenerationMismatchFailsAndKeepsTheDraft(t *testing.T) {
	f := newFixture(t)
	f.schedule("job-moved", 10*time.Second)
	f.flipToNode()
	f.clock.advance(10 * time.Second)
	f.runner.Pass(context.Background())
	job := f.job("job-moved")
	if job.State != sqlite.JobFailed || job.FailureReason != sqlite.JobFailedSourceChanged {
		t.Fatalf("job = %+v", job)
	}
	if f.submissions() != 0 || !f.draftKept() || f.intent() != "" {
		t.Fatalf("submissions %d, draft kept %v, intent %q", f.submissions(), f.draftKept(), f.intent())
	}
	if len(f.events.failed) != 1 || f.events.failed[0].Reason != sqlite.JobFailedSourceChanged || f.events.failed[0].JobID != "job-moved" {
		t.Fatalf("failed events = %+v", f.events.failed)
	}
}

// A crash right after the claim's commit (job running, intent reserved): the next process's first pass claims it
// again and sends it, once.
func TestUndoSendCrashBetweenClaimAndSendSendsOnce(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.schedule("job-crash", 10*time.Second)
	f.clock.advance(10 * time.Second)
	claim, err := f.store.ClaimUndoSend(ctx, "job-crash", f.clock.Now())
	if err != nil || !claim.Claimed {
		t.Fatalf("claim = %+v, %v", claim, err)
	}
	if f.intent() != sqlite.SendReserved || f.job("job-crash").State != sqlite.JobRunning {
		t.Fatal("the claim did not reserve the intent and take the job")
	}
	// The crash: the process is gone; a new one starts a new runner on the same file.
	f.clock.advance(time.Minute)
	f.runner = f.newRunner()
	f.runner.Pass(ctx)
	f.runner.Pass(ctx)
	job := f.job("job-crash")
	if job.State != sqlite.JobDone || job.Attempts != 2 || f.submissions() != 1 || f.intent() != sqlite.SendSent {
		t.Fatalf("job %+v, submissions %d, intent %q", job, f.submissions(), f.intent())
	}
	if len(f.events.late) != 0 {
		t.Fatalf("late = %v: the job began (its first claim) on time", f.events.late)
	}
}

// A crash after the outbox marked the intent submitting: the send may have gone out, so it is never sent again.
func TestUndoSendCrashAfterSubmittingIsNeverResent(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.schedule("job-submitting", 10*time.Second)
	f.clock.advance(10 * time.Second)
	if claim, err := f.store.ClaimUndoSend(ctx, "job-submitting", f.clock.Now()); err != nil || !claim.Claimed {
		t.Fatalf("claim = %+v, %v", claim, err)
	}
	if err := f.store.MarkSendSubmittingFenced(ctx, f.draftID, f.hash, testAccount, generation(1)); err != nil {
		t.Fatal(err)
	}
	f.runner = f.newRunner()
	f.runner.Pass(ctx)
	job := f.job("job-submitting")
	if job.State != sqlite.JobFailed || job.FailureReason != sqlite.JobFailedSendUncertain || f.submissions() != 0 {
		t.Fatalf("job %+v, submissions %d", job, f.submissions())
	}
	if len(f.events.failed) != 1 || f.events.failed[0].Reason != sqlite.JobFailedSendUncertain {
		t.Fatalf("failed = %+v", f.events.failed)
	}
}

// A crash after the send went out but before the job finished: the next claim finds the intent sent and the job
// is done, without a second send.
func TestUndoSendCrashAfterTheSendFinishesTheJob(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.schedule("job-sent", 10*time.Second)
	f.clock.advance(10 * time.Second)
	if claim, err := f.store.ClaimUndoSend(ctx, "job-sent", f.clock.Now()); err != nil || !claim.Claimed {
		t.Fatalf("claim = %+v, %v", claim, err)
	}
	if _, err := f.engine.SendDraft(ctx, device.SendRequest{DraftID: f.draftID, ExpectedHash: f.hash, AccountID: testAccount,
		ExpectedSourceGeneration: generation(1), TrustAnchorsDER: [][]byte{f.server.CertificateDER()}}); err != nil {
		t.Fatal(err)
	}
	f.runner = f.newRunner()
	f.runner.Pass(ctx)
	if job := f.job("job-sent"); job.State != sqlite.JobDone || f.submissions() != 1 {
		t.Fatalf("job %+v, submissions %d", job, f.submissions())
	}
}

// A send that fails before it reaches the server waits and is retried; after MaxAttempts the job fails. A refusal
// fails it at once.
func TestUndoSendRetriesThenFails(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	unavailable := &accounts.ProviderError{Failure: &failure.ProviderFailure{Kind: failure.Unavailable, Phase: failure.PhaseConnect,
		Message: "connection refused"}}
	f.outbox.errs = []error{unavailable}
	f.schedule("job-retry", time.Second)
	f.clock.advance(time.Second)
	if again := f.runner.Pass(ctx); again != time.Minute {
		t.Fatalf("again = %v, want a minute (the first backoff)", again)
	}
	job := f.job("job-retry")
	if job.State != sqlite.JobScheduled || job.Attempts != 1 || !job.RunAt.Equal(f.clock.Now().Add(time.Minute)) || !job.DueAt.Equal(epoch.Add(time.Second)) {
		t.Fatalf("job after a failed attempt = %+v", job)
	}
	f.clock.advance(time.Minute)
	f.runner.Pass(ctx)
	if f.job("job-retry").State != sqlite.JobDone || f.submissions() != 1 {
		t.Fatal("the retry did not send")
	}

	// Every attempt fails: the fifth fails the job.
	f.draftID = "drf_retry"
	f.hash = f.saveDraft(f.draftID)
	for range MaxAttempts {
		f.outbox.errs = append(f.outbox.errs, unavailable)
	}
	f.schedule("job-exhausted", time.Second)
	for range MaxAttempts {
		f.clock.advance(time.Hour)
		f.runner.Pass(ctx)
	}
	if job := f.job("job-exhausted"); job.State != sqlite.JobFailed || job.FailureReason != sqlite.JobFailedSendFailed || job.Attempts != MaxAttempts {
		t.Fatalf("job = %+v", job)
	}
	if !f.draftKept() {
		t.Fatal("a failed send lost the draft")
	}

	// A refused sign-in won't pass on retry.
	f.draftID = "drf_refused"
	f.hash = f.saveDraft(f.draftID)
	f.outbox.errs = []error{&accounts.ProviderError{Failure: &failure.ProviderFailure{Kind: failure.AuthFailed, Phase: failure.PhaseAuth, Message: "no"}}}
	f.schedule("job-refused", time.Second)
	f.clock.advance(time.Second)
	f.runner.Pass(ctx)
	if job := f.job("job-refused"); job.State != sqlite.JobFailed || job.FailureReason != sqlite.JobFailedRefused || job.Attempts != 1 {
		t.Fatalf("job = %+v", job)
	}
}

// A pass stopped mid-send (the loop's context ended) leaves the job running for the next pass.
func TestUndoSendInterruptedStaysForTheNextPass(t *testing.T) {
	f := newFixture(t)
	f.schedule("job-stop", time.Second)
	f.clock.advance(time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	f.outbox.before = cancel // the stop lands as the outbox starts
	f.outbox.errs = []error{context.Canceled}
	if again := f.runner.Pass(ctx); again != 0 {
		t.Fatalf("again = %v from a stopped pass", again)
	}
	if job := f.job("job-stop"); job.State != sqlite.JobRunning || f.intent() != sqlite.SendReserved || len(f.events.failed) != 0 {
		t.Fatalf("after the stop: job %+v, intent %q, failed %v", job, f.intent(), f.events.failed)
	}
	f.outbox.before = nil
	f.runner.Pass(context.Background())
	if job := f.job("job-stop"); job.State != sqlite.JobDone || job.Attempts != 2 || f.submissions() != 1 {
		t.Fatalf("job %+v, submissions %d", job, f.submissions())
	}
}

// A refusal the provider answered while the loop stopped fails the job: the send ran uncancelled, so its answer is
// the provider's, and leaving the job running would only claim it again for another refusal.
func TestUndoSendRefusedAsTheLoopStopsFails(t *testing.T) {
	f := newFixture(t)
	f.schedule("job-refused-stop", time.Second)
	f.clock.advance(time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	f.outbox.before = cancel
	f.outbox.errs = []error{&accounts.ProviderError{Failure: &failure.ProviderFailure{Kind: failure.AuthFailed, Phase: failure.PhaseAuth, Message: "no"}}}
	f.runner.Pass(ctx)
	if job := f.job("job-refused-stop"); job.State != sqlite.JobFailed || job.FailureReason != sqlite.JobFailedRefused || len(f.events.failed) != 1 {
		t.Fatalf("job %+v, failed %v", job, f.events.failed)
	}
}

// A store that keeps failing to record a run's outcome leaves the job running: the pass then waits StuckRetry for
// it, never the millisecond its past run time would give (the loop would spin), and a scheduled job due sooner
// still runs at its time.
func TestStuckRunningJobWaitsAMinute(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if err := f.store.ExecForTest(ctx, `CREATE TRIGGER test_stuck_finish BEFORE UPDATE OF state ON core_jobs
        WHEN OLD.state = 'running' BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`); err != nil {
		t.Fatal(err)
	}
	f.schedule("job-stuck", time.Second)
	f.clock.advance(time.Second)
	if again := f.runner.Pass(ctx); again != StuckRetry {
		t.Fatalf("again = %v with the job stuck running, want %v", again, StuckRetry)
	}
	if job := f.job("job-stuck"); job.State != sqlite.JobRunning || f.submissions() != 1 {
		t.Fatalf("job %+v, submissions %d", job, f.submissions())
	}
	if again := f.runner.Pass(ctx); again != StuckRetry {
		t.Fatalf("again = %v on the next pass, want %v", again, StuckRetry)
	}
	if f.submissions() != 1 {
		t.Fatalf("submissions = %d: a stuck job sent again", f.submissions())
	}

	// A scheduled job due before the floor is waited for by its own time.
	f.draftID = "drf_soon"
	f.hash = f.saveDraft(f.draftID)
	f.schedule("job-soon", 10*time.Second)
	if again := f.runner.Pass(ctx); again != 10*time.Second {
		t.Fatalf("again = %v with a job due in 10s, want 10s", again)
	}
}

func TestScheduleChecks(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	request := f.undoSend("job-a", 10*time.Second)

	past := request
	past.DueAt = f.clock.Now()
	var refusal *Refusal
	if _, _, err := f.runner.Schedule(ctx, past); !errors.As(err, &refusal) || refusal.Message != "That time has passed. Pick another." {
		t.Fatalf("due now: %v", err)
	}
	noGeneration := request
	noGeneration.ExpectedSourceGeneration = nil
	if _, _, err := f.runner.Schedule(ctx, noGeneration); !errors.Is(err, ErrInvalidJob) {
		t.Fatalf("no generation: %v", err)
	}
	if _, _, err := f.runner.Schedule(ctx, ScheduleRequest{ID: "x", Kind: sqlite.JobKindDirectSnooze, AccountID: testAccount}); !errors.Is(err, ErrInvalidJob) {
		t.Fatalf("directSnooze without its snooze: %v", err)
	}
	staleHash := request
	staleHash.UndoSend = &sqlite.UndoSendPayload{DraftID: f.draftID, ExpectedHash: "0000000000000000000000000000000000000000000000000000000000000000"}
	if _, _, err := f.runner.Schedule(ctx, staleHash); !errors.Is(err, sqlite.ErrDraftConflict) {
		t.Fatalf("stale hash: %v", err)
	}
	missing := request
	missing.UndoSend = &sqlite.UndoSendPayload{DraftID: "drf_none", ExpectedHash: f.hash}
	if _, _, err := f.runner.Schedule(ctx, missing); !errors.Is(err, sqlite.ErrDraftNotFound) {
		t.Fatalf("no draft: %v", err)
	}
	wrongGeneration := request
	wrongGeneration.ExpectedSourceGeneration = generation(7)
	if _, _, err := f.runner.Schedule(ctx, wrongGeneration); !errors.Is(err, sqlite.ErrSourceChanged) {
		t.Fatalf("decided under another generation: %v", err)
	}

	// A replay answers the stored job, also once it ran and its draft is gone; another job under the ID conflicts.
	f.schedule("job-a", 10*time.Second)
	f.clock.advance(10 * time.Second)
	f.runner.Pass(ctx)
	if job, created, err := f.runner.Schedule(ctx, request); err != nil || created || job.State != sqlite.JobDone {
		t.Fatalf("replay = %+v %v %v", job, created, err)
	}
	other := request
	other.DueAt = request.DueAt.Add(time.Minute)
	if _, _, err := f.runner.Schedule(ctx, other); !errors.Is(err, sqlite.ErrJobConflict) {
		t.Fatalf("reused ID: %v", err)
	}
	if f.nudges != 1 {
		t.Fatalf("nudges = %d, want 1 (only the new job)", f.nudges)
	}
}

// Jobs and the trim: finished jobs stay readable for FinishedRetention.
func TestFinishedJobsAreTrimmed(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.schedule("job-old", time.Second)
	f.clock.advance(time.Second)
	f.runner.Pass(ctx)
	if jobs, err := f.store.Jobs(ctx, sqlite.JobFilter{AccountID: testAccount, States: []string{sqlite.JobDone}}); err != nil || len(jobs) != 1 {
		t.Fatalf("jobs = %+v, %v", jobs, err)
	}
	f.clock.advance(FinishedRetention + time.Hour)
	f.runner.Pass(ctx)
	if jobs, err := f.store.Jobs(ctx, sqlite.JobFilter{}); err != nil || len(jobs) != 0 {
		t.Fatalf("jobs after the retention = %+v, %v", jobs, err)
	}
}

func TestBackoff(t *testing.T) {
	for attempts, want := range map[int]time.Duration{0: time.Minute, 1: time.Minute, 2: 2 * time.Minute, 3: 4 * time.Minute,
		6: 32 * time.Minute, 7: time.Hour, 40: time.Hour} {
		if got := Backoff(attempts); got != want {
			t.Errorf("Backoff(%d) = %v, want %v", attempts, got, want)
		}
	}
}

// A stop that lands once the outbox has the draft doesn't cancel the send (cancelled mid-DATA it would be
// uncertain, never resent): the job finishes.
func TestUndoSendIsNotCancelledByTheLoopsStop(t *testing.T) {
	f := newFixture(t)
	f.schedule("job-keep", time.Second)
	f.clock.advance(time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	f.outbox.before = cancel
	f.runner.Pass(ctx)
	if job := f.job("job-keep"); job.State != sqlite.JobDone || f.submissions() != 1 || len(f.events.failed) != 0 {
		t.Fatalf("job %+v, submissions %d, failed %v", job, f.submissions(), f.events.failed)
	}
}

// The outbox closed (a reset, the core's close) ends the pass: the jobs after it stay unclaimed, their attempts
// unspent.
func TestClosedOutboxEndsThePass(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.schedule("job-1", time.Second)
	f.draftID = "drf_second"
	f.hash = f.saveDraft(f.draftID)
	f.schedule("job-2", 2*time.Second)
	f.clock.advance(time.Minute)
	f.outbox.errs = []error{device.ErrClosed}
	if again := f.runner.Pass(ctx); again != 0 {
		t.Fatalf("again = %v from a pass the outbox's close ended", again)
	}
	if first, second := f.job("job-1"), f.job("job-2"); first.State != sqlite.JobRunning || second.State != sqlite.JobScheduled || second.Attempts != 0 {
		t.Fatalf("job-1 %+v, job-2 %+v", first, second)
	}
	f.runner.Pass(ctx)
	if f.job("job-1").State != sqlite.JobDone || f.job("job-2").State != sqlite.JobDone || f.submissions() != 2 {
		t.Fatal("the next pass did not send both")
	}
}

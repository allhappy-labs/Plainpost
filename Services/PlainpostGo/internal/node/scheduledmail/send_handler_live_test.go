package scheduledmail

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/tenantkeystest"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// liveSend drives the real handler through the real scheduler worker and repository: only
// the provider (fakeRunner) and the Drafts-copy cleanup are fakes.
type liveSend struct {
	repository *postgres.Repository
	pool       *pgxpool.Pool
	account    identity.AccountID
	logical    identity.LogicalMailboxID
	clock      time.Time
	due        time.Time
	runner     *fakeRunner
	handler    *ScheduledSendHandler
	worker     *scheduler.Worker
	registry   *scheduler.Registry
}

func newLiveSend(t *testing.T) *liveSend {
	t.Helper()
	databaseURL := os.Getenv("TEST_POSTGRES_URL")
	if databaseURL == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
			t.Fatal("TEST_POSTGRES_URL is required when PLAINPOST_REQUIRE_LIVE_POSTGRES=1")
		}
		t.Skip("TEST_POSTGRES_URL is required for live PostgreSQL tests")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("scheduledmail_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	parsed, err := url.Parse(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	repository, err := postgres.Open(ctx, parsed.String())
	if err != nil {
		_, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
		t.Fatal(err)
	}
	repository.SetContentSealer(contentseal.New(testContentKeys, repository.TenantOf))
	pool, err := pgxpool.New(ctx, parsed.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		repository.Close()
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
	})
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	account := testAccountID()
	var raw [32]byte
	copy(raw[:], "scheduledmail-live-mailbox-00001")
	logical, err := identity.NewLogicalMailboxID(raw[:])
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureProviderMailbox(ctx, account, logical, "DRAFTS", 1); err != nil {
		t.Fatal(err)
	}
	l := &liveSend{repository: repository, pool: pool, account: account, logical: logical,
		clock: time.Now().UTC().Truncate(time.Second), runner: &fakeRunner{outcome: acceptedOutcome}}
	l.due = l.clock.Add(time.Hour)
	l.handler = &ScheduledSendHandler{
		Drafts: repository, Sends: repository, Runner: l.runner, Cleanup: &fakeCleanup{},
		Holds: repository, FollowUps: repository, Jobs: repository, Tx: repository,
		Events: notification.EventPublisher{Sealer: repository.ContentSealer()}, Now: func() time.Time { return l.clock },
	}
	l.registry = scheduler.NewRegistry()
	l.registry.Register(l.handler)
	l.worker = &scheduler.Worker{Store: repository, Registry: l.registry, Owner: "scheduledmail-test", Now: func() time.Time { return l.clock }}
	return l
}

func (l *liveSend) seedDraft(t *testing.T, id string) mail.Draft {
	t.Helper()
	rfc := []byte("Message-ID: <" + id + "@plainpost.local>\r\nFrom: me@example.test\r\nTo: Ada <ada@example.test>\r\n\r\nexact")
	digest := mail.Digest(rfc)
	ref := mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}, RawID: "42"}
	draft := mail.Draft{ID: mail.DraftID(id), Revision: 1, Subject: "Plans", UpdatedAt: l.clock, LogicalMailbox: l.logical,
		From: []mail.Address{{Mailbox: "me@example.test"}}, To: []mail.Address{{DisplayName: "Ada Lovelace", Mailbox: "ada@example.test"}},
		RFCMessageID: "<" + id + "@plainpost.local>", RFC5322: rfc, ContentDigest: digest[:], ProviderRef: &ref, SyncState: mail.DraftAppended}
	if err := l.repository.SaveDraft(context.Background(), l.account, draft, 0); err != nil {
		t.Fatal(err)
	}
	return draft
}

// save is a device's save of new content, based on the revision it read.
func (l *liveSend) save(draftID mail.DraftID, based uint64, body string) (mail.Draft, error) {
	ctx := context.Background()
	current, err := l.repository.ReadDraft(ctx, l.account, draftID)
	if err != nil {
		return mail.Draft{}, err
	}
	next := current.Clone()
	next.Revision = based + 1
	next.RFC5322 = []byte("Message-ID: " + current.RFCMessageID + "\r\nFrom: me@example.test\r\nTo: Ada <ada@example.test>\r\n\r\n" + body)
	digest := mail.Digest(next.RFC5322)
	next.ContentDigest = digest[:]
	next.UpdatedAt = l.clock
	return next, l.repository.SaveDraft(ctx, l.account, next, based)
}

func (l *liveSend) schedule(t *testing.T, jobID, draftID string) {
	t.Helper()
	device, _ := identity.ParseDeviceID("20000000-0000-4000-8000-000000000802")
	due := l.due
	op := scheduler.SignedOperation{IdempotencyKey: "op-" + jobID, Digest: sha256.Sum256([]byte(jobID)), Device: device, LogicalMailbox: l.logical, AuthorityEpoch: 1,
		Operation: scheduler.OperationSchedule, JobID: jobID, JobKind: scheduler.KindScheduledSend, DueAt: &due,
		Payload: []byte(`{"draft_id":"` + draftID + `","to":["Ada Lovelace <ada@example.test>"],"subject":"Plans"}`)}
	if result, err := l.repository.ApplyScheduledJobOperation(context.Background(), l.account, op, l.registry); err != nil || result.State != scheduler.ResultApplied {
		t.Fatalf("schedule %s = %#v, %v", jobID, result, err)
	}
}

func (l *liveSend) runOnce(t *testing.T) {
	t.Helper()
	if err := l.worker.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce = %v", err)
	}
}

func (l *liveSend) jobState(t *testing.T, jobID string) string {
	t.Helper()
	var state string
	if err := l.pool.QueryRow(context.Background(), "SELECT state FROM node_scheduled_jobs WHERE account_id=$1 AND id=$2", l.account.String(), jobID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

func (l *liveSend) draft(t *testing.T, id mail.DraftID) mail.Draft {
	t.Helper()
	draft, err := l.repository.ReadDraft(context.Background(), l.account, id)
	if err != nil {
		t.Fatal(err)
	}
	return draft
}

// pushes lists the recorded typed pushes as "kind: preview", opening each
// sealed preview.
func (l *liveSend) pushes(t *testing.T) []string {
	t.Helper()
	ctx := context.Background()
	rows, err := l.pool.Query(ctx, "SELECT kind, event_id, preview, preview_sealed FROM node_notification_events WHERE account_id=$1 ORDER BY sequence", l.account.String())
	if err != nil {
		t.Fatal(err)
	}
	type stored struct {
		kind, id, preview string
		sealed            []byte
	}
	var events []stored
	for rows.Next() {
		var event stored
		if err := rows.Scan(&event.kind, &event.id, &event.preview, &event.sealed); err != nil {
			t.Fatal(err)
		}
		events = append(events, event)
	}
	rows.Close()
	var result []string
	for _, event := range events {
		preview := event.preview
		if event.sealed != nil {
			opened, err := l.repository.ContentSealer().Open(ctx, contentseal.NotificationPreview, contentseal.Row(l.account.String(), event.id), event.sealed)
			if err != nil {
				t.Fatal(err)
			}
			preview = string(opened)
		}
		result = append(result, event.kind+": "+preview)
	}
	return result
}

func TestLiveScheduledSendRunsOnceThroughTheWorker(t *testing.T) {
	l := newLiveSend(t)
	l.seedDraft(t, "drf_a")
	l.schedule(t, "job-1", "drf_a")
	l.runOnce(t) // not due yet
	if len(l.runner.ops) != 0 || l.jobState(t, "job-1") != "scheduled" {
		t.Fatalf("ran before due: ops=%d state=%s", len(l.runner.ops), l.jobState(t, "job-1"))
	}
	l.clock = l.due
	l.runOnce(t)
	l.runOnce(t)
	if len(l.runner.ops) != 1 || l.jobState(t, "job-1") != "done" || l.draft(t, "drf_a").SyncState != mail.DraftDeletePending {
		t.Fatalf("ops=%d state=%s draft=%s", len(l.runner.ops), l.jobState(t, "job-1"), l.draft(t, "drf_a").SyncState)
	}
	if pushes := l.pushes(t); len(pushes) != 1 || pushes[0] != "scheduled_send_sent: Sent to Ada" {
		t.Fatalf("pushes = %q", pushes)
	}
	// The same job run again (its lease expired before it was marked done) changes nothing.
	if err := l.handler.Run(context.Background(), scheduler.Job{ID: "job-1", AccountID: l.account.String(), Kind: scheduler.KindScheduledSend, DueAt: l.due,
		Payload: []byte(`{"draft_id":"drf_a"}`), Attempts: 2, MailboxID: identity.EncodeLogicalMailboxID(l.logical)}, scheduler.Outcome{}); err != nil {
		t.Fatalf("rerun = %v", err)
	}
	if len(l.runner.ops) != 1 || len(l.pushes(t)) != 1 {
		t.Fatalf("rerun: ops=%d pushes=%q", len(l.runner.ops), l.pushes(t))
	}
}

// failingFinish is the journal failing to record the provider's answer once.
type failingFinish struct {
	*postgres.Repository
	failures int
}

func (f *failingFinish) FinishScheduledSend(ctx context.Context, account identity.AccountID, jobID string, outcome provider.OperationOutcome, reason string, now time.Time) error {
	if f.failures > 0 {
		f.failures--
		return errors.New("database unavailable")
	}
	return f.Repository.FinishScheduledSend(ctx, account, jobID, outcome, reason, now)
}

func TestLiveScheduledSendNeverResendsAfterTheProviderAcceptedButBeforeTheJournalFinished(t *testing.T) {
	l := newLiveSend(t)
	l.seedDraft(t, "drf_a")
	l.schedule(t, "job-1", "drf_a")
	l.handler.Sends = &failingFinish{Repository: l.repository, failures: 1}
	l.clock = l.due
	l.runOnce(t)
	if len(l.runner.ops) != 1 || l.jobState(t, "job-1") != "scheduled" || l.draft(t, "drf_a").SyncState != mail.DraftSendPending {
		t.Fatalf("after the accepted submit: ops=%d state=%s draft=%s", len(l.runner.ops), l.jobState(t, "job-1"), l.draft(t, "drf_a").SyncState)
	}
	if record, err := l.repository.ScheduledSendRecordByJob(context.Background(), l.account, "job-1"); err != nil || record.State != postgres.ScheduledSendSending {
		t.Fatalf("record = %#v, %v", record, err)
	}
	l.clock = l.clock.Add(scheduler.Backoff(1) + time.Second)
	l.runOnce(t)
	if len(l.runner.ops) != 1 {
		t.Fatalf("the message was submitted %d times", len(l.runner.ops))
	}
	if l.jobState(t, "job-1") != "failed" || l.draft(t, "drf_a").SyncState != mail.DraftSendUncertain {
		t.Fatalf("state=%s draft=%s", l.jobState(t, "job-1"), l.draft(t, "drf_a").SyncState)
	}
	if pushes := l.pushes(t); len(pushes) != 1 || pushes[0] != "scheduled_send_failed: "+uncertainPreview {
		t.Fatalf("pushes = %q", pushes)
	}
}

func TestLiveScheduledSendEndsQuietlyForADraftDeletedOrSentBeforeDue(t *testing.T) {
	for name, settle := range map[string]func(*mail.Draft){
		"deleted": func(d *mail.Draft) {
			deletedAt := d.UpdatedAt
			d.SyncState, d.DeletedAt = mail.DraftDeletePending, &deletedAt
		},
		"sent by a device": func(d *mail.Draft) { d.SyncState = mail.DraftSendPending },
	} {
		t.Run(name, func(t *testing.T) {
			l := newLiveSend(t)
			draft := l.seedDraft(t, "drf_a")
			l.schedule(t, "job-1", "drf_a")
			next := draft.Clone()
			next.Revision++
			settle(&next)
			if err := l.repository.SaveDraft(context.Background(), l.account, next, draft.Revision); err != nil {
				t.Fatal(err)
			}
			l.clock = l.due
			l.runOnce(t)
			if len(l.runner.ops) != 0 || l.jobState(t, "job-1") != "done" || len(l.pushes(t)) != 0 {
				t.Fatalf("ops=%d state=%s pushes=%q", len(l.runner.ops), l.jobState(t, "job-1"), l.pushes(t))
			}
			if _, err := l.repository.ScheduledSendRecordByJob(context.Background(), l.account, "job-1"); !errors.Is(err, mail.ErrNotFound) {
				t.Fatalf("nothing began: %v", err)
			}
		})
	}
}

// editBeforeBegin saves a device's edit right after the handler's first read, so its Begin
// meets a newer revision.
type editBeforeBegin struct {
	l      *liveSend
	t      *testing.T
	edited bool
}

func (e *editBeforeBegin) ReadDraft(ctx context.Context, account identity.AccountID, id mail.DraftID) (mail.Draft, error) {
	draft, err := e.l.repository.ReadDraft(ctx, account, id)
	if err == nil && !e.edited {
		e.edited = true
		if _, saveErr := e.l.save(id, draft.Revision, "edited just before the send"); saveErr != nil {
			e.t.Errorf("the edit before Begin = %v", saveErr)
		}
	}
	return draft, err
}

func TestLiveScheduledSendSendsAnEditSavedBeforeBeginAndRefusesOneAfter(t *testing.T) {
	l := newLiveSend(t)
	l.seedDraft(t, "drf_a")
	l.schedule(t, "job-1", "drf_a")
	l.handler.Drafts = &editBeforeBegin{l: l, t: t}
	var during error
	l.runner.during = func() {
		// A device saves an edit based on the revision it last read (the edited one) while the
		// submit is in flight: the draft is send_pending at a newer revision, so it is refused.
		_, during = l.save("drf_a", 2, "too late")
	}
	l.clock = l.due.Add(3 * time.Hour) // the Node was down at the due time
	l.runOnce(t)
	if len(l.runner.ops) != 1 || !containsBody(l.runner.ops[0].Submit.Message, "edited just before the send") {
		t.Fatalf("ops = %d; sent %q", len(l.runner.ops), l.runner.ops[0].Submit.Message)
	}
	if !errors.Is(during, mail.ErrRevisionMismatch) && !errors.Is(during, mail.ErrConflict) {
		t.Fatalf("a save after Begin = %v; want it refused", during)
	}
	settled := l.draft(t, "drf_a")
	if settled.SyncState != mail.DraftDeletePending || !containsBody(settled.RFC5322, "edited just before the send") || l.jobState(t, "job-1") != "done" {
		t.Fatalf("draft %s %q, job %s", settled.SyncState, settled.RFC5322, l.jobState(t, "job-1"))
	}
	if pushes := l.pushes(t); len(pushes) != 1 || pushes[0] != "scheduled_send_late: Sent 3 h late to Ada" {
		t.Fatalf("pushes = %q", pushes)
	}
}

func containsBody(message []byte, body string) bool {
	return len(message) >= len(body) && string(message[len(message)-len(body):]) == body
}

// A Node restarting (the runtime not admitting mutations yet) at the due time hands the draft
// back and sends it on the retry, once, on time enough not to say "late".
func TestLiveScheduledSendRetriesALaneThatNeverStartedAndSendsOnce(t *testing.T) {
	l := newLiveSend(t)
	l.seedDraft(t, "drf_a")
	l.schedule(t, "job-1", "drf_a")
	l.runner.errs = []error{fmt.Errorf("%w: %w", ingest.ErrMailboxUnavailable, errors.New("sync runtime client API is unavailable"))}
	l.clock = l.due
	l.runOnce(t)
	if len(l.runner.ops) != 0 || l.jobState(t, "job-1") != "scheduled" || l.draft(t, "drf_a").SyncState != mail.DraftAppended || len(l.pushes(t)) != 0 {
		t.Fatalf("after the lane failed: ops=%d state=%s draft=%s pushes=%q", len(l.runner.ops), l.jobState(t, "job-1"), l.draft(t, "drf_a").SyncState, l.pushes(t))
	}
	if _, err := l.repository.ScheduledSendRecordByJob(context.Background(), l.account, "job-1"); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("the attempt left a journal row: %v", err)
	}
	l.clock = l.clock.Add(scheduler.Backoff(1) + time.Second)
	l.runOnce(t)
	l.runOnce(t)
	if len(l.runner.ops) != 1 || l.jobState(t, "job-1") != "done" || l.draft(t, "drf_a").SyncState != mail.DraftDeletePending {
		t.Fatalf("ops=%d state=%s draft=%s", len(l.runner.ops), l.jobState(t, "job-1"), l.draft(t, "drf_a").SyncState)
	}
	if pushes := l.pushes(t); len(pushes) != 1 || pushes[0] != "scheduled_send_sent: Sent to Ada" {
		t.Fatalf("pushes = %q", pushes)
	}
}

// testContentKeys is the package tests' one content key provider: every
// repository a test opens seals under it.
var testContentKeys = tenantkeystest.NewEphemeral()

// The send reads the sealed draft: the provider receives its exact plaintext RFC 5322,
// though the stored row holds none.
func TestLiveScheduledSendReadsSealedDraft(t *testing.T) {
	l := newLiveSend(t)
	seeded := l.seedDraft(t, "drf_sealed")
	ctx := context.Background()
	var plain, sealed []byte
	if err := l.pool.QueryRow(ctx, "SELECT rfc5322, rfc5322_sealed FROM node_drafts WHERE account_id=$1 AND id='drf_sealed'", l.account.String()).Scan(&plain, &sealed); err != nil {
		t.Fatal(err)
	}
	if len(plain) != 0 || sealed == nil || bytes.Contains(sealed, []byte("exact")) {
		t.Fatalf("stored rfc5322=%q sealed=%d bytes; want a sealed draft", plain, len(sealed))
	}
	l.schedule(t, "job-sealed", "drf_sealed")
	l.clock = l.due
	l.runOnce(t)
	if len(l.runner.ops) != 1 || !bytes.Equal(l.runner.ops[0].Submit.Message, seeded.RFC5322) || l.jobState(t, "job-sealed") != "done" {
		t.Fatalf("ops = %d, job %s; want the exact draft submitted", len(l.runner.ops), l.jobState(t, "job-sealed"))
	}
}

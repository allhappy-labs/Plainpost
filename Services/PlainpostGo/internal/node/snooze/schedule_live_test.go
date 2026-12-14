package snooze

import (
	"context"
	"crypto/sha256"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/tenantkeystest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/internal/node/userrecord"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// liveSnoozeNode is a migrated Node database in its own schema, with the real snooze handler
// registered, and one Inbox conversation T (m1, m2) in a generic IMAP account.
type liveSnoozeNode struct {
	repository *postgres.Repository
	pool       *pgxpool.Pool
	registry   *scheduler.Registry
	logical    identity.LogicalMailboxID
}

func newLiveSnoozeNode(t *testing.T) *liveSnoozeNode {
	t.Helper()
	base := os.Getenv("TEST_POSTGRES_URL")
	if base == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
			t.Fatal("TEST_POSTGRES_URL is required when PLAINPOST_REQUIRE_LIVE_POSTGRES=1")
		}
		t.Skip("TEST_POSTGRES_URL is required for live PostgreSQL tests")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("node_snooze_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	parsed, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	repository, err := postgres.Open(ctx, parsed.String())
	if err != nil {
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
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
		admin.Close()
	})
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureAccount(ctx, account()); err != nil {
		t.Fatal(err)
	}
	node := &liveSnoozeNode{repository: repository, pool: pool, registry: scheduler.NewRegistry(), logical: identity.LogicalMailboxID([32]byte{7})}
	node.exec(t, "INSERT INTO node_logical_mailboxes(account_id,id,authority_epoch) VALUES($1,$2,1)", testAccount, node.logical.Bytes())
	if err := repository.EnsureProviderMailbox(ctx, account(), node.logical, "INBOX", 1); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureProviderMailboxRole(ctx, account(), node.logical, "INBOX", 1, provider.SpecialUseInbox); err != nil {
		t.Fatal(err)
	}
	node.exec(t, "INSERT INTO node_threads(account_id,id) VALUES($1,'T')", testAccount)
	for index, id := range []string{"m1", "m2"} {
		node.exec(t, `INSERT INTO node_messages(account_id,id,thread_id,sender,subject,received_at,search_document,rfc_message_id) VALUES($1,$2,'T','Ada','Plans',$3,to_tsvector('simple',''),$4)`,
			testAccount, id, time.Unix(int64(100*(index+1)), 0), "<"+id+"@x>")
		node.exec(t, `INSERT INTO node_memberships(account_id,logical_mailbox,provider_mailbox_id,epoch,raw_id,message_id) VALUES($1,$2,'INBOX',1,$3,$3)`, testAccount, node.logical.Bytes(), id)
	}
	Register(node.registry, ingest.NewRegistry(), Dependencies{Repository: repository, Actions: ingest.ActionQueue{}, Events: notification.EventPublisher{Sealer: repository.ContentSealer()}, Now: time.Now})
	return node
}

func (node *liveSnoozeNode) exec(t *testing.T, statement string, args ...any) {
	t.Helper()
	if _, err := node.pool.Exec(context.Background(), statement, args...); err != nil {
		t.Fatalf("%s: %v", statement, err)
	}
}

func (node *liveSnoozeNode) schedule(t *testing.T, key, jobID, messageID string) string {
	t.Helper()
	state, err := node.apply(key, jobID, messageID, scheduler.OperationSchedule)
	if err != nil {
		t.Fatalf("schedule %s/%s: %v", key, jobID, err)
	}
	return state
}

// apply sends one signed snooze_return operation (schedule or cancel) and returns its result.
func (node *liveSnoozeNode) apply(key, jobID, messageID, operation string) (string, error) {
	device, _ := identity.ParseDeviceID("20000000-0000-4000-8000-000000000802")
	op := scheduler.SignedOperation{IdempotencyKey: key, Digest: sha256.Sum256([]byte(key + jobID)), Device: device, LogicalMailbox: node.logical, AuthorityEpoch: 1,
		Operation: operation, JobID: jobID}
	if operation == scheduler.OperationSchedule {
		due := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
		op.JobKind, op.DueAt, op.Payload = scheduler.KindSnoozeReturn, &due, []byte(`{"message_id":"`+messageID+`","subject":"Plans","sender":"Ada"}`)
	}
	result, err := node.repository.ApplyScheduledJobOperation(context.Background(), account(), op, node.registry)
	return result.State, err
}

func (node *liveSnoozeNode) snoozeState(t *testing.T, jobID string) string {
	t.Helper()
	snooze, err := node.repository.SnoozeByJob(context.Background(), account(), jobID)
	if err != nil {
		t.Fatalf("snooze %s: %v", jobID, err)
	}
	return snooze.State
}

func (node *liveSnoozeNode) count(t *testing.T, table string) int {
	t.Helper()
	var count int
	if err := node.pool.QueryRow(context.Background(), "SELECT count(*) FROM "+table+" WHERE account_id=$1", testAccount).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// Two devices snooze one conversation under different jobs: the second is refused, so the
// conversation has one snooze and one job. The first device's retry of its own operation is
// answered as before, and a conversation whose snooze ended can be snoozed again.
func TestLiveASecondSnoozeOfTheSameConversationIsRefused(t *testing.T) {
	node := newLiveSnoozeNode(t)
	ctx := context.Background()
	if state := node.schedule(t, "op-1", "sjob-1", "m2"); state != scheduler.ResultApplied {
		t.Fatalf("first snooze = %s", state)
	}
	if state := node.schedule(t, "op-2", "sjob-2", "m1"); state != scheduler.ResultRejected {
		t.Fatalf("second snooze of the conversation = %s", state)
	}
	if snoozes, jobs := node.count(t, "node_snoozes"), node.count(t, "node_scheduled_jobs"); snoozes != 1 || jobs != 1 {
		t.Fatalf("snoozes=%d jobs=%d; want the first only", snoozes, jobs)
	}
	// The same operation again (a retry after a lost response) gets its recorded answer.
	if state := node.schedule(t, "op-1", "sjob-1", "m2"); state != scheduler.ResultApplied {
		t.Fatalf("retry of the first snooze = %s", state)
	}
	// The same job under a new key changes nothing: the job exists.
	if state := node.schedule(t, "op-3", "sjob-1", "m2"); state != scheduler.ResultRejected {
		t.Fatalf("the first job scheduled again = %s", state)
	}
	if snoozes := node.count(t, "node_snoozes"); snoozes != 1 {
		t.Fatalf("snoozes=%d", snoozes)
	}
	// The unique index holds even without the handler's check.
	err := node.repository.Transact(ctx, func(tx pgx.Tx) error {
		return node.repository.InsertSnooze(ctx, tx, postgres.Snooze{AccountID: account(), JobID: "sjob-x", LogicalMailbox: node.logical, ThreadID: "T",
			WakeAt: time.Now().Add(time.Hour), Refs: []postgres.SnoozeRef{{MessageID: "m1", RFCMessageID: "<m1@x>"}}, State: postgres.SnoozeActive})
	})
	if err != postgres.ErrSnoozeAlreadySnoozed {
		t.Fatalf("a second live snooze row = %v", err)
	}
	node.exec(t, "UPDATE node_snoozes SET state='returned' WHERE account_id=$1 AND job_id='sjob-1'", testAccount)
	if state := node.schedule(t, "op-4", "sjob-2", "m1"); state != scheduler.ResultApplied {
		t.Fatalf("snoozing again after the return = %s", state)
	}
}

// On generic IMAP a message without a Message-ID gets a new Node ID when moved, so nothing
// could find it in the folder again: such a conversation is refused. Gmail keeps its IDs.
func TestLiveAConversationWithoutAMessageIDIsSnoozedOnlyOnGmail(t *testing.T) {
	for _, kind := range []string{"generic", "gmail", ""} {
		t.Run("kind="+kind, func(t *testing.T) {
			node := newLiveSnoozeNode(t)
			node.exec(t, "UPDATE node_messages SET rfc_message_id=NULL WHERE account_id=$1 AND id='m1'", testAccount)
			if kind != "" {
				var profile any // a generic account's profile; Gmail has none
				if kind == "generic" {
					profile = `{"SyncMailboxIDs":[]}`
				}
				node.exec(t, `INSERT INTO node_provider_session_configs(account_id,logical_mailbox,provider_kind,imap_username,smtp_username,generic_profile,enabled)
					VALUES($1,$2,$3,'ada','ada',$4::jsonb,true)`, testAccount, node.logical.Bytes(), kind, profile)
			}
			_, err := node.repository.InboxThreadMembers(context.Background(), account(), node.logical, "m2")
			state := node.schedule(t, "op-1", "sjob-1", "m2")
			if kind == "gmail" {
				if err != nil || state != scheduler.ResultApplied {
					t.Fatalf("gmail: %v %s", err, state)
				}
				return
			}
			if err != postgres.ErrSnoozeNoMessageID || err.Error() != "A reminder can't be set on this conversation." || state != scheduler.ResultRejected || node.count(t, "node_snoozes") != 0 {
				t.Fatalf("%q: %v %s", kind, err, state)
			}
		})
	}
}

// Two devices snooze one conversation at the same moment under different jobs: exactly one is
// applied and the other rejected, and neither is an error (a serialization conflict retries,
// then finds the first snooze; the unique index backs it).
func TestLiveTwoConcurrentSnoozesOfOneConversationApplyOnce(t *testing.T) {
	for round := 0; round < 5; round++ {
		node := newLiveSnoozeNode(t)
		start := make(chan struct{})
		type answer struct {
			state string
			err   error
		}
		answers := make(chan answer, 2)
		for index, message := range []string{"m1", "m2"} {
			go func(key, job, message string) {
				<-start
				state, err := node.apply(key, job, message, scheduler.OperationSchedule)
				answers <- answer{state, err}
			}(fmt.Sprintf("op-%d", index), fmt.Sprintf("sjob-%d", index), message)
		}
		close(start)
		applied, rejected := 0, 0
		for range 2 {
			got := <-answers
			if got.err != nil {
				t.Fatalf("round %d: %v", round, got.err)
			}
			switch got.state {
			case scheduler.ResultApplied:
				applied++
			case scheduler.ResultRejected:
				rejected++
			}
		}
		if applied != 1 || rejected != 1 || node.count(t, "node_snoozes") != 1 || node.count(t, "node_scheduled_jobs") != 1 {
			t.Fatalf("round %d: applied=%d rejected=%d snoozes=%d jobs=%d", round, applied, rejected, node.count(t, "node_snoozes"), node.count(t, "node_scheduled_jobs"))
		}
	}
}

// Every way a snooze_return job ends takes its snooze out of the live states, so the
// conversation can be snoozed again: a failure (the FailureObserver), a lease that expired on
// the last attempt, and a cancel. Account removal deletes the rows
// (TestLiveRemovingAMailAccountDeletesItsSnoozes).
func TestLiveEveryEndOfASnoozeJobFreesTheConversation(t *testing.T) {
	ctx := context.Background()
	ends := map[string]func(t *testing.T, node *liveSnoozeNode){
		"failed": func(t *testing.T, node *liveSnoozeNode) {
			node.exec(t, "UPDATE node_scheduled_jobs SET due_at=clock_timestamp() - interval '1 minute' WHERE account_id=$1", testAccount)
			claims, err := node.repository.ClaimDueJobs(ctx, "test-owner", time.Now(), time.Minute, 4)
			if err != nil || len(claims) != 1 {
				t.Fatalf("claims = %v, %v", claims, err)
			}
			handler, _ := node.registry.Handler(scheduler.KindSnoozeReturn)
			observer := handler.(scheduler.FailureObserver)
			if err := node.repository.FailJob(ctx, claims[0], time.Now(), partialReturnReason, func(ctx context.Context, tx scheduler.Tx) error {
				return observer.OnFailed(ctx, tx, claims[0].Job, partialReturnReason)
			}); err != nil {
				t.Fatal(err)
			}
		},
		"lease expired on the last attempt": func(t *testing.T, node *liveSnoozeNode) {
			node.exec(t, `UPDATE node_scheduled_jobs SET state='running', lease_owner='gone', lease_until=clock_timestamp() - interval '1 minute',
				attempts=6, due_at=clock_timestamp() - interval '1 hour' WHERE account_id=$1`, testAccount)
			worker := &scheduler.Worker{Store: node.repository, Registry: node.registry, Owner: "test-worker"}
			if err := worker.RunOnce(ctx); err != nil {
				t.Fatal(err)
			}
		},
		"cancelled": func(t *testing.T, node *liveSnoozeNode) {
			if state, err := node.apply("op-cancel", "sjob-1", "", scheduler.OperationCancel); err != nil || state != scheduler.ResultApplied {
				t.Fatalf("cancel = %s, %v", state, err)
			}
		},
	}
	for name, end := range ends {
		for _, live := range []string{postgres.SnoozeAwaitingFolder, postgres.SnoozeActive, postgres.SnoozeReturning} {
			t.Run(name+" from "+live, func(t *testing.T) {
				node := newLiveSnoozeNode(t)
				if state := node.schedule(t, "op-1", "sjob-1", "m2"); state != scheduler.ResultApplied {
					t.Fatalf("snooze = %s", state)
				}
				node.exec(t, "UPDATE node_snoozes SET state=$2, folder_path='Plainpost/Snoozed' WHERE account_id=$1 AND job_id='sjob-1'", testAccount, live)
				end(t, node)
				if state := node.snoozeState(t, "sjob-1"); state == postgres.SnoozeAwaitingFolder || state == postgres.SnoozeActive || state == postgres.SnoozeReturning {
					t.Fatalf("the ended job left its snooze %s", state)
				}
				if state := node.schedule(t, "op-2", "sjob-2", "m1"); state != scheduler.ResultApplied {
					t.Fatalf("snoozing the conversation again = %s", state)
				}
			})
		}
	}
}

// testContentKeys is the package tests' one content key provider: every
// repository a test opens seals under it.
var testContentKeys = tenantkeystest.NewEphemeral()

// A device reads conversation_key back from job listings: the Node keeps the signed payload's
// bytes whatever it reads from them, through a schedule and an update.
func TestLiveJobListingKeepsTheRawPayload(t *testing.T) {
	node := newLiveSnoozeNode(t)
	device, _ := identity.ParseDeviceID("20000000-0000-4000-8000-000000000802")
	raw := []byte(`{"message_id":"m1","subject":"Plans","sender":"Ada","manual":false,"mode":"if_no_reply","conversation_key":"thread:abc","future":{"b":1,"a":2}}`)
	due := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	op := scheduler.SignedOperation{IdempotencyKey: "raw-1", Digest: sha256.Sum256(raw), Device: device, LogicalMailbox: node.logical, AuthorityEpoch: 1,
		Operation: scheduler.OperationSchedule, JobID: "raw-job", JobKind: scheduler.KindSnoozeReturn, DueAt: &due, Payload: raw}
	if _, err := node.repository.ApplyScheduledJobOperation(context.Background(), account(), op, node.registry); err != nil {
		t.Fatal(err)
	}
	updated := []byte(`{"message_id":"m1","subject":"Plans","sender":"Ada","manual":false,"mode":"regardless","conversation_key":"thread:abc"}`)
	later := due.Add(time.Hour)
	update := scheduler.SignedOperation{IdempotencyKey: "raw-2", Digest: sha256.Sum256(updated), Device: device, LogicalMailbox: node.logical, AuthorityEpoch: 1,
		Operation: scheduler.OperationUpdate, JobID: "raw-job", DueAt: &later, Payload: updated}
	jobs, err := node.repository.ScheduledJobs(context.Background(), account(), node.logical, scheduler.KindSnoozeReturn)
	if err != nil || len(jobs) != 1 || string(jobs[0].Payload) != string(raw) {
		t.Fatalf("listed = %+v, %v", jobs, err)
	}
	if _, err := node.repository.ApplyScheduledJobOperation(context.Background(), account(), update, node.registry); err != nil {
		t.Fatal(err)
	}
	jobs, err = node.repository.ScheduledJobs(context.Background(), account(), node.logical, scheduler.KindSnoozeReturn)
	if err != nil || len(jobs) != 1 || string(jobs[0].Payload) != string(updated) {
		t.Fatalf("listed after the update = %+v, %v", jobs, err)
	}
	snooze, err := node.repository.SnoozeByJob(context.Background(), account(), "raw-job")
	if err != nil || snooze.Mode != postgres.SnoozeModeRegardless {
		t.Fatalf("snooze = %+v, %v", snooze, err)
	}
}

// liveReturnJob is a snooze at its last step: active in the folder, moves back finished. reply
// runs the real wake hook first.
func (node *liveSnoozeNode) returnJob(t *testing.T, jobID, messageID, extra string, reply bool) (*ReturnHandler, scheduler.Job) {
	t.Helper()
	ctx := context.Background()
	device, _ := identity.ParseDeviceID("20000000-0000-4000-8000-000000000802")
	payload := []byte(`{"message_id":"` + messageID + `","subject":"Plans","sender":"Ada"` + extra + `}`)
	due := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	op := scheduler.SignedOperation{IdempotencyKey: "r-" + jobID, Digest: sha256.Sum256(payload), Device: device, LogicalMailbox: node.logical, AuthorityEpoch: 1,
		Operation: scheduler.OperationSchedule, JobID: jobID, JobKind: scheduler.KindSnoozeReturn, DueAt: &due, Payload: payload}
	if _, err := node.repository.ApplyScheduledJobOperation(ctx, account(), op, node.registry); err != nil {
		t.Fatal(err)
	}
	node.exec(t, "UPDATE node_snoozes SET state='active', folder_path='Plainpost/Snoozed' WHERE account_id=$1 AND job_id=$2", testAccount, jobID)
	if reply {
		hook := &WakeHook{Snoozes: node.repository, Jobs: node.repository, Senders: node.repository, Now: time.Now}
		err := node.repository.Transact(ctx, func(tx pgx.Tx) error {
			_, err := hook.OnInbound(ctx, tx, []ingest.InboundMessage{{AccountID: testAccount, MailboxID: identity.EncodeLogicalMailboxID(node.logical),
				MessageID: "reply-" + jobID, ThreadID: "T", From: "ada@example.test", InInbox: true}})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	node.exec(t, "UPDATE node_snoozes SET state='returning' WHERE account_id=$1 AND job_id=$2", testAccount, jobID)
	queue := ingest.ActionQueue{}
	err := node.repository.Transact(ctx, func(tx pgx.Tx) error {
		_, err := queue.Enqueue(ctx, tx, ingest.Action{AccountID: testAccount, MailboxID: identity.EncodeLogicalMailboxID(node.logical), MessageID: messageID,
			Kind: ingest.ActionMove, DestinationRole: "inbox", Source: actionSource, SourceRef: outRef(jobID)})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	node.exec(t, "UPDATE node_ingest_actions SET state='done' WHERE account_id=$1 AND source_ref=$2", testAccount, outRef(jobID))
	handler := &ReturnHandler{Snoozes: node.repository, Folders: node.repository, Actions: queue, Status: node.repository, Tx: node.repository,
		Events: notification.EventPublisher{Sealer: node.repository.ContentSealer()}, Silencer: node.repository, Records: node.repository,
		NodeDevice: func(context.Context, identity.AccountID) identity.DeviceID { return testNodeDevice }, Now: time.Now}
	return handler, scheduler.Job{ID: jobID, AccountID: testAccount, Kind: scheduler.KindSnoozeReturn, DueAt: due, Payload: payload, MailboxID: identity.EncodeLogicalMailboxID(node.logical)}
}

func (node *liveSnoozeNode) returnRecords(t *testing.T) map[string]string {
	t.Helper()
	page, err := node.repository.UserRecordChanges(context.Background(), account(), 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]string{}
	for _, record := range page.Records {
		if record.Kind == userrecord.KindReminderReturn {
			found[record.RecordID] = string(record.Payload)
		}
	}
	return found
}

func TestLiveTimedReturnWritesReturnRecord(t *testing.T) {
	node := newLiveSnoozeNode(t)
	handler, job := node.returnJob(t, "timed", "m1", "", false)
	if err := handler.Run(context.Background(), job, scheduler.Outcome{}); err != nil {
		t.Fatal(err)
	}
	records := node.returnRecords(t)
	if !strings.Contains(records["timed"], `"rfcMessageIDs":["<m1@x>","<m2@x>"]`) || !strings.Contains(records["timed"], `"threadID":"T"`) || !strings.Contains(records["timed"], `"jobID":"timed"`) {
		t.Fatalf("record = %q", records["timed"])
	}
	// The rerun after a lost lease neither fails nor writes again.
	if err := handler.Run(context.Background(), job, scheduler.Outcome{}); err != nil {
		t.Fatal(err)
	}
	if got := node.returnRecords(t); got["timed"] != records["timed"] {
		t.Fatalf("after the rerun: %v", got)
	}
}

func TestLiveReplyWakeWritesNoReturnRecord(t *testing.T) {
	node := newLiveSnoozeNode(t)
	handler, job := node.returnJob(t, "woken", "m1", `,"mode":"if_no_reply"`, true)
	if err := handler.Run(context.Background(), job, scheduler.Outcome{}); err != nil {
		t.Fatal(err)
	}
	if records := node.returnRecords(t); len(records) != 0 {
		t.Fatalf("records = %v", records)
	}
	if got := node.snoozeState(t, "woken"); got != postgres.SnoozeReturned {
		t.Fatalf("state = %s", got)
	}
}

func TestLiveManualReturnWritesNoReturnRecord(t *testing.T) {
	node := newLiveSnoozeNode(t)
	handler, job := node.returnJob(t, "manual", "m1", `,"manual":true`, false)
	if err := handler.Run(context.Background(), job, scheduler.Outcome{}); err != nil {
		t.Fatal(err)
	}
	if records := node.returnRecords(t); len(records) != 0 {
		t.Fatalf("records = %v", records)
	}
}

func TestLiveRegardlessReturnAfterReplyWritesReturnRecord(t *testing.T) {
	node := newLiveSnoozeNode(t)
	handler, job := node.returnJob(t, "regardless", "m1", `,"mode":"regardless"`, true)
	snooze, err := node.repository.SnoozeByJob(context.Background(), account(), "regardless")
	if err != nil || snooze.EarlyWake || snooze.WakeReason != "" {
		t.Fatalf("the reply woke it: %+v, %v", snooze, err)
	}
	if err := handler.Run(context.Background(), job, scheduler.Outcome{}); err != nil {
		t.Fatal(err)
	}
	if records := node.returnRecords(t); records["regardless"] == "" {
		t.Fatalf("records = %v", records)
	}
}

// A database failure on the record stays in its savepoint: the snooze's own change and its push
// commit.
func TestLiveRecordWriteFailureStillCommitsTheReturn(t *testing.T) {
	node := newLiveSnoozeNode(t)
	handler, job := node.returnJob(t, "broken", "m1", "", false)
	node.exec(t, "ALTER TABLE node_user_records ADD CONSTRAINT refuse_returns CHECK (kind <> 'reminder_return.v1') NOT VALID")
	if err := handler.Run(context.Background(), job, scheduler.Outcome{}); err != nil {
		t.Fatal(err)
	}
	if got := node.snoozeState(t, "broken"); got != postgres.SnoozeReturned {
		t.Fatalf("state = %s", got)
	}
	if records := node.returnRecords(t); len(records) != 0 {
		t.Fatalf("records = %v", records)
	}
	if got := node.count(t, "node_notification_events"); got != 1 {
		t.Fatalf("events = %d", got)
	}
}

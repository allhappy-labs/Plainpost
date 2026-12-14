package bulkmail

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/tenantkeystest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The live bulk_mail harness (#46): a migrated schema, the real repository, scheduler operations and handler; the
// action worker's outcomes are written through the store's own claim and finish.
type liveBulk struct {
	repository *postgres.Repository
	pool       *pgxpool.Pool
	account    identity.AccountID
	logical    identity.LogicalMailboxID
	registry   *scheduler.Registry
	handler    *Handler
	revision   uint64
}

var liveContentKeys = tenantkeystest.NewEphemeral()

func newLiveBulk(t *testing.T) *liveBulk {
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
	schema := fmt.Sprintf("bulkmail_%d", time.Now().UnixNano())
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
	repository.SetContentSealer(contentseal.New(liveContentKeys, repository.TenantOf))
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
	account, _ := identity.ParseAccountID("6f1c4b8e-2d3a-4f5b-9c7d-1e2f3a4b5c6d")
	var raw [32]byte
	copy(raw[:], "bulkmail-live-mailbox-0000000001")
	logical, err := identity.NewLogicalMailboxID(raw[:])
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureProviderMailbox(ctx, account, logical, "INBOX", 1); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureProviderMailboxRole(ctx, account, logical, "INBOX", 1, provider.SpecialUseInbox); err != nil {
		t.Fatal(err)
	}
	l := &liveBulk{repository: repository, pool: pool, account: account, logical: logical, registry: scheduler.NewRegistry()}
	l.handler = &Handler{Store: repository, Actions: ingest.ActionQueue{}, Status: repository, Tx: repository, Sync: &fakeSync{}}
	l.registry.Register(l.handler)
	return l
}

// deliver commits ids to the Inbox, a page of 200 at a time.
func (l *liveBulk) deliver(t *testing.T, ids []string) {
	t.Helper()
	for start := 0; start < len(ids); start += 200 {
		page := ids[start:min(start+200, len(ids))]
		delta := mail.ProviderDelta{LogicalMailbox: l.logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1},
			ExpectedRevision: l.revision, Revision: l.revision + 1, ExpectedCursor: liveCursor(l.revision), Cursor: liveCursor(l.revision + 1),
			BaselineComplete: true}
		for _, id := range page {
			delta.Messages = append(delta.Messages, mail.Message{ID: mail.MessageID(id), ThreadID: mail.ThreadID("t-" + id), Sender: "ada@example.test",
				Recipients: []string{"me@example.test"}, Subject: "Bulk", Body: id, ReceivedAt: time.Unix(1000, 0).UTC(), RFCMessageID: "<" + id + "@x>",
				From: []mail.Address{{Mailbox: "ada@example.test"}}})
			delta.Memberships = append(delta.Memberships, mail.Membership{LogicalMailbox: l.logical, Provider: delta.Provider, RawID: "INBOX-" + id, MessageID: mail.MessageID(id)})
		}
		if _, err := l.repository.CommitProjectionDelta(context.Background(), l.account, delta); err != nil {
			t.Fatalf("commit page %d = %v", l.revision+1, err)
		}
		l.revision++
	}
}

func liveCursor(revision uint64) string {
	if revision == 0 {
		return ""
	}
	return fmt.Sprintf("cursor-%d", revision)
}

// schedule applies a signed schedule_job of kind and answers its state (applied or rejected).
func (l *liveBulk) schedule(t *testing.T, jobID, kind string, payload []byte) string {
	t.Helper()
	device, _ := identity.ParseDeviceID("20000000-0000-4000-8000-000000000802")
	due := time.Now().UTC().Truncate(time.Second)
	key := "schedule-" + jobID
	result, err := l.repository.ApplyScheduledJobOperation(context.Background(), l.account, scheduler.SignedOperation{
		IdempotencyKey: key, Digest: sha256.Sum256([]byte(key)), Device: device, LogicalMailbox: l.logical, AuthorityEpoch: 1,
		Operation: scheduler.OperationSchedule, JobID: jobID, JobKind: kind, DueAt: &due, Payload: payload}, l.registry)
	if err != nil {
		t.Fatalf("schedule %s = %v", jobID, err)
	}
	return result.State
}

func (l *liveBulk) run(t *testing.T, jobID string, payload []byte) error {
	t.Helper()
	return l.handler.Run(context.Background(), scheduler.Job{ID: jobID, AccountID: l.account.String(), Kind: Kind, DueAt: time.Now(), Payload: payload, MailboxID: identity.EncodeLogicalMailboxID(l.logical)}, scheduler.Outcome{})
}

func (l *liveBulk) setJobState(t *testing.T, jobID, state string) {
	t.Helper()
	if _, err := l.pool.Exec(context.Background(), `UPDATE node_scheduled_jobs SET state=$3,
		lease_owner=CASE WHEN $3='running' THEN 'live' END, lease_until=CASE WHEN $3='running' THEN now()+interval '1 minute' END
		WHERE account_id=$1 AND id=$2`, l.account.String(), jobID, state); err != nil {
		t.Fatal(err)
	}
}

func (l *liveBulk) read(t *testing.T, jobID string) JobRead {
	t.Helper()
	row, err := l.repository.BulkMailJob(context.Background(), l.account, l.logical, jobID)
	if err != nil {
		t.Fatalf("read %s = %v", jobID, err)
	}
	read, err := ReadJob(row)
	if err != nil {
		t.Fatal(err)
	}
	return read
}

// finish claims every queued bulk action and ends it: failed for the IDs in failed, done otherwise. It answers
// the claims it took.
func (l *liveBulk) finish(t *testing.T, failed map[string]bool) []ingest.ClaimedAction {
	t.Helper()
	var all []ingest.ClaimedAction
	for {
		claims, err := l.repository.ClaimIngestActions(context.Background(), "live", time.Now(), time.Minute, 200, ingest.BulkMailActions)
		if err != nil {
			t.Fatal(err)
		}
		if len(claims) == 0 {
			return all
		}
		for _, claim := range claims {
			outcome := ingest.ActionOutcome{State: "done"}
			if failed[claim.Action.MessageID] {
				outcome = ingest.ActionOutcome{State: "failed", Reason: "refused"}
			}
			if err := l.repository.FinishIngestAction(context.Background(), claim, outcome); err != nil {
				t.Fatal(err)
			}
		}
		all = append(all, claims...)
	}
}

func bulkPayload(t *testing.T, action string, ids []string) []byte {
	t.Helper()
	raw := `{"action":"` + action + `","message_ids":["` + strings.Join(ids, `","`) + `"]}`
	if _, err := ParsePayload([]byte(raw)); err != nil {
		t.Fatalf("payload: %v", err)
	}
	return []byte(raw)
}

func sizedPayload(size int) []byte {
	return []byte(`{"p":"` + strings.Repeat("x", size-8) + `"}`)
}

// Migration 0126: a bulk_mail row may hold 160 KiB, every other kind still 16 KiB (the table's own check, below the
// scheduler's).
func TestLiveBulkMailPayloadCapIsPerKind(t *testing.T) {
	l := newLiveBulk(t)
	ctx := context.Background()
	insert := func(id, kind string, size int) error {
		_, err := l.pool.Exec(ctx, "INSERT INTO node_scheduled_jobs(account_id,id,logical_mailbox,kind,due_at,payload) VALUES($1,$2,$3,$4,now(),$5)",
			l.account.String(), id, l.logical.Bytes(), kind, sizedPayload(size))
		return err
	}
	for _, tc := range []struct {
		id, kind string
		size     int
		ok       bool
	}{
		{"bulk-at-cap", Kind, policyBulkCap, true},
		{"bulk-200k", Kind, 200 << 10, false},
		{"bulk-over", Kind, policyBulkCap + 1, false},
		{"send-at-cap", scheduler.KindScheduledSend, 16384, true},
		{"send-over", scheduler.KindScheduledSend, 16385, false},
		{"follow-over", scheduler.KindFollowUp, 16385, false},
	} {
		if err := insert(tc.id, tc.kind, tc.size); (err == nil) != tc.ok {
			t.Errorf("%s (%s, %d bytes) = %v, want ok %v", tc.id, tc.kind, tc.size, err, tc.ok)
		}
	}
	// Through the signed operation: a 160 KiB bulk_mail job is applied only when its handler takes the payload; a
	// scheduled_send of 16385 bytes is rejected before the table sees it.
	ids := make([]string, 0, 5000)
	for i := 0; len(ids) < 5000; i++ {
		ids = append(ids, fmt.Sprintf("message-%05d-%s", i, strings.Repeat("y", 14)))
	}
	payload := bulkPayload(t, ActionArchive, ids)
	if len(payload) <= 16384 || len(payload) > policyBulkCap {
		t.Fatalf("payload is %d bytes", len(payload))
	}
	if state := l.schedule(t, "bulk-5000", Kind, payload); state != scheduler.ResultApplied {
		t.Fatalf("5000-ID bulk_mail job = %s", state)
	}
	l.registry.Register(stubSend{})
	if state := l.schedule(t, "send-big", scheduler.KindScheduledSend, sizedPayload(16385)); state != scheduler.ResultRejected {
		t.Fatalf("16385-byte scheduled_send = %s", state)
	}
	if state := l.schedule(t, "bulk-big", Kind, sizedPayload(policyBulkCap+1)); state != scheduler.ResultRejected {
		t.Fatalf("over-cap bulk_mail = %s", state)
	}
}

const policyBulkCap = scheduler.MaxBulkPayloadBytes

type stubSend struct{}

func (stubSend) Kind() string                                                { return scheduler.KindScheduledSend }
func (stubSend) Run(context.Context, scheduler.Job, scheduler.Outcome) error { return nil }

// A 1000-message archive intent: the first run queues one move per owned message in one transaction, and the read
// lists every payload message once, in payload order, as its action ends.
func TestLiveBulkMailArchiveJobReadsEachMessage(t *testing.T) {
	l := newLiveBulk(t)
	owned := make([]string, 0, 990)
	for i := 0; i < 990; i++ {
		owned = append(owned, fmt.Sprintf("m%04d", i))
	}
	l.deliver(t, owned)
	// The payload's order is the device's, not the store's; ten IDs the mailbox doesn't hold are skipped.
	ids := make([]string, 0, 1000)
	for i := len(owned) - 1; i >= 0; i-- {
		ids = append(ids, owned[i])
		if i%99 == 0 {
			ids = append(ids, fmt.Sprintf("gone-%04d", i))
		}
	}
	if len(ids) != 1000 {
		t.Fatalf("built %d IDs", len(ids))
	}
	payload := bulkPayload(t, ActionArchive, ids)
	if state := l.schedule(t, "bk-archive", Kind, payload); state != scheduler.ResultApplied {
		t.Fatalf("schedule = %s", state)
	}
	if read := l.read(t, "bk-archive"); read.State != "scheduled" || len(read.Messages) != 0 {
		t.Fatalf("before the first run: %+v", read)
	}
	var deferred *scheduler.DeferredError
	if err := l.run(t, "bk-archive", payload); !errors.As(err, &deferred) {
		t.Fatalf("first run = %v", err)
	}
	l.setJobState(t, "bk-archive", "running")
	read := l.read(t, "bk-archive")
	if read.State != "running" || len(read.Messages) != 1000 {
		t.Fatalf("after the first run: state %s, %d messages", read.State, len(read.Messages))
	}
	counts := map[string]int{}
	for index, item := range read.Messages {
		if item.MessageID != ids[index] {
			t.Fatalf("message %d = %s, want %s (payload order)", index, item.MessageID, ids[index])
		}
		counts[item.Outcome]++
	}
	if counts[OutcomeQueued] != 990 || counts[OutcomeSkipped] != 10 {
		t.Fatalf("queued outcomes = %v", counts)
	}
	failed := map[string]bool{"m0007": true, "m0500": true, "m0989": true}
	claims := l.finish(t, failed)
	if len(claims) != 990 {
		t.Fatalf("claimed %d actions", len(claims))
	}
	for _, claim := range claims {
		if claim.Action.Kind != ingest.ActionMove || claim.Action.DestinationRole != "archive" || claim.Action.Source != ActionSource || claim.Action.SourceRef != "bk-archive" {
			t.Fatalf("claim = %+v", claim.Action)
		}
	}
	// Every action ended, some failed: the job fails with the move copy, and the read says which.
	if err := l.run(t, "bk-archive", payload); err == nil || err.Error() != FailureReason {
		t.Fatalf("last run = %v", err)
	}
	l.setJobState(t, "bk-archive", "failed")
	read = l.read(t, "bk-archive")
	counts = map[string]int{}
	for index, item := range read.Messages {
		want := OutcomeDone
		switch {
		case strings.HasPrefix(ids[index], "gone-"):
			want = OutcomeSkipped
		case failed[ids[index]]:
			want = OutcomeFailed
		}
		if item.MessageID != ids[index] || item.Outcome != want {
			t.Fatalf("message %d = %+v, want %s %s", index, item, ids[index], want)
		}
		counts[item.Outcome]++
	}
	if read.State != "failed" || counts[OutcomeDone] != 987 || counts[OutcomeFailed] != 3 || counts[OutcomeSkipped] != 10 {
		t.Fatalf("final read: state %s, %v", read.State, counts)
	}
	// Another kind, another mailbox, another ID: not found.
	if _, err := l.pool.Exec(context.Background(), "INSERT INTO node_scheduled_jobs(account_id,id,logical_mailbox,kind,due_at,payload) VALUES($1,'fu-1',$2,'follow_up',now(),'{}')", l.account.String(), l.logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	var other [32]byte
	copy(other[:], "bulkmail-live-mailbox-0000000002")
	otherLogical, _ := identity.NewLogicalMailboxID(other[:])
	for name, read := range map[string]func() error{
		"other kind": func() error {
			_, err := l.repository.BulkMailJob(context.Background(), l.account, l.logical, "fu-1")
			return err
		},
		"other mailbox": func() error {
			_, err := l.repository.BulkMailJob(context.Background(), l.account, otherLogical, "bk-archive")
			return err
		},
		"missing": func() error {
			_, err := l.repository.BulkMailJob(context.Background(), l.account, l.logical, "bk-none")
			return err
		},
	} {
		if err := read(); !errors.Is(err, mail.ErrNotFound) {
			t.Errorf("%s = %v, want not found", name, err)
		}
	}
}

// Mark read and mark unread queue set_seen on the bulk source, which the bulk worker's claim takes.
func TestLiveBulkMailReadStateJobsQueueSetSeen(t *testing.T) {
	l := newLiveBulk(t)
	l.deliver(t, []string{"r1", "r2", "r3"})
	for action, seen := range map[string]bool{ActionMarkRead: true, ActionMarkUnread: false} {
		jobID := "bk-" + strings.ReplaceAll(action, "_", "-")
		payload := bulkPayload(t, action, []string{"r3", "nope", "r1"})
		if state := l.schedule(t, jobID, Kind, payload); state != scheduler.ResultApplied {
			t.Fatalf("%s schedule = %s", action, state)
		}
		var deferred *scheduler.DeferredError
		if err := l.run(t, jobID, payload); !errors.As(err, &deferred) {
			t.Fatalf("%s first run = %v", action, err)
		}
		claims := l.finish(t, nil)
		if len(claims) != 2 {
			t.Fatalf("%s claimed %d", action, len(claims))
		}
		for _, claim := range claims {
			if claim.Action.Kind != ingest.ActionSetSeen || claim.Action.Seen != seen || claim.Action.DestinationRole != "" || claim.Action.DestinationPath != "" || claim.Action.SourceRef != jobID {
				t.Fatalf("%s claim = %+v", action, claim.Action)
			}
		}
		if err := l.run(t, jobID, payload); err != nil {
			t.Fatalf("%s last run = %v", action, err)
		}
		l.setJobState(t, jobID, "done")
		read := l.read(t, jobID)
		want := fmt.Sprint([]MessageOutcome{{"r3", OutcomeDone}, {"nope", OutcomeSkipped}, {"r1", OutcomeDone}})
		if read.State != "done" || fmt.Sprint(read.Messages) != want {
			t.Fatalf("%s read = %+v", action, read)
		}
	}
}

// #46: a scheduled-jobs listing never reads a core bulk intent's payload. Ten finished intents of 163840 bytes,
// fifty sweeps and fifty Send Laters: the bulk_mail listing carries each intent's size and SHA-256 and no payload,
// a sweep its payload too (an older client is still listed it), Send Later its payload only; the job read still
// names every member of an intent (clientapi's TestScheduledJobsListingStaysWithinTheResponseCap encodes the views).
func TestLiveListingSummarisesBulkIntentsAndTheJobReadKeepsTheirMembers(t *testing.T) {
	l := newLiveBulk(t)
	ctx := context.Background()
	intents := map[string][]byte{}
	members := map[string][]string{}
	for index := range 10 {
		ids := make([]string, 0, 6000)
		// {"action":"archive","message_ids":[]} is 37 bytes; each ID adds itself, its quotes and a comma.
		for size, i := 37-1, 0; ; i++ {
			next := fmt.Sprintf("message-%02d-%05d-%s", index, i, strings.Repeat("z", 16)) // 5000 IDs at most: 33 bytes each
			if size+len(next)+3 > policyBulkCap {
				break
			}
			size += len(next) + 3
			ids = append(ids, next)
		}
		payload := bulkPayload(t, ActionArchive, ids)
		if len(payload) < policyBulkCap-40 {
			t.Fatalf("intent payload is %d bytes", len(payload))
		}
		jobID := fmt.Sprintf("bk-intent-%02d", index)
		if state := l.schedule(t, jobID, Kind, payload); state != scheduler.ResultApplied {
			t.Fatalf("intent %s = %s", jobID, state)
		}
		l.setJobState(t, jobID, "done")
		intents[jobID], members[jobID] = payload, ids
	}
	sweep := []byte(`{"action":"archive","sweep":{"cutoff":"2026-11-01T00:00:00Z","keep_starred":true,"keep_unread":true}}`)
	for index := range 50 {
		if _, err := l.pool.Exec(ctx, `INSERT INTO node_scheduled_jobs(account_id,id,logical_mailbox,kind,due_at,payload,state) VALUES($1,$2,$3,$4,now(),$5,'done')`,
			l.account.String(), fmt.Sprintf("bk-sweep-%02d", index), l.logical.Bytes(), Kind, sweep); err != nil {
			t.Fatal(err)
		}
		if _, err := l.pool.Exec(ctx, `INSERT INTO node_scheduled_jobs(account_id,id,logical_mailbox,kind,due_at,payload,state) VALUES($1,$2,$3,$4,now()+interval '1 day',$5,'scheduled')`,
			l.account.String(), fmt.Sprintf("send-%02d", index), l.logical.Bytes(), scheduler.KindScheduledSend, []byte(`{"draft_id":"d"}`)); err != nil {
			t.Fatal(err)
		}
	}

	jobs, err := l.repository.ScheduledJobs(ctx, l.account, l.logical, Kind)
	if err != nil || len(jobs) != 60 {
		t.Fatalf("bulk listing = %d jobs, %v", len(jobs), err)
	}
	listedBytes := 0
	for _, job := range jobs {
		listedBytes += len(job.Payload)
		if payload, ok := intents[job.ID]; ok {
			sum := sha256.Sum256(payload)
			if job.Payload != nil || job.PayloadBytes != len(payload) || string(job.PayloadDigest) != string(sum[:]) {
				t.Fatalf("intent %s view = %d bytes listed, size %d, digest %x", job.ID, len(job.Payload), job.PayloadBytes, job.PayloadDigest)
			}
			continue
		}
		sum := sha256.Sum256(sweep)
		if string(job.Payload) != string(sweep) || job.PayloadBytes != len(sweep) || string(job.PayloadDigest) != string(sum[:]) {
			t.Fatalf("sweep %s view = %+v", job.ID, job)
		}
	}
	if listedBytes != 50*len(sweep) {
		t.Fatalf("the listing read %d payload bytes", listedBytes)
	}
	sends, err := l.repository.ScheduledJobs(ctx, l.account, l.logical, scheduler.KindScheduledSend)
	if err != nil || len(sends) != 50 || string(sends[0].Payload) != `{"draft_id":"d"}` || sends[0].PayloadDigest != nil || sends[0].PayloadBytes != 16 {
		t.Fatalf("Send Later listing = %d jobs (%+v), %v", len(sends), sends[0], err)
	}

	for jobID, ids := range members {
		read := l.read(t, jobID)
		if read.State != "done" || len(read.Messages) != len(ids) || read.Messages[0].MessageID != ids[0] || read.Messages[len(ids)-1].MessageID != ids[len(ids)-1] {
			t.Fatalf("read %s = %s, %d messages; want %d", jobID, read.State, len(read.Messages), len(ids))
		}
	}
}

package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// insertTestJob writes a scheduler row directly (the columns platform plan 3's
// applyScheduledJobChangeIn inserts; the rest default).
func insertTestJob(t *testing.T, repository *Repository, logical identity.LogicalMailboxID, id, kind, state, payload string, due time.Time) {
	t.Helper()
	ctx := context.Background()
	if _, err := repository.pool.Exec(ctx, `INSERT INTO node_logical_mailboxes(account_id,id,authority_epoch) VALUES($1,$2,1) ON CONFLICT DO NOTHING`, liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx,
		`INSERT INTO node_scheduled_jobs(account_id,id,logical_mailbox,kind,due_at,payload) VALUES($1,$2,$3,$4,$5,$6)`,
		liveAccount.String(), id, logical.Bytes(), kind, due, []byte(payload)); err != nil {
		t.Fatal(err)
	}
	if state != "scheduled" {
		// A running job always carries a lease (table CHECK).
		if _, err := repository.pool.Exec(ctx, `UPDATE node_scheduled_jobs SET state=$3, lease_owner=CASE WHEN $3='running' THEN 'test-owner' END, lease_until=CASE WHEN $3='running' THEN now()+interval '1 hour' END WHERE account_id=$1 AND id=$2`, liveAccount.String(), id, state); err != nil {
			t.Fatal(err)
		}
	}
}

func jobState(t *testing.T, repository *Repository, id string) (string, time.Time) {
	t.Helper()
	var state string
	var due time.Time
	if err := repository.pool.QueryRow(context.Background(), `SELECT state,due_at FROM node_scheduled_jobs WHERE account_id=$1 AND id=$2`, liveAccount.String(), id).Scan(&state, &due); err != nil {
		t.Fatal(err)
	}
	return state, due
}

func TestLiveScheduledSendHolderFindsOnlyAnActiveScheduledSendJob(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	due := time.Now().Add(time.Hour)
	if _, held, err := repository.ScheduledSendHolder(ctx, liveAccount, "drf_a"); err != nil || held {
		t.Fatalf("no job: held=%t err=%v", held, err)
	}
	insertTestJob(t, repository, logical, "job-done", "scheduled_send", "done", `{"draft_id":"drf_a"}`, due)
	insertTestJob(t, repository, logical, "job-other-kind", "follow_up", "scheduled", `{"draft_id":"drf_a","follow_up_id":"f1"}`, due)
	if _, held, err := repository.ScheduledSendHolder(ctx, liveAccount, "drf_a"); err != nil || held {
		t.Fatalf("done or other kind must not hold: held=%t err=%v", held, err)
	}
	// A draft must exist for a job to hold it; cancelled and failed jobs never do.
	seedAppendedDraft(t, repository, logical, "drf_a")
	insertTestJob(t, repository, logical, "job-cancelled", "scheduled_send", "cancelled", `{"draft_id":"drf_a"}`, due)
	insertTestJob(t, repository, logical, "job-failed", "scheduled_send", "failed", `{"draft_id":"drf_a"}`, due)
	if _, held, err := repository.ScheduledSendHolder(ctx, liveAccount, "drf_a"); err != nil || held {
		t.Fatalf("cancelled or failed must not hold: held=%t err=%v", held, err)
	}
	insertTestJob(t, repository, logical, "job-running", "scheduled_send", "running", `{"draft_id":"drf_a"}`, due)
	if jobID, held, err := repository.ScheduledSendHolder(ctx, liveAccount, "drf_a"); err != nil || !held || jobID != "job-running" {
		t.Fatalf("a running job holds: %q, %t, %v", jobID, held, err)
	}
	insertTestJob(t, repository, logical, "job-1", "scheduled_send", "scheduled", `{"draft_id":"drf_a"}`, due.Add(-time.Minute))
	if jobID, held, err := repository.ScheduledSendHolder(ctx, liveAccount, "drf_a"); err != nil || !held || jobID != "job-1" {
		t.Fatalf("ScheduledSendHolder = %q, %t, %v", jobID, held, err)
	}
}

func TestLiveScheduledSendHolderIgnoresUnreadablePayloadsAndOtherMailboxes(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	due := time.Now().Add(time.Hour)
	seedAppendedDraft(t, repository, logical, "drf_a")
	seedAppendedDraft(t, repository, logical, "drf_b")
	// Payloads a Go decoder or PostgreSQL's jsonb cannot read must neither fail the lookup for
	// other drafts nor hide a good job.
	for id, payload := range map[string]string{
		"bad-utf8": "{\"draft_id\":\"\xff\"}",
		"bad-nul":  `{"draft_id":"\u0000"}`,
		"bad-json": `{"draft_id":`,
		"no-field": `{"other":1}`,
	} {
		insertTestJob(t, repository, logical, id, "scheduled_send", "scheduled", payload, due.Add(-time.Hour))
	}
	insertTestJob(t, repository, logical, "good", "scheduled_send", "scheduled", `{"draft_id":"drf_b"}`, due)
	if jobID, held, err := repository.ScheduledSendHolder(ctx, liveAccount, "drf_b"); err != nil || !held || jobID != "good" {
		t.Fatalf("holder with bad rows present = %q, %t, %v", jobID, held, err)
	}
	if _, held, err := repository.ScheduledSendHolder(ctx, liveAccount, "drf_a"); err != nil || held {
		t.Fatalf("an unrelated draft = %t, %v", held, err)
	}

	// A job in another logical mailbox does not hold this mailbox's draft.
	other := logicalMailboxID(t, []byte("abcdefghijklmnopqrstuvwxyz012345"))
	seedAppendedDraft(t, repository, other, "drf_c")
	insertTestJob(t, repository, logical, "wrong-mailbox", "scheduled_send", "scheduled", `{"draft_id":"drf_c"}`, due)
	if _, held, err := repository.ScheduledSendHolder(ctx, liveAccount, "drf_c"); err != nil || held {
		t.Fatalf("a job of another mailbox held the draft: %t, %v", held, err)
	}
	insertTestJob(t, repository, other, "right-mailbox", "scheduled_send", "scheduled", `{"draft_id":"drf_c"}`, due)
	if jobID, held, err := repository.ScheduledSendHolder(ctx, liveAccount, "drf_c"); err != nil || !held || jobID != "right-mailbox" {
		t.Fatalf("holder = %q, %t, %v", jobID, held, err)
	}
}

func TestLiveScheduledSendRecordsMoveTheDraftAndNeverResend(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	draft := seedAppendedDraft(t, repository, logical, "drf_a")

	sending, err := repository.BeginScheduledSend(ctx, liveAccount, "job-1", draft, now)
	if err != nil || sending.SyncState != mail.DraftSendPending || sending.Revision != draft.Revision+1 {
		t.Fatalf("BeginScheduledSend = %#v, %v", sending, err)
	}
	if record, err := repository.ScheduledSendRecordByJob(ctx, liveAccount, "job-1"); err != nil || record.State != ScheduledSendSending || record.SendingRevision != sending.Revision {
		t.Fatalf("record = %#v, %v", record, err)
	}
	if _, err := repository.BeginScheduledSend(ctx, liveAccount, "job-2", draft, now); !errors.Is(err, mail.ErrConflict) {
		t.Fatalf("a stale begin = %v", err)
	}
	if err := repository.FinishScheduledSend(ctx, liveAccount, "job-1", provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied}, "", now); err != nil {
		t.Fatal(err)
	}
	if settled, _ := repository.ReadDraft(ctx, liveAccount, "drf_a"); settled.SyncState != mail.DraftDeletePending || settled.DeletedAt == nil {
		t.Fatalf("after applied: %s", settled.SyncState)
	}
	if record, _ := repository.ScheduledSendRecordByJob(ctx, liveAccount, "job-1"); record.State != ScheduledSendSent {
		t.Fatalf("record state = %s", record.State)
	}

	other := seedAppendedDraft(t, repository, logical, "drf_b")
	if _, err := repository.BeginScheduledSend(ctx, liveAccount, "job-3", other, now); err != nil {
		t.Fatal(err)
	}
	if err := repository.AbortScheduledSend(ctx, liveAccount, "job-3", now); err != nil {
		t.Fatal(err)
	}
	if back, _ := repository.ReadDraft(ctx, liveAccount, "drf_b"); back.SyncState != mail.DraftAppended || back.Revision != other.Revision+2 {
		t.Fatalf("after abort: %s rev %d", back.SyncState, back.Revision)
	}
	if _, err := repository.ScheduledSendRecordByJob(ctx, liveAccount, "job-3"); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("an aborted attempt leaves no record: %v", err)
	}

	third := seedAppendedDraft(t, repository, logical, "drf_c")
	if _, err := repository.BeginScheduledSend(ctx, liveAccount, "job-4", third, now); err != nil {
		t.Fatal(err)
	}
	if err := repository.FinishScheduledSend(ctx, liveAccount, "job-4", provider.OperationOutcome{State: provider.OutcomeDeliveryUncertain, Code: provider.CodeAcceptanceUnknown}, "It may have been sent.", now); err != nil {
		t.Fatal(err)
	}
	if uncertain, _ := repository.ReadDraft(ctx, liveAccount, "drf_c"); uncertain.SyncState != mail.DraftSendUncertain {
		t.Fatalf("after uncertain: %s", uncertain.SyncState)
	}
}

func TestLiveFeatureJobHelpersTouchOnlyScheduledJobs(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	due := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	insertTestJob(t, repository, logical, "a", "follow_up", "scheduled", `{"follow_up_id":"f1"}`, due)
	insertTestJob(t, repository, logical, "b", "follow_up", "scheduled", `{"follow_up_id":"f2"}`, due)
	insertTestJob(t, repository, logical, "c", "snooze_return", "scheduled", `{"message_id":"m1"}`, due)
	insertTestJob(t, repository, logical, "running", "follow_up", "running", `{"follow_up_id":"f3"}`, due)
	now := time.Now().UTC().Truncate(time.Second)
	err := repository.Transact(ctx, func(tx pgx.Tx) error {
		if ok, err := repository.CancelScheduledJobInTx(ctx, tx, liveAccount, "a"); err != nil || !ok {
			return fmt.Errorf("cancel = %t, %v", ok, err)
		}
		if ok, err := repository.CancelScheduledJobInTx(ctx, tx, liveAccount, "running"); err != nil || ok {
			return fmt.Errorf("a running job is the worker's: %t, %v", ok, err)
		}
		if ok, err := repository.MakeScheduledJobDueInTx(ctx, tx, liveAccount, "c", now); err != nil || !ok {
			return fmt.Errorf("due now = %t, %v", ok, err)
		}
		if ok, err := repository.FailScheduledJobInTx(ctx, tx, liveAccount, "b", "Your mail provider wouldn't create the folder."); err != nil || !ok {
			return fmt.Errorf("fail = %t, %v", ok, err)
		}
		return repository.ParkScheduledJobInTx(ctx, tx, liveAccount, "c", "c.due.1", []byte(`{"message_id":"m1","due":true}`))
	})
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"a": "cancelled", "b": "failed", "c": "scheduled", "running": "running", "c.due.1": "scheduled"} {
		if state, _ := jobState(t, repository, id); state != want {
			t.Fatalf("%s = %s, want %s", id, state, want)
		}
	}
	if _, due := jobState(t, repository, "c"); !due.Equal(now) {
		t.Fatalf("c due = %v, want %v", due, now)
	}
	if _, due := jobState(t, repository, "c.due.1"); !due.Equal(ParkedDueAt) {
		t.Fatalf("parked due = %v", due)
	}
}

func TestLiveFailScheduledJobTruncatesAtARuneBoundaryAndParkNeedsASource(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	due := time.Now().Add(time.Hour)
	insertTestJob(t, repository, logical, "a", "follow_up", "scheduled", `{"follow_up_id":"f1"}`, due)
	reason := strings.Repeat("a", 511) + "é" + "tail" // the 2-byte rune straddles byte 512
	err := repository.Transact(ctx, func(tx pgx.Tx) error {
		if ok, err := repository.FailScheduledJobInTx(ctx, tx, liveAccount, "a", reason); err != nil || !ok {
			return fmt.Errorf("fail = %t, %v", ok, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := repository.pool.QueryRow(ctx, `SELECT last_error FROM node_scheduled_jobs WHERE account_id=$1 AND id='a'`, liveAccount.String()).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != strings.Repeat("a", 511) || !utf8.ValidString(stored) {
		t.Fatalf("stored reason = %d bytes, valid=%t", len(stored), utf8.ValidString(stored))
	}

	err = repository.Transact(ctx, func(tx pgx.Tx) error {
		if err := repository.ParkScheduledJobInTx(ctx, tx, liveAccount, "missing", "missing.due.1", []byte(`{}`)); !errors.Is(err, mail.ErrNotFound) {
			return fmt.Errorf("parking beside a missing job = %v", err)
		}
		if err := repository.ParkScheduledJobInTx(ctx, tx, liveAccount, "a", "a.due.1", []byte(`{"due":true}`)); err != nil {
			return err
		}
		// A re-run of the handler parks the same id again: success, nothing duplicated.
		return repository.ParkScheduledJobInTx(ctx, tx, liveAccount, "a", "a.due.1", []byte(`{"due":true}`))
	})
	if err != nil {
		t.Fatal(err)
	}
}
func TestLiveScheduledSendIsSafeToRunTwiceForTheSameJob(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	draft := seedAppendedDraft(t, repository, logical, "drf_twice")

	sending, err := repository.BeginScheduledSend(ctx, liveAccount, "job-1", draft, now)
	if err != nil {
		t.Fatal(err)
	}
	// A re-run of the same job (released on shutdown, or its lease expired) must not begin a
	// second send: the draft is already send_pending and the journal row stays single.
	if _, err := repository.BeginScheduledSend(ctx, liveAccount, "job-1", draft, now); !errors.Is(err, mail.ErrConflict) {
		t.Fatalf("a second begin for the same job = %v", err)
	}
	if _, err := repository.BeginScheduledSend(ctx, liveAccount, "job-1", sending, now); !errors.Is(err, mail.ErrConflict) {
		t.Fatalf("a begin from the sending revision = %v", err)
	}
	applied := provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied}
	if err := repository.FinishScheduledSend(ctx, liveAccount, "job-1", applied, "", now); err != nil {
		t.Fatal(err)
	}
	settled, _ := repository.ReadDraft(ctx, liveAccount, "drf_twice")
	// Settling again, or aborting after a settle, is a no-op that changes nothing.
	if err := repository.FinishScheduledSend(ctx, liveAccount, "job-1", provider.OperationOutcome{State: provider.OutcomeDeliveryUncertain, Code: provider.CodeAcceptanceUnknown}, "It may have been sent.", now); err != nil {
		t.Fatal(err)
	}
	if err := repository.AbortScheduledSend(ctx, liveAccount, "job-1", now); err != nil {
		t.Fatal(err)
	}
	again, _ := repository.ReadDraft(ctx, liveAccount, "drf_twice")
	if again.Revision != settled.Revision || again.SyncState != mail.DraftDeletePending {
		t.Fatalf("a repeated settle moved the draft: rev %d->%d state %s", settled.Revision, again.Revision, again.SyncState)
	}
	if record, _ := repository.ScheduledSendRecordByJob(ctx, liveAccount, "job-1"); record.State != ScheduledSendSent {
		t.Fatalf("record state = %s", record.State)
	}
}

func seedAppendedDraft(t *testing.T, repository *Repository, logical identity.LogicalMailboxID, id string) mail.Draft {
	t.Helper()
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "Drafts", 1); err != nil {
		t.Fatal(err)
	}
	rfc := []byte("Message-ID: <" + id + "@example.test>\r\nFrom: sender@example.test\r\nTo: recipient@example.test\r\n\r\nexact")
	digest := mail.Digest(rfc)
	ref := mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "Drafts", Epoch: 1}, RawID: "42"}
	draft := mail.Draft{ID: mail.DraftID(id), Revision: 1, UpdatedAt: time.Now().UTC().Truncate(time.Millisecond), LogicalMailbox: logical,
		From: []mail.Address{{Mailbox: "sender@example.test"}}, To: []mail.Address{{Mailbox: "recipient@example.test"}},
		RFCMessageID: "<" + id + "@example.test>", RFC5322: rfc, ContentDigest: digest[:], ProviderRef: &ref, SyncState: mail.DraftAppended}
	if err := repository.SaveDraft(ctx, liveAccount, draft, 0); err != nil {
		t.Fatal(err)
	}
	saved, err := repository.ReadDraft(ctx, liveAccount, draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	return saved
}

// Job ids are chosen by devices, so one could already hold the id a handler parks at. Only
// the handler's own parked sibling counts as "already parked".
func TestLiveParkScheduledJobRefusesAJobThatIsNotTheParkedSibling(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	other := logicalMailboxID(t, []byte("abcdefghijabcdefghijabcdefghij12"))
	due := time.Now().Add(time.Hour)
	insertTestJob(t, repository, logical, "a", "follow_up", "scheduled", `{"follow_up_id":"f1"}`, due)
	insertTestJob(t, repository, logical, "a.due.1", "follow_up", "scheduled", `{"follow_up_id":"f1"}`, due)          // ordinary due time
	insertTestJob(t, repository, logical, "a.due.2", "snooze_return", "scheduled", `{"message_id":"m"}`, ParkedDueAt) // another kind
	insertTestJob(t, repository, other, "a.due.3", "follow_up", "scheduled", `{"follow_up_id":"f1"}`, ParkedDueAt)    // another mailbox
	err := repository.Transact(ctx, func(tx pgx.Tx) error {
		// Errors are returned, not t.Fatalf'd: a Fatalf here leaves the transaction open and
		// the schema cleanup then waits for it.
		for _, parked := range []string{"a.due.1", "a.due.2", "a.due.3"} {
			if err := repository.ParkScheduledJobInTx(ctx, tx, liveAccount, "a", parked, []byte(`{"due":true}`)); !errors.Is(err, mail.ErrConflict) {
				return fmt.Errorf("parking over %s = %v; want ErrConflict", parked, err)
			}
		}
		if err := repository.ParkScheduledJobInTx(ctx, tx, liveAccount, "a", "a.due.4", []byte(`{"due":true}`)); err != nil {
			return fmt.Errorf("park = %w", err)
		}
		if err := repository.ParkScheduledJobInTx(ctx, tx, liveAccount, "a", "a.due.4", []byte(`{"due":true}`)); err != nil {
			return fmt.Errorf("re-park of the sibling = %w", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, due := jobState(t, repository, "a.due.1"); due.Equal(ParkedDueAt) {
		t.Fatal("the device's job was changed")
	}
}

// The holder lookup runs on every draft state read. This proves the partial index of active
// scheduled_send jobs is usable for that exact query (its predicate matches): with sequential
// scans disabled the planner can serve it from the index. It does not prove the planner
// picks the index on a real table; that depends on the table's size and statistics.
func TestLiveScheduledSendHolderUsesTheActiveSendsIndex(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	seedAppendedDraft(t, repository, logical, "drf_a")
	insertTestJob(t, repository, logical, "job-1", "scheduled_send", "scheduled", `{"draft_id":"drf_a"}`, time.Now().Add(time.Hour))
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SET LOCAL enable_seqscan = off"); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query(ctx, "EXPLAIN "+scheduledSendHolderQuery, liveAccount.String(), "drf_a")
	if err != nil {
		t.Fatal(err)
	}
	plan, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(plan, "\n"), "node_scheduled_jobs_active_sends") {
		t.Fatalf("the holder query does not use the index:\n%s", strings.Join(plan, "\n"))
	}
}

// The journal keeps when the send began and the refusal it was settled with, and a second
// settle changes neither.
func TestLiveScheduledSendKeepsItsBeginTimeAndRefusalReason(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	began := time.Date(2026, 10, 19, 9, 3, 0, 0, time.UTC)
	draft := seedAppendedDraft(t, repository, logical, "drf_r")
	if _, err := repository.BeginScheduledSend(ctx, liveAccount, "job-r", draft, began); err != nil {
		t.Fatal(err)
	}
	refused := provider.OperationOutcome{State: provider.OutcomeRejected, Code: provider.CodeRecipientRejected, SentCopy: provider.SentCopyNotApplicable}
	if err := repository.FinishScheduledSend(ctx, liveAccount, "job-r", refused, "A recipient's address was refused.", began.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := repository.FinishScheduledSend(ctx, liveAccount, "job-r", refused, "something else", began.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	record, err := repository.ScheduledSendRecordByJob(ctx, liveAccount, "job-r")
	if err != nil || record.State != ScheduledSendFailed || !record.BeganAt.Equal(began) || record.Reason != "A recipient's address was refused." {
		t.Fatalf("record = %#v, %v", record, err)
	}
}

package postgres

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
)

// Removing a mail account deletes its scheduled sends and reminders. node_scheduled_jobs and
// node_follow_ups cascade from the logical mailbox, so its jobs (whatever their state) and
// follow-ups are deleted with it; clients see the jobs disappear and return the held drafts to Drafts
// with a notice (spec §5). The Send Later journal is keyed by job only and goes explicitly.
// Another account's jobs, reminders and journal are untouched.
func TestLiveRemovingAMailAccountDeletesItsScheduledSendsAndFollowUps(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	seedLiveImportedGmail(t, repository, liveSecretStore(t, repository), liveAccount, logical, "ada@example.test")
	other := logicalMailboxID(t, []byte("abcdefghijabcdefghijabcdefghij12"))
	if _, err := repository.pool.Exec(ctx, `INSERT INTO node_drafts(account_id,id,revision,subject,body,updated_at,logical_mailbox) VALUES($1,'drf_a',2,'Plans','',now(),$2)`, liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	due := time.Now().Add(time.Hour)
	insertTestJob(t, repository, logical, "job-send", "scheduled_send", "scheduled", `{"draft_id":"drf_a"}`, due)
	insertTestJob(t, repository, logical, "job-follow", "follow_up", "scheduled", `{"draft_id":"drf_a","follow_up_id":"f1"}`, due)
	insertTestJob(t, repository, logical, "job-done", "scheduled_send", "done", `{"draft_id":"drf_a"}`, due)
	// A send the worker is running right now: claimed, its journal row "sending".
	insertTestJob(t, repository, logical, "job-running", "scheduled_send", "running", `{"draft_id":"drf_a"}`, time.Now().Add(-time.Minute))
	insertTestJob(t, repository, other, "job-other", "scheduled_send", "scheduled", `{"draft_id":"drf_b"}`, due)
	for _, journal := range []struct{ job, draft, state string }{{"job-done", "drf_a", "sent"}, {"job-running", "drf_a", "sending"}, {"job-other", "drf_b", "sent"}} {
		if _, err := repository.pool.Exec(ctx, `INSERT INTO node_scheduled_sends(account_id,job_id,draft_id,sending_revision,state) VALUES($1,$2,$3,3,$4)`, liveAccount.String(), journal.job, journal.draft, journal.state); err != nil {
			t.Fatal(err)
		}
	}
	if err := repository.Transact(ctx, func(tx pgx.Tx) error {
		for _, row := range []FollowUp{
			{AccountID: liveAccount, FollowUpID: "f1", LogicalMailbox: logical, DraftID: "drf_a", RFCMessageID: "<drf_a@plainpost.local>", DueAt: due, JobID: "job-follow"},
			{AccountID: liveAccount, FollowUpID: "f2", LogicalMailbox: other, DraftID: "drf_b", RFCMessageID: "<drf_b@plainpost.local>", DueAt: due, JobID: "job-other-follow"},
		} {
			if err := repository.UpsertFollowUp(ctx, tx, row); err != nil {
				return fmt.Errorf("follow-up %s: %w", row.FollowUpID, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if removed, err := repository.RemoveProviderImport(ctx, liveAccount, logical, "ada@example.test"); err != nil || !removed {
		t.Fatalf("removed=%v err=%v", removed, err)
	}
	for _, table := range []string{"node_scheduled_jobs", "node_follow_ups"} {
		if count := countRows(t, repository, table, "logical_mailbox=$2", logical.Bytes()); count != 0 {
			t.Fatalf("%s kept %d rows of the removed account", table, count)
		}
	}
	if count := countRows(t, repository, "node_scheduled_sends", "job_id IN ('job-send','job-follow','job-done','job-running')"); count != 0 {
		t.Fatalf("node_scheduled_sends kept %d rows of the removed account", count)
	}
	// The running send finishes against nothing: its journal row and job are gone, so it
	// records no outcome, is never retried and never resent.
	running := scheduler.Claim{Job: scheduler.Job{ID: "job-running", AccountID: liveAccount.String(), Attempts: 0}, Owner: "test-owner"}
	if err := repository.FinishScheduledSend(ctx, liveAccount, "job-running", provider.OperationOutcome{State: provider.OutcomeApplied}, "", time.Now()); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("finishing the removed send = %v", err)
	}
	if err := repository.RetryJob(ctx, running, time.Now().Add(time.Minute), "x"); !errors.Is(err, scheduler.ErrLeaseLost) {
		t.Fatalf("retrying the removed job = %v", err)
	}
	if err := repository.CompleteJob(ctx, running, time.Now()); !errors.Is(err, scheduler.ErrLeaseLost) {
		t.Fatalf("completing the removed job = %v", err)
	}
	if _, err := repository.ReadDraft(ctx, liveAccount, "drf_a"); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("the removed draft = %v", err)
	}
	if state, _ := jobState(t, repository, "job-other"); state != "scheduled" {
		t.Fatalf("another account's job = %s", state)
	}
	if count := countRows(t, repository, "node_scheduled_sends", "job_id='job-other'"); count != 1 {
		t.Fatalf("another account's journal rows = %d", count)
	}
	if _, err := repository.FollowUpByID(ctx, liveAccount, "f2"); err != nil {
		t.Fatalf("another account's follow-up = %v", err)
	}
}

// countRows counts the live account's rows of table matching where ($2… are args).
func countRows(t *testing.T, repository *Repository, table, where string, args ...any) int {
	t.Helper()
	var count int
	query := "SELECT count(*) FROM " + table + " WHERE account_id=$1 AND (" + where + ")"
	if err := repository.pool.QueryRow(context.Background(), query, append([]any{liveAccount.String()}, args...)...).Scan(&count); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return count
}

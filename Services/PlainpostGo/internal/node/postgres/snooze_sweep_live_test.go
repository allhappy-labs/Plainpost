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
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// More snoozes ended in the window than one sweep takes: the sweep gets the newest, so a
// burst of old ones can never starve the snooze that just ended (mail lands late right after
// its snooze ended). The window still bounds it.
func TestLiveTheRescueSweepTakesTheNewestEndedSnoozesFirst(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	const ended = 40
	base := time.Now().Add(-2 * time.Hour)
	for index := 0; index < ended; index++ {
		job := fmt.Sprintf("s-%02d", index)
		insertTestJob(t, repository, logical, job, "snooze_return", "done", `{"message_id":"m1"}`, time.Now())
		if err := repository.Transact(ctx, func(tx pgx.Tx) error {
			return repository.InsertSnooze(ctx, tx, Snooze{AccountID: liveAccount, JobID: job, LogicalMailbox: logical, ThreadID: "T",
				WakeAt: time.Now(), Refs: []SnoozeRef{{MessageID: "m1", RFCMessageID: "<m1@x>"}}, State: SnoozeReturned})
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := repository.pool.Exec(ctx, `UPDATE node_snoozes SET updated_at=$3 WHERE account_id=$1 AND job_id=$2`,
			liveAccount.String(), job, base.Add(time.Duration(index)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	finished, err := repository.RecentlyFinishedSnoozes(ctx, base.Add(-time.Minute), 32)
	if err != nil || len(finished) != 32 {
		t.Fatalf("RecentlyFinishedSnoozes = %d, %v", len(finished), err)
	}
	if finished[0].JobID != "s-39" || finished[31].JobID != "s-08" {
		t.Fatalf("swept %s … %s; want the newest, s-39 … s-08", finished[0].JobID, finished[31].JobID)
	}
	windowed, err := repository.RecentlyFinishedSnoozes(ctx, base.Add(35*time.Minute), 32)
	if err != nil || len(windowed) != 5 || windowed[4].JobID != "s-35" {
		t.Fatalf("the window = %d, %v", len(windowed), err)
	}
}

// The sweep query and the one-live-snooze-per-conversation rule have their indexes.
func TestLiveSnoozeIndexesExist(t *testing.T) {
	repository, _ := liveRepository(t)
	for _, index := range []string{"node_snoozes_finished", "node_snoozes_live_thread"} {
		var found bool
		if err := repository.pool.QueryRow(context.Background(), `SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE schemaname=current_schema() AND indexname=$1)`, index).Scan(&found); err != nil || !found {
			t.Fatalf("index %s: %t, %v", index, found, err)
		}
	}
}

// The folder ensurer refuses before it creates anything when the account's sync scope takes
// no new folder: Gmail syncs every folder, a generic profile only without an explicit list.
func TestLiveSyncsNewProviderMailboxesFollowsTheSyncScope(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if _, err := repository.SyncsNewProviderMailboxes(ctx, liveAccount, logical); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("no session configuration = %v", err)
	}
	if _, err := repository.pool.Exec(ctx, `INSERT INTO node_logical_mailboxes(account_id,id,authority_epoch) VALUES($1,$2,1) ON CONFLICT DO NOTHING`, liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	for _, scope := range []struct {
		name, kind string
		profile    any
		want       bool
	}{
		{"gmail", "gmail", nil, true},
		{"generic without a list", "generic", `{"IMAP":{"Host":"imap.example.test"}}`, true},
		{"generic with an empty list", "generic", `{"SyncMailboxIDs":[]}`, true},
		{"generic with a list", "generic", `{"SyncMailboxIDs":["INBOX","Sent"]}`, false},
	} {
		if _, err := repository.pool.Exec(ctx, `DELETE FROM node_provider_session_configs WHERE account_id=$1`, liveAccount.String()); err != nil {
			t.Fatal(err)
		}
		if _, err := repository.pool.Exec(ctx, `INSERT INTO node_provider_session_configs(account_id,logical_mailbox,provider_kind,imap_username,smtp_username,generic_profile,enabled)
			VALUES($1,$2,$3,'ada','ada',$4::jsonb,true)`, liveAccount.String(), logical.Bytes(), scope.kind, scope.profile); err != nil {
			t.Fatalf("%s: %v", scope.name, err)
		}
		if got, err := repository.SyncsNewProviderMailboxes(ctx, liveAccount, logical); err != nil || got != scope.want {
			t.Fatalf("%s = %t, %v; want %t", scope.name, got, err, scope.want)
		}
	}
	if _, err := repository.pool.Exec(ctx, `UPDATE node_provider_session_configs SET enabled=false WHERE account_id=$1`, liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.SyncsNewProviderMailboxes(ctx, liveAccount, logical); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("a disabled configuration = %v", err)
	}
}

// Removing a mail account ends its snoozes: their jobs, rows, queued moves and Snoozed folder
// record are deleted with it, whatever their state. Another account's snooze is untouched.
func TestLiveRemovingAMailAccountDeletesItsSnoozes(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	seedLiveImportedGmail(t, repository, liveSecretStore(t, repository), liveAccount, logical, "ada@example.test")
	other := logicalMailboxID(t, []byte("abcdefghijabcdefghijabcdefghij12"))
	due := time.Now().Add(time.Hour)
	for _, snooze := range []struct {
		job, state, jobState string
		mailbox              identity.LogicalMailboxID
	}{
		{"s-awaiting", SnoozeAwaitingFolder, "scheduled", logical},
		{"s-active", SnoozeActive, "scheduled", logical},
		{"s-returning", SnoozeReturning, "running", logical},
		{"s-returned", SnoozeReturned, "done", logical},
		{"s-other", SnoozeActive, "scheduled", other},
	} {
		insertTestJob(t, repository, snooze.mailbox, snooze.job, "snooze_return", snooze.jobState, `{"message_id":"m1"}`, due)
		if err := repository.Transact(ctx, func(tx pgx.Tx) error {
			return repository.InsertSnooze(ctx, tx, Snooze{AccountID: liveAccount, JobID: snooze.job, LogicalMailbox: snooze.mailbox, ThreadID: "T-" + snooze.job,
				FolderPath: "Plainpost/Snoozed", WakeAt: due, Refs: []SnoozeRef{{MessageID: "m1", RFCMessageID: "<m1@x>"}}, State: snooze.state})
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, mailbox := range []identity.LogicalMailboxID{logical, other} {
		if _, err := repository.SaveSnoozeFolder(ctx, liveAccount, mailbox, "Plainpost/Snoozed"); err != nil {
			t.Fatal(err)
		}
		if _, err := repository.pool.Exec(ctx, `INSERT INTO node_ingest_actions(account_id,id,logical_mailbox,message_id,kind,destination_path,source,source_ref)
			VALUES($1,gen_random_uuid(),$2,'m1','move','Plainpost/Snoozed','snooze','s-active:in')`, liveAccount.String(), mailbox.Bytes()); err != nil {
			t.Fatal(err)
		}
	}
	if removed, err := repository.RemoveProviderImport(ctx, liveAccount, logical, "ada@example.test"); err != nil || !removed {
		t.Fatalf("removed=%v err=%v", removed, err)
	}
	for _, table := range []string{"node_snoozes", "node_snooze_folders", "node_scheduled_jobs", "node_ingest_actions"} {
		if count := countRows(t, repository, table, "logical_mailbox=$2", logical.Bytes()); count != 0 {
			t.Fatalf("%s kept %d rows of the removed account", table, count)
		}
		if count := countRows(t, repository, table, "logical_mailbox=$2", other.Bytes()); count != 1 {
			t.Fatalf("%s has %d rows of the other account, want 1", table, count)
		}
	}
	if _, err := repository.SnoozeByJob(ctx, liveAccount, "s-active"); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("the removed account's snooze = %v", err)
	}
	if path, found, _, err := repository.SnoozeFolder(ctx, liveAccount, logical); err != nil || found || path != "" {
		t.Fatalf("the removed account's folder = %q %t %v", path, found, err)
	}
}

// StrandedSnoozes walks ended snoozes older than the window that still have mail in their
// folder, newest first, a batch at a time after the cursor; TouchEndedSnoozeInTx puts one back
// in the window. A finished action's completion time is reported with its status.
func TestLiveStrandedSnoozesWalksOldEndedSnoozesWithMailInTheFolder(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	const folder = "Plainpost/Snoozed"
	seedThread(t, repository, logical, "INBOX", provider.SpecialUseInbox, []seedMessage{{ID: "in-inbox", Thread: "T", RFC: "<in-inbox@x>", Received: time.Unix(100, 0)}})
	seedThread(t, repository, logical, folder, provider.SpecialUseNone, []seedMessage{
		{ID: "copy-a", Thread: "T", RFC: "<a@x>", Received: time.Unix(200, 0)},
		{ID: "copy-b", Thread: "T", RFC: "<b@x>", Received: time.Unix(300, 0)},
	})
	now := time.Now().UTC()
	insert := func(job, state string, ref SnoozeRef, ended time.Duration) {
		t.Helper()
		if err := repository.Transact(ctx, func(tx pgx.Tx) error {
			return repository.InsertSnooze(ctx, tx, Snooze{AccountID: liveAccount, JobID: job, LogicalMailbox: logical, ThreadID: "T-" + job,
				FolderPath: folder, WakeAt: now, Refs: []SnoozeRef{ref}, State: state})
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := repository.pool.Exec(ctx, `UPDATE node_snoozes SET updated_at=$3 WHERE account_id=$1 AND job_id=$2`, liveAccount.String(), job, now.Add(-ended)); err != nil {
			t.Fatal(err)
		}
	}
	insert("s-1", SnoozeReturned, SnoozeRef{MessageID: "gone", RFCMessageID: "<a@x>"}, 30*time.Hour)     // by Message-ID (a moved copy)
	insert("s-2", SnoozeFailed, SnoozeRef{MessageID: "copy-b"}, 50*time.Hour)                            // by Node ID (Gmail)
	insert("s-3", SnoozeCancelled, SnoozeRef{MessageID: "x", RFCMessageID: "<a@x>"}, 70*time.Hour)       // the oldest
	insert("s-recent", SnoozeReturned, SnoozeRef{MessageID: "copy-a", RFCMessageID: "<a@x>"}, time.Hour) // the regular sweep's
	insert("s-back", SnoozeReturned, SnoozeRef{MessageID: "in-inbox", RFCMessageID: "<in-inbox@x>"}, 40*time.Hour)
	insert("s-live", SnoozeActive, SnoozeRef{MessageID: "copy-b", RFCMessageID: "<b2@x>"}, 60*time.Hour)
	before := now.Add(-24 * time.Hour)
	first, err := repository.StrandedSnoozes(ctx, before, SnoozeCursor{}, 2)
	if err != nil || len(first) != 2 || first[0].JobID != "s-1" || first[1].JobID != "s-2" {
		t.Fatalf("first batch = %v, %v", jobIDs(first), err)
	}
	cursor := SnoozeCursor{UpdatedAt: first[1].UpdatedAt, AccountID: first[1].AccountID, JobID: first[1].JobID}
	second, err := repository.StrandedSnoozes(ctx, before, cursor, 2)
	if err != nil || len(second) != 1 || second[0].JobID != "s-3" {
		t.Fatalf("second batch = %v, %v", jobIDs(second), err)
	}
	if err := repository.Transact(ctx, func(tx pgx.Tx) error { return repository.TouchEndedSnoozeInTx(ctx, tx, liveAccount, "s-1") }); err != nil {
		t.Fatal(err)
	}
	if after, err := repository.StrandedSnoozes(ctx, before, SnoozeCursor{}, 10); err != nil || len(after) != 2 || after[0].JobID != "s-2" {
		t.Fatalf("after the touch = %v, %v", jobIDs(after), err)
	}
	if err := repository.Transact(ctx, func(tx pgx.Tx) error { return repository.TouchEndedSnoozeInTx(ctx, tx, liveAccount, "s-live") }); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("touching a live snooze = %v, want not found", err)
	}
	// The completion time of a finished action.
	if _, err := repository.pool.Exec(ctx, `INSERT INTO node_ingest_actions(account_id,id,logical_mailbox,message_id,kind,destination_role,source,source_ref,state,completed_at)
		VALUES($1,gen_random_uuid(),$2,'copy-a','move','inbox','snooze','s-1:rescue','failed',$3),($1,gen_random_uuid(),$2,'copy-b','move','inbox','snooze','s-1:rescue','pending',NULL)`,
		liveAccount.String(), logical.Bytes(), now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	states, err := repository.IngestActionStatus(ctx, liveAccount, "snooze", "s-1:rescue")
	if err != nil || len(states) != 2 {
		t.Fatalf("status = %v, %v", states, err)
	}
	for _, state := range states {
		if (state.State == "failed") != !state.CompletedAt.IsZero() || (state.State == "failed" && !state.CompletedAt.Equal(now.Add(-time.Hour).Truncate(time.Microsecond))) {
			t.Fatalf("status %#v: want the failed action's completion time only", state)
		}
	}
}

func jobIDs(snoozes []Snooze) []string {
	var ids []string
	for _, snooze := range snoozes {
		ids = append(ids, snooze.JobID)
	}
	return ids
}

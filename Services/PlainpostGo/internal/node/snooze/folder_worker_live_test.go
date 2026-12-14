package snooze

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
)

// A snooze that ended more than a day ago (its moves back ran out of time in a long outage)
// with mail still in the Snoozed folder is past the regular sweep's window: the slow sweep
// queues that mail back to the Inbox, and puts the snooze back in the window, so the rules
// and new-mail pushes leave the returning mail alone. A recent snooze is the regular sweep's,
// and an old one with nothing left in the folder is never read again.
func TestLiveTheSlowSweepRescuesMailOfASnoozeThatEndedOverADayAgo(t *testing.T) {
	node := newLiveSnoozeNode(t)
	ctx := context.Background()
	const folder = "Plainpost/Snoozed"
	if err := node.repository.EnsureProviderMailbox(ctx, account(), node.logical, folder, 1); err != nil {
		t.Fatal(err)
	}
	// m1 is still in the folder; m2 came back to the Inbox.
	node.exec(t, "UPDATE node_memberships SET provider_mailbox_id=$2 WHERE account_id=$1 AND message_id='m1'", testAccount, folder)
	for _, snooze := range []struct {
		job, message string
		ended        time.Duration
	}{{"old-stranded", "m1", 30 * time.Hour}, {"old-empty", "m2", 40 * time.Hour}, {"recent", "m1", time.Hour}} {
		if err := node.repository.Transact(ctx, func(tx pgx.Tx) error {
			return node.repository.InsertSnooze(ctx, tx, postgres.Snooze{AccountID: account(), JobID: snooze.job, LogicalMailbox: node.logical, ThreadID: "T-" + snooze.job,
				FolderPath: folder, WakeAt: time.Now().Add(-snooze.ended), Refs: []postgres.SnoozeRef{{MessageID: snooze.message, RFCMessageID: "<" + snooze.message + "@x>"}},
				State: postgres.SnoozeReturned})
		}); err != nil {
			t.Fatal(err)
		}
		node.exec(t, "UPDATE node_snoozes SET updated_at=clock_timestamp() - $3::interval WHERE account_id=$1 AND job_id=$2", testAccount, snooze.job, snooze.ended.String())
	}
	worker := NewFolderWorker(node.repository, fixedEnsurer{}, ingest.ActionQueue{}, node.repository, node.repository)
	worker.Status, worker.Now = node.repository, time.Now

	// The regular sweep only sees the recent snooze.
	if err := worker.RescueOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if states, err := node.repository.IngestActionStatus(ctx, account(), actionSource, rescueRef("old-stranded")); err != nil || len(states) != 0 {
		t.Fatalf("the regular sweep rescued an old snooze: %v, %v", states, err)
	}
	if err := worker.SlowRescueOnce(ctx); err != nil {
		t.Fatal(err)
	}
	states, err := node.repository.IngestActionStatus(ctx, account(), actionSource, rescueRef("old-stranded"))
	if err != nil || len(states) != 1 || states[0].MessageID != "m1" || states[0].State != "pending" {
		t.Fatalf("slow sweep rescue = %#v, %v", states, err)
	}
	var destination string
	if err := node.pool.QueryRow(ctx, "SELECT destination_role FROM node_ingest_actions WHERE account_id=$1 AND source_ref=$2", testAccount, rescueRef("old-stranded")).Scan(&destination); err != nil || destination != "inbox" {
		t.Fatalf("rescue destination = %q, %v", destination, err)
	}
	if empty, _ := node.repository.IngestActionStatus(ctx, account(), actionSource, rescueRef("old-empty")); len(empty) != 0 {
		t.Fatalf("an old snooze with nothing in the folder was rescued: %v", empty)
	}
	// Back in the window: the regular sweep follows it up, and the rules leave its mail alone.
	recent, err := node.repository.RecentlyFinishedSnoozes(ctx, time.Now().Add(-sweepWindow), sweepBatch)
	if err != nil || len(recent) != 2 {
		t.Fatalf("in the window after the slow sweep = %d, %v; want the recent and the rescued snooze", len(recent), err)
	}
	if err := node.repository.Transact(ctx, func(tx pgx.Tx) error {
		returned, err := node.repository.ReturnedBySnooze(ctx, tx, account(), []string{"<m1@x>", "<m2@x>"})
		if err != nil || !returned["<m1@x>"] {
			t.Fatalf("ReturnedBySnooze = %v, %v; want the rescued mail kept from the rules", returned, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// A second pass queues nothing more while the rescue is in flight.
	if err := worker.SlowRescueOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if again, _ := node.repository.IngestActionStatus(ctx, account(), actionSource, rescueRef("old-stranded")); len(again) != 1 {
		t.Fatalf("rescued twice: %v", again)
	}
}

// A tenant's erase ends every live snooze through EndForErase: its job is cancelled, the
// snooze is cancelled and its pending moves into the folder end. LiveSnoozes no longer lists
// it, and a second call does nothing.
func TestLiveEraseEndsTheSnoozeAndItsMovesIn(t *testing.T) {
	node := newLiveSnoozeNode(t)
	ctx := context.Background()
	const folder = "Plainpost/Snoozed"
	if err := node.repository.EnsureProviderMailbox(ctx, account(), node.logical, folder, 1); err != nil {
		t.Fatal(err)
	}
	node.exec(t, `INSERT INTO node_scheduled_jobs(account_id,id,logical_mailbox,kind,due_at,payload) VALUES($1,'snz-erase',$2,'snooze_return',$3,'{}')`,
		testAccount, node.logical.Bytes(), time.Now().Add(time.Hour))
	snooze := postgres.Snooze{AccountID: account(), JobID: "snz-erase", LogicalMailbox: node.logical, ThreadID: "T",
		FolderPath: folder, WakeAt: time.Now().Add(time.Hour), Refs: []postgres.SnoozeRef{{MessageID: "m1", RFCMessageID: "<m1@x>"}}, State: postgres.SnoozeActive}
	if err := node.repository.Transact(ctx, func(tx pgx.Tx) error {
		if err := node.repository.InsertSnooze(ctx, tx, snooze); err != nil {
			return err
		}
		return enqueueSnoozeMoves(ctx, tx, ingest.ActionQueue{}, snooze, folder)
	}); err != nil {
		t.Fatal(err)
	}
	live, err := node.repository.LiveSnoozes(ctx, account())
	if err != nil || len(live) != 1 || live[0].JobID != "snz-erase" {
		t.Fatalf("LiveSnoozes = %+v, %v", live, err)
	}
	for pass := range 2 {
		var ended bool
		if err := node.repository.Transact(ctx, func(tx pgx.Tx) error {
			var err error
			ended, err = EndForErase(ctx, tx, node.repository, node.repository, live[0])
			return err
		}); err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
		if ended != (pass == 0) {
			t.Fatalf("pass %d ended = %t", pass, ended)
		}
	}
	var jobState, snoozeState string
	if err := node.pool.QueryRow(ctx, "SELECT state FROM node_scheduled_jobs WHERE account_id=$1 AND id='snz-erase'", testAccount).Scan(&jobState); err != nil || jobState != "cancelled" {
		t.Fatalf("job state = %q, %v; want cancelled", jobState, err)
	}
	if err := node.pool.QueryRow(ctx, "SELECT state FROM node_snoozes WHERE account_id=$1 AND job_id='snz-erase'", testAccount).Scan(&snoozeState); err != nil || snoozeState != postgres.SnoozeCancelled {
		t.Fatalf("snooze state = %q, %v; want cancelled", snoozeState, err)
	}
	moves, err := node.repository.IngestActionStatus(ctx, account(), ActionSource, inRef("snz-erase"))
	if err != nil || len(moves) != 1 || moves[0].State != "failed" {
		t.Fatalf("moves into the folder = %#v, %v; want ended", moves, err)
	}
	if live, err := node.repository.LiveSnoozes(ctx, account()); err != nil || len(live) != 0 {
		t.Fatalf("LiveSnoozes after the erase = %+v, %v", live, err)
	}
}

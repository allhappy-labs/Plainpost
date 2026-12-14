package snooze

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const pauseFolder = "Plainpost/Snoozed"

// pausedSnooze has job jobID's message in the Snoozed folder and the snooze live.
func pausedSnooze(t *testing.T, node *liveSnoozeNode, jobID, messageID string) {
	t.Helper()
	ctx := context.Background()
	if err := node.repository.EnsureProviderMailbox(ctx, account(), node.logical, pauseFolder, 1); err != nil {
		t.Fatal(err)
	}
	node.exec(t, "UPDATE node_memberships SET provider_mailbox_id=$2 WHERE account_id=$1 AND message_id=$3", testAccount, pauseFolder, messageID)
	node.exec(t, `INSERT INTO node_scheduled_jobs(account_id,id,logical_mailbox,kind,due_at,payload) VALUES($1,$2,$3,'snooze_return',$4,'{}')`,
		testAccount, jobID, node.logical.Bytes(), time.Now().Add(-time.Minute))
	if err := node.repository.Transact(ctx, func(tx pgx.Tx) error {
		return node.repository.InsertSnooze(ctx, tx, postgres.Snooze{AccountID: account(), JobID: jobID, LogicalMailbox: node.logical, ThreadID: "T-" + jobID,
			FolderPath: pauseFolder, WakeAt: time.Now().Add(time.Hour), Refs: []postgres.SnoozeRef{{MessageID: messageID, RFCMessageID: "<" + messageID + "@x>"}}, State: postgres.SnoozeActive})
	}); err != nil {
		t.Fatal(err)
	}
}

type pauseResolver struct{}

func (pauseResolver) ResolveNodeActionMessage(context.Context, identity.AccountID, identity.LogicalMailboxID, string) (provider.ProviderMessageRef, error) {
	return provider.ProviderMessageRef{RawID: "1"}, nil
}
func (pauseResolver) ResolveNodeActionMailboxPath(context.Context, identity.AccountID, identity.LogicalMailboxID, string) (provider.MailboxRef, error) {
	return provider.MailboxRef{}, nil
}
func (pauseResolver) ResolveNodeActionSpecialUse(context.Context, identity.AccountID, identity.LogicalMailboxID, provider.SpecialUse) (provider.MailboxRef, error) {
	return provider.MailboxRef{}, nil
}

// pauseProvider applies each move by bringing the message back to the Inbox.
type pauseProvider struct {
	provider.ProviderSession
	node  *liveSnoozeNode
	t     *testing.T
	moved int
}

func (p *pauseProvider) Apply(context.Context, provider.Operation) (provider.OperationOutcome, error) {
	p.moved++
	p.node.exec(p.t, "UPDATE node_memberships SET provider_mailbox_id='INBOX' WHERE account_id=$1", testAccount)
	return provider.OperationOutcome{State: provider.OutcomeApplied}, nil
}

func (node *liveSnoozeNode) pauseActionWorker(t *testing.T, up *bool, session *pauseProvider, clock *time.Time) *ingest.ActionWorker {
	t.Helper()
	return &ingest.ActionWorker{Store: node.repository, Resolver: pauseResolver{}, Owner: "pause-actions", Now: func() time.Time { return *clock },
		Lane: func(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, fn func(provider.ProviderSession) error) error {
			if !*up {
				return fmt.Errorf("%w: %w", ingest.ErrMailboxUnavailable, errors.New("provider unreachable"))
			}
			return fn(session)
		}}
}

func (node *liveSnoozeNode) returnAll(t *testing.T) int {
	t.Helper()
	returned, err := ReturnAllForPause(context.Background(), Dependencies{Repository: node.repository, Actions: ingest.ActionQueue{}, Now: time.Now}, account(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return returned
}

func (node *liveSnoozeNode) jobAndSnoozeState(t *testing.T, jobID string) (job, snooze string) {
	t.Helper()
	ctx := context.Background()
	if err := node.pool.QueryRow(ctx, "SELECT state FROM node_scheduled_jobs WHERE account_id=$1 AND id=$2", testAccount, jobID).Scan(&job); err != nil {
		t.Fatal(err)
	}
	if err := node.pool.QueryRow(ctx, "SELECT state FROM node_snoozes WHERE account_id=$1 AND job_id=$2", testAccount, jobID).Scan(&snooze); err != nil {
		t.Fatal(err)
	}
	return job, snooze
}

func TestLivePauseReturnsThreadsThroughTheActionWorker(t *testing.T) {
	node := newLiveSnoozeNode(t)
	pausedSnooze(t, node, "snz-1", "m1")
	if returned := node.returnAll(t); returned != 1 {
		t.Fatalf("returned %d", returned)
	}
	if job, snooze := node.jobAndSnoozeState(t, "snz-1"); job != "cancelled" || snooze != postgres.SnoozeCancelled {
		t.Fatalf("job=%s snooze=%s", job, snooze)
	}
	up, clock := true, time.Now().Add(time.Minute)
	session := &pauseProvider{node: node, t: t}
	if err := node.pauseActionWorker(t, &up, session, &clock).RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if session.moved != 1 {
		t.Fatalf("moved %d", session.moved)
	}
	var box string
	if err := node.pool.QueryRow(context.Background(), "SELECT provider_mailbox_id FROM node_memberships WHERE account_id=$1 AND message_id='m1'", testAccount).Scan(&box); err != nil || box != "INBOX" {
		t.Fatalf("message is in %q, %v", box, err)
	}
}

func TestLivePauseReturnWaitsOutAnUnreachableProvider(t *testing.T) {
	node := newLiveSnoozeNode(t)
	ctx := context.Background()
	pausedSnooze(t, node, "snz-1", "m1")
	node.returnAll(t)
	up, clock := false, time.Now().Add(time.Minute)
	session := &pauseProvider{node: node, t: t}
	worker := node.pauseActionWorker(t, &up, session, &clock)
	if err := worker.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	// The next passes of the pause, and the folder worker's sweep, queue no second move.
	if again := node.returnAll(t); again != 0 {
		t.Fatalf("a second pass ended %d", again)
	}
	folders := NewFolderWorker(node.repository, fixedEnsurer{}, ingest.ActionQueue{}, node.repository, node.repository)
	folders.Status, folders.Now = node.repository, time.Now
	if err := folders.RescueOnce(ctx); err != nil {
		t.Fatal(err)
	}
	states, err := node.repository.IngestActionStatus(ctx, account(), ActionSource, rescueRef("snz-1"))
	if err != nil || len(states) != 1 {
		t.Fatalf("rescues = %v, %v", states, err)
	}
	up, clock = true, clock.Add(time.Hour)
	if err := worker.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if session.moved != 1 {
		t.Fatalf("moved %d", session.moved)
	}
}

// A crash between two snoozes leaves the second live; a new process's worker
// finishes it and leaves the first alone.
func TestLivePauseReturnAfterLeaseTakeover(t *testing.T) {
	node := newLiveSnoozeNode(t)
	ctx := context.Background()
	pausedSnooze(t, node, "snz-1", "m1")
	pausedSnooze(t, node, "snz-2", "m2")
	live, err := node.repository.LiveSnoozes(ctx, account())
	if err != nil || len(live) != 2 {
		t.Fatalf("live = %v, %v", live, err)
	}
	if err := node.repository.Transact(ctx, func(tx pgx.Tx) error {
		_, err := EndForPause(ctx, tx, node.repository, node.repository, node.repository, ingest.ActionQueue{}, live[0], time.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if returned := node.returnAll(t); returned != 1 {
		t.Fatalf("takeover returned %d", returned)
	}
	for _, id := range []string{"snz-1", "snz-2"} {
		states, err := node.repository.IngestActionStatus(ctx, account(), ActionSource, rescueRef(id))
		if err != nil || len(states) != 1 {
			t.Fatalf("%s rescues = %v, %v", id, states, err)
		}
	}
}

func TestLiveResumeDoesNotReSnooze(t *testing.T) {
	node := newLiveSnoozeNode(t)
	pausedSnooze(t, node, "snz-1", "m1")
	node.returnAll(t)
	// After a resume the worker claims what is due: the cancelled job is not.
	claims, err := node.repository.ClaimDueJobs(context.Background(), "resumed", time.Now(), time.Minute, 10)
	if err != nil || len(claims) != 0 {
		t.Fatalf("claims = %v, %v", claims, err)
	}
	if live, err := node.repository.LiveSnoozes(context.Background(), account()); err != nil || len(live) != 0 {
		t.Fatalf("live = %v, %v", live, err)
	}
}

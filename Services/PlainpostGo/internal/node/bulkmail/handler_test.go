package bulkmail

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/internal/node/archivefolder"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type fakeStore struct {
	sweep       []string
	owned       []string
	sweepCalled *Sweep
	ownedAsked  []string
}

func (s *fakeStore) BulkMailSweepMessageIDs(_ context.Context, _ pgx.Tx, _ identity.AccountID, _ identity.LogicalMailboxID, cutoff time.Time, keepUnread, keepStarred bool) ([]string, error) {
	s.sweepCalled = &Sweep{Cutoff: cutoff, KeepUnread: keepUnread, KeepStarred: keepStarred}
	return s.sweep, nil
}

func (s *fakeStore) BulkMailOwnedMessageIDs(_ context.Context, _ pgx.Tx, _ identity.AccountID, _ identity.LogicalMailboxID, ids []string) ([]string, error) {
	s.ownedAsked = ids
	return s.owned, nil
}

type fakeActions struct{ queued []ingest.Action }

func (a *fakeActions) Enqueue(_ context.Context, _ ingest.Tx, action ingest.Action) (string, error) {
	a.queued = append(a.queued, action)
	return "id", nil
}

type fakeStatus struct{ states []postgres.IngestActionState }

func (s *fakeStatus) IngestActionStatus(_ context.Context, _ identity.AccountID, source, ref string) ([]postgres.IngestActionState, error) {
	if source != ActionSource || ref != "job-1" {
		return nil, nil
	}
	return s.states, nil
}

type fakeTx struct{}

func (fakeTx) Transact(_ context.Context, fn func(pgx.Tx) error) error { return fn(nil) }

type fakeSync struct {
	calls   int
	logical []identity.LogicalMailboxID // each scoped fence's mailbox
}

func (s *fakeSync) RequestProviderSync(context.Context, identity.AccountID) error {
	s.calls++
	return nil
}

func (s *fakeSync) RequestMailboxSync(_ context.Context, _ identity.AccountID, logical identity.LogicalMailboxID, folders []string) error {
	s.calls++
	s.logical = append(s.logical, logical)
	return nil
}

// wholeAccountSync is a fence with no scoped form (a runtime from before NS-P2).
type wholeAccountSync struct{ calls int }

func (s *wholeAccountSync) RequestProviderSync(context.Context, identity.AccountID) error {
	s.calls++
	return nil
}

// NS-P2: the finished moves' fence is the job's own mailbox, not every mailbox of the account; a runtime
// without the scoped fence still gets the whole account's.
func TestFinishedMovesFenceTheJobsOwnMailbox(t *testing.T) {
	handler, _, _, status, sync := newHandler()
	status.states = []postgres.IngestActionState{{MessageID: "m1", State: "done"}}
	job := testJob(t, `{"action":"archive","message_ids":["m1"]}`)
	if err := handler.Run(context.Background(), job, scheduler.Outcome{}); err != nil {
		t.Fatal(err)
	}
	if len(sync.logical) != 1 || identity.EncodeLogicalMailboxID(sync.logical[0]) != job.MailboxID {
		t.Fatalf("the fence asked for %v, want the job's mailbox", sync.logical)
	}
	whole := &wholeAccountSync{}
	handler.Sync = whole
	if err := handler.Run(context.Background(), job, scheduler.Outcome{}); err != nil || whole.calls != 1 {
		t.Fatalf("without the scoped fence: err %v, whole-account fences %d", err, whole.calls)
	}
}

func testJob(t *testing.T, payload string) scheduler.Job {
	t.Helper()
	account, err := identity.ParseAccountID("6f1c4b8e-2d3a-4f5b-9c7d-1e2f3a4b5c6d")
	if err != nil {
		t.Fatal(err)
	}
	logical, err := identity.NewLogicalMailboxID(append(make([]byte, 31), 1))
	if err != nil {
		t.Fatal(err)
	}
	return scheduler.Job{ID: "job-1", AccountID: account.String(), Kind: Kind, DueAt: time.Now(), Payload: []byte(payload), MailboxID: identity.EncodeLogicalMailboxID(logical)}
}

func newHandler() (*Handler, *fakeStore, *fakeActions, *fakeStatus, *fakeSync) {
	store, actions, status, sync := &fakeStore{}, &fakeActions{}, &fakeStatus{}, &fakeSync{}
	return &Handler{Store: store, Actions: actions, Status: status, Tx: fakeTx{}, Sync: sync}, store, actions, status, sync
}

func TestFirstRunQueuesOneMovePerSweptMessage(t *testing.T) {
	handler, store, actions, _, sync := newHandler()
	store.sweep = []string{"m1", "m2"}
	job := testJob(t, `{"action":"archive","sweep":{"cutoff":"2026-11-03T10:00:00Z","keep_unread":true,"keep_starred":false}}`)
	err := handler.Run(context.Background(), job, scheduler.Outcome{})
	var deferred *scheduler.DeferredError
	if !errors.As(err, &deferred) {
		t.Fatalf("err = %v, want deferred", err)
	}
	if store.sweepCalled == nil || !store.sweepCalled.KeepUnread || store.sweepCalled.KeepStarred {
		t.Fatalf("sweep = %+v", store.sweepCalled)
	}
	if len(actions.queued) != 2 || sync.calls != 0 {
		t.Fatalf("queued %d, sync %d", len(actions.queued), sync.calls)
	}
	for i, action := range actions.queued {
		if action.MessageID != store.sweep[i] || action.Kind != ingest.ActionMove || action.DestinationRole != "archive" ||
			action.DestinationPath != "" || action.Source != ActionSource || action.SourceRef != "job-1" || action.MailboxID != job.MailboxID {
			t.Fatalf("action = %+v", action)
		}
	}
}

func TestMessageTargetsMapActionsToDestinations(t *testing.T) {
	for _, tc := range []struct{ payload, role, path string }{
		{`{"action":"delete","message_ids":["m1","x"]}`, "trash", ""},
		{`{"action":"move","destination_path":"Junk","message_ids":["m1","x"]}`, "", "Junk"},
		{`{"action":"archive","message_ids":["m1","x"]}`, "archive", ""},
	} {
		handler, store, actions, _, _ := newHandler()
		store.owned = []string{"m1"}
		_ = handler.Run(context.Background(), testJob(t, tc.payload), scheduler.Outcome{})
		if len(store.ownedAsked) != 2 || len(actions.queued) != 1 || actions.queued[0].DestinationRole != tc.role || actions.queued[0].DestinationPath != tc.path {
			t.Fatalf("%s: asked %v queued %+v", tc.payload, store.ownedAsked, actions.queued)
		}
	}
}

func TestNothingToMoveFinishesAtOnce(t *testing.T) {
	handler, _, actions, _, sync := newHandler()
	err := handler.Run(context.Background(), testJob(t, `{"action":"archive","message_ids":["gone"]}`), scheduler.Outcome{})
	if err != nil || len(actions.queued) != 0 || sync.calls != 0 {
		t.Fatalf("err %v queued %d sync %d", err, len(actions.queued), sync.calls)
	}
}

func TestLaterRunsWaitWithoutQueueingAgain(t *testing.T) {
	handler, store, actions, status, sync := newHandler()
	store.sweep = []string{"m1", "m2"}
	status.states = []postgres.IngestActionState{{MessageID: "m1", State: "done"}, {MessageID: "m2", State: "running"}}
	err := handler.Run(context.Background(), testJob(t, `{"action":"archive","message_ids":["m1","m2"]}`), scheduler.Outcome{})
	var deferred *scheduler.DeferredError
	if !errors.As(err, &deferred) || len(actions.queued) != 0 || store.ownedAsked != nil || sync.calls != 0 {
		t.Fatalf("err %v queued %d asked %v sync %d", err, len(actions.queued), store.ownedAsked, sync.calls)
	}
}

func TestFinishedMovesSyncThenSucceedOrFail(t *testing.T) {
	handler, _, _, status, sync := newHandler()
	status.states = []postgres.IngestActionState{{MessageID: "m1", State: "done"}, {MessageID: "m2", State: "done"}}
	if err := handler.Run(context.Background(), testJob(t, `{"action":"archive","message_ids":["m1","m2"]}`), scheduler.Outcome{}); err != nil || sync.calls != 1 {
		t.Fatalf("done: err %v sync %d", err, sync.calls)
	}
	status.states[1].State = "failed"
	err := handler.Run(context.Background(), testJob(t, `{"action":"archive","message_ids":["m1","m2"]}`), scheduler.Outcome{})
	var retry *scheduler.RetryableError
	var deferred *scheduler.DeferredError
	if err == nil || errors.As(err, &retry) || errors.As(err, &deferred) || err.Error() != FailureReason || sync.calls != 2 {
		t.Fatalf("failed: err %v sync %d", err, sync.calls)
	}
}

func TestOnScheduledRefusesAnInvalidPayload(t *testing.T) {
	handler, _, _, _, _ := newHandler()
	if err := handler.OnScheduled(context.Background(), nil, testJob(t, `{"action":"archive"}`)); err == nil {
		t.Fatal("accepted an invalid payload")
	}
	if err := handler.OnScheduled(context.Background(), nil, testJob(t, `{"action":"archive","message_ids":["m1"]}`)); err != nil {
		t.Fatalf("refused a valid payload: %v", err)
	}
}

type fakeArchive struct {
	calls int
	err   error
}

func (a *fakeArchive) Ensure(context.Context, identity.AccountID, identity.LogicalMailboxID) error {
	a.calls++
	return a.err
}

func TestArchiveCreatesAMissingArchiveFolderFirst(t *testing.T) {
	handler, store, actions, _, _ := newHandler()
	archive := &fakeArchive{}
	handler.Archive = archive
	store.owned = []string{"m1"}
	_ = handler.Run(context.Background(), testJob(t, `{"action":"archive","message_ids":["m1"]}`), scheduler.Outcome{})
	if archive.calls != 1 || len(actions.queued) != 1 {
		t.Fatalf("ensure %d queued %d", archive.calls, len(actions.queued))
	}
	// An account that gets no Archive folder (Gmail) still moves to its archive role.
	archive.err = archivefolder.ErrRefused
	actions.queued = nil
	_ = handler.Run(context.Background(), testJob(t, `{"action":"archive","message_ids":["m1"]}`), scheduler.Outcome{})
	if len(actions.queued) != 1 {
		t.Fatalf("refused folder: queued %d", len(actions.queued))
	}
	// Trouble creating it is tried again before anything is queued.
	archive.err = errors.New("lane busy")
	actions.queued = nil
	err := handler.Run(context.Background(), testJob(t, `{"action":"archive","message_ids":["m1"]}`), scheduler.Outcome{})
	var retry *scheduler.RetryableError
	if !errors.As(err, &retry) || len(actions.queued) != 0 {
		t.Fatalf("transient: err %v queued %d", err, len(actions.queued))
	}
	// Trash and Move never need it.
	archive.calls = 0
	_ = handler.Run(context.Background(), testJob(t, `{"action":"delete","message_ids":["m1"]}`), scheduler.Outcome{})
	if archive.calls != 0 {
		t.Fatal("delete ensured an Archive folder")
	}
}

func TestRunsMayTakeLongerThanTheDefault(t *testing.T) {
	var handler scheduler.RunLimiter = &Handler{}
	if handler.RunLimit() < 5*time.Minute {
		t.Fatalf("run limit = %v", handler.RunLimit())
	}
}

// #46: mark read and mark unread queue a read-state change per owned message (set_seen, on the bulk source), never
// a move, and need no Archive folder.
func TestReadStateJobsQueueSetSeen(t *testing.T) {
	for action, seen := range map[string]bool{ActionMarkRead: true, ActionMarkUnread: false} {
		handler, store, actions, _, _ := newHandler()
		archive := &fakeArchive{}
		handler.Archive = archive
		store.owned = []string{"m1", "m2"}
		job := testJob(t, `{"action":"`+action+`","message_ids":["m2","x","m1"]}`)
		err := handler.Run(context.Background(), job, scheduler.Outcome{})
		var deferred *scheduler.DeferredError
		if !errors.As(err, &deferred) || archive.calls != 0 || len(store.ownedAsked) != 3 || len(actions.queued) != 2 {
			t.Fatalf("%s: err %v ensure %d asked %v queued %+v", action, err, archive.calls, store.ownedAsked, actions.queued)
		}
		for i, queued := range actions.queued {
			if queued.MessageID != store.owned[i] || queued.Kind != ingest.ActionSetSeen || queued.Seen != seen || queued.DestinationRole != "" ||
				queued.DestinationPath != "" || queued.Source != ActionSource || queued.SourceRef != "job-1" || queued.MailboxID != job.MailboxID {
				t.Fatalf("%s: action = %+v", action, queued)
			}
		}
	}
}

func TestFailedReadStateJobSaysChangedNotMoved(t *testing.T) {
	handler, _, _, status, sync := newHandler()
	status.states = []postgres.IngestActionState{{MessageID: "m1", State: "done"}, {MessageID: "m2", State: "failed"}}
	err := handler.Run(context.Background(), testJob(t, `{"action":"mark_read","message_ids":["m1","m2"]}`), scheduler.Outcome{})
	if err == nil || err.Error() != ReadStateFailureReason || sync.calls != 1 {
		t.Fatalf("err %v sync %d", err, sync.calls)
	}
}

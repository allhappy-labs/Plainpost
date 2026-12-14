package sync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/core/host"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/mail/vocabulary"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/mutation"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	sessionowner "github.com/allhappy-labs/plainpost/services/internal/node/session"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestManagedWorkerProviderSyncWaitRequiresCompletedGeneration(t *testing.T) {
	worker := newManagedWorker(Worker{})
	generation := worker.enqueue(true)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	if err := worker.waitSync(ctx, generation); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("uncompleted provider sync wait = %v, want deadline", err)
	}
	worker.markSyncCompleted(true)
	if err := worker.waitSync(context.Background(), generation); err != nil {
		t.Fatalf("completed provider sync wait = %v", err)
	}
}

func TestClassifyCheckpointErrorKeepsSerializationFailureAPlainDatabaseRetry(t *testing.T) {
	for _, code := range []string{"40001", "40P01"} {
		input := fmt.Errorf("commit provider page: %w", &pgconn.PgError{Code: code, Message: "could not serialize access due to concurrent update"})
		classified := classifyCheckpointError(input)
		var providerErr *provider.ProviderError
		if errors.As(classified, &providerErr) {
			t.Fatalf("classifyCheckpointError(%s) = %#v, want the database error (no mailbox failure backoff)", code, providerErr)
		}
		if !postgres.IsTransientError(classified) {
			t.Fatalf("classifyCheckpointError(%s) = %v, want a transient database error", code, classified)
		}
	}
}

// resetRuntimeDiagnosticStates empties the process-wide diagnostic dedupe
// state for one test and again when it ends, so a repeated run (-count>1)
// logs its first diagnostic again.
func resetRuntimeDiagnosticStates(t *testing.T) {
	t.Helper()
	reset := func() {
		runtimeAdmissionDiagnosticStates.Clear()
		runtimeReadinessDiagnosticStates.Clear()
	}
	reset()
	t.Cleanup(reset)
}

func TestClientAdmissionDiagnosticCapturesBlockedLifecycleStateOnce(t *testing.T) {
	resetRuntimeDiagnosticStates(t)
	previous := slog.Default()
	var logs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	t.Setenv("PLAINPOST_NODE_STARTUP_DIAGNOSTICS", "enabled")
	t.Setenv("PLAINPOST_TAILSCALE_HOSTNAME", "runtime-admission-test")
	runtime := &Runtime{}
	for range 2 {
		if err := runtime.ClientAPIReady(context.Background()); err == nil {
			t.Fatal("blocked runtime reported client API ready")
		}
	}
	diagnostic := logs.String()
	for _, field := range []string{
		"stage=runtime-client-admission",
		"level=INFO",
		"lifecycle_live=false",
		"stopping=false",
		"unconfigured=false",
		"run_ctx=nil",
		"fatal=false",
		"client_api_ready=false",
		"mutation_ready=false",
		"recovery_blocked=false",
	} {
		if !strings.Contains(diagnostic, field) {
			t.Fatalf("runtime admission diagnostic = %q, want %s", diagnostic, field)
		}
	}
	if strings.Contains(diagnostic, "runtime-admission-test") {
		t.Fatalf("runtime admission diagnostic = %q, logged the node host name", diagnostic)
	}
	if got := strings.Count(diagnostic, "stage=runtime-client-admission"); got != 1 {
		t.Fatalf("runtime admission diagnostic count = %d, want one", got)
	}
}

func TestRuntimeReadinessDiagnosticCapturesDurableAndInMemoryWorkerState(t *testing.T) {
	resetRuntimeDiagnosticStates(t)
	previous := slog.Default()
	var logs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	t.Setenv("PLAINPOST_NODE_STARTUP_DIAGNOSTICS", "enabled")
	t.Setenv("PLAINPOST_TAILSCALE_HOSTNAME", "runtime-worker-test")
	account := testAccount(t, "10000000-0000-4000-8000-000000000061")
	logical := testLogical(t, 61)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	store := &memoryProjection{state: persistedState{Mailbox: mailbox.Provider, Logical: logical, BaselineComplete: false, FailureCount: 2}}
	runtime, err := newRuntime(store, []Worker{{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, &scriptedSession{})}}, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	runtime.mu.Lock()
	runtime.running = true
	runtime.lifecycleLive = true
	runtime.configCurrent = true
	runtime.runCtx = context.Background()
	runtime.mu.Unlock()
	if err := runtime.Ready(context.Background()); err == nil {
		t.Fatal("incoherent worker readiness unexpectedly succeeded")
	}
	diagnostic := logs.String()
	for _, field := range []string{
		"stage=runtime-readiness-worker",
		"level=INFO",
		"worker=0",
		"durable_baseline_complete=false",
		"durable_blocked=false",
		"durable_failure_count=2",
		"in_memory_owner=true",
		"in_memory_running=false",
		"in_memory_retired=false",
		"reason=baseline-incomplete",
	} {
		if !strings.Contains(diagnostic, field) {
			t.Fatalf("runtime worker readiness diagnostic = %q, want %s", diagnostic, field)
		}
	}
}

func TestRuntimeReadinessDiagnosticStateIsBoundedAcrossFailureGenerations(t *testing.T) {
	resetRuntimeDiagnosticStates(t)
	t.Setenv("PLAINPOST_NODE_STARTUP_DIAGNOSTICS", "enabled")
	t.Setenv("PLAINPOST_TAILSCALE_HOSTNAME", "runtime-worker-bounded")
	account := testAccount(t, "10000000-0000-4000-8000-000000000062")
	logical := testLogical(t, 62)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	store := &memoryProjection{state: persistedState{Mailbox: mailbox.Provider, Logical: logical}}
	runtime, err := newRuntime(store, []Worker{{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, &scriptedSession{})}}, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	managed := runtime.workers[(Worker{Account: account, Mailbox: mailbox}).Key()]
	if managed == nil {
		t.Fatal("runtime worker was not installed")
	}
	state := checkpointFromFixture(persistedState{Mailbox: mailbox.Provider, Logical: logical})
	for generation := uint32(0); generation < 256; generation++ {
		state.FailureCount = generation
		logRuntimeWorkerReadinessDiagnostic(0, managed, state, "baseline-incomplete")
	}
	entries := 0
	runtimeReadinessDiagnosticStates.Range(func(key, _ any) bool {
		if strings.HasPrefix(key.(string), "runtime-worker-bounded/0/") {
			entries++
		}
		return true
	})
	if entries != 1 {
		t.Fatalf("readiness diagnostic state entries = %d, want one bounded entry", entries)
	}
}

func TestRuntimeProviderFailureDiagnosticKeepsOnlyAllowlistedRecoveryFields(t *testing.T) {
	previous := slog.Default()
	var logs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	t.Setenv("PLAINPOST_NODE_STARTUP_DIAGNOSTICS", "enabled")
	secret := "provider-failure-secret-never-render"
	providerErr := provider.NewError(provider.TagUnavailable, provider.RetrySafe, 0, errors.New(secret))
	logRuntimeProviderFailureDiagnostic("wait-for-change", providerErr, 8)
	logRuntimeProviderFailureDiagnostic("unexpected-"+secret, providerErr, 9)
	diagnostic := logs.String()
	for _, field := range []string{
		"level=INFO",
		"stage=runtime-provider-failure",
		"worker_stage=wait-for-change",
		"mailbox_stage=provider-recovery",
		"provider_tag=unavailable",
		"retry_disposition=safe",
		"failure_count=8",
	} {
		if !strings.Contains(diagnostic, field) {
			t.Fatalf("provider failure diagnostic = %q, want %s", diagnostic, field)
		}
	}
	for _, forbidden := range []string{secret, "INBOX", "account", "raw_id", "cause"} {
		if strings.Contains(diagnostic, forbidden) {
			t.Fatalf("provider failure diagnostic leaked %q: %q", forbidden, diagnostic)
		}
	}
	if got := strings.Count(diagnostic, "stage=runtime-provider-failure"); got != 1 {
		t.Fatalf("provider failure diagnostic count = %d, want one allowlisted stage", got)
	}
}

// persistedState is a test-double fixture, kept deliberately outside the
// runtime contract so production adapters share only mail.MailboxCheckpoint.
// These conversions preserve older fixture literals while testing the same
// canonical checkpoint passed to the runtime store boundary.
type persistedState struct {
	Mailbox             mail.ProviderMailbox
	Logical             identity.LogicalMailboxID
	Cursor              string
	Revision            uint64
	ObservedUIDValidity uint32
	BaselineComplete    bool
	KnownRawIDs         []string
	FailureCount        uint32
	NextAttemptAt       *time.Time
	LastSuccessAt       *time.Time
	BlockedErrorTag     vocabulary.ErrorTag
}

func checkpointFromFixture(state persistedState) mail.MailboxCheckpoint {
	return mail.MailboxCheckpoint{
		LogicalMailbox:      state.Logical,
		Provider:            state.Mailbox,
		Cursor:              state.Cursor,
		Revision:            state.Revision,
		ObservedUIDValidity: state.ObservedUIDValidity,
		BaselineComplete:    state.BaselineComplete,
		FailureCount:        state.FailureCount,
		NextAttemptAt:       cloneTime(state.NextAttemptAt),
		LastSuccessAt:       cloneTime(state.LastSuccessAt),
		BlockedErrorTag:     state.BlockedErrorTag,
	}
}

func fixtureFromCheckpoint(state mail.MailboxCheckpoint) persistedState {
	return persistedState{
		Mailbox:             state.Provider,
		Logical:             state.LogicalMailbox,
		Cursor:              state.Cursor,
		Revision:            state.Revision,
		ObservedUIDValidity: state.ObservedUIDValidity,
		BaselineComplete:    state.BaselineComplete,
		FailureCount:        state.FailureCount,
		NextAttemptAt:       cloneTime(state.NextAttemptAt),
		LastSuccessAt:       cloneTime(state.LastSuccessAt),
		BlockedErrorTag:     state.BlockedErrorTag,
	}
}

// This catches a restart bug where a worker publishes or advances process-local
// state before the Task 2 projection transaction has committed it.  A restart
// must make its incremental request from the exact durable cursor, and the
// initial projection must not generate a client-visible delta.
func TestRuntimeKeepsBaselineSilentAndRestartsFromCommittedCheckpoint(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000001")
	logical := testLogical(t, 1)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	store := &memoryProjection{state: persistedState{Mailbox: mailbox.Provider}}

	baseline := provider.SyncPage{
		Mailbox:             mailbox,
		ObservedUIDValidity: 17,
		NextCursor:          "checkpoint-one",
		Changes:             []provider.ProviderMessageChange{upsert(mailbox, "1", "1001", "2001", "baseline")},
	}
	firstSession := &scriptedSession{pages: []provider.SyncPage{baseline}}
	publisher := &recordingPublisher{store: store}
	worker := Worker{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, firstSession)}
	runtime, err := newRuntime(store, []Worker{worker}, publisher, Options{})
	if err != nil {
		t.Fatal(err)
	}

	if err := runtime.SyncOnce(context.Background(), worker.Key()); err != nil {
		t.Fatalf("baseline SyncOnce() = %v", err)
	}
	if got := publisher.deltas(); len(got) != 0 {
		t.Fatalf("initial baseline published %#v, want no client delta", got)
	}
	if got := store.snapshot(); got.Cursor != "checkpoint-one" || got.Revision != 1 || len(got.KnownRawIDs) != 1 || got.KnownRawIDs[0] != "1" {
		t.Fatalf("baseline checkpoint = %#v, want cursor, revision, and membership committed together", got)
	}

	incremental := provider.SyncPage{
		Mailbox:             mailbox,
		ObservedUIDValidity: 17,
		NextCursor:          "checkpoint-two",
		Changes:             []provider.ProviderMessageChange{upsert(mailbox, "2", "1002", "2002", "incremental")},
	}
	restartedSession := &scriptedSession{pages: []provider.SyncPage{incremental}}
	restartedWorker := worker
	restartedWorker.Owner = testSessionOwner(t, logical, restartedSession)
	restarted, err := newRuntime(store, []Worker{restartedWorker}, publisher, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.SyncOnce(context.Background(), restartedWorker.Key()); err != nil {
		t.Fatalf("restart SyncOnce() = %v", err)
	}
	requests := restartedSession.requests()
	if len(requests) != 1 || requests[0].Mode != provider.SyncIncremental || requests[0].Cursor != "checkpoint-one" {
		t.Fatalf("restart request = %#v, want incremental from durable checkpoint-one", requests)
	}
	if got := publisher.deltas(); len(got) != 1 || got[0].Cursor != "checkpoint-two" || !got[0].Committed {
		t.Fatalf("published deltas = %#v, want one post-commit incremental delta", got)
	}
}

// A local provider-generation fence can reject a prepared replacement without
// any IMAP command. The former provider ref names an invalid UID namespace, so
// generic draft observation must rebind it only from the current complete
// Drafts projection (or discard it when the exact Message-ID is absent).
func TestProviderEpochChangedDraftRecoveryRebindsOnlyCurrentDraftsEvidence(t *testing.T) {
	logical := testLogical(t, 97)
	now := time.Date(2026, 8, 21, 22, 0, 0, 0, time.UTC)
	old := mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "Drafts", Epoch: 3}, RawID: "42"}
	draft := mail.Draft{
		ID:                  "provider-epoch-rebind",
		Revision:            3,
		UpdatedAt:           now,
		LogicalMailbox:      logical,
		RFCMessageID:        "<provider-epoch-rebind@example.test>",
		To:                  []mail.Address{{Mailbox: "recipient@example.test"}},
		PreviousProviderRef: &old,
		SyncState:           mail.DraftReconciling,
	}
	current := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Drafts", Epoch: 4}, ExpectedUIDValidity: 29}
	for _, test := range []struct {
		name      string
		reference mail.DraftProviderReference
		found     bool
		wantState mail.DraftSyncState
		wantRef   *mail.DraftProviderReference
	}{
		{
			name:      "found exact Message-ID rebinds current generation",
			reference: mail.DraftProviderReference{Mailbox: current.Provider, RawID: "73"},
			found:     true,
			wantState: mail.DraftAppended,
			wantRef:   &mail.DraftProviderReference{Mailbox: current.Provider, RawID: "73"},
		},
		{
			name:      "absent after complete baseline returns local composition",
			wantState: mail.DraftLocal,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			next, changed, err := rebindProviderEpochChangedDraft(draft, current, draft.RFCMessageID, test.reference, test.found, now.Add(time.Second))
			if err != nil || !changed {
				t.Fatalf("rebindProviderEpochChangedDraft() = %#v, changed=%t, %v; want changed exact recovery", next, changed, err)
			}
			if next.Revision != draft.Revision+1 || next.SyncState != test.wantState || next.DeletedAt != nil || next.PreviousProviderRef != nil {
				t.Fatalf("rebound draft = %#v; want revision %d %s without stale refs", next, draft.Revision+1, test.wantState)
			}
			if !reflect.DeepEqual(next.ProviderRef, test.wantRef) {
				t.Fatalf("rebound provider ref = %#v; want %#v", next.ProviderRef, test.wantRef)
			}
		})
	}
	if _, changed, err := rebindProviderEpochChangedDraft(draft, current, "<different@example.test>", mail.DraftProviderReference{}, false, now.Add(time.Second)); err == nil || changed {
		t.Fatalf("rebindProviderEpochChangedDraft(wrong Message-ID) = changed=%t, %v; want fail closed", changed, err)
	}
}

// This catches a multi-page import regression. Task 4 resumes later baseline
// pages through SyncIncremental with the committed provider cursor, so silence
// must be persisted separately from the request mode and survive a restart.
func TestRuntimeKeepsEveryInitialImportPageSilentAcrossRestart(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000002")
	logical := testLogical(t, 2)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	store := &memoryProjection{state: persistedState{Mailbox: mailbox.Provider}}
	publisher := &recordingPublisher{store: store}
	first := Worker{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, &scriptedSession{pages: []provider.SyncPage{{
		Mailbox: mailbox, ObservedUIDValidity: 17, NextCursor: "import-one", HasMore: true,
		Changes: []provider.ProviderMessageChange{upsert(mailbox, "1", "1101", "2101", "first import page")},
	}}})}
	runtime, err := newRuntime(store, []Worker{first}, publisher, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.SyncOnce(context.Background(), first.Key()); err != nil {
		t.Fatalf("first import page = %v", err)
	}
	if state := store.snapshot(); state.BaselineComplete || state.Cursor != "import-one" {
		t.Fatalf("first persisted import checkpoint = %#v, want incomplete baseline", state)
	}

	secondSession := &scriptedSession{pages: []provider.SyncPage{{
		Mailbox: mailbox, ObservedUIDValidity: 17, NextCursor: "import-two",
		Changes: []provider.ProviderMessageChange{upsert(mailbox, "2", "1102", "2102", "last import page")},
	}}}
	restartedWorker := first
	restartedWorker.Owner = testSessionOwner(t, logical, secondSession)
	restarted, err := newRuntime(store, []Worker{restartedWorker}, publisher, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.SyncOnce(context.Background(), restartedWorker.Key()); err != nil {
		t.Fatalf("resumed import page = %v", err)
	}
	requests := secondSession.requests()
	if len(requests) != 1 || requests[0].Mode != provider.SyncBaseline || requests[0].Cursor != "import-one" {
		t.Fatalf("resumed import request = %#v, want the first sync to continue from import-one", requests)
	}
	if state := store.snapshot(); !state.BaselineComplete || state.Cursor != "import-two" {
		t.Fatalf("final import checkpoint = %#v, want completed baseline", state)
	}
	if got := publisher.deltas(); len(got) != 0 {
		t.Fatalf("initial import published %#v, want no client deltas", got)
	}
}

// Incremental pages are individually visible only after their own cursor and
// revision commit. A provider page with HasMore must not defer publication
// until the final page, because a crash between pages must retain the durable
// continuation cursor and the client-visible prefix in the same order.
func TestRuntimePublishesEveryCommittedIncrementalPageInCursorOrder(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000007")
	logical := testLogical(t, 12)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	store := &memoryProjection{state: persistedState{Mailbox: mailbox.Provider, Cursor: "before", Revision: 9, BaselineComplete: true}}
	publisher := &recordingPublisher{store: store}
	session := &scriptedSession{pages: []provider.SyncPage{
		{Mailbox: mailbox, ObservedUIDValidity: 17, NextCursor: "after-one", HasMore: true, Changes: []provider.ProviderMessageChange{upsert(mailbox, "1", "1601", "2601", "first incremental")}},
		{Mailbox: mailbox, ObservedUIDValidity: 17, NextCursor: "after-two", Changes: []provider.ProviderMessageChange{upsert(mailbox, "2", "1602", "2602", "second incremental")}},
	}}
	worker := Worker{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, session)}
	runtime, err := newRuntime(store, []Worker{worker}, publisher, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.SyncOnce(context.Background(), worker.Key()); err != nil {
		t.Fatalf("first incremental page = %v", err)
	}
	if err := runtime.SyncOnce(context.Background(), worker.Key()); err != nil {
		t.Fatalf("second incremental page = %v", err)
	}
	if got := publisher.deltas(); len(got) != 2 || got[0].Cursor != "after-one" || got[0].Revision != 10 || got[1].Cursor != "after-two" || got[1].Revision != 11 || !got[0].Committed || !got[1].Committed {
		t.Fatalf("published incremental deltas = %#v, want ordered post-commit pages", got)
	}
	if requests := session.requests(); len(requests) != 2 || requests[0].Cursor != "before" || requests[1].Cursor != "after-one" || requests[0].Mode != provider.SyncIncremental || requests[1].Mode != provider.SyncIncremental {
		t.Fatalf("incremental requests = %#v, want continuation from each committed cursor", requests)
	}
}

// A publisher is an unreliable delivery edge, not the source of truth for a
// committed wake. A publication that failed stays in the durable outbox, and
// after a restart it is published before any later revision, so a crash never
// drops a client wake and never reorders one. The provider's next page does
// not wait for it.
func TestRuntimeReplaysCommittedPublicationInOrderAfterRestart(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000017")
	logical := testLogical(t, 22)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	store := &memoryProjection{state: persistedState{Mailbox: mailbox.Provider, Logical: logical, Cursor: "before", Revision: 1, BaselineComplete: true}}
	publisher := &recordingPublisher{store: store, failures: 1}
	firstSession := &scriptedSession{pages: []provider.SyncPage{{
		Mailbox: mailbox, ObservedUIDValidity: 17, NextCursor: "after-one", HasMore: true,
		Changes: []provider.ProviderMessageChange{upsert(mailbox, "1", "2201", "3201", "first")},
	}}}
	first := Worker{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, firstSession)}
	firstRuntime, err := newRuntime(store, []Worker{first}, publisher, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := firstRuntime.SyncOnce(context.Background(), first.Key()); err == nil {
		t.Fatal("SyncOnce() hid the publisher failure")
	}
	if requests := firstSession.requests(); len(requests) != 1 || requests[0].Cursor != "before" {
		t.Fatalf("first provider requests = %#v, want exactly one committed page", requests)
	}

	secondSession := &scriptedSession{pages: []provider.SyncPage{{
		Mailbox: mailbox, ObservedUIDValidity: 17, NextCursor: "after-two",
		Changes: []provider.ProviderMessageChange{upsert(mailbox, "2", "2202", "3202", "second")},
	}}}
	second := Worker{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, secondSession)}
	restarted, err := newRuntime(store, []Worker{second}, publisher, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.SyncOnce(context.Background(), second.Key()); err != nil {
		t.Fatalf("restart SyncOnce() = %v", err)
	}
	if requests := secondSession.requests(); len(requests) != 1 || requests[0].Cursor != "after-one" {
		t.Fatalf("restart provider requests = %#v, want the next page from the committed cursor", requests)
	}
	if got := publisher.deltas(); len(got) != 2 || got[0].Revision != 2 || got[0].Cursor != "after-one" || got[1].Revision != 3 || got[1].Cursor != "after-two" {
		t.Fatalf("durable publication replay = %#v, want exact ordered revisions", got)
	}
}

// A provider epoch rollover is not a client delete storm. The old active
// membership is retired by the Task 2 transaction, the replacement baseline
// remains silent through completion, and only later epoch-two incrementals
// are published.
func TestRuntimeEpochResetRebaselinesSilentlyBeforePublishingNewEpoch(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000008")
	logical := testLogical(t, 13)
	first := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	second := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 2}}
	store := &memoryProjection{state: persistedState{Mailbox: first.Provider, Cursor: "epoch-one", Revision: 4, ObservedUIDValidity: 17, BaselineComplete: true, KnownRawIDs: []string{"1"}}}
	publisher := &recordingPublisher{store: store}
	session := &scriptedSession{pages: []provider.SyncPage{
		{Mailbox: first, ObservedUIDValidity: 23, EpochReset: true},
		{Mailbox: second, ObservedUIDValidity: 23, NextCursor: "epoch-two-baseline", Changes: []provider.ProviderMessageChange{upsert(second, "2", "1702", "2702", "new baseline")}},
		{Mailbox: second, ObservedUIDValidity: 23, NextCursor: "epoch-two-incremental", Changes: []provider.ProviderMessageChange{upsert(second, "3", "1703", "2703", "new incremental")}},
	}}
	worker := Worker{Account: account, Mailbox: first, Owner: testSessionOwner(t, logical, session)}
	runtime, err := newRuntime(store, []Worker{worker}, publisher, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.SyncOnce(context.Background(), worker.Key()); err != nil {
		t.Fatalf("epoch reset = %v", err)
	}
	if state := store.snapshot(); state.Mailbox != second.Provider || state.BaselineComplete || state.Cursor != "" || state.Revision != 0 || len(state.KnownRawIDs) != 0 {
		t.Fatalf("epoch successor = %#v, want fresh silent epoch-two baseline", state)
	}
	if err := runtime.SyncOnce(context.Background(), worker.Key()); err != nil {
		t.Fatalf("epoch-two baseline = %v", err)
	}
	if got := publisher.deltas(); len(got) != 1 || got[0].Publication.Changes[0].Kind != mail.ProjectionEpochReset || got[0].Mailbox != second || got[0].Cursor != "" {
		t.Fatalf("epoch reset publication = %#v, want one durable epoch invalidation", got)
	}
	if err := runtime.SyncOnce(context.Background(), worker.Key()); err != nil {
		t.Fatalf("epoch-two incremental = %v", err)
	}
	if got := publisher.deltas(); len(got) != 2 || got[1].Mailbox != second || got[1].Cursor != "epoch-two-incremental" || got[1].Revision <= got[0].Revision {
		t.Fatalf("epoch-two publication = %#v, want reset then one post-baseline epoch-two delta", got)
	}
}

// A UIDVALIDITY reset advances the durable provider mailbox epoch. The shared
// owner must accept the successor epoch before the worker enters its next
// change wait; otherwise owner admission returns bare provider.ErrInvalid and
// the runtime becomes fatal despite the baseline having committed.
func TestRuntimeEpochResetRefreshesOwnerViewBeforeChangeWait(t *testing.T) {
	account := testAccount(t, "10000000-0000-0000-0000-000000000083")
	logical := testLogical(t, 83)
	first := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	second := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 2}}
	store := &memoryProjection{state: persistedState{
		Mailbox: first.Provider, Logical: logical, Cursor: "epoch-one", Revision: 1,
		ObservedUIDValidity: 17, BaselineComplete: true, KnownRawIDs: []string{"1"},
	}}
	session := &epochResetWaitSession{scriptedSession: scriptedSession{pages: []provider.SyncPage{
		{Mailbox: first, ObservedUIDValidity: 23, EpochReset: true},
		{Mailbox: second, ObservedUIDValidity: 23, NextCursor: "epoch-two-baseline", Changes: []provider.ProviderMessageChange{upsert(second, "2", "1702", "2702", "new baseline")}},
	}}}
	worker := Worker{Account: account, Mailbox: first, Owner: testSessionOwner(t, logical, session)}
	t.Cleanup(func() { _ = worker.Owner.Close() })
	probeContext, probeCancel := context.WithTimeout(context.Background(), time.Second)
	_, _, probeErr := worker.Owner.WaitForChange(probeContext, provider.ChangeRequest{Mailbox: second, Cursor: "unconfigured", MaximumWait: time.Second})
	probeCancel()
	if !errors.Is(probeErr, provider.ErrInvalid) {
		t.Fatalf("pre-refresh successor wait = %v; want bare provider.ErrInvalid", probeErr)
	}
	runtime, err := newRuntime(store, []Worker{worker}, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.SyncOnce(context.Background(), worker.Key()); err != nil {
		t.Fatalf("epoch reset = %v", err)
	}
	if err := runtime.SyncOnce(context.Background(), worker.Key()); err != nil {
		t.Fatalf("successor baseline = %v", err)
	}
	managed := runtime.workers[worker.Key()]
	if managed == nil {
		t.Fatal("runtime worker was not retained after epoch reset")
	}
	state := checkpointFromFixture(store.snapshot())
	if state.Provider != second.Provider || !state.BaselineComplete || state.Cursor == "" {
		t.Fatalf("successor checkpoint = %#v; want complete epoch-two baseline", state)
	}
	waitContext, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	signal, handoff, err := runtime.waitForChange(waitContext, managed, state)
	if err != nil {
		t.Fatalf("waitForChange() = %v; want successor epoch admitted after reset", err)
	}
	if handoff == nil || signal.Mailbox != second || signal.Kind != provider.SignalProviderChange {
		t.Fatalf("successor change signal = %#v handoff=%v; want exact epoch-two provider change", signal, handoff != nil)
	}
	worker.Owner.AbandonSync(handoff)
	if got := len(session.requests()); got != 2 {
		t.Fatalf("provider synchronize requests = %d; want exactly reset and successor baseline", got)
	}
}

func TestRuntimeConcurrentSixMailboxEpochResetsRefreshSharedOwner(t *testing.T) {
	account := testAccount(t, "10000000-0000-0000-0000-000000000084")
	logical := testLogical(t, 84)
	mailboxIDs := []string{"INBOX", "Sent", "Drafts", "Trash", "Archive", "All"}
	views := make([]provider.MailboxRef, 0, len(mailboxIDs))
	states := make(map[string]mail.MailboxCheckpoint, len(mailboxIDs))
	pages := make(map[string][]provider.SyncPage, len(mailboxIDs))
	workers := make([]Worker, 0, len(mailboxIDs))
	for index, mailboxID := range mailboxIDs {
		first := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: mailboxID, Epoch: 1}}
		second := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: mailboxID, Epoch: 2}}
		views = append(views, first)
		states[mailboxID] = mail.MailboxCheckpoint{
			LogicalMailbox: logical, Provider: first.Provider, Cursor: "epoch-one-" + mailboxID,
			Revision: uint64(index + 1), ObservedUIDValidity: 17, BaselineComplete: true,
		}
		pages[mailboxID] = []provider.SyncPage{
			{Mailbox: first, ObservedUIDValidity: 23, EpochReset: true},
			{Mailbox: second, ObservedUIDValidity: 23, NextCursor: provider.ProviderCursor("epoch-two-" + mailboxID), Changes: []provider.ProviderMessageChange{upsert(second, "2", "1702", "2702", mailboxID)}},
		}
		workers = append(workers, Worker{Account: account, Mailbox: first})
	}
	session := &sixMailboxEpochSession{pages: pages}
	owner := testSessionOwner(t, logical, session)
	if owner == nil {
		t.Fatal("shared session owner is nil")
	}
	for index := range workers {
		workers[index].Owner = owner
	}
	t.Cleanup(func() { _ = owner.Close() })
	store := &epochMultiCheckpointStore{multiCheckpointStore: &multiCheckpointStore{states: states}}
	runtime, err := newRuntime(store, workers, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	resetDone := make(chan error, len(workers))
	for _, worker := range workers {
		worker := worker
		go func() {
			<-start
			resetDone <- runtime.SyncOnce(context.Background(), worker.Key())
		}()
	}
	close(start)
	for range workers {
		if err := <-resetDone; err != nil {
			t.Fatalf("concurrent epoch reset = %v", err)
		}
	}
	baselineDone := make(chan error, len(workers))
	for _, worker := range workers {
		worker := worker
		go func() {
			baselineDone <- runtime.SyncOnce(context.Background(), worker.Key())
		}()
	}
	for range workers {
		if err := <-baselineDone; err != nil {
			t.Fatalf("concurrent successor baseline = %v", err)
		}
	}
	for _, worker := range workers {
		managed := runtime.workers[worker.Key()]
		if managed == nil {
			t.Fatalf("worker %s was not retained", worker.Mailbox.Provider.ID)
		}
		state, err := store.Load(context.Background(), account, logical, worker.Mailbox.Provider.ID)
		if err != nil {
			t.Fatal(err)
		}
		if state.Provider.Epoch != 2 || !state.BaselineComplete || state.Cursor == "" {
			t.Fatalf("successor state %s = %#v; want complete epoch two", worker.Mailbox.Provider.ID, state)
		}
		signal, handoff, err := runtime.waitForChange(context.Background(), managed, state)
		if err != nil {
			t.Fatalf("successor wait %s = %v", worker.Mailbox.Provider.ID, err)
		}
		if handoff == nil || signal.Mailbox.Provider.ID != worker.Mailbox.Provider.ID || signal.Mailbox.Provider.Epoch != 2 || signal.Kind != provider.SignalProviderChange {
			t.Fatalf("successor signal %s = %#v handoff=%v; want exact epoch two", worker.Mailbox.Provider.ID, signal, handoff != nil)
		}
		owner.AbandonSync(handoff)
	}
}

func TestRuntimeWaitForChangeReconcilesWhenOwnerViewIsReplaced(t *testing.T) {
	account := testAccount(t, "10000000-0000-0000-0000-000000000085")
	logical := testLogical(t, 85)
	first := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	second := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 2}}
	store := &memoryProjection{state: persistedState{
		Mailbox: first.Provider, Logical: logical, Cursor: "epoch-one", Revision: 1,
		ObservedUIDValidity: 17, BaselineComplete: true, KnownRawIDs: []string{"1"},
	}}
	session := newOwnershipSession()
	owner := testSessionOwner(t, logical, session)
	t.Cleanup(func() { _ = owner.Close() })
	runtime, err := newRuntime(store, []Worker{{Account: account, Mailbox: first, Owner: owner}}, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	managed := runtime.worker((Worker{Account: account, Mailbox: first, Owner: owner}).Key())
	if managed == nil {
		t.Fatal("runtime worker was not retained")
	}
	state := checkpointFromFixture(store.snapshot())
	done := make(chan error, 1)
	go func() {
		_, _, waitErr := runtime.waitForChange(context.Background(), managed, state)
		done <- waitErr
	}()
	select {
	case <-session.waitStarted:
	case <-time.After(time.Second):
		t.Fatal("provider wait did not start")
	}
	store.replaceCheckpoint(mail.MailboxCheckpoint{
		Provider:            second.Provider,
		LogicalMailbox:      logical,
		Cursor:              "epoch-two",
		Revision:            1,
		ObservedUIDValidity: 23,
		BaselineComplete:    true,
	})
	if err := owner.ConfigureProviderViews([]provider.MailboxRef{second}); err != nil {
		t.Fatal(err)
	}
	select {
	case waitErr := <-done:
		if !errors.Is(waitErr, errWorkerTriggered) {
			t.Fatalf("replaced-view wait = %v; want errWorkerTriggered for durable reconcile", waitErr)
		}
	case <-time.After(time.Second):
		t.Fatal("replaced-view wait did not terminate")
	}
	select {
	case <-managed.triggers:
	default:
		t.Fatal("replaced-view wait did not enqueue durable reconciliation")
	}
}

func TestRuntimeReconcileWorkersRebasesStalePlanToDurableEpoch(t *testing.T) {
	account := testAccount(t, "10000000-0000-0000-0000-000000000087")
	logical := testLogical(t, 87)
	first := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	second := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 2}}
	store := &memoryProjection{state: persistedState{Mailbox: second.Provider, Logical: logical, Cursor: "epoch-two", Revision: 1, ObservedUIDValidity: 23, BaselineComplete: true}}
	owner := testSessionOwner(t, logical, &epochResetWaitSession{})
	t.Cleanup(func() { _ = owner.Close() })
	runtime, err := newRuntime(store, []Worker{{Account: account, Mailbox: first, Owner: owner}}, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.ReconcileWorkers(context.Background(), []Worker{{Account: account, Mailbox: first, Owner: owner}}); err != nil {
		t.Fatalf("ReconcileWorkers(stale epoch plan) = %v", err)
	}
	if runtime.worker((Worker{Account: account, Mailbox: first, Owner: owner}).Key()) != nil {
		t.Fatal("stale epoch worker remained installed")
	}
	if runtime.worker((Worker{Account: account, Mailbox: second, Owner: owner}).Key()) == nil {
		t.Fatal("durable successor epoch worker was not installed")
	}
	signal, handoff, err := owner.WaitForChange(context.Background(), provider.ChangeRequest{Mailbox: second, Cursor: "epoch-two", MaximumWait: time.Second})
	if err != nil || handoff == nil || signal.Mailbox != second {
		t.Fatalf("successor owner view = %#v handoff=%v err=%v; want epoch two", signal, handoff != nil, err)
	}
	owner.AbandonSync(handoff)
	_, _, err = owner.WaitForChange(context.Background(), provider.ChangeRequest{Mailbox: first, Cursor: "epoch-one", MaximumWait: time.Second})
	if !errors.Is(err, provider.ErrInvalid) {
		t.Fatalf("retired owner view error = %v; want provider.ErrInvalid", err)
	}
}

func TestRuntimeReconcileAndEpochRefreshUseConsistentLockOrder(t *testing.T) {
	account := testAccount(t, "10000000-0000-0000-0000-000000000088")
	logical := testLogical(t, 88)
	first := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	second := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 2}}
	store := &memoryProjection{state: persistedState{
		Mailbox: second.Provider, Logical: logical, Cursor: "epoch-two", Revision: 1,
		ObservedUIDValidity: 23, BaselineComplete: true,
	}}
	owner := testSessionOwner(t, logical, &epochResetWaitSession{})
	t.Cleanup(func() { _ = owner.Close() })
	reconcileEntered := make(chan struct{})
	releaseReconcile := make(chan struct{})
	refreshBlockedOnRuntime := make(chan struct{})
	var runtime *Runtime
	runtime, err := newRuntimeWithHooks(store, []Worker{{Account: account, Mailbox: first, Owner: owner}}, nil, Options{}, runtimeHooks{
		beforeReconcileInitialUnlock: func() {
			close(reconcileEntered)
			<-releaseReconcile
		},
		acquireEpochRefreshRuntimeLock: func() {
			close(refreshBlockedOnRuntime)
			runtime.mu.Lock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	reconcileDone := make(chan error, 1)
	go func() {
		reconcileDone <- runtime.ReconcileWorkers(context.Background(), []Worker{{Account: account, Mailbox: first, Owner: owner}})
	}()
	select {
	case <-reconcileEntered:
	case <-time.After(time.Second):
		t.Fatal("reconciliation did not reach its pre-unlock barrier")
	}
	refreshDone := make(chan error, 1)
	go func() {
		refreshDone <- runtime.refreshOwnerViewsAfterEpochReset(context.Background(), owner, logical, second.Provider)
	}()
	select {
	case <-refreshBlockedOnRuntime:
	case <-time.After(time.Second):
		t.Fatal("epoch refresh did not reach its runtime-lock barrier")
	}
	close(releaseReconcile)

	for name, done := range map[string]<-chan error{"refresh": refreshDone, "reconcile": reconcileDone} {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("%s = %v", name, err)
			}
		case <-time.After(time.Second):
			t.Fatalf("%s deadlocked across epoch/runtime mutexes", name)
		}
	}
	if runtime.worker((Worker{Account: account, Mailbox: second, Owner: owner}).Key()) == nil {
		t.Fatal("reconciliation did not install durable successor epoch")
	}
}

func TestRuntimeReconcileFailsClosedAfterRetiredJoinStateChange(t *testing.T) {
	fatalErr := errors.New("deterministic runtime fatal during retired join")
	for _, test := range []struct {
		name     string
		setState func(*Runtime)
		want     error
	}{
		{
			name: "fatal",
			setState: func(runtime *Runtime) {
				runtime.fatal = fatalErr
			},
			want: fatalErr,
		},
		{
			name: "canceled run",
			setState: func(runtime *Runtime) {
				runtime.running = true
				runtime.runCtx, runtime.runCancel = context.WithCancel(context.Background())
				runtime.runCancel()
			},
			want: ErrRuntimeStopping,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			account := testAccount(t, "10000000-0000-0000-0000-000000000090")
			logical := testLogical(t, 90)
			first := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
			second := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 2}}
			store := &memoryProjection{state: persistedState{Mailbox: second.Provider, Logical: logical, Cursor: "epoch-two", Revision: 1, ObservedUIDValidity: 23, BaselineComplete: true}}
			session := newOwnershipSession()
			owner := testSessionOwner(t, logical, session)
			t.Cleanup(func() { _ = owner.Close() })
			joinEntered := make(chan struct{})
			releaseJoin := make(chan struct{})
			runtime, err := newRuntimeWithHooks(store, []Worker{{Account: account, Mailbox: first, Owner: owner}}, nil, Options{}, runtimeHooks{
				beforeRetiredWorkersWait: func() {
					close(joinEntered)
					<-releaseJoin
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			managed := runtime.worker((Worker{Account: account, Mailbox: first, Owner: owner}).Key())
			if managed == nil {
				t.Fatal("initial worker missing")
			}
			_, workerDone, started := managed.beginRun(context.Background())
			if !started {
				t.Fatal("initial worker did not enter deterministic join state")
			}
			reconcileDone := make(chan error, 1)
			go func() {
				reconcileDone <- runtime.ReconcileWorkers(context.Background(), []Worker{{Account: account, Mailbox: second, Owner: owner}})
			}()
			select {
			case <-joinEntered:
			case <-time.After(time.Second):
				t.Fatal("reconciliation did not reach retired join barrier")
			}
			runtime.mu.Lock()
			test.setState(runtime)
			runtime.mu.Unlock()
			managed.finishRun(workerDone)
			close(releaseJoin)
			select {
			case err := <-reconcileDone:
				if !errors.Is(err, test.want) {
					t.Fatalf("ReconcileWorkers() = %v; want %v", err, test.want)
				}
			case <-time.After(time.Second):
				t.Fatal("reconciliation did not finish after retired join")
			}
			if runtime.worker((Worker{Account: account, Mailbox: second, Owner: owner}).Key()) != nil {
				t.Fatal("replacement worker installed after fatal/canceled run state")
			}
			if got := session.closeCalls(); got != 1 {
				t.Fatalf("retired owner Close() calls = %d; want one after failed replacement", got)
			}
		})
	}
}

func TestRuntimeDoesNotSpinUnchangedProviderInvalidFailure(t *testing.T) {
	account := testAccount(t, "10000000-0000-0000-0000-000000000089")
	logical := testLogical(t, 89)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	session := &unchangedInvalidSyncSession{started: make(chan struct{}, 1)}
	owner := testSessionOwner(t, logical, session)
	t.Cleanup(func() { _ = owner.Close() })
	runtime, err := newRuntime(&memoryProjection{state: persistedState{Mailbox: mailbox.Provider, Logical: logical}}, []Worker{{Account: account, Mailbox: mailbox, Owner: owner}}, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- runtime.Run(ctx) }()
	select {
	case <-session.started:
	case <-time.After(time.Second):
		t.Fatal("invalid provider synchronize did not start")
	}
	select {
	case err := <-runDone:
		if !errors.Is(err, provider.ErrInvalid) {
			t.Fatalf("Run() = %v; want unchanged provider.ErrInvalid", err)
		}
	case <-time.After(time.Second):
		t.Fatal("unchanged provider.ErrInvalid was spun instead of becoming fatal")
	}
	if calls := session.callCount(); calls != 1 {
		t.Fatalf("unchanged provider.ErrInvalid synchronize calls = %d; want exactly one", calls)
	}
}

func TestRuntimeRunReplacesCanceledActiveWaitWithSuccessorSync(t *testing.T) {
	account := testAccount(t, "10000000-0000-0000-0000-000000000091")
	logical := testLogical(t, 91)
	first := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	second := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 2}}
	store := &memoryProjection{state: persistedState{
		Mailbox: first.Provider, Logical: logical, Cursor: "epoch-one", Revision: 1,
		ObservedUIDValidity: 17, BaselineComplete: true, KnownRawIDs: []string{"initial"},
	}}
	session := &activeWaitReplacementSession{
		waitStarted:     make(chan struct{}, 1),
		successorSynced: make(chan provider.SyncRequest, 1),
	}
	owner := testSessionOwner(t, logical, session)
	t.Cleanup(func() { _ = owner.Close() })
	runtime, err := newRuntime(store, []Worker{{Account: account, Mailbox: first, Owner: owner}}, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- runtime.Run(ctx) }()
	select {
	case <-session.waitStarted:
	case <-time.After(time.Second):
		t.Fatal("initial provider wait did not start")
	}
	store.replaceCheckpoint(mail.MailboxCheckpoint{
		Provider:            second.Provider,
		LogicalMailbox:      logical,
		Cursor:              "epoch-two",
		Revision:            7,
		ObservedUIDValidity: 23,
		BaselineComplete:    true,
	})
	reconcileDone := make(chan error, 1)
	go func() {
		reconcileDone <- runtime.ReconcileWorkers(context.Background(), []Worker{{Account: account, Mailbox: second, Owner: owner}})
	}()
	select {
	case err := <-reconcileDone:
		if err != nil {
			t.Fatalf("epoch replacement reconciliation = %v", err)
		}
	case err := <-runDone:
		t.Fatalf("Runtime.Run() ended during active-wait replacement: %v", err)
	case <-time.After(time.Second):
		t.Fatal("epoch replacement reconciliation did not complete")
	}
	select {
	case request := <-session.successorSynced:
		if request.Mailbox != second || request.Cursor != "epoch-two" {
			t.Fatalf("successor sync request = %#v; want exact epoch-two durable cursor", request)
		}
	case err := <-runDone:
		t.Fatalf("Runtime.Run() ended before successor sync: %v", err)
	case <-time.After(time.Second):
		t.Fatal("successor epoch sync did not run")
	}
	requests := session.requestsSnapshot()
	if len(requests) != 2 || requests[0].Mailbox != first || requests[1].Mailbox != second {
		t.Fatalf("provider sync requests = %#v; want exactly initial and successor", requests)
	}
	runtime.mu.Lock()
	fatal := runtime.fatal
	runtime.mu.Unlock()
	if fatal != nil {
		t.Fatalf("runtime fatal after active-wait replacement: %v", fatal)
	}
	cancel()
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("Runtime.Run() shutdown = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Runtime.Run() did not shut down after active-wait replacement")
	}
}

type epochResetWaitSession struct {
	scriptedSession
}

type activeWaitReplacementSession struct {
	mu              sync.Mutex
	requests        []provider.SyncRequest
	waitStarted     chan struct{}
	successorSynced chan provider.SyncRequest
}

func (session *activeWaitReplacementSession) Synchronize(ctx context.Context, request provider.SyncRequest) (provider.SyncPage, error) {
	session.mu.Lock()
	session.requests = append(session.requests, request)
	session.mu.Unlock()
	select {
	case <-ctx.Done():
		return provider.SyncPage{}, ctx.Err()
	default:
	}
	if request.Mailbox.Provider.Epoch == 2 {
		session.successorSynced <- request
	}
	return provider.SyncPage{Mailbox: request.Mailbox, ObservedUIDValidity: 23, NextCursor: provider.ProviderCursor("successor-after"), Changes: []provider.ProviderMessageChange{upsert(request.Mailbox, "successor", "1901", "2901", "successor")}}, nil
}

func (session *activeWaitReplacementSession) WaitForChange(ctx context.Context, request provider.ChangeRequest) (provider.ChangeSignal, error) {
	select {
	case session.waitStarted <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return provider.ChangeSignal{}, ctx.Err()
}

func (*activeWaitReplacementSession) DiscoverMailboxes(context.Context) (provider.MailboxCatalog, error) {
	return provider.MailboxCatalog{}, errors.New("not used")
}
func (*activeWaitReplacementSession) FetchPart(context.Context, provider.PartRequest) (provider.FetchedPart, error) {
	return nil, errors.New("not used")
}
func (*activeWaitReplacementSession) Apply(context.Context, provider.Operation) (provider.OperationOutcome, error) {
	return provider.OperationOutcome{}, errors.New("not used")
}
func (*activeWaitReplacementSession) Capabilities() provider.ProviderCapabilities {
	return (&scriptedSession{}).Capabilities()
}
func (*activeWaitReplacementSession) Close() error { return nil }

func (session *activeWaitReplacementSession) requestsSnapshot() []provider.SyncRequest {
	session.mu.Lock()
	defer session.mu.Unlock()
	return append([]provider.SyncRequest(nil), session.requests...)
}

type sixMailboxEpochSession struct {
	mu    sync.Mutex
	pages map[string][]provider.SyncPage
}

func (session *sixMailboxEpochSession) Synchronize(_ context.Context, request provider.SyncRequest) (provider.SyncPage, error) {
	session.mu.Lock()
	defer session.mu.Unlock()
	pages := session.pages[request.Mailbox.Provider.ID]
	if len(pages) == 0 {
		return provider.SyncPage{}, errors.New("unexpected synchronize")
	}
	page := pages[0]
	session.pages[request.Mailbox.Provider.ID] = pages[1:]
	return page, nil
}

func (*sixMailboxEpochSession) DiscoverMailboxes(context.Context) (provider.MailboxCatalog, error) {
	return provider.MailboxCatalog{}, errors.New("not used")
}
func (*sixMailboxEpochSession) FetchPart(context.Context, provider.PartRequest) (provider.FetchedPart, error) {
	return nil, errors.New("not used")
}
func (*sixMailboxEpochSession) Apply(context.Context, provider.Operation) (provider.OperationOutcome, error) {
	return provider.OperationOutcome{}, errors.New("not used")
}
func (*sixMailboxEpochSession) WaitForChange(_ context.Context, request provider.ChangeRequest) (provider.ChangeSignal, error) {
	return provider.ChangeSignal{Mailbox: request.Mailbox, Kind: provider.SignalProviderChange}, nil
}
func (*sixMailboxEpochSession) Capabilities() provider.ProviderCapabilities {
	return provider.ProviderCapabilities{Provider: provider.ProviderGmail, Authentication: provider.AuthenticationOAuthBearer, IMAPTransport: provider.TransportImplicitTLS, SMTPTransport: provider.TransportImplicitTLS, ChangeMode: provider.ChangeIdle, MoveMode: provider.MoveNative, DeleteMode: provider.DeleteGmailTrash, LabelMode: provider.LabelGmailLabels, AppendMode: provider.AppendWithUID, SentPolicy: provider.SentProviderManaged}
}
func (*sixMailboxEpochSession) Close() error { return nil }

// runtimeSixMailboxEpochSession returns a provider change after each coherent
// initial page. The runtime's baseline gate prevents this wait from starving
// sibling initial imports; each change then drives an epoch reset and successor
// baseline through Runtime.Run.
type runtimeSixMailboxEpochSession struct {
	mu          sync.Mutex
	pages       map[string][]provider.SyncPage
	requests    []provider.SyncRequest
	waitStarted chan provider.MailboxRef
}

func (session *runtimeSixMailboxEpochSession) Synchronize(ctx context.Context, request provider.SyncRequest) (provider.SyncPage, error) {
	session.mu.Lock()
	session.requests = append(session.requests, request)
	mailboxID := request.Mailbox.Provider.ID
	session.mu.Unlock()
	var page provider.SyncPage
	switch {
	case request.Mailbox.Provider.Epoch == 1 && request.Cursor == "":
		page = provider.SyncPage{Mailbox: request.Mailbox, ObservedUIDValidity: 17, NextCursor: provider.ProviderCursor("epoch-one-next-" + mailboxID), Changes: []provider.ProviderMessageChange{upsert(request.Mailbox, "initial-"+mailboxID, "1801", "2801", mailboxID)}}
	case request.Mailbox.Provider.Epoch == 1 && string(request.Cursor) == "epoch-one-next-"+mailboxID:
		page = provider.SyncPage{Mailbox: request.Mailbox, ObservedUIDValidity: 23, EpochReset: true}
	case request.Mailbox.Provider.Epoch == 2 && request.Cursor == "":
		page = provider.SyncPage{Mailbox: request.Mailbox, ObservedUIDValidity: 23, NextCursor: provider.ProviderCursor("epoch-two-" + mailboxID), Changes: []provider.ProviderMessageChange{upsert(request.Mailbox, "successor-"+mailboxID, "1901", "2901", mailboxID)}}
	case request.Mailbox.Provider.Epoch == 2 && string(request.Cursor) == "epoch-two-"+mailboxID:
		page = provider.SyncPage{Mailbox: request.Mailbox, ObservedUIDValidity: 23, NextCursor: request.Cursor, Changes: []provider.ProviderMessageChange{upsert(request.Mailbox, "successor-"+mailboxID, "1901", "2901", mailboxID)}}
	default:
		return provider.SyncPage{}, errors.New("unexpected runtime epoch synchronize")
	}
	select {
	case <-ctx.Done():
		return provider.SyncPage{}, ctx.Err()
	default:
		return page, nil
	}
}

func (*runtimeSixMailboxEpochSession) DiscoverMailboxes(context.Context) (provider.MailboxCatalog, error) {
	return provider.MailboxCatalog{}, errors.New("not used")
}
func (*runtimeSixMailboxEpochSession) FetchPart(context.Context, provider.PartRequest) (provider.FetchedPart, error) {
	return nil, errors.New("not used")
}
func (*runtimeSixMailboxEpochSession) Apply(context.Context, provider.Operation) (provider.OperationOutcome, error) {
	return provider.OperationOutcome{}, errors.New("not used")
}
func (session *runtimeSixMailboxEpochSession) WaitForChange(_ context.Context, request provider.ChangeRequest) (provider.ChangeSignal, error) {
	select {
	case session.waitStarted <- request.Mailbox:
	default:
	}
	return provider.ChangeSignal{Mailbox: request.Mailbox, Kind: provider.SignalProviderChange}, nil
}
func (*runtimeSixMailboxEpochSession) Capabilities() provider.ProviderCapabilities {
	return (&scriptedSession{}).Capabilities()
}
func (*runtimeSixMailboxEpochSession) Close() error { return nil }

func (session *runtimeSixMailboxEpochSession) requestsSnapshot() []provider.SyncRequest {
	session.mu.Lock()
	defer session.mu.Unlock()
	return append([]provider.SyncRequest(nil), session.requests...)
}

func drainRuntimeWaits(waitStarted chan provider.MailboxRef) []provider.MailboxRef {
	waits := make([]provider.MailboxRef, 0, len(waitStarted))
	for {
		select {
		case view := <-waitStarted:
			waits = append(waits, view)
		default:
			return waits
		}
	}
}

func TestRuntimeRunConcurrentSixMailboxEpochResetsConvergesAfterOwnerWaitReplacement(t *testing.T) {
	account := testAccount(t, "10000000-0000-0000-0000-000000000086")
	logical := testLogical(t, 86)
	mailboxIDs := []string{"INBOX", "Sent", "Drafts", "Trash", "Archive", "All"}
	states := make(map[string]mail.MailboxCheckpoint, len(mailboxIDs))
	pages := make(map[string][]provider.SyncPage, len(mailboxIDs))
	workers := make([]Worker, 0, len(mailboxIDs))
	session := &runtimeSixMailboxEpochSession{pages: pages, waitStarted: make(chan provider.MailboxRef, 32)}
	owner := testSessionOwner(t, logical, session)
	t.Cleanup(func() { _ = owner.Close() })
	for _, mailboxID := range mailboxIDs {
		first := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: mailboxID, Epoch: 1}}
		second := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: mailboxID, Epoch: 2}}
		states[mailboxID] = mail.MailboxCheckpoint{LogicalMailbox: logical, Provider: first.Provider, ObservedUIDValidity: 17}
		pages[mailboxID] = []provider.SyncPage{
			{Mailbox: first, ObservedUIDValidity: 17, NextCursor: provider.ProviderCursor("epoch-one-next-" + mailboxID), Changes: []provider.ProviderMessageChange{upsert(first, "initial-"+mailboxID, "1801", "2801", mailboxID)}},
			{Mailbox: first, ObservedUIDValidity: 23, EpochReset: true},
			{Mailbox: second, ObservedUIDValidity: 23, NextCursor: provider.ProviderCursor("epoch-two-" + mailboxID), Changes: []provider.ProviderMessageChange{upsert(second, "successor-"+mailboxID, "1901", "2901", mailboxID)}},
		}
		workers = append(workers, Worker{Account: account, Mailbox: first, Owner: owner})
	}
	store := &epochMultiCheckpointStore{multiCheckpointStore: &multiCheckpointStore{states: states}}
	runtime, err := newRuntime(store, workers, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- runtime.Run(ctx) }()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		complete := true
		store.mu.Lock()
		for _, mailboxID := range mailboxIDs {
			state := store.states[mailboxID]
			if state.Provider.Epoch != 2 || !state.BaselineComplete || state.Cursor != "epoch-two-"+mailboxID {
				complete = false
				break
			}
		}
		store.mu.Unlock()
		if complete {
			break
		}
		select {
		case err := <-runDone:
			t.Fatalf("Runtime.Run() ended during epoch successor: %v", err)
		case <-deadline.C:
			store.mu.Lock()
			stateSnapshot := make(map[string]mail.MailboxCheckpoint, len(store.states))
			for mailboxID, state := range store.states {
				stateSnapshot[mailboxID] = state
			}
			store.mu.Unlock()
			t.Fatalf("Runtime.Run() did not converge all successor baselines: states=%#v requests=%#v waits=%#v", stateSnapshot, session.requestsSnapshot(), drainRuntimeWaits(session.waitStarted))
		case <-time.After(5 * time.Millisecond):
		}
	}
	requests := session.requestsSnapshot()
	for _, mailboxID := range mailboxIDs {
		foundSuccessor := false
		for _, request := range requests {
			if request.Mailbox.Provider.ID == mailboxID && request.Mailbox.Provider.Epoch == 2 && request.Cursor == "" {
				foundSuccessor = true
				break
			}
		}
		if !foundSuccessor {
			t.Fatalf("successor request %s = %#v; want epoch two with empty reset cursor", mailboxID, requests)
		}
	}
	runtime.mu.Lock()
	fatal := runtime.fatal
	runtime.mu.Unlock()
	if fatal != nil {
		t.Fatalf("runtime fatal after concurrent owner refresh: %v", fatal)
	}
	cancel()
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("Runtime.Run() shutdown = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Runtime.Run() did not shut down")
	}
}

type epochMultiCheckpointStore struct {
	*multiCheckpointStore
}

func (store *epochMultiCheckpointStore) Reset(_ context.Context, _ identity.AccountID, state mail.MailboxCheckpoint, uidValidity uint32) (mail.MailboxCheckpoint, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	current, ok := store.states[state.Provider.ID]
	if !ok || current.Revision != state.Revision || current.Cursor != state.Cursor || current.Provider != state.Provider {
		return mail.MailboxCheckpoint{}, errors.New("epoch reset did not use durable state")
	}
	current.Provider.Epoch++
	current.Cursor = ""
	current.Revision = 0
	current.ObservedUIDValidity = uidValidity
	current.BaselineComplete = false
	store.states[state.Provider.ID] = current
	return current, nil
}

func (*epochResetWaitSession) WaitForChange(_ context.Context, request provider.ChangeRequest) (provider.ChangeSignal, error) {
	return provider.ChangeSignal{Mailbox: request.Mailbox, Kind: provider.SignalProviderChange}, nil
}

// This catches two supervisor regressions at once: a transient provider
// failure must not spin a worker, and a bounded IDLE wait that falls back to a
// poll signal must schedule exactly one subsequent durable sync page. The test
// replaces time so it proves ordering without sleeping.
func TestRuntimeSupervisesBoundedJobsWithIDLEPollFallbackAndBackoff(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000003")
	logical := testLogical(t, 3)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	store := &memoryProjection{state: persistedState{
		Mailbox: mailbox.Provider, Cursor: "caught-up", Revision: 1, BaselineComplete: true,
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	session := &supervisedSession{scriptedSession: scriptedSession{}, syncSteps: []syncStep{
		{err: provider.NewError(provider.TagUnavailable, provider.RetrySafe, 4*time.Second, nil)},
		{page: provider.SyncPage{Mailbox: mailbox, ObservedUIDValidity: 17, NextCursor: "after-retry", Changes: []provider.ProviderMessageChange{upsert(mailbox, "1", "1201", "2201", "retry")}}},
		{page: provider.SyncPage{Mailbox: mailbox, ObservedUIDValidity: 17, NextCursor: "after-poll", Changes: []provider.ProviderMessageChange{upsert(mailbox, "2", "1202", "2202", "poll")}}},
	}, waitSteps: []waitStep{{signal: provider.ChangeSignal{Mailbox: mailbox, Kind: provider.SignalPollDue}}}}
	session.onSynchronize = func(calls int) {
		if calls == 3 {
			cancel()
		}
	}
	var slept []time.Duration
	now := time.Date(2026, 8, 12, 11, 0, 0, 0, time.UTC)
	runtime, err := newRuntimeWithHooks(store, []Worker{{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, session)}}, nil, Options{}, runtimeHooks{
		sleep: func(_ context.Context, delay time.Duration) error {
			slept = append(slept, delay)
			now = now.Add(delay)
			return nil
		},
		jitter: func(_, _ time.Duration) time.Duration { return 750 * time.Millisecond },
		now:    func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if worker := runtime.worker(firstWorkerKey(t, runtime)); worker == nil || cap(worker.triggers) != 1 {
		t.Fatalf("worker trigger queue = %#v, want exactly one bounded slot", worker)
	}
	if err := runtime.Run(ctx); err != nil {
		t.Fatalf("Run() = %v", err)
	}
	if got := session.requests(); len(got) != 3 {
		t.Fatalf("synchronized %d pages, want retry plus one poll-triggered page", len(got))
	}
	if got := session.waitRequests(); len(got) != 1 || got[0].MaximumWait != defaultPollDeadline || got[0].Cursor != "after-retry" {
		t.Fatalf("WaitForChange() requests = %#v, want one bounded IDLE/poll wait from after-retry", got)
	}
	if len(slept) != 1 || runtime.lastBackoff() != 4*time.Second {
		t.Fatalf("backoff sleeps = %#v / last=%s, want bounded RetryAfter 4s", slept, runtime.lastBackoff())
	}
}

// A shared provider session must not let a caught-up view monopolize IDLE
// while a sibling view is still retrying its first baseline page.  The retry
// needs an unambiguous command boundary; otherwise the provider session's
// serialized wait lane can postpone the incomplete view indefinitely.
func TestRuntimeDoesNotAdmitSteadyStateWaitWhileSiblingBaselineRetries(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000081")
	logical := testLogical(t, 81)
	first := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	second := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "SENT", Epoch: 1}}
	store := newMultiCheckpointStore(first, second)
	session := newBaselineFairnessSession()
	owner := testSessionOwner(t, logical, session)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	retrySleeping := make(chan struct{})
	allowRetry := make(chan struct{})
	var sleepOnce sync.Once
	runtime, err := newRuntimeWithHooks(store, []Worker{
		{Account: account, Mailbox: first, Owner: owner},
		{Account: account, Mailbox: second, Owner: owner},
	}, nil, Options{}, runtimeHooks{
		sleep: func(ctx context.Context, _ time.Duration) error {
			sleepOnce.Do(func() { close(retrySleeping) })
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-allowRetry:
				return nil
			}
		},
		jitter: func(_, _ time.Duration) time.Duration { return time.Millisecond },
	})
	if err != nil {
		t.Fatal(err)
	}
	runDone := make(chan error, 1)
	go func() { runDone <- runtime.Run(ctx) }()

	select {
	case <-retrySleeping:
	case <-time.After(time.Second):
		t.Fatal("initial provider failure did not enter the bounded retry lane")
	}
	select {
	case <-session.baselineSucceeded:
	case <-time.After(time.Second):
		t.Fatal("sibling baseline did not complete while retry was held")
	}
	select {
	case <-session.waitStarted:
		t.Fatal("steady-state wait was admitted before sibling baseline retry")
	case <-time.After(50 * time.Millisecond):
	}

	close(allowRetry)
	select {
	case <-session.waitStarted:
	case <-time.After(time.Second):
		t.Fatal("provider wait did not start after all baselines completed")
	}
	cancel()
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("Runtime.Run() = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Runtime.Run() did not stop after cancellation")
	}
}

// A mutation from another supervisor preempts an owner's provider wait. That
// cancellation belongs only to the owner command boundary; the worker must
// re-register its wait instead of returning to runWorker with an empty trigger
// queue and silently dying.
func TestRuntimeReregistersWaitAfterOwnerCommandPreemption(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000082")
	logical := testLogical(t, 82)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	session := newOwnerPreemptionSession()
	owner := testSessionOwner(t, logical, session)
	if err := owner.ConfigureProviderViews([]provider.MailboxRef{mailbox}); err != nil {
		t.Fatal(err)
	}
	store := &memoryProjection{state: persistedState{Mailbox: mailbox.Provider, Cursor: "caught-up", Revision: 1, BaselineComplete: true}}
	runtime, err := newRuntime(store, []Worker{{Account: account, Mailbox: mailbox, Owner: owner}}, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	managed := runtime.worker((Worker{Account: account, Mailbox: mailbox, Owner: owner}).Key())
	if managed == nil {
		t.Fatal("runtime did not retain worker")
	}
	if check, err := runtime.awaitSiblingBaselines(context.Background(), managed); err != nil || check {
		t.Fatalf("baseline readiness = %t, %v", check, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type waitResult struct {
		signal  provider.ChangeSignal
		handoff *sessionowner.SyncHandoff
		err     error
	}
	result := make(chan waitResult, 1)
	go func() {
		signal, handoff, err := runtime.waitForChange(ctx, managed, mail.MailboxCheckpoint{Provider: mailbox.Provider, Cursor: "caught-up", Revision: 1, ObservedUIDValidity: 1, BaselineComplete: true})
		result <- waitResult{signal: signal, handoff: handoff, err: err}
	}()

	var first provider.ChangeRequest
	select {
	case first = <-session.waits:
	case got := <-result:
		t.Fatalf("wait returned before provider call: %#v", got)
	case <-time.After(time.Second):
		t.Fatal("provider wait was not registered")
	}
	if first.Mailbox != mailbox {
		t.Fatalf("initial wait mailbox = %#v, want %#v", first.Mailbox, mailbox)
	}
	commandDone := make(chan error, 1)
	go func() {
		commandDone <- owner.WithMutation(ctx, func(provider.ProviderSession) error { return nil })
	}()
	if err := <-commandDone; err != nil {
		t.Fatalf("preempting owner command = %v", err)
	}

	second := session.nextWait(t)
	if second.Mailbox != mailbox {
		t.Fatalf("re-registered wait mailbox = %#v, want %#v", second.Mailbox, mailbox)
	}
	session.completeWait()
	select {
	case got := <-result:
		if got.err != nil || got.signal.Kind != provider.SignalProviderChange {
			t.Fatalf("re-registered wait result = %#v, want provider change", got)
		}
		owner.AbandonSync(got.handoff)
	case <-time.After(time.Second):
		t.Fatal("re-registered wait did not complete")
	}
	cancel()
	_ = owner.Close()
}

func TestManagedWorkerRetirementAbandonsCompletedWaitHandoff(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000083")
	logical := testLogical(t, 83)
	views := []provider.MailboxRef{
		{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}},
		{Logical: logical, Provider: mail.ProviderMailbox{ID: "Sent", Epoch: 1}},
	}
	providerSession := &supervisedSession{waitSteps: []waitStep{
		{signal: provider.ChangeSignal{Mailbox: views[0], Kind: provider.SignalProviderChange}},
		{signal: provider.ChangeSignal{Mailbox: views[1], Kind: provider.SignalProviderChange}},
	}}
	owner := testSessionOwner(t, logical, providerSession)
	defer owner.Close()
	if err := owner.ConfigureProviderViews(views); err != nil {
		t.Fatal(err)
	}
	type waitResult struct {
		signal  provider.ChangeSignal
		handoff *sessionowner.SyncHandoff
		err     error
	}
	firstDone := make(chan waitResult, 1)
	go func() {
		signal, handoff, err := owner.WaitForChange(context.Background(), provider.ChangeRequest{Mailbox: views[0], Cursor: "caught-up", MaximumWait: time.Minute})
		firstDone <- waitResult{signal: signal, handoff: handoff, err: err}
	}()
	first := <-firstDone
	if first.err != nil || first.handoff == nil || first.signal.Mailbox != views[0] {
		t.Fatalf("first completed wait = %#v", first)
	}

	secondCtx, cancelSecond := context.WithCancel(context.Background())
	defer cancelSecond()
	secondDone := make(chan waitResult, 1)
	secondStarted := make(chan struct{})
	go func() {
		close(secondStarted)
		signal, handoff, err := owner.WaitForChange(secondCtx, provider.ChangeRequest{Mailbox: views[1], Cursor: "caught-up", MaximumWait: time.Minute})
		secondDone <- waitResult{signal: signal, handoff: handoff, err: err}
	}()
	<-secondStarted
	select {
	case second := <-secondDone:
		t.Fatalf("sibling wait bypassed completed handoff before retirement: %#v", second)
	case <-time.After(20 * time.Millisecond):
	}
	managed := newManagedWorker(Worker{Account: account, Mailbox: views[0], Owner: owner})
	if !managed.installSyncHandoff(first.handoff) {
		t.Fatal("managed worker did not retain its exact completed wait handoff")
	}
	managed.retire()
	select {
	case second := <-secondDone:
		if second.err != nil || second.handoff == nil || second.signal.Mailbox != views[1] {
			t.Fatalf("sibling wait after worker retirement = %#v", second)
		}
		owner.AbandonSync(second.handoff)
	case <-time.After(time.Second):
		t.Fatal("retired worker stranded its completed wait handoff")
	}
}

func TestRuntimeQuiesceRejectionAbandonsTransferredWaitHandoff(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000084")
	logical := testLogical(t, 84)
	views := []provider.MailboxRef{
		{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}},
		{Logical: logical, Provider: mail.ProviderMailbox{ID: "Sent", Epoch: 1}},
	}
	providerSession := &supervisedSession{waitSteps: []waitStep{
		{signal: provider.ChangeSignal{Mailbox: views[0], Kind: provider.SignalProviderChange}},
		{signal: provider.ChangeSignal{Mailbox: views[1], Kind: provider.SignalProviderChange}},
	}}
	owner := testSessionOwner(t, logical, providerSession)
	defer owner.Close()
	if err := owner.ConfigureProviderViews(views); err != nil {
		t.Fatal(err)
	}
	workers := []Worker{
		{Account: account, Mailbox: views[0], Owner: owner},
		{Account: account, Mailbox: views[1], Owner: owner},
	}
	runtime, err := newRuntime(&memoryProjection{}, workers, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	_, handoff, err := owner.WaitForChange(context.Background(), provider.ChangeRequest{Mailbox: views[0], Cursor: "caught-up", MaximumWait: time.Minute})
	if err != nil || handoff == nil {
		t.Fatalf("completed wait = handoff %v, %v", handoff, err)
	}

	secondDone := make(chan error, 1)
	go func() {
		_, siblingHandoff, err := owner.WaitForChange(context.Background(), provider.ChangeRequest{Mailbox: views[1], Cursor: "caught-up", MaximumWait: time.Minute})
		owner.AbandonSync(siblingHandoff)
		secondDone <- err
	}()
	release, err := runtime.maintenance.Quiesce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	_, err = runtime.syncOne(context.Background(), workers[0].Key(), false, handoff, false)
	if !errors.Is(err, ErrRuntimeQuiesced) {
		t.Fatalf("sync during quiesce = %v, want ErrRuntimeQuiesced", err)
	}
	release()
	select {
	case err := <-secondDone:
		if err != nil {
			t.Fatalf("sibling wait after resume = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("quiesce rejection stranded transferred wait handoff after resume")
	}
}

// Recovery is a supervisor boundary, not something an eventual Apply caller
// happens to trigger. The first provider page must not begin until the durable
// mutation/draft/Sent recovery pass has completed.
func TestRuntimeRecoversDurableHeadsBeforeStartingWorkers(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000018")
	logical := testLogical(t, 23)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	store := &memoryProjection{state: persistedState{Mailbox: mailbox.Provider, Logical: logical}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	recovery := &recordingRecovery{}
	session := &supervisedSession{scriptedSession: scriptedSession{}, syncSteps: []syncStep{{page: provider.SyncPage{Mailbox: mailbox, ObservedUIDValidity: 17, NextCursor: "after", Changes: []provider.ProviderMessageChange{upsert(mailbox, "1", "2301", "3301", "recovered")}}}}}
	session.onSynchronize = func(int) {
		if !recovery.completed() {
			t.Error("Synchronize started before recovery completed")
		}
		cancel()
	}
	runtime, err := newRuntimeWithHooks(store, []Worker{{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, session)}}, nil, Options{}, runtimeHooks{recovery: recovery})
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.Run(ctx); err != nil {
		t.Fatalf("Run() = %v", err)
	}
	if recovery.calls != 1 {
		t.Fatalf("recovery calls = %d, want one supervisor pass", recovery.calls)
	}
}

// A durable recovery barrier is not a failed process start, and it does not
// hold the whole Node. The runtime keeps the process lock and the
// provider-session owners so an exact authenticated mutation can clear a
// pre-Mark or pending signed child, while workers sync and normal client reads
// are admitted. Only the unresolved head's mailbox queue waits, and recovery
// keeps retrying on a wake or its timer.
func TestRuntimeRecoveryBarrierStartsWorkersAndRetainsMutationAdmissionUntilExactWake(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000047")
	logical := testLogical(t, 47)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	store := &memoryProjection{state: persistedState{Mailbox: mailbox.Provider, Logical: logical}}
	recovery := newWakeableRecovery()
	workerStarted := make(chan struct{})
	releaseWorker := make(chan struct{})
	session := &supervisedSession{scriptedSession: scriptedSession{}, syncSteps: []syncStep{{
		page: provider.SyncPage{Mailbox: mailbox, ObservedUIDValidity: 47, NextCursor: "after-recovery", Changes: []provider.ProviderMessageChange{upsert(mailbox, "1", "4701", "5701", "after recovery")}},
	}}}
	// The released worker idles until shutdown instead of racing cancel()
	// into an unscripted wait.
	session.idleWhenScriptEnds = true
	session.onSynchronize = func(int) {
		close(workerStarted)
		<-releaseWorker
	}
	runtime, err := newRuntimeWithHooks(store, []Worker{{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, session)}}, nil, Options{}, runtimeHooks{recovery: recovery})
	if err != nil {
		t.Fatal(err)
	}
	lock := &recordingProcessLock{}
	runtime.processLock = lock
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- runtime.Run(ctx) }()

	select {
	case <-recovery.blocked:
	case <-time.After(time.Second):
		t.Fatal("runtime did not enter the durable recovery barrier")
	}
	if !lock.isHeld() {
		t.Fatal("runtime released its process lock while durable recovery was blocked")
	}
	// The recovery fixture signals entry from inside Recover, before Run has
	// returned the blocked error and published the mutation admission state.
	// Wait for that publication rather than depending on scheduler timing.
	waitForRuntimeMutationReady(t, runtime)
	if err := runtime.ClientAPIReady(context.Background()); err != nil {
		t.Fatalf("ClientAPIReady() while durable recovery is blocked = %v; want cached reads admitted", err)
	}
	select {
	case <-workerStarted:
	case <-time.After(time.Second):
		t.Fatal("provider worker did not start while durable recovery was blocked")
	}
	if health := runtime.Health(); !health.Running || !health.RecoveryBlocked {
		t.Fatalf("Health() while blocked = %+v; want running with recovery blocked", health)
	}

	recovery.Allow()
	runtime.WakeRecovery()
	runtime.WakeRecovery()
	recovery.WaitForCallCount(t, 2)
	waitForRuntimeRecoveryClear(t, runtime)
	if err := runtime.ClientAPIReady(context.Background()); err != nil {
		t.Fatalf("ClientAPIReady() after recovery = %v, want cached reads admitted before worker baseline", err)
	}
	if err := runtime.MutationReady(context.Background()); err != nil {
		t.Fatalf("MutationReady() after recovery = %v, want normal mutation admission retained", err)
	}
	if err := runtime.Ready(context.Background()); err == nil {
		t.Fatal("Ready() admitted an incomplete worker baseline")
	}
	if calls := recovery.CallCount(); calls != 2 {
		t.Fatalf("recovery calls after coalesced wake = %d, want one blocked pass plus one retry", calls)
	}

	close(releaseWorker)
	cancel()
	if err := <-runDone; err != nil {
		t.Fatalf("Run() = %v", err)
	}
	if lock.isHeld() {
		t.Fatal("runtime retained its process lock after shutdown")
	}
	if err := runtime.MutationReady(context.Background()); err == nil {
		t.Fatal("MutationReady() remained open after runtime exit")
	}
	if err := runtime.ClientAPIReady(context.Background()); err == nil {
		t.Fatal("ClientAPIReady() remained open after runtime exit")
	}
	runtime.WakeRecovery()
	runtime.WakeRecovery()
	if calls := recovery.CallCount(); calls != 2 {
		t.Fatalf("post-exit wake started another recovery generation: %d calls", calls)
	}
}

func TestRuntimeRecoveryBarrierCancellationReleasesOwnershipAndClosesAdmission(t *testing.T) {
	recovery := newWakeableRecovery()
	runtime, err := newRuntimeWithHooks(&memoryProjection{}, nil, nil, Options{}, runtimeHooks{recovery: recovery})
	if err != nil {
		t.Fatal(err)
	}
	lock := &recordingProcessLock{}
	runtime.processLock = lock
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- runtime.Run(ctx) }()
	select {
	case <-recovery.blocked:
	case <-time.After(time.Second):
		cancel()
		t.Fatal("runtime did not enter the durable recovery barrier")
	}
	cancel()
	if err := <-runDone; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() after barrier cancellation = %v", err)
	}
	if lock.isHeld() {
		t.Fatal("runtime retained its process lock after cancellation during recovery barrier")
	}
	if err := runtime.MutationReady(context.Background()); err == nil {
		t.Fatal("MutationReady() remained open after barrier cancellation")
	}
	if err := runtime.ClientAPIReady(context.Background()); err == nil {
		t.Fatal("ClientAPIReady() remained open after barrier cancellation")
	}
}

func TestRuntimeRecoveryWakeClosesAdmissionAndCoalescesBlockedGeneration(t *testing.T) {
	recovery := newSequencedBlockedRecovery(2)
	// The woken pass is held until the test releases it, so the pass cannot
	// finish and reopen admission before the checks below observe it closed.
	recovery.holdPass, recovery.release = 2, make(chan struct{})
	runtime, err := newRuntimeWithHooks(&memoryProjection{}, nil, nil, Options{}, runtimeHooks{recovery: recovery})
	if err != nil {
		t.Fatal(err)
	}
	runtime.processLock = &recordingProcessLock{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- runtime.Run(ctx) }()
	recovery.WaitForCalls(t, 1)
	waitForRuntimeMutationReady(t, runtime)

	runtime.WakeRecovery()
	if err := runtime.MutationReady(context.Background()); err == nil {
		close(recovery.release)
		t.Fatal("MutationReady() remained open after accepting a recovery wake")
	}
	// A second completed mutation racing with the accepted wake must not queue a
	// second recovery generation. The second pass remains blocked and reopens
	// admission only after it releases the recovery lane.
	runtime.WakeRecovery()
	recovery.WaitForCalls(t, 2)
	if err := runtime.MutationReady(context.Background()); err == nil {
		close(recovery.release)
		t.Fatal("MutationReady() opened while the woken pass owns the recovery lane")
	}
	runtime.WakeRecovery()
	close(recovery.release)
	waitForRuntimeMutationReady(t, runtime)
	if calls := recovery.CallCount(); calls != 2 {
		t.Fatalf("coalesced wake started %d recovery passes, want exactly two", calls)
	}

	runtime.WakeRecovery()
	recovery.WaitForCalls(t, 3)
	waitForRuntimeClientAPIReady(t, runtime)
	cancel()
	if err := <-runDone; err != nil {
		t.Fatalf("Run() = %v", err)
	}
}

// A blocked recovery pass is retried on a timer, not only on a client
// mutation wake: an unobserved reconciling head resolves only after its
// reconciliation window, and an idle Node must still reach readiness then.
func TestRuntimeBlockedRecoveryRetriesWithoutClientWake(t *testing.T) {
	recovery := newSequencedBlockedRecovery(2)
	runtime, err := newRuntimeWithHooks(&memoryProjection{}, nil, nil, Options{}, runtimeHooks{recovery: recovery, recoveryRetry: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	runtime.processLock = &recordingProcessLock{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- runtime.Run(ctx) }()
	recovery.WaitForCalls(t, 3)
	waitForRuntimeClientAPIReady(t, runtime)
	if calls := recovery.CallCount(); calls != 3 {
		t.Fatalf("recovery passes = %d, want two blocked passes and one successful timed retry", calls)
	}
	cancel()
	if err := <-runDone; err != nil {
		t.Fatalf("Run() = %v", err)
	}
}

// fakeRuntimeClock drives the recovery loop's retry timer and in-flight drain
// bound deterministically: a timer fires only when the test advances the
// clock to its deadline, and every started timer is announced.
type fakeRuntimeClock struct {
	mu      sync.Mutex
	elapsed time.Duration
	timers  []*fakeRuntimeTimer
	started chan *fakeRuntimeTimer
}

type fakeRuntimeTimer struct {
	clock    *fakeRuntimeClock
	duration time.Duration
	deadline time.Duration
	c        chan time.Time
	done     bool
}

func newFakeRuntimeClock() *fakeRuntimeClock {
	return &fakeRuntimeClock{started: make(chan *fakeRuntimeTimer, 16)}
}

func (clock *fakeRuntimeClock) NewTimer(duration time.Duration) runtimeTimer {
	clock.mu.Lock()
	timer := &fakeRuntimeTimer{clock: clock, duration: duration, deadline: clock.elapsed + duration, c: make(chan time.Time, 1)}
	clock.timers = append(clock.timers, timer)
	clock.mu.Unlock()
	clock.started <- timer
	return timer
}

// Advance moves the clock and fires every live timer whose deadline it
// reaches.
func (clock *fakeRuntimeClock) Advance(duration time.Duration) {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	clock.elapsed += duration
	for _, timer := range clock.timers {
		if !timer.done && timer.deadline <= clock.elapsed {
			timer.done = true
			timer.c <- time.Time{}
		}
	}
}

// WaitForTimer returns the next started timer, which must have duration want.
func (clock *fakeRuntimeClock) WaitForTimer(t *testing.T, want time.Duration) *fakeRuntimeTimer {
	t.Helper()
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	select {
	case timer := <-clock.started:
		if timer.duration != want {
			t.Fatalf("started timer = %v, want %v", timer.duration, want)
		}
		return timer
	case <-deadline.C:
		t.Fatalf("no %v timer was started", want)
		return nil
	}
}

func (timer *fakeRuntimeTimer) C() <-chan time.Time { return timer.c }

func (timer *fakeRuntimeTimer) Stop() bool {
	timer.clock.mu.Lock()
	defer timer.clock.mu.Unlock()
	live := !timer.done
	timer.done = true
	return live
}

// Closing admission is not enough before a blocked-recovery retry: a mutation
// admitted earlier may be inside its provider call. Both the timed retry and a
// client wake wait for every admitted mutation to return before the next
// recovery pass, and nothing new is admitted meanwhile.
func TestRuntimeBlockedRecoveryWaitsForInFlightMutations(t *testing.T) {
	const retry, drainBound = time.Hour, 2 * time.Hour
	for _, path := range []string{"timer", "wake"} {
		t.Run(path, func(t *testing.T) {
			clock := newFakeRuntimeClock()
			recovery := newSequencedBlockedRecovery(1)
			runtime, err := newRuntimeWithHooks(&memoryProjection{}, nil, nil, Options{}, runtimeHooks{recovery: recovery, recoveryRetry: retry, mutationDrainBound: drainBound, newTimer: clock.NewTimer})
			if err != nil {
				t.Fatal(err)
			}
			runtime.processLock = &recordingProcessLock{}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			runDone := make(chan error, 1)
			go func() { runDone <- runtime.Run(ctx) }()
			recovery.WaitForCalls(t, 1)
			// The retry timer starts only after the blocked pass reopened
			// admission, and nothing fires it until the clock moves.
			clock.WaitForTimer(t, retry)

			inFlight, err := runtime.BeginMutation(context.Background())
			if err != nil {
				t.Fatalf("BeginMutation() while recovery is blocked = %v", err)
			}
			if path == "timer" {
				clock.Advance(retry)
			} else {
				completed, err := runtime.BeginMutation(context.Background())
				if err != nil {
					t.Fatalf("second BeginMutation() = %v", err)
				}
				runtime.WakeRecovery()
				completed()
			}
			// The drain bound starts only when the retry waits for in-flight work.
			clock.WaitForTimer(t, drainBound)
			if calls := recovery.CallCount(); calls != 1 {
				t.Fatalf("recovery passes while a mutation is in flight = %d, want 1", calls)
			}
			if release, err := runtime.BeginMutation(context.Background()); err == nil {
				release()
				t.Fatal("BeginMutation() admitted a mutation while the retry waits for in-flight work")
			}
			inFlight()
			inFlight() // release is idempotent
			recovery.WaitForCalls(t, 2)
			waitForRuntimeClientAPIReady(t, runtime)
			cancel()
			if err := <-runDone; err != nil {
				t.Fatalf("Run() = %v", err)
			}
		})
	}
}

// The wait for in-flight mutations is bounded, and it lasts the whole bound.
// The bound outlasts the longest a claimed mutation can hold its execution
// lease: the claim-time lease spent waiting for the command lane, then the
// provider call lease from the start stamp.
func TestRuntimeBlockedRecoveryInFlightWaitIsBounded(t *testing.T) {
	if longest := mail.OperationClaimLease + mail.MaxProviderCallLease; inFlightMutationDrainBound <= longest {
		t.Fatalf("inFlightMutationDrainBound = %v; want longer than the %v claim lease plus the %v longest provider call lease", inFlightMutationDrainBound, mail.OperationClaimLease, mail.MaxProviderCallLease)
	}
	const retry = time.Hour
	clock := newFakeRuntimeClock()
	recovery := newSequencedBlockedRecovery(1)
	runtime, err := newRuntimeWithHooks(&memoryProjection{}, nil, nil, Options{}, runtimeHooks{recovery: recovery, recoveryRetry: retry, newTimer: clock.NewTimer})
	if err != nil {
		t.Fatal(err)
	}
	runtime.processLock = &recordingProcessLock{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- runtime.Run(ctx) }()
	recovery.WaitForCalls(t, 1)
	clock.WaitForTimer(t, retry)
	stuck, err := runtime.BeginMutation(context.Background())
	if err != nil {
		t.Fatalf("BeginMutation() = %v", err)
	}
	defer stuck()
	clock.Advance(retry)
	clock.WaitForTimer(t, inFlightMutationDrainBound)
	clock.Advance(inFlightMutationDrainBound - time.Nanosecond)
	// Nothing but the bound can end the wait: the stuck mutation never returns.
	time.Sleep(50 * time.Millisecond)
	if calls := recovery.CallCount(); calls != 1 {
		t.Fatalf("recovery passes before the drain bound elapsed = %d, want 1", calls)
	}
	if err := runtime.MutationReady(context.Background()); err == nil {
		t.Fatal("MutationReady() reopened before the drain bound elapsed")
	}
	clock.Advance(time.Nanosecond)
	recovery.WaitForCalls(t, 2)
	waitForRuntimeClientAPIReady(t, runtime)
	cancel()
	if err := <-runDone; err != nil {
		t.Fatalf("Run() = %v", err)
	}
}

// Provider setup and import reconfigure the runtime, typically exactly when a
// blocked startup recovery waits for the device to act. A reconfiguration
// while the recovery retry holds admission closed (here: waiting for an
// in-flight mutation) must not reopen it; recovery reopens it itself.
func TestRuntimeReconfigureNeverReopensAdmissionHeldByRecovery(t *testing.T) {
	const retry, drainBound = time.Hour, 2 * time.Hour
	account := testAccount(t, "10000000-0000-4000-8000-000000000951")
	loader := &runtimeProviderViewLoaderFixture{views: []postgres.RuntimeProviderMailboxView{runtimeProviderView(account, testLogical(t, 98), "INBOX", 1, "reconfigure@example.test")}}
	clock := newFakeRuntimeClock()
	recovery := newSequencedBlockedRecovery(1)
	runtime, err := newRuntimeWithHooks(&memoryProjection{state: persistedState{BaselineComplete: true}}, nil, nil, Options{}, runtimeHooks{
		recovery: recovery, recoveryRetry: retry, mutationDrainBound: drainBound, newTimer: clock.NewTimer,
		loadProviderMailboxViews: loader.Load, sessionFactory: &countingRuntimeSessionFactory{},
	})
	if err != nil {
		t.Fatal(err)
	}
	runtime.processLock = &recordingProcessLock{}
	runtime.mu.Lock()
	runtime.account = account
	runtime.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- runtime.Run(ctx) }()
	recovery.WaitForCalls(t, 1)
	clock.WaitForTimer(t, retry)

	// While the pass is blocked and waiting for the device, a provider setup
	// keeps admission open: that is how the device clears the barrier.
	if err := runtime.Reconfigure(context.Background(), account); err != nil {
		t.Fatalf("Reconfigure() while recovery is blocked = %v", err)
	}
	inFlight, err := runtime.BeginMutation(context.Background())
	if err != nil {
		t.Fatalf("BeginMutation() after a reconfigure during blocked recovery = %v", err)
	}
	clock.Advance(retry)
	clock.WaitForTimer(t, drainBound)

	if err := runtime.Reconfigure(context.Background(), account); err != nil {
		t.Fatalf("Reconfigure() while the retry holds admission = %v", err)
	}
	if release, err := runtime.BeginMutation(context.Background()); err == nil {
		release()
		t.Fatal("BeginMutation() admitted a mutation after a reconfigure while recovery holds admission")
	}
	if err := runtime.MutationReady(context.Background()); err == nil {
		t.Fatal("MutationReady() reopened by a reconfigure while recovery holds admission")
	}
	if calls := recovery.CallCount(); calls != 1 {
		t.Fatalf("recovery passes = %d, want 1 while the mutation is in flight", calls)
	}
	inFlight()
	recovery.WaitForCalls(t, 2)
	waitForRuntimeMutationReady(t, runtime)
	cancel()
	if err := <-runDone; err != nil {
		t.Fatalf("Run() = %v", err)
	}
}

// A Reconfigure closes admission while it replaces provider session owners.
// A recovery pass that ends meanwhile, blocked or successful, must not reopen
// admission against owners being retired; the Reconfigure reopens it once the
// new owner set is published.
func TestRuntimeRecoveryPassNeverReopensAdmissionDuringReconfigure(t *testing.T) {
	const retry = time.Hour
	for _, pass := range []string{"blocked", "recovered"} {
		t.Run(pass, func(t *testing.T) {
			account := testAccount(t, "10000000-0000-4000-8000-000000000952")
			loader := &runtimeProviderViewLoaderFixture{views: []postgres.RuntimeProviderMailboxView{runtimeProviderView(account, testLogical(t, 99), "INBOX", 1, "reconfigure-pass@example.test")}}
			clock := newFakeRuntimeClock()
			blockedPasses := 2
			if pass == "recovered" {
				blockedPasses = 1
			}
			recovery := newSequencedBlockedRecovery(blockedPasses)
			publishing := make(chan struct{})
			publish := make(chan struct{})
			runtime, err := newRuntimeWithHooks(&memoryProjection{state: persistedState{BaselineComplete: true}}, nil, nil, Options{}, runtimeHooks{
				recovery: recovery, recoveryRetry: retry, newTimer: clock.NewTimer,
				loadProviderMailboxViews: loader.Load, sessionFactory: &countingRuntimeSessionFactory{},
				beforeReconfigurePublish: func() {
					close(publishing)
					<-publish
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			runtime.processLock = &recordingProcessLock{}
			runtime.mu.Lock()
			runtime.account = account
			runtime.mu.Unlock()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			runDone := make(chan error, 1)
			go func() { runDone <- runtime.Run(ctx) }()
			recovery.WaitForCalls(t, 1)
			clock.WaitForTimer(t, retry)

			reconfigured := make(chan error, 1)
			go func() { reconfigured <- runtime.Reconfigure(context.Background(), account) }()
			select {
			case <-publishing:
			case <-time.After(time.Second):
				t.Fatal("Reconfigure() did not reach owner publication")
			}
			clock.Advance(retry)
			recovery.WaitForCalls(t, 2)
			if pass == "blocked" {
				// The blocked pass has published its admission state once it
				// starts the next retry timer.
				clock.WaitForTimer(t, retry)
			} else {
				waitForRuntimeRunning(t, runtime)
			}
			if release, err := runtime.BeginMutation(context.Background()); err == nil {
				release()
				t.Fatalf("BeginMutation() admitted a mutation after a %s recovery pass while Reconfigure replaces owners", pass)
			}
			if err := runtime.MutationReady(context.Background()); err == nil {
				t.Fatalf("MutationReady() reopened by a %s recovery pass while Reconfigure replaces owners", pass)
			}
			close(publish)
			if err := <-reconfigured; err != nil {
				t.Fatalf("Reconfigure() = %v", err)
			}
			waitForRuntimeMutationReady(t, runtime)
			cancel()
			if err := <-runDone; err != nil {
				t.Fatalf("Run() = %v", err)
			}
		})
	}
}

func waitForRuntimeRunning(t *testing.T, runtime *Runtime) {
	t.Helper()
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	for {
		runtime.mu.Lock()
		running := runtime.running
		runtime.mu.Unlock()
		if running {
			return
		}
		select {
		case <-deadline.C:
			t.Fatal("runtime did not start running after recovery succeeded")
		default:
			time.Sleep(time.Millisecond)
		}
	}
}

// An enrolled account can legitimately have no enabled provider views. Its
// account identity comes from durable bootstrap configuration, not from a
// worker-derived fallback, so restart still drains its committed outbox and
// performs mutation/draft recovery before it waits for later configuration.
func TestRuntimeReplaysOutboxAndRecoversWithZeroEnabledWorkers(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000024")
	logical := testLogical(t, 24)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	publication := mail.CommittedProjection{
		Account: account, Revision: 1, Cursor: "replay-zero-workers",
		Changes: []mail.ProjectionChange{{
			LogicalMailbox: logical, Provider: mailbox.Provider, Kind: mail.ProjectionUpsert,
			MessageID: "zero-worker-message", ThreadID: "zero-worker-thread",
		}},
	}
	if err := publication.Validate(); err != nil {
		t.Fatal(err)
	}
	store := &memoryProjection{
		state:        persistedState{Mailbox: mailbox.Provider, Logical: logical, Cursor: publication.Cursor, Revision: 1, BaselineComplete: true},
		publications: []mail.CommittedProjection{publication},
	}
	events := make([]string, 0, 2)
	publisher := &recordingPublisher{store: store, onPublish: func(Delta) { events = append(events, "outbox") }}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	recovery := &recordingRecovery{onRecover: func() {
		events = append(events, "recovery")
		cancel()
	}}
	runtime, err := newRuntimeWithHooks(store, nil, publisher, Options{}, runtimeHooks{})
	if err != nil {
		t.Fatal(err)
	}
	runtime.bootstrap = func(context.Context) (runtimeBootstrapResult, error) {
		return runtimeBootstrapResult{Account: account}, nil
	}
	var recoveredAccount identity.AccountID
	runtime.recoveryFactory = RecoveryFactoryFunc(func(got identity.AccountID) (Recovery, error) {
		recoveredAccount = got
		return recovery, nil
	})

	if err := runtime.Run(ctx); err != nil {
		t.Fatalf("Run() = %v, want clean shutdown after zero-worker recovery", err)
	}
	if got, want := recoveredAccount, account; got != want {
		t.Fatalf("recovery account = %s, want bootstrap account %s", got, want)
	}
	if got, want := events, []string{"outbox", "recovery"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("zero-worker startup events = %#v, want %#v", got, want)
	}
	if got := publisher.deltas(); len(got) != 1 || got[0].Account != account || got[0].Revision != publication.Revision {
		t.Fatalf("zero-worker outbox replay = %#v, want durable publication", got)
	}
}

func TestRuntimeRunsAttachmentBootstrapUnderLockBeforeProviderIO(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000043")
	logical := testLogical(t, 43)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	callbackCalled := false
	session := &supervisedSession{scriptedSession: scriptedSession{}, syncSteps: []syncStep{{
		page: provider.SyncPage{Mailbox: mailbox, ObservedUIDValidity: 17, NextCursor: "bootstrap-after", Changes: []provider.ProviderMessageChange{upsert(mailbox, "1", "1043", "2043", "after attachment bootstrap")}},
	}}}
	session.onSynchronize = func(int) {
		if !callbackCalled {
			t.Error("provider synchronization started before attachment bootstrap")
		}
		cancel()
	}
	worker := Worker{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, session)}
	runtime, err := newRuntime(&memoryProjection{state: persistedState{Mailbox: mailbox.Provider, Logical: logical}}, []Worker{worker}, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	runtime.processLock = &recordingProcessLock{}
	runtime.bootstrap = func(context.Context) (runtimeBootstrapResult, error) {
		return runtimeBootstrapResult{Account: account, Workers: []Worker{worker}}, nil
	}
	runtime.afterBootstrap = func(ctx context.Context, got identity.AccountID) error {
		if got != account || ctx.Err() != nil {
			t.Fatal("attachment bootstrap received an invalid lock-held account context")
		}
		callbackCalled = true
		return nil
	}
	if err := runtime.Run(ctx); err != nil {
		t.Fatalf("Run() = %v", err)
	}
}

// Bootstrap can acquire real provider owners before the attachment assembly,
// recovery construction, or publication replay. Any one of those failures
// must still retire the owners before the process lock is released.
func TestRuntimeClosesBootstrappedOwnersWhenPostBootstrapAssemblyFails(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000044")
	logical := testLogical(t, 44)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	session := newOwnershipSession()
	owner := testSessionOwner(t, logical, session)
	runtime, err := newRuntimeWithHooks(&memoryProjection{}, nil, nil, Options{}, runtimeHooks{})
	if err != nil {
		t.Fatal(err)
	}
	lock := &recordingProcessLock{}
	runtime.processLock = lock
	runtime.bootstrap = func(context.Context) (runtimeBootstrapResult, error) {
		return runtimeBootstrapResult{Account: account, Workers: []Worker{{Account: account, Mailbox: mailbox, Owner: owner}}}, nil
	}
	runtime.afterBootstrap = func(context.Context, identity.AccountID) error {
		return errors.New("attachment capability assembly unavailable")
	}
	if err := runtime.Run(context.Background()); err == nil {
		t.Fatal("post-bootstrap assembly failure succeeded")
	}
	if got := session.closeCalls(); got != 1 {
		t.Fatalf("bootstrapped owner close calls = %d, want 1", got)
	}
	if lock.isHeld() {
		t.Fatal("process lock remained held after bootstrapped-owner cleanup")
	}
}

func TestRuntimeClosesBootstrappedOwnersWhenBootstrapResultValidationFails(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000045")
	logical := testLogical(t, 45)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	session := newOwnershipSession()
	owner := testSessionOwner(t, logical, session)
	runtime, err := newRuntimeWithHooks(&memoryProjection{}, nil, nil, Options{}, runtimeHooks{})
	if err != nil {
		t.Fatal(err)
	}
	runtime.bootstrap = func(context.Context) (runtimeBootstrapResult, error) {
		// Duplicate worker keys deliberately make validatedWorkers reject this
		// already-opened result before Runtime publishes its lifecycle.
		return runtimeBootstrapResult{Account: account, Workers: []Worker{{Account: account, Mailbox: mailbox, Owner: owner}, {Account: account, Mailbox: mailbox, Owner: owner}}}, nil
	}
	if err := runtime.Run(context.Background()); err == nil {
		t.Fatal("duplicate bootstrap result succeeded")
	}
	if got := session.closeCalls(); got != 1 {
		t.Fatalf("duplicate bootstrap owner close calls = %d, want 1", got)
	}
}

// productionBootstrap and Reconfigure both enter through the durable-view
// planner. An exact duplicate view leaves its mail account out before either
// path can open an owner (a later result validation would otherwise leak that
// process-wide session), while the other accounts still start.
func TestRuntimeBootstrapLeavesOutDuplicateProviderViewBeforeOpeningOwner(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000046")
	logical := testLogical(t, 46)
	other := testLogical(t, 146)
	view := runtimeProviderView(account, logical, "INBOX", 1, "duplicate@example.test")
	healthy := runtimeProviderView(account, other, "INBOX-OTHER", 1, "healthy@example.test")
	factory := &countingRuntimeSessionFactory{}
	plan, err := planRuntimeProviderViews(account, []postgres.RuntimeProviderMailboxView{view, healthy, view}, true)
	if err != nil {
		t.Fatalf("planRuntimeProviderViews() = %v; want the duplicate's account left out", err)
	}
	if _, found := plan.configs[logical]; found || len(plan.views) != 1 || plan.views[0].ProviderMailbox.Logical != other {
		t.Fatalf("plan = %#v; want only the healthy account", plan)
	}
	runtime, err := newRuntimeWithHooks(&memoryProjection{}, nil, nil, Options{}, runtimeHooks{sessionFactory: factory})
	if err != nil {
		t.Fatal(err)
	}
	workers, opened, err := runtime.openRuntimeProviderPlan(context.Background(), plan, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntimeWorkerOwners(workers)
	if got := factory.opensFor(logical); got != 0 || len(opened) != 1 {
		t.Fatalf("duplicate view opened %d owners (total %d), want 0 for it and 1 for the healthy account", got, len(opened))
	}
}

func TestPlanRuntimeProviderViewsDetachesGenericSyncMailboxIDs(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000047")
	logical := testLogical(t, 47)
	view := runtimeProviderView(account, logical, "INBOX", 1, "generic@example.test")
	view.Session.Provider = provider.ProviderGeneric
	view.Session.Generic = &provider.GenericProfile{SyncMailboxIDs: []string{"INBOX", "Archive"}}

	plan, err := planRuntimeProviderViews(account, []postgres.RuntimeProviderMailboxView{view}, true)
	if err != nil {
		t.Fatalf("planRuntimeProviderViews() = %v", err)
	}
	view.Session.Generic.SyncMailboxIDs[0] = "Sent"
	planned := plan.configs[logical].Generic
	if planned == nil || !reflect.DeepEqual(planned.SyncMailboxIDs, []string{"INBOX", "Archive"}) {
		t.Fatalf("planned generic sync mailbox IDs = %#v, want detached original values", planned)
	}
	planned.SyncMailboxIDs[1] = "Trash"
	if got := view.Session.Generic.SyncMailboxIDs[1]; got != "Archive" {
		t.Fatalf("source generic sync mailbox ID = %q after planned mutation, want Archive", got)
	}
}

// Retry state belongs to the checkpoint, not a goroutine-local counter. A
// replacement runtime must wait the existing deadline without issuing provider
// I/O or incrementing it, then a successful page clears the durable state.
func TestRuntimePersistsRetryDeadlineAcrossRestartAndClearsItOnSuccess(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000005")
	logical := testLogical(t, 10)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	store := &memoryProjection{state: persistedState{Mailbox: mailbox.Provider, Cursor: "before", Revision: 1, BaselineComplete: true}}
	now := time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC)
	firstSession := &supervisedSession{scriptedSession: scriptedSession{}, syncSteps: []syncStep{{err: provider.NewError(provider.TagUnavailable, provider.RetrySafe, 0, nil)}}}
	firstWorker := Worker{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, firstSession)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	firstRuntime, err := newRuntimeWithHooks(store, []Worker{firstWorker}, nil, Options{}, runtimeHooks{
		now:    func() time.Time { return now },
		jitter: func(_, _ time.Duration) time.Duration { return time.Second },
		sleep:  func(context.Context, time.Duration) error { cancel(); return context.Canceled },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := firstRuntime.Run(ctx); err != nil {
		t.Fatalf("first Run() = %v", err)
	}
	persisted := store.snapshot()
	if persisted.FailureCount != 1 || persisted.NextAttemptAt == nil || !persisted.NextAttemptAt.Equal(now.Add(time.Second)) || persisted.BlockedErrorTag != "" {
		t.Fatalf("durable failure checkpoint = %#v, want count=1 bounded deadline", persisted)
	}

	secondSession := &supervisedSession{scriptedSession: scriptedSession{}, syncSteps: []syncStep{{page: provider.SyncPage{Mailbox: mailbox, ObservedUIDValidity: 17, NextCursor: "after", Changes: []provider.ProviderMessageChange{upsert(mailbox, "1", "1501", "2501", "recovered")}}}}}
	secondWorker := Worker{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, secondSession)}
	var sleeps []time.Duration
	secondCtx, secondCancel := context.WithCancel(context.Background())
	defer secondCancel()
	secondRuntime, err := newRuntimeWithHooks(store, []Worker{secondWorker}, nil, Options{}, runtimeHooks{
		now:    func() time.Time { return now },
		jitter: func(_, _ time.Duration) time.Duration { return time.Second },
		sleep: func(_ context.Context, delay time.Duration) error {
			sleeps = append(sleeps, delay)
			now = now.Add(delay)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	secondSession.onSynchronize = func(calls int) {
		if calls == 1 {
			secondCancel()
		}
	}
	if err := secondRuntime.Run(secondCtx); err != nil {
		t.Fatalf("restart Run() = %v", err)
	}
	if len(sleeps) != 1 || sleeps[0] != time.Second {
		t.Fatalf("restart sleeps = %#v, want existing one-second deadline only", sleeps)
	}
	if requests := secondSession.requests(); len(requests) != 1 || requests[0].Cursor != "before" {
		t.Fatalf("restart provider requests = %#v, want one post-deadline request from durable cursor", requests)
	}
	if recovered := store.snapshot(); recovered.FailureCount != 0 || recovered.NextAttemptAt != nil || recovered.BlockedErrorTag != "" || recovered.Cursor != "after" {
		t.Fatalf("successful checkpoint = %#v, want retry state cleared atomically with cursor", recovered)
	}
}

// A Gmail token refresh that exhausts its own bounded deadline while the
// worker is live reaches the worker as unavailable/RetrySafe with no context
// cause (provider.TestGmailRefreshInnerDeadlineIsRetrySafe). The worker must
// schedule a backoff for it, never the durable unavailable block that only a
// successful page could clear (and that a blocked worker never attempts).
func TestRuntimeRetriesRefreshDeadlineWithoutDurableBlock(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000015")
	logical := testLogical(t, 15)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	store := &memoryProjection{state: persistedState{Mailbox: mailbox.Provider, Cursor: "before", Revision: 1, BaselineComplete: true}}
	refreshDeadline := provider.NewError(provider.TagUnavailable, provider.RetrySafe, 0, nil)
	session := &supervisedSession{scriptedSession: scriptedSession{}, syncSteps: []syncStep{
		{err: refreshDeadline},
		{page: provider.SyncPage{Mailbox: mailbox, ObservedUIDValidity: 17, NextCursor: "after", Changes: []provider.ProviderMessageChange{upsert(mailbox, "1", "1515", "2515", "refreshed")}}},
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var afterFailure persistedState
	session.onSynchronize = func(calls int) {
		if calls == 2 {
			afterFailure = store.snapshot()
			cancel()
		}
	}
	now := time.Date(2026, 8, 12, 12, 30, 0, 0, time.UTC)
	runtime, err := newRuntimeWithHooks(store, []Worker{{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, session)}}, nil, Options{}, runtimeHooks{
		now:    func() time.Time { return now },
		jitter: func(_, _ time.Duration) time.Duration { return time.Second },
		sleep: func(_ context.Context, delay time.Duration) error {
			now = now.Add(delay)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.Run(ctx); err != nil {
		t.Fatalf("Run() = %v", err)
	}
	if afterFailure.BlockedErrorTag != "" || afterFailure.FailureCount != 1 || afterFailure.NextAttemptAt == nil {
		t.Fatalf("checkpoint after refresh deadline = %#v, want a bounded retry and no durable block", afterFailure)
	}
	if got := store.snapshot(); got.BlockedErrorTag != "" || got.FailureCount != 0 || got.NextAttemptAt != nil || got.Cursor != "after" {
		t.Fatalf("checkpoint after retry = %#v, want retry state cleared by the next page", got)
	}
}

// A caught-up Gmail IDLE/poll failure is a provider failure at the durable
// checkpoint that installed the wait. It must persist the same bounded retry
// schedule as a failed page, rather than letting a replacement runtime spin
// or silently abandon the mailbox.
func TestRuntimePersistsIDLEFailureDeadlineAcrossRestart(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000009")
	logical := testLogical(t, 14)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	store := &memoryProjection{state: persistedState{Mailbox: mailbox.Provider, Cursor: "caught-up", Revision: 1, BaselineComplete: true}}
	now := time.Date(2026, 8, 12, 14, 0, 0, 0, time.UTC)
	firstSession := &supervisedSession{scriptedSession: scriptedSession{}, syncSteps: []syncStep{{page: provider.SyncPage{Mailbox: mailbox, ObservedUIDValidity: 17, NextCursor: "after-page", Changes: []provider.ProviderMessageChange{upsert(mailbox, "1", "1801", "2801", "caught up")}}}}, waitSteps: []waitStep{{err: provider.NewError(provider.TagUnavailable, provider.RetrySafe, 0, nil)}}}
	firstWorker := Worker{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, firstSession)}
	firstCtx, cancelFirst := context.WithCancel(context.Background())
	defer cancelFirst()
	firstRuntime, err := newRuntimeWithHooks(store, []Worker{firstWorker}, nil, Options{}, runtimeHooks{
		now:    func() time.Time { return now },
		jitter: func(_, _ time.Duration) time.Duration { return time.Second },
		sleep:  func(context.Context, time.Duration) error { cancelFirst(); return context.Canceled },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := firstRuntime.Run(firstCtx); err != nil {
		t.Fatalf("first Run() = %v", err)
	}
	persisted := store.snapshot()
	if persisted.Cursor != "after-page" || persisted.FailureCount != 1 || persisted.NextAttemptAt == nil || !persisted.NextAttemptAt.Equal(now.Add(time.Second)) {
		t.Fatalf("IDLE failure checkpoint = %#v, want committed page plus durable deadline", persisted)
	}

	secondSession := &supervisedSession{scriptedSession: scriptedSession{}, syncSteps: []syncStep{{page: provider.SyncPage{Mailbox: mailbox, ObservedUIDValidity: 17, NextCursor: "after-recovery", Changes: []provider.ProviderMessageChange{upsert(mailbox, "2", "1802", "2802", "recovered")}}}}}
	secondWorker := Worker{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, secondSession)}
	secondCtx, cancelSecond := context.WithCancel(context.Background())
	defer cancelSecond()
	secondRuntime, err := newRuntimeWithHooks(store, []Worker{secondWorker}, nil, Options{}, runtimeHooks{
		now:    func() time.Time { return now },
		jitter: func(_, _ time.Duration) time.Duration { return time.Second },
		sleep: func(_ context.Context, delay time.Duration) error {
			if delay != time.Second {
				t.Fatalf("restart wait = %s, want persisted second", delay)
			}
			now = now.Add(delay)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	secondSession.onSynchronize = func(calls int) {
		if calls == 1 {
			cancelSecond()
		}
	}
	if err := secondRuntime.Run(secondCtx); err != nil {
		t.Fatalf("restart Run() = %v", err)
	}
	if requests := secondSession.requests(); len(requests) != 1 || requests[0].Cursor != "after-page" {
		t.Fatalf("restart requests = %#v, want post-IDLE committed cursor", requests)
	}
}

// A Runtime is the process supervisor, not a restartable goroutine launcher.
// This catches the old lifecycle reset that let a second Run acquire a fresh
// worker set after the first supervisor had released its ownership.
func TestRuntimeRejectsSequentialRunAfterShutdown(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000010")
	logical := testLogical(t, 15)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	session := newOwnershipSession()
	runtime, err := newRuntime(&memoryProjection{state: persistedState{Mailbox: mailbox.Provider}}, []Worker{{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, session)}}, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	firstCtx, stopFirst := context.WithCancel(context.Background())
	firstDone := make(chan error, 1)
	go func() { firstDone <- runtime.Run(firstCtx) }()
	<-session.syncStarted
	stopFirst()
	if err := <-firstDone; err != nil {
		t.Fatalf("first Run() = %v", err)
	}
	secondCtx, stopSecond := context.WithCancel(context.Background())
	stopSecond()
	if err := runtime.Run(secondCtx); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("second Run() = %v, want ErrAlreadyRunning", err)
	}
}

// The advisory lock is acquired before a worker can issue a sync/provider
// command.  Two independently constructed runtimes model two processes: the
// loser must return ErrAlreadyRunning without touching its session, and the
// winner's release must make a later process eligible.
func TestRuntimeProcessLockExcludesSecondProcessBeforeProviderIO(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000011")
	logical := testLogical(t, 16)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	lock := &recordingProcessLock{}

	firstSession := newOwnershipSession()
	first, err := newRuntime(&memoryProjection{state: persistedState{Mailbox: mailbox.Provider}}, []Worker{{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, firstSession)}}, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	first.processLock = lock
	firstCtx, stopFirst := context.WithCancel(context.Background())
	firstDone := make(chan error, 1)
	go func() { firstDone <- first.Run(firstCtx) }()
	<-firstSession.syncStarted

	secondSession := newOwnershipSession()
	second, err := newRuntime(&memoryProjection{state: persistedState{Mailbox: mailbox.Provider}}, []Worker{{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, secondSession)}}, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	second.processLock = lock
	if err := second.Run(context.Background()); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("second Run() = %v, want ErrAlreadyRunning", err)
	}
	select {
	case <-secondSession.syncStarted:
		t.Fatal("lock-losing runtime touched provider before exclusion")
	default:
	}

	stopFirst()
	if err := <-firstDone; err != nil {
		t.Fatalf("first Run() = %v", err)
	}
	thirdSession := newOwnershipSession()
	third, err := newRuntime(&memoryProjection{state: persistedState{Mailbox: mailbox.Provider}}, []Worker{{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, thirdSession)}}, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	third.processLock = lock
	thirdCtx, stopThird := context.WithCancel(context.Background())
	thirdDone := make(chan error, 1)
	go func() { thirdDone <- third.Run(thirdCtx) }()
	<-thirdSession.syncStarted
	stopThird()
	if err := <-thirdDone; err != nil {
		t.Fatalf("third Run() after lock release = %v", err)
	}
}

// A restarted process can briefly overlap the previous lock holder. Run must
// keep retrying ErrAlreadyRunning on a capped exponential schedule, give up
// once the two-minute budget would be exceeded, and report the class of
// failure (ErrProcessLockUnavailable) that makes main exit for a restart.
func TestRuntimeProcessLockAcquireRetryIsBoundedWhileHeld(t *testing.T) {
	runtime, err := newRuntime(&memoryProjection{}, nil, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	holder := &recordingProcessLock{}
	if _, err := holder.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	lock := &scriptedProcessLock{inner: holder}
	clock := &fakeLockWaitClock{now: time.Unix(1_800_000_000, 0)}
	runtime.processLock = lock
	runtime.processLockWait = processLockWait{initial: defaultProcessLockWait.initial, max: defaultProcessLockWait.max, budget: defaultProcessLockWait.budget, now: clock.Now, sleep: clock.Sleep}

	err = runtime.Run(context.Background())
	if !errors.Is(err, ErrProcessLockUnavailable) || !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("Run() while the lock stays held = %v, want ErrProcessLockUnavailable wrapping ErrAlreadyRunning", err)
	}
	// 1+2+4+8 s, then ten 10 s waits reach 115 s; one more would pass 120 s.
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}
	for range 10 {
		want = append(want, 10*time.Second)
	}
	if got := clock.sleeps(); !reflect.DeepEqual(got, want) {
		t.Fatalf("retry delays = %v, want %v", got, want)
	}
	if got := lock.attemptCount(); got != len(want)+1 {
		t.Fatalf("Acquire attempts = %d, want %d", got, len(want)+1)
	}
	if elapsed := clock.elapsed(); elapsed > defaultProcessLockWait.budget {
		t.Fatalf("retry waited %s, beyond the %s budget", elapsed, defaultProcessLockWait.budget)
	}
}

// The overlap clears on its own: once the previous holder releases, the next
// retry acquires and the runtime starts normally.
func TestRuntimeProcessLockAcquireRetrySucceedsAfterHolderReleases(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000014")
	logical := testLogical(t, 19)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	session := newOwnershipSession()
	runtime, err := newRuntime(&memoryProjection{state: persistedState{Mailbox: mailbox.Provider}}, []Worker{{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, session)}}, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	holder := &recordingProcessLock{}
	previous, err := holder.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	lock := &scriptedProcessLock{inner: holder}
	clock := &fakeLockWaitClock{now: time.Unix(1_800_000_000, 0), onSleep: func(call int) {
		if call == 3 {
			previous.Release()
		}
	}}
	runtime.processLock = lock
	runtime.processLockWait = processLockWait{initial: time.Second, max: 10 * time.Second, budget: 2 * time.Minute, now: clock.Now, sleep: clock.Sleep}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- runtime.Run(ctx) }()
	select {
	case <-session.syncStarted:
	case err := <-runDone:
		t.Fatalf("Run() = %v before the released lock was acquired", err)
	case <-time.After(5 * time.Second):
		t.Fatal("runtime did not start after the previous holder released")
	}
	if got := lock.attemptCount(); got != 4 {
		t.Fatalf("Acquire attempts = %d, want 3 refused plus 1 acquired", got)
	}
	cancel()
	if err := <-runDone; err != nil {
		t.Fatalf("Run() after cancel = %v", err)
	}
	if holder.isHeld() {
		t.Fatal("runtime retained the process lock after shutdown")
	}
}

// Cancellation during the wait is an ordinary stop, not a lock failure.
func TestRuntimeProcessLockAcquireRetryStopsOnCancellation(t *testing.T) {
	runtime, err := newRuntime(&memoryProjection{}, nil, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	holder := &recordingProcessLock{}
	if _, err := holder.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	clock := &fakeLockWaitClock{now: time.Unix(1_800_000_000, 0), onSleep: func(call int) {
		if call == 2 {
			cancel()
		}
	}}
	runtime.processLock = &scriptedProcessLock{inner: holder}
	runtime.processLockWait = processLockWait{initial: time.Second, max: 10 * time.Second, budget: 2 * time.Minute, now: clock.Now, sleep: clock.Sleep}
	if err := runtime.Run(ctx); !errors.Is(err, context.Canceled) || errors.Is(err, ErrProcessLockUnavailable) {
		t.Fatalf("Run() canceled during lock wait = %v, want context.Canceled only", err)
	}
}

func TestNewRuntimeInstallsTheBoundedProcessLockWait(t *testing.T) {
	runtime, err := NewRuntime(RuntimeDependencies{
		Repository:  &postgres.Repository{},
		SecretStore: unusedSecretStore{},
		SessionFactory: ProviderSessionOpener(func(context.Context, provider.SessionConfig, host.SecretStore) (provider.ProviderSession, error) {
			return nil, errors.New("not used")
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	got := runtime.processLockWait
	if got.initial != time.Second || got.max != 10*time.Second || got.budget != 2*time.Minute {
		t.Fatalf("NewRuntime process lock wait = initial %s max %s budget %s, want 1s/10s/2m", got.initial, got.max, got.budget)
	}
}

type unusedSecretStore struct{ secrets.SecretStore }

// scriptedProcessLock counts Acquire attempts against an inner lock.
type scriptedProcessLock struct {
	inner    *recordingProcessLock
	mu       sync.Mutex
	attempts int
}

func (lock *scriptedProcessLock) Acquire(ctx context.Context) (processLease, error) {
	lock.mu.Lock()
	lock.attempts++
	lock.mu.Unlock()
	return lock.inner.Acquire(ctx)
}

func (lock *scriptedProcessLock) attemptCount() int {
	lock.mu.Lock()
	defer lock.mu.Unlock()
	return lock.attempts
}

// fakeLockWaitClock advances virtual time on every sleep instead of waiting.
type fakeLockWaitClock struct {
	mu      sync.Mutex
	start   time.Time
	now     time.Time
	delays  []time.Duration
	onSleep func(call int)
}

func (clock *fakeLockWaitClock) Now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	if clock.start.IsZero() {
		clock.start = clock.now
	}
	return clock.now
}

func (clock *fakeLockWaitClock) Sleep(ctx context.Context, delay time.Duration) error {
	clock.mu.Lock()
	if clock.start.IsZero() {
		clock.start = clock.now
	}
	clock.now = clock.now.Add(delay)
	clock.delays = append(clock.delays, delay)
	call := len(clock.delays)
	onSleep := clock.onSleep
	clock.mu.Unlock()
	if onSleep != nil {
		onSleep(call)
	}
	return ctx.Err()
}

func (clock *fakeLockWaitClock) sleeps() []time.Duration {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return append([]time.Duration(nil), clock.delays...)
}

func (clock *fakeLockWaitClock) elapsed() time.Duration {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return clock.now.Sub(clock.start)
}

// A dedicated advisory-lock connection is the runtime's ownership proof, not
// merely a startup exclusion. Once it disappears PostgreSQL can grant the
// lock to another process, so Ready must fail before the old process can keep
// touching Gmail and Run must report that exact fatality.
func TestRuntimeProcessLockLossFailsReadyAndRunClosed(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000012")
	logical := testLogical(t, 17)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	lock := &recordingProcessLock{}
	session := newOwnershipSession()
	session.ignoreSyncCancellation = true
	runtime, err := newRuntime(&memoryProjection{state: persistedState{Mailbox: mailbox.Provider, Logical: logical, Cursor: "ready", Revision: 1, BaselineComplete: true}}, []Worker{{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, session)}}, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	runtime.processLock = lock
	runDone := make(chan error, 1)
	go func() { runDone <- runtime.Run(context.Background()) }()
	<-session.syncStarted
	if err := runtime.Ready(context.Background()); err != nil {
		t.Fatalf("Ready() before lock loss = %v", err)
	}
	lockLost := errors.New("test advisory lock connection lost")
	lock.Lose(lockLost)
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	for {
		if err := runtime.Ready(context.Background()); errors.Is(err, lockLost) {
			break
		}
		select {
		case <-deadline.C:
			t.Fatalf("Ready() never reported process lock loss")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	session.syncRelease <- struct{}{}
	if err := <-runDone; !errors.Is(err, lockLost) {
		t.Fatalf("Run() after process lock loss = %v, want %v", err, lockLost)
	}
}

// Lock loss must stop provider work, not only readiness. Once the lease
// reports a loss, every admission that could start provider I/O refuses at
// once (mutations, client API, explicit provider sync), the running worker's
// provider call is cancelled and never retried, the session owner is closed
// and the lease released before Run returns the loss.
func TestRuntimeProcessLockLossRefusesProviderWorkAndStops(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000013")
	logical := testLogical(t, 18)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	lock := &recordingProcessLock{}
	session := newOwnershipSession()
	runtime, err := newRuntime(&memoryProjection{state: persistedState{Mailbox: mailbox.Provider, Logical: logical, Cursor: "ready", Revision: 1, BaselineComplete: true}}, []Worker{{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, session)}}, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	runtime.processLock = lock
	runDone := make(chan error, 1)
	go func() { runDone <- runtime.Run(context.Background()) }()
	<-session.syncStarted
	deadline := time.Now().Add(time.Second)
	for runtime.MutationReady(context.Background()) != nil {
		if time.Now().After(deadline) {
			t.Fatalf("MutationReady() before lock loss = %v", runtime.MutationReady(context.Background()))
		}
		time.Sleep(time.Millisecond)
	}
	release, err := runtime.BeginMutation(context.Background())
	if err != nil {
		t.Fatalf("BeginMutation() before lock loss = %v", err)
	}
	release()

	lockLost := errors.New("test advisory lock no longer held")
	lock.Lose(lockLost)
	deadline = time.Now().Add(time.Second)
	for {
		if release, err := runtime.BeginMutation(context.Background()); err != nil {
			break
		} else {
			release()
		}
		if time.Now().After(deadline) {
			t.Fatal("BeginMutation() kept admitting mutations after lock loss")
		}
		time.Sleep(time.Millisecond)
	}
	if err := runtime.MutationReady(context.Background()); err == nil {
		t.Fatal("MutationReady() after lock loss = nil")
	}
	if err := runtime.ClientAPIReady(context.Background()); err == nil {
		t.Fatal("ClientAPIReady() after lock loss = nil")
	}
	if err := runtime.RequestProviderSync(context.Background(), account); err == nil {
		t.Fatal("RequestProviderSync() after lock loss = nil")
	}

	select {
	case err := <-runDone:
		if !errors.Is(err, lockLost) || !errors.Is(err, ErrProcessLockLost) {
			t.Fatalf("Run() after lock loss = %v, want ErrProcessLockLost wrapping %v", err, lockLost)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run() did not stop after lock loss")
	}
	if lock.isHeld() {
		t.Fatal("Run() returned without releasing the process lock")
	}
	if got := session.closeCalls(); got != 1 {
		t.Fatalf("session Close() calls after lock loss = %d, want 1", got)
	}
	select {
	case <-session.syncStarted:
		t.Fatal("the worker restarted provider sync after lock loss")
	case <-time.After(50 * time.Millisecond):
	}
	if _, err := runtime.BeginMutation(context.Background()); err == nil {
		t.Fatal("BeginMutation() after Run returned = nil")
	}
}

// failingLoadProjection fails every checkpoint Load with a database error, as
// a worker sees it when PostgreSQL restarts under it.
type failingLoadProjection struct {
	*memoryProjection
	err error
}

func (store *failingLoadProjection) Load(context.Context, identity.AccountID, identity.LogicalMailboxID, string) (mail.MailboxCheckpoint, error) {
	return mail.MailboxCheckpoint{}, store.err
}

// startRuntimeWithFailingWorker runs a Runtime whose only worker fails with
// databaseErr (not retryable) and whose lease answers Run's synchronous check
// with check. The lease never reports a loss on its own channel.
func startRuntimeWithFailingWorker(t *testing.T, databaseErr error, check func(context.Context) error) (*Runtime, *recordingProcessLock) {
	t.Helper()
	account := testAccount(t, "10000000-0000-4000-8000-000000000014")
	logical := testLogical(t, 19)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	store := &failingLoadProjection{memoryProjection: &memoryProjection{state: persistedState{Mailbox: mailbox.Provider, Logical: logical, Cursor: "ready", Revision: 1, BaselineComplete: true}}, err: databaseErr}
	session := newOwnershipSession()
	runtime, err := newRuntime(store, []Worker{{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, session)}}, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	lock := &recordingProcessLock{check: check}
	runtime.processLock = lock
	return runtime, lock
}

func runRuntimeWithin(t *testing.T, runtime *Runtime, ctx context.Context, bound time.Duration) error {
	t.Helper()
	runDone := make(chan error, 1)
	go func() { runDone <- runtime.Run(ctx) }()
	select {
	case err := <-runDone:
		return err
	case <-time.After(bound):
		t.Fatalf("Run() did not return within %v", bound)
		return nil
	}
}

// A PostgreSQL restart fails a worker's database call before the lease's
// periodic check notices that the lock session is gone too. The worker's
// error wins the race to fail the Runtime, and the lease's later report is
// ignored, so Run would return a plain database error that asks for no
// restart and the Node would stay not ready. Run therefore checks the lease
// itself before returning a failure and reports the loss with the cause.
func TestRuntimeWorkerDatabaseFailureBeforeLeaseLossReportsProcessLockLost(t *testing.T) {
	databaseErr := errors.New("test database connection reset")
	lockGone := errors.New("test advisory lock connection closed")
	runtime, lock := startRuntimeWithFailingWorker(t, databaseErr, func(context.Context) error { return lockGone })

	err := runRuntimeWithin(t, runtime, context.Background(), 5*time.Second)
	if !errors.Is(err, ErrProcessLockLost) || !errors.Is(err, lockGone) || !errors.Is(err, databaseErr) {
		t.Fatalf("Run() after a worker database failure with a lost lease = %v, want ErrProcessLockLost with %v and %v", err, lockGone, databaseErr)
	}
	if got := lock.checkCount(); got != 1 {
		t.Fatalf("lease checks = %d, want 1", got)
	}
	if lock.isHeld() {
		t.Fatal("Run() returned without releasing the process lock")
	}
}

// The same check leaves an ordinary failure alone while the lock is held.
func TestRuntimeWorkerDatabaseFailureWithAHealthyLeaseReturnsThePlainError(t *testing.T) {
	databaseErr := errors.New("test database relation is missing")
	runtime, lock := startRuntimeWithFailingWorker(t, databaseErr, func(context.Context) error { return nil })

	err := runRuntimeWithin(t, runtime, context.Background(), 5*time.Second)
	if !errors.Is(err, databaseErr) || errors.Is(err, ErrProcessLockLost) {
		t.Fatalf("Run() after a worker database failure with a healthy lease = %v, want only %v", err, databaseErr)
	}
	if got := lock.checkCount(); got != 1 {
		t.Fatalf("lease checks = %d, want 1", got)
	}
}

// A lease check that cannot finish is a loss: the database that would prove
// the lock is not answering. Run bounds the check and does not wait for the
// canceled run context.
func TestRuntimeLeaseCheckThatCannotFinishReportsProcessLockLost(t *testing.T) {
	databaseErr := errors.New("test database connection reset")
	runtime, _ := startRuntimeWithFailingWorker(t, databaseErr, func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	runtime.hooks.processLeaseCheckBound = 50 * time.Millisecond

	started := time.Now()
	err := runRuntimeWithin(t, runtime, context.Background(), 5*time.Second)
	if !errors.Is(err, ErrProcessLockLost) || !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, databaseErr) {
		t.Fatalf("Run() after an unfinished lease check = %v, want ErrProcessLockLost with the deadline and %v", err, databaseErr)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("Run() took %v with a 50ms lease check bound", elapsed)
	}
}

// Startup failures before workers run get the same check.
func TestRuntimeBootstrapFailureWithALostLeaseReportsProcessLockLost(t *testing.T) {
	databaseErr := errors.New("test bootstrap database connection reset")
	lockGone := errors.New("test advisory lock connection closed")
	runtime, err := newRuntime(&memoryProjection{}, nil, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	lock := &recordingProcessLock{check: func(context.Context) error { return lockGone }}
	runtime.processLock = lock
	runtime.bootstrap = func(context.Context) (runtimeBootstrapResult, error) { return runtimeBootstrapResult{}, databaseErr }

	err = runRuntimeWithin(t, runtime, context.Background(), 5*time.Second)
	if !errors.Is(err, ErrProcessLockLost) || !errors.Is(err, lockGone) || !errors.Is(err, databaseErr) {
		t.Fatalf("Run() after a bootstrap failure with a lost lease = %v, want ErrProcessLockLost with %v and %v", err, lockGone, databaseErr)
	}
}

// A caller that stops the Runtime is not asking whether the lock survived.
func TestRuntimeCallerCancellationDoesNotCheckTheLease(t *testing.T) {
	runtime, err := newRuntime(&memoryProjection{}, nil, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	lock := &recordingProcessLock{check: func(context.Context) error { return errors.New("test lock lost") }}
	runtime.processLock = lock
	ctx, cancel := context.WithCancel(context.Background())
	runtime.bootstrap = func(context.Context) (runtimeBootstrapResult, error) {
		cancel()
		return runtimeBootstrapResult{}, context.Canceled
	}

	err = runRuntimeWithin(t, runtime, ctx, 5*time.Second)
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrProcessLockLost) {
		t.Fatalf("Run() after caller cancellation = %v, want only context.Canceled", err)
	}
	if got := lock.checkCount(); got != 0 {
		t.Fatalf("lease checks after caller cancellation = %d, want 0", got)
	}
}

// When shutdown after a lock loss also overruns its bound (a provider call
// ignores cancellation), Run still reports the loss so the process restarts.
func TestRuntimeProcessLockLossWithShutdownTimeoutReportsBoth(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000015")
	logical := testLogical(t, 20)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	lock := &recordingProcessLock{}
	session := newOwnershipSession()
	session.ignoreSyncCancellation = true
	runtime, err := newRuntime(&memoryProjection{state: persistedState{Mailbox: mailbox.Provider, Logical: logical, Cursor: "ready", Revision: 1, BaselineComplete: true}}, []Worker{{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, session)}}, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	runtime.processLock = lock
	runtime.hooks.shutdownBound = 50 * time.Millisecond
	runDone := make(chan error, 1)
	go func() { runDone <- runtime.Run(context.Background()) }()
	<-session.syncStarted
	released := false
	defer func() {
		if !released {
			session.syncRelease <- struct{}{}
		}
	}()

	lockLost := errors.New("test advisory lock connection lost")
	lock.Lose(lockLost)
	select {
	case err := <-runDone:
		if !errors.Is(err, ErrProcessLockLost) || !errors.Is(err, lockLost) || !errors.Is(err, ErrShutdownTimedOut) {
			t.Fatalf("Run() after a lock loss and a shutdown timeout = %v, want ErrProcessLockLost with %v and ErrShutdownTimedOut", err, lockLost)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run() did not return after its shutdown bound")
	}
	session.syncRelease <- struct{}{}
	released = true
}

// A shutdown that timed out returns from Run while a worker still runs:
// Settled stays open until that worker has returned, so a caller that waits
// for it never hands the account over beside a live worker.
func TestRuntimeSettledWaitsForAWorkerPastTheShutdownBound(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000016")
	logical := testLogical(t, 21)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	session := newOwnershipSession()
	session.ignoreSyncCancellation = true
	runtime, err := newRuntime(&memoryProjection{state: persistedState{Mailbox: mailbox.Provider, Logical: logical, Cursor: "ready", Revision: 1, BaselineComplete: true}}, []Worker{{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, session)}}, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	runtime.hooks.shutdownBound = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- runtime.Run(ctx) }()
	<-session.syncStarted
	released := false
	defer func() {
		if !released {
			session.syncRelease <- struct{}{}
		}
	}()
	cancel()
	select {
	case err := <-runDone:
		if !errors.Is(err, ErrShutdownTimedOut) {
			t.Fatalf("Run() = %v, want ErrShutdownTimedOut", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run() did not return after its shutdown bound")
	}
	select {
	case <-runtime.Settled():
		t.Fatal("Settled closed while a worker still runs")
	case <-time.After(100 * time.Millisecond):
	}
	session.syncRelease <- struct{}{}
	released = true
	select {
	case <-runtime.Settled():
	case <-time.After(5 * time.Second):
		t.Fatal("Settled did not close once the worker returned")
	}
}

// A shutdown within its bound settles by the time Run returns.
func TestRuntimeSettledAtAPromptShutdown(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000017")
	logical := testLogical(t, 22)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	session := newOwnershipSession()
	runtime, err := newRuntime(&memoryProjection{state: persistedState{Mailbox: mailbox.Provider, Logical: logical, Cursor: "ready", Revision: 1, BaselineComplete: true}}, []Worker{{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, session)}}, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- runtime.Run(ctx) }()
	<-session.syncStarted
	cancel()
	if err := <-runDone; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() = %v", err)
	}
	select {
	case <-runtime.Settled():
	case <-time.After(5 * time.Second):
		t.Fatal("Settled is not closed after a prompt shutdown")
	}
}

// Enabled mailbox configuration is dynamic: an epoch replacement must first
// stop and join the old worker, and a repeated desired snapshot must retain
// the one existing worker instead of starting a duplicate provider loop.
func TestRuntimeReconcilesDynamicEnabledWorkersWithoutDuplicates(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000006")
	logical := testLogical(t, 11)
	firstMailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	secondMailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 2}}
	store := &memoryProjection{state: persistedState{Mailbox: firstMailbox.Provider}}
	firstSession := newOwnershipSession()
	secondSession := newOwnershipSession()
	first := Worker{Account: account, Mailbox: firstMailbox, Owner: testSessionOwner(t, logical, firstSession)}
	second := Worker{Account: account, Mailbox: secondMailbox, Owner: testSessionOwner(t, logical, secondSession)}
	runtime, err := newRuntime(store, []Worker{first}, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}

	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	runDone := make(chan error, 1)
	go func() { runDone <- runtime.Run(runCtx) }()
	<-firstSession.syncStarted
	// In production the epoch-reset transaction updates the durable checkpoint
	// before configuration offers the replacement worker. Model that boundary
	// explicitly: ReconcileWorkers owns goroutine replacement, not storage.
	store.replaceCheckpoint(mail.MailboxCheckpoint{LogicalMailbox: logical, Provider: secondMailbox.Provider})

	if err := runtime.ReconcileWorkers(context.Background(), []Worker{second}); err != nil {
		t.Fatalf("ReconcileWorkers(epoch replacement) = %v", err)
	}
	if got := firstSession.closeCalls(); got != 1 {
		t.Fatalf("retired epoch session Close() calls = %d, want 1", got)
	}
	if runtime.worker(first.Key()) != nil || runtime.worker(second.Key()) == nil {
		t.Fatalf("worker set after epoch replacement is wrong")
	}
	select {
	case <-secondSession.syncStarted:
	case <-time.After(time.Second):
		runtime.mu.Lock()
		fatal := runtime.fatal
		runtime.mu.Unlock()
		t.Fatalf("replacement worker did not start: fatal=%v", fatal)
	}
	secondSession.syncRelease <- struct{}{}
	<-secondSession.waitStarted

	if err := runtime.ReconcileWorkers(context.Background(), []Worker{second}); err != nil {
		t.Fatalf("ReconcileWorkers(same desired worker) = %v", err)
	}
	select {
	case <-secondSession.syncStarted:
		t.Fatal("unchanged desired worker started a duplicate sync loop")
	default:
	}

	if err := runtime.ReconcileWorkers(context.Background(), nil); err != nil {
		t.Fatalf("ReconcileWorkers(disable) = %v", err)
	}
	if got := secondSession.closeCalls(); got != 1 {
		t.Fatalf("disabled worker session Close() calls = %d, want 1", got)
	}
	if runtime.worker(second.Key()) != nil {
		t.Fatal("disabled worker remained configured")
	}
	if err := runtime.ReconcileWorkers(context.Background(), nil); err != nil {
		t.Fatalf("ReconcileWorkers(repeated disable) = %v", err)
	}
	if got := secondSession.closeCalls(); got != 1 {
		t.Fatalf("repeated disable Close() calls = %d, want 1", got)
	}

	cancelRun()
	if err := <-runDone; err != nil {
		t.Fatalf("Run() = %v", err)
	}
}

// An enabled Gmail account may expose multiple provider mailboxes for one
// logical mailbox. They must become independent workers while retaining one
// command owner, so a sync in one view and a mutation in another never reach
// the provider concurrently.
func TestRuntimeAcceptsProviderMailboxWorkersSharingOneLogicalOwner(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000009")
	logical := testLogical(t, 12)
	owner := testSessionOwner(t, logical, &scriptedSession{})
	workers := []Worker{
		{Account: account, Mailbox: provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}, Owner: owner},
		{Account: account, Mailbox: provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "SENT", Epoch: 1}}, Owner: owner},
	}
	runtime, err := newRuntime(&memoryProjection{}, workers, nil, Options{})
	if err != nil {
		t.Fatalf("newRuntime(shared logical owner) = %v", err)
	}
	if runtime.worker(workers[0].Key()) == nil || runtime.worker(workers[1].Key()) == nil {
		t.Fatal("shared logical owner did not retain both provider mailbox workers")
	}
}

// The owner is shared with mutation.Service, but remains the only component
// that can enter a Task 4 session. This proves an in-flight sync page and a
// mutation never overlap, and that mutation releases a bounded IDLE wait
// rather than waiting for its maximum renewal period.
func TestSessionOwnerSerializesSyncAndMutationAndPreemptsIDLE(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000004")
	logical := testLogical(t, 9)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	session := newOwnershipSession()
	owner := testSessionOwner(t, logical, session)
	worker := Worker{Account: account, Mailbox: mailbox, Owner: owner}
	runtime, err := newRuntime(&memoryProjection{state: persistedState{Mailbox: mailbox.Provider}}, []Worker{worker}, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}

	syncDone := make(chan error, 1)
	go func() {
		syncDone <- runtime.SyncOnce(context.Background(), worker.Key())
	}()
	<-session.syncStarted
	mutationDone := make(chan error, 1)
	go func() {
		mutationDone <- owner.WithMutation(context.Background(), func(providerSession provider.ProviderSession) error {
			_, err := providerSession.Apply(context.Background(), mutationOwnerOperation(mailbox, "owner-mutation-one"))
			return err
		})
	}()
	close(session.syncRelease)
	if err := <-syncDone; err != nil {
		t.Fatalf("WithSession(sync) = %v", err)
	}
	<-session.applyStarted
	session.applyRelease <- struct{}{}
	if err := <-mutationDone; err != nil {
		t.Fatalf("WithMutation() = %v", err)
	}
	if max := session.maximumActive(); max != 1 {
		t.Fatalf("provider command overlap = %d, want exactly one active command", max)
	}

	waitDone := make(chan error, 1)
	go func() {
		_, _, err := owner.WaitForChange(context.Background(), provider.ChangeRequest{Mailbox: mailbox, Cursor: "after", MaximumWait: time.Minute})
		waitDone <- err
	}()
	<-session.waitStarted
	idleMutationDone := make(chan error, 1)
	go func() {
		idleMutationDone <- owner.WithMutation(context.Background(), func(providerSession provider.ProviderSession) error {
			_, err := providerSession.Apply(context.Background(), mutationOwnerOperation(mailbox, "owner-mutation-two"))
			return err
		})
	}()
	if err := <-waitDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("IDLE wait after mutation = %v, want context.Canceled", err)
	}
	<-session.applyStarted
	session.applyRelease <- struct{}{}
	if err := <-idleMutationDone; err != nil {
		t.Fatalf("WithMutation after IDLE = %v", err)
	}
	if max := session.maximumActive(); max != 1 {
		t.Fatalf("provider command overlap after IDLE = %d, want exactly one active command", max)
	}
}

// The concrete Task 2 adapter must translate one Task 4 page into the exact
// one transaction-shaped projection delta. In particular, a Gmail label
// disappearance is a membership removal, never a content tombstone.
func TestProjectionDeltaMapsProviderPageAndCheckpointTogether(t *testing.T) {
	logical := testLogical(t, 4)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	state := persistedState{
		Mailbox: mailbox.Provider, Logical: logical, Cursor: "before", Revision: 7, ObservedUIDValidity: 17,
		BaselineComplete: true,
	}
	changes := []provider.ProviderMessageChange{
		upsert(mailbox, "9", "1301", "2301", "mapped"),
		{Kind: provider.ChangeMembershipRemoved, Ref: provider.ProviderMessageRef{Mailbox: mailbox, RawID: "8"}},
	}
	delta, err := projectionDelta(checkpointFromFixture(state), "after", 19, true, changes, rawProviderIdentities)
	if err != nil {
		t.Fatalf("projectionDelta() = %v", err)
	}
	if delta.LogicalMailbox != logical || delta.Provider != mailbox.Provider || delta.ExpectedCursor != "before" || delta.ExpectedRevision != 7 || delta.Cursor != "after" || delta.Revision != 8 || delta.ObservedUIDValidity != 19 || !delta.BaselineComplete {
		t.Fatalf("checkpoint delta = %#v, want exact next checkpoint", delta)
	}
	if len(delta.Messages) != 1 || delta.Messages[0].ID != "1301" || len(delta.Memberships) != 1 || delta.Memberships[0].RawID != "9" || len(delta.MembershipRemovals) != 1 || delta.MembershipRemovals[0].RawID != "8" || len(delta.Tombstones) != 0 {
		t.Fatalf("projection changes = %#v, want upsert plus membership removal only", delta)
	}
}

// Task 4 already gives sync the complete normalized envelope. Projection must
// not collapse it into the legacy sender/recipient/body convenience fields on
// its way to the durable transaction.
func TestProjectionDeltaPreservesNormalizedProviderFieldsLosslessly(t *testing.T) {
	logical := testLogical(t, 19)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	sent := time.Date(2026, 8, 11, 11, 12, 13, 0, time.FixedZone("offset", 2*60*60))
	normalized := &provider.NormalizedMessage{
		RFCMessageID:     "<message@example.test>",
		ProviderStableID: "1901",
		ProviderThreadID: "2901",
		InReplyTo:        []string{"<parent@example.test>"},
		References:       []string{"<root@example.test>", "<parent@example.test>"},
		From:             []provider.Address{{DisplayName: "Sender One", Mailbox: "one@example.test"}, {DisplayName: "Sender Two", Mailbox: "two@example.test"}},
		Sender:           &provider.Address{DisplayName: "Envelope Sender", Mailbox: "sender@example.test"},
		ReplyTo:          []provider.Address{{DisplayName: "Reply", Mailbox: "reply@example.test"}},
		To:               []provider.Address{{DisplayName: "To", Mailbox: "to@example.test"}},
		CC:               []provider.Address{{DisplayName: "CC", Mailbox: "cc@example.test"}},
		BCC:              []provider.Address{{DisplayName: "BCC", Mailbox: "bcc@example.test"}},
		Subject:          "lossless subject",
		ReceivedAt:       time.Date(2026, 8, 12, 10, 0, 0, 0, time.UTC),
		SentAt:           &sent,
		Flags:            []provider.MessageFlag{provider.FlagAnswered, provider.FlagSeen},
		Labels:           []provider.ProviderLabel{{ID: "label-1", DisplayName: "Project"}},
		TextBody:         provider.BodyValue{State: provider.BodyMalformed},
		HTMLBody:         provider.BodyValue{State: provider.BodyComplete, Value: "<p>html</p>"},
		Parts:            []provider.PartDescriptor{{Path: "2", Filename: "inline.png", MIMEType: "image/png", Disposition: provider.DispositionInline, ContentID: "<cid@example.test>", DeclaredSize: 42}, {Path: "3", Filename: "attachment.pdf", MIMEType: "application/pdf", Disposition: provider.DispositionAttachment, DeclaredSize: 77}},
	}
	state := persistedState{Mailbox: mailbox.Provider, Logical: logical}
	delta, err := projectionDelta(checkpointFromFixture(state), "after", 1, true, []provider.ProviderMessageChange{{Kind: provider.ChangeUpsert, Ref: provider.ProviderMessageRef{Mailbox: mailbox, RawID: "9"}, Message: normalized}}, rawProviderIdentities)
	if err != nil {
		t.Fatalf("projectionDelta() = %v", err)
	}
	if len(delta.Messages) != 1 || len(delta.Memberships) != 1 {
		t.Fatalf("projection = %#v, want one message and membership", delta)
	}
	message := delta.Messages[0]
	if message.RFCMessageID != normalized.RFCMessageID || !reflect.DeepEqual(message.InReplyTo, normalized.InReplyTo) || !reflect.DeepEqual(message.References, normalized.References) || message.SenderAddress == nil || message.SenderAddress.Mailbox != normalized.Sender.Mailbox || message.SentAt == nil || !message.SentAt.Equal(sent) {
		t.Fatalf("lossless envelope = %#v", message)
	}
	if !reflect.DeepEqual(message.From, []mail.Address{{DisplayName: "Sender One", Mailbox: "one@example.test"}, {DisplayName: "Sender Two", Mailbox: "two@example.test"}}) || !reflect.DeepEqual(message.ReplyTo, []mail.Address{{DisplayName: "Reply", Mailbox: "reply@example.test"}}) || !reflect.DeepEqual(message.To, []mail.Address{{DisplayName: "To", Mailbox: "to@example.test"}}) || !reflect.DeepEqual(message.CC, []mail.Address{{DisplayName: "CC", Mailbox: "cc@example.test"}}) || !reflect.DeepEqual(message.BCC, []mail.Address{{DisplayName: "BCC", Mailbox: "bcc@example.test"}}) {
		t.Fatalf("lossless addresses = %#v", message)
	}
	if message.TextBody != (mail.BodyValue{State: mail.BodyMalformed}) || message.HTMLBody != (mail.BodyValue{State: mail.BodyComplete, Value: "<p>html</p>"}) || len(message.Attachments) != 2 || message.Attachments[0].Disposition != mail.DispositionInline || message.Attachments[0].ContentID != "<cid@example.test>" {
		t.Fatalf("lossless bodies/descriptors = %#v", message)
	}
	membership := delta.Memberships[0]
	if membership.ProviderStableID != "1901" || membership.ProviderThreadID != "2901" || !reflect.DeepEqual(membership.Flags, []mail.MessageFlag{mail.FlagAnswered, mail.FlagSeen}) || !reflect.DeepEqual(membership.Labels, []mail.ProviderLabel{{ID: "label-1", DisplayName: "Project"}}) {
		t.Fatalf("lossless membership metadata = %#v", membership)
	}
}

// Runtime reconfiguration owns the SessionConfig comparison itself. A loader
// may only return durable views; it must not smuggle in already-open owners or
// decide which sessions can be retained.
func TestRuntimeReconfigureReusesExactSessionOwnersAndFencesMutationOnFailure(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000907")
	logicalOne := testLogical(t, 91)
	logicalTwo := testLogical(t, 92)
	logicalThree := testLogical(t, 93)
	base := runtimeProviderView(account, logicalOne, "INBOX", 1, "one@example.test")
	baseShared := runtimeProviderView(account, logicalOne, "ARCHIVE", 1, "one@example.test")
	added := runtimeProviderView(account, logicalTwo, "SENT", 1, "two@example.test")
	changed := base
	changed.Session.IMAPUsername = "changed@example.test"
	changedShared := baseShared
	changedShared.Session.IMAPUsername = "changed@example.test"

	loader := &runtimeProviderViewLoaderFixture{views: []postgres.RuntimeProviderMailboxView{base, baseShared}}
	factory := &countingRuntimeSessionFactory{}
	runtime, err := newRuntimeWithHooks(&memoryProjection{state: persistedState{BaselineComplete: true}}, nil, nil, Options{}, runtimeHooks{
		loadProviderMailboxViews: loader.Load,
		sessionFactory:           factory,
	})
	if err != nil {
		t.Fatal(err)
	}
	runtime.mu.Lock()
	runtime.account = account
	runtime.lifecycleLive = true
	// Admission is open only while the runtime runs (or recovery is blocked).
	runtime.running = true
	runtime.clientAPIReady = true
	runtime.mutationReady = true
	runtime.runCtx = context.Background()
	runtime.mu.Unlock()

	if err := runtime.Reconfigure(context.Background(), account); err != nil {
		t.Fatalf("initial runtime configuration = %v", err)
	}
	firstOwner := runtimeOwnerForLogical(t, runtime.CurrentSessionOwners(), logicalOne)
	if got := len(runtime.CurrentSessionOwners()); got != 1 {
		t.Fatalf("owners for two provider views sharing one logical = %d, want 1", got)
	}
	if got := factory.opensFor(logicalOne); got != 1 {
		t.Fatalf("initial shared-logical session opens = %d, want 1", got)
	}
	if err := runtimeReconfigureStrictReady(runtime); err != nil {
		t.Fatalf("strict readiness after initial configuration = %v", err)
	}
	copyProbe := runtime.CurrentSessionOwners()
	copyProbe[0] = nil
	if got := runtimeOwnerForLogical(t, runtime.CurrentSessionOwners(), logicalOne); got != firstOwner {
		t.Fatal("CurrentSessionOwners exposed its mutable backing slice")
	}
	initialOpens := factory.opensFor(logicalOne)
	loader.Set([]postgres.RuntimeProviderMailboxView{base, baseShared, base}, nil)
	if err := runtime.Reconfigure(context.Background(), account); err == nil {
		t.Fatal("duplicate provider view was accepted")
	}
	if got := factory.opensFor(logicalOne); got != initialOpens {
		t.Fatalf("duplicate provider view opened sessions %d times, want %d", got, initialOpens)
	}
	loader.Set([]postgres.RuntimeProviderMailboxView{base, baseShared}, nil)
	if err := runtime.Reconfigure(context.Background(), account); err != nil {
		t.Fatalf("exact retry after duplicate provider view = %v", err)
	}

	conflictingShared := baseShared
	conflictingShared.Session.IMAPUsername = "conflict@example.test"
	loader.Set([]postgres.RuntimeProviderMailboxView{base, conflictingShared}, nil)
	if err := runtime.Reconfigure(context.Background(), account); err == nil {
		t.Fatal("same logical mailbox with conflicting SessionConfig was accepted")
	}
	if err := runtime.ClientAPIReady(context.Background()); err != nil {
		t.Fatalf("cached-read admission after conflicting config = %v, want available", err)
	}
	if err := runtime.MutationReady(context.Background()); err == nil {
		t.Fatal("mutation admission remained open after conflicting config")
	}
	if err := runtimeReconfigureStrictReady(runtime); err == nil {
		t.Fatal("strict readiness remained open after conflicting config")
	}
	loader.Set([]postgres.RuntimeProviderMailboxView{base, baseShared}, nil)
	if err := runtime.Reconfigure(context.Background(), account); err != nil {
		t.Fatalf("exact retry after conflicting config = %v", err)
	}

	loader.Set([]postgres.RuntimeProviderMailboxView{base, baseShared, added}, nil)
	if err := runtime.Reconfigure(context.Background(), account); err != nil {
		t.Fatalf("add mailbox configuration = %v", err)
	}
	owners := runtime.CurrentSessionOwners()
	if got := runtimeOwnerForLogical(t, owners, logicalOne); got != firstOwner {
		t.Fatal("field-identical SessionConfig did not retain the exact owner pointer")
	}
	if got := factory.opensFor(logicalOne); got != 1 {
		t.Fatalf("unchanged logical reopened %d times, want 1", got)
	}
	if got := factory.opensFor(logicalTwo); got != 1 {
		t.Fatalf("new logical opens = %d, want 1", got)
	}
	secondOwner := runtimeOwnerForLogical(t, owners, logicalTwo)

	factory.RequireClosedBeforeOpen("changed@example.test", factory.sessionFor(t, logicalOne, 0))
	loader.Set([]postgres.RuntimeProviderMailboxView{changed, changedShared, added}, nil)
	if err := runtime.Reconfigure(context.Background(), account); err != nil {
		t.Fatalf("changed logical configuration = %v", err)
	}
	owners = runtime.CurrentSessionOwners()
	if got := runtimeOwnerForLogical(t, owners, logicalOne); got == firstOwner {
		t.Fatal("changed SessionConfig retained its stale owner")
	}
	if got := runtimeOwnerForLogical(t, owners, logicalTwo); got != secondOwner {
		t.Fatal("unrelated unchanged logical did not retain its owner")
	}
	if got := factory.opensFor(logicalOne); got != 2 {
		t.Fatalf("changed logical opens = %d, want 2", got)
	}
	if got := factory.opensFor(logicalTwo); got != 1 {
		t.Fatalf("unchanged added logical reopened %d times, want 1", got)
	}
	if got := factory.sessionFor(t, logicalOne, 0).closeCalls(); got != 1 {
		t.Fatalf("replaced owner close calls = %d, want 1", got)
	}

	foreignAccount := testAccount(t, "10000000-0000-4000-8000-000000000908")
	foreign := runtimeProviderView(foreignAccount, logicalThree, "FOREIGN", 1, "foreign@example.test")
	loader.Set([]postgres.RuntimeProviderMailboxView{changed, changedShared, added, foreign}, nil)
	if err := runtime.Reconfigure(context.Background(), account); err == nil {
		t.Fatal("foreign-account provider view was accepted")
	}
	if err := runtime.ClientAPIReady(context.Background()); err != nil {
		t.Fatalf("cached-read admission after foreign view rejection = %v, want available", err)
	}
	if err := runtime.MutationReady(context.Background()); err == nil {
		t.Fatal("mutation admission remained open after foreign view rejection")
	}
	if err := runtimeReconfigureStrictReady(runtime); err == nil {
		t.Fatal("strict readiness remained open after foreign view rejection")
	}
	loader.Set([]postgres.RuntimeProviderMailboxView{changed, changedShared, added}, nil)
	if err := runtime.Reconfigure(context.Background(), account); err != nil {
		t.Fatalf("exact retry after foreign view rejection = %v", err)
	}
	zeroLogical := runtimeProviderView(account, identity.LogicalMailboxID{}, "ZERO", 1, "zero@example.test")
	loader.Set([]postgres.RuntimeProviderMailboxView{changed, changedShared, added, zeroLogical}, nil)
	if err := runtime.Reconfigure(context.Background(), account); err == nil {
		t.Fatal("zero logical provider view was accepted")
	}
	if err := runtime.ClientAPIReady(context.Background()); err != nil {
		t.Fatalf("cached-read admission after zero logical rejection = %v, want available", err)
	}
	if err := runtime.MutationReady(context.Background()); err == nil {
		t.Fatal("mutation admission remained open after zero logical rejection")
	}
	if err := runtimeReconfigureStrictReady(runtime); err == nil {
		t.Fatal("strict readiness remained open after zero logical rejection")
	}
	loader.Set([]postgres.RuntimeProviderMailboxView{changed, changedShared, added}, nil)
	if err := runtime.Reconfigure(context.Background(), account); err != nil {
		t.Fatalf("exact retry after zero logical rejection = %v", err)
	}

	changedAgain := changed
	changedAgain.Session.IMAPUsername = "changed-again@example.test"
	changedAgainShared := changedShared
	changedAgainShared.Session.IMAPUsername = "changed-again@example.test"
	failing := runtimeProviderView(account, logicalThree, "FAIL", 1, "open-failure@example.test")
	factory.FailUsername("open-failure@example.test")
	loader.Set([]postgres.RuntimeProviderMailboxView{changedAgain, changedAgainShared, added, failing}, nil)
	if err := runtime.Reconfigure(context.Background(), account); err == nil {
		t.Fatal("changed/new session open failure succeeded")
	}
	if got := factory.sessionFor(t, logicalOne, 1).closeCalls(); got != 1 {
		t.Fatalf("old changed owner close calls after new-open failure = %d, want 1", got)
	}
	if got := factory.sessionFor(t, logicalOne, 2).closeCalls(); got != 1 {
		t.Fatalf("partially opened replacement close calls = %d, want 1", got)
	}
	failureOwners := runtime.CurrentSessionOwners()
	if runtimeHasOwner(failureOwners, logicalOne) || runtimeHasOwner(failureOwners, logicalThree) {
		t.Fatal("failed reconfiguration published a stale or partially opened owner")
	}
	if got := runtimeOwnerForLogical(t, failureOwners, logicalTwo); got != secondOwner {
		t.Fatal("failed reconfiguration did not retain the unrelated exact owner")
	}
	if err := runtime.ClientAPIReady(context.Background()); err != nil {
		t.Fatalf("cached-read admission after session open failure = %v, want available", err)
	}
	if err := runtime.MutationReady(context.Background()); err == nil {
		t.Fatal("mutation admission remained open after session open failure")
	}
	if err := runtimeReconfigureStrictReady(runtime); err == nil {
		t.Fatal("strict readiness remained open after session open failure")
	}
	factory.FailUsername("")
	loader.Set([]postgres.RuntimeProviderMailboxView{changedAgain, changedAgainShared, added}, nil)
	if err := runtime.Reconfigure(context.Background(), account); err != nil {
		t.Fatalf("exact retry after session open failure = %v", err)
	}
	if err := runtime.MutationReady(context.Background()); err != nil {
		t.Fatalf("mutation admission after session-open retry = %v", err)
	}
	loader.Set([]postgres.RuntimeProviderMailboxView{changedAgain, changedAgainShared}, nil)
	if err := runtime.Reconfigure(context.Background(), account); err != nil {
		t.Fatalf("remove logical configuration = %v", err)
	}
	if runtimeHasOwner(runtime.CurrentSessionOwners(), logicalTwo) {
		t.Fatal("removed logical owner remained current")
	}
	if got := factory.sessionFor(t, logicalTwo, 0).closeCalls(); got != 1 {
		t.Fatalf("removed owner close calls = %d, want 1", got)
	}

	loader.Set(nil, errors.New("durable provider view reload unavailable"))
	if err := runtime.Reconfigure(context.Background(), account); err == nil {
		t.Fatal("reload failure succeeded")
	}
	if err := runtime.ClientAPIReady(context.Background()); err != nil {
		t.Fatalf("cached-read admission after reload failure = %v, want available", err)
	}
	if err := runtime.MutationReady(context.Background()); err == nil {
		t.Fatal("mutation admission remained open after reload failure")
	}
	if err := runtimeReconfigureStrictReady(runtime); err == nil {
		t.Fatal("strict readiness remained open after durable-view load failure")
	}

	loader.Set([]postgres.RuntimeProviderMailboxView{changedAgain, changedAgainShared}, nil)
	if err := runtime.Reconfigure(context.Background(), account); err != nil {
		t.Fatalf("exact retry after reload failure = %v", err)
	}
	if err := runtime.MutationReady(context.Background()); err != nil {
		t.Fatalf("mutation admission after exact retry = %v", err)
	}
	if err := runtimeReconfigureStrictReady(runtime); err != nil {
		t.Fatalf("strict readiness after exact retry = %v", err)
	}
}

// A shutdown may race after ReconcileWorkers has installed its exact durable
// snapshot but before Reconfigure publishes its configuration state. That
// final commit must observe the live lifecycle again rather than resurrecting
// ClientAPI admission after Run has already torn it down.
func TestRuntimeReconfigureDoesNotPublishAfterLifecycleExit(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000909")
	logical := testLogical(t, 94)
	view := runtimeProviderView(account, logical, "INBOX", 1, "race@example.test")
	loader := &runtimeProviderViewLoaderFixture{views: []postgres.RuntimeProviderMailboxView{view}}
	factory := &countingRuntimeSessionFactory{}
	stopAtPublish := false
	var runtime *Runtime
	var err error
	runtime, err = newRuntimeWithHooks(&memoryProjection{state: persistedState{BaselineComplete: true}}, nil, nil, Options{}, runtimeHooks{
		loadProviderMailboxViews: loader.Load,
		sessionFactory:           factory,
		beforeReconfigurePublish: func() {
			if !stopAtPublish {
				return
			}
			runtime.mu.Lock()
			runtime.lifecycleLive = false
			runtime.running = false
			runtime.stopping = false
			runtime.runCtx = nil
			runtime.clientAPIReady = false
			runtime.mutationReady = false
			runtime.configCurrent = false
			runtime.mu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	runtime.mu.Lock()
	runtime.account = account
	runtime.lifecycleLive = true
	// Admission is open only while the runtime runs (or recovery is blocked).
	runtime.running = true
	runtime.clientAPIReady = true
	runtime.mutationReady = true
	runtime.runCtx = context.Background()
	runtime.mu.Unlock()
	if err := runtime.Reconfigure(context.Background(), account); err != nil {
		t.Fatalf("initial reconfiguration = %v", err)
	}

	stopAtPublish = true
	if err := runtime.Reconfigure(context.Background(), account); err == nil {
		t.Fatal("reconfiguration published after lifecycle exit")
	}
	runtime.mu.Lock()
	configCurrent := runtime.configCurrent
	mutationReady := runtime.mutationReady
	clientAPIReady := runtime.clientAPIReady
	runtime.mu.Unlock()
	if configCurrent || mutationReady || clientAPIReady {
		t.Fatalf("lifecycle exit resurrected configuration/admission: configCurrent=%v mutationReady=%v clientAPIReady=%v", configCurrent, mutationReady, clientAPIReady)
	}
}

type runtimeProviderViewLoaderFixture struct {
	mu    sync.Mutex
	views []postgres.RuntimeProviderMailboxView
	err   error
}

func (loader *runtimeProviderViewLoaderFixture) Load(context.Context, identity.AccountID) ([]postgres.RuntimeProviderMailboxView, error) {
	loader.mu.Lock()
	defer loader.mu.Unlock()
	return append([]postgres.RuntimeProviderMailboxView(nil), loader.views...), loader.err
}

func (loader *runtimeProviderViewLoaderFixture) Set(views []postgres.RuntimeProviderMailboxView, err error) {
	loader.mu.Lock()
	loader.views, loader.err = append([]postgres.RuntimeProviderMailboxView(nil), views...), err
	loader.mu.Unlock()
}

type countingRuntimeSessionFactory struct {
	mu                  sync.Mutex
	opens               []provider.SessionConfig
	sessions            map[identity.LogicalMailboxID][]*ownershipSession
	failUser            string
	mustCloseBeforeOpen map[string]*ownershipSession
}

func (factory *countingRuntimeSessionFactory) Open(_ context.Context, config provider.SessionConfig, _ host.SecretStore) (provider.ProviderSession, error) {
	factory.mu.Lock()
	defer factory.mu.Unlock()
	factory.opens = append(factory.opens, config)
	if owner := factory.mustCloseBeforeOpen[config.IMAPUsername]; owner != nil && owner.closeCalls() == 0 {
		return nil, errors.New("replacement session opened before retired owner closed")
	}
	if config.IMAPUsername == factory.failUser && factory.failUser != "" {
		return nil, errors.New("scripted session open failure")
	}
	session := newOwnershipSession()
	if factory.sessions == nil {
		factory.sessions = make(map[identity.LogicalMailboxID][]*ownershipSession)
	}
	factory.sessions[config.Logical] = append(factory.sessions[config.Logical], session)
	return session, nil
}

func (factory *countingRuntimeSessionFactory) FailUsername(username string) {
	factory.mu.Lock()
	factory.failUser = username
	factory.mu.Unlock()
}

func (factory *countingRuntimeSessionFactory) RequireClosedBeforeOpen(username string, owner *ownershipSession) {
	factory.mu.Lock()
	if factory.mustCloseBeforeOpen == nil {
		factory.mustCloseBeforeOpen = make(map[string]*ownershipSession)
	}
	factory.mustCloseBeforeOpen[username] = owner
	factory.mu.Unlock()
}

func (factory *countingRuntimeSessionFactory) opensFor(logical identity.LogicalMailboxID) int {
	factory.mu.Lock()
	defer factory.mu.Unlock()
	count := 0
	for _, config := range factory.opens {
		if config.Logical == logical {
			count++
		}
	}
	return count
}

func (factory *countingRuntimeSessionFactory) sessionFor(t *testing.T, logical identity.LogicalMailboxID, index int) *ownershipSession {
	t.Helper()
	factory.mu.Lock()
	defer factory.mu.Unlock()
	if index < 0 || index >= len(factory.sessions[logical]) {
		t.Fatalf("missing provider session %d for logical %x", index, logical[:4])
	}
	return factory.sessions[logical][index]
}

func runtimeProviderView(account identity.AccountID, logical identity.LogicalMailboxID, providerMailbox string, epoch uint64, username string) postgres.RuntimeProviderMailboxView {
	return postgres.RuntimeProviderMailboxView{
		Account:         account,
		ProviderMailbox: provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: providerMailbox, Epoch: epoch}},
		Session: provider.SessionConfig{
			Account: account, Logical: logical, Provider: provider.ProviderGmail,
			IMAPUsername: username, SMTPUsername: username,
		},
	}
}

func runtimeOwnerForLogical(t *testing.T, owners []*SessionOwner, logical identity.LogicalMailboxID) *SessionOwner {
	t.Helper()
	for _, owner := range owners {
		if owner != nil && owner.LogicalMailbox() == logical {
			return owner
		}
	}
	t.Fatalf("missing session owner for logical %x", logical[:4])
	return nil
}

func runtimeHasOwner(owners []*SessionOwner, logical identity.LogicalMailboxID) bool {
	for _, owner := range owners {
		if owner != nil && owner.LogicalMailbox() == logical {
			return true
		}
	}
	return false
}

func runtimeReconfigureStrictReady(runtime *Runtime) error {
	runtime.mu.Lock()
	wasRunning := runtime.running
	runtime.running = true
	runtime.mu.Unlock()
	err := runtime.Ready(context.Background())
	runtime.mu.Lock()
	runtime.running = wasRunning
	runtime.mu.Unlock()
	return err
}

func testAccount(t *testing.T, value string) identity.AccountID {
	t.Helper()
	account, err := identity.ParseAccountID(value)
	if err != nil {
		t.Fatal(err)
	}
	return account
}

func testLogical(t *testing.T, value byte) identity.LogicalMailboxID {
	t.Helper()
	bytes := make([]byte, 32)
	for index := range bytes {
		bytes[index] = value
	}
	logical, err := identity.NewLogicalMailboxID(bytes)
	if err != nil {
		t.Fatal(err)
	}
	return logical
}

func testSessionOwner(t *testing.T, logical identity.LogicalMailboxID, session provider.ProviderSession) *SessionOwner {
	t.Helper()
	owner, err := NewSessionOwner(logical, session)
	if err != nil {
		t.Fatal(err)
	}
	return owner
}

func upsert(mailbox provider.MailboxRef, rawID, messageID, threadID, subject string) provider.ProviderMessageChange {
	return provider.ProviderMessageChange{
		Kind: provider.ChangeUpsert,
		Ref:  provider.ProviderMessageRef{Mailbox: mailbox, RawID: rawID},
		Message: &provider.NormalizedMessage{
			ProviderStableID: messageID,
			ProviderThreadID: threadID,
			From:             []provider.Address{{Mailbox: "sender@example.test"}},
			To:               []provider.Address{{Mailbox: "recipient@example.test"}},
			Subject:          subject,
			ReceivedAt:       time.Date(2026, 8, 12, 10, 0, 0, 0, time.UTC),
			TextBody:         provider.BodyValue{State: provider.BodyComplete, Value: subject + " body"},
			HTMLBody:         provider.BodyValue{State: provider.BodyAbsent},
		},
	}
}

func mutationOwnerOperation(mailbox provider.MailboxRef, id string) provider.Operation {
	return provider.Operation{ID: id, Kind: provider.OperationSetFlags, SetFlags: &provider.SetFlagsOperation{
		Ref: provider.ProviderMessageRef{Mailbox: mailbox, RawID: "42"}, Add: []provider.MessageFlag{provider.FlagSeen},
	}}
}

type memoryProjection struct {
	mu                  sync.Mutex
	state               persistedState
	publicationRevision uint64
	publications        []mail.CommittedProjection
	published           map[uint64]bool
	drafts              map[mail.DraftID]mail.Draft
	draftReadErr        error
	draftReadOverrides  []mail.Draft
	// knownLoads counts the membership reads reconciles asked for.
	knownLoads int
}

type multiCheckpointStore struct {
	*memoryProjection
	mu            sync.Mutex
	states        map[string]mail.MailboxCheckpoint
	known         map[string][]string
	lastErrorTags map[string]vocabulary.ErrorTag
}

func (store *multiCheckpointStore) lastErrorTag(providerID string) vocabulary.ErrorTag {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.lastErrorTags[providerID]
}

func newMultiCheckpointStore(views ...provider.MailboxRef) *multiCheckpointStore {
	states := make(map[string]mail.MailboxCheckpoint, len(views))
	for _, view := range views {
		states[view.Provider.ID] = mail.MailboxCheckpoint{
			LogicalMailbox:      view.Logical,
			Provider:            view.Provider,
			ObservedUIDValidity: 17,
		}
	}
	return &multiCheckpointStore{memoryProjection: &memoryProjection{}, states: states}
}

func (store *multiCheckpointStore) Load(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, providerID string) (mail.MailboxCheckpoint, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	state, ok := store.states[providerID]
	if !ok {
		return mail.MailboxCheckpoint{}, mail.ErrNotFound
	}
	return state, nil
}

func (store *multiCheckpointStore) KnownRawIDs(_ context.Context, _ identity.AccountID, state mail.MailboxCheckpoint) ([]string, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	return append([]string(nil), store.known[state.Provider.ID]...), nil
}

func (store *multiCheckpointStore) Commit(_ context.Context, account identity.AccountID, expected, state mail.MailboxCheckpoint, changes []provider.ProviderMessageChange, _ providerIdentityScope) (mail.CommittedProjection, error) {
	if len(changes) == 0 {
		return mail.CommittedProjection{}, errors.New("test projection requires a nonempty page")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	current, ok := store.states[state.Provider.ID]
	if !ok || current.Revision != expected.Revision || current.Cursor != expected.Cursor || state.Revision != expected.Revision+1 {
		return mail.CommittedProjection{}, errors.New("multi-checkpoint revision did not advance once")
	}
	store.states[state.Provider.ID] = state
	return mail.CommittedProjection{Account: account, Revision: state.Revision, Cursor: state.Cursor}, nil
}

func (store *multiCheckpointStore) RecordFailure(_ context.Context, _ identity.AccountID, expected mail.MailboxCheckpoint, failureCount uint32, nextAttemptAt *time.Time, blockedErrorTag, lastErrorTag vocabulary.ErrorTag) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	current, ok := store.states[expected.Provider.ID]
	if !ok || current.Revision != expected.Revision || current.Cursor != expected.Cursor || current.FailureCount != expected.FailureCount {
		return errors.New("multi-checkpoint failure did not use durable state")
	}
	current.FailureCount = failureCount
	current.NextAttemptAt = cloneTime(nextAttemptAt)
	current.BlockedErrorTag = blockedErrorTag
	if store.lastErrorTags == nil {
		store.lastErrorTags = make(map[string]vocabulary.ErrorTag)
	}
	store.lastErrorTags[expected.Provider.ID] = lastErrorTag
	store.states[expected.Provider.ID] = current
	return nil
}

type baselineFairnessSession struct {
	scriptedSession
	mu                sync.Mutex
	failed            bool
	baselineSucceeded chan struct{}
	waitStarted       chan struct{}
}

func newBaselineFairnessSession() *baselineFairnessSession {
	return &baselineFairnessSession{
		baselineSucceeded: make(chan struct{}, 2),
		waitStarted:       make(chan struct{}, 1),
	}
}

func (session *baselineFairnessSession) Synchronize(ctx context.Context, request provider.SyncRequest) (provider.SyncPage, error) {
	session.mu.Lock()
	if !session.failed {
		session.failed = true
		session.mu.Unlock()
		return provider.SyncPage{}, provider.NewError(provider.TagUnavailable, provider.RetrySafe, 0, errors.New("deterministic baseline failure"))
	}
	session.mu.Unlock()
	select {
	case <-ctx.Done():
		return provider.SyncPage{}, ctx.Err()
	default:
	}
	session.baselineSucceeded <- struct{}{}
	return provider.SyncPage{
		Mailbox:             request.Mailbox,
		ObservedUIDValidity: 17,
		NextCursor:          provider.ProviderCursor("baseline-" + request.Mailbox.Provider.ID),
		Changes:             []provider.ProviderMessageChange{upsert(request.Mailbox, "1", "1001", "2001", request.Mailbox.Provider.ID)},
	}, nil
}

func (session *baselineFairnessSession) WaitForChange(ctx context.Context, request provider.ChangeRequest) (provider.ChangeSignal, error) {
	select {
	case session.waitStarted <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return provider.ChangeSignal{}, ctx.Err()
}

type recordingRecovery struct {
	mu        sync.Mutex
	calls     int
	onRecover func()
}

type wakeableRecovery struct {
	blocked chan struct{}
	allowed chan struct{}
	once    sync.Once
	mu      sync.Mutex
	calls   int
}

func newWakeableRecovery() *wakeableRecovery {
	return &wakeableRecovery{blocked: make(chan struct{}), allowed: make(chan struct{})}
}

func (recovery *wakeableRecovery) Recover(context.Context) error {
	recovery.mu.Lock()
	recovery.calls++
	recovery.mu.Unlock()
	select {
	case <-recovery.allowed:
		return nil
	default:
		recovery.once.Do(func() { close(recovery.blocked) })
		return mutation.ErrRecoveryBlocked
	}
}

func (recovery *wakeableRecovery) RecoverDraft(ctx context.Context, _ mail.DraftID) error {
	return recovery.Recover(ctx)
}

func (recovery *wakeableRecovery) Allow() { close(recovery.allowed) }

func (recovery *wakeableRecovery) CallCount() int {
	recovery.mu.Lock()
	defer recovery.mu.Unlock()
	return recovery.calls
}

type sequencedBlockedRecovery struct {
	mu          sync.Mutex
	calls       int
	blockedPass int
	called      chan struct{}
	// holdPass, when set, makes that pass wait for release before returning.
	holdPass int
	release  chan struct{}
}

func newSequencedBlockedRecovery(blockedPass int) *sequencedBlockedRecovery {
	return &sequencedBlockedRecovery{blockedPass: blockedPass, called: make(chan struct{}, 8)}
}

func (recovery *sequencedBlockedRecovery) Recover(context.Context) error {
	recovery.mu.Lock()
	recovery.calls++
	calls := recovery.calls
	recovery.mu.Unlock()
	recovery.called <- struct{}{}
	if calls == recovery.holdPass {
		<-recovery.release
	}
	if calls <= recovery.blockedPass {
		return mutation.ErrRecoveryBlocked
	}
	return nil
}

func (recovery *sequencedBlockedRecovery) RecoverDraft(ctx context.Context, _ mail.DraftID) error {
	return recovery.Recover(ctx)
}

func (recovery *sequencedBlockedRecovery) CallCount() int {
	recovery.mu.Lock()
	defer recovery.mu.Unlock()
	return recovery.calls
}

func (recovery *sequencedBlockedRecovery) WaitForCalls(t *testing.T, want int) {
	t.Helper()
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	for recovery.CallCount() < want {
		select {
		case <-recovery.called:
		case <-deadline.C:
			t.Fatalf("recovery calls = %d, want at least %d", recovery.CallCount(), want)
		}
	}
}

func waitForRuntimeMutationReady(t *testing.T, runtime *Runtime) {
	t.Helper()
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	for {
		if err := runtime.MutationReady(context.Background()); err == nil {
			return
		}
		select {
		case <-deadline.C:
			t.Fatal("MutationReady() did not become available after recovery admission state publication")
		default:
			time.Sleep(time.Millisecond)
		}
	}
}

func waitForRuntimeClientAPIReady(t *testing.T, runtime *Runtime) {
	t.Helper()
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		if err := runtime.ClientAPIReady(context.Background()); err == nil {
			return
		}
		select {
		case <-deadline.C:
			t.Fatal("ClientAPIReady() did not publish after recovery completed")
		case <-ticker.C:
		}
	}
}

func (recovery *recordingRecovery) Recover(context.Context) error {
	recovery.mu.Lock()
	recovery.calls++
	onRecover := recovery.onRecover
	recovery.mu.Unlock()
	if onRecover != nil {
		onRecover()
	}
	return nil
}

func (recovery *recordingRecovery) RecoverDraft(ctx context.Context, _ mail.DraftID) error {
	return recovery.Recover(ctx)
}

func (recovery *recordingRecovery) completed() bool {
	recovery.mu.Lock()
	defer recovery.mu.Unlock()
	return recovery.calls > 0
}

// EnsureDraftCleanup is a runtime-owned handoff: it runs the existing
// supervisor rather than inventing a second draft-delete algorithm. These
// owners pin its target-first, context-aware admission behavior.
func TestRuntimeEnsureDraftCleanupTargetsReleasedDraftWithoutRestart(t *testing.T) {
	account := testAccount(t, "50000000-0000-4000-8000-000000000077")
	clean := func(id mail.DraftID, state mail.DraftSyncState) mail.Draft {
		return mail.Draft{ID: id, Revision: 5, UpdatedAt: time.Now().UTC(), SyncState: state}
	}
	t.Run("already clean skips unrelated blocked recovery", func(t *testing.T) {
		store := &memoryProjection{drafts: map[mail.DraftID]mail.Draft{"clean": clean("clean", mail.DraftAppended)}}
		recovery := &draftCleanupRecovery{err: mutation.ErrRecoveryBlocked}
		runtime := newDraftCleanupRuntime(t, account, store, recovery)
		if err := runtime.EnsureDraftCleanup(context.Background(), account, "clean", mutation.DraftCleanupAppliedTerminal); err != nil {
			t.Fatalf("EnsureDraftCleanup(clean) = %v", err)
		}
		if recovery.callCount() != 0 {
			t.Fatalf("already-clean draft invoked unrelated recovery %d times", recovery.callCount())
		}
	})
	t.Run("substituted draft identity fails closed on either read", func(t *testing.T) {
		t.Run("before recovery", func(t *testing.T) {
			store := &memoryProjection{drafts: map[mail.DraftID]mail.Draft{"target": clean("target", mail.DraftAppended)}, draftReadOverrides: []mail.Draft{clean("other", mail.DraftAppended)}}
			recovery := &draftCleanupRecovery{}
			runtime := newDraftCleanupRuntime(t, account, store, recovery)
			if err := runtime.EnsureDraftCleanup(context.Background(), account, "target", mutation.DraftCleanupAppliedTerminal); !errors.Is(err, mutation.ErrConflict) {
				t.Fatalf("substituted first draft read = %v; want conflict", err)
			}
			if recovery.callCount() != 0 {
				t.Fatalf("substituted first draft read invoked recovery %d times", recovery.callCount())
			}
		})
		t.Run("after recovery", func(t *testing.T) {
			pending := clean("target", mail.DraftDeletePending)
			store := &memoryProjection{
				drafts:             map[mail.DraftID]mail.Draft{"target": pending},
				draftReadOverrides: []mail.Draft{pending, clean("other", mail.DraftDeleted)},
			}
			recovery := &draftCleanupRecovery{}
			runtime := newDraftCleanupRuntime(t, account, store, recovery)
			if err := runtime.EnsureDraftCleanup(context.Background(), account, "target", mutation.DraftCleanupAppliedTerminal); !errors.Is(err, mutation.ErrConflict) {
				t.Fatalf("substituted post-recovery draft read = %v; want conflict", err)
			}
			if recovery.callCount() != 1 {
				t.Fatalf("substituted post-recovery draft read calls = %d; want 1", recovery.callCount())
			}
		})
	})
	t.Run("pending target reports reconciliation after blocked pass", func(t *testing.T) {
		store := &memoryProjection{drafts: map[mail.DraftID]mail.Draft{"pending": clean("pending", mail.DraftDeletePending)}}
		recovery := &draftCleanupRecovery{err: mutation.ErrRecoveryBlocked}
		runtime := newDraftCleanupRuntime(t, account, store, recovery)
		if err := runtime.EnsureDraftCleanup(context.Background(), account, "pending", mutation.DraftCleanupAppliedTerminal); !errors.Is(err, mutation.ErrReconciliationRequired) {
			t.Fatalf("EnsureDraftCleanup(pending) = %v; want reconciliation-required", err)
		}
		if recovery.callCount() != 1 {
			t.Fatalf("pending target recovery calls = %d; want 1", recovery.callCount())
		}
	})
	t.Run("full recovery releases exact pending target", func(t *testing.T) {
		store := &memoryProjection{drafts: map[mail.DraftID]mail.Draft{"released": clean("released", mail.DraftDeletePending)}}
		recovery := &draftCleanupRecovery{onRecover: func() { store.replaceDraft(clean("released", mail.DraftDeleted)) }}
		runtime := newDraftCleanupRuntime(t, account, store, recovery)
		if err := runtime.EnsureDraftCleanup(context.Background(), account, "released", mutation.DraftCleanupAppliedTerminal); err != nil {
			t.Fatalf("EnsureDraftCleanup(released) = %v", err)
		}
	})
	t.Run("provider-generation rebind absence releases replacement to local", func(t *testing.T) {
		// A replacement save whose retained provider generation rolled over is
		// released by its terminal signed child. Authoritative recovery can then
		// prove the exact new Message-ID absent and safely return the composition
		// to Local. That is a completed cleanup result: exact Apply replay must be
		// able to aggregate its already-terminal child without provider reissue.
		store := &memoryProjection{drafts: map[mail.DraftID]mail.Draft{"rebound-local": clean("rebound-local", mail.DraftReconciling)}}
		// Supervisor performs the safe rebind transition then reports the
		// observation conflict that caused it. Runtime must inspect the durable
		// target state before propagating that recovery error.
		recovery := &draftCleanupRecovery{err: mutation.ErrConflict, onRecover: func() { store.replaceDraft(clean("rebound-local", mail.DraftLocal)) }}
		runtime := newDraftCleanupRuntime(t, account, store, recovery)
		if err := runtime.EnsureDraftCleanup(context.Background(), account, "rebound-local", mutation.DraftCleanupProviderEpochRebind); err != nil {
			t.Fatalf("EnsureDraftCleanup(rebound-local) = %v; want completed Local rebind", err)
		}
		if recovery.callCount() != 1 {
			t.Fatalf("Local rebind recovery calls = %d; want 1", recovery.callCount())
		}
	})
	t.Run("ordinary cleanup never treats local as terminal", func(t *testing.T) {
		store := &memoryProjection{drafts: map[mail.DraftID]mail.Draft{"ordinary-local": clean("ordinary-local", mail.DraftLocal)}}
		recovery := &draftCleanupRecovery{}
		runtime := newDraftCleanupRuntime(t, account, store, recovery)
		if err := runtime.EnsureDraftCleanup(context.Background(), account, "ordinary-local", mutation.DraftCleanupAppliedTerminal); !errors.Is(err, mutation.ErrReconciliationRequired) {
			t.Fatalf("EnsureDraftCleanup(ordinary local) = %v; want reconciliation-required", err)
		}
		if recovery.callCount() != 0 {
			t.Fatalf("ordinary Local cleanup invoked recovery %d times", recovery.callCount())
		}
	})
	t.Run("missing and foreign targets fail closed", func(t *testing.T) {
		store := &memoryProjection{drafts: map[mail.DraftID]mail.Draft{}}
		recovery := &draftCleanupRecovery{}
		runtime := newDraftCleanupRuntime(t, account, store, recovery)
		if err := runtime.EnsureDraftCleanup(context.Background(), account, "missing", mutation.DraftCleanupAppliedTerminal); !errors.Is(err, mutation.ErrConflict) {
			t.Fatalf("missing target = %v; want conflict", err)
		}
		foreign := testAccount(t, "50000000-0000-4000-8000-000000000078")
		if err := runtime.EnsureDraftCleanup(context.Background(), foreign, "missing", mutation.DraftCleanupAppliedTerminal); !errors.Is(err, mutation.ErrConflict) {
			t.Fatalf("foreign target = %v; want conflict", err)
		}
	})
}

func TestRuntimeEnsureDraftCleanupSerializesAndHonorsCancelledWaiters(t *testing.T) {
	account := testAccount(t, "50000000-0000-4000-8000-000000000079")
	store := &memoryProjection{drafts: map[mail.DraftID]mail.Draft{"pending": {ID: "pending", Revision: 5, UpdatedAt: time.Now().UTC(), SyncState: mail.DraftDeletePending}}}
	recovery := &draftCleanupRecovery{started: make(chan struct{}, 1), release: make(chan struct{}), onRecover: func() {
		store.replaceDraft(mail.Draft{ID: "pending", Revision: 5, UpdatedAt: time.Now().UTC(), SyncState: mail.DraftDeleted})
	}}
	runtime := newDraftCleanupRuntime(t, account, store, recovery)
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- runtime.EnsureDraftCleanup(context.Background(), account, "pending", mutation.DraftCleanupAppliedTerminal)
	}()
	<-recovery.started
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := runtime.EnsureDraftCleanup(ctx, account, "pending", mutation.DraftCleanupAppliedTerminal); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled cleanup waiter = %v; want context cancellation", err)
	}
	if recovery.callCount() != 1 {
		t.Fatalf("cancelled waiter entered recovery lane: %d calls", recovery.callCount())
	}
	close(recovery.release)
	if err := <-firstDone; err != nil {
		t.Fatalf("first cleanup = %v", err)
	}
}

// Cleanup is released by a terminal signed child, but unrelated signed
// children may still be inside their provider callback. Target cleanup must
// not invoke startup's account-wide recovery scan: that scan is allowed to
// convert provider-started rows to reconciling, which can discard the direct
// finalizer's definitive result. The narrow recovery method owns only the
// target generic draft lifecycle.
func TestRuntimeEnsureDraftCleanupLeavesConcurrentUnrelatedProviderStartUntouched(t *testing.T) {
	account := testAccount(t, "50000000-0000-4000-8000-000000000080")
	target := mail.Draft{ID: "target", Revision: 5, UpdatedAt: time.Now().UTC(), SyncState: mail.DraftDeletePending}
	store := &memoryProjection{drafts: map[mail.DraftID]mail.Draft{target.ID: target}}
	recovery := &targetedCleanupRecovery{store: store, unrelatedProviderStarted: true}
	runtime := newDraftCleanupRuntime(t, account, store, recovery)
	if err := runtime.EnsureDraftCleanup(context.Background(), account, target.ID, mutation.DraftCleanupAppliedTerminal); err != nil {
		t.Fatalf("EnsureDraftCleanup(target) = %v; want exact cleanup success", err)
	}
	if recovery.globalRecoverCalls != 0 || recovery.targetedRecoverCalls != 1 {
		t.Fatalf("cleanup recovery calls global/targeted = %d/%d; want 0/1", recovery.globalRecoverCalls, recovery.targetedRecoverCalls)
	}
	if !recovery.unrelatedProviderStarted || recovery.unrelatedDirectFinalizeLost {
		t.Fatalf("unrelated provider-started child was changed by target cleanup: %#v", recovery)
	}
}

func newDraftCleanupRuntime(t *testing.T, account identity.AccountID, store *memoryProjection, recovery Recovery) *Runtime {
	t.Helper()
	runtime, err := newRuntimeWithHooks(store, nil, nil, Options{}, runtimeHooks{recovery: recovery})
	if err != nil {
		t.Fatal(err)
	}
	runtime.account = account
	return runtime
}

type draftCleanupRecovery struct {
	mu        sync.Mutex
	calls     int
	err       error
	onRecover func()
	started   chan struct{}
	release   chan struct{}
}

// targetedCleanupRecovery models the exact production split: global startup
// recovery would touch an unrelated provider-started operation, whereas the
// target-only path finalizes just the released generic draft state.
type targetedCleanupRecovery struct {
	store                       *memoryProjection
	globalRecoverCalls          int
	targetedRecoverCalls        int
	unrelatedProviderStarted    bool
	unrelatedDirectFinalizeLost bool
}

func (recovery *targetedCleanupRecovery) Recover(context.Context) error {
	recovery.globalRecoverCalls++
	if recovery.unrelatedProviderStarted {
		recovery.unrelatedProviderStarted = false
		recovery.unrelatedDirectFinalizeLost = true
	}
	return mutation.ErrRecoveryBlocked
}

// RecoverDraft is deliberately present before Runtime calls it. The RED
// proves EnsureDraftCleanup must select this exact target seam instead of
// Recover's startup-wide operation scan.
func (recovery *targetedCleanupRecovery) RecoverDraft(_ context.Context, draftID mail.DraftID) error {
	recovery.targetedRecoverCalls++
	current, err := recovery.store.ReadDraft(context.Background(), identity.AccountID{}, draftID)
	if err != nil {
		return err
	}
	current.SyncState = mail.DraftDeleted
	recovery.store.replaceDraft(current)
	return nil
}

func (recovery *draftCleanupRecovery) Recover(ctx context.Context) error {
	recovery.mu.Lock()
	recovery.calls++
	onRecover, err, started, release := recovery.onRecover, recovery.err, recovery.started, recovery.release
	recovery.mu.Unlock()
	if started != nil {
		started <- struct{}{}
	}
	if release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if onRecover != nil {
		onRecover()
	}
	return err
}

func (recovery *draftCleanupRecovery) RecoverDraft(ctx context.Context, _ mail.DraftID) error {
	return recovery.Recover(ctx)
}

func (recovery *draftCleanupRecovery) callCount() int {
	recovery.mu.Lock()
	defer recovery.mu.Unlock()
	return recovery.calls
}

// The only currently assembled runtime path is durable recovery. It has no
// caller-supplied semantic operation and therefore cannot issue a provider
// mutation on behalf of an unauthenticated draft command.
func TestRuntimeRecoveryCompletesWithoutDraftCommandDispatcher(t *testing.T) {
	recovery := &recordingRecovery{}
	runtime := &Runtime{recovery: recovery}
	if err := runtime.recoverDurableHeads(context.Background()); err != nil {
		t.Fatalf("recoverDurableHeads() = %v", err)
	}
	if !recovery.completed() || !runtime.recovered {
		t.Fatalf("durable recovery = calls=%d recovered=%t, want one recovered pass", recovery.calls, runtime.recovered)
	}
}

type recordingProcessLock struct {
	mu     sync.Mutex
	held   bool
	active *recordingProcessLease
	// check answers the lease's Check; nil reports the lock held.
	check  func(context.Context) error
	checks int
}

func (lock *recordingProcessLock) checkCount() int {
	lock.mu.Lock()
	defer lock.mu.Unlock()
	return lock.checks
}

func (lock *recordingProcessLock) isHeld() bool {
	lock.mu.Lock()
	defer lock.mu.Unlock()
	return lock.held
}

func (lock *recordingProcessLock) Acquire(context.Context) (processLease, error) {
	lock.mu.Lock()
	defer lock.mu.Unlock()
	if lock.held {
		return nil, ErrAlreadyRunning
	}
	lock.held = true
	lease := &recordingProcessLease{lock: lock, lost: make(chan error, 1)}
	lock.active = lease
	return lease, nil
}

func (lock *recordingProcessLock) Lose(err error) {
	lock.mu.Lock()
	lease := lock.active
	lock.mu.Unlock()
	if lease != nil {
		lease.lose(err)
	}
}

type recordingProcessLease struct {
	lock        *recordingProcessLock
	lost        chan error
	releaseOnce sync.Once
	lossOnce    sync.Once
}

func (lease *recordingProcessLease) Lost() <-chan error { return lease.lost }

func (lease *recordingProcessLease) Check(ctx context.Context) error {
	lease.lock.mu.Lock()
	lease.lock.checks++
	check := lease.lock.check
	lease.lock.mu.Unlock()
	if check == nil {
		return nil
	}
	return check(ctx)
}

func (lease *recordingProcessLease) Release() {
	lease.releaseOnce.Do(func() {
		lease.lock.mu.Lock()
		if lease.lock.active == lease {
			lease.lock.active = nil
			lease.lock.held = false
		}
		lease.lock.mu.Unlock()
		lease.lossOnce.Do(func() { close(lease.lost) })
	})
}

func (lease *recordingProcessLease) lose(err error) {
	if err == nil {
		return
	}
	lease.lossOnce.Do(func() {
		lease.lost <- err
		close(lease.lost)
	})
}

func (store *memoryProjection) Load(context.Context, identity.AccountID, identity.LogicalMailboxID, string) (mail.MailboxCheckpoint, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	return checkpointFromFixture(store.state), nil
}

func (store *memoryProjection) KnownRawIDs(context.Context, identity.AccountID, mail.MailboxCheckpoint) ([]string, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.knownLoads++
	return append([]string(nil), store.state.KnownRawIDs...), nil
}

func (store *memoryProjection) ReadDraft(_ context.Context, _ identity.AccountID, id mail.DraftID) (mail.Draft, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.draftReadErr != nil {
		return mail.Draft{}, store.draftReadErr
	}
	if len(store.draftReadOverrides) > 0 {
		draft := store.draftReadOverrides[0]
		store.draftReadOverrides = store.draftReadOverrides[1:]
		return draft, nil
	}
	draft, found := store.drafts[id]
	if !found {
		return mail.Draft{}, mail.ErrNotFound
	}
	return draft, nil
}

func (store *memoryProjection) replaceDraft(draft mail.Draft) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.drafts == nil {
		store.drafts = make(map[mail.DraftID]mail.Draft)
	}
	store.drafts[draft.ID] = draft
}

func (store *memoryProjection) Commit(_ context.Context, account identity.AccountID, expected, state mail.MailboxCheckpoint, changes []provider.ProviderMessageChange, _ providerIdentityScope) (mail.CommittedProjection, error) {
	if len(changes) == 0 {
		return mail.CommittedProjection{}, errors.New("test projection requires a nonempty page")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	expectedFixture := fixtureFromCheckpoint(expected)
	stateFixture := fixtureFromCheckpoint(state)
	if expectedFixture.Cursor != store.state.Cursor || expectedFixture.Revision != store.state.Revision || stateFixture.Revision != expectedFixture.Revision+1 {
		return mail.CommittedProjection{}, errors.New("revision did not advance once")
	}
	if store.publicationRevision < expectedFixture.Revision {
		store.publicationRevision = expectedFixture.Revision
	}
	store.publicationRevision++
	publication := mail.CommittedProjection{Account: account, Revision: store.publicationRevision, Cursor: stateFixture.Cursor}
	for _, change := range changes {
		switch change.Kind {
		case provider.ChangeUpsert:
			if change.Message == nil {
				return mail.CommittedProjection{}, errors.New("upsert omitted its normalized message")
			}
			publication.Changes = append(publication.Changes, mail.ProjectionChange{LogicalMailbox: stateFixture.Logical, Provider: stateFixture.Mailbox, Kind: mail.ProjectionUpsert, MessageID: mail.MessageID(change.Message.ProviderStableID), ThreadID: mail.ThreadID(change.Message.ProviderThreadID), BaselineSuppressed: !expectedFixture.BaselineComplete})
			known := false
			for _, rawID := range store.state.KnownRawIDs {
				if rawID == change.Ref.RawID {
					known = true
					break
				}
			}
			if !known {
				store.state.KnownRawIDs = append(store.state.KnownRawIDs, change.Ref.RawID)
			}
		case provider.ChangeMembershipRemoved:
			publication.Changes = append(publication.Changes, mail.ProjectionChange{LogicalMailbox: stateFixture.Logical, Provider: stateFixture.Mailbox, Kind: mail.ProjectionMembershipRemoved, BaselineSuppressed: !expectedFixture.BaselineComplete})
			for index, rawID := range store.state.KnownRawIDs {
				if rawID == change.Ref.RawID {
					store.state.KnownRawIDs = append(store.state.KnownRawIDs[:index], store.state.KnownRawIDs[index+1:]...)
					break
				}
			}
		}
	}
	store.state.Cursor = stateFixture.Cursor
	store.state.Revision = stateFixture.Revision
	store.state.Mailbox = stateFixture.Mailbox
	store.state.BaselineComplete = stateFixture.BaselineComplete
	store.state.Logical = stateFixture.Logical
	store.state.ObservedUIDValidity = stateFixture.ObservedUIDValidity
	// Production CommitProviderDelta clears retry/blocked state in the same
	// checkpoint transaction. Keep this deterministic projection double honest.
	store.state.FailureCount = 0
	store.state.NextAttemptAt = nil
	store.state.BlockedErrorTag = ""
	if err := publication.Validate(); err != nil {
		return mail.CommittedProjection{}, err
	}
	if expectedFixture.BaselineComplete {
		store.publications = append(store.publications, clonePublication(publication))
	}
	return publication, nil
}

func (store *memoryProjection) Reset(_ context.Context, account identity.AccountID, state mail.MailboxCheckpoint, _ uint32) (mail.MailboxCheckpoint, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	fixture := fixtureFromCheckpoint(state)
	if store.state.Mailbox != fixture.Mailbox || store.state.Cursor != fixture.Cursor || store.state.Revision != fixture.Revision {
		return mail.MailboxCheckpoint{}, errors.New("reset did not use the durable checkpoint")
	}
	if store.state.Mailbox.Epoch == ^uint64(0) {
		return mail.MailboxCheckpoint{}, mail.ErrConflict
	}
	store.state.Mailbox.Epoch++
	store.state.Cursor = ""
	store.state.Revision = 0
	store.state.BaselineComplete = false
	store.state.KnownRawIDs = nil
	if store.publicationRevision < fixture.Revision {
		store.publicationRevision = fixture.Revision
	}
	store.publicationRevision++
	reset := mail.CommittedProjection{Account: account, Revision: store.publicationRevision, Changes: []mail.ProjectionChange{{LogicalMailbox: fixture.Logical, Provider: store.state.Mailbox, Kind: mail.ProjectionEpochReset}}}
	if err := reset.Validate(); err != nil {
		return mail.MailboxCheckpoint{}, err
	}
	store.publications = append(store.publications, reset)
	return checkpointFromFixture(store.snapshotLocked()), nil
}

func (store *memoryProjection) RecordFailure(_ context.Context, _ identity.AccountID, expected mail.MailboxCheckpoint, failureCount uint32, nextAttemptAt *time.Time, blockedErrorTag, lastErrorTag vocabulary.ErrorTag) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	fixture := fixtureFromCheckpoint(expected)
	if fixture.Mailbox != store.state.Mailbox || fixture.Cursor != store.state.Cursor || fixture.Revision != store.state.Revision || fixture.BaselineComplete != store.state.BaselineComplete || fixture.FailureCount != store.state.FailureCount || !sameTestTime(fixture.NextAttemptAt, store.state.NextAttemptAt) || fixture.BlockedErrorTag != store.state.BlockedErrorTag {
		return errors.New("failure checkpoint did not use durable state")
	}
	store.state.FailureCount = failureCount
	store.state.NextAttemptAt = cloneTime(nextAttemptAt)
	store.state.BlockedErrorTag = blockedErrorTag
	return nil
}

func (store *memoryProjection) PendingPublications(_ context.Context, account identity.AccountID, limit int) ([]mail.CommittedProjection, error) {
	if account.IsZero() || limit < 1 {
		return nil, mail.ErrConflict
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.published == nil {
		store.published = make(map[uint64]bool)
	}
	result := make([]mail.CommittedProjection, 0, limit)
	for _, publication := range store.publications {
		if publication.Account != account || store.published[publication.Revision] {
			continue
		}
		result = append(result, clonePublication(publication))
		if len(result) == limit {
			break
		}
	}
	return result, nil
}

func (store *memoryProjection) AcknowledgePublication(_ context.Context, account identity.AccountID, revision uint64) error {
	if account.IsZero() || revision == 0 {
		return mail.ErrConflict
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.published == nil {
		store.published = make(map[uint64]bool)
	}
	found := false
	for _, publication := range store.publications {
		if publication.Account != account {
			continue
		}
		if publication.Revision < revision && !store.published[publication.Revision] {
			return mail.ErrConflict
		}
		if publication.Revision == revision {
			found = true
		}
	}
	if !found {
		return mail.ErrNotFound
	}
	store.published[revision] = true
	return nil
}

func (store *memoryProjection) committedPublication(revision uint64, cursor string) bool {
	store.mu.Lock()
	defer store.mu.Unlock()
	for _, publication := range store.publications {
		if publication.Revision == revision && publication.Cursor == cursor {
			return true
		}
	}
	return false
}

func clonePublication(publication mail.CommittedProjection) mail.CommittedProjection {
	copy := publication
	copy.Changes = append([]mail.ProjectionChange(nil), publication.Changes...)
	return copy
}

func sameTestTime(left, right *time.Time) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return left.Equal(*right)
}

func (store *memoryProjection) snapshot() persistedState {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.snapshotLocked()
}

func (store *memoryProjection) snapshotLocked() persistedState {
	state := store.state
	state.KnownRawIDs = append([]string(nil), state.KnownRawIDs...)
	state.NextAttemptAt = cloneTime(state.NextAttemptAt)
	state.LastSuccessAt = cloneTime(state.LastSuccessAt)
	return state
}

func (store *memoryProjection) replaceCheckpoint(state mail.MailboxCheckpoint) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.state = fixtureFromCheckpoint(state)
}

type recordingPublisher struct {
	mu        sync.Mutex
	store     *memoryProjection
	seen      []Delta
	failures  int
	onPublish func(Delta)
}

func (publisher *recordingPublisher) Publish(_ context.Context, delta Delta) error {
	// Publication runs after the commit, possibly after later pages too: a
	// delta must already be a committed publication.
	if !publisher.store.committedPublication(delta.Revision, delta.Cursor) {
		return errors.New("delta published before checkpoint commit")
	}
	publisher.mu.Lock()
	if publisher.failures > 0 {
		publisher.failures--
		publisher.mu.Unlock()
		return errors.New("publisher is temporarily unavailable")
	}
	publisher.seen = append(publisher.seen, delta)
	onPublish := publisher.onPublish
	publisher.mu.Unlock()
	if onPublish != nil {
		onPublish(delta)
	}
	return nil
}

func (publisher *recordingPublisher) deltas() []Delta {
	publisher.mu.Lock()
	defer publisher.mu.Unlock()
	return append([]Delta(nil), publisher.seen...)
}

type scriptedSession struct {
	mu           sync.Mutex
	pages        []provider.SyncPage
	seenRequests []provider.SyncRequest
}

type unchangedInvalidSyncSession struct {
	mu      sync.Mutex
	calls   int
	started chan struct{}
}

func (session *unchangedInvalidSyncSession) Synchronize(context.Context, provider.SyncRequest) (provider.SyncPage, error) {
	session.mu.Lock()
	session.calls++
	session.mu.Unlock()
	select {
	case session.started <- struct{}{}:
	default:
	}
	return provider.SyncPage{}, provider.ErrInvalid
}

func (session *unchangedInvalidSyncSession) callCount() int {
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.calls
}

func (*unchangedInvalidSyncSession) DiscoverMailboxes(context.Context) (provider.MailboxCatalog, error) {
	return provider.MailboxCatalog{}, errors.New("not used")
}
func (*unchangedInvalidSyncSession) FetchPart(context.Context, provider.PartRequest) (provider.FetchedPart, error) {
	return nil, errors.New("not used")
}
func (*unchangedInvalidSyncSession) Apply(context.Context, provider.Operation) (provider.OperationOutcome, error) {
	return provider.OperationOutcome{}, errors.New("not used")
}
func (*unchangedInvalidSyncSession) WaitForChange(context.Context, provider.ChangeRequest) (provider.ChangeSignal, error) {
	return provider.ChangeSignal{}, errors.New("not used")
}
func (*unchangedInvalidSyncSession) Capabilities() provider.ProviderCapabilities {
	return (&scriptedSession{}).Capabilities()
}
func (*unchangedInvalidSyncSession) Close() error { return nil }

func (session *scriptedSession) Synchronize(_ context.Context, request provider.SyncRequest) (provider.SyncPage, error) {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.seenRequests = append(session.seenRequests, request)
	if len(session.pages) == 0 {
		return provider.SyncPage{}, errors.New("unexpected synchronize")
	}
	page := session.pages[0]
	session.pages = session.pages[1:]
	return page, nil
}

func (session *scriptedSession) requests() []provider.SyncRequest {
	session.mu.Lock()
	defer session.mu.Unlock()
	return append([]provider.SyncRequest(nil), session.seenRequests...)
}

func (session *scriptedSession) DiscoverMailboxes(context.Context) (provider.MailboxCatalog, error) {
	return provider.MailboxCatalog{}, errors.New("not used")
}
func (session *scriptedSession) FetchPart(context.Context, provider.PartRequest) (provider.FetchedPart, error) {
	return nil, errors.New("not used")
}
func (session *scriptedSession) Apply(context.Context, provider.Operation) (provider.OperationOutcome, error) {
	return provider.OperationOutcome{}, errors.New("not used")
}
func (session *scriptedSession) WaitForChange(context.Context, provider.ChangeRequest) (provider.ChangeSignal, error) {
	return provider.ChangeSignal{}, errors.New("not used")
}
func (session *scriptedSession) Capabilities() provider.ProviderCapabilities {
	return provider.ProviderCapabilities{Provider: provider.ProviderGmail, Authentication: provider.AuthenticationOAuthBearer, IMAPTransport: provider.TransportImplicitTLS, SMTPTransport: provider.TransportImplicitTLS, ChangeMode: provider.ChangeIdle, MoveMode: provider.MoveNative, DeleteMode: provider.DeleteGmailTrash, LabelMode: provider.LabelGmailLabels, AppendMode: provider.AppendWithUID, SentPolicy: provider.SentProviderManaged}
}
func (session *scriptedSession) Close() error { return nil }

var _ provider.ProviderSession = (*scriptedSession)(nil)

type syncStep struct {
	page provider.SyncPage
	err  error
}

type waitStep struct {
	signal provider.ChangeSignal
	err    error
}

type supervisedSession struct {
	scriptedSession
	syncSteps       []syncStep
	waitSteps       []waitStep
	onSynchronize   func(int)
	waitRequestSeen []provider.ChangeRequest
	syncCalls       int
	// idleWhenScriptEnds makes a wait past the scripted steps block until
	// its context ends, as an idle provider does, instead of failing.
	idleWhenScriptEnds bool
}

func (session *supervisedSession) Synchronize(_ context.Context, request provider.SyncRequest) (provider.SyncPage, error) {
	session.mu.Lock()
	session.seenRequests = append(session.seenRequests, request)
	if len(session.syncSteps) == 0 {
		session.mu.Unlock()
		return provider.SyncPage{}, errors.New("unexpected supervised synchronize")
	}
	step := session.syncSteps[0]
	session.syncSteps = session.syncSteps[1:]
	session.syncCalls++
	calls := session.syncCalls
	onSynchronize := session.onSynchronize
	session.mu.Unlock()
	if onSynchronize != nil {
		onSynchronize(calls)
	}
	return step.page, step.err
}

func (session *supervisedSession) WaitForChange(ctx context.Context, request provider.ChangeRequest) (provider.ChangeSignal, error) {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.waitRequestSeen = append(session.waitRequestSeen, request)
	if len(session.waitSteps) == 0 {
		if session.idleWhenScriptEnds {
			session.mu.Unlock()
			<-ctx.Done()
			session.mu.Lock()
			return provider.ChangeSignal{}, ctx.Err()
		}
		return provider.ChangeSignal{}, errors.New("unexpected supervised wait")
	}
	step := session.waitSteps[0]
	session.waitSteps = session.waitSteps[1:]
	return step.signal, step.err
}

func (session *supervisedSession) waitRequests() []provider.ChangeRequest {
	session.mu.Lock()
	defer session.mu.Unlock()
	return append([]provider.ChangeRequest(nil), session.waitRequestSeen...)
}

func firstWorkerKey(t *testing.T, runtime *Runtime) workerKey {
	t.Helper()
	for key := range runtime.workers {
		return key
	}
	t.Fatal("runtime has no workers")
	return workerKey{}
}

var _ provider.ProviderSession = (*supervisedSession)(nil)

type ownershipSession struct {
	mu     sync.Mutex
	active int
	max    int
	closed int

	syncStarted            chan struct{}
	syncRelease            chan struct{}
	applyStarted           chan struct{}
	applyRelease           chan struct{}
	waitStarted            chan struct{}
	ignoreSyncCancellation bool
}

type ownerPreemptionSession struct {
	mu            sync.Mutex
	waits         chan provider.ChangeRequest
	secondRelease chan struct{}
	waitCalls     int
}

func newOwnerPreemptionSession() *ownerPreemptionSession {
	return &ownerPreemptionSession{
		waits:         make(chan provider.ChangeRequest, 2),
		secondRelease: make(chan struct{}),
	}
}

func (session *ownerPreemptionSession) nextWait(t *testing.T) provider.ChangeRequest {
	t.Helper()
	select {
	case request := <-session.waits:
		return request
	case <-time.After(time.Second):
		t.Fatal("provider wait was not registered")
		return provider.ChangeRequest{}
	}
}

func (session *ownerPreemptionSession) completeWait() { close(session.secondRelease) }

func (session *ownerPreemptionSession) WaitForChange(ctx context.Context, request provider.ChangeRequest) (provider.ChangeSignal, error) {
	session.mu.Lock()
	session.waitCalls++
	calls := session.waitCalls
	session.mu.Unlock()
	session.waits <- request
	if calls == 1 {
		<-ctx.Done()
		return provider.ChangeSignal{}, ctx.Err()
	}
	select {
	case <-session.secondRelease:
		return provider.ChangeSignal{Mailbox: request.Mailbox, Kind: provider.SignalProviderChange}, nil
	case <-ctx.Done():
		return provider.ChangeSignal{}, ctx.Err()
	}
}

func (session *ownerPreemptionSession) Synchronize(context.Context, provider.SyncRequest) (provider.SyncPage, error) {
	return provider.SyncPage{}, errors.New("not used")
}

func (session *ownerPreemptionSession) DiscoverMailboxes(context.Context) (provider.MailboxCatalog, error) {
	return provider.MailboxCatalog{}, errors.New("not used")
}

func (session *ownerPreemptionSession) FetchPart(context.Context, provider.PartRequest) (provider.FetchedPart, error) {
	return nil, errors.New("not used")
}

func (session *ownerPreemptionSession) Apply(context.Context, provider.Operation) (provider.OperationOutcome, error) {
	return provider.OperationOutcome{}, errors.New("not used")
}

func (session *ownerPreemptionSession) Capabilities() provider.ProviderCapabilities {
	return (&scriptedSession{}).Capabilities()
}

func (session *ownerPreemptionSession) Close() error { return nil }

var _ provider.ProviderSession = (*ownerPreemptionSession)(nil)

func newOwnershipSession() *ownershipSession {
	return &ownershipSession{
		syncStarted: make(chan struct{}, 1), syncRelease: make(chan struct{}),
		applyStarted: make(chan struct{}, 2), applyRelease: make(chan struct{}, 2), waitStarted: make(chan struct{}, 1),
	}
}

func (session *ownershipSession) enter() func() {
	session.mu.Lock()
	session.active++
	if session.active > session.max {
		session.max = session.active
	}
	session.mu.Unlock()
	return func() {
		session.mu.Lock()
		session.active--
		session.mu.Unlock()
	}
}

func (session *ownershipSession) maximumActive() int {
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.max
}

func (session *ownershipSession) closeCalls() int {
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.closed
}

func (session *ownershipSession) Synchronize(ctx context.Context, request provider.SyncRequest) (provider.SyncPage, error) {
	leave := session.enter()
	defer leave()
	// A start nobody drains (the buffer holds one) must not pin the worker:
	// retiring it cancels ctx, and Reconfigure waits for that retirement.
	select {
	case session.syncStarted <- struct{}{}:
	case <-ctx.Done():
		return provider.SyncPage{}, ctx.Err()
	}
	if session.ignoreSyncCancellation {
		<-session.syncRelease
		return provider.SyncPage{Mailbox: request.Mailbox, ObservedUIDValidity: 17, NextCursor: "owner-sync", Changes: []provider.ProviderMessageChange{upsert(request.Mailbox, "1", "1901", "2901", "owner")}}, nil
	}
	select {
	case <-session.syncRelease:
		return provider.SyncPage{Mailbox: request.Mailbox, ObservedUIDValidity: 17, NextCursor: "owner-sync", Changes: []provider.ProviderMessageChange{upsert(request.Mailbox, "1", "1901", "2901", "owner")}}, nil
	case <-ctx.Done():
		return provider.SyncPage{}, ctx.Err()
	}
}

func (session *ownershipSession) Apply(ctx context.Context, _ provider.Operation) (provider.OperationOutcome, error) {
	leave := session.enter()
	defer leave()
	select {
	case session.applyStarted <- struct{}{}:
	case <-ctx.Done():
		return provider.OperationOutcome{}, ctx.Err()
	}
	select {
	case <-session.applyRelease:
		return provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}, nil
	case <-ctx.Done():
		return provider.OperationOutcome{}, ctx.Err()
	}
}

func (session *ownershipSession) WaitForChange(ctx context.Context, _ provider.ChangeRequest) (provider.ChangeSignal, error) {
	leave := session.enter()
	defer leave()
	session.waitStarted <- struct{}{}
	<-ctx.Done()
	return provider.ChangeSignal{}, ctx.Err()
}

func (session *ownershipSession) DiscoverMailboxes(context.Context) (provider.MailboxCatalog, error) {
	return provider.MailboxCatalog{}, errors.New("not used")
}
func (session *ownershipSession) FetchPart(context.Context, provider.PartRequest) (provider.FetchedPart, error) {
	return nil, errors.New("not used")
}
func (session *ownershipSession) Capabilities() provider.ProviderCapabilities {
	return (&scriptedSession{}).Capabilities()
}
func (session *ownershipSession) Close() error {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.closed++
	return nil
}

var _ provider.ProviderSession = (*ownershipSession)(nil)

// A second Gmail account of one Plainpost account may report the same
// X-GM-MSGID/X-GM-THRID. Only the primary account keeps raw identifiers; the
// membership keeps the raw provider identifiers either way.
func TestProjectionDeltaNamespacesOnlyNonPrimaryGmailIdentifiers(t *testing.T) {
	logical := testLogical(t, 41)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	state := checkpointFromFixture(persistedState{Mailbox: mailbox.Provider, Logical: logical, Cursor: "before", Revision: 1, ObservedUIDValidity: 3})
	changes := []provider.ProviderMessageChange{upsert(mailbox, "9", "1789", "2789", "scoped")}
	primary, err := projectionDelta(state, "after", 3, true, changes, rawProviderIdentities)
	if err != nil {
		t.Fatal(err)
	}
	if primary.Messages[0].ID != "1789" || primary.Messages[0].ThreadID != "2789" || primary.Memberships[0].MessageID != "1789" {
		t.Fatalf("primary identifiers = %q/%q, want raw", primary.Messages[0].ID, primary.Messages[0].ThreadID)
	}
	secondary, err := projectionDelta(state, "after", 3, true, changes, providerIdentityScope{decided: true, namespacedGmail: true})
	if err != nil {
		t.Fatal(err)
	}
	message, membership := secondary.Messages[0], secondary.Memberships[0]
	if message.ID != mail.MessageID(mail.ScopedProviderIdentity(logical, false, "1789")) || message.ThreadID != mail.ThreadID(mail.ScopedProviderIdentity(logical, false, "2789")) {
		t.Fatalf("secondary identifiers = %q/%q, want namespaced", message.ID, message.ThreadID)
	}
	if membership.MessageID != message.ID || membership.ProviderStableID != "1789" || membership.ProviderThreadID != "2789" {
		t.Fatalf("secondary membership = %#v, want namespaced message and raw provider identifiers", membership)
	}
}

// The namespacing decision is taken once per opened session owner from the
// durable primary flag: primary Gmail and every generic account stay raw.
func TestRuntimeFixesProviderIdentityScopePerOpenedSessionOwner(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000941")
	primaryLogical, secondaryLogical, genericLogical := testLogical(t, 94), testLogical(t, 95), testLogical(t, 96)
	primary := runtimeProviderView(account, primaryLogical, "INBOX", 1, "ada@example.test")
	primary.RawProviderIDs = true
	secondary := runtimeProviderView(account, secondaryLogical, "INBOX", 1, "grace@example.test")
	generic := runtimeProviderView(account, genericLogical, "INBOX", 1, "user@example.test")
	generic.Session.Provider = provider.ProviderGeneric
	generic.Session.Generic = &provider.GenericProfile{Authentication: provider.AuthenticationAppPassword, IMAP: provider.Endpoint{Host: "imap.example.test", Port: 993, Security: provider.TransportImplicitTLS}, SMTP: provider.Endpoint{Host: "smtp.example.test", Port: 587, Security: provider.TransportSTARTTLS}, SentPolicy: provider.SentDisabled}
	loader := &runtimeProviderViewLoaderFixture{views: []postgres.RuntimeProviderMailboxView{primary, secondary, generic}}
	runtime, err := newRuntimeWithHooks(&memoryProjection{state: persistedState{BaselineComplete: true}}, nil, nil, Options{}, runtimeHooks{
		loadProviderMailboxViews: loader.Load,
		sessionFactory:           &countingRuntimeSessionFactory{},
	})
	if err != nil {
		t.Fatal(err)
	}
	runtime.mu.Lock()
	runtime.account, runtime.lifecycleLive, runtime.runCtx = account, true, context.Background()
	runtime.mu.Unlock()
	if err := runtime.Reconfigure(context.Background(), account); err != nil {
		t.Fatalf("configure = %v", err)
	}
	owners := runtime.CurrentSessionOwners()
	for logical, want := range map[identity.LogicalMailboxID]bool{primaryLogical: false, secondaryLogical: true, genericLogical: false} {
		if got := runtime.providerIdentityScope(runtimeOwnerForLogical(t, owners, logical)).namespacedGmail; got != want {
			t.Fatalf("namespaced for %x = %t, want %t", logical.Bytes()[:1], got, want)
		}
	}
	// An owner that was never opened from a durable view is undecided, and the
	// durable projection refuses to commit its pages instead of guessing raw
	// identifiers that could collide with another Gmail account.
	stranger, err := NewSessionOwner(testLogical(t, 97), newOwnershipSession())
	if err != nil {
		t.Fatal(err)
	}
	if runtime.providerIdentityScope(stranger).decided {
		t.Fatal("unopened owner has a decided identity scope")
	}
	mailbox := provider.MailboxRef{Logical: secondaryLogical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	state := checkpointFromFixture(persistedState{Mailbox: mailbox.Provider, Logical: secondaryLogical, Cursor: "before", Revision: 1, ObservedUIDValidity: 3})
	if _, err := projectionDelta(state, "after", 3, true, []provider.ProviderMessageChange{upsert(mailbox, "9", "1789", "2789", "undecided")}, runtime.providerIdentityScope(stranger)); err == nil {
		t.Fatal("undecided identity scope was committed")
	}
	// A retained owner keeps its session generation's decision.
	retained := runtimeOwnerForLogical(t, owners, secondaryLogical)
	loader.Set([]postgres.RuntimeProviderMailboxView{primary, secondary}, nil)
	if err := runtime.Reconfigure(context.Background(), account); err != nil {
		t.Fatalf("reconfigure = %v", err)
	}
	if runtimeOwnerForLogical(t, runtime.CurrentSessionOwners(), secondaryLogical) != retained || !runtime.providerIdentityScope(retained).namespacedGmail {
		t.Fatal("retained owner lost its identity scope")
	}
	runtime.identityScopesMu.Lock()
	scopes := len(runtime.identityScopes)
	runtime.identityScopesMu.Unlock()
	if scopes != 2 {
		t.Fatalf("identity scopes after removing an owner = %d, want 2", scopes)
	}
}

// keyOutageStore fails the listed commits with a key outage, as CommitProjectionDelta
// does when the tenant's key provider is unreachable while it seals the page.
type keyOutageStore struct {
	*memoryProjection
	outages        map[int]bool
	commits        int
	applied        int
	recordFailures int
	committed      func(applied int)
	// failure is the outage's error; nil is a key outage.
	failure error
}

func (store *keyOutageStore) Commit(ctx context.Context, account identity.AccountID, expected, next mail.MailboxCheckpoint, changes []provider.ProviderMessageChange, scope providerIdentityScope) (mail.CommittedProjection, error) {
	store.commits++
	if store.outages[store.commits] {
		if store.failure != nil {
			return mail.CommittedProjection{}, store.failure
		}
		return mail.CommittedProjection{}, fmt.Errorf("seal message body: %w", tenantkeys.ErrUnavailable)
	}
	committed, err := store.memoryProjection.Commit(ctx, account, expected, next, changes, scope)
	if err == nil {
		store.applied++
		if store.committed != nil {
			store.committed(store.applied)
		}
	}
	return committed, err
}

func (store *keyOutageStore) RecordFailure(ctx context.Context, account identity.AccountID, state mail.MailboxCheckpoint, failureCount uint32, nextAttemptAt *time.Time, blockedErrorTag, lastErrorTag vocabulary.ErrorTag) error {
	store.recordFailures++
	return store.memoryProjection.RecordFailure(ctx, account, state, failureCount, nextAttemptAt, blockedErrorTag, lastErrorTag)
}

// A key outage while a page commits keeps the page in the transient lane: it is
// applied once the key opens again, no failure is recorded and the mailbox is not
// blocked. The wait grows while the outage lasts, so tenants do not all hammer the
// key provider together, and starts again from the bottom once a page lands.
func TestUnavailableKeyKeepsSyncPageInTransientLane(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000909")
	logical := testLogical(t, 99)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	store := &keyOutageStore{memoryProjection: &memoryProjection{state: persistedState{
		Mailbox: mailbox.Provider, Cursor: "caught-up", Revision: 1, BaselineComplete: true,
	}}, outages: map[int]bool{1: true, 2: true, 3: true, 5: true}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store.committed = func(applied int) {
		if applied == 2 {
			cancel()
		}
	}
	first := provider.SyncPage{Mailbox: mailbox, ObservedUIDValidity: 17, NextCursor: "after-outage", Changes: []provider.ProviderMessageChange{upsert(mailbox, "1", "1301", "2301", "sealed")}}
	second := provider.SyncPage{Mailbox: mailbox, ObservedUIDValidity: 17, NextCursor: "after-second", Changes: []provider.ProviderMessageChange{upsert(mailbox, "2", "1302", "2302", "sealed again")}}
	session := &supervisedSession{syncSteps: []syncStep{{page: first}, {page: first}, {page: first}, {page: first}, {page: second}, {page: second}},
		waitSteps: []waitStep{{signal: provider.ChangeSignal{Mailbox: mailbox, Kind: provider.SignalPollDue}}, {signal: provider.ChangeSignal{Mailbox: mailbox, Kind: provider.SignalPollDue}}}}
	var slept []time.Duration
	clock := time.Date(2026, 10, 27, 9, 0, 0, 0, time.UTC)
	runtime, err := newRuntimeWithHooks(store, []Worker{{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, session)}}, nil, Options{}, runtimeHooks{
		sleep: func(_ context.Context, delay time.Duration) error {
			slept = append(slept, delay)
			clock = clock.Add(delay)
			return nil
		},
		jitter: func(_, ceiling time.Duration) time.Duration { return ceiling },
		now:    func() time.Time { return clock },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.Run(ctx); err != nil {
		t.Fatalf("Run() = %v, want the key outage retried, not fatal", err)
	}
	if store.commits != 6 || store.applied != 2 {
		t.Fatalf("commits = %d, applied = %d; want four outages and two applied pages", store.commits, store.applied)
	}
	if store.recordFailures != 0 {
		t.Fatalf("RecordFailure called %d times, want none for a key outage", store.recordFailures)
	}
	state := store.snapshot()
	if state.Cursor != "after-second" || state.FailureCount != 0 || state.BlockedErrorTag != "" || state.NextAttemptAt != nil {
		t.Fatalf("checkpoint = %#v, want both pages applied with no failure or block", state)
	}
	if want := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 2 * time.Second}; !reflect.DeepEqual(slept, want) {
		t.Fatalf("retry sleeps = %v, want %v (growing, reset after a page lands)", slept, want)
	}
}

// A page commit that keeps losing serialization conflicts (the repository's own
// retries exhausted) is retried in the transient lane every second or two: no
// failure is recorded, and the wait does not grow with each loss as a provider
// failure's would.
func TestSerializationFailureKeepsSyncPageInTransientLane(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000910")
	logical := testLogical(t, 98)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	store := &keyOutageStore{memoryProjection: &memoryProjection{state: persistedState{
		Mailbox: mailbox.Provider, Cursor: "caught-up", Revision: 1, BaselineComplete: true,
	}}, outages: map[int]bool{1: true, 2: true, 3: true}, failure: &pgconn.PgError{Code: "40001", Message: "could not serialize access due to read/write dependencies among transactions"}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store.committed = func(int) { cancel() }
	page := provider.SyncPage{Mailbox: mailbox, ObservedUIDValidity: 17, NextCursor: "after-conflicts", Changes: []provider.ProviderMessageChange{upsert(mailbox, "1", "1401", "2401", "sealed")}}
	session := &supervisedSession{syncSteps: []syncStep{{page: page}, {page: page}, {page: page}, {page: page}},
		waitSteps: []waitStep{{signal: provider.ChangeSignal{Mailbox: mailbox, Kind: provider.SignalPollDue}}}}
	var slept []time.Duration
	clock := time.Date(2026, 11, 4, 9, 0, 0, 0, time.UTC)
	runtime, err := newRuntimeWithHooks(store, []Worker{{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, session)}}, nil, Options{}, runtimeHooks{
		sleep: func(_ context.Context, delay time.Duration) error {
			slept = append(slept, delay)
			clock = clock.Add(delay)
			return nil
		},
		jitter: func(_, ceiling time.Duration) time.Duration { return ceiling },
		now:    func() time.Time { return clock },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.Run(ctx); err != nil {
		t.Fatalf("Run() = %v, want the conflicts retried, not fatal", err)
	}
	if store.commits != 4 || store.applied != 1 || store.recordFailures != 0 {
		t.Fatalf("commits = %d, applied = %d, RecordFailure = %d; want three conflicts, the page applied, no failure", store.commits, store.applied, store.recordFailures)
	}
	if state := store.snapshot(); state.Cursor != "after-conflicts" || state.FailureCount != 0 || state.NextAttemptAt != nil {
		t.Fatalf("checkpoint = %#v, want the page applied with no failure", state)
	}
	if want := []time.Duration{2 * time.Second, 2 * time.Second, 2 * time.Second}; !reflect.DeepEqual(slept, want) {
		t.Fatalf("retry sleeps = %v, want %v (flat, not a growing failure backoff)", slept, want)
	}
}

// A worker that ReconcileWorkers has unpublished but not yet retired (the
// window between `runtime.workers = retained` and worker.retire()) finds no
// published entry for its next page. That is retirement in progress, not a
// provider failure: the worker leaves quietly and the runtime stays healthy.
func TestRuntimeWorkerUnpublishedBeforeRetireLeavesWithoutFailingTheRuntime(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000048")
	logical := testLogical(t, 48)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	store := &memoryProjection{state: persistedState{Mailbox: mailbox.Provider, Logical: logical}}
	session := &supervisedSession{scriptedSession: scriptedSession{}, idleWhenScriptEnds: true, syncSteps: []syncStep{
		{page: provider.SyncPage{Mailbox: mailbox, ObservedUIDValidity: 48, NextCursor: "page-1", HasMore: true, Changes: []provider.ProviderMessageChange{upsert(mailbox, "1", "4801", "5801", "first page")}}},
		{page: provider.SyncPage{Mailbox: mailbox, ObservedUIDValidity: 48, NextCursor: "page-2", Changes: []provider.ProviderMessageChange{upsert(mailbox, "2", "4802", "5802", "second page")}}},
	}}
	var runtime *Runtime
	unpublished := make(chan *managedWorker, 1)
	session.onSynchronize = func(call int) {
		if call != 1 {
			return
		}
		runtime.mu.Lock()
		for key, worker := range runtime.workers {
			delete(runtime.workers, key)
			unpublished <- worker
		}
		runtime.mu.Unlock()
	}
	var err error
	runtime, err = newRuntimeWithHooks(store, []Worker{{Account: account, Mailbox: mailbox, Owner: testSessionOwner(t, logical, session)}}, nil, Options{}, runtimeHooks{})
	if err != nil {
		t.Fatal(err)
	}
	runtime.processLock = &recordingProcessLock{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- runtime.Run(ctx) }()

	worker := <-unpublished
	// Unpublished, the worker's next page finds no entry and the worker ends.
	if err := waitForWorkers(t.Context(), []*managedWorker{worker}); err != nil {
		t.Fatal(err)
	}
	runtime.mu.Lock()
	fatal := runtime.fatal
	runtime.mu.Unlock()
	if fatal != nil {
		t.Fatalf("an unpublished worker failed the runtime: %v", fatal)
	}
	worker.retire()
	cancel()
	if err := <-runDone; err != nil {
		t.Fatalf("Run() = %v", err)
	}
}

package mutation

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/mail/vocabulary"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The supervisor must repair the precise crash boundary, consume only
// authoritative truth, and leave an unresolved oldest pending head as a hard
// barrier. In particular it never invokes a provider operation itself.
func TestMutationSupervisorRepairsAndBlocksDurableHeadsWithoutBlindRetry(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000019")
	logical := mutationMailbox(t, 24)
	preLogical := mutationMailbox(t, 25)
	startedLogical := mutationMailbox(t, 26)
	reconcileLogical := mutationMailbox(t, 27)
	uncertainLogical := mutationMailbox(t, 28)
	now := time.Date(2026, 8, 12, 16, 0, 0, 0, time.UTC)
	startedAt := now.Add(-time.Minute)
	store := &recoveryMemoryStore{entries: map[string]mail.OperationJournal{
		"pending":   {ID: "pending", LogicalMailbox: logical, Kind: provider.OperationSetFlags, State: mail.OperationPending},
		"pre":       {ID: "pre", LogicalMailbox: preLogical, Kind: provider.OperationSetFlags, State: mail.OperationExecuting},
		"started":   {ID: "started", LogicalMailbox: startedLogical, Kind: provider.OperationSetFlags, State: mail.OperationExecuting, ProviderStartedAt: &startedAt},
		"reconcile": {ID: "reconcile", LogicalMailbox: reconcileLogical, Kind: provider.OperationSetFlags, State: mail.OperationReconciling, ProviderStartedAt: &startedAt},
		"uncertain": {ID: "uncertain", LogicalMailbox: uncertainLogical, Kind: provider.OperationSubmit, State: mail.OperationDeliveryUncertain, ProviderStartedAt: &startedAt},
	}}
	observer := &recoveryObserver{outcomes: map[string]provider.OperationOutcome{
		"started":   {State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable},
		"reconcile": {State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable},
		"uncertain": {State: provider.OutcomeApplied, Code: provider.CodeAccepted, SentCopy: provider.SentCopyObserved},
	}}
	supervisor, err := newSupervisor(store, account, observer, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Recover(context.Background()); !errors.Is(err, ErrRecoveryBlocked) {
		t.Fatalf("Recover() = %v, want unresolved pending barrier", err)
	}
	if got := store.entries["pre"]; got.State != mail.OperationPending || got.ProviderStartedAt != nil {
		t.Fatalf("pre-I/O recovery = %#v, want durable safe pending", got)
	}
	for _, id := range []string{"started", "reconcile", "uncertain"} {
		if got := store.entries[id]; got.State != mail.OperationApplied || !got.Reconciled {
			t.Fatalf("%s recovery = %#v, want authoritative applied resolution", id, got)
		}
	}
	if observer.calls != 3 {
		t.Fatalf("authoritative observations = %d, want started/reconciling/uncertain only", observer.calls)
	}
}

// Restart may see a pending exact signed child whose writer authority rotated
// after its durable receipt/prepare but before provider start. That receipt can
// never be retried under its old proof, so recovery must atomically release it
// rather than keep readiness blocked forever. Current-authority pending work
// remains an explicit authenticated-retry barrier.
func TestMutationSupervisorReleasesStalePendingChildrenWithoutProviderReplay(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000080")
	logical := mutationMailbox(t, 78)
	now := time.Date(2026, 8, 21, 16, 0, 0, 0, time.UTC)
	mailbox := mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}
	base := mutationDraft(t, logical, "restart-stale-base", 1)
	base.ProviderRef = &mail.DraftProviderReference{Mailbox: mailbox, RawID: "81"}
	base.SyncState = mail.DraftAppended
	for _, test := range []struct {
		name      string
		entry     mail.OperationJournal
		draft     *mail.Draft
		wantState mail.DraftSyncState
	}{
		{name: "generic", entry: mail.OperationJournal{ID: "restart-stale-generic", LogicalMailbox: logical, AuthorityEpoch: 7, Kind: provider.OperationSetFlags, State: mail.OperationPending}},
		{
			name: "save", draft: func() *mail.Draft {
				draft := mutationDraft(t, logical, "restart-stale-save", 1)
				draft.SyncState = mail.DraftAppendPending
				return &draft
			}(), wantState: mail.DraftLocal,
			entry: mail.OperationJournal{ID: "restart-stale-save", LogicalMailbox: logical, AuthorityEpoch: 7, Kind: provider.OperationAppend, State: mail.OperationPending, DraftChild: mail.DraftChildEvidence{DraftID: "restart-stale-save", Action: mail.DraftMutationSave, ExpectedRevision: 0, AppendDestination: mailbox}},
		},
		{
			name: "delete", draft: func() *mail.Draft {
				draft := base.Clone()
				draft.ID, draft.Revision, draft.SyncState = "restart-stale-delete", 2, mail.DraftDeletePending
				deleted := now
				draft.DeletedAt = &deleted
				return &draft
			}(), wantState: mail.DraftAppended,
			entry: mail.OperationJournal{ID: "restart-stale-delete", LogicalMailbox: logical, AuthorityEpoch: 7, Kind: provider.OperationDelete, State: mail.OperationPending, DraftChild: mail.DraftChildEvidence{DraftID: "restart-stale-delete", Action: mail.DraftMutationDelete, ExpectedRevision: 1}},
		},
		{
			name: "send", draft: func() *mail.Draft {
				draft := base.Clone()
				draft.ID, draft.Revision, draft.SyncState = "restart-stale-send", 2, mail.DraftSendPending
				return &draft
			}(), wantState: mail.DraftAppended,
			entry: mail.OperationJournal{ID: "restart-stale-send", LogicalMailbox: logical, AuthorityEpoch: 7, Kind: provider.OperationSubmit, State: mail.OperationPending, DraftChild: mail.DraftChildEvidence{DraftID: "restart-stale-send", Action: mail.DraftMutationSend, ExpectedRevision: 1}},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := &recoveryMemoryStore{entries: map[string]mail.OperationJournal{test.entry.ID: test.entry}, authorityEpoch: map[identity.LogicalMailboxID]uint64{logical: 8}}
			if test.draft != nil {
				store.drafts = []mail.Draft{*test.draft}
			}
			supervisor, err := newSupervisor(store, account, &recoveryObserver{}, func() time.Time { return now })
			if err != nil {
				t.Fatal(err)
			}
			if err := supervisor.Recover(context.Background()); err != nil {
				t.Fatalf("Recover() = %v; want stale no-provider child released", err)
			}
			if stored := store.entries[test.entry.ID]; stored.State != mail.OperationConflicted || stored.ProviderStartedAt != nil {
				t.Fatalf("stale restart child = %#v; want terminal no-effect conflict", stored)
			}
			if test.draft != nil && (store.drafts[0].SyncState != test.wantState || store.drafts[0].Revision != test.entry.DraftChild.ExpectedRevision+2 || store.drafts[0].DeletedAt != nil) {
				t.Fatalf("stale restart %s draft = %#v; want safely released %q", test.name, store.drafts[0], test.wantState)
			}
		})
	}

	current := mail.OperationJournal{ID: "restart-current-pending", LogicalMailbox: logical, AuthorityEpoch: 8, Kind: provider.OperationSetFlags, State: mail.OperationPending}
	store := &recoveryMemoryStore{entries: map[string]mail.OperationJournal{current.ID: current}, authorityEpoch: map[identity.LogicalMailboxID]uint64{logical: 8}}
	supervisor, err := newSupervisor(store, account, &recoveryObserver{}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Recover(context.Background()); !errors.Is(err, ErrRecoveryBlocked) || store.entries[current.ID].State != mail.OperationPending {
		t.Fatalf("Recover(current authority pending) = %v, entry=%#v; want exact-retry barrier", err, store.entries[current.ID])
	}
}

// A logical mailbox can hold 256 bounded nonterminal operations, so an account-wide
// LIMIT 256 can contain only one noisy mailbox and silently omit the next
// logical mailbox's head. Recovery must examine that later head before it
// reports its deliberate pending barrier.
func TestMutationSupervisorExaminesOneRecoveryHeadPerLogicalMailboxBeyondPageLimit(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000021")
	firstLogical := mutationMailbox(t, 26)
	laterLogical := mutationMailbox(t, 27)
	now := time.Date(2026, 8, 12, 18, 0, 0, 0, time.UTC)
	started := now.Add(-time.Minute)
	entries := make(map[string]mail.OperationJournal, maximumRecoveryHeads+1)
	for index := 0; index < maximumRecoveryHeads; index++ {
		id := fmt.Sprintf("first-%03d", index)
		entries[id] = mail.OperationJournal{ID: id, LogicalMailbox: firstLogical, Kind: provider.OperationSetFlags, State: mail.OperationPending}
	}
	entries["later"] = mail.OperationJournal{ID: "later", LogicalMailbox: laterLogical, Kind: provider.OperationSetFlags, State: mail.OperationReconciling, ProviderStartedAt: &started}
	store := &recoveryMemoryStore{entries: entries}
	observer := &recoveryObserver{outcomes: map[string]provider.OperationOutcome{
		"later": {State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable},
	}}
	supervisor, err := newSupervisor(store, account, observer, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Recover(context.Background()); !errors.Is(err, ErrRecoveryBlocked) {
		t.Fatalf("Recover() = %v, want pending mailbox barrier", err)
	}
	if !observer.saw("later") {
		t.Fatal("recovery did not examine the later logical mailbox head beyond the first account-wide page")
	}
	if got := store.entries["later"]; got.State != mail.OperationApplied || !got.Reconciled {
		t.Fatalf("later logical mailbox recovery = %#v, want authoritative terminal resolution", got)
	}
}

// Draft recovery has the same cardinality shape: it cannot let a busy
// mailbox's bounded draft lifecycle rows hide another mailbox's head behind a
// single account-wide LIMIT. The unresolved first head remains a barrier, but
// the later head still must be observed before startup can report that state.
func TestMutationSupervisorExaminesOneDraftRecoveryHeadPerLogicalMailboxBeyondPageLimit(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000022")
	firstLogical := mutationMailbox(t, 28)
	laterLogical := mutationMailbox(t, 29)
	drafts := make([]mail.Draft, 0, maximumRecoveryHeads+1)
	for index := 0; index < maximumRecoveryHeads; index++ {
		draft := mutationDraft(t, firstLogical, fmt.Sprintf("first-draft-%03d", index), 1)
		draft.SyncState = mail.DraftReconciling
		// Inside its reconciliation window, so it stays a barrier.
		draft.UpdatedAt = time.Now().UTC()
		drafts = append(drafts, draft)
	}
	later := mutationDraft(t, laterLogical, "later-draft", 1)
	later.SyncState = mail.DraftReconciling
	drafts = append(drafts, later)
	store := &recoveryMemoryStore{drafts: drafts}
	observer := &recoveryObserver{drafts: map[mail.DraftID]mail.Draft{later.ID: observedAppendedDraft(later)}}
	supervisor, err := newSupervisor(store, account, observer, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Recover(context.Background()); !errors.Is(err, ErrRecoveryBlocked) {
		t.Fatalf("Recover() = %v, want unresolved first mailbox draft barrier", err)
	}
	if !observer.sawDraft(later.ID) {
		t.Fatal("recovery did not examine the later logical mailbox draft head beyond the first account-wide page")
	}
	for _, draft := range store.drafts {
		if draft.ID == later.ID && draft.SyncState != mail.DraftAppended {
			t.Fatalf("later logical mailbox draft = %#v, want authoritative appended resolution", draft)
		}
	}
}

// A logical mailbox may retain exactly 256 independently recoverable heads.
// Recovery must resolve every allowed head, then make one empty-page probe to
// prove the mailbox is exhausted. Stopping after the 256th resolution would
// leave the success path indistinguishable from a 257th head.
func TestMutationSupervisorRecoversExactlyMaximumHeadsAndProbesExhaustion(t *testing.T) {
	t.Run("operations", func(t *testing.T) {
		account := mutationAccount(t, "30000000-0000-4000-8000-000000000023")
		logical := mutationMailbox(t, 30)
		now := time.Date(2026, 8, 12, 19, 0, 0, 0, time.UTC)
		started := now.Add(-time.Minute)
		entries := make(map[string]mail.OperationJournal, maximumRecoveryHeads)
		outcomes := make(map[string]provider.OperationOutcome, maximumRecoveryHeads)
		for index := 0; index < maximumRecoveryHeads; index++ {
			id := fmt.Sprintf("operation-%03d", index)
			entries[id] = mail.OperationJournal{ID: id, LogicalMailbox: logical, Kind: provider.OperationSetFlags, State: mail.OperationReconciling, ProviderStartedAt: &started}
			outcomes[id] = provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}
		}
		store := &recoveryMemoryStore{entries: entries}
		observer := &recoveryObserver{outcomes: outcomes}
		supervisor, err := newSupervisor(store, account, observer, func() time.Time { return now })
		if err != nil {
			t.Fatal(err)
		}
		if err := supervisor.Recover(context.Background()); err != nil {
			t.Fatalf("Recover() = %v, want all %d allowed heads resolved", err, maximumRecoveryHeads)
		}
		if observer.calls != maximumRecoveryHeads {
			t.Fatalf("operation observations = %d, want %d", observer.calls, maximumRecoveryHeads)
		}
		if store.operationRecoveryPageCalls != maximumRecoveryHeads+1 {
			t.Fatalf("operation recovery page calls = %d, want %d including exhaustion probe", store.operationRecoveryPageCalls, maximumRecoveryHeads+1)
		}
		for _, entry := range store.entries {
			if entry.State != mail.OperationApplied || !entry.Reconciled {
				t.Fatalf("operation recovery retained nonterminal entry %#v", entry)
			}
		}
	})

	t.Run("drafts", func(t *testing.T) {
		account := mutationAccount(t, "30000000-0000-4000-8000-000000000024")
		logical := mutationMailbox(t, 31)
		drafts := make([]mail.Draft, 0, maximumRecoveryHeads)
		observed := make(map[mail.DraftID]mail.Draft, maximumRecoveryHeads)
		for index := 0; index < maximumRecoveryHeads; index++ {
			draft := mutationDraft(t, logical, fmt.Sprintf("draft-%03d", index), 1)
			draft.SyncState = mail.DraftReconciling
			drafts = append(drafts, draft)
			observed[draft.ID] = observedAppendedDraft(draft)
		}
		store := &recoveryMemoryStore{drafts: drafts}
		observer := &recoveryObserver{drafts: observed}
		supervisor, err := newSupervisor(store, account, observer, time.Now)
		if err != nil {
			t.Fatal(err)
		}
		if err := supervisor.Recover(context.Background()); err != nil {
			t.Fatalf("Recover() = %v, want all %d allowed drafts resolved", err, maximumRecoveryHeads)
		}
		if len(observer.seenDrafts) != maximumRecoveryHeads {
			t.Fatalf("draft observations = %d, want %d", len(observer.seenDrafts), maximumRecoveryHeads)
		}
		if store.draftRecoveryPageCalls != maximumRecoveryHeads+1 {
			t.Fatalf("draft recovery page calls = %d, want %d including exhaustion probe", store.draftRecoveryPageCalls, maximumRecoveryHeads+1)
		}
		for _, draft := range store.drafts {
			if draft.SyncState != mail.DraftAppended {
				t.Fatalf("draft recovery retained nonterminal draft %#v", draft)
			}
		}
	})
}

// One more than the binding per-logical-mailbox maximum must fail closed
// before a 257th provider observation. The bounded probe is permitted to see
// the extra head solely to reject startup, never to resolve or loop over it.
func TestMutationSupervisorRejectsHeadBeyondMaximumWithoutProviderReplay(t *testing.T) {
	t.Run("operations", func(t *testing.T) {
		account := mutationAccount(t, "30000000-0000-4000-8000-000000000025")
		logical := mutationMailbox(t, 32)
		now := time.Date(2026, 8, 12, 20, 0, 0, 0, time.UTC)
		started := now.Add(-time.Minute)
		entries := make(map[string]mail.OperationJournal, maximumRecoveryHeads+1)
		outcomes := make(map[string]provider.OperationOutcome, maximumRecoveryHeads+1)
		for index := 0; index <= maximumRecoveryHeads; index++ {
			id := fmt.Sprintf("operation-%03d", index)
			entries[id] = mail.OperationJournal{ID: id, LogicalMailbox: logical, Kind: provider.OperationSetFlags, State: mail.OperationReconciling, ProviderStartedAt: &started}
			outcomes[id] = provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}
		}
		store := &recoveryMemoryStore{entries: entries}
		observer := &recoveryObserver{outcomes: outcomes}
		supervisor, err := newSupervisor(store, account, observer, func() time.Time { return now })
		if err != nil {
			t.Fatal(err)
		}
		if err := supervisor.Recover(context.Background()); !errors.Is(err, ErrRecoveryBlocked) {
			t.Fatalf("Recover() = %v, want bounded recovery failure", err)
		}
		if observer.calls != maximumRecoveryHeads {
			t.Fatalf("operation observations = %d, want no replay beyond %d", observer.calls, maximumRecoveryHeads)
		}
		if store.operationRecoveryPageCalls != maximumRecoveryHeads+1 {
			t.Fatalf("operation recovery page calls = %d, want %d including one bounded excess probe", store.operationRecoveryPageCalls, maximumRecoveryHeads+1)
		}
		if entry := store.entries[fmt.Sprintf("operation-%03d", maximumRecoveryHeads)]; entry.State != mail.OperationReconciling {
			t.Fatalf("excess operation = %#v, want untouched reconciling head", entry)
		}
	})

	t.Run("drafts", func(t *testing.T) {
		account := mutationAccount(t, "30000000-0000-4000-8000-000000000026")
		logical := mutationMailbox(t, 33)
		drafts := make([]mail.Draft, 0, maximumRecoveryHeads+1)
		observed := make(map[mail.DraftID]mail.Draft, maximumRecoveryHeads+1)
		for index := 0; index <= maximumRecoveryHeads; index++ {
			draft := mutationDraft(t, logical, fmt.Sprintf("draft-%03d", index), 1)
			draft.SyncState = mail.DraftReconciling
			drafts = append(drafts, draft)
			observed[draft.ID] = observedAppendedDraft(draft)
		}
		store := &recoveryMemoryStore{drafts: drafts}
		observer := &recoveryObserver{drafts: observed}
		supervisor, err := newSupervisor(store, account, observer, time.Now)
		if err != nil {
			t.Fatal(err)
		}
		if err := supervisor.Recover(context.Background()); !errors.Is(err, ErrRecoveryBlocked) {
			t.Fatalf("Recover() = %v, want bounded recovery failure", err)
		}
		if len(observer.seenDrafts) != maximumRecoveryHeads {
			t.Fatalf("draft observations = %d, want no replay beyond %d", len(observer.seenDrafts), maximumRecoveryHeads)
		}
		if store.draftRecoveryPageCalls != maximumRecoveryHeads+1 {
			t.Fatalf("draft recovery page calls = %d, want %d including one bounded excess probe", store.draftRecoveryPageCalls, maximumRecoveryHeads+1)
		}
		if draft := store.drafts[maximumRecoveryHeads]; draft.SyncState != mail.DraftReconciling {
			t.Fatalf("excess draft = %#v, want untouched reconciling head", draft)
		}
	})
}

// Draft provider effects use the same restart discipline as normal mutations:
// durable pending state first, a reconciling marker before Task 4 Apply, and
// no replay after the provider boundary. Replacement APPEND retains the old
// reference until the new ref is durable, then deletes only that old ref.
func TestMutationSupervisorExecutesDurableDraftAppendReplacementAndDelete(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000020")
	logical := mutationMailbox(t, 25)
	now := time.Date(2026, 8, 12, 17, 0, 0, 0, time.UTC)
	draftsMailbox := mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}
	oldRef := mail.DraftProviderReference{Mailbox: draftsMailbox, RawID: "41"}
	deleteRef := mail.DraftProviderReference{Mailbox: draftsMailbox, RawID: "43"}

	replacement := mutationDraft(t, logical, "replacement", 2)
	replacement.SyncState = mail.DraftAppendPending
	replacement.PreviousProviderRef = &oldRef
	deleting := mutationDraft(t, logical, "delete", 4)
	deleting.ProviderRef = &deleteRef
	deleting.SyncState = mail.DraftDeletePending
	deletedAt := now
	deleting.DeletedAt = &deletedAt
	store := &recoveryMemoryStore{drafts: []mail.Draft{replacement, deleting}}
	observer := &draftLifecycleObserver{now: now}
	supervisor, err := newSupervisor(store, account, observer, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Recover(context.Background()); err != nil {
		t.Fatalf("Recover() = %v", err)
	}
	// The account-level recovery page orders independent draft heads by their
	// durable updated_at/id order. The tombstone delete is independent of the
	// replacement, so it may occur on either side of that replacement. The
	// replacement itself must never delete its old reference before the new
	// APPEND is durably complete.
	if got, want := operationKinds(observer.operations), []provider.OperationKind{provider.OperationDelete, provider.OperationAppend, provider.OperationDelete}; !reflect.DeepEqual(got, want) {
		t.Fatalf("provider lifecycle operations = %#v, want durable head order %#v", got, want)
	}
	appendIndex := -1
	oldDeleteIndex := -1
	for index, operation := range observer.operations {
		if operation.Kind == provider.OperationAppend {
			appendIndex = index
			continue
		}
		if operation.Delete.Ref.RawID == oldRef.RawID {
			oldDeleteIndex = index
		}
	}
	if appendIndex == -1 || oldDeleteIndex == -1 || appendIndex >= oldDeleteIndex {
		t.Fatalf("replacement operation order = %#v, want append before cleanup of %q", observer.operations, oldRef.RawID)
	}
	if got := observer.operations[0].Delete.Ref.RawID; got != deleteRef.RawID {
		t.Fatalf("independent tombstone delete = %q, want %q", got, deleteRef.RawID)
	}
	if got := store.drafts[0]; got.SyncState != mail.DraftAppended || got.ProviderRef == nil || got.ProviderRef.RawID != "42" || got.PreviousProviderRef != nil {
		t.Fatalf("replacement final state = %#v, want new ref appended after old delete", got)
	}
	if got := store.drafts[1]; got.SyncState != mail.DraftDeleted || got.DeletedAt == nil {
		t.Fatalf("delete final state = %#v, want durable tombstone", got)
	}
}

// A signed draft child owns its prepared durable draft until that exact child
// has terminalized. The legacy generic lifecycle executor must never turn a
// restart into an unjournaled APPEND/DELETE while the child is merely pending
// (including the crash after prepare but before MarkProviderStarted).
func TestMutationSupervisorKeepsPreparedSignedDraftChildrenOutOfGenericExecutor(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000050")
	logical := mutationMailbox(t, 60)
	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name    string
		action  mail.DraftMutationAction
		kind    provider.OperationKind
		prepare func(mail.Draft) mail.Draft
	}{
		{
			name:   "save",
			action: mail.DraftMutationSave,
			kind:   provider.OperationAppend,
			prepare: func(draft mail.Draft) mail.Draft {
				draft.SyncState = mail.DraftAppendPending
				return draft
			},
		},
		{
			name:   "delete",
			action: mail.DraftMutationDelete,
			kind:   provider.OperationDelete,
			prepare: func(draft mail.Draft) mail.Draft {
				draft.ProviderRef = &mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}, RawID: "owned-delete"}
				draft.SyncState = mail.DraftDeletePending
				deletedAt := now
				draft.DeletedAt = &deletedAt
				return draft
			},
		},
		{
			name:   "send",
			action: mail.DraftMutationSend,
			kind:   provider.OperationSubmit,
			prepare: func(draft mail.Draft) mail.Draft {
				draft.ProviderRef = &mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}, RawID: "owned-send"}
				draft.SyncState = mail.DraftSendPending
				return draft
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			draft := test.prepare(mutationDraft(t, logical, "owned-"+test.name, 1))
			entry := mail.OperationJournal{
				ID:             "signed-" + test.name + "-child",
				LogicalMailbox: logical,
				AuthorityEpoch: 7,
				Kind:           test.kind,
				State:          mail.OperationPending,
				DraftChild: mail.DraftChildEvidence{
					DraftID: draft.ID,
					Action:  test.action,
					ExpectedRevision: func() uint64 {
						if test.action == mail.DraftMutationSave {
							return 0
						}
						return 1
					}(),
				},
			}
			store := &recoveryMemoryStore{entries: map[string]mail.OperationJournal{entry.ID: entry}, drafts: []mail.Draft{draft}}
			observer := &draftLifecycleObserver{now: now}
			supervisor, err := newSupervisor(store, account, observer, func() time.Time { return now })
			if err != nil {
				t.Fatal(err)
			}
			if err := supervisor.Recover(context.Background()); !errors.Is(err, ErrRecoveryBlocked) {
				t.Fatalf("Recover() = %v; want signed pending child barrier", err)
			}
			if len(observer.operations) != 0 {
				t.Fatalf("generic draft executor ran for signed %s child: %#v", test.name, observer.operations)
			}
		})
	}
}

// Once a signed child crossed MarkProviderStarted, recovery observes only the
// relevant authoritative Drafts/Sent proof and atomically finalizes the draft
// before the child. The post-terminal delete-pending left by a successful send
// is deliberately generic lifecycle work, so it may remain a startup barrier
// when no generic executor is installed.
func TestMutationSupervisorFinalizesObservedSignedDraftChildrenBeforeAnyGenericDraftWork(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000051")
	logical := mutationMailbox(t, 61)
	now := time.Date(2026, 8, 20, 13, 0, 0, 0, time.UTC)
	started := now.Add(-time.Minute)
	draftsMailbox := mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}
	for _, test := range []struct {
		name         string
		action       mail.DraftMutationAction
		kind         provider.OperationKind
		expected     uint64
		prepared     func(mail.Draft) mail.Draft
		observed     func(mail.Draft) mail.Draft
		outcome      provider.OperationOutcome
		wantState    mail.DraftSyncState
		wantRevision uint64
		wantBlocked  bool
	}{
		{
			name:     "save",
			action:   mail.DraftMutationSave,
			kind:     provider.OperationAppend,
			expected: 0,
			prepared: func(draft mail.Draft) mail.Draft {
				draft.SyncState = mail.DraftAppendPending
				return draft
			},
			observed: func(draft mail.Draft) mail.Draft {
				next := draft.Clone()
				next.Revision++
				next.UpdatedAt = now
				next.ProviderRef = &mail.DraftProviderReference{Mailbox: draftsMailbox, RawID: "saved-observed"}
				next.SyncState = mail.DraftAppended
				return next
			},
			wantState:    mail.DraftAppended,
			wantRevision: 2,
		},
		{
			name:     "delete",
			action:   mail.DraftMutationDelete,
			kind:     provider.OperationDelete,
			expected: 1,
			prepared: func(draft mail.Draft) mail.Draft {
				draft.ProviderRef = &mail.DraftProviderReference{Mailbox: draftsMailbox, RawID: "delete-observed"}
				draft.SyncState = mail.DraftDeletePending
				deleted := now.Add(-time.Second)
				draft.DeletedAt = &deleted
				return draft
			},
			observed: func(draft mail.Draft) mail.Draft {
				next := draft.Clone()
				next.Revision++
				next.UpdatedAt = now
				next.SyncState = mail.DraftDeleted
				return next
			},
			wantState:    mail.DraftDeleted,
			wantRevision: 3,
		},
		{
			name:     "send",
			action:   mail.DraftMutationSend,
			kind:     provider.OperationSubmit,
			expected: 1,
			prepared: func(draft mail.Draft) mail.Draft {
				draft.ProviderRef = &mail.DraftProviderReference{Mailbox: draftsMailbox, RawID: "send-observed"}
				draft.SyncState = mail.DraftSendPending
				return draft
			},
			outcome:      provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeAccepted, SentCopy: provider.SentCopyObserved},
			wantState:    mail.DraftDeletePending,
			wantRevision: 3,
			wantBlocked:  true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			revision := uint64(1)
			if test.expected != 0 {
				revision = test.expected + 1
			}
			draft := test.prepared(mutationDraft(t, logical, "observed-"+test.name, revision))
			evidence := mail.DraftChildEvidence{DraftID: draft.ID, Action: test.action, ExpectedRevision: test.expected}
			if test.action == mail.DraftMutationSave {
				evidence.AppendDestination = draftsMailbox
			}
			entry := mail.OperationJournal{ID: "observed-" + test.name, LogicalMailbox: logical, AuthorityEpoch: 7, Kind: test.kind, State: mail.OperationExecuting, ProviderStartedAt: &started, DraftChild: evidence}
			observer := &recoveryObserver{drafts: make(map[mail.DraftID]mail.Draft), outcomes: map[string]provider.OperationOutcome{entry.ID: test.outcome}}
			if test.observed != nil {
				observer.drafts[draft.ID] = test.observed(draft)
			}
			store := &recoveryMemoryStore{entries: map[string]mail.OperationJournal{entry.ID: entry}, drafts: []mail.Draft{draft}}
			supervisor, err := newSupervisor(store, account, observer, func() time.Time { return now })
			if err != nil {
				t.Fatal(err)
			}
			err = supervisor.Recover(context.Background())
			if test.wantBlocked {
				if !errors.Is(err, ErrRecoveryBlocked) {
					t.Fatalf("Recover() = %v; want generic cleanup barrier", err)
				}
			} else if err != nil {
				t.Fatalf("Recover() = %v", err)
			}
			child := store.entries[entry.ID]
			if child.State != mail.OperationApplied || !child.Reconciled {
				t.Fatalf("recovered child = %#v; want reconciled applied", child)
			}
			stored := store.drafts[0]
			if stored.SyncState != test.wantState || stored.Revision != test.wantRevision {
				t.Fatalf("recovered draft = %#v; want %s at revision %d", stored, test.wantState, test.wantRevision)
			}
		})
	}
}

func TestMutationSupervisorReconcilesSignedSendUncertaintyBeforeTerminalChildResolution(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000052")
	logical := mutationMailbox(t, 62)
	now := time.Date(2026, 8, 20, 14, 0, 0, 0, time.UTC)
	started := now.Add(-time.Minute)
	draft := mutationDraft(t, logical, "send-uncertain", 3)
	draft.ProviderRef = &mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}, RawID: "send-uncertain-ref"}
	draft.SyncState = mail.DraftSendUncertain
	evidence := mail.DraftChildEvidence{DraftID: draft.ID, Action: mail.DraftMutationSend, ExpectedRevision: 1}
	entry := mail.OperationJournal{ID: "send-uncertain-child", LogicalMailbox: logical, AuthorityEpoch: 7, Kind: provider.OperationSubmit, State: mail.OperationDeliveryUncertain, ProviderStartedAt: &started, DraftChild: evidence}
	observer := &recoveryObserver{outcomes: map[string]provider.OperationOutcome{entry.ID: {State: provider.OutcomeApplied, Code: provider.CodeAccepted, SentCopy: provider.SentCopyObserved}}}
	store := &recoveryMemoryStore{entries: map[string]mail.OperationJournal{entry.ID: entry}, drafts: []mail.Draft{draft}}
	supervisor, err := newSupervisor(store, account, observer, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Recover(context.Background()); !errors.Is(err, ErrRecoveryBlocked) {
		t.Fatalf("Recover() = %v; want generic delete cleanup barrier after authoritative send observation", err)
	}
	child := store.entries[entry.ID]
	if child.State != mail.OperationApplied || !child.Reconciled {
		t.Fatalf("uncertain child = %#v; want reconciled applied", child)
	}
	stored := store.drafts[0]
	if stored.SyncState != mail.DraftDeletePending || stored.Revision != 4 || stored.DeletedAt == nil {
		t.Fatalf("uncertain draft = %#v; want revision-4 delete-pending before child terminal", stored)
	}
}

type erroringRecoveryObserver struct{ err error }

func (observer erroringRecoveryObserver) ObserveOperation(context.Context, mail.OperationJournal) (provider.OperationOutcome, bool, error) {
	return provider.OperationOutcome{}, false, observer.err
}

func (observer erroringRecoveryObserver) ObserveDraft(context.Context, mail.Draft) (mail.Draft, bool, error) {
	return mail.Draft{}, false, observer.err
}

// Signed draft children follow the same rule as ordinary heads: provider I/O
// failing in the observer is "not observed". An uncertain draft send does not
// block and a reconciling draft save stays a barrier only inside its window,
// while a conflict or an ended recovery context remains an error.
func TestMutationSupervisorTreatsObserverProviderErrorsOnDraftChildrenAsUnobserved(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000053")
	sendMailbox := mutationMailbox(t, 63)
	saveMailbox := mutationMailbox(t, 64)
	now := time.Date(2026, 8, 20, 14, 0, 0, 0, time.UTC)
	started := now.Add(-time.Minute)
	sendDraft := mutationDraft(t, sendMailbox, "send-uncertain-observer-down", 3)
	sendDraft.ProviderRef = &mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}, RawID: "send-ref"}
	sendDraft.SyncState = mail.DraftSendUncertain
	send := mail.OperationJournal{ID: "send-uncertain-observer-down", LogicalMailbox: sendMailbox, AuthorityEpoch: 7, Kind: provider.OperationSubmit, State: mail.OperationDeliveryUncertain, ProviderStartedAt: &started, DraftChild: mail.DraftChildEvidence{DraftID: sendDraft.ID, Action: mail.DraftMutationSend, ExpectedRevision: 1}}
	saveDraft := mutationDraft(t, saveMailbox, "save-reconciling-observer-down", 1)
	saveDraft.SyncState = mail.DraftAppendPending
	save := mail.OperationJournal{ID: "save-reconciling-observer-down", LogicalMailbox: saveMailbox, AuthorityEpoch: 7, Kind: provider.OperationAppend, State: mail.OperationReconciling, ProviderStartedAt: &started, DraftChild: mail.DraftChildEvidence{DraftID: saveDraft.ID, Action: mail.DraftMutationSave, ExpectedRevision: 0, AppendDestination: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}}}
	unavailable := erroringRecoveryObserver{err: provider.NewError(provider.TagUnavailable, provider.RetrySafe, 0, nil)}

	store := &recoveryMemoryStore{entries: map[string]mail.OperationJournal{send.ID: send, save.ID: save}, drafts: []mail.Draft{sendDraft, saveDraft}}
	supervisor, err := newSupervisor(store, account, unavailable, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if err := supervisor.Recover(context.Background()); !errors.Is(err, ErrRecoveryBlocked) {
		t.Fatalf("Recover() with the observer down = %v; want only the reconciling save barrier", err)
	}
	if store.entries[send.ID].State != mail.OperationDeliveryUncertain || store.entries[save.ID].State != mail.OperationReconciling {
		t.Fatalf("children = %s/%s; want untouched delivery_uncertain/reconciling", store.entries[send.ID].State, store.entries[save.ID].State)
	}

	delete(store.entries, save.ID)
	store.drafts = []mail.Draft{sendDraft}
	if err := supervisor.Recover(context.Background()); err != nil {
		t.Fatalf("Recover() with only an uncertain draft send and the observer down = %v; want no barrier", err)
	}

	conflicting, err := newSupervisor(store, account, erroringRecoveryObserver{err: ErrConflict}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if err := conflicting.Recover(context.Background()); !errors.Is(err, ErrConflict) {
		t.Fatalf("Recover() with a conflicting observer = %v; want the conflict", err)
	}
	ended, cancel := context.WithCancel(context.Background())
	cancelling, err := newSupervisor(store, account, erroringRecoveryObserver{err: provider.NewError(provider.TagUnavailable, provider.RetrySafe, 0, context.Canceled)}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	store.entries[send.ID] = send
	cancelledObserver := &cancelOnObserve{inner: cancelling.observer, cancel: cancel}
	cancelling.observer = cancelledObserver
	if err := cancelling.Recover(ended); err == nil {
		t.Fatal("Recover() whose context ended during observation = nil; want the error")
	}
}

type cancelOnObserve struct {
	inner  RecoveryObserver
	cancel context.CancelFunc
}

func (observer *cancelOnObserve) ObserveOperation(ctx context.Context, entry mail.OperationJournal) (provider.OperationOutcome, bool, error) {
	observer.cancel()
	return observer.inner.ObserveOperation(ctx, entry)
}

func (observer *cancelOnObserve) ObserveDraft(ctx context.Context, draft mail.Draft) (mail.Draft, bool, error) {
	observer.cancel()
	return observer.inner.ObserveDraft(ctx, draft)
}

type draftLifecycleObserver struct {
	now        time.Time
	operations []provider.Operation
}

func (*draftLifecycleObserver) ObserveOperation(context.Context, mail.OperationJournal) (provider.OperationOutcome, bool, error) {
	return provider.OperationOutcome{}, false, nil
}

func (*draftLifecycleObserver) ObserveDraft(context.Context, mail.Draft) (mail.Draft, bool, error) {
	return mail.Draft{}, false, nil
}

func (observer *draftLifecycleObserver) PrepareDraft(_ context.Context, draft mail.Draft) (DraftExecution, bool, error) {
	started := draft.Clone()
	started.Revision++
	started.UpdatedAt = observer.now
	started.SyncState = mail.DraftReconciling
	switch draft.SyncState {
	case mail.DraftAppendPending:
		execution := DraftExecution{
			Started: started,
			Operation: provider.Operation{ID: "append-" + string(draft.ID), Kind: provider.OperationAppend, Append: &provider.AppendOperation{
				Destination: provider.MailboxRef{Logical: draft.LogicalMailbox, Provider: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}, ExpectedUIDValidity: 17},
				Message:     append([]byte(nil), draft.RFC5322...),
				MessageID:   draft.RFCMessageID,
				Purpose:     provider.AppendDraft,
			}},
		}
		if err := execution.Operation.Validate(); err != nil {
			return DraftExecution{}, false, err
		}
		return execution, true, nil
	case mail.DraftDeletePending:
		target := draft.ProviderRef
		if draft.PreviousProviderRef != nil {
			target = draft.PreviousProviderRef
		}
		return DraftExecution{
			Started: started,
			Operation: provider.Operation{ID: "delete-" + string(draft.ID), Kind: provider.OperationDelete, Delete: &provider.DeleteOperation{
				Ref: provider.ProviderMessageRef{Mailbox: provider.MailboxRef{Logical: draft.LogicalMailbox, Provider: target.Mailbox, ExpectedUIDValidity: 17}, RawID: target.RawID},
			}},
		}, true, nil
	default:
		return DraftExecution{}, false, nil
	}
}

func (observer *draftLifecycleObserver) ApplyDraft(_ context.Context, operation provider.Operation) (provider.OperationOutcome, error) {
	observer.operations = append(observer.operations, operation)
	if operation.Kind == provider.OperationAppend {
		return provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, DestinationRawID: "42", SentCopy: provider.SentCopyNotApplicable}, nil
	}
	return provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}, nil
}

func operationKinds(operations []provider.Operation) []provider.OperationKind {
	kinds := make([]provider.OperationKind, 0, len(operations))
	for _, operation := range operations {
		kinds = append(kinds, operation.Kind)
	}
	return kinds
}

type recoveryMemoryStore struct {
	entries                    map[string]mail.OperationJournal
	drafts                     []mail.Draft
	authorityEpoch             map[identity.LogicalMailboxID]uint64
	operationRecoveryPageCalls int
	draftRecoveryPageCalls     int
}

func (store *recoveryMemoryStore) ListDurableRecoveryHeadPage(_ context.Context, _ identity.AccountID, after *mail.RecoveryHeadCursor, limit int) (mail.OperationRecoveryHeadPage, error) {
	store.operationRecoveryPageCalls++
	result := make([]mail.OperationJournal, 0, len(store.entries))
	for _, entry := range store.entries {
		if entry.State != mail.OperationPending && entry.State != mail.OperationExecuting && entry.State != mail.OperationReconciling && !(entry.State == mail.OperationDeliveryUncertain && !entry.Reconciled) {
			continue
		}
		result = append(result, entry)
	}
	sort.Slice(result, func(left, right int) bool {
		if comparison := bytes.Compare(result[left].LogicalMailbox.Bytes(), result[right].LogicalMailbox.Bytes()); comparison != 0 {
			return comparison < 0
		}
		if !result[left].AvailableAt.Equal(result[right].AvailableAt) {
			return result[left].AvailableAt.Before(result[right].AvailableAt)
		}
		return result[left].ID < result[right].ID
	})
	unique := make([]mail.OperationJournal, 0, len(result))
	seen := make(map[identity.LogicalMailboxID]struct{}, len(result))
	for _, entry := range result {
		if _, exists := seen[entry.LogicalMailbox]; exists {
			continue
		}
		seen[entry.LogicalMailbox] = struct{}{}
		if after != nil && bytes.Compare(entry.LogicalMailbox.Bytes(), after.LogicalMailbox.Bytes()) <= 0 {
			continue
		}
		unique = append(unique, entry)
	}
	page := mail.OperationRecoveryHeadPage{Exhausted: len(unique) <= limit}
	if len(unique) > limit {
		unique = unique[:limit]
	}
	page.Heads = unique
	if !page.Exhausted {
		next := mail.RecoveryHeadCursor{LogicalMailbox: page.Heads[len(page.Heads)-1].LogicalMailbox}
		page.Next = &next
	}
	return page, page.Validate()
}

func (store *recoveryMemoryStore) RecoverDurableOperation(_ context.Context, _ identity.AccountID, id string, _ [32]byte, now time.Time) (mail.OperationJournal, error) {
	entry, found := store.entries[id]
	if !found {
		return mail.OperationJournal{}, mail.ErrNotFound
	}
	if current, known := store.authorityEpoch[entry.LogicalMailbox]; known && current != entry.AuthorityEpoch && entry.ProviderStartedAt == nil && !entry.State.Terminal() {
		if !entry.DraftChild.Empty() {
			for index, draft := range store.drafts {
				if draft.ID != entry.DraftChild.DraftID || draft.Revision != entry.DraftChild.ExpectedRevision+1 {
					return mail.OperationJournal{}, mail.ErrConflict
				}
				draft.Revision++
				draft.UpdatedAt = now
				switch entry.DraftChild.Action {
				case mail.DraftMutationSave:
					if draft.SyncState != mail.DraftAppendPending {
						return mail.OperationJournal{}, mail.ErrConflict
					}
					if draft.PreviousProviderRef == nil {
						draft.SyncState, draft.ProviderRef = mail.DraftLocal, nil
					} else {
						draft.SyncState, draft.ProviderRef, draft.PreviousProviderRef = mail.DraftAppended, draft.PreviousProviderRef, nil
					}
				case mail.DraftMutationDelete:
					if draft.SyncState != mail.DraftDeletePending {
						return mail.OperationJournal{}, mail.ErrConflict
					}
					draft.SyncState, draft.DeletedAt = mail.DraftAppended, nil
				case mail.DraftMutationSend:
					if draft.SyncState != mail.DraftSendPending {
						return mail.OperationJournal{}, mail.ErrConflict
					}
					draft.SyncState, draft.DeletedAt = mail.DraftAppended, nil
				default:
					return mail.OperationJournal{}, mail.ErrConflict
				}
				store.drafts[index] = draft
				break
			}
		}
		entry.State = mail.OperationConflicted
		entry.Result = encodedOutcomeForTest(draftConflictOutcome())
		entry.LeaseOwner, entry.LeaseExpiresAt = "", nil
		store.entries[id] = entry
		return entry, nil
	}
	if entry.State == mail.OperationExecuting {
		if entry.ProviderStartedAt == nil {
			entry.State = mail.OperationPending
			entry.AvailableAt = now
		} else {
			entry.State = mail.OperationReconciling
		}
		store.entries[id] = entry
	}
	return entry, nil
}

func (store *recoveryMemoryStore) ResolveDurableOperation(_ context.Context, _ identity.AccountID, id string, _ [32]byte, state mail.OperationState, result []byte, reference string, sentCopy vocabulary.SentCopyState) (mail.OperationJournal, error) {
	entry, found := store.entries[id]
	if !found {
		return mail.OperationJournal{}, mail.ErrNotFound
	}
	if !entry.DraftChild.Empty() {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	entry.State = state
	entry.Reconciled = true
	entry.Result = append([]byte(nil), result...)
	entry.ProviderReference = reference
	entry.SentCopyState = sentCopy
	store.entries[id] = entry
	return entry, nil
}

func (store *recoveryMemoryStore) ExpireUnresolvedOperation(_ context.Context, _ identity.AccountID, id string, _ [32]byte, now time.Time) (mail.OperationJournal, error) {
	entry, found := store.entries[id]
	if !found {
		return mail.OperationJournal{}, mail.ErrNotFound
	}
	if !entry.ReconciliationExpired(now) {
		return entry, nil
	}
	outcome := provider.UnobservedReconciliationOutcome(entry.Kind)
	result := encodedOutcomeForTest(outcome)
	if !entry.DraftChild.Empty() {
		expected := entry
		return store.FinalizeDraftChild(context.Background(), identity.AccountID{}, expected, "", outcome, result, now)
	}
	entry.State = journalState(outcome.State)
	entry.Result = result
	entry.Reconciled = false
	entry.SentCopyState = outcome.SentCopy
	store.entries[id] = entry
	return entry, nil
}

func (store *recoveryMemoryStore) ReadDraft(_ context.Context, _ identity.AccountID, id mail.DraftID) (mail.Draft, error) {
	for _, draft := range store.drafts {
		if draft.ID == id {
			return draft.Clone(), nil
		}
	}
	return mail.Draft{}, mail.ErrNotFound
}

func (store *recoveryMemoryStore) ReadDurableDraftRecoveryHead(ctx context.Context, account identity.AccountID, id mail.DraftID) (mail.Draft, bool, error) {
	draft, err := store.ReadDraft(ctx, account, id)
	if err != nil {
		return mail.Draft{}, false, err
	}
	if store.activeDraftChild(id) || (draft.SyncState != mail.DraftAppendPending && draft.SyncState != mail.DraftDeletePending && draft.SyncState != mail.DraftReconciling) {
		return draft, false, nil
	}
	for _, candidate := range store.drafts {
		if candidate.LogicalMailbox != draft.LogicalMailbox || candidate.ID == draft.ID || store.activeDraftChild(candidate.ID) || (candidate.SyncState != mail.DraftAppendPending && candidate.SyncState != mail.DraftDeletePending && candidate.SyncState != mail.DraftReconciling) {
			continue
		}
		if candidate.UpdatedAt.Before(draft.UpdatedAt) || candidate.UpdatedAt.Equal(draft.UpdatedAt) && candidate.ID < draft.ID {
			return draft, false, nil
		}
	}
	return draft, true, nil
}

func (store *recoveryMemoryStore) FinalizeDraftChild(_ context.Context, _ identity.AccountID, expected mail.OperationJournal, owner string, outcome provider.OperationOutcome, result []byte, now time.Time) (mail.OperationJournal, error) {
	if owner != "" {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	entry, found := store.entries[expected.ID]
	if !found || entry.Digest != expected.Digest || entry.LogicalMailbox != expected.LogicalMailbox || entry.AuthorityEpoch != expected.AuthorityEpoch || entry.Kind != expected.Kind || entry.DraftChild != expected.DraftChild || (entry.State != mail.OperationReconciling && !(entry.State == mail.OperationDeliveryUncertain && !entry.Reconciled)) {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	for index, current := range store.drafts {
		if current.ID != expected.DraftChild.DraftID {
			continue
		}
		next, changed, err := finalizeRecoveryMemoryDraftChild(current, expected.DraftChild, outcome, now.UTC())
		if err != nil {
			return mail.OperationJournal{}, err
		}
		if changed {
			store.drafts[index] = next
		}
		entry.State = journalState(outcome.State)
		entry.Result = append([]byte(nil), result...)
		entry.Reconciled = outcome.State != provider.OutcomeDeliveryUncertain
		entry.ProviderReference = outcome.ProviderReference
		entry.SentCopyState = outcome.SentCopy
		store.entries[entry.ID] = entry
		return entry, nil
	}
	return mail.OperationJournal{}, mail.ErrNotFound
}

func finalizeRecoveryMemoryDraftChild(current mail.Draft, evidence mail.DraftChildEvidence, outcome provider.OperationOutcome, now time.Time) (mail.Draft, bool, error) {
	if current.ID != evidence.DraftID || current.Revision < evidence.ExpectedRevision+1 {
		return mail.Draft{}, false, mail.ErrConflict
	}
	next := current.Clone()
	next.Revision++
	next.UpdatedAt = now
	if evidence.Action == mail.DraftMutationSend && current.SyncState == mail.DraftSendUncertain && current.Revision == evidence.ExpectedRevision+2 {
		if outcome.State == provider.OutcomeApplied {
			next.SyncState = mail.DraftDeletePending
			deleted := now
			next.DeletedAt = &deleted
		} else if outcome.State == provider.OutcomeRejected || outcome.State == provider.OutcomeConflicted {
			next.SyncState, next.DeletedAt = mail.DraftAppended, nil
		} else {
			return mail.Draft{}, false, mail.ErrConflict
		}
		return next, true, nil
	}
	if current.Revision != evidence.ExpectedRevision+1 {
		return mail.Draft{}, false, mail.ErrConflict
	}
	switch evidence.Action {
	case mail.DraftMutationSave:
		if current.SyncState != mail.DraftAppendPending || outcome.State != provider.OutcomeApplied || outcome.DestinationRawID == "" {
			return mail.Draft{}, false, mail.ErrConflict
		}
		next.ProviderRef = &mail.DraftProviderReference{Mailbox: evidence.AppendDestination, RawID: outcome.DestinationRawID}
		if next.PreviousProviderRef == nil {
			next.SyncState = mail.DraftAppended
		} else {
			next.SyncState = mail.DraftDeletePending
		}
	case mail.DraftMutationDelete:
		if current.SyncState != mail.DraftDeletePending || outcome.State != provider.OutcomeApplied {
			return mail.Draft{}, false, mail.ErrConflict
		}
		next.SyncState = mail.DraftDeleted
	case mail.DraftMutationSend:
		if current.SyncState != mail.DraftSendPending {
			return mail.Draft{}, false, mail.ErrConflict
		}
		switch outcome.State {
		case provider.OutcomeApplied:
			next.SyncState = mail.DraftDeletePending
			deleted := now
			next.DeletedAt = &deleted
		case provider.OutcomeDeliveryUncertain:
			next.SyncState = mail.DraftSendUncertain
		case provider.OutcomeRejected, provider.OutcomeConflicted:
			next.SyncState = mail.DraftAppended
		default:
			return mail.Draft{}, false, mail.ErrConflict
		}
	default:
		return mail.Draft{}, false, mail.ErrConflict
	}
	return next, true, nil
}

func (store *recoveryMemoryStore) ListDurableDraftRecoveryHeadPage(_ context.Context, _ identity.AccountID, after *mail.RecoveryHeadCursor, limit int) (mail.DraftRecoveryHeadPage, error) {
	store.draftRecoveryPageCalls++
	result := append([]mail.Draft(nil), store.drafts...)
	result = result[:0]
	for _, draft := range store.drafts {
		if store.activeDraftChild(draft.ID) {
			continue
		}
		if draft.SyncState == mail.DraftAppendPending || draft.SyncState == mail.DraftDeletePending || draft.SyncState == mail.DraftReconciling {
			result = append(result, draft)
		}
	}
	sort.Slice(result, func(left, right int) bool {
		if comparison := bytes.Compare(result[left].LogicalMailbox.Bytes(), result[right].LogicalMailbox.Bytes()); comparison != 0 {
			return comparison < 0
		}
		if !result[left].UpdatedAt.Equal(result[right].UpdatedAt) {
			return result[left].UpdatedAt.Before(result[right].UpdatedAt)
		}
		return result[left].ID < result[right].ID
	})
	unique := make([]mail.Draft, 0, len(result))
	seen := make(map[identity.LogicalMailboxID]struct{}, len(result))
	for _, draft := range result {
		if _, exists := seen[draft.LogicalMailbox]; exists {
			continue
		}
		seen[draft.LogicalMailbox] = struct{}{}
		if after != nil && bytes.Compare(draft.LogicalMailbox.Bytes(), after.LogicalMailbox.Bytes()) <= 0 {
			continue
		}
		unique = append(unique, draft)
	}
	page := mail.DraftRecoveryHeadPage{Exhausted: len(unique) <= limit}
	if len(unique) > limit {
		unique = unique[:limit]
	}
	page.Heads = unique
	if !page.Exhausted {
		next := mail.RecoveryHeadCursor{LogicalMailbox: page.Heads[len(page.Heads)-1].LogicalMailbox}
		page.Next = &next
	}
	return page, page.Validate()
}

func (store *recoveryMemoryStore) activeDraftChild(id mail.DraftID) bool {
	for _, entry := range store.entries {
		if entry.DraftChild.DraftID != id {
			continue
		}
		if entry.State == mail.OperationPending || entry.State == mail.OperationExecuting || entry.State == mail.OperationReconciling || (entry.State == mail.OperationDeliveryUncertain && !entry.Reconciled) {
			return true
		}
	}
	return false
}

func (store *recoveryMemoryStore) SaveDraft(_ context.Context, _ identity.AccountID, draft mail.Draft, expected uint64) error {
	for index, current := range store.drafts {
		if current.ID == draft.ID {
			if current.Revision != expected {
				return mail.ErrRevisionMismatch
			}
			store.drafts[index] = draft
			return nil
		}
	}
	return mail.ErrNotFound
}

type recoveryObserver struct {
	outcomes   map[string]provider.OperationOutcome
	drafts     map[mail.DraftID]mail.Draft
	calls      int
	seen       []string
	seenDrafts []mail.DraftID
}

func (observer *recoveryObserver) ObserveOperation(_ context.Context, entry mail.OperationJournal) (provider.OperationOutcome, bool, error) {
	observer.calls++
	observer.seen = append(observer.seen, entry.ID)
	outcome, found := observer.outcomes[entry.ID]
	return outcome, found, nil
}

func (observer *recoveryObserver) ObserveDraft(_ context.Context, draft mail.Draft) (mail.Draft, bool, error) {
	observer.seenDrafts = append(observer.seenDrafts, draft.ID)
	next, found := observer.drafts[draft.ID]
	return next, found, nil
}

func (observer *recoveryObserver) saw(id string) bool {
	for _, seen := range observer.seen {
		if seen == id {
			return true
		}
	}
	return false
}

func (observer *recoveryObserver) sawDraft(id mail.DraftID) bool {
	for _, seen := range observer.seenDrafts {
		if seen == id {
			return true
		}
	}
	return false
}

func observedAppendedDraft(current mail.Draft) mail.Draft {
	next := current.Clone()
	next.Revision++
	next.UpdatedAt = current.UpdatedAt.Add(time.Second)
	next.ProviderRef = &mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}, RawID: "observed"}
	next.SyncState = mail.DraftAppended
	return next
}

package mutation

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/limit"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	nodesession "github.com/allhappy-labs/plainpost/services/internal/node/session"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// TestMutationBatchRunsSignedChildrenInOrderAndStopsAtTheFirstTerminalChild
// protects the signed batch contract. Running later children after a rejected
// child would make one parent result describe an order the provider never saw.
func TestMutationBatchRunsSignedChildrenInOrderAndStopsAtTheFirstTerminalChild(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000031")
	logical := mutationMailbox(t, 41)
	children := []provider.Operation{
		mutationSetSeenOperation(logical, "untrusted-first"),
		mutationSetSeenOperation(logical, "untrusted-second"),
		mutationSetSeenOperation(logical, "untrusted-third"),
	}
	events := []string{}
	journal := &recordingJournal{events: &events}
	session := &recordingSession{events: &events, sequence: []recordedProviderResult{
		{outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}},
		{outcome: provider.OperationOutcome{State: provider.OutcomeRejected, Code: provider.CodePermissionDenied, SentCopy: provider.SentCopyNotApplicable}},
		{outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}},
	}}
	owner := mutationSessionOwner(t, logical, session)
	verified := VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "signed-parent-001", Operations: children}
	service, err := newTestService(journal, account, &recordingVerifier{events: &events, verified: verified}, []*nodesession.Owner{owner}, "batch-owner", time.Now)
	if err != nil {
		t.Fatal(err)
	}

	got, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), []byte("canonical-signed-parent-001"))
	want := provider.OperationOutcome{State: provider.OutcomeRejected, Code: provider.CodePermissionDenied, SentCopy: provider.SentCopyNotApplicable}
	if err != nil || got != want {
		t.Fatalf("Apply() = %#v, %v; want %#v, nil", got, err, want)
	}
	seen := session.operations()
	if len(seen) != 2 {
		t.Fatalf("provider child count = %d; want stop after first non-applied child", len(seen))
	}
	if journal.recordedParent.ID != verified.IdempotencyKey {
		t.Fatalf("first durable receipt ID = %q; want signed parent key %q before any child", journal.recordedParent.ID, verified.IdempotencyKey)
	}
	if firstProvider := indexOfEvent(events, "provider:apply"); firstProvider < 0 || firstProvider == 0 || events[0] != "verify" || events[1] != "record:pending" {
		t.Fatalf("parent receipt was not persisted before child/provider work: %#v", events)
	}
	for ordinal := range seen {
		if seen[ordinal].ID != deterministicChildOperationID(account, verified.IdempotencyKey, ordinal) {
			t.Fatalf("child %d ID = %q; want deterministic parent-bound ID", ordinal, seen[ordinal].ID)
		}
		if seen[ordinal].Kind != children[ordinal].Kind || !reflect.DeepEqual(seen[ordinal].SetFlags, children[ordinal].SetFlags) {
			t.Fatalf("child %d = %#v; want signed operation %#v", ordinal, seen[ordinal], children[ordinal])
		}
	}
}

// TestMutationBatchChildIDVectors pins the cross-process child ID derivation:
// SHA-256("Plainpost.NodeMutationChild.v1" || u32be(account length) || account
// || u32be(parent key length) || parent key || u32be(ordinal)), raw-base64url.
// A provider operation ID is never accepted from the wire.
func TestMutationBatchChildIDVectors(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000031")
	key := "signed-parent-001"
	want := []string{
		"43l5PwyoQ5XHSSUKRKe3rR54baGhxgmdVmuwo9wR0n0",
		"5rxhxowszdzaRlvAD4UdKqHN2PdVlFndv1dZa_apJ4w",
		"vkpj1SxVTg1G8y2iHLI0B_zbM_6Jh3A2caegZ4pAGsQ",
	}
	for ordinal, expected := range want {
		if got := deterministicChildOperationID(account, key, ordinal); got != expected {
			t.Fatalf("child vector %d = %q; want %q", ordinal, got, expected)
		}
	}
}

// TestMutationBatchParentReceiptReplaysTheExactAggregateOutcome makes the
// signed key (not a caller-controlled provider child ID) the durable parent
// identity and fences altered bytes before another provider command.
func TestMutationBatchParentReceiptReplaysTheExactAggregateOutcome(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000032")
	logical := mutationMailbox(t, 42)
	events := []string{}
	journal := &recordingJournal{events: &events}
	session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}}
	verified := VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "parent-replay-001", Operations: []provider.Operation{mutationSetSeenOperation(logical, "wire-selected-child")}}
	service, err := newTestService(journal, account, &recordingVerifier{events: &events, verified: verified}, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "parent-replay-owner", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	canonical := []byte("canonical-parent-replay-001")
	first, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical)
	if err != nil {
		t.Fatal(err)
	}
	second, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical)
	if err != nil || second != first || session.calls() != 1 {
		t.Fatalf("parent replay = %#v, %v; calls=%d; want exact terminal replay/no second provider call", second, err, session.calls())
	}
	if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), []byte("altered-parent-replay-001")); !errors.Is(err, ErrConflict) || session.calls() != 1 {
		t.Fatalf("altered parent replay = %v; calls=%d; want conflict/no provider call", err, session.calls())
	}
}

// A provider-started or reconciling child is an observation barrier. Its
// original durable reference may already be absent after the provider effect,
// so re-resolving signed semantics here could turn a recoverable outcome into
// an incorrect terminal parent conflict.
func TestMutationBatchLeavesProviderStartedAndReconcilingChildrenForRecovery(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000060")
	logical := mutationMailbox(t, 70)
	now := time.Date(2026, 8, 21, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name    string
		state   mail.OperationState
		draft   bool
		prepare func(*mail.OperationJournal)
		want    error
	}{
		{name: "message reconciling", state: mail.OperationReconciling, want: ErrReconciliationRequired},
		{name: "draft provider started", state: mail.OperationExecuting, draft: true, want: ErrReconciliationRequired},
		{name: "retry safe pending backoff", state: mail.OperationPending, prepare: func(entry *mail.OperationJournal) { entry.Attempt, entry.AvailableAt = 1, now.Add(time.Minute) }, want: ErrInProgress},
		{name: "other owner pre-provider lease", state: mail.OperationExecuting, prepare: func(entry *mail.OperationJournal) {
			expires := now.Add(time.Minute)
			entry.LeaseOwner, entry.LeaseExpiresAt = "other-owner", &expires
		}, want: ErrInProgress},
	} {
		t.Run(test.name, func(t *testing.T) {
			canonical := []byte("canonical-recovery-barrier-" + test.name)
			parent := VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "recovery-barrier-" + test.name, ChildCount: 1}
			principal := mutationTestPrincipal(t, account)
			childID := deterministicChildOperationID(account, parent.IdempotencyKey, 0)
			entry := mail.OperationJournal{
				ID:               childID,
				Digest:           mail.Digest(canonical),
				LogicalMailbox:   logical,
				AuthorityEpoch:   parent.AuthorityEpoch,
				Kind:             provider.OperationSetFlags,
				Canonical:        canonical,
				RecoveryEvidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: "INBOX", ProviderEpoch: 1, RawID: "recovery-barrier"},
				SignerDeviceID:   principal.ClientID,
				SignerTrustEpoch: principal.TrustEpoch,
				State:            test.state,
			}
			if test.draft {
				entry.Kind = provider.OperationAppend
				entry.RecoveryEvidence = mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMessageID, MessageID: "<recovery-barrier@example.test>"}
				entry.DraftChild = mail.DraftChildEvidence{DraftID: "recovery-barrier-draft", Action: mail.DraftMutationSave, ExpectedRevision: 0, AppendDestination: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}}
				now := time.Now().UTC()
				entry.ProviderStartedAt = &now
			}
			if test.prepare != nil {
				test.prepare(&entry)
			}
			events := []string{}
			journal := &recordingJournal{events: &events, entries: map[string]mail.OperationJournal{childID: entry}}
			session := &recordingSession{outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}}
			verifier := &replayVerifier{parent: parent, children: map[int]ResolvedChild{}}
			service, err := newTestService(journal, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "recovery-barrier-owner", func() time.Time { return now })
			if err != nil {
				t.Fatal(err)
			}
			if _, err := service.Apply(context.Background(), principal, canonical); !errors.Is(err, test.want) {
				t.Fatalf("Apply() = %v; want barrier %v", err, test.want)
			}
			if len(verifier.resolvedOrdinals) != 0 || session.calls() != 0 {
				t.Fatalf("recovery barrier re-resolved/reissued: ordinals=%#v calls=%d", verifier.resolvedOrdinals, session.calls())
			}
			if stored := journal.parents[parent.IdempotencyKey]; stored.State != mail.OperationPending {
				t.Fatalf("parent after recovery barrier = %#v; want pending", stored)
			}
		})
	}
}

// A resolver is a durable semantic adapter, not a second authority. Even if
// it is buggy or stale, its returned provider command must bind the signed
// logical mailbox before a child receipt or provider-start boundary exists.
func TestMutationBatchTerminalizesMisboundResolvedOperationBeforeChildRecord(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000061")
	logical := mutationMailbox(t, 71)
	foreign := mutationMailbox(t, 72)
	parent := VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "misbound-resolved-operation", ChildCount: 1}
	events := []string{}
	journal := &recordingJournal{events: &events}
	session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}}
	verifier := &replayVerifier{parent: parent, children: map[int]ResolvedChild{0: {Ordinal: 0, Operation: mutationSetSeenOperation(foreign, "misbound-provider-reference")}}}
	service, err := newTestService(journal, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "misbound-owner", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	canonical := []byte("canonical-misbound-resolved-operation")
	got, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical)
	if err != nil || got != draftConflictOutcome() {
		t.Fatalf("first Apply() = %#v, %v; want terminal conflict", got, err)
	}
	if len(journal.entries) != 0 || session.calls() != 0 {
		t.Fatalf("misbound resolved operation reached child/provider: entries=%#v provider=%d", journal.entries, session.calls())
	}
	if stored := journal.parents[parent.IdempotencyKey]; stored.State != mail.OperationConflicted {
		t.Fatalf("parent after invalid resolved operation = %#v; want terminal conflicted", stored)
	}
	if got, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical); err != nil || got != draftConflictOutcome() || len(verifier.resolvedOrdinals) != 1 || session.calls() != 0 {
		t.Fatalf("terminal replay = %#v, %v, resolves=%#v provider=%d; want exact replay without resolution/provider", got, err, verifier.resolvedOrdinals, session.calls())
	}
}

// The semantic resolver must never hand a UID-bearing IMAP command to the
// child journal without the private current server UIDVALIDITY. A later
// runtime RetrySafe response would leave the signed child pending forever,
// so this is a deterministic pre-record conflict. SMTP submit deliberately
// remains mailbox-free.
func TestMutationBatchRejectsMissingUIDValidityBeforeChildOrProvider(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000097")
	logical := mutationMailbox(t, 97)
	withUID := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: 17}
	withoutUID := provider.MailboxRef{Logical: logical, Provider: withUID.Provider}
	archive := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "ALL", Epoch: 2}, ExpectedUIDValidity: 18}
	withoutArchiveUID := provider.MailboxRef{Logical: logical, Provider: archive.Provider}
	ref := func(mailbox provider.MailboxRef, rawID string) provider.ProviderMessageRef {
		return provider.ProviderMessageRef{Mailbox: mailbox, RawID: rawID}
	}
	appendMessage := []byte("Message-ID: <uid-append@example.test>\r\nFrom: sender@example.test\r\nTo: recipient@example.test\r\n\r\nbody")
	cases := []struct {
		name      string
		operation provider.Operation
		wantValid bool
	}{
		{name: "set flags", operation: provider.Operation{ID: "missing-uid-flags", Kind: provider.OperationSetFlags, SetFlags: &provider.SetFlagsOperation{Ref: ref(withoutUID, "1"), Add: []provider.MessageFlag{provider.FlagSeen}}}},
		{name: "set labels", operation: provider.Operation{ID: "missing-uid-labels", Kind: provider.OperationSetLabels, SetLabels: &provider.SetLabelsOperation{Ref: ref(withoutUID, "2"), Add: []provider.ProviderLabel{{ID: "Work"}}}}},
		{name: "move source", operation: provider.Operation{ID: "missing-uid-move-source", Kind: provider.OperationMove, Move: &provider.MoveOperation{Ref: ref(withoutUID, "3"), Destination: archive}}},
		{name: "move destination", operation: provider.Operation{ID: "missing-uid-move-destination", Kind: provider.OperationMove, Move: &provider.MoveOperation{Ref: ref(withUID, "4"), Destination: withoutArchiveUID}}},
		{name: "delete", operation: provider.Operation{ID: "missing-uid-delete", Kind: provider.OperationDelete, Delete: &provider.DeleteOperation{Ref: ref(withoutUID, "5")}}},
		{name: "append", operation: provider.Operation{ID: "missing-uid-append", Kind: provider.OperationAppend, Append: &provider.AppendOperation{Destination: withoutArchiveUID, Message: appendMessage, MessageID: "<uid-append@example.test>", Purpose: provider.AppendDraft}}},
		{name: "submit remains mailbox free", operation: mutationSubmitOperation("mailbox-free-submit"), wantValid: true},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			parent := VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "missing-uid-" + test.name, ChildCount: 1}
			events := []string{}
			journal := &recordingJournal{events: &events}
			session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}}
			verifier := &replayVerifier{parent: parent, children: map[int]ResolvedChild{0: {Ordinal: 0, Operation: test.operation}}}
			service, err := newTestService(journal, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "missing-uid-owner", time.Now)
			if err != nil {
				t.Fatal(err)
			}
			canonical := []byte("canonical-" + test.name)
			got, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical)
			if test.wantValid {
				want := session.outcome
				if got != want || err != nil || len(journal.entries) != 1 || session.calls() != 1 {
					t.Fatalf("mailbox-free submit = %#v, %v; entries=%#v calls=%d; want normal applied child", got, err, journal.entries, session.calls())
				}
				return
			}
			if err != nil || got != draftConflictOutcome() {
				t.Fatalf("missing UIDVALIDITY Apply() = %#v, %v; want terminal conflict", got, err)
			}
			if len(journal.entries) != 0 || session.calls() != 0 {
				t.Fatalf("missing UIDVALIDITY reached child/provider: entries=%#v calls=%d", journal.entries, session.calls())
			}
			if stored := journal.parents[parent.IdempotencyKey]; stored.State != mail.OperationConflicted {
				t.Fatalf("missing UIDVALIDITY parent = %#v; want terminal conflict", stored)
			}
			if replay, replayErr := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical); replayErr != nil || replay != draftConflictOutcome() || len(verifier.resolvedOrdinals) != 1 || session.calls() != 0 {
				t.Fatalf("missing UIDVALIDITY replay = %#v, %v; resolves=%#v calls=%d; want exact terminal replay", replay, replayErr, verifier.resolvedOrdinals, session.calls())
			}
		})
	}
}

// A writer-epoch rotation can land after semantic resolution and before the
// durable child INSERT. The repository exposes that as ErrStaleEpoch; after a
// valid parent preflight it is deterministic semantic conflict, not a pending
// transient or a provider attempt.
func TestMutationBatchTerminalizesStaleAuthorityAtChildAdmission(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000063")
	logical := mutationMailbox(t, 74)
	parent := VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "stale-authority-child-admission", ChildCount: 1}
	events := []string{}
	journal := &recordingJournal{events: &events, recordErr: mail.ErrStaleEpoch}
	session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}}
	verifier := &replayVerifier{parent: parent, children: map[int]ResolvedChild{0: {Ordinal: 0, Operation: mutationSetSeenOperation(logical, "stale-authority-child")}}}
	service, err := newTestService(journal, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "stale-authority-owner", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	canonical := []byte("canonical-stale-authority-child-admission")
	for attempt := 0; attempt < 2; attempt++ {
		got, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical)
		if err != nil || got != draftConflictOutcome() {
			t.Fatalf("Apply attempt %d = %#v, %v; want terminal conflict", attempt+1, got, err)
		}
	}
	if len(verifier.resolvedOrdinals) != 1 || session.calls() != 0 || len(journal.entries) != 0 {
		t.Fatalf("stale admission replay resolved/provider/children = %#v/%d/%#v; want one resolution, zero provider/children", verifier.resolvedOrdinals, session.calls(), journal.entries)
	}
}

// An exact retry may reach an eligible no-provider child after its original
// semantic projection has disappeared or changed. The parent cannot simply
// terminalize around that active receipt: it must atomically conflict the
// child first so no later recovery/provider path can execute stale semantics.
func TestMutationBatchTerminalizesEligibleUnstartedChildWhenResolutionDrifts(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000078")
	logical := mutationMailbox(t, 76)
	now := time.Date(2026, 8, 21, 15, 0, 0, 0, time.UTC)
	canonical := []byte("canonical-unstarted-resolution-drift")
	parent := VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "unstarted-resolution-drift", ChildCount: 1}
	childID := deterministicChildOperationID(account, parent.IdempotencyKey, 0)
	principal := mutationTestPrincipal(t, account)
	old := mutationSetSeenOperation(logical, childID)
	entry, err := durableJournalEntry(canonical, VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 7, Operation: old}, principal)
	if err != nil {
		t.Fatal(err)
	}
	entry.State, entry.Attempt, entry.AvailableAt = mail.OperationPending, 1, now.Add(-time.Second)
	for _, test := range []struct {
		name     string
		verifier *replayVerifier
	}{
		{
			name:     "missing resolved membership",
			verifier: &replayVerifier{parent: parent, resolveErr: mail.ErrNotFound},
		},
		{
			name:     "resolver authorization rejection",
			verifier: &replayVerifier{parent: parent, resolveErr: ErrUnauthorized},
		},
		{
			name:     "invalid resolved ordinal",
			verifier: &replayVerifier{parent: parent, children: map[int]ResolvedChild{0: {Ordinal: 1, Operation: old}}},
		},
		{
			name: "misbound resolved operation",
			verifier: &replayVerifier{parent: parent, children: map[int]ResolvedChild{0: {Ordinal: 0, Operation: func() provider.Operation {
				misbound := mutationSetSeenOperation(mutationMailbox(t, 79), "misbound-provider-ref")
				misbound.SetFlags.Ref.RawID = "44"
				return misbound
			}()}}},
		},
		{
			name:     "draft pre-record conflict",
			verifier: &replayVerifier{parent: parent, children: map[int]ResolvedChild{0: {Ordinal: 0, Draft: &VerifiedDraft{Action: DraftDelete, DraftID: "missing-draft", ExpectedRevision: 1}}}},
		},
		{
			name: "changed immutable membership evidence",
			verifier: &replayVerifier{parent: parent, children: map[int]ResolvedChild{0: {Ordinal: 0, Operation: func() provider.Operation {
				changed := mutationSetSeenOperation(logical, "changed-provider-ref")
				changed.SetFlags.Ref.RawID = "43"
				return changed
			}()}}},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			events := []string{}
			journal := &recordingJournal{events: &events, entries: map[string]mail.OperationJournal{childID: cloneJournal(entry)}}
			session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}}
			service, err := newTestService(journal, account, test.verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "resolution-drift-owner", func() time.Time { return now })
			if err != nil {
				t.Fatal(err)
			}
			got, err := service.Apply(context.Background(), principal, canonical)
			if err != nil || got != draftConflictOutcome() || session.calls() != 0 {
				t.Fatalf("Apply() = %#v, %v, provider=%d; want terminal no-provider conflict", got, err, session.calls())
			}
			child := onlyJournalEntry(t, journal)
			if child.State != mail.OperationConflicted || child.ProviderStartedAt != nil || child.LeaseOwner != "" || child.LeaseExpiresAt != nil {
				t.Fatalf("unstarted resolution drift child = %#v; want terminal no-effect conflict", child)
			}
			if stored := journal.parents[parent.IdempotencyKey]; stored.State != mail.OperationConflicted {
				t.Fatalf("unstarted resolution drift parent = %#v; want terminal conflict", stored)
			}
		})
	}
}

func TestMutationBatchResolutionDriftUnwindsPreparedDraftBeforeChildAndParent(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000079")
	logical := mutationMailbox(t, 77)
	now := time.Date(2026, 8, 21, 15, 5, 0, 0, time.UTC)
	canonical := []byte("canonical-unstarted-draft-resolution-drift")
	parent := VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "unstarted-draft-resolution-drift", ChildCount: 1}
	childID := deterministicChildOperationID(account, parent.IdempotencyKey, 0)
	principal := mutationTestPrincipal(t, account)
	draft := mutationDraft(t, logical, "unstarted-drift-draft", 1)
	draft.SyncState = mail.DraftAppendPending
	evidence := mail.DraftChildEvidence{DraftID: draft.ID, Action: mail.DraftMutationSave, ExpectedRevision: 0, AppendDestination: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}}
	op := provider.Operation{ID: childID, Kind: provider.OperationAppend, Append: &provider.AppendOperation{Destination: provider.MailboxRef{Logical: logical, Provider: evidence.AppendDestination, ExpectedUIDValidity: 17}, Message: draft.RFC5322, MessageID: draft.RFCMessageID, Purpose: provider.AppendDraft}}
	entry, err := durableJournalEntry(canonical, VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 7, Operation: op, DraftChild: evidence}, principal)
	if err != nil {
		t.Fatal(err)
	}
	entry.State, entry.Attempt, entry.AvailableAt = mail.OperationPending, 1, now.Add(-time.Second)
	events := []string{}
	journal := &recordingJournal{events: &events, entries: map[string]mail.OperationJournal{childID: entry}, draftsByID: map[mail.DraftID]mail.Draft{draft.ID: draft}}
	service, err := newTestService(journal, account, &replayVerifier{parent: parent, resolveErr: mail.ErrNotFound}, []*nodesession.Owner{mutationSessionOwner(t, logical, &recordingSession{events: &events})}, "unstarted-draft-drift-owner", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	got, err := service.Apply(context.Background(), principal, canonical)
	if err != nil || got != draftConflictOutcome() {
		t.Fatalf("Apply() = %#v, %v; want terminal conflict", got, err)
	}
	stored := journal.draftsByID[draft.ID]
	child := onlyJournalEntry(t, journal)
	if stored.SyncState != mail.DraftLocal || stored.Revision != 2 || child.State != mail.OperationConflicted || indexOfEvent(events, "draft:local") > indexOfEvent(events, "complete:conflicted") {
		t.Fatalf("prepared draft resolution drift = draft %#v child %#v events=%#v; want draft final before child", stored, child, events)
	}
}

// Claim is the first receipt-owned authority admission fence after a child is
// recorded (and, for drafts, prepared). A rotation at that point must finalize
// the no-effect receipt atomically, rather than leave a prepared draft/lease
// behind for recovery or permit a provider command.
func TestMutationBatchTerminalizesStaleAuthorityAtClaim(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000091")
	logical := mutationMailbox(t, 81)
	base := retrySafePreparedDraft(t, logical)
	base.ProviderRef.RawID = "810"
	for _, test := range []struct {
		name      string
		resolved  ResolvedChild
		drafts    map[mail.DraftID]mail.Draft
		wantDraft mail.DraftSyncState
		wantOld   bool
	}{
		{
			name:     "message",
			resolved: ResolvedChild{Ordinal: 0, Operation: mutationSetSeenOperation(logical, "stale-at-claim-message")},
		},
		{
			name:     "save",
			resolved: ResolvedChild{Ordinal: 0, Draft: &VerifiedDraft{Action: DraftSave, Draft: mutationDraft(t, logical, "stale-at-claim-save", 1), DraftsDestination: provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}, ExpectedUIDValidity: 17}, ExpectedRevision: 0}},
			drafts:   map[mail.DraftID]mail.Draft{}, wantDraft: mail.DraftLocal,
		},
		{
			name:     "replacement save",
			resolved: ResolvedChild{Ordinal: 0, Draft: &VerifiedDraft{Action: DraftSave, Draft: mutationDraft(t, logical, string(base.ID), 4), DraftsDestination: provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 99}, ExpectedUIDValidity: 17}, ExpectedRevision: base.Revision}},
			drafts:   map[mail.DraftID]mail.Draft{base.ID: cloneDraft(base)}, wantDraft: mail.DraftAppended, wantOld: true,
		},
		{
			name:     "delete",
			resolved: ResolvedChild{Ordinal: 0, Draft: &VerifiedDraft{Action: DraftDelete, DraftID: base.ID, DraftMailbox: mutationDraftMailbox(logical, base.ProviderRef.Mailbox), ExpectedRevision: base.Revision}},
			drafts:   map[mail.DraftID]mail.Draft{base.ID: cloneDraft(base)}, wantDraft: mail.DraftAppended,
		},
		{
			name:     "send",
			resolved: ResolvedChild{Ordinal: 0, Draft: &VerifiedDraft{Action: DraftSend, DraftID: base.ID, ExpectedRevision: base.Revision}},
			drafts:   map[mail.DraftID]mail.Draft{base.ID: cloneDraft(base)}, wantDraft: mail.DraftAppended,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			parent := VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "stale-at-claim-" + test.name, ChildCount: 1}
			events := []string{}
			journal := &recordingJournal{events: &events, draftsByID: test.drafts, staleAtClaim: true}
			session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}}
			verifier := &replayVerifier{parent: parent, children: map[int]ResolvedChild{0: test.resolved}}
			service, err := newTestService(journal, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "stale-at-claim-owner", time.Now)
			if err != nil {
				t.Fatal(err)
			}
			canonical := []byte("canonical-stale-at-claim-" + test.name)
			for attempt := 0; attempt < 2; attempt++ {
				if got, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical); err != nil || got != draftConflictOutcome() {
					t.Fatalf("Apply attempt %d = %#v, %v; want terminal conflict", attempt+1, got, err)
				}
			}
			child := onlyJournalEntry(t, journal)
			if child.State != mail.OperationConflicted || child.ProviderStartedAt != nil || child.LeaseOwner != "" || child.LeaseExpiresAt != nil || session.calls() != 0 || len(verifier.resolvedOrdinals) != 1 {
				t.Fatalf("stale claim child/provider/replay = %#v/%d/%#v; want terminal no-I/O exact replay", child, session.calls(), verifier.resolvedOrdinals)
			}
			if stored := journal.parents[parent.IdempotencyKey]; stored.State != mail.OperationConflicted {
				t.Fatalf("stale claim parent = %#v; want terminal conflict", stored)
			}
			if terminal := indexOfEvent(events, "complete:conflicted"); terminal < 0 || terminal > indexOfEvent(events, "parent:conflicted") {
				t.Fatalf("stale claim completed parent before child: %#v", events)
			}
			if test.resolved.Draft != nil {
				draftID := draftIDForVerifiedDraft(*test.resolved.Draft)
				draft := journal.draftsByID[draftID]
				if draft.SyncState != test.wantDraft || draft.Revision != test.resolved.Draft.ExpectedRevision+2 || draft.DeletedAt != nil || indexOfEvent(events, "draft:"+string(test.wantDraft)) > indexOfEvent(events, "complete:conflicted") {
					t.Fatalf("stale claim %s draft finalization = %#v; events=%#v", test.name, draft, events)
				}
				if test.wantOld && (draft.ProviderRef == nil || draft.ProviderRef.RawID != base.ProviderRef.RawID || draft.PreviousProviderRef != nil) {
					t.Fatalf("stale replacement save did not restore the exact old provider reference: %#v", draft)
				}
			}
		})
	}
}

// A local provider-generation rollover is not an ordinary semantic conflict:
// a prepared replacement/delete must never restore the old raw UID as an
// appended ref. Claim returns the terminal child itself, then the service
// aggregates that exact private code and hands the released draft to current
// generation observation without re-resolving or issuing provider I/O.
func TestMutationBatchTerminalizesStaleProviderGenerationAtClaim(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000096")
	logical := mutationMailbox(t, 86)
	base := retrySafePreparedDraft(t, logical)
	base.ProviderRef = &mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}, RawID: "861"}
	newSave := mutationDraft(t, logical, "provider-generation-new-save", 0)
	tests := []struct {
		name        string
		resolved    ResolvedChild
		prepare     map[mail.DraftID]mail.Draft
		draftID     mail.DraftID
		wantState   mail.DraftSyncState
		wantOldRef  bool
		wantCleanup bool
	}{
		{
			name: "new save",
			resolved: ResolvedChild{Ordinal: 0, Draft: &VerifiedDraft{
				Action: DraftSave, Draft: cloneDraft(newSave), DraftsDestination: mutationDraftMailbox(logical, mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}), ExpectedRevision: 0,
			}},
			draftID: newSave.ID, wantState: mail.DraftLocal,
		},
		{
			name: "replacement save",
			resolved: ResolvedChild{Ordinal: 0, Draft: &VerifiedDraft{
				Action: DraftSave, Draft: mutationDraft(t, logical, string(base.ID), base.Revision+1),
				DraftsDestination: mutationDraftMailbox(logical, mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}), ExpectedRevision: base.Revision,
			}},
			prepare: map[mail.DraftID]mail.Draft{base.ID: cloneDraft(base)}, draftID: base.ID, wantState: mail.DraftReconciling, wantOldRef: true, wantCleanup: true,
		},
		{
			name: "delete",
			resolved: ResolvedChild{Ordinal: 0, Draft: &VerifiedDraft{
				Action: DraftDelete, DraftID: base.ID, DraftMailbox: mutationDraftMailbox(logical, base.ProviderRef.Mailbox), ExpectedRevision: base.Revision,
			}},
			prepare: map[mail.DraftID]mail.Draft{base.ID: cloneDraft(base)}, draftID: base.ID, wantState: mail.DraftReconciling, wantOldRef: true, wantCleanup: true,
		},
	}
	for _, boundary := range []struct {
		name  string
		apply func(*recordingJournal)
	}{
		{name: "claim", apply: func(journal *recordingJournal) { journal.staleProviderEpochAtClaim = true }},
		{name: "mark", apply: func(journal *recordingJournal) { journal.staleProviderEpochAtMark = true }},
	} {
		for _, test := range tests {
			boundary, test := boundary, test
			t.Run(boundary.name+"/"+test.name, func(t *testing.T) {
				parent := VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "provider-generation-" + boundary.name + "-" + test.name, ChildCount: 1}
				events := []string{}
				drafts := make(map[mail.DraftID]mail.Draft, len(test.prepare))
				for id, draft := range test.prepare {
					drafts[id] = cloneDraft(draft)
				}
				journal := &recordingJournal{events: &events, draftsByID: drafts}
				boundary.apply(journal)
				cleanup := &recordingDraftCleanup{events: &events}
				if !test.wantCleanup {
					// A new save has no stale provider ref to rebind. Calling the
					// runtime cleanup contract on DraftLocal would strand its parent,
					// so this strict fake turns any accidental call into a failure.
					cleanup.results = []error{errors.New("unexpected DraftLocal cleanup")}
				}
				session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}}
				verifier := &replayVerifier{parent: parent, children: map[int]ResolvedChild{0: test.resolved}}
				service, err := newTestService(journal, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "provider-generation-"+boundary.name+"-owner", time.Now, cleanup)
				if err != nil {
					t.Fatal(err)
				}
				canonical := []byte("canonical-provider-generation-" + boundary.name + "-" + test.name)
				for attempt := 0; attempt < 2; attempt++ {
					want := provider.OperationOutcome{State: provider.OutcomeConflicted, Code: provider.CodeProviderEpochChanged, SentCopy: provider.SentCopyNotApplicable}
					if got, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical); err != nil || got != want {
						t.Fatalf("Apply attempt %d = %#v, %v; want provider-generation terminal conflict", attempt+1, got, err)
					}
				}
				child := onlyJournalEntry(t, journal)
				if child.State != mail.OperationConflicted || child.ProviderStartedAt != nil || child.LeaseOwner != "" || child.LeaseExpiresAt != nil || session.calls() != 0 || len(verifier.resolvedOrdinals) != 1 {
					t.Fatalf("provider generation %s child/provider/replay = %#v/%d/%#v; want released terminal/no-I/O exact replay", boundary.name, child, session.calls(), verifier.resolvedOrdinals)
				}
				if stored := journal.parents[parent.IdempotencyKey]; stored.State != mail.OperationConflicted {
					t.Fatalf("provider generation %s parent = %#v; want terminal conflict", boundary.name, stored)
				}
				draft := journal.draftsByID[test.draftID]
				if draft.SyncState != test.wantState || draft.ProviderRef != nil || draft.DeletedAt != nil {
					t.Fatalf("provider generation %s draft = %#v; want safe %s final state", boundary.name, draft, test.wantState)
				}
				if test.wantOldRef {
					if draft.PreviousProviderRef == nil || *draft.PreviousProviderRef != *base.ProviderRef {
						t.Fatalf("provider generation %s draft = %#v; want exact old stale recovery evidence", boundary.name, draft)
					}
				} else if draft.PreviousProviderRef != nil {
					t.Fatalf("provider generation %s new save retained stale provider evidence: %#v", boundary.name, draft)
				}
				wantCleanup := []mail.DraftID(nil)
				if test.wantCleanup {
					wantCleanup = []mail.DraftID{test.draftID}
				}
				if got := cleanup.draftIDs(); !reflect.DeepEqual(got, wantCleanup) {
					t.Fatalf("provider generation cleanup targets = %#v; want %#v", got, wantCleanup)
				}
				wantExpectation := []DraftCleanupExpectation(nil)
				if test.wantCleanup {
					wantExpectation = []DraftCleanupExpectation{DraftCleanupProviderEpochRebind}
				}
				if got := cleanup.expectations(); !reflect.DeepEqual(got, wantExpectation) {
					t.Fatalf("provider generation cleanup expectation = %#v; want %#v", got, wantExpectation)
				}
			})
		}
	}
}

// A logical writer can rotate after this process has claimed a child but
// before it commits provider_started_at. The stale fence must atomically
// terminalize the exact child (and a prepared draft, where present) before it
// terminalizes the parent; otherwise a lease or draft prepare could outlive a
// deterministic no-I/O conflict.
func TestMutationBatchTerminalizesStaleAuthorityAtProviderStart(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000064")
	logical := mutationMailbox(t, 75)
	base := retrySafePreparedDraft(t, logical)
	base.ProviderRef.RawID = "750"
	for _, test := range []struct {
		name      string
		resolved  ResolvedChild
		drafts    map[mail.DraftID]mail.Draft
		wantDraft mail.DraftSyncState
		wantOld   bool
	}{
		{
			name:     "message",
			resolved: ResolvedChild{Ordinal: 0, Operation: mutationSetSeenOperation(logical, "stale-at-mark-message")},
		},
		{
			name:     "save",
			resolved: ResolvedChild{Ordinal: 0, Draft: &VerifiedDraft{Action: DraftSave, Draft: mutationDraft(t, logical, "stale-at-mark-save", 1), DraftsDestination: provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}, ExpectedUIDValidity: 17}, ExpectedRevision: 0}},
			drafts:   map[mail.DraftID]mail.Draft{}, wantDraft: mail.DraftLocal,
		},
		{
			name:     "replacement save",
			resolved: ResolvedChild{Ordinal: 0, Draft: &VerifiedDraft{Action: DraftSave, Draft: mutationDraft(t, logical, string(base.ID), 4), DraftsDestination: provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 99}, ExpectedUIDValidity: 17}, ExpectedRevision: base.Revision}},
			drafts:   map[mail.DraftID]mail.Draft{base.ID: cloneDraft(base)}, wantDraft: mail.DraftAppended, wantOld: true,
		},
		{
			name:     "delete",
			resolved: ResolvedChild{Ordinal: 0, Draft: &VerifiedDraft{Action: DraftDelete, DraftID: base.ID, DraftMailbox: mutationDraftMailbox(logical, base.ProviderRef.Mailbox), ExpectedRevision: base.Revision}},
			drafts:   map[mail.DraftID]mail.Draft{base.ID: cloneDraft(base)}, wantDraft: mail.DraftAppended,
		},
		{
			name:     "send",
			resolved: ResolvedChild{Ordinal: 0, Draft: &VerifiedDraft{Action: DraftSend, DraftID: base.ID, ExpectedRevision: base.Revision}},
			drafts:   map[mail.DraftID]mail.Draft{base.ID: cloneDraft(base)}, wantDraft: mail.DraftAppended,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			parent := VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "stale-at-mark-" + test.name, ChildCount: 1}
			events := []string{}
			journal := &recordingJournal{events: &events, draftsByID: test.drafts, staleAtMark: true}
			session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}}
			verifier := &replayVerifier{parent: parent, children: map[int]ResolvedChild{0: test.resolved}}
			service, err := newTestService(journal, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "stale-at-mark-owner", time.Now)
			if err != nil {
				t.Fatal(err)
			}
			canonical := []byte("canonical-stale-at-mark-" + test.name)
			for attempt := 0; attempt < 2; attempt++ {
				if got, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical); err != nil || got != draftConflictOutcome() {
					t.Fatalf("Apply attempt %d = %#v, %v; want terminal conflict", attempt+1, got, err)
				}
			}
			child := onlyJournalEntry(t, journal)
			if child.State != mail.OperationConflicted || child.ProviderStartedAt != nil || child.LeaseOwner != "" || child.LeaseExpiresAt != nil || session.calls() != 0 || len(verifier.resolvedOrdinals) != 1 {
				t.Fatalf("stale provider-start child/provider/replay = %#v/%d/%#v; want terminal no-I/O exact replay", child, session.calls(), verifier.resolvedOrdinals)
			}
			if stored := journal.parents[parent.IdempotencyKey]; stored.State != mail.OperationConflicted {
				t.Fatalf("stale provider-start parent = %#v; want terminal conflict", stored)
			}
			if test.resolved.Draft != nil {
				draftID := draftIDForVerifiedDraft(*test.resolved.Draft)
				draft := journal.draftsByID[draftID]
				if draft.SyncState != test.wantDraft || draft.Revision != test.resolved.Draft.ExpectedRevision+2 || draft.DeletedAt != nil || indexOfEvent(events, "draft:"+string(test.wantDraft)) > indexOfEvent(events, "complete:conflicted") {
					t.Fatalf("stale provider-start %s draft finalization = %#v; events=%#v", test.name, draft, events)
				}
				if test.wantOld && (draft.ProviderRef == nil || draft.ProviderRef.RawID != base.ProviderRef.RawID || draft.PreviousProviderRef != nil) {
					t.Fatalf("stale replacement save did not restore the exact old provider reference: %#v", draft)
				}
			}
		})
	}
}

// TestMutationBatchRejectsMoreThanTwoHundredChildrenBeforeTheParentReceipt
// catches a limit bypass which would turn one bounded protocol request into
// unbounded provider work.
func TestMutationBatchRejectsMoreThanTwoHundredChildrenBeforeTheParentReceipt(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000033")
	logical := mutationMailbox(t, 43)
	children := make([]provider.Operation, 201)
	for index := range children {
		children[index] = mutationSetSeenOperation(logical, "wire-child-"+string(rune('a'+index%26)))
	}
	events := []string{}
	journal := &recordingJournal{events: &events}
	session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}}
	verified := VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "too-many-children", Operations: children}
	service, err := newTestService(journal, account, &recordingVerifier{events: &events, verified: verified}, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "bound-owner", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), []byte("canonical-too-many-children")); err == nil {
		t.Fatal("201 children were accepted")
	}
	if len(journal.entries) != 0 || session.calls() != 0 {
		t.Fatalf("over-limit batch reached journal/provider: %#v / %d", journal.entries, session.calls())
	}
}

func TestMutationBatchAllowsExactlyTwoHundredChildren(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000035")
	logical := mutationMailbox(t, 45)
	children := make([]provider.Operation, 200)
	for index := range children {
		children[index] = mutationSetSeenOperation(logical, fmt.Sprintf("child-%03d", index))
	}
	events := []string{}
	journal := &recordingJournal{events: &events}
	session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}}
	verified := VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "exactly-two-hundred", Operations: children}
	service, err := newTestService(journal, account, &recordingVerifier{events: &events, verified: verified}, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "two-hundred-owner", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), []byte("canonical-exactly-two-hundred")); err != nil {
		t.Fatalf("exactly 200 child operations = %v", err)
	}
	if session.calls() != 200 {
		t.Fatalf("provider child calls = %d; want 200", session.calls())
	}
}

// TestMutationDraftSaveParsesAndPersistsBeforeProviderAppend protects exact
// recovery: the provider must receive the one parsed Message-ID/envelope from
// the persisted RFC 5322 bytes, never a second wire representation.
func TestMutationDraftSaveParsesAndPersistsBeforeProviderAppend(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000034")
	logical := mutationMailbox(t, 44)
	draft := mutationDraft(t, logical, "signed-draft-save", 1)
	events := []string{}
	journal := &recordingJournal{events: &events}
	session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, DestinationRawID: "1001", SentCopy: provider.SentCopyNotApplicable}}
	destination := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 99}, ExpectedUIDValidity: 17}
	verified := VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "draft-save-parent", Draft: &VerifiedDraft{Action: DraftSave, Draft: draft, DraftsDestination: destination, ExpectedRevision: 0}}
	service, err := newTestService(journal, account, &recordingVerifier{events: &events, verified: verified}, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "draft-owner", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), []byte("canonical-draft-save-parent")); err != nil {
		t.Fatalf("Apply(save draft) = %v", err)
	}
	saved := journal.savedDrafts()
	if len(saved) < 2 || saved[0].draft.SyncState != mail.DraftAppendPending || saved[0].draft.ProviderRef != nil || saved[0].draft.Revision != 1 {
		t.Fatalf("initial save did not persist append-pending at the expected first revision: %#v", saved)
	}
	if saved[1].draft.SyncState != mail.DraftAppended || saved[1].draft.ProviderRef == nil || saved[1].draft.ProviderRef.RawID != "1001" || saved[1].draft.Revision != 2 {
		t.Fatalf("initial save did not persist appended provider reference at the next revision: %#v", saved)
	}
	if appendPending := indexOfEvent(events, "draft:append_pending"); appendPending < 0 || appendPending > indexOfEvent(events, "provider:apply") {
		t.Fatalf("append-pending draft was not durable before append I/O: %#v", events)
	}
	if len(session.operations()) != 1 || session.operations()[0].Append == nil || session.operations()[0].Append.Destination != destination || string(session.operations()[0].Append.Message) != string(draft.RFC5322) || session.operations()[0].Append.MessageID != draft.RFCMessageID {
		t.Fatalf("provider draft append = %#v; want exact persisted RFC 5322 and Message-ID", session.operations())
	}
	if journal.recordedParent.ID != verified.IdempotencyKey {
		t.Fatalf("save-draft parent receipt = %q; want %q", journal.recordedParent.ID, verified.IdempotencyKey)
	}
}

func TestMutationDraftDeletePersistsTombstoneBeforeProviderDelete(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000038")
	logical := mutationMailbox(t, 48)
	draft := mutationDraft(t, logical, "signed-draft-delete", 1)
	draft.ProviderRef = &mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 99}, RawID: "1002"}
	draft.SyncState = mail.DraftAppended
	events := []string{}
	journal := &recordingJournal{events: &events, draftsByID: map[mail.DraftID]mail.Draft{draft.ID: draft}}
	session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}}
	verified := VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "draft-delete-parent", Draft: &VerifiedDraft{Action: DraftDelete, DraftID: draft.ID, DraftMailbox: mutationDraftMailbox(logical, draft.ProviderRef.Mailbox), ExpectedRevision: draft.Revision}}
	service, err := newTestService(journal, account, &recordingVerifier{events: &events, verified: verified}, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "draft-delete-parent-owner", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), []byte("canonical-draft-delete-parent")); err != nil {
		t.Fatalf("Apply(delete draft) = %v", err)
	}
	firstProvider := indexOfEvent(events, "provider:apply")
	firstTombstone := indexOfEvent(events, "draft:delete_pending")
	if firstTombstone < 0 || firstProvider < 0 || firstTombstone > firstProvider {
		t.Fatalf("draft tombstone/delete-pending was not durable before delete I/O: %#v", events)
	}
	operations := session.operations()
	if len(operations) != 1 || operations[0].Delete == nil || operations[0].Delete.Ref.Mailbox != mutationDraftMailbox(logical, draft.ProviderRef.Mailbox) || operations[0].Delete.Ref.RawID != draft.ProviderRef.RawID {
		t.Fatalf("draft delete = %#v; want persisted provider reference only", operations)
	}
	if journal.recordedParent.ID != verified.IdempotencyKey {
		t.Fatalf("delete-draft parent receipt = %q; want %q", journal.recordedParent.ID, verified.IdempotencyKey)
	}
	deleted := journal.draftsByID[draft.ID]
	if deleted.SyncState != mail.DraftDeleted || deleted.DeletedAt == nil || deleted.Revision != draft.Revision+2 {
		t.Fatalf("delete final draft = %#v; want deleted tombstone at revision %d", deleted, draft.Revision+2)
	}
}

func TestMutationDraftSendReadsPersistedExactRevisionAndLeavesUncertaintyTerminal(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000039")
	logical := mutationMailbox(t, 49)
	draft := mutationDraft(t, logical, "signed-draft-send", 3)
	draft.ProviderRef = &mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 99}, RawID: "1002"}
	draft.SyncState = mail.DraftAppended
	events := []string{}
	journal := &recordingJournal{events: &events, draftsByID: map[mail.DraftID]mail.Draft{draft.ID: draft}}
	uncertain := provider.OperationOutcome{State: provider.OutcomeDeliveryUncertain, Code: provider.CodeAcceptanceUnknown, SentCopy: provider.SentCopyUnknown}
	session := &recordingSession{events: &events, outcome: uncertain}
	verified := VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "draft-send-parent", Draft: &VerifiedDraft{Action: DraftSend, DraftID: draft.ID, ExpectedRevision: draft.Revision}}
	service, err := newTestService(journal, account, &recordingVerifier{events: &events, verified: verified}, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "draft-send-parent-owner", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	canonical := []byte("canonical-draft-send-parent")
	if got, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical); err != nil || got != uncertain {
		t.Fatalf("Apply(send draft) = %#v, %v; want delivery uncertainty", got, err)
	}
	operations := session.operations()
	if len(operations) != 1 || operations[0].Submit == nil || operations[0].Submit.MessageID != draft.RFCMessageID || string(operations[0].Submit.Message) != string(draft.RFC5322) {
		t.Fatalf("draft send = %#v; want exact persisted revision bytes", operations)
	}
	if got, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical); err != nil || got != uncertain || session.calls() != 1 {
		t.Fatalf("send uncertainty replay = %#v, %v; calls=%d; want exact terminal/no resend", got, err, session.calls())
	}
	if journal.recordedParent.ID != verified.IdempotencyKey {
		t.Fatalf("send-draft parent receipt = %q; want %q", journal.recordedParent.ID, verified.IdempotencyKey)
	}
	stored := journal.draftsByID[draft.ID]
	if stored.SyncState != mail.DraftSendUncertain || stored.Revision != draft.Revision+2 || !reflect.DeepEqual(stored.RFC5322, draft.RFC5322) || !reflect.DeepEqual(stored.ContentDigest, draft.ContentDigest) {
		t.Fatalf("delivery-uncertain send did not preserve exact consumed draft identity: %#v", stored)
	}
}

func TestMutationDraftSaveDeleteAndSendRejectMissingOrStalePersistedRevisionBeforeProvider(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000040")
	logical := mutationMailbox(t, 50)
	persisted := mutationDraft(t, logical, "revision-fenced-draft", 3)
	persisted.ProviderRef = &mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 99}, RawID: "1002"}
	persisted.SyncState = mail.DraftAppended
	// Another device sent it: the Node keeps the tombstone, and a device that still holds the
	// draft and reads its head can neither save over it nor send it again.
	sentAt := time.Now().UTC()
	sent := persisted
	sent.Revision, sent.SyncState, sent.DeletedAt = 5, mail.DraftDeletePending, &sentAt
	for _, test := range []struct {
		name     string
		action   DraftAction
		drafts   map[mail.DraftID]mail.Draft
		expected uint64
		child    bool
	}{
		{"save over a sent draft", DraftSave, map[mail.DraftID]mail.Draft{sent.ID: sent}, 5, true},
		{"send a sent draft", DraftSend, map[mail.DraftID]mail.Draft{sent.ID: sent}, 5, false},
		{"save stale revision", DraftSave, map[mail.DraftID]mail.Draft{persisted.ID: persisted}, 2, true},
		{"delete stale revision", DraftDelete, map[mail.DraftID]mail.Draft{persisted.ID: persisted}, 2, true},
		{"send stale revision", DraftSend, map[mail.DraftID]mail.Draft{persisted.ID: persisted}, 2, true},
		{"save missing draft", DraftSave, nil, 3, true},
		// Delete/send need an existing durable provider reference to build their
		// semantic child. A missing draft therefore conflicts at resolution, but
		// must still terminalize the minimal parent rather than leave a barrier.
		{"delete missing draft", DraftDelete, nil, 3, false},
		{"send missing draft", DraftSend, nil, 3, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			events := []string{}
			journal := &recordingJournal{events: &events, draftsByID: test.drafts}
			session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}}
			verifiedDraft := &VerifiedDraft{Action: test.action, DraftID: persisted.ID, ExpectedRevision: test.expected}
			if test.action == DraftSave {
				verifiedDraft.Draft = mutationDraft(t, logical, string(persisted.ID), test.expected+1)
				verifiedDraft.DraftsDestination = provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 99}, ExpectedUIDValidity: 17}
			} else if test.action == DraftDelete {
				verifiedDraft.DraftMailbox = mutationDraftMailbox(logical, persisted.ProviderRef.Mailbox)
			}
			verified := VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "revision-fence-" + test.name, Draft: verifiedDraft}
			service, err := newTestService(journal, account, &recordingVerifier{events: &events, verified: verified}, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "draft-revision-owner", time.Now)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), []byte("canonical-"+test.name)); err != nil || got != draftConflictOutcome() {
				t.Fatalf("Apply() = %#v, %v; want terminal exact persisted-revision conflict", got, err)
			}
			if session.calls() != 0 {
				t.Fatalf("stale/missing persisted draft reached provider: %d calls", session.calls())
			}
			// Record precedes draft preparation so a crash can prove signed child
			// ownership. A deterministic prepare rejection must therefore finish
			// that exact receipt (and its parent) rather than leave a pending child
			// that permanently hides this draft from generic lifecycle recovery.
			childID := deterministicChildOperationID(account, verified.IdempotencyKey, 0)
			journal.mu.Lock()
			child, childFound := journal.entries[childID]
			parent, parentFound := journal.parents[verified.IdempotencyKey]
			journal.mu.Unlock()
			if test.child && (!childFound || child.State != mail.OperationConflicted) {
				t.Fatalf("deterministic draft prepare conflict left child %#v; want terminal conflicted receipt", child)
			}
			if !test.child && childFound {
				t.Fatalf("missing draft unexpectedly recorded an incomplete child %#v", child)
			}
			if !parentFound || parent.State != mail.OperationConflicted {
				t.Fatalf("deterministic draft prepare conflict left parent %#v; want terminal conflicted receipt", parent)
			}
		})
	}
}

// Send consumes a draft revision before SMTP. A parent idempotency receipt is
// not an edit fence: a second signed parent key must never submit the exact
// same persisted RFC 5322 revision after a process restart.
func TestMutationDraftSendConsumesRevisionAcrossDistinctParentKeys(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000045")
	logical := mutationMailbox(t, 55)
	draft := mutationDraft(t, logical, "send-revision-consumed", 3)
	draft.ProviderRef = &mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 99}, RawID: "1002"}
	draft.SyncState = mail.DraftAppended
	parent := VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "send-revision-first", ChildCount: 1}
	events := []string{}
	journal := &recordingJournal{events: &events, draftsByID: map[mail.DraftID]mail.Draft{draft.ID: draft}}
	session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeAccepted, SentCopy: provider.SentCopyProviderManaged}}
	verifier := &replayVerifier{parent: parent, children: map[int]ResolvedChild{0: {Ordinal: 0, Draft: &VerifiedDraft{Action: DraftSend, DraftID: draft.ID, ExpectedRevision: draft.Revision}}}}
	service, err := newTestService(journal, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "send-revision-owner", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), []byte("canonical-send-revision-first")); err != nil {
		t.Fatalf("first send = %v", err)
	}
	if beforeSubmit := indexOfEvent(events, "draft:send_pending"); beforeSubmit < 0 || beforeSubmit > indexOfEvent(events, "provider:apply") {
		t.Fatalf("send revision was not durably consumed before SMTP: %#v", events)
	}
	if indexOfEvent(events, "draft:delete_pending") < indexOfEvent(events, "provider:apply") || indexOfEvent(events, "draft:delete_pending") > indexOfEvent(events, "complete:applied") {
		t.Fatalf("applied send did not durably enter delete cleanup before terminal child receipt: %#v", events)
	}
	consumed := journal.draftsByID[draft.ID]
	if consumed.SyncState != mail.DraftDeletePending || consumed.DeletedAt == nil || consumed.Revision != draft.Revision+2 || !bytes.Equal(consumed.RFC5322, draft.RFC5322) || !bytes.Equal(consumed.ContentDigest, draft.ContentDigest) || consumed.RFCMessageID != draft.RFCMessageID {
		t.Fatalf("consumed draft = %#v; want tombstoned delete cleanup with exact persisted identity at revision %d", consumed, draft.Revision+2)
	}
	// A distinct signed parent cannot consume the revision that send already
	// fenced, even though it has a different idempotency key and canonical body.
	verifier.parent = VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "send-revision-second", ChildCount: 1}
	verifier.children[0] = ResolvedChild{Ordinal: 0, Draft: &VerifiedDraft{Action: DraftSend, DraftID: draft.ID, ExpectedRevision: draft.Revision}}
	if got, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), []byte("canonical-send-revision-second")); err != nil || got != draftConflictOutcome() {
		t.Fatalf("cross-key old-revision send = %#v, %v; want terminal conflicted outcome", got, err)
	}
	if session.calls() != 1 {
		t.Fatalf("cross-key old-revision send reached provider: %d calls", session.calls())
	}
}

// A send signed for the revision a save is still filing (the Node answered the large
// save pending) is "not yet": nothing is recorded or submitted, and a replay once the save
// is applied sends it. A save that ended any other way leaves the send a conflict.
func TestMutationDraftSendWaitsForTheSaveItNames(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000046")
	logical := mutationMailbox(t, 56)
	filing := mutationDraft(t, logical, "send-after-filing", 4)
	filing.SyncState = mail.DraftAppendPending
	parent := VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "send-after-filing", ChildCount: 1}
	events := []string{}
	journal := &recordingJournal{events: &events, draftsByID: map[mail.DraftID]mail.Draft{filing.ID: filing}}
	session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeAccepted, SentCopy: provider.SentCopyProviderManaged}}
	verifier := &replayVerifier{parent: parent, children: map[int]ResolvedChild{0: {Ordinal: 0, Draft: &VerifiedDraft{Action: DraftSend, DraftID: filing.ID, ExpectedRevision: 5}}}}
	service, err := newTestService(journal, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "send-after-filing-owner", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	principal := mutationTestPrincipal(t, account)
	if _, err := service.Apply(context.Background(), principal, []byte("canonical-send-after-filing")); !errors.Is(err, ErrInProgress) {
		t.Fatalf("send during the save's filing = %v; want in progress", err)
	}
	if session.calls() != 0 || indexOfEvent(events, "draft:send_pending") >= 0 {
		t.Fatalf("a send waiting for its save started: calls=%d events=%v", session.calls(), events)
	}
	filed := filing.Clone()
	filed.Revision, filed.SyncState = 5, mail.DraftAppended
	filed.ProviderRef = &mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}, RawID: "9"}
	journal.draftsByID[filing.ID] = filed
	if got, err := service.Apply(context.Background(), principal, []byte("canonical-send-after-filing")); err != nil || got.State != provider.OutcomeApplied || session.calls() != 1 {
		t.Fatalf("send replayed after the filing = %#v, %v, calls=%d; want sent once", got, err, session.calls())
	}
	// A save that went back to local (never filed) does not produce the revision.
	local := mutationDraft(t, logical, "send-after-local", 4)
	journal.draftsByID[local.ID] = local
	verifier.parent = VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "send-after-local", ChildCount: 1}
	verifier.children[0] = ResolvedChild{Ordinal: 0, Draft: &VerifiedDraft{Action: DraftSend, DraftID: local.ID, ExpectedRevision: 5}}
	if got, err := service.Apply(context.Background(), principal, []byte("canonical-send-after-local")); err != nil || got != draftConflictOutcome() {
		t.Fatalf("send of a local draft = %#v, %v; want conflicted", got, err)
	}
}

func TestMutationDraftRevisionOverflowFailsBeforeChildOrProvider(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000055")
	logical := mutationMailbox(t, 65)
	for _, test := range []struct {
		name     string
		action   DraftAction
		expected uint64
	}{
		{"save", DraftSave, ^uint64(0) - 1},
		{"save max", DraftSave, ^uint64(0)},
		{"delete", DraftDelete, ^uint64(0) - 1},
		{"delete max", DraftDelete, ^uint64(0)},
		{"send", DraftSend, ^uint64(0) - 2},
		{"send max", DraftSend, ^uint64(0)},
	} {
		t.Run(test.name, func(t *testing.T) {
			events := []string{}
			journal := &recordingJournal{events: &events}
			session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}}
			parent := VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "overflow-" + test.name, ChildCount: 1}
			verified := &VerifiedDraft{Action: test.action, DraftID: mail.DraftID("overflow-" + test.name), ExpectedRevision: test.expected}
			if test.action == DraftSave {
				verified.Draft = mutationDraft(t, logical, "overflow-save", 1)
				verified.DraftsDestination = provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}, ExpectedUIDValidity: 17}
			}
			service, err := newTestService(journal, account, &replayVerifier{parent: parent, children: map[int]ResolvedChild{0: {Ordinal: 0, Draft: verified}}}, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "overflow-owner", time.Now)
			if err != nil {
				t.Fatal(err)
			}
			got, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), []byte("canonical-overflow-"+test.name))
			if err != nil || got != draftConflictOutcome() {
				t.Fatalf("overflow Apply() = %#v, %v; want terminal conflict", got, err)
			}
			if session.calls() != 0 || len(journal.entries) != 0 {
				t.Fatalf("overflow reached child/provider: entries=%#v calls=%d", journal.entries, session.calls())
			}
			if parent := journal.parents["overflow-"+test.name]; parent.State != mail.OperationConflicted {
				t.Fatalf("overflow parent = %#v; want conflicted terminal receipt", parent)
			}
		})
	}
}

// The client resolver reaches this path only after canonical preflight and
// transcript verification. RFC parsing failures are therefore a signed,
// deterministic semantic conflict, never a transient provider outage. The
// parent receipt makes the result exactly replayable without a child/provider
// side effect.
func TestMutationMalformedSignedDraftSemanticFailureTerminalizesParent(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000057")
	logical := mutationMailbox(t, 67)
	parent := VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "malformed-signed-draft", ChildCount: 1}
	events := []string{}
	journal := &recordingJournal{events: &events}
	session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}}
	verifier := &replayVerifier{parent: parent, children: map[int]ResolvedChild{}, resolveErr: ErrInvalidRequest}
	service, err := newTestService(journal, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "malformed-signed-draft-owner", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	canonical := []byte("canonical-malformed-signed-draft")
	first, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical)
	if err != nil || first != draftConflictOutcome() {
		t.Fatalf("first malformed signed draft Apply() = %#v, %v; want terminal conflict", first, err)
	}
	second, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical)
	if err != nil || second != first {
		t.Fatalf("malformed signed draft replay = %#v, %v; want exact terminal replay", second, err)
	}
	if len(journal.entries) != 0 || session.calls() != 0 || verifier.resolvedOrdinals == nil || len(verifier.resolvedOrdinals) != 1 {
		t.Fatalf("malformed signed draft reached child/provider or re-resolved replay: entries=%#v calls=%d resolutions=%#v", journal.entries, session.calls(), verifier.resolvedOrdinals)
	}
	if stored := journal.parents[parent.IdempotencyKey]; stored.State != mail.OperationConflicted {
		t.Fatalf("malformed signed draft parent = %#v; want terminal conflicted receipt", stored)
	}
}

// A generic post-append/delete cleanup belongs to the runtime supervisor, not
// to signed provider execution. The child must nevertheless remain a parent
// barrier until that supervisor has durably cleaned the exact released draft.
func TestMutationAppliedDraftChildrenRequireRuntimeCleanupBeforeParentTerminal(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000058")
	logical := mutationMailbox(t, 68)
	for _, test := range []struct {
		name    string
		prepare func() (VerifiedParent, *VerifiedDraft, map[mail.DraftID]mail.Draft, provider.OperationOutcome)
	}{
		{
			name: "replacement save",
			prepare: func() (VerifiedParent, *VerifiedDraft, map[mail.DraftID]mail.Draft, provider.OperationOutcome) {
				old := mutationDraft(t, logical, "cleanup-replacement", 3)
				oldRef := mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 99}, RawID: "1003"}
				old.ProviderRef, old.SyncState = &oldRef, mail.DraftAppended
				next := mutationDraft(t, logical, string(old.ID), 4)
				return VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "cleanup-replacement-parent", ChildCount: 1}, &VerifiedDraft{Action: DraftSave, Draft: next, DraftsDestination: provider.MailboxRef{Logical: logical, Provider: oldRef.Mailbox, ExpectedUIDValidity: 17}, ExpectedRevision: old.Revision}, map[mail.DraftID]mail.Draft{old.ID: old}, provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, DestinationRawID: "1004", SentCopy: provider.SentCopyNotApplicable}
			},
		},
		{
			name: "applied send",
			prepare: func() (VerifiedParent, *VerifiedDraft, map[mail.DraftID]mail.Draft, provider.OperationOutcome) {
				draft := mutationDraft(t, logical, "cleanup-send", 3)
				ref := mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 99}, RawID: "1005"}
				draft.ProviderRef, draft.SyncState = &ref, mail.DraftAppended
				return VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "cleanup-send-parent", ChildCount: 1}, &VerifiedDraft{Action: DraftSend, DraftID: draft.ID, ExpectedRevision: draft.Revision}, map[mail.DraftID]mail.Draft{draft.ID: draft}, provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeAccepted, SentCopy: provider.SentCopyProviderManaged}
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			parent, draft, drafts, outcome := test.prepare()
			events := []string{}
			journal := &recordingJournal{events: &events, draftsByID: drafts}
			session := &recordingSession{events: &events, outcome: outcome}
			cleanup := &recordingDraftCleanup{events: &events}
			verifier := &replayVerifier{parent: parent, children: map[int]ResolvedChild{0: {Ordinal: 0, Draft: draft}}}
			service, err := newTestService(journal, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "cleanup-owner-"+test.name, time.Now, cleanup)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), []byte("canonical-"+test.name)); err != nil || got != outcome {
				t.Fatalf("Apply() = %#v, %v; want applied draft result", got, err)
			}
			if !reflect.DeepEqual(cleanup.draftIDs(), []mail.DraftID{draftIDForVerifiedDraft(*draft)}) {
				t.Fatalf("cleanup targets = %#v; want exact released draft", cleanup.draftIDs())
			}
			childDone, cleanupDone, parentDone := indexOfEvent(events, "complete:applied"), indexOfEvent(events, "cleanup:"+string(draftIDForVerifiedDraft(*draft))), indexOfEvent(events, "parent:applied")
			if childDone < 0 || cleanupDone < childDone || parentDone < cleanupDone {
				t.Fatalf("cleanup/parent ordering = %#v; want child terminal -> cleanup -> parent terminal", events)
			}
		})
	}
}

func TestMutationCleanupFailureKeepsParentPendingAndTerminalChildReplayRetriggersIt(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000059")
	logical := mutationMailbox(t, 69)
	draft := mutationDraft(t, logical, "cleanup-replay", 3)
	ref := mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 99}, RawID: "1006"}
	draft.ProviderRef, draft.SyncState = &ref, mail.DraftAppended
	parent := VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "cleanup-replay-parent", ChildCount: 1}
	events := []string{}
	journal := &recordingJournal{events: &events, draftsByID: map[mail.DraftID]mail.Draft{draft.ID: draft}}
	session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeAccepted, SentCopy: provider.SentCopyProviderManaged}}
	cleanup := &recordingDraftCleanup{events: &events, results: []error{ErrReconciliationRequired, nil}}
	verifier := &replayVerifier{parent: parent, children: map[int]ResolvedChild{0: {Ordinal: 0, Draft: &VerifiedDraft{Action: DraftSend, DraftID: draft.ID, ExpectedRevision: draft.Revision}}}}
	service, err := newTestService(journal, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "cleanup-replay-owner", time.Now, cleanup)
	if err != nil {
		t.Fatal(err)
	}
	canonical := []byte("canonical-cleanup-replay")
	if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical); !errors.Is(err, ErrReconciliationRequired) {
		t.Fatalf("cleanup failure Apply() = %v; want pending reconciliation error", err)
	}
	if stored := journal.parents[parent.IdempotencyKey]; stored.State != mail.OperationPending || session.calls() != 1 {
		t.Fatalf("cleanup failure parent/provider = %#v / %d; want pending parent and one provider call", stored, session.calls())
	}
	if got, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical); err != nil || got.State != provider.OutcomeApplied {
		t.Fatalf("cleanup replay Apply() = %#v, %v; want terminal applied parent", got, err)
	}
	if session.calls() != 1 || !reflect.DeepEqual(verifier.resolvedOrdinals, []int{0}) || !reflect.DeepEqual(cleanup.draftIDs(), []mail.DraftID{draft.ID, draft.ID}) {
		t.Fatalf("cleanup replay reissued semantic/provider work: calls=%d resolved=%#v cleanup=%#v", session.calls(), verifier.resolvedOrdinals, cleanup.draftIDs())
	}
}

func TestMutationDraftSendPersistsUncertainAndRejectedRecoveryStatesBeforeTerminalReceipt(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000046")
	logical := mutationMailbox(t, 56)
	base := mutationDraft(t, logical, "send-state-boundary", 3)
	base.ProviderRef = &mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 99}, RawID: "1002"}
	base.SyncState = mail.DraftAppended
	for _, test := range []struct {
		name    string
		outcome provider.OperationOutcome
		state   mail.DraftSyncState
	}{
		{"delivery uncertain", provider.OperationOutcome{State: provider.OutcomeDeliveryUncertain, Code: provider.CodeAcceptanceUnknown, SentCopy: provider.SentCopyUnknown}, mail.DraftSendUncertain},
		{"definitive rejection", provider.OperationOutcome{State: provider.OutcomeRejected, Code: provider.CodePermissionDenied, SentCopy: provider.SentCopyNotApplicable}, mail.DraftAppended},
	} {
		t.Run(test.name, func(t *testing.T) {
			events := []string{}
			journal := &recordingJournal{events: &events, draftsByID: map[mail.DraftID]mail.Draft{base.ID: base}}
			session := &recordingSession{events: &events, outcome: test.outcome}
			parent := VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "send-state-" + test.name, ChildCount: 1}
			verifier := &replayVerifier{parent: parent, children: map[int]ResolvedChild{0: {Ordinal: 0, Draft: &VerifiedDraft{Action: DraftSend, DraftID: base.ID, ExpectedRevision: base.Revision}}}}
			service, err := newTestService(journal, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "send-state-owner", time.Now)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), []byte("canonical-"+test.name)); err != nil {
				t.Fatalf("Apply() = %v", err)
			}
			if stored := journal.draftsByID[base.ID]; stored.SyncState != test.state || stored.Revision != base.Revision+2 || !bytes.Equal(stored.RFC5322, base.RFC5322) || !bytes.Equal(stored.ContentDigest, base.ContentDigest) {
				t.Fatalf("post-send durable state = %#v; want %q with exact content identity at revision %d", stored, test.state, base.Revision+2)
			} else if test.state == mail.DraftSendUncertain && stored.DeletedAt != nil {
				t.Fatalf("delivery-uncertain send must remain non-deleted: %#v", stored)
			} else if test.state == mail.DraftAppended && stored.DeletedAt != nil {
				t.Fatalf("definitive-rejection restore must remain editable: %#v", stored)
			}
			if stateEvent := indexOfEvent(events, "draft:"+string(test.state)); stateEvent < 0 || stateEvent > indexOfEvent(events, "complete:"+string(test.outcome.State)) {
				t.Fatalf("post-send recovery state was not durable before terminal child receipt: %#v", events)
			}
		})
	}
}

func TestMutationDraftSendUnknownProviderErrorFinalizesOnlyThroughAtomicDraftChildPath(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000054")
	logical := mutationMailbox(t, 64)
	draft := mutationDraft(t, logical, "unknown-send", 3)
	draft.ProviderRef = &mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 99}, RawID: "1007"}
	draft.SyncState = mail.DraftAppended
	events := []string{}
	journal := &recordingJournal{events: &events, draftsByID: map[mail.DraftID]mail.Draft{draft.ID: draft}}
	session := &recordingSession{events: &events, err: errors.New("smtp transport disconnected")}
	parent := VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "unknown-send-parent", ChildCount: 1}
	verifier := &replayVerifier{parent: parent, children: map[int]ResolvedChild{0: {Ordinal: 0, Draft: &VerifiedDraft{Action: DraftSend, DraftID: draft.ID, ExpectedRevision: draft.Revision}}}}
	service, err := newTestService(journal, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "unknown-send-owner", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	got, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), []byte("canonical-unknown-send"))
	want := provider.OperationOutcome{State: provider.OutcomeDeliveryUncertain, Code: provider.CodeAcceptanceUnknown, SentCopy: provider.SentCopyUnknown}
	if err != nil || got != want {
		t.Fatalf("unknown send = %#v, %v; want delivery uncertainty", got, err)
	}
	if journal.completed != 0 {
		t.Fatalf("generic Complete calls = %d; want zero after atomic draft-child finalizer", journal.completed)
	}
	child := onlyJournalEntry(t, journal)
	if child.State != mail.OperationDeliveryUncertain || child.Reconciled {
		t.Fatalf("unknown send child = %#v; want unreconciled terminal uncertainty", child)
	}
	stored := journal.draftsByID[draft.ID]
	if stored.SyncState != mail.DraftSendUncertain || stored.Revision != draft.Revision+2 {
		t.Fatalf("unknown send draft = %#v; want final send uncertainty before child terminal", stored)
	}
}

func TestMutationDraftSaveReplacementPreservesOldReferenceUntilNewAppendThenCleanup(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000047")
	logical := mutationMailbox(t, 57)
	old := mutationDraft(t, logical, "replace-draft", 2)
	old.ProviderRef = &mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 98}, RawID: "1008"}
	old.SyncState = mail.DraftAppended
	next := mutationDraft(t, logical, string(old.ID), 3)
	next.RFC5322 = []byte("Message-ID: <replace-new@example.test>\r\nFrom: sender@example.test\r\nTo: recipient@example.test\r\nSubject: replacement\r\n\r\nnew exact body")
	next.RFCMessageID = "<replace-new@example.test>"
	digest := mail.Digest(next.RFC5322)
	next.ContentDigest = digest[:]
	destination := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 99}, ExpectedUIDValidity: 17}
	parent := VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "draft-replacement", ChildCount: 1}
	events := []string{}
	journal := &recordingJournal{events: &events, draftsByID: map[mail.DraftID]mail.Draft{old.ID: old}}
	session := &recordingSession{events: &events, sequence: []recordedProviderResult{
		{outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, DestinationRawID: "1009", SentCopy: provider.SentCopyNotApplicable}},
		{outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}},
	}}
	verifier := &replayVerifier{parent: parent, children: map[int]ResolvedChild{0: {Ordinal: 0, Draft: &VerifiedDraft{Action: DraftSave, Draft: next, DraftsDestination: destination, ExpectedRevision: old.Revision}}}}
	service, err := newTestService(journal, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "draft-replacement-owner", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), []byte("canonical-draft-replacement")); err != nil {
		t.Fatalf("replacement save = %v", err)
	}
	saved := journal.savedDrafts()
	if len(saved) == 0 || saved[0].draft.SyncState != mail.DraftAppendPending || saved[0].draft.PreviousProviderRef == nil || *saved[0].draft.PreviousProviderRef != *old.ProviderRef || saved[0].draft.ProviderRef != nil {
		t.Fatalf("replacement append-pending draft = %#v; want old provider ref retained before append", saved)
	}
	operations := session.operations()
	if len(operations) != 1 || operations[0].Append == nil || operations[0].Append.Destination != destination || string(operations[0].Append.Message) != string(next.RFC5322) {
		t.Fatalf("replacement provider operations = %#v; want only the owned append of the new exact RFC", operations)
	}
	appendPersist := indexOfEvent(events, "draft:append_pending")
	firstProvider := indexOfEvent(events, "provider:apply")
	deletePersist := indexOfEvent(events, "draft:delete_pending")
	childTerminal := indexOfEvent(events, "complete:applied")
	if appendPersist < 0 || appendPersist > firstProvider || deletePersist < firstProvider || childTerminal < deletePersist || indexOfEventAfter(events, "provider:apply", firstProvider) >= 0 {
		t.Fatalf("replacement durable ordering = %#v; want append-pending -> append -> delete-pending -> child terminal, with generic cleanup deferred", events)
	}
}

// A child receipt is the ownership proof for a draft prepare. If recording it
// fails, no pending state may be written; an otherwise identical retry starts
// afresh rather than normalizing an unowned pending draft.
func TestMutationDraftChildReceiptPrecedesDraftPrepare(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000048")
	logical := mutationMailbox(t, 58)
	base := mutationDraft(t, logical, "prepare-receipt-boundary", 3)
	base.ProviderRef = &mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 99}, RawID: "1010"}
	base.SyncState = mail.DraftAppended
	for _, test := range []struct {
		name      string
		draft     *VerifiedDraft
		persisted map[mail.DraftID]mail.Draft
	}{
		{"save", &VerifiedDraft{Action: DraftSave, Draft: mutationDraft(t, logical, "prepare-save", 1), DraftsDestination: provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 99}, ExpectedUIDValidity: 17}, ExpectedRevision: 0}, map[mail.DraftID]mail.Draft{}},
		{"delete", &VerifiedDraft{Action: DraftDelete, DraftID: base.ID, DraftMailbox: mutationDraftMailbox(logical, base.ProviderRef.Mailbox), ExpectedRevision: base.Revision}, map[mail.DraftID]mail.Draft{base.ID: base}},
		{"send", &VerifiedDraft{Action: DraftSend, DraftID: base.ID, ExpectedRevision: base.Revision}, map[mail.DraftID]mail.Draft{base.ID: base}},
	} {
		t.Run(test.name, func(t *testing.T) {
			events := []string{}
			before := make(map[mail.DraftID]mail.Draft, len(test.persisted))
			for id, draft := range test.persisted {
				before[id] = cloneDraft(draft)
			}
			journal := &recordingJournal{events: &events, draftsByID: test.persisted, failRecord: true}
			session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, DestinationRawID: "1011", SentCopy: provider.SentCopyNotApplicable}}
			parent := VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "prepare-boundary-" + test.name, ChildCount: 1}
			verifier := &replayVerifier{parent: parent, children: map[int]ResolvedChild{0: {Ordinal: 0, Draft: test.draft}}}
			service, err := newTestService(journal, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "prepare-boundary-owner", time.Now)
			if err != nil {
				t.Fatal(err)
			}
			canonical := []byte("canonical-prepare-boundary-" + test.name)
			if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical); err == nil {
				t.Fatal("expected child receipt failure")
			}
			id := test.draft.DraftID
			if id == "" {
				id = test.draft.Draft.ID
			}
			if original, existed := before[id]; existed {
				if got := journal.draftsByID[id]; !reflect.DeepEqual(got, original) {
					t.Fatalf("receipt failure changed persisted draft: %#v; want %#v", got, original)
				}
			} else if _, exists := journal.draftsByID[id]; exists {
				t.Fatalf("receipt failure created unowned draft prepare: %#v", journal.draftsByID[id])
			}
			journal.failRecord = false
			if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical); err != nil {
				t.Fatalf("exact retry after receipt failure = %v", err)
			}
			if session.calls() != 1 {
				t.Fatalf("resumed child provider calls = %d; want exactly one", session.calls())
			}
		})
	}
}

// Once a child receipt exists, a successful durable prepare may resume only
// through that child. This injects the crash window after prepare and before
// Claim/MarkProviderStarted/provider I/O.
func TestMutationDraftPreparedChildResumesAfterPreProviderFailure(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000050")
	logical := mutationMailbox(t, 60)
	draft := mutationDraft(t, logical, "prepared-after-record", 1)
	events := []string{}
	journal := &recordingJournal{events: &events, draftsByID: map[mail.DraftID]mail.Draft{}, failClaim: true}
	session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, DestinationRawID: "1012", SentCopy: provider.SentCopyNotApplicable}}
	parent := VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "prepared-after-record-parent", ChildCount: 1}
	verifier := &replayVerifier{parent: parent, children: map[int]ResolvedChild{0: {Ordinal: 0, Draft: &VerifiedDraft{Action: DraftSave, Draft: draft, DraftsDestination: provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 99}, ExpectedUIDValidity: 17}, ExpectedRevision: 0}}}}
	service, err := newTestService(journal, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "prepared-after-record-owner", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	canonical := []byte("canonical-prepared-after-record")
	if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical); err == nil {
		t.Fatal("expected pre-provider claim failure")
	}
	if stored := journal.draftsByID[draft.ID]; stored.SyncState != mail.DraftAppendPending {
		t.Fatalf("prepared draft = %#v; want append_pending", stored)
	}
	childID := deterministicChildOperationID(account, parent.IdempotencyKey, 0)
	if child, found := journal.entries[childID]; !found || child.Digest != mail.Digest(canonical) || child.LogicalMailbox != logical || child.AuthorityEpoch != parent.AuthorityEpoch {
		t.Fatalf("prepared child receipt = %#v found=%t; want exact parent-bound receipt", child, found)
	}
	journal.failClaim = false
	if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical); err != nil {
		t.Fatalf("prepared child exact resume = %v", err)
	}
}

func TestMutationEveryPreparedDraftActionResumesAfterPreClaimFailure(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000051")
	logical := mutationMailbox(t, 61)
	base := retrySafePreparedDraft(t, logical)
	for _, test := range []struct {
		name      string
		verified  *VerifiedDraft
		drafts    map[mail.DraftID]mail.Draft
		wantState mail.DraftSyncState
	}{
		{"save", &VerifiedDraft{Action: DraftSave, Draft: mutationDraft(t, logical, "preclaim-save", 1), DraftsDestination: provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 99}, ExpectedUIDValidity: 17}, ExpectedRevision: 0}, map[mail.DraftID]mail.Draft{}, mail.DraftAppendPending},
		{"delete", &VerifiedDraft{Action: DraftDelete, DraftID: base.ID, DraftMailbox: mutationDraftMailbox(logical, base.ProviderRef.Mailbox), ExpectedRevision: base.Revision}, map[mail.DraftID]mail.Draft{base.ID: base}, mail.DraftDeletePending},
		{"send", &VerifiedDraft{Action: DraftSend, DraftID: base.ID, ExpectedRevision: base.Revision}, map[mail.DraftID]mail.Draft{base.ID: base}, mail.DraftSendPending},
	} {
		t.Run(test.name, func(t *testing.T) {
			events := []string{}
			journal := &recordingJournal{events: &events, draftsByID: test.drafts, failClaim: true}
			session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, DestinationRawID: "1013", SentCopy: provider.SentCopyNotApplicable}}
			parent := VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "preclaim-" + test.name, ChildCount: 1}
			service, err := newTestService(journal, account, &replayVerifier{parent: parent, children: map[int]ResolvedChild{0: {Ordinal: 0, Draft: test.verified}}}, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "preclaim-owner", time.Now)
			if err != nil {
				t.Fatal(err)
			}
			canonical := []byte("canonical-preclaim-" + test.name)
			if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical); err == nil {
				t.Fatal("expected pre-claim interruption")
			}
			id := test.verified.DraftID
			if id == "" {
				id = test.verified.Draft.ID
			}
			if got := journal.draftsByID[id]; got.SyncState != test.wantState {
				t.Fatalf("prepared %s draft = %#v; want %q", test.name, got, test.wantState)
			}
			journal.failClaim = false
			if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical); err != nil {
				t.Fatalf("prepared %s resume = %v", test.name, err)
			}
			if session.calls() != 1 {
				t.Fatalf("prepared %s provider calls = %d; want one", test.name, session.calls())
			}
		})
	}
}

func TestMutationDraftDefinitiveRejectionPersistsSafeFinalStateBeforeChildTerminal(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000052")
	logical := mutationMailbox(t, 62)
	base := retrySafePreparedDraft(t, logical)
	for _, test := range []struct {
		name      string
		verified  *VerifiedDraft
		drafts    map[mail.DraftID]mail.Draft
		wantState mail.DraftSyncState
	}{
		{"new save", &VerifiedDraft{Action: DraftSave, Draft: mutationDraft(t, logical, "rejected-new-save", 1), DraftsDestination: provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 99}, ExpectedUIDValidity: 17}, ExpectedRevision: 0}, map[mail.DraftID]mail.Draft{}, mail.DraftLocal},
		{"replacement save", &VerifiedDraft{Action: DraftSave, Draft: mutationDraft(t, logical, string(base.ID), 4), DraftsDestination: provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 99}, ExpectedUIDValidity: 17}, ExpectedRevision: base.Revision}, map[mail.DraftID]mail.Draft{base.ID: base}, mail.DraftAppended},
		{"delete", &VerifiedDraft{Action: DraftDelete, DraftID: base.ID, DraftMailbox: mutationDraftMailbox(logical, base.ProviderRef.Mailbox), ExpectedRevision: base.Revision}, map[mail.DraftID]mail.Draft{base.ID: base}, mail.DraftAppended},
	} {
		t.Run(test.name, func(t *testing.T) {
			events := []string{}
			journal := &recordingJournal{events: &events, draftsByID: test.drafts}
			session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeRejected, Code: provider.CodePermissionDenied, SentCopy: provider.SentCopyNotApplicable}}
			parent := VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "rejected-draft-" + test.name, ChildCount: 1}
			service, err := newTestService(journal, account, &replayVerifier{parent: parent, children: map[int]ResolvedChild{0: {Ordinal: 0, Draft: test.verified}}}, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "rejected-draft-owner", time.Now)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), []byte("canonical-rejected-draft-"+test.name)); err != nil {
				t.Fatalf("rejected %s = %v", test.name, err)
			}
			id := test.verified.DraftID
			if id == "" {
				id = test.verified.Draft.ID
			}
			stored := journal.draftsByID[id]
			if stored.SyncState != test.wantState || stored.Revision != test.verified.ExpectedRevision+2 {
				t.Fatalf("rejected %s durable state = %q revision %d; want %q revision %d; events=%#v", test.name, stored.SyncState, stored.Revision, test.wantState, test.verified.ExpectedRevision+2, events)
			}
			if test.name == "replacement save" && (stored.ProviderRef == nil || stored.ProviderRef.RawID != base.ProviderRef.RawID || stored.PreviousProviderRef != nil) {
				t.Fatalf("replacement rejection did not restore its exact old provider reference: %#v", stored)
			}
			if final := indexOfEvent(events, "draft:"+string(test.wantState)); final < 0 || final > indexOfEvent(events, "complete:rejected") {
				t.Fatalf("rejected %s final state was not durable before child terminal: %#v", test.name, events)
			}
		})
	}
}

func TestMutationDraftRetrySafeResumesPreparedChildWithoutReprepare(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000049")
	logical := mutationMailbox(t, 59)
	for _, test := range []struct {
		name      string
		draft     *VerifiedDraft
		persisted map[mail.DraftID]mail.Draft
	}{
		{"save", &VerifiedDraft{Action: DraftSave, Draft: mutationDraft(t, logical, "retry-safe-save", 1), DraftsDestination: provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 99}, ExpectedUIDValidity: 17}, ExpectedRevision: 0}, map[mail.DraftID]mail.Draft{}},
		{"delete", &VerifiedDraft{Action: DraftDelete, DraftID: retrySafePreparedDraft(t, logical).ID, DraftMailbox: mutationDraftMailbox(logical, mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 99}), ExpectedRevision: 3}, map[mail.DraftID]mail.Draft{retrySafePreparedDraft(t, logical).ID: retrySafePreparedDraft(t, logical)}},
		{"send", &VerifiedDraft{Action: DraftSend, DraftID: retrySafePreparedDraft(t, logical).ID, ExpectedRevision: 3}, map[mail.DraftID]mail.Draft{retrySafePreparedDraft(t, logical).ID: retrySafePreparedDraft(t, logical)}},
	} {
		t.Run(test.name, func(t *testing.T) {
			events := []string{}
			journal := &recordingJournal{events: &events, draftsByID: test.persisted}
			session := &recordingSession{events: &events, sequence: []recordedProviderResult{{err: provider.NewError(provider.TagUnavailable, provider.RetrySafe, time.Second, nil)}, {outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, DestinationRawID: "1014", SentCopy: provider.SentCopyNotApplicable}}}}
			parent := VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "retry-safe-prepared-" + test.name, ChildCount: 1}
			verifier := &replayVerifier{parent: parent, children: map[int]ResolvedChild{0: {Ordinal: 0, Draft: test.draft}}}
			service, err := newTestService(journal, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "retry-safe-prepared-owner", time.Now)
			if err != nil {
				t.Fatal(err)
			}
			canonical := []byte("canonical-retry-safe-prepared-" + test.name)
			if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical); !errors.Is(err, ErrProviderUnavailable) {
				t.Fatalf("first retry-safe apply = %v", err)
			}
			childID := deterministicChildOperationID(account, parent.IdempotencyKey, 0)
			journal.mu.Lock()
			child := journal.entries[childID]
			child.AvailableAt = time.Time{}
			journal.entries[childID] = child
			journal.mu.Unlock()
			if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical); err != nil {
				t.Fatalf("retry-safe prepared child replay = %v", err)
			}
		})
	}
}

// Replacement save has a non-nil old provider ref only after its first
// prepare. Both a pre-claim crash and a RetrySafe backoff must recognize that
// exact staged replacement through the already-recorded child, retain its old
// ref, and resume a single append rather than treating its own revision as a
// stale request.
func TestMutationDraftReplacementSaveResumesPreparedChildWithoutLosingOldReference(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000062")
	logical := mutationMailbox(t, 73)
	for _, test := range []struct {
		name        string
		first       recordedProviderResult
		prepareOnly bool
	}{
		{name: "pre claim crash", prepareOnly: true},
		{name: "retry safe backoff", first: recordedProviderResult{err: provider.NewError(provider.TagUnavailable, provider.RetrySafe, time.Second, nil)}},
	} {
		t.Run(test.name, func(t *testing.T) {
			old := mutationDraft(t, logical, "replacement-retry-"+test.name, 3)
			old.ProviderRef = &mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 99}, RawID: "1015"}
			old.SyncState = mail.DraftAppended
			next := mutationDraft(t, logical, string(old.ID), old.Revision+1)
			next.RFC5322 = []byte("Message-ID: <replacement-retry-" + strings.ReplaceAll(test.name, " ", "-") + "@example.test>\r\nFrom: sender@example.test\r\nTo: recipient@example.test\r\n\r\nnew body")
			next.RFCMessageID = "<replacement-retry-" + strings.ReplaceAll(test.name, " ", "-") + "@example.test>"
			digest := mail.Digest(next.RFC5322)
			next.ContentDigest = digest[:]
			parent := VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "replacement-retry-" + strings.ReplaceAll(test.name, " ", "-"), ChildCount: 1}
			verified := &VerifiedDraft{Action: DraftSave, Draft: next, DraftsDestination: provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 99}, ExpectedUIDValidity: 17}, ExpectedRevision: old.Revision}
			events := []string{}
			journal := &recordingJournal{events: &events, draftsByID: map[mail.DraftID]mail.Draft{old.ID: old}, failClaim: test.prepareOnly}
			sequence := []recordedProviderResult{{outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, DestinationRawID: "1016", SentCopy: provider.SentCopyNotApplicable}}}
			if !test.prepareOnly {
				sequence = append([]recordedProviderResult{test.first}, sequence...)
			}
			session := &recordingSession{events: &events, sequence: sequence}
			verifier := &replayVerifier{parent: parent, children: map[int]ResolvedChild{0: {Ordinal: 0, Draft: verified}}}
			service, err := newTestService(journal, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "replacement-retry-owner", time.Now)
			if err != nil {
				t.Fatal(err)
			}
			canonical := []byte("canonical-" + parent.IdempotencyKey)
			if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical); err == nil {
				t.Fatal("first prepared replacement interruption was accepted")
			}
			childID := deterministicChildOperationID(account, parent.IdempotencyKey, 0)
			if prepared := journal.draftsByID[old.ID]; prepared.SyncState != mail.DraftAppendPending || prepared.PreviousProviderRef == nil || *prepared.PreviousProviderRef != *old.ProviderRef {
				t.Fatalf("prepared replacement = %#v; want old reference retained", prepared)
			}
			if test.prepareOnly {
				journal.failClaim = false
			} else {
				journal.mu.Lock()
				child := journal.entries[childID]
				child.AvailableAt = time.Time{}
				journal.entries[childID] = child
				journal.mu.Unlock()
			}
			got, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical)
			if err != nil || got.State != provider.OutcomeApplied {
				t.Fatalf("exact prepared replacement replay = %#v, %v; want applied", got, err)
			}
			wantCalls := 1
			if !test.prepareOnly {
				// RetrySafe proves the first provider call had no effect; one
				// fresh claim/provider call after the durable deadline is allowed.
				wantCalls = 2
			}
			if session.calls() != wantCalls {
				t.Fatalf("replacement resumed provider calls = %d; want %d total calls with at most one resumed append", session.calls(), wantCalls)
			}
			if len(verifier.resolvedOrdinals) != 2 {
				t.Fatalf("replacement replay resolution calls = %#v; want original and reclaimable retry", verifier.resolvedOrdinals)
			}
		})
	}
}

func retrySafePreparedDraft(t *testing.T, logical identity.LogicalMailboxID) mail.Draft {
	t.Helper()
	draft := mutationDraft(t, logical, "retry-safe-persisted", 3)
	draft.ProviderRef = &mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 99}, RawID: "751"}
	draft.SyncState = mail.DraftAppended
	return draft
}

// TestMutationBatchReplaysOnlyTheTerminalPrefixAfterChildReceiptCrash proves
// child receipts, not process memory, are the recovery cursor. A crash while
// recording child two must preserve the applied child-one prefix and continue
// at child two after restart/retry.
func TestMutationBatchReplaysOnlyTheTerminalPrefixAfterChildReceiptCrash(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000041")
	logical := mutationMailbox(t, 51)
	events := []string{}
	journal := &recordingJournal{events: &events, failRecordAfter: 2}
	session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}}
	verified := VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "child-receipt-crash", Operations: []provider.Operation{mutationSetSeenOperation(logical, "first"), mutationSetSeenOperation(logical, "second")}}
	service, err := newTestService(journal, account, &recordingVerifier{events: &events, verified: verified}, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "child-crash-owner", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	canonical := []byte("canonical-child-receipt-crash")
	if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical); !errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("first Apply() = %v; want child-two receipt crash", err)
	}
	if session.calls() != 1 {
		t.Fatalf("provider calls before child-two receipt crash = %d; want terminal prefix one", session.calls())
	}
	journal.failRecordAfter = 0
	if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical); err != nil {
		t.Fatalf("retry after child receipt crash = %v", err)
	}
	if session.calls() != 2 {
		t.Fatalf("retry did not resume only missing child: provider calls=%d", session.calls())
	}
}

// TestMutationBatchResumesOnlyTheTerminalChildPrefixAfterParentCompletionCrash
// protects the parent receipt recovery boundary. After all terminal child
// receipts exist but parent completion fails, retry must not repeat provider
// commands simply to reconstruct the aggregate outcome.
func TestMutationBatchResumesOnlyTheTerminalChildPrefixAfterParentCompletionCrash(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000036")
	logical := mutationMailbox(t, 46)
	events := []string{}
	journal := &recordingJournal{events: &events, failParentTransition: true}
	session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}}
	verified := VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "parent-completion-crash", Operations: []provider.Operation{mutationSetSeenOperation(logical, "one"), mutationSetSeenOperation(logical, "two")}}
	service, err := newTestService(journal, account, &recordingVerifier{events: &events, verified: verified}, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "completion-crash-owner", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	canonical := []byte("canonical-parent-completion-crash")
	if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical); !errors.Is(err, ErrConflict) {
		t.Fatalf("first Apply() = %v; want parent completion failure", err)
	}
	if session.calls() != 2 {
		t.Fatalf("first provider calls = %d; want terminal prefix of two", session.calls())
	}
	journal.failParentTransition = false
	if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical); err != nil {
		t.Fatalf("parent completion retry = %v", err)
	}
	if session.calls() != 2 {
		t.Fatalf("completion retry repeated terminal child provider calls: %d", session.calls())
	}
}

func TestMutationBatchDeliveryUncertaintyStopsLaterChildrenAndReplaysTerminally(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000037")
	logical := mutationMailbox(t, 47)
	events := []string{}
	journal := &recordingJournal{events: &events}
	uncertain := provider.OperationOutcome{State: provider.OutcomeDeliveryUncertain, Code: provider.CodeAcceptanceUnknown, SentCopy: provider.SentCopyUnknown}
	session := &recordingSession{events: &events, sequence: []recordedProviderResult{
		{outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}},
		{outcome: uncertain},
		{outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}},
	}}
	verified := VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "parent-uncertain", Operations: []provider.Operation{mutationSetSeenOperation(logical, "one"), mutationSubmitOperation("two"), mutationSetSeenOperation(logical, "three")}}
	service, err := newTestService(journal, account, &recordingVerifier{events: &events, verified: verified}, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "uncertain-owner", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	canonical := []byte("canonical-parent-uncertain")
	if got, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical); err != nil || got != uncertain {
		t.Fatalf("Apply() = %#v, %v; want terminal delivery uncertainty", got, err)
	}
	if session.calls() != 2 {
		t.Fatalf("delivery uncertainty reached later child: %d provider calls", session.calls())
	}
	if got, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical); err != nil || got != uncertain || session.calls() != 2 {
		t.Fatalf("uncertain replay = %#v, %v; calls=%d; want exact terminal/no resend", got, err, session.calls())
	}
}

func indexOfEvent(events []string, want string) int {
	for index, value := range events {
		if value == want {
			return index
		}
	}
	return -1
}

func indexOfEventAfter(events []string, want string, after int) int {
	for index := after + 1; index < len(events); index++ {
		if events[index] == want {
			return index
		}
	}
	return -1
}

// Terminal replay must keep the authentication gate but must not re-resolve
// a provider reference that a prior delete/archive was allowed to remove.
func TestMutationTerminalParentReplaySkipsSemanticResolutionAfterFreshPreflight(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000042")
	logical := mutationMailbox(t, 52)
	parent := VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "terminal-replay-parent", ChildCount: 1}
	events := []string{}
	journal := &recordingJournal{events: &events}
	session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}}
	verifier := &replayVerifier{parent: parent, children: map[int]ResolvedChild{0: {Ordinal: 0, Operation: mutationSetSeenOperation(logical, "resolved-only-once")}}}
	service, err := newTestService(journal, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "terminal-replay-owner", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	principal := mutationTestPrincipal(t, account)
	canonical := []byte("canonical-terminal-replay")
	first, err := service.Apply(context.Background(), principal, canonical)
	if err != nil {
		t.Fatal(err)
	}
	// Model the legitimate post-delete projection: durable semantic lookup is
	// now unavailable, while the signed parent receipt is already terminal.
	verifier.resolveErr = mail.ErrNotFound
	second, err := service.Apply(context.Background(), principal, canonical)
	if err != nil || second != first || session.calls() != 1 {
		t.Fatalf("terminal replay = %#v, %v; provider calls=%d; want exact stored outcome/no resolution-side effect", second, err, session.calls())
	}
	if verifier.preflightCalls != 2 || !reflect.DeepEqual(verifier.resolvedOrdinals, []int{0}) {
		t.Fatalf("terminal replay preflight/resolution = %d/%#v; want fresh preflight and no second resolution", verifier.preflightCalls, verifier.resolvedOrdinals)
	}
	if _, err := service.Apply(context.Background(), principal, []byte("altered-terminal-replay")); !errors.Is(err, ErrConflict) {
		t.Fatalf("altered signed-parent bytes = %v; want conflict", err)
	}
	if verifier.preflightCalls != 3 || !reflect.DeepEqual(verifier.resolvedOrdinals, []int{0}) || session.calls() != 1 {
		t.Fatalf("altered replay bypassed preflight or touched resolver/provider: preflight=%d resolve=%#v calls=%d", verifier.preflightCalls, verifier.resolvedOrdinals, session.calls())
	}
}

// All children may already be terminal when a process crashes before the
// minimal parent receipt transition. A retry can aggregate those child receipts
// without asking a now-deleted provider reference to resolve again.
func TestMutationParentCompletionRetryAggregatesTerminalChildrenWithoutResolution(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000043")
	logical := mutationMailbox(t, 53)
	parent := VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "parent-completion-no-resolve", ChildCount: 2}
	events := []string{}
	journal := &recordingJournal{events: &events, failParentTransition: true}
	session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}}
	verifier := &replayVerifier{parent: parent, children: map[int]ResolvedChild{
		0: {Ordinal: 0, Operation: mutationSetSeenOperation(logical, "resolved-child-one")},
		1: {Ordinal: 1, Operation: mutationSetSeenOperation(logical, "resolved-child-two")},
	}}
	service, err := newTestService(journal, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "parent-completion-no-resolve-owner", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	canonical := []byte("canonical-parent-completion-no-resolve")
	if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical); !errors.Is(err, ErrConflict) {
		t.Fatalf("first Apply() = %v; want parent-transition crash", err)
	}
	if session.calls() != 2 || !reflect.DeepEqual(verifier.resolvedOrdinals, []int{0, 1}) {
		t.Fatalf("first attempt child work = calls=%d resolutions=%#v; want two terminal children", session.calls(), verifier.resolvedOrdinals)
	}
	journal.failParentTransition = false
	verifier.resolveErr = mail.ErrNotFound
	if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical); err != nil {
		t.Fatalf("parent completion retry = %v", err)
	}
	if session.calls() != 2 || !reflect.DeepEqual(verifier.resolvedOrdinals, []int{0, 1}) {
		t.Fatalf("completion retry resolved/replayed terminal children: calls=%d resolutions=%#v", session.calls(), verifier.resolvedOrdinals)
	}
}

// A prefix that is already terminal owns the recovery cursor. Retrying a
// batch must not query durable semantic routing for the completed ordinal; it
// continues only with the next unresolved signed ordinal.
func TestMutationTerminalPrefixRetryResolvesOnlyUnfinishedOrdinal(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000044")
	logical := mutationMailbox(t, 54)
	parent := VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "terminal-prefix-no-resolve", ChildCount: 2}
	events := []string{}
	journal := &recordingJournal{events: &events}
	session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}}
	verifier := &replayVerifier{parent: parent, children: map[int]ResolvedChild{
		0: {Ordinal: 0, Operation: mutationSetSeenOperation(logical, "terminal-prefix-zero")},
		1: {Ordinal: 1, Operation: mutationSetSeenOperation(logical, "terminal-prefix-one")},
	}, resolveByOrdinal: map[int]error{1: ErrProviderUnavailable}}
	service, err := newTestService(journal, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "terminal-prefix-owner", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	canonical := []byte("canonical-terminal-prefix")
	if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical); !errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("first Apply() = %v; want unresolved child-one resolver failure", err)
	}
	if session.calls() != 1 || !reflect.DeepEqual(verifier.resolvedOrdinals, []int{0, 1}) {
		t.Fatalf("first terminal-prefix attempt = provider calls %d, resolutions %#v", session.calls(), verifier.resolvedOrdinals)
	}
	delete(verifier.resolveByOrdinal, 1)
	if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical); err != nil {
		t.Fatalf("terminal-prefix retry = %v", err)
	}
	if session.calls() != 2 || !reflect.DeepEqual(verifier.resolvedOrdinals, []int{0, 1, 1}) {
		t.Fatalf("terminal-prefix retry resolved a completed ordinal or missed unresolved child: calls=%d resolutions=%#v", session.calls(), verifier.resolvedOrdinals)
	}
}

func TestMutationResolverErrorsPreserveConflictCancellationAndAvailability(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000053")
	logical := mutationMailbox(t, 63)
	for _, test := range []struct {
		name string
		err  error
		want error
	}{
		{"durable missing", mail.ErrNotFound, ErrConflict},
		{"transient", errors.New("resolver database unavailable"), ErrProviderUnavailable},
		{"cancelled", context.Canceled, context.Canceled},
	} {
		t.Run(test.name, func(t *testing.T) {
			parent := VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "resolver-error-" + test.name, ChildCount: 1}
			verifier := &replayVerifier{parent: parent, children: map[int]ResolvedChild{}, resolveErr: test.err}
			service, err := newTestService(&recordingJournal{events: &[]string{}}, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, &recordingSession{events: &[]string{}})}, "resolver-error-owner", time.Now)
			if err != nil {
				t.Fatal(err)
			}
			got, applyErr := service.Apply(context.Background(), mutationTestPrincipal(t, account), []byte("canonical-resolver-error-"+test.name))
			if test.want == ErrConflict {
				if applyErr != nil || got != draftConflictOutcome() {
					t.Fatalf("resolver conflict = %#v, %v; want terminal conflicted outcome", got, applyErr)
				}
			} else if !errors.Is(applyErr, test.want) {
				t.Fatalf("resolver error = %v; want %v", applyErr, test.want)
			}
		})
	}
}

// A terminal child is trusted only when its deterministic parent-bound ID and
// canonical parent digest agree. A stale/corrupt row with the same child ID is
// never a substitute for fresh semantic resolution or a parent replay result.
func TestMutationRejectsTerminalChildWhoseDigestDoesNotMatchParentCanonical(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000048")
	logical := mutationMailbox(t, 58)
	parent := VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "child-digest-fence", ChildCount: 1}
	childID := deterministicChildOperationID(account, parent.IdempotencyKey, 0)
	applied := provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}
	events := []string{}
	journal := &recordingJournal{events: &events, entries: map[string]mail.OperationJournal{
		childID: {ID: childID, Digest: mail.Digest([]byte("different-parent-canonical")), State: mail.OperationApplied, Result: encodedOutcomeForTest(applied)},
	}}
	session := &recordingSession{events: &events, outcome: applied}
	verifier := &replayVerifier{parent: parent, children: map[int]ResolvedChild{0: {Ordinal: 0, Operation: mutationSetSeenOperation(logical, "must-not-resolve")}}}
	service, err := newTestService(journal, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "child-digest-fence-owner", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), []byte("canonical-child-digest-fence")); !errors.Is(err, ErrConflict) {
		t.Fatalf("mismatched terminal child digest = %v; want conflict", err)
	}
	if len(verifier.resolvedOrdinals) != 0 || session.calls() != 0 {
		t.Fatalf("mismatched terminal child reached resolver/provider: %#v / %d", verifier.resolvedOrdinals, session.calls())
	}
}

type replayVerifier struct {
	parent           VerifiedParent
	children         map[int]ResolvedChild
	preflightCalls   int
	resolvedOrdinals []int
	resolveErr       error
	resolveByOrdinal map[int]error
}

type recordingDraftCleanup struct {
	mu      sync.Mutex
	events  *[]string
	calls   []mail.DraftID
	reasons []DraftCleanupExpectation
	results []error
}

func (cleanup *recordingDraftCleanup) EnsureDraftCleanup(_ context.Context, _ identity.AccountID, draftID mail.DraftID, expectation DraftCleanupExpectation) error {
	cleanup.mu.Lock()
	defer cleanup.mu.Unlock()
	cleanup.calls = append(cleanup.calls, draftID)
	cleanup.reasons = append(cleanup.reasons, expectation)
	if cleanup.events != nil {
		*cleanup.events = append(*cleanup.events, "cleanup:"+string(draftID))
	}
	if len(cleanup.results) == 0 {
		return nil
	}
	err := cleanup.results[0]
	cleanup.results = cleanup.results[1:]
	return err
}

func (cleanup *recordingDraftCleanup) draftIDs() []mail.DraftID {
	cleanup.mu.Lock()
	defer cleanup.mu.Unlock()
	return append([]mail.DraftID(nil), cleanup.calls...)
}

func (cleanup *recordingDraftCleanup) expectations() []DraftCleanupExpectation {
	cleanup.mu.Lock()
	defer cleanup.mu.Unlock()
	return append([]DraftCleanupExpectation(nil), cleanup.reasons...)
}

type testNoopDraftCleanup struct{}

func (testNoopDraftCleanup) EnsureDraftCleanup(context.Context, identity.AccountID, mail.DraftID, DraftCleanupExpectation) error {
	return nil
}

// Tests must still choose an explicit cleanup implementation. The no-op is
// test-only; the exported production constructor rejects a missing runtime
// cleanup owner.
func newTestService(store journalStore, account identity.AccountID, verifier Verifier, owners []*nodesession.Owner, owner string, now func() time.Time, cleanup ...DraftCleanup) (*Service, error) {
	if len(cleanup) > 1 {
		return nil, ErrInvalidRequest
	}
	selected := DraftCleanup(testNoopDraftCleanup{})
	if len(cleanup) == 1 {
		selected = cleanup[0]
	}
	return newService(store, account, verifier, owners, owner, now, selected)
}

func draftIDForVerifiedDraft(draft VerifiedDraft) mail.DraftID {
	if draft.Action == DraftSave {
		return draft.Draft.ID
	}
	return draft.DraftID
}

func (verifier *replayVerifier) Preflight(_ context.Context, _ sessionauth.Principal, _ []byte) (VerifiedParent, error) {
	verifier.preflightCalls++
	return verifier.parent, nil
}

func (verifier *replayVerifier) Resolve(_ context.Context, _ sessionauth.Principal, canonical []byte, parent VerifiedParent, ordinal int) (ResolvedChild, error) {
	if len(canonical) == 0 {
		return ResolvedChild{}, ErrUnauthorized
	}
	if parent != verifier.parent {
		return ResolvedChild{}, ErrUnauthorized
	}
	verifier.resolvedOrdinals = append(verifier.resolvedOrdinals, ordinal)
	if err := verifier.resolveErr; err != nil {
		return ResolvedChild{}, err
	}
	if err := verifier.resolveByOrdinal[ordinal]; err != nil {
		return ResolvedChild{}, err
	}
	child, found := verifier.children[ordinal]
	if !found {
		return ResolvedChild{}, ErrUnauthorized
	}
	return child, nil
}

// Keep mail imported in this RED owner: its error identity is the durable
// resolver's required public distinction from transient provider unavailability.
var _ = mail.ErrConflict

func recipientAddresses(prefix string, count int) []mail.Address {
	addresses := make([]mail.Address, 0, count)
	for index := 0; index < count; index++ {
		addresses = append(addresses, mail.Address{Mailbox: fmt.Sprintf("%s%d@example.test", prefix, index)})
	}
	return addresses
}

func TestSendOverTheRecipientLimitRecordsNothing(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000047")
	logical := mutationMailbox(t, 57)
	over := mutationDraft(t, logical, "send-over-limit", 3)
	over.ProviderRef = &mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 99}, RawID: "1002"}
	over.SyncState = mail.DraftAppended
	over.To, over.CC, over.BCC = recipientAddresses("to", 60), recipientAddresses("cc", 30), recipientAddresses("bcc", 11)
	exact := mutationDraft(t, logical, "send-at-limit", 3)
	exact.ProviderRef = over.ProviderRef
	exact.SyncState = mail.DraftAppended
	exact.To, exact.CC = over.To, over.CC
	exact.BCC = recipientAddresses("bcc", 10)
	events := []string{}
	journal := &recordingJournal{events: &events, draftsByID: map[mail.DraftID]mail.Draft{over.ID: over, exact.ID: exact}}
	session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeAccepted, SentCopy: provider.SentCopyProviderManaged}}
	parent := VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "send-over-limit", ChildCount: 1}
	verifier := &replayVerifier{parent: parent, children: map[int]ResolvedChild{0: {Ordinal: 0, Draft: &VerifiedDraft{Action: DraftSend, DraftID: over.ID, ExpectedRevision: over.Revision}}}}
	service, err := newTestService(journal, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "send-over-limit-owner", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	service.SetRecipientLimit(limit.Fixed(100))
	principal := mutationTestPrincipal(t, account)
	if _, err := service.Apply(context.Background(), principal, []byte("canonical-send-over-limit")); !errors.Is(err, ErrSendingLimitReached) {
		t.Fatalf("send of 101 recipients = %v; want ErrSendingLimitReached", err)
	}
	if session.calls() != 0 || indexOfEvent(events, "draft:send_pending") >= 0 || !reflect.DeepEqual(journal.draftsByID[over.ID], over) {
		t.Fatalf("a refused send left a trace: calls=%d events=%v", session.calls(), events)
	}
	verifier.parent = VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "send-at-limit", ChildCount: 1}
	verifier.children[0] = ResolvedChild{Ordinal: 0, Draft: &VerifiedDraft{Action: DraftSend, DraftID: exact.ID, ExpectedRevision: exact.Revision}}
	if got, err := service.Apply(context.Background(), principal, []byte("canonical-send-at-limit")); err != nil || got.State != provider.OutcomeApplied || session.calls() != 1 {
		t.Fatalf("send of 100 recipients = %#v, %v, calls=%d; want sent", got, err, session.calls())
	}
}

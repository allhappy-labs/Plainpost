package mutation

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/mail/vocabulary"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	nodesession "github.com/allhappy-labs/plainpost/services/internal/node/session"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// This is the first Task 5 mutation RED: no journal write may precede
// authentication, and no provider command may precede both durable pending and
// durable executing/provider-started boundaries.
func TestMutationVerifiesBeforeJournalAndJournalsExecutingBeforeProviderSideEffect(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000001")
	logical := mutationMailbox(t, 1)
	op := provider.Operation{
		ID:   "operation-one",
		Kind: provider.OperationSetFlags,
		SetFlags: &provider.SetFlagsOperation{
			Ref: provider.ProviderMessageRef{Mailbox: provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: 17}, RawID: "42"},
			Add: []provider.MessageFlag{provider.FlagSeen},
		},
	}
	events := []string{}
	journal := &recordingJournal{events: &events}
	verifier := &recordingVerifier{events: &events, verified: VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 1, Operation: op}}
	session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}}
	service, err := newTestService(journal, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "test-owner", func() time.Time { return time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC) })
	if err != nil {
		t.Fatal(err)
	}
	canonical := []byte("accepted-upstream-canonical-operation")
	outcome, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical)
	if err != nil {
		t.Fatalf("Apply() = %v", err)
	}
	if outcome != session.outcome {
		t.Fatalf("Apply() outcome = %#v, want %#v", outcome, session.outcome)
	}
	if want := []string{"verify", "record:pending", "record:pending", "claim:executing", "started", "provider:apply", "complete:applied", "parent:applied"}; !reflect.DeepEqual(events, want) {
		t.Fatalf("mutation order = %#v, want %#v", events, want)
	}
	if journal.recorded.Digest != mail.Digest(canonical) || string(journal.recorded.Canonical) != string(canonical) || journal.recorded.LogicalMailbox != logical || journal.recorded.AuthorityEpoch != 1 || journal.recorded.Kind != op.Kind {
		t.Fatalf("durable journal = %#v, want exact authenticated operation coordinates", journal.recorded)
	}
}

func TestMutationRejectsUnauthenticatedAndDigestCollisionBeforeProviderSideEffect(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000002")
	logical := mutationMailbox(t, 2)
	events := []string{}
	journal := &recordingJournal{events: &events}
	session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}}
	op := mutationSetSeenOperation(logical, "collision-id")
	verifier := &recordingVerifier{events: &events, verified: VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 1, Operation: op}, err: errors.New("signature mismatch")}
	service, err := newTestService(journal, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "test-owner", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), []byte("unauthenticated")); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("unauthenticated Apply() = %v, want ErrUnauthorized", err)
	}
	if want := []string{"verify"}; !reflect.DeepEqual(events, want) || len(journal.entries) != 0 {
		t.Fatalf("unauthorized events/journal = %#v/%#v, want verifier-only/no journal", events, journal.entries)
	}

	verifier.err = nil
	first := []byte("canonical-first")
	if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), first); err != nil {
		t.Fatalf("first Apply() = %v", err)
	}
	beforeCalls := session.calls()
	if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), []byte("canonical-different")); !errors.Is(err, ErrConflict) {
		t.Fatalf("same ID different canonical digest = %v, want ErrConflict", err)
	}
	if session.calls() != beforeCalls {
		t.Fatalf("digest collision reached provider %d extra times", session.calls()-beforeCalls)
	}
}

// Service is account-bound but receives the authenticated principal explicitly
// for every operation. This prevents a global Node process from retaining a
// constructor-time principal or accepting a cross-account Apply call.
func TestMutationServiceRequiresAndForwardsTheExplicitPrincipal(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000021")
	foreign := mutationAccount(t, "30000000-0000-4000-8000-000000000022")
	logical := mutationMailbox(t, 21)
	events := []string{}
	journal := &recordingJournal{events: &events}
	verifier := &recordingVerifier{events: &events, verified: VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 1, Operation: mutationSetSeenOperation(logical, "principal-bound")}}
	session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}}
	service, err := newTestService(journal, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "principal-owner", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	principal := mutationTestPrincipal(t, account)
	if _, err := service.Apply(context.Background(), principal, []byte("canonical-principal")); err != nil {
		t.Fatalf("Apply() = %v", err)
	}
	if len(verifier.principals) != 1 || verifier.principals[0] != principal {
		t.Fatalf("verifier principals = %#v; want exact per-call principal", verifier.principals)
	}
	if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, foreign), []byte("canonical-foreign-principal")); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("foreign principal Apply() = %v; want ErrUnauthorized", err)
	}
	if len(verifier.principals) != 1 || session.calls() != 1 || len(journal.entries) != 1 {
		t.Fatalf("foreign principal touched verifier/journal/provider: principals=%#v entries=%#v calls=%d", verifier.principals, journal.entries, session.calls())
	}
}

func TestMutationPrivateAcceptedHandoffConsumesOpaqueCanonicalBytesWithoutReverifying(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000011")
	logical := mutationMailbox(t, 12)
	op := mutationSetSeenOperation(logical, "verified-handoff")
	events := []string{}
	journal := &recordingJournal{events: &events}
	session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}}
	service, err := newTestService(journal, account, &recordingVerifier{events: &events, err: errors.New("must not verify again")}, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "verified-owner", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	canonical := []byte("opaque-task3-canonical-bytes")
	got, err := service.applyAccepted(context.Background(), mutationTestPrincipal(t, account), canonical, VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 1, Operation: op})
	if err != nil || got != session.outcome {
		t.Fatalf("applyAccepted() = %#v, %v", got, err)
	}
	if reflect.DeepEqual(events, []string{"verify"}) || len(events) == 0 || events[0] == "verify" {
		t.Fatalf("applyAccepted() re-entered verifier: %#v", events)
	}
	if got := journal.recorded; string(got.Canonical) != string(canonical) || got.Digest != mail.Digest(canonical) {
		t.Fatalf("journal lost opaque canonical bytes: %#v", got)
	}
}

func TestMutationReplaysExactTerminalOutcomeAndNeverRetriesDeliveryUncertain(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000003")
	logical := mutationMailbox(t, 3)
	events := []string{}
	journal := &recordingJournal{events: &events}
	op := mutationSubmitOperation("send-once")
	verifier := &recordingVerifier{events: &events, verified: VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 1, Operation: op}}
	uncertain := provider.OperationOutcome{State: provider.OutcomeDeliveryUncertain, Code: provider.CodeAcceptanceUnknown, SentCopy: provider.SentCopyUnknown}
	session := &recordingSession{events: &events, outcome: uncertain}
	service, err := newTestService(journal, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "test-owner", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	canonical := []byte("canonical-send")
	first, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical)
	if err != nil || first != uncertain {
		t.Fatalf("first Apply() = %#v, %v; want uncertain terminal outcome", first, err)
	}
	second, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical)
	if err != nil || second != uncertain {
		t.Fatalf("replay Apply() = %#v, %v; want exact durable uncertain outcome", second, err)
	}
	if session.calls() != 1 {
		t.Fatalf("uncertain submit provider calls = %d, want 1", session.calls())
	}
	entry := onlyJournalEntry(t, journal)
	if entry.State != mail.OperationDeliveryUncertain || entry.SentCopyState != provider.SentCopyUnknown {
		t.Fatalf("durable uncertain entry = %#v", entry)
	}
}

func TestMutationClassifiesProviderRetryDispositionsIntoDurableStates(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000012")
	logical := mutationMailbox(t, 13)
	now := time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name      string
		operation provider.Operation
		err       error
		want      provider.OperationOutcome
		wantState mail.OperationState
		wantError error
		backoff   bool
	}{
		{
			name: "non-submit retry never becomes rejected", operation: mutationSetSeenOperation(logical, "unsupported"),
			err:  provider.NewError(provider.TagUnsupported, provider.RetryNever, 0, nil),
			want: provider.OperationOutcome{State: provider.OutcomeRejected, Code: provider.CodeUnsupported, SentCopy: provider.SentCopyNotApplicable}, wantState: mail.OperationRejected,
		},
		{
			name: "submit authentication rejection is not delivery uncertain", operation: mutationSubmitOperation("smtp-auth"),
			err:  provider.NewError(provider.TagAuthentication, provider.RetryNever, 0, nil),
			want: provider.OperationOutcome{State: provider.OutcomeRejected, Code: provider.CodePermissionDenied, SentCopy: provider.SentCopyNotApplicable}, wantState: mail.OperationRejected,
		},
		{
			name: "retry safe after provider start returns to durable pending", operation: mutationSetSeenOperation(logical, "safe-read"),
			err:       provider.NewError(provider.TagUnavailable, provider.RetrySafe, 4*time.Second, nil),
			wantState: mail.OperationPending, wantError: ErrProviderUnavailable, backoff: true,
		},
		{
			name: "retry reconcile first after provider start blocks reissue", operation: mutationSetSeenOperation(logical, "reconcile-read"),
			err:       provider.NewError(provider.TagUnavailable, provider.RetryReconcileFirst, 0, nil),
			wantState: mail.OperationReconciling, wantError: ErrReconciliationRequired,
		},
		{
			name: "submit retry safe before acceptance remains pending not uncertain", operation: mutationSubmitOperation("smtp-safe-preacceptance"),
			err:       provider.NewError(provider.TagUnavailable, provider.RetrySafe, 4*time.Second, nil),
			wantState: mail.OperationPending, wantError: ErrProviderUnavailable, backoff: true,
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			events := []string{}
			journal := &recordingJournal{events: &events}
			session := &recordingSession{events: &events, err: test.err}
			service, err := newTestService(journal, account, &recordingVerifier{events: &events, verified: VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 1, Operation: test.operation}}, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "retry-owner", func() time.Time { return now })
			if err != nil {
				t.Fatal(err)
			}
			got, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), []byte("canonical-"+test.operation.ID))
			if test.wantError != nil {
				if !errors.Is(err, test.wantError) || session.calls() != 1 {
					t.Fatalf("Apply() = %#v, %v; want one provider call then %v", got, err, test.wantError)
				}
				stored := onlyJournalEntry(t, journal)
				if stored.State != test.wantState {
					t.Fatalf("durable retry state = %#v", stored)
				}
				if test.backoff {
					if stored.ProviderStartedAt != nil {
						t.Fatalf("RetrySafe retained a prior provider attempt boundary: %#v", stored)
					}
					if !stored.AvailableAt.After(now) {
						t.Fatalf("retry-safe operation available_at = %s, want durable deadline after %s", stored.AvailableAt, now)
					}
				} else if stored.ProviderStartedAt == nil {
					t.Fatalf("durable post-provider state lost its ambiguity boundary: %#v", stored)
				}
				return
			}
			if err != nil || got != test.want {
				t.Fatalf("Apply() = %#v, %v; want %#v, nil", got, err, test.want)
			}
			if stored := onlyJournalEntry(t, journal); stored.State != test.wantState || stored.ProviderStartedAt == nil {
				t.Fatalf("durable terminal provider error = %#v", stored)
			}
			if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), []byte("canonical-"+test.operation.ID)); err != nil || session.calls() != 1 {
				t.Fatalf("terminal retry replay = %v, provider calls=%d; want durable replay/no second call", err, session.calls())
			}
		})
	}
}

// A RetrySafe result is the adapter's explicit proof that no ambiguous effect
// survives the prior call. The next durable claim must therefore establish a
// fresh provider-start boundary and reach the provider exactly once more; a
// retained old boundary would make the second call impossible in PostgreSQL.
func TestMutationRetrySafeStartsFreshProviderAttemptBeforeSecondCall(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000014")
	logical := mutationMailbox(t, 15)
	firstNow := time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC)
	now := firstNow
	operation := mutationSetSeenOperation(logical, "retry-safe-fresh-attempt")
	events := []string{}
	journal := &recordingJournal{events: &events}
	session := &recordingSession{
		events: &events,
		sequence: []recordedProviderResult{
			{err: provider.NewError(provider.TagUnavailable, provider.RetrySafe, 4*time.Second, nil)},
			{outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}},
		},
	}
	service, err := newTestService(journal, account, &recordingVerifier{events: &events, verified: VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 1, Operation: operation}}, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "retry-safe-owner", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	canonical := []byte("canonical-retry-safe-fresh-attempt")
	if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical); !errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("first Apply() = %v, want ErrProviderUnavailable", err)
	}
	if stored := onlyJournalEntry(t, journal); stored.State != mail.OperationPending || !stored.AvailableAt.Equal(firstNow.Add(4*time.Second)) {
		t.Fatalf("RetrySafe durable state = %#v, want pending at exact retry deadline", stored)
	}
	now = firstNow.Add(4 * time.Second)
	got, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), canonical)
	want := provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}
	if err != nil || got != want {
		t.Fatalf("second Apply() = %#v, %v; want %#v, nil", got, err, want)
	}
	if session.calls() != 2 {
		t.Fatalf("provider calls after RetrySafe = %d, want exactly 2", session.calls())
	}
	if stored := onlyJournalEntry(t, journal); stored.State != mail.OperationApplied || stored.ProviderStartedAt == nil || !stored.ProviderStartedAt.Equal(now) {
		t.Fatalf("second attempt durable terminal state = %#v, want fresh provider start then applied", stored)
	}
}

// ProviderError.Tag is closed. Every RetryNever tag must leave a terminal
// journal row, including unavailable: returning an in-memory availability
// error while retaining executing would strand the ordered mailbox head.
func TestMutationMakesEveryRetryNeverProviderTagDurablyTerminal(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000015")
	logical := mutationMailbox(t, 16)
	cases := []struct {
		tag       provider.ErrorTag
		wantState mail.OperationState
		wantCode  provider.OutcomeCode
	}{
		{provider.TagInvalid, mail.OperationRejected, provider.CodeProviderRejected},
		{provider.TagUnsupported, mail.OperationRejected, provider.CodeUnsupported},
		{provider.TagAuthentication, mail.OperationRejected, provider.CodePermissionDenied},
		{provider.TagPermission, mail.OperationRejected, provider.CodePermissionDenied},
		{provider.TagNotFound, mail.OperationRejected, provider.CodeNotFound},
		{provider.TagConflict, mail.OperationConflicted, provider.CodePreconditionFailed},
		{provider.TagRateLimited, mail.OperationRejected, provider.CodeProviderRejected},
		{provider.TagUnavailable, mail.OperationRejected, provider.CodeProviderRejected},
		{provider.TagProtocol, mail.OperationRejected, provider.CodeProviderRejected},
		{provider.TagTLS, mail.OperationRejected, provider.CodeProviderRejected},
		{provider.TagResourceLimit, mail.OperationRejected, provider.CodeProviderRejected},
		{provider.TagClosed, mail.OperationRejected, provider.CodeProviderRejected},
	}
	for _, test := range cases {
		t.Run(string(test.tag), func(t *testing.T) {
			events := []string{}
			operation := mutationSetSeenOperation(logical, "retry-never-"+string(test.tag))
			journal := &recordingJournal{events: &events}
			session := &recordingSession{events: &events, err: provider.NewError(test.tag, provider.RetryNever, 0, nil)}
			service, err := newTestService(journal, account, &recordingVerifier{events: &events, verified: VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 1, Operation: operation}}, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "retry-never-owner", time.Now)
			if err != nil {
				t.Fatal(err)
			}
			got, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), []byte("canonical-retry-never-"+string(test.tag)))
			want := provider.OperationOutcome{State: provider.OperationState(test.wantState), Code: test.wantCode, SentCopy: provider.SentCopyNotApplicable}
			if err != nil || got != want {
				t.Fatalf("Apply() = %#v, %v; want %#v, nil", got, err, want)
			}
			stored := onlyJournalEntry(t, journal)
			if stored.State != test.wantState || !stored.State.Terminal() {
				t.Fatalf("RetryNever durable state = %#v, want terminal %q", stored, test.wantState)
			}
			if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), []byte("canonical-retry-never-"+string(test.tag))); err != nil || session.calls() != 1 {
				t.Fatalf("terminal RetryNever replay = %v, provider calls=%d; want durable replay/no second call", err, session.calls())
			}
		})
	}
}

// A provider error observed after the request context ended says nothing
// definitive about the provider: the call may have failed only because the
// context was cancelled or expired. Such an operation is never finalized as
// rejected, and its outcome is still persisted on a detached context so the
// mailbox queue is not left behind an executing row. A send becomes terminal
// delivery_uncertain; any other kind enters reconciliation and resolves to the
// no-effect conflict only after the reconciliation window. Replays never make
// a second provider call.
// The provider-start boundary bounds the unobserved-reconciliation window,
// so it must be stamped immediately before the provider command, not with the
// time taken before the claim and the wait for the mailbox's command lane.
func TestMutationStampsProviderStartImmediatelyBeforeProviderCommand(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000031")
	logical := mutationMailbox(t, 31)
	events := []string{}
	journal := &recordingJournal{events: &events}
	operation := mutationSetSeenOperation(logical, "fresh-provider-start")
	var mu sync.Mutex
	clock := time.Now().UTC()
	now := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		// Every reading is a later instant, as a real clock would be across a
		// claim transaction and a command-lane wait.
		clock = clock.Add(time.Second)
		return clock
	}
	session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}}
	service, err := newTestService(journal, account, &recordingVerifier{events: &events, verified: VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 1, Operation: operation}}, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "fresh-start-owner", now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), []byte(operation.ID)); err != nil {
		t.Fatalf("Apply() = %v", err)
	}
	journal.mu.Lock()
	claimedAt, markedAt := journal.claimedAt, journal.markedAt
	journal.mu.Unlock()
	if claimedAt.IsZero() || !markedAt.After(claimedAt) {
		t.Fatalf("provider start stamped at %v, claim at %v; want a fresh time taken after the claim", markedAt, claimedAt)
	}
	if stored := onlyJournalEntry(t, journal); stored.ProviderStartedAt == nil || !stored.ProviderStartedAt.Equal(markedAt) {
		t.Fatalf("durable provider start = %v; want %v", stored.ProviderStartedAt, markedAt)
	}
}

func TestMutationEndedContextNeverFinalizesProviderErrorAsTerminal(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000016")
	logical := mutationMailbox(t, 17)
	cancelled := func() (context.Context, func(), context.CancelFunc) {
		ctx, cancel := context.WithCancel(context.Background())
		return ctx, cancel, cancel
	}
	expired := func() (context.Context, func(), context.CancelFunc) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		return ctx, func() { <-ctx.Done() }, cancel
	}
	uncertain := provider.OperationOutcome{State: provider.OutcomeDeliveryUncertain, Code: provider.CodeAcceptanceUnknown, SentCopy: provider.SentCopyUnknown}
	conflicted := provider.OperationOutcome{State: provider.OutcomeConflicted, Code: provider.CodePreconditionFailed, SentCopy: provider.SentCopyNotApplicable}
	cases := []struct {
		name      string
		ctx       func() (context.Context, func(), context.CancelFunc)
		want      error
		tag       provider.ErrorTag
		retry     provider.RetryDisposition
		operation func(string) provider.Operation
	}{
		{name: "cancelled unavailable send", ctx: cancelled, want: context.Canceled, tag: provider.TagUnavailable, retry: provider.RetryNever, operation: mutationSubmitOperation},
		{name: "cancelled authentication send", ctx: cancelled, want: context.Canceled, tag: provider.TagAuthentication, retry: provider.RetryNever, operation: mutationSubmitOperation},
		{name: "expired unavailable send", ctx: expired, want: context.DeadlineExceeded, tag: provider.TagUnavailable, retry: provider.RetryNever, operation: mutationSubmitOperation},
		{name: "cancelled retry safe send", ctx: cancelled, want: context.Canceled, tag: provider.TagUnavailable, retry: provider.RetrySafe, operation: mutationSubmitOperation},
		{name: "cancelled unavailable flags", ctx: cancelled, want: context.Canceled, tag: provider.TagUnavailable, retry: provider.RetryNever, operation: func(id string) provider.Operation { return mutationSetSeenOperation(logical, id) }},
		{name: "expired retry safe flags", ctx: expired, want: context.DeadlineExceeded, tag: provider.TagUnavailable, retry: provider.RetrySafe, operation: func(id string) provider.Operation { return mutationSetSeenOperation(logical, id) }},
	}
	for index, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			events := []string{}
			operation := test.operation("ended-context-" + strconv.Itoa(index))
			journal := &recordingJournal{events: &events}
			ctx, end, cancel := test.ctx()
			defer cancel()
			clock := time.Now().UTC()
			now := func() time.Time { return clock }
			session := &recordingSession{events: &events, err: provider.NewError(test.tag, test.retry, time.Second, nil), onApply: end}
			service, err := newTestService(journal, account, &recordingVerifier{events: &events, verified: VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 1, Operation: operation}}, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "ended-context-owner", now)
			if err != nil {
				t.Fatal(err)
			}
			principal := mutationTestPrincipal(t, account)
			canonical := []byte(operation.ID)
			got, err := service.Apply(ctx, principal, canonical)
			if !errors.Is(err, test.want) || got != (provider.OperationOutcome{}) || session.calls() != 1 {
				t.Fatalf("Apply() = %#v, %v, provider calls=%d; want no outcome and %v", got, err, session.calls(), test.want)
			}
			stored := onlyJournalEntry(t, journal)
			if stored.ProviderStartedAt == nil || stored.State == mail.OperationRejected || stored.State == mail.OperationExecuting || stored.State == mail.OperationPending {
				t.Fatalf("durable state after ended context = %s (started=%v); want a persisted non-rejected outcome", stored.State, stored.ProviderStartedAt != nil)
			}
			if operation.Kind == provider.OperationSubmit {
				if stored.State != mail.OperationDeliveryUncertain || stored.Reconciled || stored.SentCopyState != provider.SentCopyUnknown {
					t.Fatalf("send after ended context = %s reconciled=%v sent=%s; want unreconciled delivery_uncertain", stored.State, stored.Reconciled, stored.SentCopyState)
				}
				replay, err := service.Apply(context.Background(), principal, canonical)
				if err != nil || replay != uncertain || session.calls() != 1 {
					t.Fatalf("send replay = %#v, %v, provider calls=%d; want terminal delivery_uncertain and no resend", replay, err, session.calls())
				}
				return
			}
			if stored.State != mail.OperationReconciling {
				t.Fatalf("flags after ended context = %s; want reconciling", stored.State)
			}
			if _, err := service.Apply(context.Background(), principal, canonical); !errors.Is(err, ErrReconciliationRequired) || session.calls() != 1 {
				t.Fatalf("replay inside window = %v, provider calls=%d; want reconciliation barrier and no second call", err, session.calls())
			}
			clock = clock.Add(mail.OperationReconciliationWindow(operation.Kind))
			replay, err := service.Apply(context.Background(), principal, canonical)
			if err != nil || replay != conflicted || session.calls() != 1 {
				t.Fatalf("replay after window = %#v, %v, provider calls=%d; want no-effect conflict and no second call", replay, err, session.calls())
			}
			if resolved := onlyJournalEntry(t, journal); resolved.State != mail.OperationConflicted || resolved.Reconciled {
				t.Fatalf("resolved flags = %s reconciled=%v; want unreconciled conflicted", resolved.State, resolved.Reconciled)
			}
		})
	}
}

// Each closed Task 4 operation kind must reach the Gmail session unchanged.
// This keeps a future protocol verifier from accidentally reducing a semantic
// operation to a generic mutation statement, especially for Draft APPEND and
// SMTP submission where the payload carries its own exact outcome rules.
func TestMutationForwardsEachGmailOperationKindExactly(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000006")
	logical := mutationMailbox(t, 7)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: 17}
	drafts := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Drafts", Epoch: 1}, ExpectedUIDValidity: 17}
	archive := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Archive", Epoch: 1}, ExpectedUIDValidity: 17}
	messageID := "<draft@example.test>"
	draftMessage := []byte("Message-ID: " + messageID + "\r\nSubject: draft\r\n\r\nbody")
	cases := []struct {
		name      string
		operation provider.Operation
		outcome   provider.OperationOutcome
	}{
		{
			name: "set_flags_read",
			operation: provider.Operation{ID: "exact-set-flags", Kind: provider.OperationSetFlags, SetFlags: &provider.SetFlagsOperation{
				Ref: provider.ProviderMessageRef{Mailbox: mailbox, RawID: "42"}, Add: []provider.MessageFlag{provider.FlagSeen},
			}},
			outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable},
		},
		{
			name: "set_labels",
			operation: provider.Operation{ID: "exact-set-labels", Kind: provider.OperationSetLabels, SetLabels: &provider.SetLabelsOperation{
				Ref: provider.ProviderMessageRef{Mailbox: mailbox, RawID: "43"}, Add: []provider.ProviderLabel{{ID: "work", DisplayName: "Work"}},
			}},
			outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable},
		},
		{
			name: "move",
			operation: provider.Operation{ID: "exact-move", Kind: provider.OperationMove, Move: &provider.MoveOperation{
				Ref: provider.ProviderMessageRef{Mailbox: mailbox, RawID: "44"}, Destination: archive,
			}},
			outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable},
		},
		{
			name: "delete",
			operation: provider.Operation{ID: "exact-delete", Kind: provider.OperationDelete, Delete: &provider.DeleteOperation{
				Ref: provider.ProviderMessageRef{Mailbox: mailbox, RawID: "45"},
			}},
			outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable},
		},
		{
			name: "append_draft",
			operation: provider.Operation{ID: "exact-append", Kind: provider.OperationAppend, Append: &provider.AppendOperation{
				Destination: drafts, Message: draftMessage, MessageID: messageID, Purpose: provider.AppendDraft,
			}},
			outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable},
		},
		{
			name:      "submit",
			operation: mutationSubmitOperation("exact-submit"),
			outcome:   provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeAccepted, ProviderReference: "gmail-send-1", SentCopy: provider.SentCopyProviderManaged},
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			events := []string{}
			journal := &recordingJournal{events: &events}
			session := &recordingSession{events: &events, outcome: test.outcome}
			service, err := newTestService(journal, account, &recordingVerifier{events: &events, verified: VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 1, Operation: test.operation}}, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "kind-owner", time.Now)
			if err != nil {
				t.Fatal(err)
			}
			got, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), []byte("canonical-"+test.name))
			if err != nil || got != test.outcome {
				t.Fatalf("Apply() = %#v, %v; want %#v, nil", got, err, test.outcome)
			}
			if seen := session.operations(); len(seen) != 1 {
				t.Fatalf("provider operations = %#v; want one deterministic child", seen)
			} else {
				want := test.operation
				want.ID = deterministicChildOperationID(account, test.operation.ID, 0)
				if !reflect.DeepEqual(seen[0], want) {
					t.Fatalf("provider operation = %#v, want exact semantic operation %#v with deterministic child ID", seen[0], want)
				}
			}
		})
	}
}

func TestMutationSaveDraftDelegatesRevisionCASExactly(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000007")
	logical := mutationMailbox(t, 8)
	events := []string{}
	journal := &recordingJournal{events: &events, draftsByID: map[mail.DraftID]mail.Draft{
		"draft-1": mutationDraft(t, logical, "draft-1", 1),
	}}
	session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}}
	service, err := newTestService(journal, account, &recordingVerifier{events: &events, verified: VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 1, Operation: mutationSetSeenOperation(logical, "unused")}}, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "draft-owner", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	draft := mutationDraft(t, logical, "draft-1", 2)
	if err := service.saveDraft(context.Background(), draft, 1); err != nil {
		t.Fatalf("saveDraft() = %v", err)
	}
	if got := journal.savedDrafts(); !reflect.DeepEqual(got, []savedDraft{{draft: draft, expected: 1}}) {
		t.Fatalf("saved drafts = %#v, want exact CAS payload", got)
	}
}

func TestDeletedDraftCannotResurrectOrSendAfterDurableCAS(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000013")
	logical := mutationMailbox(t, 14)
	now := time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC)
	draft := mutationDraft(t, logical, "deleted-draft", 1)
	events := []string{}
	journal := &recordingJournal{events: &events, draftsByID: map[mail.DraftID]mail.Draft{draft.ID: draft}}
	session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeAccepted, SentCopy: provider.SentCopyProviderManaged}}
	service, err := newTestService(journal, account, &recordingVerifier{events: &events, verified: VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 1, Operation: mutationSubmitOperation("unused")}}, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "draft-delete-owner", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if err := service.deletePersistedDraft(context.Background(), draft.ID, 1); err != nil {
		t.Fatalf("deletePersistedDraft() = %v", err)
	}
	deleted := journal.draftsByID[draft.ID]
	if deleted.Revision != 2 || deleted.SyncState != mail.DraftDeleted || deleted.DeletedAt == nil {
		t.Fatalf("durable deletion = %#v", deleted)
	}
	if err := service.deletePersistedDraft(context.Background(), draft.ID, 1); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale delete = %v, want ErrConflict", err)
	}
	resurrected := deleted
	resurrected.Revision = 3
	resurrected.SyncState = mail.DraftLocal
	resurrected.DeletedAt = nil
	if err := service.saveDraft(context.Background(), resurrected, 2); !errors.Is(err, ErrConflict) {
		t.Fatalf("deleted draft save = %v, want ErrConflict", err)
	}
}

func TestMutationRestartReclaimsOnlyPreSideEffectExecution(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000005")
	logical := mutationMailbox(t, 6)
	events := []string{}
	journal := &recordingJournal{events: &events, entries: map[string]mail.OperationJournal{}}
	preOperation := mutationSetSeenOperation(logical, "pre-side-effect")
	startedOperation := mutationSetSeenOperation(logical, "provider-started")
	preCanonical := []byte("pre-side-effect-canonical")
	startedCanonical := []byte("provider-started-canonical")
	now := time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC)
	startedAt := now.Add(-time.Minute)
	principal := mutationTestPrincipal(t, account)
	preChildID := deterministicChildOperationID(account, preOperation.ID, 0)
	startedChildID := deterministicChildOperationID(account, startedOperation.ID, 0)
	journal.entries[preChildID] = mail.OperationJournal{ID: preChildID, Digest: mail.Digest(preCanonical), LogicalMailbox: logical, AuthorityEpoch: 1, Kind: preOperation.Kind, Canonical: preCanonical, State: mail.OperationExecuting, LeaseOwner: "lost-process", RecoveryEvidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: "INBOX", ProviderEpoch: 1, RawID: "42"}, SignerDeviceID: principal.ClientID, SignerTrustEpoch: principal.TrustEpoch}
	journal.entries[startedChildID] = mail.OperationJournal{ID: startedChildID, Digest: mail.Digest(startedCanonical), LogicalMailbox: logical, AuthorityEpoch: 1, Kind: startedOperation.Kind, Canonical: startedCanonical, State: mail.OperationExecuting, LeaseOwner: "lost-process", ProviderStartedAt: &startedAt, RecoveryEvidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: "INBOX", ProviderEpoch: 1, RawID: "42"}, SignerDeviceID: principal.ClientID, SignerTrustEpoch: principal.TrustEpoch}
	session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}}
	service, err := newTestService(journal, account, &mapVerifier{values: map[string]VerifiedOperation{
		string(preCanonical):     {LogicalMailbox: logical, AuthorityEpoch: 1, Operation: preOperation},
		string(startedCanonical): {LogicalMailbox: logical, AuthorityEpoch: 1, Operation: startedOperation},
	}}, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "new-process", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Apply(context.Background(), principal, preCanonical); err != nil {
		t.Fatalf("pre-side-effect restart Apply() = %v, want safe reclaim", err)
	}
	if session.calls() != 1 {
		t.Fatalf("pre-side-effect restart provider calls = %d, want 1", session.calls())
	}
	if _, err := service.Apply(context.Background(), principal, startedCanonical); !errors.Is(err, ErrReconciliationRequired) {
		t.Fatalf("provider-started restart Apply() = %v, want ErrReconciliationRequired", err)
	}
	if session.calls() != 1 {
		t.Fatalf("provider-started restart replayed provider %d times, want no replay", session.calls()-1)
	}
	if got := journal.entries[startedChildID]; got.State != mail.OperationExecuting || got.ProviderStartedAt == nil || got.LeaseOwner != "lost-process" {
		t.Fatalf("provider-started restart state = %#v, want untouched provider-started observation barrier", got)
	}
}

// The durable journal, not merely this process's mutex, owns mutation order.
// A later operation must not jump an older pending operation after a restart or
// from another process sharing the same logical mailbox.
func TestMutationDoesNotBypassOlderDurableLogicalMailboxHead(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000010")
	logical := mutationMailbox(t, 11)
	older := mutationSetSeenOperation(logical, "older-durable-head")
	later := mutationSetSeenOperation(logical, "later-operation")
	olderCanonical := []byte("older-durable-head-canonical")
	laterCanonical := []byte("later-operation-canonical")
	events := []string{}
	journal := &recordingJournal{events: &events, entries: map[string]mail.OperationJournal{
		older.ID: {
			ID:             older.ID,
			Digest:         mail.Digest(olderCanonical),
			LogicalMailbox: logical,
			AuthorityEpoch: 1,
			Kind:           older.Kind,
			Canonical:      olderCanonical,
			State:          mail.OperationPending,
			AvailableAt:    time.Unix(0, 0).UTC(),
		},
	}}
	session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}}
	service, err := newTestService(journal, account, &mapVerifier{values: map[string]VerifiedOperation{
		string(laterCanonical): {LogicalMailbox: logical, AuthorityEpoch: 1, Operation: later},
	}}, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "new-process", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), laterCanonical); !errors.Is(err, ErrInProgress) {
		t.Fatalf("later Apply() = %v, want durable-head ErrInProgress", err)
	}
	if session.calls() != 0 {
		t.Fatalf("later operation bypassed older durable head with %d provider calls", session.calls())
	}
	if got := journal.entries[deterministicChildOperationID(account, later.ID, 0)]; got.State != mail.OperationPending {
		t.Fatalf("later journal state = %#v, want pending behind older head", got)
	}
}

// A reconciler receives provider truth from sync/Sent observation. It may make
// a durable terminal record, but must never issue another provider command for
// the operation that was already past the provider-started boundary.
func TestMutationResolveReconciliationCompletesWithoutProviderRetry(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000008")
	logical := mutationMailbox(t, 9)
	op := mutationSetSeenOperation(logical, "resolve-once")
	canonical := []byte("canonical-resolve-once")
	started := time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC)
	events := []string{}
	journal := &recordingJournal{events: &events, entries: map[string]mail.OperationJournal{
		op.ID: {
			ID: op.ID, Digest: mail.Digest(canonical), LogicalMailbox: logical, AuthorityEpoch: 1, Kind: op.Kind, Canonical: canonical,
			State: mail.OperationReconciling, ProviderStartedAt: &started,
			RecoveryEvidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: "INBOX", ProviderEpoch: 1, RawID: "42"},
		},
	}}
	session := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}}
	verified := VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 1, Operation: op}
	service, err := newTestService(journal, account, &mapVerifier{values: map[string]VerifiedOperation{string(canonical): verified}}, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "resolve-owner", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	observed := provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}
	got, err := service.resolveObservedOperation(context.Background(), canonical, verified, observed)
	if err != nil || got != observed {
		t.Fatalf("resolveObservedOperation() = %#v, %v; want %#v, nil", got, err, observed)
	}
	if session.calls() != 0 {
		t.Fatalf("reconciliation provider calls = %d, want no retry", session.calls())
	}
	if entry := journal.entries[op.ID]; entry.State != mail.OperationApplied || !entry.Reconciled || entry.ProviderStartedAt == nil {
		t.Fatalf("resolved journal = %#v, want reconciled applied with immutable start evidence", entry)
	}
	if replay, err := service.resolveObservedOperation(context.Background(), canonical, verified, observed); err != nil || replay != observed {
		t.Fatalf("exact resolution replay = %#v, %v", replay, err)
	}
	conflicting := provider.OperationOutcome{State: provider.OutcomeRejected, Code: provider.CodeProviderRejected, SentCopy: provider.SentCopyNotApplicable}
	if _, err := service.resolveObservedOperation(context.Background(), canonical, verified, conflicting); !errors.Is(err, ErrConflict) {
		t.Fatalf("conflicting resolution = %v, want ErrConflict", err)
	}
}

// SMTP acceptance uncertainty is terminal for replay, but an authoritative
// Gmail Sent observation may explicitly resolve it. That resolution must use
// the journal only: it cannot retry SMTP or issue any provider mutation.
func TestMutationResolveDeliveryUncertainFromSentObservationWithoutRetry(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000009")
	logical := mutationMailbox(t, 10)
	op := mutationSubmitOperation("resolve-sent-observation")
	canonical := []byte("canonical-resolve-sent-observation")
	started := time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC)
	uncertain := provider.OperationOutcome{State: provider.OutcomeDeliveryUncertain, Code: provider.CodeAcceptanceUnknown, SentCopy: provider.SentCopyUnknown}
	events := []string{}
	journal := &recordingJournal{events: &events, entries: map[string]mail.OperationJournal{
		op.ID: {
			ID: op.ID, Digest: mail.Digest(canonical), LogicalMailbox: logical, AuthorityEpoch: 1, Kind: op.Kind, Canonical: canonical,
			State: mail.OperationDeliveryUncertain, Result: encodedOutcomeForTest(uncertain), SentCopyState: uncertain.SentCopy, ProviderStartedAt: &started,
			RecoveryEvidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMessageID, MessageID: op.Submit.MessageID},
		},
	}}
	session := &recordingSession{events: &events, outcome: uncertain}
	verified := VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 1, Operation: op}
	service, err := newTestService(journal, account, &mapVerifier{values: map[string]VerifiedOperation{string(canonical): verified}}, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "sent-observer", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	observed := provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeAccepted, ProviderReference: "gmail-sent-observed", SentCopy: provider.SentCopyObserved}
	got, err := service.resolveObservedOperation(context.Background(), canonical, verified, observed)
	if err != nil || got != observed {
		t.Fatalf("resolveObservedOperation(sent observation) = %#v, %v; want %#v, nil", got, err, observed)
	}
	if session.calls() != 0 {
		t.Fatalf("sent observation retried provider %d times, want none", session.calls())
	}
	if entry := journal.entries[op.ID]; entry.State != mail.OperationApplied || !entry.Reconciled || entry.SentCopyState != provider.SentCopyObserved || entry.ProviderReference != "gmail-sent-observed" {
		t.Fatalf("resolved sent journal = %#v, want reconciled observed terminal result", entry)
	}
	if replay, err := service.resolveObservedOperation(context.Background(), canonical, verified, observed); err != nil || replay != observed {
		t.Fatalf("resolved sent replay = %#v, %v", replay, err)
	}
}

func TestMutationLaneSerializesOneLogicalMailboxWhileAnotherProgresses(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000004")
	firstLogical := mutationMailbox(t, 4)
	secondLogical := mutationMailbox(t, 5)
	events := []string{}
	journal := &recordingJournal{events: &events}
	firstSession := newGatedSession()
	secondSession := newGatedSession()
	firstOne := mutationSetSeenOperation(firstLogical, "first-one")
	firstTwo := mutationSetSeenOperation(firstLogical, "first-two")
	secondOne := mutationSetSeenOperation(secondLogical, "second-one")
	verifier := &mapVerifier{values: map[string]VerifiedOperation{
		"first-one":  {LogicalMailbox: firstLogical, AuthorityEpoch: 1, Operation: firstOne},
		"first-two":  {LogicalMailbox: firstLogical, AuthorityEpoch: 1, Operation: firstTwo},
		"second-one": {LogicalMailbox: secondLogical, AuthorityEpoch: 1, Operation: secondOne},
	}}
	service, err := newTestService(journal, account, verifier, []*nodesession.Owner{mutationSessionOwner(t, firstLogical, firstSession), mutationSessionOwner(t, secondLogical, secondSession)}, "test-owner", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	firstDone := make(chan error, 1)
	go func() {
		_, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), []byte("first-one"))
		firstDone <- err
	}()
	<-firstSession.started
	secondSameDone := make(chan error, 1)
	go func() {
		_, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), []byte("first-two"))
		secondSameDone <- err
	}()
	otherDone := make(chan error, 1)
	go func() {
		_, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), []byte("second-one"))
		otherDone <- err
	}()
	<-secondSession.started
	select {
	case <-firstSession.started:
		t.Fatal("second mutation in one logical mailbox reached provider before first completed")
	default:
	}
	secondSession.release <- struct{}{}
	if err := <-otherDone; err != nil {
		t.Fatalf("other logical mailbox Apply() = %v", err)
	}
	firstSession.release <- struct{}{}
	if err := <-firstDone; err != nil {
		t.Fatalf("first logical mailbox Apply() = %v", err)
	}
	<-firstSession.started
	firstSession.release <- struct{}{}
	if err := <-secondSameDone; err != nil {
		t.Fatalf("serialized second Apply() = %v", err)
	}
}

func mutationSetSeenOperation(logical identity.LogicalMailboxID, id string) provider.Operation {
	return provider.Operation{ID: id, Kind: provider.OperationSetFlags, SetFlags: &provider.SetFlagsOperation{Ref: provider.ProviderMessageRef{Mailbox: provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: 17}, RawID: "42"}, Add: []provider.MessageFlag{provider.FlagSeen}}}
}

func mutationDraftMailbox(logical identity.LogicalMailboxID, mailbox mail.ProviderMailbox) provider.MailboxRef {
	return provider.MailboxRef{Logical: logical, Provider: mailbox, ExpectedUIDValidity: 17}
}

func mutationSubmitOperation(id string) provider.Operation {
	messageID := "<send-once@example.test>"
	return provider.Operation{ID: id, Kind: provider.OperationSubmit, Submit: &provider.SubmitOperation{EnvelopeFrom: "from@example.test", Recipients: []string{"to@example.test"}, MessageID: messageID, Message: []byte("Message-ID: " + messageID + "\r\nSubject: test\r\n\r\nbody")}}
}

func mutationDraft(t *testing.T, logical identity.LogicalMailboxID, id string, revision uint64) mail.Draft {
	t.Helper()
	messageID := "<" + id + "@example.test>"
	rfc5322 := []byte("Message-ID: " + messageID + "\r\nFrom: sender@example.test\r\nTo: recipient@example.test\r\nSubject: draft\r\n\r\nexact persisted draft body")
	digest := mail.Digest(rfc5322)
	return mail.Draft{
		ID: mail.DraftID(id), Revision: revision, Subject: "draft", Body: "exact persisted draft body", UpdatedAt: time.Date(2026, 8, 12, 11, 0, 0, 0, time.UTC),
		LogicalMailbox: logical, From: []mail.Address{{Mailbox: "sender@example.test"}}, To: []mail.Address{{Mailbox: "recipient@example.test"}},
		RFCMessageID: messageID, RFC5322: rfc5322, ContentDigest: digest[:], SyncState: mail.DraftLocal,
	}
}

func mutationAccount(t *testing.T, value string) identity.AccountID {
	t.Helper()
	account, err := identity.ParseAccountID(value)
	if err != nil {
		t.Fatal(err)
	}
	return account
}

func mutationMailbox(t *testing.T, fill byte) identity.LogicalMailboxID {
	t.Helper()
	raw := make([]byte, 32)
	for index := range raw {
		raw[index] = fill
	}
	mailbox, err := identity.NewLogicalMailboxID(raw)
	if err != nil {
		t.Fatal(err)
	}
	return mailbox
}

func mutationSessionOwner(t *testing.T, logical identity.LogicalMailboxID, providerSession provider.ProviderSession) *nodesession.Owner {
	t.Helper()
	owner, err := nodesession.New(logical, providerSession)
	if err != nil {
		t.Fatal(err)
	}
	return owner
}

type recordingVerifier struct {
	events     *[]string
	principals []sessionauth.Principal
	verified   VerifiedOperation
	err        error
	// revokedSigner: the signer is no longer a member of the current trust head.
	revokedSigner bool
}

type mapVerifier struct {
	mu     sync.Mutex
	events *[]string
	values map[string]VerifiedOperation
}

func parentForTestVerified(value VerifiedOperation) (VerifiedParent, error) {
	key := value.IdempotencyKey
	if key == "" {
		key = value.Operation.ID
	}
	count := len(value.Operations)
	if value.Draft != nil || value.Operation.Kind != "" {
		count = 1
	}
	if key == "" || count == 0 {
		return VerifiedParent{}, errors.New("incomplete test verified operation")
	}
	return VerifiedParent{LogicalMailbox: value.LogicalMailbox, AuthorityEpoch: value.AuthorityEpoch, IdempotencyKey: key, ChildCount: count}, nil
}

func (verifier *mapVerifier) Preflight(_ context.Context, _ sessionauth.Principal, canonical []byte) (VerifiedParent, error) {
	if verifier.events != nil {
		verifier.mu.Lock()
		*verifier.events = append(*verifier.events, "verify")
		verifier.mu.Unlock()
	}
	value, found := verifier.values[string(canonical)]
	if !found {
		return VerifiedParent{}, errors.New("unknown canonical operation")
	}
	return parentForTestVerified(value)
}

func (verifier *recordingVerifier) Preflight(_ context.Context, principal sessionauth.Principal, _ []byte) (VerifiedParent, error) {
	*verifier.events = append(*verifier.events, "verify")
	verifier.principals = append(verifier.principals, principal)
	if verifier.err != nil {
		return VerifiedParent{}, verifier.err
	}
	return parentForTestVerified(verifier.verified)
}

func resolveTestVerified(value VerifiedOperation, parent VerifiedParent, ordinal int) (ResolvedChild, error) {
	if parent.LogicalMailbox != value.LogicalMailbox || parent.AuthorityEpoch != value.AuthorityEpoch || ordinal < 0 || ordinal >= parent.ChildCount {
		return ResolvedChild{}, errors.New("test verified parent mismatch")
	}
	if value.Draft != nil {
		return ResolvedChild{Ordinal: ordinal, Draft: value.Draft}, nil
	}
	if len(value.Operations) > 0 {
		return ResolvedChild{Ordinal: ordinal, Operation: value.Operations[ordinal]}, nil
	}
	return ResolvedChild{Ordinal: ordinal, Operation: value.Operation}, nil
}

func (verifier *recordingVerifier) Resolve(_ context.Context, _ sessionauth.Principal, _ []byte, parent VerifiedParent, ordinal int) (ResolvedChild, error) {
	if verifier.err != nil {
		return ResolvedChild{}, verifier.err
	}
	return resolveTestVerified(verifier.verified, parent, ordinal)
}

func (verifier *mapVerifier) Resolve(_ context.Context, _ sessionauth.Principal, canonical []byte, parent VerifiedParent, ordinal int) (ResolvedChild, error) {
	verifier.mu.Lock()
	value, found := verifier.values[string(canonical)]
	verifier.mu.Unlock()
	if !found {
		return ResolvedChild{}, errors.New("unknown canonical operation")
	}
	return resolveTestVerified(value, parent, ordinal)
}

func mutationTestPrincipal(t *testing.T, account identity.AccountID) sessionauth.Principal {
	t.Helper()
	client, err := identity.ParseDeviceID("30000000-0000-4000-8000-000000000091")
	if err != nil {
		t.Fatal(err)
	}
	node, err := identity.ParseDeviceID("30000000-0000-4000-8000-000000000092")
	if err != nil {
		t.Fatal(err)
	}
	epoch, err := identity.NewTrustEpoch(1)
	if err != nil {
		t.Fatal(err)
	}
	return sessionauth.Principal{AccountID: account, ClientID: client, NodeID: node, TrustEpoch: epoch}
}

type recordingSession struct {
	mu       sync.Mutex
	events   *[]string
	outcome  provider.OperationOutcome
	err      error
	sequence []recordedProviderResult
	count    int
	seen     []provider.Operation
	// onApply runs inside the provider call, after the durable
	// provider-start boundary, e.g. to end the request context mid-call.
	onApply func()
}

type recordedProviderResult struct {
	outcome provider.OperationOutcome
	err     error
}

func (session *recordingSession) Capabilities() provider.ProviderCapabilities {
	return gmailCapabilities()
}
func (session *recordingSession) Close() error { return nil }
func (session *recordingSession) DiscoverMailboxes(context.Context) (provider.MailboxCatalog, error) {
	return provider.MailboxCatalog{}, errors.New("not used")
}
func (session *recordingSession) Synchronize(context.Context, provider.SyncRequest) (provider.SyncPage, error) {
	return provider.SyncPage{}, errors.New("not used")
}
func (session *recordingSession) FetchPart(context.Context, provider.PartRequest) (provider.FetchedPart, error) {
	return nil, errors.New("not used")
}
func (session *recordingSession) WaitForChange(context.Context, provider.ChangeRequest) (provider.ChangeSignal, error) {
	return provider.ChangeSignal{}, errors.New("not used")
}
func (session *recordingSession) Apply(_ context.Context, operation provider.Operation) (provider.OperationOutcome, error) {
	session.mu.Lock()
	index := session.count
	session.count++
	session.seen = append(session.seen, operation)
	result := recordedProviderResult{outcome: session.outcome, err: session.err}
	if index < len(session.sequence) {
		result = session.sequence[index]
	}
	onApply := session.onApply
	session.mu.Unlock()
	if onApply != nil {
		onApply()
	}
	*session.events = append(*session.events, "provider:apply")
	return result.outcome, result.err
}

func (session *recordingSession) calls() int {
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.count
}

func (session *recordingSession) operations() []provider.Operation {
	session.mu.Lock()
	defer session.mu.Unlock()
	return append([]provider.Operation(nil), session.seen...)
}

type gatedSession struct {
	started chan struct{}
	release chan struct{}
}

func newGatedSession() *gatedSession {
	return &gatedSession{started: make(chan struct{}, 2), release: make(chan struct{}, 2)}
}

func (session *gatedSession) Capabilities() provider.ProviderCapabilities { return gmailCapabilities() }
func (session *gatedSession) Close() error                                { return nil }
func (session *gatedSession) DiscoverMailboxes(context.Context) (provider.MailboxCatalog, error) {
	return provider.MailboxCatalog{}, errors.New("not used")
}
func (session *gatedSession) Synchronize(context.Context, provider.SyncRequest) (provider.SyncPage, error) {
	return provider.SyncPage{}, errors.New("not used")
}
func (session *gatedSession) FetchPart(context.Context, provider.PartRequest) (provider.FetchedPart, error) {
	return nil, errors.New("not used")
}
func (session *gatedSession) WaitForChange(context.Context, provider.ChangeRequest) (provider.ChangeSignal, error) {
	return provider.ChangeSignal{}, errors.New("not used")
}
func (session *gatedSession) Apply(ctx context.Context, _ provider.Operation) (provider.OperationOutcome, error) {
	select {
	case session.started <- struct{}{}:
	case <-ctx.Done():
		return provider.OperationOutcome{}, ctx.Err()
	}
	select {
	case <-session.release:
		return provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}, nil
	case <-ctx.Done():
		return provider.OperationOutcome{}, ctx.Err()
	}
}

func gmailCapabilities() provider.ProviderCapabilities {
	return provider.ProviderCapabilities{
		Provider: provider.ProviderGmail, Authentication: provider.AuthenticationOAuthBearer,
		IMAPTransport: provider.TransportImplicitTLS, SMTPTransport: provider.TransportImplicitTLS,
		ChangeMode: provider.ChangeIdle, MoveMode: provider.MoveNative, DeleteMode: provider.DeleteGmailTrash,
		LabelMode: provider.LabelGmailLabels, AppendMode: provider.AppendWithUID, SentPolicy: provider.SentProviderManaged,
	}
}

type recordingJournal struct {
	mu                        sync.Mutex
	events                    *[]string
	entries                   map[string]mail.OperationJournal
	parents                   map[string]mail.Operation
	recorded                  mail.OperationJournal
	recordedParent            mail.Operation
	drafts                    []savedDraft
	draftsByID                map[mail.DraftID]mail.Draft
	failRecordAfter           int
	failRecord                bool
	recordErr                 error
	recordedCount             int
	failCompleteAfter         int
	completed                 int
	failParentTransition      bool
	failMark                  bool
	failClaim                 bool
	staleAtClaim              bool
	staleAtMark               bool
	staleProviderEpochAtClaim bool
	staleProviderEpochAtMark  bool
	// claimedAt and markedAt record the clock values the service passed to
	// the claim and the provider-start boundary.
	claimedAt time.Time
	markedAt  time.Time
}

var errInjectedRecordFailure = errors.New("injected durable child record failure")

func (journal *recordingJournal) RecordParent(_ context.Context, _ identity.AccountID, operation mail.Operation) (mail.Operation, error) {
	if err := operation.ValidateForRecord(); err != nil {
		return mail.Operation{}, err
	}
	journal.mu.Lock()
	defer journal.mu.Unlock()
	if journal.parents == nil {
		journal.parents = map[string]mail.Operation{}
	}
	if existing, found := journal.parents[operation.ID]; found {
		if existing.Digest != operation.Digest || existing.SignerDeviceID != operation.SignerDeviceID || existing.SignerTrustEpoch != operation.SignerTrustEpoch {
			return mail.Operation{}, mail.ErrConflict
		}
		return existing, nil
	}
	operation.State = mail.OperationPending
	journal.recordedCount++
	if journal.failRecordAfter != 0 && journal.recordedCount > journal.failRecordAfter {
		return mail.Operation{}, mail.ErrConflict
	}
	journal.parents[operation.ID] = operation
	journal.recordedParent = operation
	*journal.events = append(*journal.events, "record:pending")
	return operation, nil
}

func (journal *recordingJournal) TransitionParent(_ context.Context, _ identity.AccountID, id string, state mail.OperationState, result []byte, reconciled bool) error {
	journal.mu.Lock()
	defer journal.mu.Unlock()
	operation, found := journal.parents[id]
	if journal.failParentTransition || !found || operation.State.Terminal() || operation.State.ValidateTransition(state, reconciled, result) != nil {
		return mail.ErrConflict
	}
	operation.State, operation.Result, operation.Reconciled = state, append([]byte(nil), result...), reconciled
	journal.parents[id] = operation
	*journal.events = append(*journal.events, "parent:"+string(state))
	return nil
}

func (journal *recordingJournal) Read(_ context.Context, _ identity.AccountID, id string) (mail.OperationJournal, error) {
	journal.mu.Lock()
	defer journal.mu.Unlock()
	entry, found := journal.entries[id]
	if !found {
		return mail.OperationJournal{}, mail.ErrNotFound
	}
	return cloneJournal(entry), nil
}

type savedDraft struct {
	draft    mail.Draft
	expected uint64
}

func encodedOutcomeForTest(outcome provider.OperationOutcome) []byte {
	encoded, err := encodeOutcome(outcome)
	if err != nil {
		panic(err)
	}
	return encoded
}

func onlyJournalEntry(t *testing.T, journal *recordingJournal) mail.OperationJournal {
	t.Helper()
	journal.mu.Lock()
	defer journal.mu.Unlock()
	if len(journal.entries) != 1 {
		t.Fatalf("journal entries = %#v; want exactly one child receipt", journal.entries)
	}
	for _, entry := range journal.entries {
		return cloneJournal(entry)
	}
	panic("unreachable")
}

func (journal *recordingJournal) Record(_ context.Context, _ identity.AccountID, entry mail.OperationJournal) (mail.OperationJournal, error) {
	journal.mu.Lock()
	defer journal.mu.Unlock()
	journal.recordedCount++
	if journal.failRecord {
		return mail.OperationJournal{}, errInjectedRecordFailure
	}
	if journal.recordErr != nil {
		return mail.OperationJournal{}, journal.recordErr
	}
	if journal.failRecordAfter != 0 && journal.recordedCount > journal.failRecordAfter {
		return mail.OperationJournal{}, errInjectedRecordFailure
	}
	if journal.entries == nil {
		journal.entries = map[string]mail.OperationJournal{}
	}
	if existing, found := journal.entries[entry.ID]; found {
		if existing.Digest != entry.Digest || existing.LogicalMailbox != entry.LogicalMailbox || existing.AuthorityEpoch != entry.AuthorityEpoch || existing.Kind != entry.Kind || existing.RecoveryEvidence != entry.RecoveryEvidence || existing.MoveDestination != entry.MoveDestination || existing.SignerDeviceID != entry.SignerDeviceID || existing.SignerTrustEpoch != entry.SignerTrustEpoch || existing.DraftChild != entry.DraftChild || string(existing.Canonical) != string(entry.Canonical) {
			return mail.OperationJournal{}, mail.ErrConflict
		}
		return cloneJournal(existing), nil
	}
	entry.State = mail.OperationPending
	entry.AvailableAt = time.Unix(0, 1).UTC()
	journal.entries[entry.ID] = cloneJournal(entry)
	journal.recorded = cloneJournal(entry)
	*journal.events = append(*journal.events, "record:pending")
	return cloneJournal(entry), nil
}

func (journal *recordingJournal) ClaimMailboxHead(_ context.Context, _ identity.AccountID, logical identity.LogicalMailboxID, owner string, now, expiresAt time.Time) (mail.OperationJournal, bool, error) {
	journal.mu.Lock()
	defer journal.mu.Unlock()
	if journal.failClaim {
		return mail.OperationJournal{}, false, mail.ErrConflict
	}
	journal.claimedAt = now
	entries := make([]mail.OperationJournal, 0, len(journal.entries))
	for _, candidate := range journal.entries {
		if candidate.LogicalMailbox == logical && !candidate.State.Terminal() {
			entries = append(entries, candidate)
		}
	}
	if len(entries) == 0 {
		return mail.OperationJournal{}, false, mail.ErrConflict
	}
	sort.Slice(entries, func(left, right int) bool {
		if entries[left].AvailableAt.Equal(entries[right].AvailableAt) {
			return entries[left].ID < entries[right].ID
		}
		return entries[left].AvailableAt.Before(entries[right].AvailableAt)
	})
	entry := entries[0]
	if journal.staleAtClaim || journal.staleProviderEpochAtClaim {
		terminal, err := journal.finalizeStaleAuthorityLocked(entry, owner, now, journal.staleProviderEpochAtClaim)
		return terminal, false, err
	}
	if entry.State == mail.OperationPending {
		if now.Before(entry.AvailableAt) {
			return cloneJournal(entry), false, nil
		}
		entry.State = mail.OperationExecuting
		entry.Attempt++
		entry.LeaseOwner = owner
		expires := expiresAt
		entry.LeaseExpiresAt = &expires
		journal.entries[entry.ID] = cloneJournal(entry)
		*journal.events = append(*journal.events, "claim:executing")
		return cloneJournal(entry), true, nil
	}
	if entry.State == mail.OperationExecuting && entry.ProviderStartedAt == nil && (entry.LeaseExpiresAt == nil || !now.Before(*entry.LeaseExpiresAt) || entry.LeaseOwner == owner) {
		entry.State = mail.OperationExecuting
		entry.Attempt++
		entry.LeaseOwner = owner
		expires := expiresAt
		entry.LeaseExpiresAt = &expires
		journal.entries[entry.ID] = cloneJournal(entry)
		*journal.events = append(*journal.events, "claim:executing")
		return cloneJournal(entry), true, nil
	}
	if entry.State == mail.OperationExecuting && entry.ProviderStartedAt != nil {
		entry.State = mail.OperationReconciling
		entry.LeaseOwner = ""
		entry.LeaseExpiresAt = nil
		journal.entries[entry.ID] = cloneJournal(entry)
		*journal.events = append(*journal.events, "claim:reconciling")
		return cloneJournal(entry), false, nil
	}
	return cloneJournal(entry), false, nil
}

func (journal *recordingJournal) MarkProviderStarted(_ context.Context, _ identity.AccountID, id string, digest [32]byte, owner string, now time.Time) (mail.OperationJournal, error) {
	journal.mu.Lock()
	defer journal.mu.Unlock()
	entry, found := journal.entries[id]
	if journal.staleAtMark || journal.staleProviderEpochAtMark {
		if !found || entry.Digest != digest || entry.State != mail.OperationExecuting || entry.ProviderStartedAt != nil || entry.LeaseOwner != owner {
			return mail.OperationJournal{}, mail.ErrConflict
		}
		return journal.finalizeStaleAuthorityLocked(entry, owner, now, journal.staleProviderEpochAtMark)
	}
	if journal.failMark || !found || entry.Digest != digest || entry.State != mail.OperationExecuting || entry.ProviderStartedAt != nil || entry.LeaseOwner != owner {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	started := now
	journal.markedAt = now
	entry.ProviderStartedAt = &started
	journal.entries[id] = cloneJournal(entry)
	*journal.events = append(*journal.events, "started")
	return cloneJournal(entry), nil
}

// finalizeStaleAuthorityLocked models the repository's transaction-local
// no-provider stale fence. Its caller already selected the mailbox head or
// holds the exact claim; no separately callable rejection transaction exists.
func (journal *recordingJournal) finalizeStaleAuthorityLocked(entry mail.OperationJournal, owner string, now time.Time, providerEpochChanged bool) (mail.OperationJournal, error) {
	if entry.ProviderStartedAt != nil || entry.State == mail.OperationReconciling || entry.State.Terminal() {
		return cloneJournal(entry), nil
	}
	if entry.State == mail.OperationPending {
		entry.State = mail.OperationExecuting
		entry.Attempt++
		entry.LeaseOwner = owner
		expires := now.Add(2 * time.Minute)
		entry.LeaseExpiresAt = &expires
	}
	if entry.State != mail.OperationExecuting || entry.ProviderStartedAt != nil {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	if !entry.DraftChild.Empty() {
		draft, found := journal.draftsByID[entry.DraftChild.DraftID]
		if !found || draft.LogicalMailbox != entry.LogicalMailbox || draft.Revision != entry.DraftChild.ExpectedRevision+1 {
			return mail.OperationJournal{}, mail.ErrConflict
		}
		next := cloneDraft(draft)
		next.Revision++
		next.UpdatedAt = now.UTC()
		switch entry.DraftChild.Action {
		case mail.DraftMutationSave:
			if draft.SyncState != mail.DraftAppendPending || draft.ProviderRef != nil {
				return mail.OperationJournal{}, mail.ErrConflict
			}
			if providerEpochChanged && next.PreviousProviderRef != nil {
				next.SyncState, next.ProviderRef = mail.DraftReconciling, nil
			} else if next.PreviousProviderRef == nil {
				next.SyncState = mail.DraftLocal
			} else {
				next.SyncState = mail.DraftAppended
				next.ProviderRef = next.PreviousProviderRef
				next.PreviousProviderRef = nil
			}
		case mail.DraftMutationDelete:
			if draft.SyncState != mail.DraftDeletePending || draft.ProviderRef == nil || draft.DeletedAt == nil {
				return mail.OperationJournal{}, mail.ErrConflict
			}
			if providerEpochChanged {
				next.PreviousProviderRef = next.ProviderRef
				next.ProviderRef, next.DeletedAt, next.SyncState = nil, nil, mail.DraftReconciling
			} else {
				next.SyncState, next.DeletedAt = mail.DraftAppended, nil
			}
		case mail.DraftMutationSend:
			if draft.SyncState != mail.DraftSendPending || draft.ProviderRef == nil {
				return mail.OperationJournal{}, mail.ErrConflict
			}
			next.SyncState, next.DeletedAt = mail.DraftAppended, nil
		default:
			return mail.OperationJournal{}, mail.ErrConflict
		}
		journal.draftsByID[next.ID] = next
		*journal.events = append(*journal.events, "draft:"+string(next.SyncState))
	}
	entry.State = mail.OperationConflicted
	outcome := draftConflictOutcome()
	if providerEpochChanged {
		outcome.Code = provider.CodeProviderEpochChanged
	}
	entry.Result = encodedOutcomeForTest(outcome)
	entry.SentCopyState = vocabulary.SentCopyNotApplicable
	entry.LeaseOwner, entry.LeaseExpiresAt = "", nil
	journal.entries[entry.ID] = cloneJournal(entry)
	*journal.events = append(*journal.events, "complete:conflicted")
	return cloneJournal(entry), nil
}

func (journal *recordingJournal) RejectUnstartedOperation(_ context.Context, _ identity.AccountID, expected mail.OperationJournal, owner string, now time.Time) (mail.OperationJournal, error) {
	journal.mu.Lock()
	defer journal.mu.Unlock()
	entry, found := journal.entries[expected.ID]
	if !found || entry.Digest != expected.Digest || entry.LogicalMailbox != expected.LogicalMailbox || entry.AuthorityEpoch != expected.AuthorityEpoch || entry.Kind != expected.Kind || entry.SignerDeviceID != expected.SignerDeviceID || entry.SignerTrustEpoch != expected.SignerTrustEpoch || entry.DraftChild != expected.DraftChild || entry.RecoveryEvidence != expected.RecoveryEvidence || string(entry.Canonical) != string(expected.Canonical) {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	if entry.ProviderStartedAt != nil || entry.State == mail.OperationReconciling || entry.State.Terminal() || entry.State == mail.OperationExecuting && entry.LeaseOwner != owner && entry.LeaseExpiresAt != nil && now.Before(*entry.LeaseExpiresAt) {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	return journal.finalizeStaleAuthorityLocked(entry, owner, now, false)
}

func (journal *recordingJournal) Retry(_ context.Context, _ identity.AccountID, id string, digest [32]byte, owner string, now, availableAt time.Time) (mail.OperationJournal, error) {
	journal.mu.Lock()
	defer journal.mu.Unlock()
	entry, found := journal.entries[id]
	if !found || entry.Digest != digest || entry.State != mail.OperationExecuting || entry.LeaseOwner != owner || !availableAt.After(now) {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	entry.State = mail.OperationPending
	entry.AvailableAt = availableAt
	entry.LeaseOwner = ""
	entry.LeaseExpiresAt = nil
	entry.ProviderStartedAt = nil
	journal.entries[id] = cloneJournal(entry)
	*journal.events = append(*journal.events, "retry:pending")
	return cloneJournal(entry), nil
}

func (journal *recordingJournal) Complete(_ context.Context, _ identity.AccountID, id string, digest [32]byte, owner string, state mail.OperationState, result []byte, providerReference string, sentCopyState vocabulary.SentCopyState) (mail.OperationJournal, error) {
	journal.mu.Lock()
	defer journal.mu.Unlock()
	journal.completed++
	if journal.failCompleteAfter != 0 && journal.completed > journal.failCompleteAfter {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	entry, found := journal.entries[id]
	if !found || entry.Digest != digest || entry.State != mail.OperationExecuting || entry.LeaseOwner != owner {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	entry.State = state
	entry.Result = append([]byte(nil), result...)
	entry.ProviderReference = providerReference
	entry.SentCopyState = sentCopyState
	entry.LeaseOwner = ""
	entry.LeaseExpiresAt = nil
	journal.entries[id] = cloneJournal(entry)
	*journal.events = append(*journal.events, "complete:"+string(state))
	return cloneJournal(entry), nil
}

func (journal *recordingJournal) RejectPreparedDraftChild(_ context.Context, _ identity.AccountID, expected mail.OperationJournal, owner string, result []byte, _ time.Time) (mail.OperationJournal, error) {
	journal.mu.Lock()
	defer journal.mu.Unlock()
	entry, found := journal.entries[expected.ID]
	if !found || entry.Digest != expected.Digest || entry.LogicalMailbox != expected.LogicalMailbox || entry.AuthorityEpoch != expected.AuthorityEpoch || entry.Kind != expected.Kind || entry.SignerDeviceID != expected.SignerDeviceID || entry.SignerTrustEpoch != expected.SignerTrustEpoch || entry.DraftChild != expected.DraftChild || string(entry.Canonical) != string(expected.Canonical) || entry.State != mail.OperationPending || entry.DraftChild.Empty() || owner == "" {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	entry.State = mail.OperationConflicted
	entry.Result = append([]byte(nil), result...)
	entry.SentCopyState = vocabulary.SentCopyNotApplicable
	journal.entries[expected.ID] = cloneJournal(entry)
	*journal.events = append(*journal.events, "complete:conflicted")
	return cloneJournal(entry), nil
}

func (journal *recordingJournal) FinalizeDraftChild(_ context.Context, _ identity.AccountID, expected mail.OperationJournal, owner string, outcome provider.OperationOutcome, result []byte, now time.Time) (mail.OperationJournal, error) {
	journal.mu.Lock()
	defer journal.mu.Unlock()
	entry, found := journal.entries[expected.ID]
	if !found || entry.Digest != expected.Digest || entry.LogicalMailbox != expected.LogicalMailbox || entry.AuthorityEpoch != expected.AuthorityEpoch || entry.Kind != expected.Kind || entry.SignerDeviceID != expected.SignerDeviceID || entry.SignerTrustEpoch != expected.SignerTrustEpoch || entry.DraftChild != expected.DraftChild || string(entry.Canonical) != string(expected.Canonical) || entry.State != mail.OperationExecuting || entry.ProviderStartedAt == nil || entry.LeaseOwner != owner {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	if journal.draftsByID == nil {
		journal.draftsByID = make(map[mail.DraftID]mail.Draft)
	}
	draft, found := journal.draftsByID[expected.DraftChild.DraftID]
	if !found {
		return mail.OperationJournal{}, mail.ErrNotFound
	}
	next := cloneDraft(draft)
	next.Revision++
	next.UpdatedAt = now.UTC()
	switch expected.DraftChild.Action {
	case mail.DraftMutationSave:
		if draft.SyncState != mail.DraftAppendPending {
			return mail.OperationJournal{}, mail.ErrConflict
		}
		switch outcome.State {
		case provider.OutcomeApplied:
			next.ProviderRef = &mail.DraftProviderReference{Mailbox: expected.DraftChild.AppendDestination, RawID: outcome.DestinationRawID}
			if next.PreviousProviderRef == nil {
				next.SyncState = mail.DraftAppended
			} else {
				next.SyncState = mail.DraftDeletePending
			}
		case provider.OutcomeRejected, provider.OutcomeConflicted:
			if next.PreviousProviderRef == nil {
				next.SyncState, next.ProviderRef = mail.DraftLocal, nil
			} else {
				next.SyncState = mail.DraftAppended
				next.ProviderRef = next.PreviousProviderRef
				next.PreviousProviderRef = nil
			}
		default:
			return mail.OperationJournal{}, mail.ErrConflict
		}
	case mail.DraftMutationDelete:
		if draft.SyncState != mail.DraftDeletePending {
			return mail.OperationJournal{}, mail.ErrConflict
		}
		if outcome.State == provider.OutcomeApplied {
			next.SyncState = mail.DraftDeleted
		} else if outcome.State == provider.OutcomeRejected || outcome.State == provider.OutcomeConflicted {
			next.SyncState, next.DeletedAt = mail.DraftAppended, nil
		} else {
			return mail.OperationJournal{}, mail.ErrConflict
		}
	case mail.DraftMutationSend:
		if draft.SyncState != mail.DraftSendPending {
			return mail.OperationJournal{}, mail.ErrConflict
		}
		switch outcome.State {
		case provider.OutcomeApplied:
			next.SyncState = mail.DraftDeletePending
			deletedAt := next.UpdatedAt
			next.DeletedAt = &deletedAt
		case provider.OutcomeDeliveryUncertain:
			next.SyncState, next.DeletedAt = mail.DraftSendUncertain, nil
		case provider.OutcomeRejected, provider.OutcomeConflicted:
			next.SyncState, next.DeletedAt = mail.DraftAppended, nil
		default:
			return mail.OperationJournal{}, mail.ErrConflict
		}
	default:
		return mail.OperationJournal{}, mail.ErrConflict
	}
	journal.draftsByID[next.ID] = cloneDraft(next)
	journal.drafts = append(journal.drafts, savedDraft{draft: next, expected: draft.Revision})
	*journal.events = append(*journal.events, "draft:"+string(next.SyncState))
	entry.State = journalState(outcome.State)
	entry.Result = append([]byte(nil), result...)
	entry.ProviderReference = outcome.ProviderReference
	entry.SentCopyState = outcome.SentCopy
	entry.LeaseOwner = ""
	entry.LeaseExpiresAt = nil
	journal.entries[expected.ID] = cloneJournal(entry)
	*journal.events = append(*journal.events, "complete:"+string(entry.State))
	return cloneJournal(entry), nil
}

func (journal *recordingJournal) Reconcile(_ context.Context, _ identity.AccountID, id string, digest [32]byte, owner string, now time.Time) (mail.OperationJournal, error) {
	journal.mu.Lock()
	defer journal.mu.Unlock()
	entry, found := journal.entries[id]
	if !found || entry.Digest != digest || entry.State != mail.OperationExecuting || entry.LeaseOwner != owner {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	entry.State = mail.OperationReconciling
	entry.LeaseOwner = ""
	entry.LeaseExpiresAt = nil
	started := now
	entry.ProviderStartedAt = &started
	journal.entries[id] = cloneJournal(entry)
	*journal.events = append(*journal.events, "reconcile")
	return cloneJournal(entry), nil
}

func (journal *recordingJournal) Resolve(_ context.Context, _ identity.AccountID, id string, digest [32]byte, state mail.OperationState, result []byte, providerReference string, sentCopyState vocabulary.SentCopyState) (mail.OperationJournal, error) {
	journal.mu.Lock()
	defer journal.mu.Unlock()
	entry, found := journal.entries[id]
	if !found || entry.Digest != digest || !state.Terminal() {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	if entry.State.Terminal() {
		if entry.State == state && string(entry.Result) == string(result) && entry.ProviderReference == providerReference && entry.SentCopyState == sentCopyState {
			return cloneJournal(entry), nil
		}
		if entry.State != mail.OperationDeliveryUncertain || entry.Reconciled || state == mail.OperationDeliveryUncertain {
			return mail.OperationJournal{}, mail.ErrConflict
		}
	} else if entry.State != mail.OperationReconciling || entry.ProviderStartedAt == nil {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	entry.State = state
	entry.Result = append([]byte(nil), result...)
	entry.Reconciled = state != mail.OperationDeliveryUncertain
	entry.ProviderReference = providerReference
	entry.SentCopyState = sentCopyState
	journal.entries[id] = cloneJournal(entry)
	*journal.events = append(*journal.events, "resolve:"+string(state))
	return cloneJournal(entry), nil
}

// ExpireUnresolved models the repository's reconciliation-window resolution for ordinary
// receipts. Draft children are covered by the PostgreSQL owner's live tests.
func (journal *recordingJournal) ExpireUnresolved(_ context.Context, _ identity.AccountID, id string, digest [32]byte, now time.Time) (mail.OperationJournal, error) {
	journal.mu.Lock()
	defer journal.mu.Unlock()
	entry, found := journal.entries[id]
	if !found || entry.Digest != digest {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	if !entry.ReconciliationExpired(now) {
		return cloneJournal(entry), nil
	}
	if !entry.DraftChild.Empty() {
		return mail.OperationJournal{}, mail.ErrConflict
	}
	outcome := provider.UnobservedReconciliationOutcome(entry.Kind)
	entry.State = journalState(outcome.State)
	entry.Result = encodedOutcomeForTest(outcome)
	entry.Reconciled = false
	entry.ProviderReference = ""
	entry.SentCopyState = outcome.SentCopy
	journal.entries[id] = cloneJournal(entry)
	*journal.events = append(*journal.events, "expire:"+string(entry.State))
	return cloneJournal(entry), nil
}

func (journal *recordingJournal) SaveDraft(_ context.Context, _ identity.AccountID, draft mail.Draft, expected uint64) error {
	if err := draft.Validate(expected); err != nil {
		return err
	}
	journal.mu.Lock()
	defer journal.mu.Unlock()
	if journal.draftsByID == nil {
		journal.draftsByID = make(map[mail.DraftID]mail.Draft)
	}
	current, found := journal.draftsByID[draft.ID]
	if (expected == 0 && found) || (expected != 0 && (!found || current.Revision != expected)) {
		return mail.ErrRevisionMismatch
	}
	if found && current.DeletedAt != nil && draft.DeletedAt == nil {
		return mail.ErrConflict
	}
	journal.draftsByID[draft.ID] = cloneDraft(draft)
	journal.drafts = append(journal.drafts, savedDraft{draft: draft, expected: expected})
	if journal.events != nil {
		*journal.events = append(*journal.events, "draft:"+string(draft.SyncState))
	}
	return nil
}

func (journal *recordingJournal) ReadDraft(_ context.Context, _ identity.AccountID, id mail.DraftID) (mail.Draft, error) {
	journal.mu.Lock()
	defer journal.mu.Unlock()
	draft, found := journal.draftsByID[id]
	if !found {
		return mail.Draft{}, mail.ErrNotFound
	}
	return cloneDraft(draft), nil
}

func (journal *recordingJournal) savedDrafts() []savedDraft {
	journal.mu.Lock()
	defer journal.mu.Unlock()
	return append([]savedDraft(nil), journal.drafts...)
}

func cloneJournal(entry mail.OperationJournal) mail.OperationJournal {
	entry.Canonical = append([]byte(nil), entry.Canonical...)
	entry.Result = append([]byte(nil), entry.Result...)
	if entry.LeaseExpiresAt != nil {
		copy := *entry.LeaseExpiresAt
		entry.LeaseExpiresAt = &copy
	}
	if entry.ProviderStartedAt != nil {
		copy := *entry.ProviderStartedAt
		entry.ProviderStartedAt = &copy
	}
	return entry
}

func cloneDraft(draft mail.Draft) mail.Draft {
	return draft.Clone()
}

// NS-1: a safe retry backs off longer with each call, and a change to message state stops being retried after
// maximumSafeRetryAttempts calls: it ends rejected and its mailbox's later actions run. Retried every second with
// no end, it held the mailbox for the length of an outage and then applied a change that could be hours old.
func TestMutationSafeRetriesBackOffAndEndRejected(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000031")
	logical := mutationMailbox(t, 31)
	now := time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC)
	operation := mutationSetSeenOperation(logical, "retry-safe-exhausted")
	events := []string{}
	journal := &recordingJournal{events: &events}
	session := &recordingSession{events: &events, err: provider.NewError(provider.TagUnavailable, provider.RetrySafe, 0, nil)}
	service, err := newTestService(journal, account, &recordingVerifier{events: &events, verified: VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 1, Operation: operation}}, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "retry-cap-owner", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	canonical := []byte("canonical-retry-safe-exhausted")
	principal := mutationTestPrincipal(t, account)
	var waits []time.Duration
	for call := 1; call < maximumSafeRetryAttempts; call++ {
		if _, err := service.Apply(context.Background(), principal, canonical); !errors.Is(err, ErrProviderUnavailable) {
			t.Fatalf("call %d: Apply() = %v, want ErrProviderUnavailable", call, err)
		}
		stored := onlyJournalEntry(t, journal)
		if stored.State != mail.OperationPending {
			t.Fatalf("call %d: state %s", call, stored.State)
		}
		waits = append(waits, stored.AvailableAt.Sub(now))
		now = stored.AvailableAt
	}
	for index := 1; index < len(waits); index++ {
		if waits[index] < waits[index-1] || waits[index] > maximumRetryBackoff {
			t.Fatalf("backoff %v is not non-decreasing within the bound", waits)
		}
	}
	if waits[0] != minimumRetryBackoff || waits[len(waits)-1] != maximumRetryBackoff {
		t.Fatalf("backoff runs %v to %v, want %v to %v", waits[0], waits[len(waits)-1], minimumRetryBackoff, maximumRetryBackoff)
	}
	got, err := service.Apply(context.Background(), principal, canonical)
	want := provider.OperationOutcome{State: provider.OutcomeRejected, Code: provider.CodeProviderRejected, SentCopy: provider.SentCopyNotApplicable}
	if err != nil || got != want {
		t.Fatalf("call %d: Apply() = %#v, %v; want the change rejected", maximumSafeRetryAttempts, got, err)
	}
	if stored := onlyJournalEntry(t, journal); stored.State != mail.OperationRejected {
		t.Fatalf("receipt after the last call = %s, want rejected", stored.State)
	}
	if session.calls() != maximumSafeRetryAttempts {
		t.Fatalf("provider calls = %d, want %d", session.calls(), maximumSafeRetryAttempts)
	}
}

// NS-4: after a move or delete the provider applied, the service names the folder the message left, so the runtime
// reconciles it now. A flag change, or a move the provider refused, names nothing.
func TestMutationNamesTheSourceFolderOfAnAppliedMoveOrDelete(t *testing.T) {
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000032")
	logical := mutationMailbox(t, 32)
	now := time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC)
	inbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: 17}
	archive := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Archive", Epoch: 1}, ExpectedUIDValidity: 19}
	applied := provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}
	rejected := provider.OperationOutcome{State: provider.OutcomeRejected, Code: provider.CodeProviderRejected, SentCopy: provider.SentCopyNotApplicable}
	for _, test := range []struct {
		name      string
		operation provider.Operation
		outcome   provider.OperationOutcome
		want      []string
	}{
		{"applied move", provider.Operation{ID: "after-move", Kind: provider.OperationMove, Move: &provider.MoveOperation{Ref: provider.ProviderMessageRef{Mailbox: inbox, RawID: "42"}, Destination: archive}}, applied, []string{"INBOX"}},
		{"applied delete", provider.Operation{ID: "after-delete", Kind: provider.OperationDelete, Delete: &provider.DeleteOperation{Ref: provider.ProviderMessageRef{Mailbox: inbox, RawID: "43"}}}, applied, []string{"INBOX"}},
		{"refused move", provider.Operation{ID: "after-refused-move", Kind: provider.OperationMove, Move: &provider.MoveOperation{Ref: provider.ProviderMessageRef{Mailbox: inbox, RawID: "44"}, Destination: archive}}, rejected, nil},
		{"flag change", mutationSetSeenOperation(logical, "after-flag"), applied, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			events := []string{}
			session := &recordingSession{events: &events, outcome: test.outcome}
			service, err := newTestService(&recordingJournal{events: &events}, account, &recordingVerifier{events: &events, verified: VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 1, Operation: test.operation}}, []*nodesession.Owner{mutationSessionOwner(t, logical, session)}, "after-owner", func() time.Time { return now })
			if err != nil {
				t.Fatal(err)
			}
			var left []string
			service.SetAfterMembershipChange(func(source provider.MailboxRef) { left = append(left, source.Provider.ID) })
			if got, err := service.Apply(context.Background(), mutationTestPrincipal(t, account), []byte("canonical-"+test.operation.ID)); err != nil || got != test.outcome {
				t.Fatalf("Apply() = %#v, %v", got, err)
			}
			if !slices.Equal(left, test.want) {
				t.Fatalf("folders named = %v, want %v", left, test.want)
			}
		})
	}
}

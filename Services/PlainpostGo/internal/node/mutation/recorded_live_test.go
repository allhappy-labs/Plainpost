package mutation

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	nodesession "github.com/allhappy-labs/plainpost/services/internal/node/session"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
)

// The recorded half of a test verifier: the parent without the signature check.
func (verifier *recordingVerifier) PreflightRecorded(_ context.Context, _ sessionauth.Principal, _ []byte) (VerifiedParent, error) {
	*verifier.events = append(*verifier.events, "verify-recorded")
	return parentForTestVerified(verifier.verified)
}

func (verifier *recordingVerifier) CurrentRecordedSigner(_ context.Context, _ sessionauth.Principal) (bool, error) {
	return !verifier.revokedSigner, nil
}

// A recorded mutation whose run ended before it finished (here a RetrySafe provider
// failure; equally a restart, or a run that found another head first) is listed for the
// Node's driver and finished by RunRecorded without its signature. Bytes with no receipt
// are refused: RunRecorded never admits a mutation of its own.
func TestLiveARecordedMutationIsFinishedByTheNodeWithoutItsDevice(t *testing.T) {
	repository, account, logical := liveMutationRepository(t)
	ctx := context.Background()
	operation := mutationSetSeenOperation(logical, "live-recorded-driver")
	verified := VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 1, Operation: operation}
	events := []string{}
	providerSession := &recordingSession{
		events: &events,
		sequence: []recordedProviderResult{
			{err: provider.NewError(provider.TagUnavailable, provider.RetrySafe, time.Second, nil)},
			{outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}},
		},
	}
	owner, err := nodesession.New(logical, providerSession)
	if err != nil {
		t.Fatal(err)
	}
	service, err := New(repository, account, &recordingVerifier{events: &events, verified: verified}, []*nodesession.Owner{owner}, liveNoDraftCleanup{})
	if err != nil {
		t.Fatal(err)
	}
	principal := mutationTestPrincipal(t, account)
	canonical := []byte("live-recorded-driver-canonical")

	if recorded, err := service.Recorded(ctx, principal, canonical); err != nil || recorded {
		t.Fatalf("Recorded() before Apply = %v, %v; want false", recorded, err)
	}
	if _, err := service.RunRecorded(ctx, principal, canonical); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("RunRecorded() of unrecorded bytes = %v, want ErrUnauthorized", err)
	}
	if _, err := service.Apply(ctx, principal, canonical); !errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("Apply() = %v, want the RetrySafe unavailability", err)
	}
	if recorded, err := service.Recorded(ctx, principal, canonical); err != nil || !recorded {
		t.Fatalf("Recorded() after Apply = %v, %v; want true", recorded, err)
	}
	// Waiting out its retry backoff it is not listed: a run now would only answer "not yet".
	if waiting, err := service.UnfinishedRecorded(ctx); err != nil || len(waiting) != 0 {
		t.Fatalf("UnfinishedRecorded() during the backoff = %#v, %v; want none", waiting, err)
	}
	stored, err := repository.ReadDurableOperation(ctx, account, deterministicChildOperationID(account, operation.ID, 0))
	if err != nil {
		t.Fatal(err)
	}
	if wait := time.Until(stored.AvailableAt); wait > 0 {
		time.Sleep(wait + 50*time.Millisecond)
	}
	unfinished, err := service.UnfinishedRecorded(ctx)
	if err != nil || len(unfinished) != 1 || string(unfinished[0].Canonical) != string(canonical) || unfinished[0].SignerDeviceID != principal.ClientID || unfinished[0].SignerTrustEpoch != principal.TrustEpoch {
		t.Fatalf("UnfinishedRecorded() = %#v, %v", unfinished, err)
	}
	other := principal
	other.TrustEpoch = 9
	if _, err := service.RunRecorded(ctx, other, canonical); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("RunRecorded() for another signer epoch = %v, want ErrUnauthorized", err)
	}
	got, err := service.RunRecorded(ctx, principal, canonical)
	want := provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}
	if err != nil || got != want {
		t.Fatalf("RunRecorded() = %#v, %v; want %#v", got, err, want)
	}
	if unfinished, err := service.UnfinishedRecorded(ctx); err != nil || len(unfinished) != 0 {
		t.Fatalf("UnfinishedRecorded() after the run = %#v, %v; want none", unfinished, err)
	}
	if final, err := repository.ReadDurableOperation(ctx, account, stored.ID); err != nil || final.State != mail.OperationApplied {
		t.Fatalf("receipt = %v, %v; want applied", final.State, err)
	}
}

// Only each mailbox's head is listed: a receipt queued behind another would answer "not
// yet" on every run, so the driver would start it again and again.
func TestLiveOnlyAMailboxsHeadIsListedForTheDriver(t *testing.T) {
	repository, pool, account, logical := liveMutationDatabase(t)
	ctx := context.Background()
	operation := mutationSetSeenOperation(logical, "live-recorded-head")
	verified := VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 1, Operation: operation}
	events := []string{}
	providerSession := &recordingSession{events: &events, sequence: []recordedProviderResult{{err: provider.NewError(provider.TagUnavailable, provider.RetrySafe, time.Second, nil)}}}
	owner, err := nodesession.New(logical, providerSession)
	if err != nil {
		t.Fatal(err)
	}
	service, err := New(repository, account, &recordingVerifier{events: &events, verified: verified}, []*nodesession.Owner{owner}, liveNoDraftCleanup{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Apply(ctx, mutationTestPrincipal(t, account), []byte("live-recorded-head-canonical")); !errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("Apply() = %v, want the RetrySafe unavailability", err)
	}
	head := deterministicChildOperationID(account, operation.ID, 0)
	if _, err := pool.Exec(ctx, "UPDATE node_operations SET available_at=clock_timestamp()-interval '1 minute' WHERE account_id=$1 AND id=$2", account.String(), head); err != nil {
		t.Fatal(err)
	}
	// A second mutation of the same mailbox is recorded behind it.
	second := mutationSetSeenOperation(logical, "live-recorded-behind")
	behindSession := &recordingSession{events: &events}
	behindOwner, err := nodesession.New(logical, behindSession)
	if err != nil {
		t.Fatal(err)
	}
	behindService, err := New(repository, account, &recordingVerifier{events: &events, verified: VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 1, Operation: second}}, []*nodesession.Owner{behindOwner}, liveNoDraftCleanup{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := behindService.Apply(ctx, mutationTestPrincipal(t, account), []byte("live-recorded-behind-canonical")); err == nil {
		t.Fatal("the mutation behind the head ran")
	}
	behind := deterministicChildOperationID(account, second.ID, 0)
	if stored, err := repository.ReadDurableOperation(ctx, account, behind); err != nil || stored.State.Terminal() {
		t.Fatalf("receipt behind the head = %#v, %v; want recorded, unfinished", stored.State, err)
	}
	listed, err := repository.UnfinishedDurableOperations(ctx, account, 10)
	if err != nil || len(listed) != 1 || listed[0].ID != head {
		ids := []string{}
		for _, entry := range listed {
			ids = append(ids, entry.ID)
		}
		t.Fatalf("UnfinishedDurableOperations() = %v, %v; want only the head %s", ids, err, head)
	}
	// The dispatcher asks the same question (duework.Recorded, 512) for the
	// tenants its holder holds: due while the head is, not while every
	// receipt of the mailbox waits out a backoff.
	recordedDue := func(step string, want bool) {
		t.Helper()
		var work int
		if err := pool.QueryRow(ctx, "SELECT coalesce(bit_or(work),0) FROM plainpost_due_work_tenants('recorded-h', clock_timestamp(), clock_timestamp(), 3, NULL, 16)").Scan(&work); err != nil {
			t.Fatal(err)
		}
		if got := work&512 != 0; got != want {
			t.Fatalf("%s: recorded work due = %v (work %d), want %v", step, got, work, want)
		}
	}
	recordedDue("no lease", false)
	if _, err := pool.Exec(ctx, "INSERT INTO node_tenant_runtime_leases(tenant_id,holder,address,fence,expires_at) SELECT DISTINCT tenant_id,'recorded-h','https://recorded.cell.test',1,now()+interval '1 minute' FROM node_operations WHERE account_id=$1", account.String()); err != nil {
		t.Fatal(err)
	}
	recordedDue("head due", true)
	if _, err := pool.Exec(ctx, "UPDATE node_operations SET available_at=clock_timestamp()+interval '1 hour' WHERE account_id=$1 AND logical_mailbox IS NOT NULL", account.String()); err != nil {
		t.Fatal(err)
	}
	recordedDue("every receipt backing off", false)
	if _, err := pool.Exec(ctx, "UPDATE node_operations SET available_at=clock_timestamp()-interval '1 minute' WHERE account_id=$1 AND id=$2", account.String(), head); err != nil {
		t.Fatal(err)
	}
	recordedDue("head due again", true)
}

// NS-1: a mailbox's actions run in the order they were admitted. A retry's backoff used to move its receipt behind
// one admitted later, which then ran first; the retried one ran after it and won. Mark read, then unread, with a
// provider that fails the first call safely, ended read.
func TestLiveARetriedActionIsNotOvertakenByALaterOneOnItsMailbox(t *testing.T) {
	repository, account, logical := liveMutationRepository(t)
	ctx := context.Background()
	read := mutationSetSeenOperation(logical, "live-order-read")
	unread := mutationSetSeenOperation(logical, "live-order-unread")
	unread.SetFlags.Add, unread.SetFlags.Remove = nil, []provider.MessageFlag{provider.FlagSeen}
	events := []string{}
	applied := provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}
	providerSession := &recordingSession{events: &events, outcome: applied,
		sequence: []recordedProviderResult{{err: provider.NewError(provider.TagUnavailable, provider.RetrySafe, time.Second, nil)}}}
	owner, err := nodesession.New(logical, providerSession)
	if err != nil {
		t.Fatal(err)
	}
	readBytes, unreadBytes := []byte("live-order-read-canonical"), []byte("live-order-unread-canonical")
	verifier := &mapVerifier{events: &events, values: map[string]VerifiedOperation{
		string(readBytes):   {LogicalMailbox: logical, AuthorityEpoch: 1, Operation: read},
		string(unreadBytes): {LogicalMailbox: logical, AuthorityEpoch: 1, Operation: unread},
	}}
	service, err := New(repository, account, verifier, []*nodesession.Owner{owner}, liveNoDraftCleanup{})
	if err != nil {
		t.Fatal(err)
	}
	principal := mutationTestPrincipal(t, account)
	if _, err := service.Apply(ctx, principal, readBytes); !errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("Apply(read) = %v, want the safe-retry unavailability", err)
	}
	// The later action is admitted and waits: the head of its mailbox is still backing off.
	if outcome, err := service.Apply(ctx, principal, unreadBytes); err == nil {
		t.Fatalf("Apply(unread) ran ahead of the retried read: %#v", outcome)
	}
	if calls := providerSession.calls(); calls != 1 {
		t.Fatalf("provider calls while the head backs off = %d, want 1", calls)
	}
	stored, err := repository.ReadDurableOperation(ctx, account, deterministicChildOperationID(account, read.ID, 0))
	if err != nil {
		t.Fatal(err)
	}
	if wait := time.Until(stored.AvailableAt); wait > 0 {
		time.Sleep(wait + 50*time.Millisecond)
	}
	if outcome, err := service.Apply(ctx, principal, readBytes); err != nil || outcome != applied {
		t.Fatalf("Apply(read) again = %#v, %v", outcome, err)
	}
	if outcome, err := service.Apply(ctx, principal, unreadBytes); err != nil || outcome != applied {
		t.Fatalf("Apply(unread) after the read = %#v, %v", outcome, err)
	}
	var order []string
	for _, operation := range providerSession.seen {
		if len(operation.SetFlags.Add) > 0 {
			order = append(order, "read")
		} else {
			order = append(order, "unread")
		}
	}
	if got := strings.Join(order, ","); got != "read,read,unread" {
		t.Fatalf("provider saw %s, want read,read,unread: the message must end unread", got)
	}
}

package mutation

import (
	"context"
	"errors"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/tenantkeystest"
	"net/url"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	nodesession "github.com/allhappy-labs/plainpost/services/internal/node/session"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// These live owners exercise only ordinary message children. A cleanup call
// here would prove an invariant breach, not make a hidden no-op production
// dependency available to the test.
type liveNoDraftCleanup struct{}

func (liveNoDraftCleanup) EnsureDraftCleanup(context.Context, identity.AccountID, mail.DraftID, DraftCleanupExpectation) error {
	return errors.New("unexpected generic draft cleanup for non-draft mutation")
}

// RetrySafe is only proven when Service.Apply drives the real PostgreSQL
// journal through a second Task 4 provider call. Direct repository transition
// tests cannot establish that the service records a fresh provider-start
// boundary before reissuing the verified operation.
func TestLiveMutationServiceRetrySafeReissuesIdenticalVerifiedOperation(t *testing.T) {
	repository, account, logical := liveMutationRepository(t)
	ctx := context.Background()
	operation := mutationSetSeenOperation(logical, "live-service-retry-safe")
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
	canonical := []byte("live-service-retry-safe-canonical")
	if _, err := service.Apply(ctx, mutationTestPrincipal(t, account), canonical); !errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("first Apply() = %v, want RetrySafe unavailability", err)
	}
	child := operation
	child.ID = deterministicChildOperationID(account, operation.ID, 0)
	entry, err := durableJournalEntry(canonical, VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 1, Operation: child}, mutationTestPrincipal(t, account))
	if err != nil {
		t.Fatal(err)
	}
	stored, err := repository.RecordDurableOperation(ctx, account, entry)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != mail.OperationPending || stored.Attempt != 1 || stored.ProviderStartedAt != nil || !stored.AvailableAt.After(time.Now().UTC().Add(-2*time.Second)) {
		t.Fatalf("RetrySafe durable state = %#v, want pending attempt 1 at a future retry deadline", stored)
	}
	if wait := time.Until(stored.AvailableAt); wait > 0 {
		time.Sleep(wait + 50*time.Millisecond)
	}
	got, err := service.Apply(ctx, mutationTestPrincipal(t, account), canonical)
	want := provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}
	if err != nil || got != want {
		t.Fatalf("second Apply() = %#v, %v; want %#v, nil", got, err, want)
	}
	if providerSession.calls() != 2 {
		t.Fatalf("Task 4 provider calls = %d, want exactly 2", providerSession.calls())
	}
	if seen := providerSession.operations(); len(seen) != 2 || !reflect.DeepEqual(seen[0], child) || !reflect.DeepEqual(seen[1], child) {
		t.Fatalf("provider operations = %#v, want the identical deterministic child twice", seen)
	}
	stored, err = repository.RecordDurableOperation(ctx, account, entry)
	if err != nil || stored.State != mail.OperationApplied || stored.Attempt != 2 || stored.ProviderStartedAt == nil {
		t.Fatalf("terminal second durable attempt = %#v, %v; want applied attempt 2", stored, err)
	}
}

// TestLiveMutationServiceParentReceiptSurvivesReplay proves the new signed
// parent receipt is durable rather than an in-memory batch cache. It exercises
// the real PostgreSQL owner and rejects altered canonical bytes with the same
// signed idempotency key before another provider side effect.
func TestLiveMutationServiceParentReceiptSurvivesReplay(t *testing.T) {
	repository, account, logical := liveMutationRepository(t)
	ctx := context.Background()
	children := []provider.Operation{mutationSetSeenOperation(logical, "wire-controlled-child")}
	events := []string{}
	providerSession := &recordingSession{events: &events, outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}}
	owner, err := nodesession.New(logical, providerSession)
	if err != nil {
		t.Fatal(err)
	}
	verified := VerifiedOperation{LogicalMailbox: logical, AuthorityEpoch: 1, IdempotencyKey: "live-parent-receipt-001", Operations: children}
	service, err := New(repository, account, &recordingVerifier{events: &events, verified: verified}, []*nodesession.Owner{owner}, liveNoDraftCleanup{})
	if err != nil {
		t.Fatal(err)
	}
	canonical := []byte("live-parent-receipt-canonical")
	principal := mutationTestPrincipal(t, account)
	first, err := service.Apply(ctx, principal, canonical)
	if err != nil {
		t.Fatal(err)
	}
	second, err := service.Apply(ctx, principal, canonical)
	if err != nil || second != first || providerSession.calls() != 1 {
		t.Fatalf("terminal parent replay = %#v, %v; provider calls=%d", second, err, providerSession.calls())
	}
	if _, err := service.Apply(ctx, principal, []byte("live-parent-receipt-altered")); !errors.Is(err, ErrConflict) || providerSession.calls() != 1 {
		t.Fatalf("altered parent replay = %v; provider calls=%d; want conflict/no repeat", err, providerSession.calls())
	}
	digest := mail.Digest(canonical)
	storedParent, err := repository.RecordOperation(ctx, account, mail.Operation{ID: verified.IdempotencyKey, Digest: digest, SignerDeviceID: principal.ClientID, SignerTrustEpoch: principal.TrustEpoch})
	if err != nil || storedParent.SignerDeviceID != principal.ClientID || storedParent.SignerTrustEpoch != principal.TrustEpoch {
		t.Fatalf("signed parent receipt = %#v, %v; want exact persisted signer coordinates", storedParent, err)
	}
	childID := deterministicChildOperationID(account, verified.IdempotencyKey, 0)
	storedChild, err := repository.ReadDurableOperation(ctx, account, childID)
	if err != nil || storedChild.Digest != digest || storedChild.SignerDeviceID != principal.ClientID || storedChild.SignerTrustEpoch != principal.TrustEpoch {
		t.Fatalf("signed child receipt = %#v, %v; want parent digest and exact signer coordinates", storedChild, err)
	}
}

func liveMutationRepository(t *testing.T) (*postgres.Repository, identity.AccountID, identity.LogicalMailboxID) {
	t.Helper()
	repository, _, account, logical := liveMutationDatabase(t)
	return repository, account, logical
}

// liveMutationDatabase also returns a pool bound to the test schema, for the
// few tests that must move database-assigned timestamps (available_at is
// stamped by PostgreSQL, so a fake process clock cannot age it).
func liveMutationDatabase(t *testing.T) (*postgres.Repository, *pgxpool.Pool, identity.AccountID, identity.LogicalMailboxID) {
	t.Helper()
	databaseURL := os.Getenv("TEST_POSTGRES_URL")
	if databaseURL == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
			t.Fatal("TEST_POSTGRES_URL is required when PLAINPOST_REQUIRE_LIVE_POSTGRES=1")
		}
		t.Skip("TEST_POSTGRES_URL is required for live PostgreSQL tests")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("node_mutation_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	parsed, err := url.Parse(databaseURL)
	if err != nil {
		_, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
		t.Fatal(err)
	}
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	repository, err := postgres.Open(ctx, parsed.String())
	if err != nil {
		_, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
		t.Fatal(err)
	}
	repository.SetContentSealer(contentseal.New(testContentKeys, repository.TenantOf))
	scoped, err := pgxpool.New(ctx, parsed.String())
	if err != nil {
		repository.Close()
		_, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		scoped.Close()
		repository.Close()
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
	})
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	account := mutationAccount(t, "30000000-0000-4000-8000-000000000027")
	logical := mutationMailbox(t, 34)
	if err := repository.EnsureAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureProviderMailbox(ctx, account, logical, "INBOX", 1); err != nil {
		t.Fatal(err)
	}
	return repository, scoped, account, logical
}

// testContentKeys is the package tests' one content key provider: every
// repository a test opens seals under it.
var testContentKeys = tenantkeystest.NewEphemeral()

package postgres

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func capLogical(t *testing.T, index int) identity.LogicalMailboxID {
	t.Helper()
	return logicalMailboxID(t, []byte(fmt.Sprintf("cap-mailbox-%020d", index)))
}

// importLiveCapMailbox reserves and commits one generic provider import.
func importLiveCapMailbox(ctx context.Context, t *testing.T, repository *Repository, index int) error {
	t.Helper()
	logical := capLogical(t, index)
	if err := repository.ReserveProviderImport(ctx, liveAccount, logical); err != nil {
		return err
	}
	_, _, err := repository.CommitProviderImport(ctx, liveGenericImportRecord(logical, fmt.Sprintf("user%d@example.test", index), byte(index+1)))
	return err
}

func TestLiveMailboxCapRefusesTheNextAccount(t *testing.T) {
	repository, _ := liveRepository(t)
	repository.SetMailboxesPerTenant(3)
	ctx := context.Background()
	for index := 0; index < 3; index++ {
		if err := importLiveCapMailbox(ctx, t, repository, index); err != nil {
			t.Fatalf("import %d: %v", index, err)
		}
	}
	// The fourth is refused at its reservation, before a credential is sealed.
	if err := repository.ReserveProviderImport(ctx, liveAccount, capLogical(t, 3)); !errors.Is(err, provider.ErrMailboxLimit) {
		t.Fatalf("reserve of the fourth err=%v, want the mailbox limit", err)
	}
	// A commit that got past an earlier reservation is refused too, in its own transaction.
	if _, _, err := repository.CommitProviderImport(ctx, liveGenericImportRecord(capLogical(t, 3), "user3@example.test", 4)); !errors.Is(err, provider.ErrMailboxLimit) {
		t.Fatalf("commit of the fourth err=%v, want the mailbox limit", err)
	}
	// A generic session saved directly is an account like any other.
	other := capLogical(t, 4)
	if err := repository.EnsureGenericProviderSession(ctx, liveAccount, other, "INBOX", 1, liveGenericSessionConfig(other, "user4@example.test")); !errors.Is(err, provider.ErrMailboxLimit) {
		t.Fatalf("generic session past the cap err=%v, want the mailbox limit", err)
	}
	accounts, err := repository.LoadMailAccounts(ctx, liveAccount)
	if err != nil || len(accounts) != 3 {
		t.Fatalf("accounts=%d err=%v, want the 3 under the cap", len(accounts), err)
	}
	// Removing one makes room again.
	if removed, err := repository.RemoveProviderImport(ctx, liveAccount, capLogical(t, 0), "user0@example.test"); err != nil || !removed {
		t.Fatalf("remove removed=%v err=%v", removed, err)
	}
	if err := importLiveCapMailbox(ctx, t, repository, 3); err != nil {
		t.Fatalf("import after a removal: %v", err)
	}
}

func TestLiveReAddingAnExistingAccountIsNotCounted(t *testing.T) {
	repository, _ := liveRepository(t)
	repository.SetMailboxesPerTenant(2)
	ctx := context.Background()
	for index := 0; index < 2; index++ {
		if err := importLiveCapMailbox(ctx, t, repository, index); err != nil {
			t.Fatalf("import %d: %v", index, err)
		}
	}
	// A new credential for an account already on the Node (Sign In Again, a move's
	// replacement) is not a new mailbox.
	state, _, err := repository.CommitProviderImport(ctx, liveGenericImportRecord(capLogical(t, 1), "user1@example.test", 9))
	if err != nil || state != "replaced" {
		t.Fatalf("replace at the cap state=%q err=%v", state, err)
	}
	if err := repository.ReserveProviderImport(ctx, liveAccount, capLogical(t, 1)); err != nil {
		t.Fatalf("reserve of an account already on the Node: %v", err)
	}
	// A lowered cap leaves the accounts above it running; only a new one is refused.
	repository.SetMailboxesPerTenant(1)
	if accounts, err := repository.LoadMailAccounts(ctx, liveAccount); err != nil || len(accounts) != 2 {
		t.Fatalf("accounts=%d err=%v after lowering the cap", len(accounts), err)
	}
	if err := importLiveCapMailbox(ctx, t, repository, 2); !errors.Is(err, provider.ErrMailboxLimit) {
		t.Fatalf("import under a lowered cap err=%v", err)
	}
}

func TestLiveMailboxCapOffUnlessSet(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	if repository.MailboxesPerTenant() != 0 {
		t.Fatalf("an unconfigured repository caps at %d", repository.MailboxesPerTenant())
	}
	for index := 0; index < 12; index++ {
		if err := importLiveCapMailbox(ctx, t, repository, index); err != nil {
			t.Fatalf("import %d without a cap: %v", index, err)
		}
	}
}

func TestLiveMailboxCapCountsOneTenant(t *testing.T) {
	serving, tenantA, tenantB := liveMultiModeServing(t)
	serving.SetMailboxesPerTenant(2)
	ctxA, ctxB := tenant.WithID(context.Background(), tenantA), tenant.WithID(context.Background(), tenantB)
	for _, ctx := range []context.Context{ctxA, ctxB} {
		if err := serving.EnsureAccount(ctx, liveAccount); err != nil {
			t.Fatal(err)
		}
	}
	for index := 0; index < 2; index++ {
		if err := importLiveCapMailbox(ctxA, t, serving, index); err != nil {
			t.Fatalf("tenant A import %d: %v", index, err)
		}
	}
	if err := importLiveCapMailbox(ctxA, t, serving, 2); !errors.Is(err, provider.ErrMailboxLimit) {
		t.Fatalf("tenant A's third err=%v, want the mailbox limit", err)
	}
	for index := 0; index < 2; index++ {
		if err := importLiveCapMailbox(ctxB, t, serving, index); err != nil {
			t.Fatalf("tenant B import %d (A's accounts must not count): %v", index, err)
		}
	}
}

// Two tenants on one cell with different limits of their own (crypto and
// operations hygiene design §2.7): each tenant's limit lowers the cell's cap
// for it alone, a change applies at the next add with no restart, and a cell
// cap below a tenant's own limit still holds.
func TestLiveTenantLimitsLowerTheMailboxCapPerTenant(t *testing.T) {
	serving, tenantA, tenantB := liveMultiModeServing(t)
	serving.SetMailboxesPerTenant(3)
	ctx := context.Background()
	ctxA, ctxB := tenant.WithID(ctx, tenantA), tenant.WithID(ctx, tenantB)
	for _, tenantCtx := range []context.Context{ctxA, ctxB} {
		if err := serving.EnsureAccount(tenantCtx, liveAccount); err != nil {
			t.Fatal(err)
		}
	}
	if limits, err := serving.TenantLimits(ctx, tenantA); err != nil || limits != (tenant.Limits{}) {
		t.Fatalf("limits before any document = %+v, %v; want none", limits, err)
	}
	own := tenant.Limits{Mailboxes: 1, ScheduledSendsPerDay: 20, RecipientsPerMessage: 5, DailyDownloadMB: 200}
	if err := serving.SetTenantLimits(ctx, tenantA, own); err != nil {
		t.Fatalf("set tenant A's limits: %v", err)
	}
	if limits, err := serving.TenantLimits(ctx, tenantA); err != nil || limits != own {
		t.Fatalf("tenant A's limits = %+v, %v; want %+v", limits, err, own)
	}
	if limits, err := serving.TenantLimits(ctx, tenantB); err != nil || limits != (tenant.Limits{}) {
		t.Fatalf("tenant B's limits = %+v, %v; want none", limits, err)
	}
	if a, b := serving.MailboxLimit(ctxA), serving.MailboxLimit(ctxB); a != 1 || b != 3 {
		t.Fatalf("mailbox limits A=%d B=%d, want 1 and the cell's 3", a, b)
	}
	if err := importLiveCapMailbox(ctxA, t, serving, 0); err != nil {
		t.Fatalf("tenant A's first: %v", err)
	}
	if err := importLiveCapMailbox(ctxA, t, serving, 1); !errors.Is(err, provider.ErrMailboxLimit) {
		t.Fatalf("tenant A's second err=%v, want its own limit of 1", err)
	}
	for index := 0; index < 3; index++ {
		if err := importLiveCapMailbox(ctxB, t, serving, index); err != nil {
			t.Fatalf("tenant B import %d under the cell's cap: %v", index, err)
		}
	}
	if err := importLiveCapMailbox(ctxB, t, serving, 3); !errors.Is(err, provider.ErrMailboxLimit) {
		t.Fatalf("tenant B's fourth err=%v, want the cell's cap", err)
	}
	// Raised for A: the next add sees it, with nothing restarted.
	if err := serving.SetTenantLimits(ctx, tenantA, tenant.Limits{Mailboxes: 2}); err != nil {
		t.Fatal(err)
	}
	if err := importLiveCapMailbox(ctxA, t, serving, 1); err != nil {
		t.Fatalf("tenant A's second after a raise: %v", err)
	}
	// A tenant's own limit never lifts the cell's cap.
	if err := serving.SetTenantLimits(ctx, tenantA, tenant.Limits{Mailboxes: 50}); err != nil {
		t.Fatal(err)
	}
	if err := importLiveCapMailbox(ctxA, t, serving, 2); err != nil {
		t.Fatalf("tenant A's third: %v", err)
	}
	if err := importLiveCapMailbox(ctxA, t, serving, 3); !errors.Is(err, provider.ErrMailboxLimit) {
		t.Fatalf("tenant A's fourth err=%v, want the cell's 3 over its own 50", err)
	}
	// Cleared: the cell's values again.
	if err := serving.SetTenantLimits(ctx, tenantA, tenant.Limits{}); err != nil {
		t.Fatal(err)
	}
	if limits, err := serving.TenantLimits(ctx, tenantA); err != nil || limits != (tenant.Limits{}) {
		t.Fatalf("cleared limits = %+v, %v", limits, err)
	}
	unknown, err := tenant.ParseID("00000000-0000-4000-8000-00000000abcd")
	if err != nil {
		t.Fatal(err)
	}
	if err := serving.SetTenantLimits(ctx, unknown, tenant.Limits{Mailboxes: 1}); !errors.Is(err, ErrTenantNotFound) {
		t.Fatalf("unknown tenant err=%v", err)
	}
	if err := serving.SetTenantLimits(ctx, tenantA, tenant.Limits{Mailboxes: tenant.MaxLimitMailboxes + 1}); err == nil {
		t.Fatal("limits out of bounds were stored")
	}
	if err := serving.SetTenantLifecycle(ctx, tenantB, tenant.Erasing); err != nil {
		t.Fatal(err)
	}
	if err := serving.SetTenantLimits(ctx, tenantB, tenant.Limits{Mailboxes: 1}); !errors.Is(err, ErrTenantErasing) {
		t.Fatalf("erasing tenant err=%v", err)
	}
}

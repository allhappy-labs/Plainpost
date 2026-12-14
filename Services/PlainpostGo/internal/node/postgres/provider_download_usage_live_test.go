package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The ledger sums a mail account's IMAP download by hour: the rolling window
// reads only its hours, old hours are pruned as new ones are written, an
// account without downloads reads zero, and a removed account is no error.
func TestLiveProviderDownloadLedger(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 10, 18, 12, 30, 0, 0, time.UTC)
	if used, err := repository.ProviderDownloadSince(ctx, liveAccount, logical, now.Add(-24*time.Hour)); err != nil || used != 0 {
		t.Fatalf("download of an account with none = %d, %v; want 0", used, err)
	}
	for _, entry := range []struct {
		at    time.Time
		bytes uint64
	}{{now.Add(-72 * time.Hour), 1 << 30}, {now.Add(-30 * time.Hour), 100}, {now.Add(-2 * time.Hour), 7}, {now, 5}, {now.Add(10 * time.Minute), 3}} {
		if err := repository.RecordProviderDownload(ctx, liveAccount, logical, entry.at, entry.bytes); err != nil {
			t.Fatalf("RecordProviderDownload() = %v", err)
		}
	}
	if used, err := repository.ProviderDownloadSince(ctx, liveAccount, logical, now.Add(-24*time.Hour)); err != nil || used != 15 {
		t.Fatalf("last 24 hours = %d, %v; want 15", used, err)
	}
	var hours int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_provider_download_usage WHERE account_id=$1", liveAccount.String()).Scan(&hours); err != nil || hours != 3 {
		t.Fatalf("kept hours = %d, %v; want the 72-hour-old one pruned", hours, err)
	}
	rows, err := repository.ProviderDownloadUsage(ctx, now.Add(-100*time.Hour))
	if err != nil || len(rows) != 1 || rows[0].MailAccount != logical || rows[0].Bytes != 115 {
		t.Fatalf("ProviderDownloadUsage() = %#v, %v", rows, err)
	}
	gone, _ := identity.NewLogicalMailboxID([]byte("download-ledger-removed-account!"))
	if err := repository.RecordProviderDownload(ctx, liveAccount, gone, now, 9); err != nil {
		t.Fatalf("RecordProviderDownload(removed account) = %v, want no error", err)
	}
}

// The tenant sum reads every mail account visible in the tenant and nothing of
// another tenant.
func TestLiveTenantDownloadSinceIsPerTenant(t *testing.T) {
	fixture := newTenantIsolationLive(t)
	now := time.Date(2026, 10, 18, 12, 30, 0, 0, time.UTC)
	for _, entry := range []struct {
		tenant isolationTenant
		bytes  uint64
	}{{fixture.a, 5 << 20}, {fixture.b, 7 << 20}} {
		if err := fixture.runtime.RecordProviderDownload(entry.tenant.ctx, entry.tenant.account, entry.tenant.mailbox, now, entry.bytes); err != nil {
			t.Fatal(err)
		}
	}
	since := now.Add(-24 * time.Hour)
	for _, want := range []struct {
		tenant isolationTenant
		bytes  uint64
	}{{fixture.a, 5 << 20}, {fixture.b, 7 << 20}} {
		if got, err := fixture.runtime.TenantDownloadSince(want.tenant.ctx, since); err != nil || got != want.bytes {
			t.Fatalf("TenantDownloadSince = %d, %v; want %d", got, err, want.bytes)
		}
	}
	if got, err := fixture.runtime.TenantDownloadSince(fixture.a.ctx, now.Add(time.Hour)); err != nil || got != 0 {
		t.Fatalf("TenantDownloadSince(after) = %d, %v; want 0", got, err)
	}
}

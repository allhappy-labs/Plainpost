package sync

import (
	"context"
	"log/slog"
	stdsync "sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Gmail allows an account about 2,500 MB of IMAP downloads a day; past it,
// Gmail refuses IMAP to every client of the account (the user's phone and
// desktop mail too) until the day is over. A first sync of a big mailbox can
// download that much, so it pauses once the account's rolling 24-hour
// download reaches a budget well below the limit, and resumes as the oldest
// hours leave the window. Steady-state syncs and new mail never pause: they
// cost what changed.
const (
	// GmailDailyDownloadBudget is the default budget of a Gmail account.
	GmailDailyDownloadBudget uint64 = 1500 << 20
	downloadWindow                  = 24 * time.Hour
	// downloadBudgetRecheck is how often a paused first sync looks again.
	downloadBudgetRecheck = 15 * time.Minute
	// downloadRecordTimeout bounds one write of the download ledger.
	downloadRecordTimeout = 5 * time.Second
	// A caught-up mailbox's poll downloads a few hundred bytes (its SELECT),
	// and booking each one was a ledger write per poll. Amounts that small
	// wait until a mail account's unbooked bytes reach downloadBookBytes or
	// downloadBookInterval has passed; a first-sync page books at once. What
	// a restart loses is at most downloadBookBytes per account, against a
	// budget of gigabytes.
	downloadBookBytes    = 256 << 10
	downloadBookInterval = 10 * time.Minute
)

// downloadLedger keeps each mail account's hourly IMAP download counts. The
// PostgreSQL store keeps them durably, so a restart neither forgets what a
// first sync already downloaded today nor hides it from operations status.
type downloadLedger interface {
	RecordProviderDownload(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, at time.Time, bytes uint64) error
	ProviderDownloadSince(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, since time.Time) (uint64, error)
	// TenantDownloadSince sums every mail account of the runtime's tenant.
	TenantDownloadSince(ctx context.Context, since time.Time) (uint64, error)
}

func (store postgresStore) RecordProviderDownload(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, at time.Time, bytes uint64) error {
	return store.repository.RecordProviderDownload(ctx, account, logical, at, bytes)
}

func (store postgresStore) ProviderDownloadSince(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, since time.Time) (uint64, error) {
	return store.repository.ProviderDownloadSince(ctx, account, logical, since)
}

func (store postgresStore) TenantDownloadSince(ctx context.Context, since time.Time) (uint64, error) {
	return store.repository.TenantDownloadSince(ctx, since)
}

// memoryDownloadLedger stands in for a store without a durable ledger.
type memoryDownloadLedger struct {
	mu    stdsync.Mutex
	hours map[downloadAccountKey]map[time.Time]uint64
}

type downloadAccountKey struct {
	account identity.AccountID
	logical identity.LogicalMailboxID
}

func (ledger *memoryDownloadLedger) RecordProviderDownload(_ context.Context, account identity.AccountID, logical identity.LogicalMailboxID, at time.Time, bytes uint64) error {
	ledger.mu.Lock()
	defer ledger.mu.Unlock()
	if ledger.hours == nil {
		ledger.hours = map[downloadAccountKey]map[time.Time]uint64{}
	}
	key := downloadAccountKey{account, logical}
	if ledger.hours[key] == nil {
		ledger.hours[key] = map[time.Time]uint64{}
	}
	ledger.hours[key][at.UTC().Truncate(time.Hour)] += bytes
	return nil
}

func (ledger *memoryDownloadLedger) ProviderDownloadSince(_ context.Context, account identity.AccountID, logical identity.LogicalMailboxID, since time.Time) (uint64, error) {
	ledger.mu.Lock()
	defer ledger.mu.Unlock()
	floor := since.UTC().Truncate(time.Hour)
	total := uint64(0)
	for hour, bytes := range ledger.hours[downloadAccountKey{account, logical}] {
		if !hour.Before(floor) {
			total += bytes
		}
	}
	return total, nil
}

func (ledger *memoryDownloadLedger) TenantDownloadSince(_ context.Context, since time.Time) (uint64, error) {
	ledger.mu.Lock()
	defer ledger.mu.Unlock()
	floor := since.UTC().Truncate(time.Hour)
	total := uint64(0)
	for _, hours := range ledger.hours {
		for hour, bytes := range hours {
			if !hour.Before(floor) {
				total += bytes
			}
		}
	}
	return total, nil
}

// downloadMeter turns each session owner's running byte count into ledger
// entries, and remembers which accounts' first syncs are paused.
type downloadMeter struct {
	mu     stdsync.Mutex
	seen   map[*SessionOwner]bookedDownload
	paused map[downloadAccountKey]bool
	memory memoryDownloadLedger
}

// bookedDownload is how much of a session owner's running count the ledger
// holds, and when it was last written.
type bookedDownload struct {
	bytes uint64
	at    time.Time
}

func (runtime *Runtime) downloadLedger() downloadLedger {
	if ledger, ok := runtime.store.(downloadLedger); ok {
		return ledger
	}
	return &runtime.downloads.memory
}

// DailyDownloadBudget is the budget of an account of kind given the
// configured one (Options.DailyDownloadBudget); zero is none.
func DailyDownloadBudget(configured uint64, kind provider.ProviderKind) uint64 {
	if configured != 0 {
		return configured
	}
	if kind == provider.ProviderGmail {
		return GmailDailyDownloadBudget
	}
	return 0
}

func (runtime *Runtime) dailyDownloadBudget(kind provider.ProviderKind) uint64 {
	return DailyDownloadBudget(runtime.options.DailyDownloadBudget, kind)
}

// recordDownload books what worker's session downloaded since it was last
// booked. A session reopened since then starts counting from zero again.
// Unless now is set (a first-sync page), a small amount waits for more (see
// downloadBookBytes).
func (runtime *Runtime) recordDownload(ctx context.Context, worker Worker, now bool) {
	total, counts := worker.Owner.DownloadedBytes()
	if !counts {
		return
	}
	at := runtime.hooks.now()
	meter := &runtime.downloads
	meter.mu.Lock()
	if meter.seen == nil {
		meter.seen = map[*SessionOwner]bookedDownload{}
	}
	previous, booked := meter.seen[worker.Owner]
	delta := total - previous.bytes
	if total < previous.bytes {
		delta = total
	}
	if delta == 0 || !now && booked && delta < downloadBookBytes && at.Sub(previous.at) < downloadBookInterval {
		meter.mu.Unlock()
		return
	}
	meter.seen[worker.Owner] = bookedDownload{bytes: total, at: at}
	meter.mu.Unlock()
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), downloadRecordTimeout)
	defer cancel()
	if err := runtime.downloadLedger().RecordProviderDownload(writeCtx, worker.Account, worker.Mailbox.Logical, at, delta); err != nil {
		slog.Warn("sync download ledger write failed", "transient", postgres.IsTransientError(err))
	}
}

// downloadedToday is the account's IMAP download in the last 24 hours.
func (runtime *Runtime) downloadedToday(ctx context.Context, worker Worker) (uint64, error) {
	return runtime.downloadLedger().ProviderDownloadSince(ctx, worker.Account, worker.Mailbox.Logical, runtime.hooks.now().Add(-downloadWindow))
}

// baselineBudgetPause reports whether worker's first sync must wait for its
// account's download budget, and until when. It logs at Info when an
// account's first syncs pause and when they resume.
func (runtime *Runtime) baselineBudgetPause(ctx context.Context, worker Worker) (time.Time, bool, error) {
	budget := runtime.dailyDownloadBudget(worker.Owner.Provider())
	tenantBudget := runtime.options.tenantDailyDownloadBudget(ctx)
	if budget == 0 && tenantBudget == 0 {
		return time.Time{}, false, nil
	}
	var used uint64
	paused := false
	if budget != 0 {
		var err error
		if used, err = runtime.downloadedToday(ctx, worker); err != nil {
			return time.Time{}, false, err
		}
		paused = used >= budget
	}
	if tenantBudget != 0 {
		tenantUsed, err := runtime.downloadLedger().TenantDownloadSince(ctx, runtime.hooks.now().Add(-downloadWindow))
		if err != nil {
			return time.Time{}, false, err
		}
		if tenantUsed >= tenantBudget && !paused {
			paused, used, budget = true, tenantUsed, tenantBudget
		} else if budget == 0 {
			used, budget = tenantUsed, tenantBudget
		}
	}
	key := downloadAccountKey{worker.Account, worker.Mailbox.Logical}
	meter := &runtime.downloads
	meter.mu.Lock()
	if meter.paused == nil {
		meter.paused = map[downloadAccountKey]bool{}
	}
	changed := meter.paused[key] != paused
	meter.paused[key] = paused
	meter.mu.Unlock()
	if changed {
		message := "sync mail account first sync resumes under its daily download budget"
		if paused {
			message = "sync mail account first sync paused at its daily download budget"
		}
		slog.Info(message,
			"mail_account", identity.EncodeLogicalMailboxID(worker.Mailbox.Logical),
			"downloaded_24h_mb", used>>20,
			"budget_mb", budget>>20,
			"recheck_in", downloadBudgetRecheck.String())
		runtime.signalBaselineChanged()
	}
	if !paused {
		return time.Time{}, false, nil
	}
	return runtime.hooks.now().UTC().Add(downloadBudgetRecheck), true, nil
}

// baselinePaused reports whether a sibling's first sync waits for its
// account's download budget: it must not hold the account's caught-up
// folders off IDLE for the hours the pause can last.
func (runtime *Runtime) baselinePaused(worker Worker) bool {
	meter := &runtime.downloads
	meter.mu.Lock()
	defer meter.mu.Unlock()
	return meter.paused[downloadAccountKey{worker.Account, worker.Mailbox.Logical}]
}

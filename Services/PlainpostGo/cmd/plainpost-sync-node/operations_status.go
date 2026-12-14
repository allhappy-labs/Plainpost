package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/backup"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	nodesync "github.com/allhappy-labs/plainpost/services/internal/node/sync"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// operations status and operations unblock-mailbox read and write only the
// mailbox checkpoint table. They run beside a live daemon, so unlike backup
// they take no maintenance lease (the daemon holds it for its lifetime) and
// start no Runtime. Unblocking is one short UPDATE; the worker parked on the
// mailbox notices its checkpoint changed, so no restart is needed.

const (
	operationsStatusUsage  = "usage: operations status"
	operationsUnblockUsage = "usage: operations unblock-mailbox (--mailbox HANDLE | --account MAIL_ACCOUNT_ID)"
)

// operationsUnblockTarget is exactly one of a mailbox handle from
// operations status or a mail account (logical mailbox) ID.
type operationsUnblockTarget struct {
	mailbox string
	account string
}

func parseOperationsUnblockTarget(args []string) (operationsUnblockTarget, error) {
	if len(args) != 2 || args[1] == "" {
		return operationsUnblockTarget{}, errors.New(operationsUnblockUsage)
	}
	switch args[0] {
	case "--mailbox":
		return operationsUnblockTarget{mailbox: args[1]}, nil
	case "--account":
		return operationsUnblockTarget{account: args[1]}, nil
	default:
		return operationsUnblockTarget{}, errors.New(operationsUnblockUsage)
	}
}

func runLocalMailboxStatus(ctx context.Context, stdout io.Writer) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	return runLocalMailboxStatusWithConfig(ctx, cfg, stdout)
}

func runLocalUnblockMailbox(ctx context.Context, target operationsUnblockTarget, stdout io.Writer) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	return runLocalUnblockMailboxWithConfig(ctx, cfg, target, stdout)
}

func runLocalMailboxStatusWithConfig(ctx context.Context, cfg config.Config, stdout io.Writer) (err error) {
	repository, closeRepository, err := openOperationsRepository(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() { err = joinOperationTeardownErrors(err, closeRepository) }()
	if err := checkOperationsSchema(ctx, repository); err != nil {
		return err
	}
	rows, err := repository.MailboxSyncStatus(ctx)
	if err != nil {
		return errors.New("mailbox sync status is unavailable")
	}
	downloads, err := repository.ProviderDownloadUsage(ctx, time.Now().Add(-24*time.Hour))
	if err != nil {
		return errors.New("mailbox sync status is unavailable")
	}
	if err := writeOperationsMailboxStatus(stdout, rows); err != nil {
		return err
	}
	if err := writeOperationsDownloadStatus(stdout, downloads, cfg.IMAPDailyDownloadBudget); err != nil {
		return err
	}
	version, ok := operationsContentKeyVersion(cfg)
	if !ok {
		return nil
	}
	pending, err := repository.PendingContentSeal(ctx, version)
	if err != nil {
		return errors.New("content sealing status is unavailable")
	}
	return writeOperationsContentSealStatus(stdout, pending)
}

// operationsContentKeyVersion is the key version single mode seals content
// under: the master key file's. Other modes have no local answer (an
// OpenBao key version is known only once it is unwrapped).
func operationsContentKeyVersion(cfg config.Config) (uint64, bool) {
	if cfg.Tenancy == tenant.Multi || (cfg.KeyProvider != "" && cfg.KeyProvider != config.KeyProviderFile) || cfg.MasterKeyVersion == 0 {
		return 0, false
	}
	return cfg.MasterKeyVersion, true
}

// writeOperationsContentSealStatus prints whether every content row is
// sealed under the current key version, or how many are not yet.
func writeOperationsContentSealStatus(stdout io.Writer, pending int64) error {
	if pending == 0 {
		_, err := io.WriteString(stdout, "content sealing: complete\n")
		return err
	}
	_, err := fmt.Fprintf(stdout, "content sealing: %d rows pending\n", pending)
	return err
}

// writeOperationsDownloadStatus prints one line per mail account: its IMAP
// download over the last 24 hours and the daily budget at which its first
// syncs pause (Gmail refuses IMAP to every client of an account past about
// 2,500 MB a day). It prints opaque IDs and numbers only.
func writeOperationsDownloadStatus(stdout io.Writer, rows []nodepostgres.ProviderDownloadRow, configuredBudget uint64) error {
	var output strings.Builder
	for _, row := range rows {
		budget := nodesync.DailyDownloadBudget(configuredBudget, provider.ProviderKind(row.Provider))
		budgetText, paused := "none", false
		if budget != 0 {
			budgetText = strconv.FormatUint(budget>>20, 10)
			paused = row.Bytes >= budget
		}
		fmt.Fprintf(&output, "mail_account=%s provider=%s imap_download_24h_mb=%d daily_budget_mb=%s first_sync_paused=%t\n",
			identity.EncodeLogicalMailboxID(row.MailAccount), operationsStatusWord(row.Provider), row.Bytes>>20, budgetText, paused)
	}
	_, err := io.WriteString(stdout, output.String())
	return err
}

func runLocalUnblockMailboxWithConfig(ctx context.Context, cfg config.Config, target operationsUnblockTarget, stdout io.Writer) (err error) {
	var logical identity.LogicalMailboxID
	if target.account != "" {
		if logical, err = identity.ParseLogicalMailboxID(target.account); err != nil {
			return errors.New("mail account ID is not valid; copy it from operations status")
		}
	} else if target.mailbox == "" {
		return errors.New(operationsUnblockUsage)
	}
	repository, closeRepository, err := openOperationsRepository(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() { err = joinOperationTeardownErrors(err, closeRepository) }()
	if err := checkOperationsSchema(ctx, repository); err != nil {
		return err
	}
	var changed int64
	if target.account != "" {
		changed, err = repository.UnblockMailAccount(ctx, logical)
	} else {
		changed, err = repository.UnblockMailbox(ctx, target.mailbox)
	}
	if errors.Is(err, mail.ErrNotFound) {
		return errors.New("mailbox not found; copy its handle or mail account from operations status")
	}
	if err != nil {
		return errors.New("mailbox unblock is unavailable")
	}
	_, err = fmt.Fprintf(stdout, "changed=%d\n", changed)
	return err
}

// writeOperationsMailboxStatus prints one summary line and one line per
// provider mailbox. It prints opaque IDs, roles, counts and closed error
// tags only: never an address or folder name.
func writeOperationsMailboxStatus(stdout io.Writer, rows []nodepostgres.MailboxSyncStatusRow) error {
	var incomplete, blocked, retrying int
	for _, row := range rows {
		if !row.BaselineComplete {
			incomplete++
		}
		if row.BlockedErrorTag != "" {
			blocked++
		} else if row.FailureCount > 0 {
			retrying++
		}
	}
	var output strings.Builder
	fmt.Fprintf(&output, "mailboxes=%d baseline_incomplete=%d blocked=%d retrying=%d\n", len(rows), incomplete, blocked, retrying)
	ordered := append([]nodepostgres.MailboxSyncStatusRow(nil), rows...)
	sort.SliceStable(ordered, func(i, j int) bool {
		return identity.EncodeLogicalMailboxID(ordered[i].MailAccount) < identity.EncodeLogicalMailboxID(ordered[j].MailAccount)
	})
	for _, row := range ordered {
		baseline := "incomplete"
		if row.BaselineComplete {
			baseline = "complete"
		}
		fmt.Fprintf(&output, "mail_account=%s mailbox=%s role=%s baseline=%s failure_count=%d last_error=%s blocked=%s next_attempt=%s last_success=%s\n",
			identity.EncodeLogicalMailboxID(row.MailAccount), row.Handle, operationsStatusWord(row.Role), baseline, row.FailureCount,
			operationsStatusWord(row.LastErrorTag), operationsStatusWord(row.BlockedErrorTag), operationsStatusTime(row.NextAttemptAt), operationsStatusTime(row.LastSuccessAt))
	}
	_, err := io.WriteString(stdout, output.String())
	return err
}

func operationsStatusWord(value string) string {
	if value == "" {
		return "-"
	}
	return value
}

func operationsStatusTime(value *time.Time) string {
	if value == nil {
		return "-"
	}
	return value.UTC().Format(time.RFC3339)
}

// checkOperationsSchema refuses, by reading the migration ledger only, a
// schema this binary cannot serve: one it has not migrated yet is reported as
// nodepostgres.ErrSchemaBehind, before any query runs against it.
func checkOperationsSchema(ctx context.Context, repository *nodepostgres.Repository) error {
	err := repository.Ready(ctx)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, nodepostgres.ErrSchemaBehind):
		return nodepostgres.ErrSchemaBehind
	default:
		return errors.New("node database schema is unavailable")
	}
}

// openOperationsRepository opens the database the daemon uses: the restored
// database when a production restore reference selects one, else the
// configured one. It runs no migration; a schema older than this binary
// makes the query fail instead.
func openOperationsRepository(ctx context.Context, cfg config.Config) (*nodepostgres.Repository, func() error, error) {
	reference, err := operationsActiveDatabaseReference(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}
	var rawURL string
	if reference != "" && reference != "active" {
		if rawURL, err = restoredDatabaseURL(cfg, reference); err != nil {
			return nil, nil, err
		}
	} else {
		value, readErr := os.ReadFile(cfg.DatabaseURLFile)
		if readErr != nil || cfg.DatabaseURLFile == "" {
			return nil, nil, errors.New("node database configuration is unavailable")
		}
		rawURL = strings.TrimSpace(string(value))
		wipeBytes(value)
	}
	var repository *nodepostgres.Repository
	switch {
	case cfg.Production && reference != "" && reference != "active":
		repository, err = nodepostgres.OpenProductionRestored(ctx, rawURL)
	case cfg.Production:
		repository, err = nodepostgres.OpenProduction(ctx, rawURL)
	default:
		repository, err = nodepostgres.Open(ctx, rawURL)
	}
	if err != nil {
		return nil, nil, errors.New("node database is unavailable")
	}
	return repository, func() error { repository.Close(); return nil }, nil
}

// operationsActiveDatabaseReference reads the production restore reference
// without creating it; "" means none exists yet (the configured database).
func operationsActiveDatabaseReference(ctx context.Context, cfg config.Config) (string, error) {
	if !cfg.Production || cfg.DataDir == "" {
		return "", nil
	}
	parent := filepath.Join(cfg.DataDir, "restore-references")
	databasePath := filepath.Join(parent, "database")
	if _, err := os.Lstat(databasePath); errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	references, err := backup.NewFileReferenceStore(databasePath, filepath.Join(parent, "attachments"))
	if err != nil {
		return "", errors.New("production restore references are unavailable")
	}
	defer func() { _ = references.Close() }()
	active, err := references.Current(ctx)
	if err != nil {
		return "", errors.New("production restore references are unavailable")
	}
	return active.Database, nil
}

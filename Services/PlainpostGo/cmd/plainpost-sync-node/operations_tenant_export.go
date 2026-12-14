package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantexport"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
)

const (
	operationsTenantExportUsage = "usage: operations tenant-export --tenant ID --out FILE"
	operationsTenantImportUsage = "usage: operations tenant-import --in FILE"
	operationsTenantRemoveUsage = "usage: operations tenant-remove-moved --tenant ID --origin ORIGIN (--import-receipt RECEIPT | --restore-archive FILE)"
	// operationsRemoveMovedHolderWait bounds tenant-remove-moved's wait for
	// the tenant's runtime lease to lapse: a lease round stops renewing an
	// erasing tenant, so the lease (defaultTenantLeaseTTL) lapses within
	// one TTL and a round.
	operationsRemoveMovedHolderWait = 2 * time.Minute
)

// parseOperationsTenantExport reads `--tenant ID --out FILE`, exactly.
func parseOperationsTenantExport(args []string) (tenant.ID, string, error) {
	if len(args) != 4 || args[0] != "--tenant" || args[2] != "--out" || args[3] == "" {
		return tenant.ID{}, "", errors.New(operationsTenantExportUsage)
	}
	id, err := tenant.ParseID(args[1])
	if err != nil || id.IsZero() || id.String() != args[1] {
		return tenant.ID{}, "", errors.New(operationsTenantExportUsage)
	}
	return id, args[3], nil
}

// tenantRemoveConfirmation is tenant-remove-moved's third input, one of two.
type tenantRemoveConfirmation struct {
	importReceipt  string
	restoreArchive string
}

// parseOperationsTenantRemoveMoved reads `--tenant ID --origin ORIGIN` then
// `--import-receipt RECEIPT` or `--restore-archive FILE`, exactly. The origin is
// a second identifier the operator copies from the move; the removal refuses
// unless it equals the tenant's recorded origin. The receipt is what the
// destination's import printed; the archive is for a restore in place.
func parseOperationsTenantRemoveMoved(args []string) (tenant.ID, string, tenantRemoveConfirmation, error) {
	usage := errors.New(operationsTenantRemoveUsage)
	if len(args) != 6 || args[0] != "--tenant" || args[2] != "--origin" || args[3] == "" || args[5] == "" {
		return tenant.ID{}, "", tenantRemoveConfirmation{}, usage
	}
	id, err := tenant.ParseID(args[1])
	if err != nil || id.IsZero() || id.String() != args[1] {
		return tenant.ID{}, "", tenantRemoveConfirmation{}, usage
	}
	switch args[4] {
	case "--import-receipt":
		return id, args[3], tenantRemoveConfirmation{importReceipt: args[5]}, nil
	case "--restore-archive":
		return id, args[3], tenantRemoveConfirmation{restoreArchive: args[5]}, nil
	default:
		return tenant.ID{}, "", tenantRemoveConfirmation{}, usage
	}
}

// parseOperationsTenantImport reads `--in FILE`, exactly.
func parseOperationsTenantImport(args []string) (string, error) {
	if len(args) != 2 || args[0] != "--in" || args[1] == "" {
		return "", errors.New(operationsTenantImportUsage)
	}
	return args[1], nil
}

// openOperationsTenantArchive opens the multi-mode cell's tenant archive
// side as the migrator of PLAINPOST_NODE_MIGRATION_DATABASE_URL_FILE (the
// §12.4 restore path): tenant-export and tenant-import are that file's
// second reader, after operations migrate (pre-flight F17). The migrator
// bypasses RLS, so the export's tenant filter and the import's tenant_id
// check are explicit. Attachment objects go through the configured backend
// in the tenant's own namespace.
func openOperationsTenantArchive(ctx context.Context, cfg config.Config) (*tenantexport.Exporter, func(), error) {
	if cfg.Tenancy != tenant.Multi {
		return nil, nil, errors.New("tenant-export, tenant-import and tenant-remove-moved require PLAINPOST_NODE_TENANCY=multi")
	}
	if cfg.MigrationDatabaseURLFile == "" {
		return nil, nil, errors.New("PLAINPOST_NODE_MIGRATION_DATABASE_URL_FILE is required when PLAINPOST_NODE_TENANCY=multi")
	}
	migrationURL, err := readOperationsDatabaseURL(cfg.MigrationDatabaseURLFile, "PLAINPOST_NODE_MIGRATION_DATABASE_URL_FILE")
	if err != nil {
		return nil, nil, err
	}
	var repository *nodepostgres.Repository
	if cfg.Production {
		repository, err = nodepostgres.OpenProductionMigration(ctx, migrationURL, tenant.Multi)
	} else {
		repository, err = nodepostgres.OpenTenancy(ctx, migrationURL, tenant.Multi)
	}
	if err != nil {
		return nil, nil, errors.New("node migration database is unavailable")
	}
	if err := repository.Ready(ctx); err != nil {
		repository.Close()
		return nil, nil, errors.New("node database is not migrated to this release")
	}
	// The archive is sealed under the tenant's Transit key: the provider
	// is OpenBao (multi mode refuses the file provider) and only its Transit
	// client is used, never a cached data key.
	keys, err := newKeyProvider(ctx, cfg, repository)
	if err != nil {
		repository.Close()
		return nil, nil, err
	}
	exporter := &tenantexport.Exporter{
		Repository: repository,
		Keys:       archiveKeysOf(keys),
		Blobs: func(ctx context.Context, id tenant.ID) (attachment.BlobStore, error) {
			backend, err := openNodeAttachmentBackend(ctx, cfg, attachment.TenantNamespace(id))
			if err != nil {
				return nil, err
			}
			return closingBlobStore{BlobStore: backend.store, closer: backend.close}, nil
		},
		MaxImportBytes: cfg.TenantImportMaxBytes,
	}
	return exporter, repository.Close, nil
}

// archiveKeysOf is keys' archive key wrap, or nil (the exporter then
// answers unavailable) for a provider that has none.
func archiveKeysOf(keys tenantkeys.Provider) tenantkeys.ArchiveKeys {
	archiveKeys, _ := keys.(tenantkeys.ArchiveKeys)
	return archiveKeys
}

// runLocalTenantExport is `operations tenant-export --tenant ID --out FILE`:
// it writes the tenant's archive to a new file (never over an existing
// one), removed again if the export fails.
func runLocalTenantExport(ctx context.Context, id tenant.ID, out string, stdout io.Writer) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	exporter, closeRepository, err := openOperationsTenantArchive(ctx, cfg)
	if err != nil {
		return err
	}
	defer closeRepository()
	return exportTenantToFile(ctx, exporter, id, out, stdout)
}

func exportTenantToFile(ctx context.Context, exporter *tenantexport.Exporter, id tenant.ID, out string, stdout io.Writer) (err error) {
	file, err := os.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return errors.New("tenant export: the output file cannot be created (it must not exist)")
	}
	defer func() {
		if err != nil {
			_ = file.Close()
			_ = os.Remove(out)
		}
	}()
	if err := exporter.Export(ctx, id, file); err != nil {
		return operationsTenantArchiveFailure("tenant export", err)
	}
	if err := file.Sync(); err != nil {
		return errors.New("tenant export: the output file cannot be written")
	}
	if err := file.Close(); err != nil {
		return errors.New("tenant export: the output file cannot be written")
	}
	_, err = fmt.Fprintln(stdout, "tenant exported")
	return err
}

// runLocalTenantImport is `operations tenant-import --in FILE`.
func runLocalTenantImport(ctx context.Context, in string, stdout io.Writer) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	exporter, closeRepository, err := openOperationsTenantArchive(ctx, cfg)
	if err != nil {
		return err
	}
	defer closeRepository()
	return importTenantFromFile(ctx, exporter, in, stdout)
}

func importTenantFromFile(ctx context.Context, exporter *tenantexport.Exporter, in string, stdout io.Writer) error {
	file, err := os.Open(in)
	if err != nil {
		return errors.New("tenant import: the input file cannot be read")
	}
	defer file.Close()
	_, receipt, err := exporter.ImportWithReceipt(ctx, file)
	if err != nil {
		return operationsTenantArchiveFailure("tenant import", err)
	}
	_, err = fmt.Fprintf(stdout, "tenant imported\nimport receipt: %s\n", receipt)
	return err
}

// runLocalTenantRemoveMoved is `operations tenant-remove-moved --tenant ID
// --origin ORIGIN (--import-receipt RECEIPT | --restore-archive FILE)`: after a verified move, it removes the tenant's source copy from this
// cell as the migrator (tenantexport.Exporter.RemoveMoved): no erase
// receipt, no provider drain, no key destruction. Never erase a moved
// tenant's source copy: its Transit key, Calendar grant and mailboxes are
// the destination's.
func runLocalTenantRemoveMoved(ctx context.Context, id tenant.ID, origin string, confirmation tenantRemoveConfirmation, stdout io.Writer) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	exporter, closeRepository, err := openOperationsTenantArchive(ctx, cfg)
	if err != nil {
		return err
	}
	defer closeRepository()
	return removeMovedTenant(ctx, exporter, id, origin, confirmation, stdout)
}

func removeMovedTenant(ctx context.Context, exporter *tenantexport.Exporter, id tenant.ID, origin string, confirmation tenantRemoveConfirmation, stdout io.Writer) error {
	move := tenantexport.MoveConfirmation{ImportReceipt: confirmation.importReceipt}
	if confirmation.restoreArchive != "" {
		file, err := os.Open(confirmation.restoreArchive)
		if err != nil {
			return errors.New("tenant remove-moved: the restore archive cannot be read; nothing was changed")
		}
		defer file.Close()
		move.RestoreArchive = file
	}
	removed, err := exporter.RemoveMoved(ctx, id, origin, move, operationsRemoveMovedHolderWait)
	if err != nil {
		return operationsTenantRemoveFailure(err)
	}
	if !removed {
		_, err = fmt.Fprintln(stdout, "tenant not present in this cell; nothing removed")
		return err
	}
	_, err = fmt.Fprintln(stdout, "moved tenant removed")
	return err
}

// operationsTenantRemoveFailure maps a remove-moved failure to a fixed
// message: no tenant ID, origin or database text.
func operationsTenantRemoveFailure(err error) error {
	const operation = "tenant remove-moved"
	switch {
	case errors.Is(err, nodepostgres.ErrEraseScheduled):
		return errors.New(operation + ": an erase schedule is in force on the source; cancel it first, or the moved tenant loses it")
	case errors.Is(err, nodepostgres.ErrTenantNotMoving):
		return errors.New(operation + ": the tenant is not being moved; begin the move (POST …/move/begin) before its export")
	case errors.Is(err, nodepostgres.ErrTenantStillRunning):
		return errors.New(operation + ": a runtime still holds the tenant; it lets go within one lease term, run the command again")
	case errors.Is(err, tenantexport.ErrTenantHeld):
		return errors.New(operation + ": a runtime still holds the tenant; run the command again")
	case errors.Is(err, tenantexport.ErrMoveUnconfirmed):
		return errors.New(operation + ": the confirmation does not match this cell's copy (another archive, or the tenant changed after its export); nothing was changed")
	case errors.Is(err, tenantexport.ErrOriginMismatch):
		return errors.New(operation + ": --origin does not match the tenant's recorded origin; nothing was changed")
	case errors.Is(err, nodepostgres.ErrTenantErased):
		return errors.New(operation + ": the tenant has an erase receipt; the erase saga owns it")
	case errors.Is(err, nodepostgres.ErrInstallationTenant):
		return errors.New(operation + ": the installation tenant is never removed")
	default:
		return errors.New(operation + " failed")
	}
}

// operationsTenantArchiveFailure maps an export or import failure to a
// fixed message: no tenant ID, origin or database text.
func operationsTenantArchiveFailure(operation string, err error) error {
	switch {
	case errors.Is(err, nodepostgres.ErrTenantNotFound):
		return errors.New(operation + ": no such tenant")
	case errors.Is(err, nodepostgres.ErrTenantErasing):
		return errors.New(operation + ": the tenant is erasing")
	case errors.Is(err, nodepostgres.ErrEraseScheduled):
		return errors.New(operation + ": an erase schedule is in force; clear it first")
	case errors.Is(err, nodepostgres.ErrTenantNotMoving):
		return errors.New(operation + ": the tenant is not being moved; begin the move (POST …/move/begin) first")
	case errors.Is(err, nodepostgres.ErrTenantStillRunning):
		return errors.New(operation + ": a runtime still holds the tenant; it lets go within one lease term, try again")
	case errors.Is(err, nodepostgres.ErrTenantErased):
		return errors.New(operation + ": the tenant was erased; its ID never returns")
	case errors.Is(err, nodepostgres.ErrTenantExists):
		return errors.New(operation + ": the tenant's ID or origin already exists in this cell")
	case errors.Is(err, tenantexport.ErrObjectsPresent):
		return errors.New(operation + ": the tenant's attachment namespace already holds objects")
	case errors.Is(err, nodepostgres.ErrTenantRestoreUnknown):
		return errors.New(operation + ": the commit failed and its outcome is unknown; read the tenant before retrying")
	case errors.Is(err, tenantexport.ErrArchiveTooLarge):
		return errors.New(operation + ": the archive exceeds PLAINPOST_NODE_TENANT_IMPORT_MAX_BYTES")
	case errors.Is(err, tenantexport.ErrSchemaVersion):
		return errors.New(operation + ": the archive is of another schema version")
	case errors.Is(err, tenantexport.ErrInvalidArchive):
		return errors.New(operation + ": the archive is invalid")
	default:
		return errors.New(operation + " failed")
	}
}

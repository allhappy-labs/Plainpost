package tenantexport

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// ErrOriginMismatch refuses removing a moved tenant when the operator's
// origin is not exactly the tenant's recorded origin: a second identifier
// that stops a mistyped tenant ID.
var ErrOriginMismatch = errors.New("the origin does not match the tenant's recorded origin")

// ErrTenantHeld refuses removing a moved tenant while a runtime still holds
// its lease. The tenant is left erasing (no runtime claims it again), so a
// later run resumes once the lease has lapsed.
var ErrTenantHeld = errors.New("a runtime still holds the tenant")

// ErrMoveUnconfirmed refuses removing a moved tenant without a confirmation
// that matches this cell's copy: no receipt, one from another archive or tenant,
// a tenant that changed after its export, or an unusable restore archive.
var ErrMoveUnconfirmed = errors.New("the move is not confirmed")

// MoveConfirmation is what RemoveMoved needs before it deletes: exactly one.
type MoveConfirmation struct {
	// ImportReceipt is what the destination's import printed
	// (Exporter.ImportWithReceipt): a move.
	ImportReceipt string
	// RestoreArchive is a complete archive of this tenant that the operator
	// will import here right after the removal: the restore runbook replaces
	// a damaged copy in place, so no import can come first.
	RestoreArchive io.Reader
}

const importReceiptLabel = "Plainpost.TenantImportReceipt.v1\x00"

// importReceipt is the digest of an archive's manifest bytes, which name the
// tenant, its origin and lifecycle, the schema version, every table's row count
// and the object count. The label keeps it from being any digest an operator
// has at hand. Import checks the rows and objects against those counts, so a
// receipt means an import committed an archive with that manifest.
func importReceipt(manifest []byte) string {
	digest := sha256.Sum256(append([]byte(importReceiptLabel), manifest...))
	return hex.EncodeToString(digest[:])
}

// confirmMove checks the confirmation against tenant id's copy here.
func (e *Exporter) confirmMove(ctx context.Context, id tenant.ID, origin string, confirmation MoveConfirmation) error {
	switch {
	case confirmation.ImportReceipt != "" && confirmation.RestoreArchive == nil:
		current, err := e.currentImportReceipt(ctx, id)
		if err != nil {
			return err
		}
		if current != confirmation.ImportReceipt {
			return ErrMoveUnconfirmed
		}
		return nil
	case confirmation.ImportReceipt == "" && confirmation.RestoreArchive != nil:
		return e.checkRestoreArchive(ctx, id, origin, confirmation.RestoreArchive)
	default:
		return ErrMoveUnconfirmed
	}
}

// currentImportReceipt is the receipt an import of an export taken now would
// answer. It reads rows only, never the objects.
func (e *Exporter) currentImportReceipt(ctx context.Context, id tenant.ID) (string, error) {
	var receipt string
	err := e.Repository.SnapshotTenant(ctx, id, func(snapshot *nodepostgres.TenantSnapshot) error {
		blobs, err := snapshot.AttachmentBlobs(ctx)
		if err != nil {
			return err
		}
		manifest, _, err := snapshotManifest(ctx, snapshot, snapshot.Record().Lifecycle, len(blobs))
		if err != nil {
			return err
		}
		body, err := json.Marshal(manifest)
		if err != nil {
			return fmt.Errorf("tenant remove: manifest: %w", err)
		}
		receipt = importReceipt(body)
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("tenant remove: %w", err)
	}
	return receipt, nil
}

// checkRestoreArchive opens and reads the whole archive: sealed for this
// tenant, its origin, this schema version, and every entry its manifest
// promises, in order and complete.
func (e *Exporter) checkRestoreArchive(ctx context.Context, id tenant.ID, origin string, r io.Reader) error {
	limit := e.MaxImportBytes
	if limit <= 0 {
		limit = DefaultMaxImportBytes
	}
	sealedFor, opened, err := openArchive(ctx, e.Keys, &limitedArchive{r: r, remaining: limit})
	if err != nil || sealedFor != id {
		return ErrMoveUnconfirmed
	}
	archive := tar.NewReader(opened)
	_, manifest, err := readArchiveManifest(archive)
	if err != nil {
		return ErrMoveUnconfirmed
	}
	version, err := e.Repository.TenantSchemaVersion(ctx, id)
	if err != nil {
		return fmt.Errorf("tenant remove: %w", err)
	}
	if manifest.Tenant != id || manifest.Origin != origin || manifest.SchemaVersion != version {
		return ErrMoveUnconfirmed
	}
	skip := func(check func(name string) bool) error {
		header, err := nextEntry(archive)
		if err != nil || !check(header.Name) {
			return ErrMoveUnconfirmed
		}
		if written, err := io.Copy(io.Discard, archive); err != nil || written != header.Size {
			return ErrMoveUnconfirmed
		}
		return ctx.Err()
	}
	for _, entry := range manifest.Tables {
		if err := skip(func(name string) bool { return name == tablesPrefix+entry.Name+tableSuffix }); err != nil {
			return err
		}
	}
	for range manifest.Objects {
		if err := skip(func(name string) bool {
			object, ok := strings.CutPrefix(name, objectsPrefix)
			return ok && attachment.ValidArchiveObjectName(object)
		}); err != nil {
			return err
		}
	}
	if _, err := archive.Next(); err != io.EOF {
		return ErrMoveUnconfirmed
	}
	if err := frameEnd(opened); err != nil {
		return ErrMoveUnconfirmed
	}
	return nil
}

// removeHolderPoll paces RemoveMoved's reads of the runtime lease.
const removeHolderPoll = 250 * time.Millisecond

// RemoveMoved removes tenant id's copy from this cell after the tenant was
// moved to another cell (exported, imported there and verified). It is not
// an erase: the tenant lives on under the same ID, the same Transit key and
// the same provider mailboxes at the destination, so it writes no erasure
// receipt (the ID may be imported back), runs no provider drain (the
// mailboxes' snoozes and sends are the destination's now) and never
// destroys the key (the destination's data depends on it).
//
// In order, each step idempotent so a crash resumes on the next run: the
// tenant must be suspended (ErrTenantNotSuspended), or already erasing with
// no receipt (a run that stopped part-way); it becomes erasing, which no
// runtime claims; RemoveMoved waits up to holderWait for every runtime lease
// to lapse (else ErrTenantHeld); then it deletes the tenant's attachment
// namespace and its directory row (every tenant row cascades). A tenant
// with an erasure receipt belongs to the erase saga
// (nodepostgres.ErrTenantErased), and the installation tenant is refused.
// A tenant with an erase schedule in force is refused
// (nodepostgres.ErrEraseScheduled): the move did not carry it. An ID this
// cell does not hold has nothing to remove: false, nil.
//
// origin must equal the tenant's recorded origin exactly, else
// ErrOriginMismatch and nothing changes. The suspended check and the erasing
// write run under a row lock (Repository.MarkMovedSourceErasing), so a
// concurrent resume is never overwritten.
//
// A suspended tenant is removed only with a confirmation (ErrMoveUnconfirmed,
// nothing changes). This cell cannot reach the destination, so the receipt is
// what the operator carries from it, compared with what an export taken now
// would say: same tenant, origin, lifecycle, schema version, row counts and
// object count. That stops a run with no import behind it, another tenant's
// receipt, and a receipt older than rows this copy has gained or lost. It does
// not show the destination still holds the tenant today, it can be computed by
// hand from the archive, and an edit that keeps every count goes unseen. A
// tenant already erasing with no erase receipt passed this check in the run
// that marked it, and its objects may be partly gone, so it resumes without one.
//
// It runs as the migrator (the operations CLI).
func (e *Exporter) RemoveMoved(ctx context.Context, id tenant.ID, origin string, confirmation MoveConfirmation, holderWait time.Duration) (bool, error) {
	if err := e.ready(); err != nil {
		return false, err
	}
	if id.IsZero() {
		return false, errors.New("tenant remove: invalid tenant")
	}
	if _, erased, err := e.Repository.TenantErasure(ctx, id); err != nil {
		return false, fmt.Errorf("tenant remove: %w", err)
	} else if erased {
		return false, nodepostgres.ErrTenantErased
	}
	record, found, err := e.Repository.TenantDirectory(0).ByID(ctx, id)
	switch {
	case err != nil:
		return false, fmt.Errorf("tenant remove: %w", err)
	case !found:
		return false, nil
	case record.Installation:
		return false, nodepostgres.ErrInstallationTenant
	}
	if record.Origin != origin {
		return false, ErrOriginMismatch
	}
	// The delete drops the directory's schedule row, and the destination
	// has none: a tenant with a schedule in force is not removed, so the
	// operator cancels it first (and sets a new one on the destination).
	if scheduled, err := e.Repository.TenantEraseScheduled(ctx, id); err != nil {
		return false, fmt.Errorf("tenant remove: erase schedule: %w", err)
	} else if scheduled {
		return false, nodepostgres.ErrEraseScheduled
	}
	if record.Lifecycle != tenant.Erasing {
		// Only a copy under the move's hold with no runtime left is the copy that was exported: it runs
		// nothing and its row does not change (nodepostgres.ErrTenantNotMoving, ErrTenantStillRunning).
		move, found, err := e.Repository.TenantMove(ctx, id)
		switch {
		case err != nil:
			return false, fmt.Errorf("tenant remove: %w", err)
		case !found:
			return false, nil
		}
		if err := move.QuiescedError(); err != nil {
			return false, err
		}
		if err := e.confirmMove(ctx, id, origin, confirmation); err != nil {
			return false, err
		}
	}
	// Under the row lock: the tenant must be held by the move (now erasing), or erasing already (a run that
	// stopped part-way; no receipt, checked above).
	switch locked, err := e.Repository.MarkMovedSourceErasing(ctx, id); {
	case errors.Is(err, nodepostgres.ErrTenantNotFound):
		return false, nil
	case errors.Is(err, nodepostgres.ErrTenantNotMoving):
		return false, err
	case err != nil:
		return false, fmt.Errorf("tenant remove: %w", err)
	case locked != tenant.Erasing:
		return false, nodepostgres.ErrTenantNotMoving
	}
	if err := e.waitForNoHolder(ctx, id, holderWait); err != nil {
		return false, err
	}
	store, err := e.Blobs(ctx, id)
	if err != nil {
		return false, fmt.Errorf("tenant remove: attachment store: %w", err)
	}
	err = store.DeleteNamespace(ctx, attachment.TenantNamespace(id))
	closeStore(store)
	if err != nil {
		return false, fmt.Errorf("tenant remove: attachment store: %w", err)
	}
	if err := e.Repository.DeleteTenant(ctx, id); err != nil {
		return false, fmt.Errorf("tenant remove: %w", err)
	}
	return true, nil
}

// waitForNoHolder returns once no runtime holds tenant id's lease, or
// ErrTenantHeld after wait.
func (e *Exporter) waitForNoHolder(ctx context.Context, id tenant.ID, wait time.Duration) error {
	deadline := time.Now().Add(wait)
	for {
		_, held, err := e.Repository.TenantRuntimeHolder(ctx, id)
		if err != nil {
			return fmt.Errorf("tenant remove: %w", err)
		}
		if !held {
			return nil
		}
		if !time.Now().Before(deadline) {
			return ErrTenantHeld
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(removeHolderPoll):
		}
	}
}

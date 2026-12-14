// Package tenantexport moves one hosted tenant between cells, and restores
// one: Export writes the tenant's rows and attachment objects as one tar
// archive, Import creates the tenant from one in another cell under the
// same tenant ID.
//
// The archive is a tar stream sealed in an authenticated, encrypted frame
// (frame.go) under a random archive key wrapped by the tenant's own Transit
// key, so it is confidential at rest, a changed, cut or extended archive does
// not import, and the tenant's erase (its Transit key destroyed) makes every
// copy unreadable. The importing cell must reach the same Transit key. The
// tar is manifest.json (node-admin.tenant-archive.v2), then
// tables/<name>.copy for every tenant table in foreign-key order (the rows,
// COPY binary format), then objects/<shard>/<hex>.blob for every attachment
// object the tenant's blob rows record. Keys are not exported: the tenant's
// Transit key stays in OpenBao and the importing cell uses the same key
// name; the wrapped data key travels as an ordinary node_tenant_keys row.
// Version 1 archives (a bare tar) are not read.
// The directory tables (node_tenants, node_tenant_runtime_leases,
// node_tenant_runtime_holders, node_tenant_erasures,
// node_tenant_erase_schedules) are not exported: a
// moved tenant arrives with no erase schedule.
//
// Import treats the archive as untrusted: every entry name, table, column
// list, row count and object is checked against this cell's catalog and the
// manifest, sizes are bounded, and rows and objects stream rather than load
// into memory.
package tenantexport

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
)

// ManifestKind is the archive manifest's kind.
const ManifestKind = "node-admin.tenant-archive.v2"

// Archive entry names.
const (
	manifestName  = "manifest.json"
	tablesPrefix  = "tables/"
	tableSuffix   = ".copy"
	objectsPrefix = "objects/"
)

// Bounds on what Import reads into memory.
const (
	maxManifestBytes = 1 << 20
	maxTables        = 1024
	maxColumns       = 1024
)

// ErrInvalidArchive refuses an archive that is not a well-formed tenant
// archive for this cell (it is nodepostgres.ErrTenantArchiveInvalid, so
// either side's refusal matches it).
var ErrInvalidArchive = nodepostgres.ErrTenantArchiveInvalid

// ErrSchemaVersion refuses an archive written at another schema version.
var ErrSchemaVersion = nodepostgres.ErrTenantSchemaVersion

// ErrObjectsPresent refuses an import into a cell whose attachment store
// already holds objects in the tenant's namespace: an import never
// overwrites, and never deletes what it did not write.
var ErrObjectsPresent = errors.New("the tenant's attachment namespace is not empty")

// ErrArchiveTooLarge refuses an archive longer than the import limit
// (Exporter.MaxImportBytes). It is an ErrInvalidArchive.
var ErrArchiveTooLarge = fmt.Errorf("%w: the archive exceeds the import limit", ErrInvalidArchive)

// DefaultMaxImportBytes bounds an import when Exporter.MaxImportBytes is
// zero (config.DefaultTenantImportMaxBytes).
const DefaultMaxImportBytes int64 = 256 << 30

// Manifest is manifest.json.
type Manifest struct {
	Kind   string
	Tenant tenant.ID
	Origin string
	// Lifecycle (active, paused or suspended) and the scheduled pause and
	// erase travel with the tenant: a move keeps a suspension.
	Lifecycle     tenant.Lifecycle
	PausesAt      *time.Time
	ErasesAt      *time.Time
	SchemaVersion int
	Tables        []TableEntry
	Objects       int
}

// TableEntry is one tables/<Name>.copy entry: its columns in COPY order
// and its row count.
type TableEntry struct {
	Name    string
	Columns []string
	Rows    int64
	// Digest is the SHA-256, in hex, of the table's rows as the archive carries them.
	Digest string
}

// manifestWire is Manifest as canonical JSON (keys sorted).
// pausesAt and erasesAt are present only when set, in RFC 3339 UTC with
// the full precision the directory holds.
type manifestWire struct {
	ErasesAt      *string     `json:"erasesAt,omitempty"`
	Kind          string      `json:"kind"`
	Lifecycle     string      `json:"lifecycle"`
	Objects       int         `json:"objects"`
	Origin        string      `json:"origin"`
	PausesAt      *string     `json:"pausesAt,omitempty"`
	SchemaVersion int         `json:"schemaVersion"`
	Tables        []tableWire `json:"tables"`
	Tenant        string      `json:"tenant"`
}

func manifestTime(value *time.Time) *string {
	if value == nil {
		return nil
	}
	text := value.UTC().Format(time.RFC3339Nano)
	return &text
}

// tableWire is one table of the manifest. Digest is the SHA-256, in hex, of the table's rows as the archive
// carries them (COPY binary, ordered by primary key): the manifest, and so the import receipt, covers what the
// rows hold, not only how many there are (NL-3).
type tableWire struct {
	Columns []string `json:"columns"`
	Digest  string   `json:"digest"`
	Name    string   `json:"name"`
	Rows    int64    `json:"rows"`
}

// Exporter exports and imports tenants of one cell.
type Exporter struct {
	Repository *nodepostgres.Repository
	// Blobs opens a tenant's attachment store in its own namespace
	// (attachment.TenantNamespace(id)); a store that is an io.Closer is
	// closed after use.
	Blobs func(ctx context.Context, id tenant.ID) (attachment.BlobStore, error)
	// Keys wraps and unwraps archive keys under each tenant's Transit key.
	Keys tenantkeys.ArchiveKeys
	// MaxImportBytes bounds the archive an import reads, the tar framing
	// included (PLAINPOST_NODE_TENANT_IMPORT_MAX_BYTES); zero is
	// DefaultMaxImportBytes.
	MaxImportBytes int64
	// SpoolDir is where an export spools the tenant's rows while its
	// snapshot is open (an unlinked, encrypted temporary file); empty is
	// os.TempDir, which follows TMPDIR. It needs room for the tenant's rows
	// in COPY binary form; without it, the tables that do not fit are
	// copied from the open snapshot as the archive is written.
	SpoolDir string
	// spoolLimit, set only by tests (export_test.go), caps the spool.
	spoolLimit int64
	// frameChunk, set only by tests (export_test.go), is the frame's record
	// size; zero is frameChunkSize.
	frameChunk int
	// EraseCheckInterval is how often a running export reads the tenant's
	// lifecycle (Repository.TenantLifecycle); zero is
	// ExportEraseCheckInterval.
	EraseCheckInterval time.Duration

	// eraseChecked, set only by tests (export_test.go), runs after every
	// lifecycle check the erase watcher completed; cancelled is true right
	// after the check cancelled the export.
	eraseChecked func(cancelled bool)
}

// ExportEraseCheckInterval is how often a running export checks whether its
// tenant began erasing (see Export).
const ExportEraseCheckInterval = 2 * time.Second

// exportEraseCheckBound bounds one lifecycle check of a running export.
const exportEraseCheckBound = 5 * time.Second

// errExportTenantErasing is the cause the erase watcher cancels an export
// with.
var errExportTenantErasing = fmt.Errorf("tenant export: the tenant began erasing: %w", nodepostgres.ErrTenantErasing)

// errExportMoveEnded is the cause the watcher cancels an export with when the tenant's move hold ends, or a
// runtime holds the tenant again, mid-stream: the archive is then no longer the whole tenant.
var errExportMoveEnded = fmt.Errorf("tenant export: the tenant's move ended: %w", nodepostgres.ErrTenantNotMoving)

// errExportEraseScheduled is the cause the watcher cancels an export with
// when an erase schedule appears mid-stream: the archive carries no
// schedule, so the destination would lose it.
var errExportEraseScheduled = fmt.Errorf("tenant export: an erase schedule was set: %w", nodepostgres.ErrEraseScheduled)

// limitedArchive fails a read past its limit with ErrArchiveTooLarge.
type limitedArchive struct {
	r         io.Reader
	remaining int64
	// exceeded stays set: a COPY that read past the limit reports the
	// server's error, not ErrArchiveTooLarge.
	exceeded bool
}

func (l *limitedArchive) Read(p []byte) (int, error) {
	if l.remaining <= 0 {
		// At the limit only the end may follow: one more byte is too much.
		var probe [1]byte
		for attempt := 0; ; attempt++ {
			n, err := l.r.Read(probe[:])
			if n > 0 {
				l.exceeded = true
				return 0, ErrArchiveTooLarge
			}
			if err != nil {
				return 0, err
			}
			if attempt >= 100 {
				return 0, io.ErrNoProgress
			}
		}
	}
	if int64(len(p)) > l.remaining {
		p = p[:l.remaining]
	}
	n, err := l.r.Read(p)
	l.remaining -= int64(n)
	return n, err
}

func (e *Exporter) ready() error {
	if e == nil || e.Repository == nil || e.Blobs == nil || e.Keys == nil {
		return errors.New("tenant export is unavailable")
	}
	return nil
}

func closeStore(store attachment.BlobStore) {
	if closer, ok := store.(io.Closer); ok {
		_ = closer.Close()
	}
}

// Export writes tenant id's archive to w. Every table is copied in one
// REPEATABLE READ READ ONLY transaction in the tenant's context, so the
// archive is one snapshot; objects come only from the tenant's namespace,
// named by its available blob rows in that snapshot. It refuses an unknown
// tenant (nodepostgres.ErrTenantNotFound), an erasing one
// (nodepostgres.ErrTenantErasing), and one with an erase schedule in force
// (nodepostgres.ErrEraseScheduled), before anything is written.
//
// The snapshot never sees the tenant's lifecycle change, so a watcher reads
// it on a fresh connection every EraseCheckInterval for the whole export.
// Once the tenant is erasing or gone, it cancels the export, which returns
// an error wrapping nodepostgres.ErrTenantErasing; the archive then lacks
// its closing record, so Import refuses it. The watcher also stops the
// export, with an error wrapping nodepostgres.ErrEraseScheduled, when an
// erase schedule appears mid-stream. A check that fails is retried
// at the next tick and does not stop the export.
//
// A tar header carries its entry's size, so the rows are read once inside
// the snapshot into an encrypted, unlinked spool file (SpoolDir) with their
// byte counts, and the snapshot ends before the archive is written: a slow
// reader of w never holds the cell's xmin horizon back (SEC-3).
func (e *Exporter) Export(ctx context.Context, id tenant.ID, w io.Writer) error {
	if err := e.ready(); err != nil {
		return err
	}
	if id.IsZero() || w == nil {
		return errors.New("tenant export: invalid tenant")
	}
	// A move does not carry the erase schedule (a directory table), so a
	// tenant with one in force is not exported: the operator cancels it and
	// sets a new one on the destination.
	if scheduled, err := e.Repository.TenantEraseScheduled(ctx, id); err != nil {
		return fmt.Errorf("tenant export: erase schedule: %w", err)
	} else if scheduled {
		return nodepostgres.ErrEraseScheduled
	}
	// Only a tenant under a move's hold with no runtime left is exported (NL-3): it runs nothing, its clients
	// are refused and its row does not change, so the archive is the whole tenant and stays so. A suspended
	// tenant kept syncing and serving, and what it wrote after its export never reached the destination.
	move, found, err := e.Repository.TenantMove(ctx, id)
	switch {
	case err != nil:
		return fmt.Errorf("tenant export: %w", err)
	case !found:
		return nodepostgres.ErrTenantNotFound
	}
	if lifecycle, known, err := e.Repository.TenantLifecycle(ctx, id); err == nil && known && lifecycle == tenant.Erasing {
		return nodepostgres.ErrTenantErasing
	}
	if err := move.QuiescedError(); err != nil {
		return err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stopWatching := e.watchErase(ctx, id, cancel)
	err = e.snapshot(ctx, id, w)
	stopWatching()
	// The watcher's cause explains a cancelled export, never another
	// failure (an unknown tenant stays not found).
	if cause := context.Cause(ctx); (errors.Is(cause, errExportTenantErasing) || errors.Is(cause, errExportEraseScheduled) || errors.Is(cause, errExportMoveEnded)) && (err == nil || errors.Is(err, context.Canceled)) {
		return cause
	}
	return err
}

// watchErase checks tenant id's lifecycle every EraseCheckInterval until the
// returned stop is called, and cancels ctx with errExportTenantErasing once
// the tenant is erasing or gone. stop returns after the watcher ended.
func (e *Exporter) watchErase(ctx context.Context, id tenant.ID, cancel context.CancelCauseFunc) func() {
	interval := e.EraseCheckInterval
	if interval <= 0 {
		interval = ExportEraseCheckInterval
	}
	watchCtx, stopWatch := context.WithCancel(ctx)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-watchCtx.Done():
				return
			case <-ticker.C:
			}
			checkCtx, cancelCheck := context.WithTimeout(watchCtx, exportEraseCheckBound)
			lifecycle, found, err := e.Repository.TenantLifecycle(checkCtx, id)
			cancelCheck()
			if err != nil {
				continue
			}
			if !found || lifecycle == tenant.Erasing {
				cancel(errExportTenantErasing)
				if e.eraseChecked != nil {
					e.eraseChecked(true)
				}
				return
			}
			moveCtx, cancelMove := context.WithTimeout(watchCtx, exportEraseCheckBound)
			move, known, err := e.Repository.TenantMove(moveCtx, id)
			cancelMove()
			if err == nil && known && !move.Quiesced() {
				cancel(errExportMoveEnded)
				if e.eraseChecked != nil {
					e.eraseChecked(true)
				}
				return
			}
			scheduleCtx, cancelSchedule := context.WithTimeout(watchCtx, exportEraseCheckBound)
			scheduled, err := e.Repository.TenantEraseScheduled(scheduleCtx, id)
			cancelSchedule()
			if err == nil && scheduled {
				cancel(errExportEraseScheduled)
				if e.eraseChecked != nil {
					e.eraseChecked(true)
				}
				return
			}
			if e.eraseChecked != nil {
				e.eraseChecked(false)
			}
		}
	}()
	return func() {
		stopWatch()
		<-ended
	}
}

// snapshot writes the archive from one snapshot (see Export). The snapshot
// is held only while the rows are read: every table is copied once, into the
// spool (tableSpool) with its byte count, and the transaction ends before
// anything is written to w. The manifest, the spooled tables and then the
// attachment objects, which are immutable and named and sized by the
// snapshot's blob rows, follow without it. Should the spool fail part-way,
// the tables it could not take are copied again from the still-open
// snapshot straight into the archive; only the objects then stream after
// it ends.
func (e *Exporter) snapshot(ctx context.Context, id tenant.ID, w io.Writer) error {
	spool, err := newTableSpool(e.SpoolDir, e.spoolLimit)
	if err != nil {
		return fmt.Errorf("tenant export: spool: %w", err)
	}
	defer spool.Close()
	sealer := newArchiveSealer(ctx, e.Keys, id, w, e.frameChunk)
	archive := tar.NewWriter(sealer)
	var store attachment.BlobStore
	defer func() {
		if store != nil {
			closeStore(store)
		}
	}()
	var plan exportPlan
	tablesWritten := false
	err = e.Repository.SnapshotTenant(ctx, id, func(snapshot *nodepostgres.TenantSnapshot) error {
		// The store opens only once the snapshot found the tenant: an
		// unknown ID leaves no trace in the backend.
		opened, err := e.Blobs(ctx, id)
		if err != nil {
			return fmt.Errorf("tenant export: attachment store: %w", err)
		}
		store = opened
		if plan, err = spoolSnapshot(ctx, snapshot, spool); err != nil {
			return err
		}
		if spool.complete() {
			return nil
		}
		slog.Warn("tenant export: the spool could not hold every table; the rest are copied from the open snapshot", "tenant", id.String(), "error", spool.failed)
		tablesWritten = true
		return writeTables(ctx, archive, plan, spool, snapshot)
	})
	if err != nil {
		return err
	}
	if !tablesWritten {
		if err := writeTables(ctx, archive, plan, spool, nil); err != nil {
			return err
		}
	}
	for _, object := range plan.objects {
		if err := writeEntry(archive, objectsPrefix+object.Name(), int64(object.Size())); err != nil {
			return err
		}
		reader, err := attachment.OpenArchiveObject(ctx, store, object)
		if err != nil {
			return fmt.Errorf("tenant export: attachment object: %w", err)
		}
		written, err := io.Copy(archive, io.LimitReader(reader, int64(object.Size())+1))
		closeErr := reader.Close()
		if err != nil {
			return fmt.Errorf("tenant export: attachment object: %w", err)
		}
		if closeErr != nil {
			return fmt.Errorf("tenant export: attachment object: %w", closeErr)
		}
		if uint64(written) != object.Size() {
			return errors.New("tenant export: an attachment object's size differs from its row")
		}
	}
	// A cancelled export (the erase watcher) never writes its closing
	// record, so Import refuses what it wrote.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("tenant export: %w", err)
	}
	if err := archive.Close(); err != nil {
		return fmt.Errorf("tenant export: %w", err)
	}
	if err := sealer.Close(); err != nil {
		return fmt.Errorf("tenant export: %w", err)
	}
	return nil
}

// contextReader is r, failing once ctx is done.
type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// exportPlan is what an export read from its snapshot: the manifest, each
// table's byte size, and the attachment objects.
type exportPlan struct {
	manifest manifestWire
	sizes    []int64
	objects  []attachment.ArchiveObject
}

// spoolSnapshot reads the archive's plan from snapshot, copying every table
// once into spool.
func spoolSnapshot(ctx context.Context, snapshot *nodepostgres.TenantSnapshot, spool *tableSpool) (exportPlan, error) {
	blobs, err := snapshot.AttachmentBlobs(ctx)
	if err != nil {
		return exportPlan{}, err
	}
	plan := exportPlan{objects: make([]attachment.ArchiveObject, len(blobs))}
	for index, blob := range blobs {
		if plan.objects[index], err = attachment.NewArchiveObject(blob.ID, blob.Version, blob.CiphertextSize); err != nil {
			return exportPlan{}, fmt.Errorf("tenant export: attachment object: %w", err)
		}
	}
	plan.manifest = manifestHeader(snapshot, snapshot.Record().Lifecycle, len(plan.objects))
	for _, table := range snapshot.Tables() {
		writer, err := spool.begin()
		if err != nil {
			return exportPlan{}, fmt.Errorf("tenant export: spool: %w", err)
		}
		digest := sha256.New()
		rows, err := snapshot.CopyTable(ctx, table, io.MultiWriter(writer, digest))
		if err != nil {
			return exportPlan{}, err
		}
		plan.sizes = append(plan.sizes, writer.end().size)
		plan.manifest.Tables = append(plan.manifest.Tables, tableWire{Columns: table.Columns, Digest: hex.EncodeToString(digest.Sum(nil)), Name: table.Name, Rows: rows})
	}
	return plan, nil
}

// writeTables writes the manifest and every table entry: a spooled table
// from the spool, any other one copied again from snapshot (nil when every
// table is spooled), which must give the same rows and bytes.
func writeTables(ctx context.Context, archive *tar.Writer, plan exportPlan, spool *tableSpool, snapshot *nodepostgres.TenantSnapshot) error {
	body, err := json.Marshal(plan.manifest)
	if err != nil {
		return fmt.Errorf("tenant export: manifest: %w", err)
	}
	if err := writeEntry(archive, manifestName, int64(len(body))); err != nil {
		return err
	}
	if _, err := archive.Write(body); err != nil {
		return fmt.Errorf("tenant export: %w", err)
	}
	for index, entry := range plan.manifest.Tables {
		if err := writeEntry(archive, tablesPrefix+entry.Name+tableSuffix, plan.sizes[index]); err != nil {
			return err
		}
		if spool.tables[index].spooled {
			written, err := io.Copy(archive, contextReader{ctx: ctx, r: spool.reader(index)})
			if err != nil {
				return fmt.Errorf("tenant export: spool: %w", err)
			}
			if written != plan.sizes[index] {
				return errors.New("tenant export: a spooled table's size differs from its copy")
			}
			continue
		}
		if snapshot == nil {
			return errors.New("tenant export: a table is neither spooled nor in a snapshot")
		}
		digest := sha256.New()
		rows, err := snapshot.CopyTable(ctx, snapshot.Tables()[index], io.MultiWriter(archive, digest))
		if err != nil {
			return err
		}
		if rows != entry.Rows || hex.EncodeToString(digest.Sum(nil)) != entry.Digest {
			return errors.New("tenant export: a table changed within its snapshot")
		}
	}
	return nil
}

// manifestHeader is the manifest of an archive of this snapshot without its
// tables.
func manifestHeader(snapshot *nodepostgres.TenantSnapshot, lifecycle tenant.Lifecycle, objects int) manifestWire {
	record := snapshot.Record()
	return manifestWire{
		ErasesAt: manifestTime(record.ErasesAt), Kind: ManifestKind, Lifecycle: string(lifecycle), Objects: objects,
		Origin: record.Origin, PausesAt: manifestTime(record.PausesAt), SchemaVersion: snapshot.SchemaVersion(), Tenant: record.ID.String(),
	}
}

// snapshotManifest is the manifest of an archive of this snapshot, with each
// table's byte size. The lifecycle is a parameter so a check can ask for the
// manifest an export of the tenant in that lifecycle wrote.
func snapshotManifest(ctx context.Context, snapshot *nodepostgres.TenantSnapshot, lifecycle tenant.Lifecycle, objects int) (manifestWire, []int64, error) {
	manifest := manifestHeader(snapshot, lifecycle, objects)
	sizes := make([]int64, len(snapshot.Tables()))
	for index, table := range snapshot.Tables() {
		counter, digest := &countingWriter{}, sha256.New()
		rows, err := snapshot.CopyTable(ctx, table, io.MultiWriter(counter, digest))
		if err != nil {
			return manifestWire{}, nil, err
		}
		sizes[index] = counter.n
		manifest.Tables = append(manifest.Tables, tableWire{Columns: table.Columns, Digest: hex.EncodeToString(digest.Sum(nil)), Name: table.Name, Rows: rows})
	}
	return manifest, sizes, nil
}

func writeEntry(archive *tar.Writer, name string, size int64) error {
	if err := archive.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: size, Typeflag: tar.TypeReg, Format: tar.FormatUSTAR}); err != nil {
		return fmt.Errorf("tenant export: %w", err)
	}
	return nil
}

type countingWriter struct{ n int64 }

func (c *countingWriter) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	return len(p), nil
}

// Import creates the tenant of the archive read from r under its own
// tenant ID and origin, once its frame opened under that tenant's Transit
// key (a frame that does not open, or whose manifest names another tenant,
// is ErrInvalidArchive; one whose tenant's key is destroyed is
// nodepostgres.ErrTenantErased), in one transaction (nodepostgres.RestoreTenant),
// and writes its attachment objects into the tenant's namespace. It
// refuses, before writing anything, a malformed archive (ErrInvalidArchive),
// another schema version (ErrSchemaVersion), an ID with an erasure receipt
// (nodepostgres.ErrTenantErased), an ID or origin this cell holds
// (nodepostgres.ErrTenantExists), and a namespace that already holds
// objects (ErrObjectsPresent). Any later refusal rolls the rows back and
// deletes the objects the import wrote.
func (e *Exporter) Import(ctx context.Context, r io.Reader) (tenant.Record, error) {
	record, _, err := e.ImportWithReceipt(ctx, r)
	return record, err
}

// ImportWithReceipt is Import, and also answers the import receipt the source
// cell's RemoveMoved asks for (see ImportReceipt in remove.go). It is known
// only once the import committed.
func (e *Exporter) ImportWithReceipt(ctx context.Context, r io.Reader) (tenant.Record, string, error) {
	if err := e.ready(); err != nil {
		return tenant.Record{}, "", err
	}
	if r == nil {
		return tenant.Record{}, "", fmt.Errorf("%w: no archive", ErrInvalidArchive)
	}
	limit := e.MaxImportBytes
	if limit <= 0 {
		limit = DefaultMaxImportBytes
	}
	limited := &limitedArchive{r: r, remaining: limit}
	sealedFor, opened, err := openArchive(ctx, e.Keys, limited)
	if err != nil {
		if limited.exceeded {
			return tenant.Record{}, "", ErrArchiveTooLarge
		}
		return tenant.Record{}, "", err
	}
	archive := tar.NewReader(opened)
	body, manifest, err := readArchiveManifest(archive)
	if err != nil {
		if limited.exceeded {
			return tenant.Record{}, "", ErrArchiveTooLarge
		}
		return tenant.Record{}, "", err
	}
	if manifest.Tenant != sealedFor {
		return tenant.Record{}, "", fmt.Errorf("%w: the manifest names another tenant than the archive's key", ErrInvalidArchive)
	}
	record, err := e.restoreArchive(ctx, archive, opened, limited, manifest)
	if err != nil {
		return tenant.Record{}, "", err
	}
	return record, importReceipt(body), nil
}

// readArchiveManifest reads the first entry, which must be the manifest: its
// bytes as written, and decoded.
func readArchiveManifest(archive *tar.Reader) ([]byte, Manifest, error) {
	header, err := nextEntry(archive)
	if err != nil {
		return nil, Manifest{}, err
	}
	if header.Name != manifestName || header.Size <= 0 || header.Size > maxManifestBytes {
		return nil, Manifest{}, fmt.Errorf("%w: the first entry is not the manifest", ErrInvalidArchive)
	}
	body, err := io.ReadAll(io.LimitReader(archive, maxManifestBytes+1))
	if err != nil || int64(len(body)) != header.Size {
		return nil, Manifest{}, fmt.Errorf("%w: the manifest is unreadable", ErrInvalidArchive)
	}
	manifest, err := decodeManifest(body)
	if err != nil {
		return nil, Manifest{}, err
	}
	return body, manifest, nil
}

// restoreArchive creates the tenant from the archive, read up to its manifest.
func (e *Exporter) restoreArchive(ctx context.Context, archive *tar.Reader, opened io.Reader, limited *limitedArchive, manifest Manifest) (tenant.Record, error) {
	tables, err := e.Repository.TenantTables(ctx)
	if err != nil {
		return tenant.Record{}, err
	}
	if !slices.EqualFunc(manifest.Tables, tables, func(entry TableEntry, name string) bool { return entry.Name == name }) {
		return tenant.Record{}, fmt.Errorf("%w: the archive's tables are not this cell's tenant tables", ErrInvalidArchive)
	}
	// The schema version before anything touches the attachment store.
	if version, err := e.Repository.TenantSchemaVersion(ctx, manifest.Tenant); err != nil {
		return tenant.Record{}, err
	} else if version != manifest.SchemaVersion {
		return tenant.Record{}, ErrSchemaVersion
	}
	// The receipt first: an erased tenant's ID never returns, whatever the
	// cell holds for it (RestoreTenant checks again before it writes).
	if _, erased, err := e.Repository.TenantErasure(ctx, manifest.Tenant); err != nil {
		return tenant.Record{}, err
	} else if erased {
		return tenant.Record{}, nodepostgres.ErrTenantErased
	}
	// Then the directory: a tenant this cell holds keeps its objects, which
	// the namespace check below would otherwise report.
	directory := e.Repository.TenantDirectory(0)
	if _, found, err := directory.ByID(ctx, manifest.Tenant); err != nil {
		return tenant.Record{}, err
	} else if found {
		return tenant.Record{}, nodepostgres.ErrTenantExists
	}
	if _, found, err := directory.ByHost(ctx, manifest.Origin); err != nil {
		return tenant.Record{}, err
	} else if found {
		return tenant.Record{}, nodepostgres.ErrTenantExists
	}
	store, err := e.Blobs(ctx, manifest.Tenant)
	if err != nil {
		return tenant.Record{}, fmt.Errorf("tenant import: attachment store: %w", err)
	}
	defer closeStore(store)
	empty, err := attachment.NamespaceEmpty(ctx, store)
	if err != nil {
		return tenant.Record{}, fmt.Errorf("tenant import: attachment store: %w", err)
	}
	if !empty {
		return tenant.Record{}, ErrObjectsPresent
	}
	var restored []attachment.RestoredObject
	undo := func() {
		cleanup := context.WithoutCancel(ctx)
		for _, object := range restored {
			_ = attachment.DeleteRestoredObject(cleanup, store, object)
		}
	}
	target := nodepostgres.TenantRestoreTarget{
		ID: manifest.Tenant, Origin: manifest.Origin, Lifecycle: manifest.Lifecycle,
		PausesAt: manifest.PausesAt, ErasesAt: manifest.ErasesAt, SchemaVersion: manifest.SchemaVersion,
	}
	record, err := e.Repository.RestoreTenant(ctx, target, func(restore *nodepostgres.TenantRestore) error {
		for _, entry := range manifest.Tables {
			header, err := nextEntry(archive)
			if err != nil {
				return err
			}
			if header.Name != tablesPrefix+entry.Name+tableSuffix {
				return fmt.Errorf("%w: entry %q is not table %q", ErrInvalidArchive, header.Name, entry.Name)
			}
			// The rows are hashed as they are read: an archive whose table differs from its manifest's digest
			// is refused, and the import's transaction with it.
			digest := sha256.New()
			if err := restore.CopyTable(ctx, entry.Name, entry.Columns, entry.Rows, io.TeeReader(archive, digest)); err != nil {
				return err
			}
			if hex.EncodeToString(digest.Sum(nil)) != entry.Digest {
				return fmt.Errorf("%w: table %q differs from its digest", ErrInvalidArchive, entry.Name)
			}
		}
		for range manifest.Objects {
			header, err := nextEntry(archive)
			if err != nil {
				return err
			}
			name, ok := strings.CutPrefix(header.Name, objectsPrefix)
			if !ok || !attachment.ValidArchiveObjectName(name) || header.Size <= 0 || uint64(header.Size) > attachment.MaxArchiveObjectBytes {
				return fmt.Errorf("%w: entry %q is not an attachment object", ErrInvalidArchive, header.Name)
			}
			object, err := attachment.RestoreArchiveObject(ctx, store, name, uint64(header.Size), archive)
			if err != nil {
				if errors.Is(err, attachment.ErrInvalid) || errors.Is(err, attachment.ErrConflict) {
					return fmt.Errorf("%w: attachment object: %w", ErrInvalidArchive, err)
				}
				return fmt.Errorf("tenant import: attachment object: %w", err)
			}
			restored = append(restored, object)
			kind, version, err := object.Backend()
			if err != nil {
				return fmt.Errorf("tenant import: attachment object: %w", err)
			}
			if err := restore.BindAttachmentObject(ctx, object.BlobID(), object.CiphertextDigest(), object.CiphertextSize(), kind, version); err != nil {
				return err
			}
		}
		if _, err := archive.Next(); err != io.EOF {
			if errors.Is(err, ErrArchiveTooLarge) {
				return ErrArchiveTooLarge
			}
			return fmt.Errorf("%w: entries follow the last object", ErrInvalidArchive)
		}
		// The tar ends at its end marker; the frame must end there too,
		// with its final record, or the archive was cut.
		return frameEnd(opened)
	}, undo)
	if err != nil && limited.exceeded {
		return tenant.Record{}, ErrArchiveTooLarge
	}
	return record, err
}

// frameEnd reads opened (the frame below a tar reader that reached its end
// marker) to its end: nothing may follow the tar, and the frame's final
// record must be there (archiveOpener reports io.EOF only after it).
func frameEnd(opened io.Reader) error {
	written, err := io.Copy(io.Discard, io.LimitReader(opened, 1<<20))
	switch {
	case errors.Is(err, ErrArchiveTooLarge):
		return ErrArchiveTooLarge
	case errors.Is(err, ErrInvalidArchive):
		return err
	case err != nil:
		return fmt.Errorf("%w: %w", ErrInvalidArchive, err)
	case written != 0:
		return fmt.Errorf("%w: bytes follow the tar stream", ErrInvalidArchive)
	}
	return nil
}

// nextEntry reads the next entry's header: a regular file, nothing else.
func nextEntry(archive *tar.Reader) (*tar.Header, error) {
	header, err := archive.Next()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidArchive, err)
	}
	if header.Typeflag != tar.TypeReg {
		return nil, fmt.Errorf("%w: entry %q is not a regular file", ErrInvalidArchive, header.Name)
	}
	return header, nil
}

// decodeManifest reads manifest.json strictly: exactly its members, each
// once and spelled exactly, the kind exact, and a canonical tenant ID.
func decodeManifest(body []byte) (Manifest, error) {
	invalid := func(what string) (Manifest, error) {
		return Manifest{}, fmt.Errorf("%w: manifest %s", ErrInvalidArchive, what)
	}
	members, err := strictObject(body, []string{"kind", "lifecycle", "objects", "origin", "schemaVersion", "tables", "tenant"}, "pausesAt", "erasesAt")
	if err != nil {
		return invalid("is not the manifest object")
	}
	var wire manifestWire
	if json.Unmarshal(members["kind"], &wire.Kind) != nil || wire.Kind != ManifestKind {
		return invalid("kind")
	}
	if json.Unmarshal(members["objects"], &wire.Objects) != nil || wire.Objects < 0 {
		return invalid("objects")
	}
	if json.Unmarshal(members["origin"], &wire.Origin) != nil || wire.Origin == "" {
		return invalid("origin")
	}
	if json.Unmarshal(members["schemaVersion"], &wire.SchemaVersion) != nil || wire.SchemaVersion <= 0 {
		return invalid("schemaVersion")
	}
	if json.Unmarshal(members["tenant"], &wire.Tenant) != nil {
		return invalid("tenant")
	}
	id, err := tenant.ParseID(wire.Tenant)
	if err != nil || id.IsZero() || id.String() != wire.Tenant {
		return invalid("tenant")
	}
	var rawTables []json.RawMessage
	if json.Unmarshal(members["tables"], &rawTables) != nil || len(rawTables) == 0 || len(rawTables) > maxTables {
		return invalid("tables")
	}
	if json.Unmarshal(members["lifecycle"], &wire.Lifecycle) != nil {
		return invalid("lifecycle")
	}
	switch lifecycle := tenant.Lifecycle(wire.Lifecycle); lifecycle {
	case tenant.Active, tenant.Paused, tenant.Suspended:
	default:
		return invalid("lifecycle")
	}
	manifest := Manifest{Kind: wire.Kind, Tenant: id, Origin: wire.Origin, Lifecycle: tenant.Lifecycle(wire.Lifecycle), SchemaVersion: wire.SchemaVersion, Objects: wire.Objects}
	for name, target := range map[string]**time.Time{"pausesAt": &manifest.PausesAt, "erasesAt": &manifest.ErasesAt} {
		raw, ok := members[name]
		if !ok {
			continue
		}
		var text string
		if json.Unmarshal(raw, &text) != nil {
			return invalid(name)
		}
		value, err := time.Parse(time.RFC3339Nano, text)
		if err != nil || value.Location() != time.UTC || value.Format(time.RFC3339Nano) != text {
			return invalid(name)
		}
		*target = &value
	}
	seen := map[string]bool{}
	for _, raw := range rawTables {
		table, err := strictObject(raw, []string{"columns", "digest", "name", "rows"})
		if err != nil {
			return invalid("table")
		}
		var entry TableEntry
		if json.Unmarshal(table["name"], &entry.Name) != nil || entry.Name == "" || seen[entry.Name] {
			return invalid("table name")
		}
		seen[entry.Name] = true
		if json.Unmarshal(table["rows"], &entry.Rows) != nil || entry.Rows < 0 {
			return invalid("table rows")
		}
		if digest, err := hex.DecodeString(jsonText(table["digest"])); err != nil || len(digest) != sha256.Size || hex.EncodeToString(digest) != jsonText(table["digest"]) {
			return invalid("table digest")
		}
		entry.Digest = jsonText(table["digest"])
		if json.Unmarshal(table["columns"], &entry.Columns) != nil || len(entry.Columns) == 0 || len(entry.Columns) > maxColumns {
			return invalid("table columns")
		}
		manifest.Tables = append(manifest.Tables, entry)
	}
	return manifest, nil
}

// strictObject reads body as one JSON object whose member names are each
// exactly one of required or optional, every required one present, none
// twice, none null, and nothing after it.
func strictObject(body []byte, required []string, optional ...string) (map[string]json.RawMessage, error) {
	allowed := append(slices.Clone(required), optional...)
	errInvalid := errors.New("invalid object")
	decoder := json.NewDecoder(bytes.NewReader(body))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil, errInvalid
	}
	members := make(map[string]json.RawMessage, len(allowed))
	for decoder.More() {
		token, err := decoder.Token()
		name, ok := token.(string)
		if err != nil || !ok || members[name] != nil || !slices.Contains(allowed, name) {
			return nil, errInvalid
		}
		var value json.RawMessage
		if decoder.Decode(&value) != nil || bytes.Equal(value, []byte("null")) {
			return nil, errInvalid
		}
		members[name] = value
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') {
		return nil, errInvalid
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errInvalid
	}
	for _, name := range required {
		if members[name] == nil {
			return nil, errInvalid
		}
	}
	return members, nil
}

// jsonText is raw as a JSON string, "" when it is not one.
func jsonText(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) != nil {
		return ""
	}
	return text
}

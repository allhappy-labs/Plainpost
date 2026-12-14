package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// ErrTenantArchiveInvalid refuses a tenant archive whose content does not
// fit this cell's schema or the tenant it names: a table out of order or
// with other columns, a row count that differs from its manifest, a row the
// table refuses (a foreign tenant_id included: RLS WITH CHECK, 42501, for
// the runtime role; an explicit check for the BYPASSRLS migrator), an
// object no blob row records, or a blob row without its object. The
// database error, when there is one, is wrapped too.
var ErrTenantArchiveInvalid = errors.New("tenant archive is invalid")

// ErrTenantSchemaVersion refuses a tenant archive written at another schema
// version than this cell's.
var ErrTenantSchemaVersion = errors.New("tenant archive is of another schema version")

// TenantSnapshot is one tenant's rows as one REPEATABLE READ READ ONLY
// transaction in the tenant's context sees them (Repository.SnapshotTenant).
type TenantSnapshot struct {
	tx            pgx.Tx
	record        tenant.Record
	schemaVersion int
	tables        []TenantTable
}

// TenantSnapshotBudget is how long a tenant snapshot (SnapshotTenant) is
// expected to stay open. Its REPEATABLE READ transaction pins the cell's
// xmin horizon, so VACUUM reclaims no tenant's dead rows while it is open. A
// snapshot past the budget is logged as a warning and counted
// (plainpost_node_db_tenant_snapshots_over_budget_total); the oldest open
// one's age is plainpost_node_db_tenant_snapshot_oldest_seconds.
const TenantSnapshotBudget = 10 * time.Minute

// tenantSnapshotBudget is TenantSnapshotBudget; tests lower it.
var tenantSnapshotBudget = TenantSnapshotBudget

// tenantSnapshots tracks the process's open tenant snapshots.
var tenantSnapshots = struct {
	sync.Mutex
	open              map[*time.Time]struct{}
	ended, overBudget int64
	endedSeconds      float64
}{open: map[*time.Time]struct{}{}}

// trackTenantSnapshot records a snapshot of tenant id opening now; the
// returned func records it ending, and logs how long it was open.
func trackTenantSnapshot(id tenant.ID) func() {
	started := time.Now()
	key := &started
	tenantSnapshots.Lock()
	tenantSnapshots.open[key] = struct{}{}
	tenantSnapshots.Unlock()
	budget := tenantSnapshotBudget
	timer := time.AfterFunc(budget, func() {
		tenantSnapshots.Lock()
		tenantSnapshots.overBudget++
		tenantSnapshots.Unlock()
		slog.Warn("tenant snapshot is open past its budget; it holds back VACUUM on the whole cell", "tenant", id.String(), "budget", budget)
	})
	return func() {
		timer.Stop()
		took := time.Since(started)
		tenantSnapshots.Lock()
		delete(tenantSnapshots.open, key)
		tenantSnapshots.ended++
		tenantSnapshots.endedSeconds += took.Seconds()
		tenantSnapshots.Unlock()
		slog.Info("tenant snapshot ended", "tenant", id.String(), "seconds", took.Seconds())
	}
}

// OpenTenantSnapshots is how many tenant snapshots this process holds open.
func OpenTenantSnapshots() int {
	tenantSnapshots.Lock()
	defer tenantSnapshots.Unlock()
	return len(tenantSnapshots.open)
}

// tenantSnapshotMetrics is the tenant snapshots' state in Prometheus text
// format (PoolMetrics appends it).
func tenantSnapshotMetrics() []byte {
	tenantSnapshots.Lock()
	defer tenantSnapshots.Unlock()
	oldest := 0.0
	for started := range tenantSnapshots.open {
		oldest = max(oldest, time.Since(*started).Seconds())
	}
	return fmt.Appendf(nil, ""+
		"# HELP plainpost_node_db_tenant_snapshots_open Tenant export snapshots (REPEATABLE READ transactions) open.\n# TYPE plainpost_node_db_tenant_snapshots_open gauge\nplainpost_node_db_tenant_snapshots_open %d\n"+
		"# HELP plainpost_node_db_tenant_snapshot_oldest_seconds Age of the oldest open tenant snapshot.\n# TYPE plainpost_node_db_tenant_snapshot_oldest_seconds gauge\nplainpost_node_db_tenant_snapshot_oldest_seconds %s\n"+
		"# HELP plainpost_node_db_tenant_snapshots_total Tenant snapshots ended.\n# TYPE plainpost_node_db_tenant_snapshots_total counter\nplainpost_node_db_tenant_snapshots_total %d\n"+
		"# HELP plainpost_node_db_tenant_snapshot_seconds_total Time ended tenant snapshots were open.\n# TYPE plainpost_node_db_tenant_snapshot_seconds_total counter\nplainpost_node_db_tenant_snapshot_seconds_total %s\n"+
		"# HELP plainpost_node_db_tenant_snapshots_over_budget_total Tenant snapshots that stayed open past their budget.\n# TYPE plainpost_node_db_tenant_snapshots_over_budget_total counter\nplainpost_node_db_tenant_snapshots_over_budget_total %d\n",
		len(tenantSnapshots.open), formatSeconds(oldest), tenantSnapshots.ended, formatSeconds(tenantSnapshots.endedSeconds), tenantSnapshots.overBudget)
}

// Record is the tenant's directory record in the snapshot.
func (s *TenantSnapshot) Record() tenant.Record { return s.record }

// SchemaVersion is the cell's migration head.
func (s *TenantSnapshot) SchemaVersion() int { return s.schemaVersion }

// Tables are the tenant tables in TenantTables order.
func (s *TenantSnapshot) Tables() []TenantTable { return s.tables }

// SnapshotTenant runs read on one REPEATABLE READ READ ONLY transaction in
// tenant id's context, so every table it copies is one snapshot. It refuses
// an unknown tenant and the installation tenant (ErrTenantNotFound) and an
// erasing one (ErrTenantErasing), as the snapshot sees them.
func (r *Repository) SnapshotTenant(ctx context.Context, id tenant.ID, read func(*TenantSnapshot) error) error {
	if r.Tenancy() != tenant.Multi || id.IsZero() || read == nil {
		return errors.New("snapshot tenant: invalid tenant or repository")
	}
	tables, err := r.tenantArchiveTables(ctx)
	if err != nil {
		return err
	}
	ctx = tenant.WithID(ctx, id)
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return fmt.Errorf("snapshot tenant: %w", normalizeNodeError(err))
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	defer trackTenantSnapshot(id)()
	if err := unboundArchiveTransaction(ctx, tx); err != nil {
		return fmt.Errorf("snapshot tenant: %w", normalizeNodeError(err))
	}
	snapshot := &TenantSnapshot{tx: tx, tables: tables}
	var value string
	var origin *string
	var lifecycle string
	err = tx.QueryRow(ctx, "SELECT tenant_id::text, origin, lifecycle, installation, created_at, pauses_at, erases_at FROM plainpost_tenant_record_by_id($1)", id.String()).
		Scan(&value, &origin, &lifecycle, &snapshot.record.Installation, &snapshot.record.CreatedAt, &snapshot.record.PausesAt, &snapshot.record.ErasesAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrTenantNotFound
	}
	if err != nil {
		return fmt.Errorf("snapshot tenant: %w", normalizeNodeError(err))
	}
	snapshot.record.ID = id
	if origin != nil {
		snapshot.record.Origin = *origin
	}
	snapshot.record.Lifecycle = tenant.Lifecycle(lifecycle)
	switch {
	case value != id.String() || !snapshot.record.Lifecycle.Valid():
		return errors.New("snapshot tenant: directory record is invalid")
	case snapshot.record.Installation:
		return ErrTenantNotFound
	case snapshot.record.Lifecycle == tenant.Erasing:
		return ErrTenantErasing
	}
	if snapshot.schemaVersion, err = archiveSchemaVersion(ctx, tx); err != nil {
		return err
	}
	if err := read(snapshot); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("snapshot tenant: %w", normalizeNodeError(err))
	}
	return nil
}

// CopyTable writes table's rows of the tenant to w in COPY binary format,
// ordered by primary key, and returns how many it wrote. The filter is
// explicit: it holds for the BYPASSRLS migrator, whom RLS does not filter.
func (s *TenantSnapshot) CopyTable(ctx context.Context, table TenantTable, w io.Writer) (int64, error) {
	if !slices.ContainsFunc(s.tables, func(known TenantTable) bool { return known.Name == table.Name }) {
		return 0, errors.New("snapshot tenant: unknown table")
	}
	// COPY takes no parameters; the tenant ID is a canonical UUID literal.
	statement := "COPY (SELECT " + quotedColumns(table.Columns) + " FROM " + pgx.Identifier{table.Name}.Sanitize() +
		" WHERE tenant_id = '" + s.record.ID.String() + "'::uuid ORDER BY " + quotedColumns(table.primaryKey) + ") TO STDOUT (FORMAT binary)"
	tag, err := s.tx.Conn().PgConn().CopyTo(ctx, w, statement)
	if err != nil {
		return 0, fmt.Errorf("snapshot tenant: copy %s: %w", table.Name, normalizeNodeError(err))
	}
	return tag.RowsAffected(), nil
}

// TenantArchiveBlob is an attachment object a tenant's available blob row
// records (node_attachment_blobs): its blob ID, backend version and
// ciphertext size.
type TenantArchiveBlob struct {
	ID             []byte
	Version        string
	CiphertextSize uint64
}

// AttachmentBlobs lists the objects the tenant's available blob rows
// record, by blob ID. The objects of other states are not carried: their
// rows are being deleted or were never published.
func (s *TenantSnapshot) AttachmentBlobs(ctx context.Context) ([]TenantArchiveBlob, error) {
	rows, err := s.tx.Query(ctx, `SELECT DISTINCT blob_id, backend_version, ciphertext_size FROM node_attachment_blobs
WHERE tenant_id = $1 AND state = 'available' ORDER BY blob_id, backend_version`, s.record.ID.String())
	if err != nil {
		return nil, fmt.Errorf("snapshot tenant: attachment blobs: %w", normalizeNodeError(err))
	}
	defer rows.Close()
	var blobs []TenantArchiveBlob
	for rows.Next() {
		var blob TenantArchiveBlob
		var size int64
		if err := rows.Scan(&blob.ID, &blob.Version, &size); err != nil {
			return nil, fmt.Errorf("snapshot tenant: attachment blobs: %w", err)
		}
		if size < 0 {
			return nil, errors.New("snapshot tenant: attachment blob size is invalid")
		}
		blob.CiphertextSize = uint64(size)
		blobs = append(blobs, blob)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("snapshot tenant: attachment blobs: %w", normalizeNodeError(err))
	}
	return blobs, nil
}

// TenantRestore is an import in progress: one transaction in the new
// tenant's context (Repository.RestoreTenant).
type TenantRestore struct {
	tx     pgx.Tx
	id     tenant.ID
	tables []TenantTable
	// next is the index of the table the archive must carry next.
	next  int
	bound [][]byte
	// restorer is the owner of plainpost_restore_tenant_rows, which reads
	// a guarded table's temporary copy.
	restorer string
}

// Tables are this cell's tenant tables in TenantTables order: an archive
// carries exactly these, in this order.
func (t *TenantRestore) Tables() []TenantTable { return t.tables }

// TenantRestoreTarget is the tenant an archive restores: its directory row
// as the archive's manifest carries it, and the schema version the archive
// was written at.
type TenantRestoreTarget struct {
	ID            tenant.ID
	Origin        string
	Lifecycle     tenant.Lifecycle
	PausesAt      *time.Time
	ErasesAt      *time.Time
	SchemaVersion int
}

// ErrTenantRestoreUnknown reports an import whose COMMIT failed and whose
// outcome a fresh read could not settle: the tenant may exist. Its objects
// are kept; the operator reads the tenant before retrying.
var ErrTenantRestoreUnknown = errors.New("tenant import outcome is unknown")

// TenantSchemaVersion is the cell's migration head, read in tenant id's
// context (a ledger read; no tenant row).
func (r *Repository) TenantSchemaVersion(ctx context.Context, id tenant.ID) (int, error) {
	if r.Tenancy() != tenant.Multi || id.IsZero() {
		return 0, errors.New("tenant schema version: invalid tenant or repository")
	}
	ctx = tenant.WithID(ctx, id)
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return 0, fmt.Errorf("tenant schema version: %w", normalizeNodeError(err))
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	return archiveSchemaVersion(ctx, tx)
}

// RestoreTenant imports target in one transaction in its tenant's context:
// the directory row (plainpost_create_tenant) with its lifecycle and
// schedule, then whatever restore copies and binds, then the tenant's
// sequences. It refuses an ID with an erasure receipt (ErrTenantErased)
// before it writes anything, another schema version
// (ErrTenantSchemaVersion), an ID or origin the directory holds
// (ErrTenantExists), an erasing or unknown lifecycle, and an archive
// restore left short (ErrTenantArchiveInvalid).
//
// undo, when set, runs on any failure once restore has started, while the
// transaction (and so the new directory row, which holds back a concurrent
// import of the same ID) is still open. COMMIT runs detached from ctx's
// cancellation. A failed COMMIT is ambiguous: pg_xact_status of the
// transaction, read on another connection, settles it. "committed" returns
// the record (undo does not run); "aborted" runs undo; anything else (in
// progress, or the read failing) leaves the objects and returns
// ErrTenantRestoreUnknown.
func (r *Repository) RestoreTenant(ctx context.Context, target TenantRestoreTarget, restore func(*TenantRestore) error, undo func()) (tenant.Record, error) {
	id := target.ID
	if r.Tenancy() != tenant.Multi || id.IsZero() || restore == nil {
		return tenant.Record{}, errors.New("restore tenant: invalid tenant or repository")
	}
	if err := validCanonicalOrigin(target.Origin); err != nil {
		return tenant.Record{}, fmt.Errorf("%w: %w", ErrTenantArchiveInvalid, err)
	}
	switch target.Lifecycle {
	case tenant.Active, tenant.Paused, tenant.Suspended:
	default:
		return tenant.Record{}, fmt.Errorf("%w: lifecycle %q", ErrTenantArchiveInvalid, target.Lifecycle)
	}
	if _, erased, err := r.TenantErasure(ctx, id); err != nil {
		return tenant.Record{}, err
	} else if erased {
		return tenant.Record{}, ErrTenantErased
	}
	tables, err := r.tenantArchiveTables(ctx)
	if err != nil {
		return tenant.Record{}, err
	}
	ctx = tenant.WithID(ctx, id)
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return tenant.Record{}, fmt.Errorf("restore tenant: %w", normalizeNodeError(err))
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if err := unboundArchiveTransaction(ctx, tx); err != nil {
		return tenant.Record{}, fmt.Errorf("restore tenant: %w", normalizeNodeError(err))
	}
	version, err := archiveSchemaVersion(ctx, tx)
	if err != nil {
		return tenant.Record{}, err
	}
	if version != target.SchemaVersion {
		return tenant.Record{}, ErrTenantSchemaVersion
	}
	record := tenant.Record{ID: id, Origin: target.Origin, Lifecycle: target.Lifecycle, PausesAt: target.PausesAt, ErasesAt: target.ErasesAt}
	if err := tx.QueryRow(ctx, "SELECT plainpost_create_restored_tenant($1, $2)", id.String(), target.Origin).Scan(&record.CreatedAt); err != nil {
		return tenant.Record{}, createTenantError(err)
	}
	if target.Lifecycle != tenant.Active {
		if _, err := tx.Exec(ctx, "SELECT plainpost_set_tenant_lifecycle($1, $2)", id.String(), string(target.Lifecycle)); err != nil {
			return tenant.Record{}, fmt.Errorf("restore tenant: %w", normalizeNodeError(err))
		}
	}
	if target.PausesAt != nil || target.ErasesAt != nil {
		if _, err := tx.Exec(ctx, "SELECT plainpost_set_tenant_schedule($1, $2, $3)", id.String(), target.PausesAt, target.ErasesAt); err != nil {
			return tenant.Record{}, fmt.Errorf("restore tenant: %w", normalizeNodeError(err))
		}
	}
	restoring := &TenantRestore{tx: tx, id: id, tables: tables}
	if err := tx.QueryRow(ctx, "SELECT pg_get_userbyid(proowner)::text FROM pg_proc WHERE oid = 'plainpost_restore_tenant_rows(uuid, regclass, regclass)'::regprocedure").Scan(&restoring.restorer); err != nil {
		return tenant.Record{}, fmt.Errorf("restore tenant: %w", normalizeNodeError(err))
	}
	fail := func(err error) (tenant.Record, error) {
		if undo != nil {
			undo()
		}
		return tenant.Record{}, err
	}
	if err := restore(restoring); err != nil {
		return fail(err)
	}
	if err := restoring.finish(ctx); err != nil {
		return fail(err)
	}
	// An imported tenant arrives under a move's hold, as its source is (NL-3): nothing claims it until the
	// operator ends the move here, once its clients are pointed at this cell. Two cells never run one tenant.
	// The last write of the tenant's row: a held row does not change.
	var held string
	if err := tx.QueryRow(ctx, "SELECT plainpost_begin_tenant_move($1)", id.String()).Scan(&held); err != nil || held != "moving" {
		return fail(fmt.Errorf("restore tenant: hold the imported tenant (%s): %w", held, normalizeNodeError(err)))
	}
	// The transaction's ID settles a failed COMMIT: its status, read on
	// another connection, is the server's own record of the outcome.
	var xact string
	if err := tx.QueryRow(ctx, "SELECT pg_current_xact_id()::text").Scan(&xact); err != nil {
		return fail(fmt.Errorf("restore tenant: %w", normalizeNodeError(err)))
	}
	commit := func(ctx context.Context, tx pgx.Tx) error { return tx.Commit(ctx) }
	if r.restoreCommit != nil {
		commit = r.restoreCommit
	}
	// A request that goes away must not abandon the COMMIT mid-flight.
	commitCtx := context.WithoutCancel(ctx)
	if err := commit(commitCtx, tx); err != nil {
		switch r.restoreOutcome(commitCtx, xact) {
		case "committed":
			return record, nil
		case "aborted":
			return fail(fmt.Errorf("restore tenant: %w", normalizeNodeError(err)))
		default:
			return tenant.Record{}, fmt.Errorf("%w: %w", ErrTenantRestoreUnknown, normalizeNodeError(err))
		}
	}
	return record, nil
}

// restoreSettleTimeout bounds the read that settles a failed COMMIT.
const restoreSettleTimeout = 30 * time.Second

// restoreOutcome is pg_xact_status of the import's transaction, read on a
// pooled connection (the failed COMMIT's own is gone or broken) within
// restoreSettleTimeout: "committed", "aborted", or anything else ("in
// progress", or "" when the read fails) for an outcome not yet known.
func (r *Repository) restoreOutcome(ctx context.Context, xact string) string {
	ctx, cancel := context.WithTimeout(ctx, restoreSettleTimeout)
	defer cancel()
	var status *string
	if err := r.pool.QueryRow(ctx, "SELECT pg_xact_status($1::xid8)", xact).Scan(&status); err != nil || status == nil {
		return ""
	}
	return *status
}

// CopyTable imports one table of the archive: name and columns must be the
// next tenant table's, and data its rows in COPY binary format, rows of
// them. The rows go into a temporary table first (COPY FROM refuses a table
// under row-level security). A session that bypasses RLS (the migrator)
// refuses rows of another tenant before inserting any. Then INSERT …
// SELECT in the tenant's context, so RLS WITH CHECK proves every row's
// tenant_id for the runtime role; a table with insert guards takes its rows
// through plainpost_restore_tenant_rows instead, which inserts only the
// importing tenant's rows and which the guards admit.
func (t *TenantRestore) CopyTable(ctx context.Context, name string, columns []string, rows int64, data io.Reader) error {
	if t.next >= len(t.tables) || t.tables[t.next].Name != name || !slices.Equal(t.tables[t.next].Columns, columns) || rows < 0 {
		return fmt.Errorf("%w: table %q is not the next tenant table", ErrTenantArchiveInvalid, name)
	}
	table := t.tables[t.next]
	t.next++
	temp := fmt.Sprintf("plainpost_restore_%d", t.next)
	qualifiedTemp := "pg_temp." + temp
	if _, err := t.tx.Exec(ctx, "CREATE TEMP TABLE "+temp+" (LIKE "+pgx.Identifier{table.Name}.Sanitize()+") ON COMMIT DROP"); err != nil {
		return fmt.Errorf("restore tenant: %w", normalizeNodeError(err))
	}
	list := quotedColumns(table.Columns)
	tag, err := t.tx.Conn().PgConn().CopyFrom(ctx, data, "COPY "+qualifiedTemp+" ("+list+") FROM STDIN (FORMAT binary)")
	if err != nil {
		return fmt.Errorf("%w: copy %s: %w", ErrTenantArchiveInvalid, table.Name, err)
	}
	if tag.RowsAffected() != rows {
		return fmt.Errorf("%w: %s holds %d rows, its manifest %d", ErrTenantArchiveInvalid, table.Name, tag.RowsAffected(), rows)
	}
	var rowSecurity bool
	if err := t.tx.QueryRow(ctx, "SELECT row_security_active($1::regclass)", pgx.Identifier{table.Name}.Sanitize()).Scan(&rowSecurity); err != nil {
		return fmt.Errorf("restore tenant: %w", normalizeNodeError(err))
	}
	if !rowSecurity {
		if err := t.refuseForeignRows(ctx, table.Name, qualifiedTemp); err != nil {
			return err
		}
	}
	var inserted int64
	if table.guarded {
		var self bool
		if err := t.tx.QueryRow(ctx, "SELECT pg_has_role(current_user, $1::text, 'MEMBER')", t.restorer).Scan(&self); err != nil {
			return fmt.Errorf("restore tenant: %w", normalizeNodeError(err))
		}
		if !self {
			if _, err := t.tx.Exec(ctx, "GRANT SELECT ON TABLE "+qualifiedTemp+" TO "+pgx.Identifier{t.restorer}.Sanitize()); err != nil {
				return fmt.Errorf("restore tenant: %w", normalizeNodeError(err))
			}
		}
		if err := t.tx.QueryRow(ctx, "SELECT plainpost_restore_tenant_rows($1, $2::regclass, $3::regclass)", t.id.String(), pgx.Identifier{table.Name}.Sanitize(), qualifiedTemp).Scan(&inserted); err != nil {
			return fmt.Errorf("%w: insert %s: %w", ErrTenantArchiveInvalid, table.Name, err)
		}
	} else {
		tag, err := t.tx.Exec(ctx, "INSERT INTO "+pgx.Identifier{table.Name}.Sanitize()+" ("+list+") SELECT "+list+" FROM "+qualifiedTemp)
		if err != nil {
			return fmt.Errorf("%w: insert %s: %w", ErrTenantArchiveInvalid, table.Name, err)
		}
		inserted = tag.RowsAffected()
	}
	if inserted != rows {
		return fmt.Errorf("%w: %s inserted %d rows of %d", ErrTenantArchiveInvalid, table.Name, inserted, rows)
	}
	// Under RLS the WITH CHECK already refused any foreign row; this proves
	// the rows that were inserted again, cheaply.
	if rowSecurity {
		if err := t.refuseForeignRows(ctx, table.Name, qualifiedTemp); err != nil {
			return err
		}
	}
	if _, err := t.tx.Exec(ctx, "DROP TABLE "+qualifiedTemp); err != nil {
		return fmt.Errorf("restore tenant: %w", normalizeNodeError(err))
	}
	return nil
}

func (t *TenantRestore) refuseForeignRows(ctx context.Context, table, temp string) error {
	var foreign bool
	if err := t.tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM "+temp+" WHERE tenant_id IS DISTINCT FROM $1)", t.id.String()).Scan(&foreign); err != nil {
		return fmt.Errorf("restore tenant: %w", normalizeNodeError(err))
	}
	if foreign {
		return fmt.Errorf("%w: %s holds rows of another tenant", ErrTenantArchiveInvalid, table)
	}
	return nil
}

// BindAttachmentObject records where an archive object landed in this
// cell's store: the tenant's available blob row of blobID, whose ciphertext
// digest and size must match the bytes written, takes the store's backend
// kind and version. Objects follow every table; each binds once.
func (t *TenantRestore) BindAttachmentObject(ctx context.Context, blobID []byte, digest [32]byte, size uint64, kind, version string) error {
	if t.next != len(t.tables) {
		return fmt.Errorf("%w: an object precedes a table", ErrTenantArchiveInvalid)
	}
	if slices.ContainsFunc(t.bound, func(id []byte) bool { return bytes.Equal(id, blobID) }) {
		return fmt.Errorf("%w: an object appears twice", ErrTenantArchiveInvalid)
	}
	tag, err := t.tx.Exec(ctx, `UPDATE node_attachment_blobs SET backend_kind = $1, backend_version = $2
WHERE tenant_id = $3 AND blob_id = $4 AND state = 'available' AND ciphertext_digest = $5 AND ciphertext_size = $6`,
		kind, version, t.id.String(), blobID, digest[:], int64(size))
	if err != nil {
		return fmt.Errorf("%w: bind object: %w", ErrTenantArchiveInvalid, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: an object matches no blob row", ErrTenantArchiveInvalid)
	}
	t.bound = append(t.bound, bytes.Clone(blobID))
	return nil
}

// finish proves the archive complete: every table copied, every available
// blob row bound to an object, and every deferred constraint satisfied now,
// while undo can still run inside the transaction. Last, just before
// COMMIT (the advance holds each sequence against nextval until then), it
// moves every tenant-row sequence past the imported values.
func (t *TenantRestore) finish(ctx context.Context) error {
	if t.next != len(t.tables) {
		return fmt.Errorf("%w: the archive misses tables", ErrTenantArchiveInvalid)
	}
	bound := t.bound
	if bound == nil {
		bound = [][]byte{}
	}
	var unbound int64
	if err := t.tx.QueryRow(ctx, "SELECT count(*) FROM node_attachment_blobs WHERE tenant_id = $1 AND state = 'available' AND NOT (blob_id = ANY($2::bytea[]))", t.id.String(), bound).Scan(&unbound); err != nil {
		return fmt.Errorf("restore tenant: %w", normalizeNodeError(err))
	}
	if unbound != 0 {
		return fmt.Errorf("%w: %d blob rows have no object", ErrTenantArchiveInvalid, unbound)
	}
	if _, err := t.tx.Exec(ctx, "SET CONSTRAINTS ALL IMMEDIATE"); err != nil {
		return fmt.Errorf("%w: %w", ErrTenantArchiveInvalid, err)
	}
	// Each advance locks its sequence until COMMIT; taking the locks in
	// sequence-name order keeps two imports from deadlocking on them.
	type advance struct{ table, column, sequence string }
	var advances []advance
	for _, table := range t.tables {
		for _, serial := range table.sequences {
			advances = append(advances, advance{table: table.Name, column: serial.column, sequence: serial.sequence})
		}
	}
	slices.SortFunc(advances, func(a, b advance) int { return strings.Compare(a.sequence, b.sequence) })
	for _, next := range advances {
		if _, err := t.tx.Exec(ctx, "SELECT plainpost_advance_tenant_sequence($1, $2::regclass, $3)", t.id.String(), pgx.Identifier{next.table}.Sanitize(), next.column); err != nil {
			return fmt.Errorf("%w: sequence of %s.%s: %w", ErrTenantArchiveInvalid, next.table, next.column, err)
		}
	}
	return nil
}

// unboundArchiveTransaction lifts the statement and idle timeouts for an
// export's or import's transaction: a large tenant's copy takes long, and
// the transaction waits while objects stream.
func unboundArchiveTransaction(ctx context.Context, tx pgx.Tx) error {
	for _, statement := range []string{"SET LOCAL statement_timeout = 0", "SET LOCAL idle_in_transaction_session_timeout = 0"} {
		if _, err := tx.Exec(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

// archiveSchemaVersion is the cell's migration head, read in tx.
func archiveSchemaVersion(ctx context.Context, tx pgx.Tx) (int, error) {
	var version *int64
	if err := tx.QueryRow(ctx, "SELECT max(version) FROM node_schema_migrations").Scan(&version); err != nil {
		return 0, fmt.Errorf("tenant archive schema version: %w", normalizeNodeError(err))
	}
	if version == nil || *version <= 0 {
		return 0, errors.New("tenant archive schema version: the ledger is empty")
	}
	return int(*version), nil
}

func quotedColumns(columns []string) string {
	quoted := make([]string, len(columns))
	for index, column := range columns {
		quoted[index] = pgx.Identifier{column}.Sanitize()
	}
	return strings.Join(quoted, ", ")
}

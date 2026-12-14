package postgres

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
)

// The content backfill (P0-4 Decision 8) seals rows written before 0077 and
// reseals rows sealed under a key version other than the current one. Each
// family is walked by primary key; a batch is one READ COMMITTED transaction
// that locks only the rows it seals (FOR UPDATE SKIP LOCKED: a row a live
// writer holds is left to that writer, and a later pass if it does not seal
// it).

// backfillKey is one primary-key column after tenant_id: its value as the
// text the row key binds, and the SQL that turns that text back into the
// column's type (a %s placeholder).
type backfillKey struct{ column, text, fromText string }

// backfillColumn is one content column and its sealed twin.
type backfillColumn struct {
	field   contentseal.Field
	plain   string
	sealed  string
	cleared string // the plaintext column's value once sealed
	// segmented columns (node_drafts.rfc5322) are sealed in segments and
	// record their plaintext size in rfc5322_bytes.
	segmented bool
}

type backfillFamily struct {
	table   string
	keys    []backfillKey
	columns []backfillColumn
}

var (
	accountKey = backfillKey{"account_id", "account_id::text", "%s::uuid"}
	textKey    = func(column string) backfillKey { return backfillKey{column, column, "%s"} }
)

// backfillFamilies are the 0077 content columns (Decision 4). Each row key
// is the one the repository's writers bind (content.go).
var backfillFamilies = map[contentseal.Family]backfillFamily{
	contentseal.FamilyMessageBodies: {"node_message_bodies", []backfillKey{accountKey, textKey("message_id")}, []backfillColumn{
		{contentseal.BodyText, "body", "body_sealed", "''", false},
		{contentseal.BodyHTML, "html_body", "html_body_sealed", "NULL", false},
		// Never written in plaintext; listed so a key rotation reseals them.
		{contentseal.ListUnsubscribe, "list_unsubscribe", "list_unsubscribe_sealed", "NULL", false},
		{contentseal.ListUnsubscribePost, "list_unsubscribe_post", "list_unsubscribe_post_sealed", "NULL", false},
	}},
	contentseal.FamilyDrafts: {"node_drafts", []backfillKey{accountKey, textKey("id")}, []backfillColumn{
		{contentseal.DraftBody, "body", "body_sealed", "''", false},
		{contentseal.DraftMarkdown, "markdown_body", "markdown_body_sealed", "NULL", false},
		{contentseal.DraftRFC5322, "rfc5322", "rfc5322_sealed", "''::bytea", true},
	}},
	contentseal.FamilyDraftUploadChunks: {"node_draft_upload_chunks", []backfillKey{
		accountKey, {"digest", "encode(digest,'hex')", "decode(%s,'hex')"}, {"total_bytes", "total_bytes::text", "%s::bigint"}, {"chunk_index", "chunk_index::text", "%s::integer"},
	}, []backfillColumn{{contentseal.DraftUploadChunk, "content", "content_sealed", "''::bytea", false}}},
	contentseal.FamilyOperations: {"node_operations", []backfillKey{accountKey, textKey("id")}, []backfillColumn{
		{contentseal.OperationCanonical, "canonical_bytes", "canonical_sealed", "NULL", false},
	}},
	contentseal.FamilyUserRecords: {"node_user_records", []backfillKey{accountKey, textKey("kind"), textKey("record_id")}, []backfillColumn{
		{contentseal.UserRecordPayload, "payload", "payload_sealed", "NULL", false},
	}},
	// Sealed from the first write; listed so a key rotation reseals them.
	contentseal.FamilyTenantRecords: {"node_tenant_records", []backfillKey{textKey("kind"), textKey("record_id")}, []backfillColumn{
		{contentseal.TenantRecordPayload, "payload", "payload_sealed", "NULL", false},
	}},
	// Sealed from the first write; listed so a key rotation reseals them.
	contentseal.FamilyConversationObjects: {"node_conversation_objects", []backfillKey{
		accountKey, {"scope_id", "encode(scope_id,'hex')", "decode(%s,'hex')"}, textKey("object_id"),
	}, []backfillColumn{{contentseal.ConversationObjectPayload, "payload", "payload_sealed", "NULL", false}}},
	contentseal.FamilyNotificationEvents: {"node_notification_events", []backfillKey{accountKey, textKey("event_id")}, []backfillColumn{
		{contentseal.NotificationPreview, "preview", "preview_sealed", "''", false},
	}},
}

// pending is the SQL test of a row the backfill still has to seal: a
// non-empty plaintext column, or an envelope whose key version (bytes 2–9;
// a segmented value's first segment, as every write reseals all segments)
// is not versionParam.
func (f backfillFamily) pending(versionParam string) string {
	var conditions []string
	for _, column := range f.columns {
		conditions = append(conditions,
			"COALESCE(octet_length("+column.plain+"),0)>0",
			"("+column.sealed+" IS NOT NULL AND substring("+column.sealed+" from 2 for 8)<>"+versionParam+")")
	}
	return "(" + strings.Join(conditions, " OR ") + ")"
}

func (f backfillFamily) keyColumns() string {
	columns := make([]string, len(f.keys))
	for i, key := range f.keys {
		columns[i] = key.column
	}
	return strings.Join(columns, ",")
}

func (f backfillFamily) keyTexts() string {
	texts := make([]string, len(f.keys))
	for i, key := range f.keys {
		texts[i] = key.text
	}
	return strings.Join(texts, ",")
}

// keyParams converts the text parameters $first, $first+1, … (or the
// expressions from names) back into the key columns' types.
func (f backfillFamily) keyParams(names []string) string {
	params := make([]string, len(f.keys))
	for i, key := range f.keys {
		params[i] = fmt.Sprintf(key.fromText, names[i])
	}
	return strings.Join(params, ",")
}

func numberedParams(first, n int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = "$" + strconv.Itoa(first+i)
	}
	return names
}

// backfillVersion is the key version as the envelope header stores it.
func backfillVersion(version uint64) []byte { return binary.BigEndian.AppendUint64(nil, version) }

// backfillRow is one locked row of a batch.
type backfillRow struct {
	key    []string
	plain  [][]byte
	sealed [][]byte
	size   *int64 // node_drafts.rfc5322_bytes
}

// SealContentBatch implements contentseal.BackfillStore for the context's
// tenant. See that interface for the contract.
func (r *Repository) SealContentBatch(ctx context.Context, family contentseal.Family, after []byte, limit int, maxBytes int64) (next []byte, sealed int, done bool, err error) {
	f, ok := backfillFamilies[family]
	if r == nil || r.pool == nil || !ok || limit < 1 || maxBytes < 1 {
		return nil, 0, false, errors.New("content backfill batch is invalid")
	}
	cursor, err := contentseal.DecodeCursor(after, len(f.keys))
	if err != nil {
		return nil, 0, false, err
	}
	id, err := r.TenantOf(ctx)
	if err != nil {
		return nil, 0, false, err
	}
	// The key is looked up before the transaction, so an unwrap holds no lock.
	version, err := r.ContentSealer().CurrentVersion(ctx)
	if err != nil {
		return nil, 0, false, err
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, 0, false, normalizeNodeError(err)
	}
	defer tx.Rollback(ctx)
	next, sealed, done, skipped, err := r.sealContentBatchTx(ctx, tx, f, family, id.String(), cursor, version, limit, maxBytes)
	if err != nil {
		return nil, 0, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, 0, false, normalizeNodeError(err)
	}
	if len(skipped) > 0 {
		return next, sealed, done, &contentseal.SkippedRows{Family: family, Keys: skipped}
	}
	return next, sealed, done, nil
}

func (r *Repository) sealContentBatchTx(ctx context.Context, tx pgx.Tx, f backfillFamily, family contentseal.Family, tenantID string, cursor [][]byte, version uint64, limit int, maxBytes int64) (next []byte, sealed int, done bool, skipped [][]byte, err error) {
	if family == contentseal.FamilyDraftUploadChunks && cursor == nil {
		// Expired uploads go first, with their chunks (Decision 8); on main
		// only the account's next upload deletes them.
		if _, err := tx.Exec(ctx, "DELETE FROM node_draft_uploads WHERE tenant_id=$1::uuid AND expires_at<=now()", tenantID); err != nil {
			return nil, 0, false, nil, normalizeNodeError(err)
		}
	}
	// Pick the batch without locking: up to limit pending rows after the
	// cursor, cut where the plaintext would pass maxBytes (one row at least).
	var sizeTerms []string
	for _, column := range f.columns {
		sizeTerms = append(sizeTerms, "COALESCE(octet_length("+column.plain+"),0)", "COALESCE(octet_length("+column.sealed+"),0)")
	}
	args := []any{tenantID, backfillVersion(version), limit}
	where := "tenant_id=$1::uuid AND " + f.pending("$2")
	if cursor != nil {
		where += " AND (tenant_id," + f.keyColumns() + ")>($1::uuid," + f.keyParams(numberedParams(4, len(f.keys))) + ")"
		for _, part := range cursor {
			args = append(args, string(part))
		}
	}
	rows, err := tx.Query(ctx, "SELECT "+f.keyTexts()+",("+strings.Join(sizeTerms, "+")+")::bigint FROM "+f.table+" WHERE "+where+" ORDER BY tenant_id,"+f.keyColumns()+" LIMIT $3", args...)
	if err != nil {
		return nil, 0, false, nil, normalizeNodeError(err)
	}
	var batch [][]string
	visited, capped := 0, false
	var total int64
	for rows.Next() {
		key := make([]string, len(f.keys))
		var size int64
		targets := make([]any, 0, len(key)+1)
		for i := range key {
			targets = append(targets, &key[i])
		}
		if err := rows.Scan(append(targets, &size)...); err != nil {
			rows.Close()
			return nil, 0, false, nil, normalizeNodeError(err)
		}
		visited++
		if capped {
			continue
		}
		if len(batch) > 0 && total+size > maxBytes {
			capped = true
			continue
		}
		batch, total = append(batch, key), total+size
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, 0, false, nil, normalizeNodeError(err)
	}
	done = visited < limit && !capped
	if len(batch) == 0 {
		return contentseal.EncodeCursor(cursor...), 0, done, nil, nil
	}
	last := batch[len(batch)-1]
	next = contentseal.EncodeCursor(stringParts(last)...)

	locked, err := r.lockBackfillRows(ctx, tx, f, tenantID, version, batch)
	if err != nil {
		return nil, 0, false, nil, err
	}
	defer func() {
		for _, row := range locked {
			for _, value := range row.plain {
				clear(value)
			}
		}
	}()
	if r.contentBackfillHook != nil {
		var plaintext int64
		for _, row := range locked {
			plaintext += backfillPlaintextBytes(f, row, version)
		}
		r.contentBackfillHook(ctx, family, len(locked), plaintext)
	}
	for _, row := range locked {
		changed, err := r.sealBackfillRow(ctx, tx, f, tenantID, version, row)
		if errors.Is(err, contentseal.ErrCorrupt) || isBackfillRowRefused(err) {
			skipped = append(skipped, contentseal.EncodeCursor(stringParts(row.key)...))
			continue
		}
		if err != nil {
			return nil, 0, false, nil, err
		}
		if changed {
			sealed++
		}
	}
	return next, sealed, done, skipped, nil
}

// lockBackfillRows locks and reads the batch's rows that are still pending,
// skipping any a live writer holds.
func (r *Repository) lockBackfillRows(ctx context.Context, tx pgx.Tx, f backfillFamily, tenantID string, version uint64, batch [][]string) ([]backfillRow, error) {
	args := []any{tenantID, backfillVersion(version)}
	names := make([]string, len(f.keys))
	for i := range f.keys {
		values := make([]string, len(batch))
		for j, key := range batch {
			values[j] = key[i]
		}
		args = append(args, values)
		names[i] = "k" + strconv.Itoa(i)
	}
	unnest := make([]string, len(f.keys))
	for i := range f.keys {
		unnest[i] = "$" + strconv.Itoa(3+i) + "::text[]"
	}
	var columns []string
	for _, column := range f.columns {
		columns = append(columns, column.plain, column.sealed)
	}
	if f.table == "node_drafts" {
		columns = append(columns, "rfc5322_bytes")
	}
	query := "SELECT " + f.keyTexts() + "," + strings.Join(columns, ",") + " FROM " + f.table +
		" WHERE tenant_id=$1::uuid AND (" + f.keyColumns() + ") IN (SELECT " + f.keyParams(names) + " FROM unnest(" + strings.Join(unnest, ",") + ") AS batch(" + strings.Join(names, ",") + "))" +
		" AND " + f.pending("$2") + " ORDER BY " + f.keyColumns() + " FOR UPDATE SKIP LOCKED"
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer rows.Close()
	var locked []backfillRow
	for rows.Next() {
		row := backfillRow{key: make([]string, len(f.keys)), plain: make([][]byte, len(f.columns)), sealed: make([][]byte, len(f.columns))}
		targets := make([]any, 0, len(f.keys)+2*len(f.columns)+1)
		for i := range row.key {
			targets = append(targets, &row.key[i])
		}
		for i := range f.columns {
			targets = append(targets, &row.plain[i], &row.sealed[i])
		}
		if f.table == "node_drafts" {
			targets = append(targets, &row.size)
		}
		if err := rows.Scan(targets...); err != nil {
			return nil, normalizeNodeError(err)
		}
		locked = append(locked, row)
	}
	if err := rows.Err(); err != nil {
		return nil, normalizeNodeError(err)
	}
	return locked, nil
}

// sealBackfillRow seals a row's plaintext columns and reseals its envelopes
// under another version, in a savepoint. It reports whether it wrote. A
// value that does not open is contentseal.ErrCorrupt and the row is left.
func (r *Repository) sealBackfillRow(ctx context.Context, tx pgx.Tx, f backfillFamily, tenantID string, version uint64, row backfillRow) (bool, error) {
	sealer := r.ContentSealer()
	rowKey := contentseal.Row(row.key...)
	var sets []string
	args := []any{tenantID}
	for _, part := range row.key {
		args = append(args, part)
	}
	for i, column := range f.columns {
		plain, envelope := row.plain[i], row.sealed[i]
		var plaintext []byte
		switch {
		case len(plain) > 0 && envelope != nil:
			// The 0077 checks forbid both; the row is not ours to guess.
			return false, contentseal.ErrCorrupt
		case len(plain) > 0:
			plaintext = plain
		case envelope != nil:
			current, err := contentseal.Version(envelope)
			if err != nil {
				return false, err
			}
			if current == version {
				continue
			}
			if plaintext, err = openBackfillValue(ctx, sealer, column, rowKey, envelope, row.size); err != nil {
				return false, err
			}
			defer clear(plaintext)
		default:
			continue
		}
		var resealed []byte
		var err error
		if column.segmented {
			resealed, err = sealer.SealSegmented(ctx, column.field, rowKey, plaintext)
		} else {
			resealed, err = sealer.Seal(ctx, column.field, rowKey, plaintext)
		}
		if err != nil {
			return false, err
		}
		args = append(args, resealed)
		sets = append(sets, column.plain+"="+column.cleared, column.sealed+"=$"+strconv.Itoa(len(args)))
		if column.segmented {
			args = append(args, int64(len(plaintext)))
			sets = append(sets, "rfc5322_bytes=$"+strconv.Itoa(len(args)))
		}
	}
	if len(sets) == 0 {
		return false, nil
	}
	conditions := make([]string, len(f.keys))
	for i, key := range f.keys {
		conditions[i] = key.column + "=" + fmt.Sprintf(key.fromText, "$"+strconv.Itoa(2+i))
	}
	savepoint, err := tx.Begin(ctx)
	if err != nil {
		return false, normalizeNodeError(err)
	}
	if _, err := savepoint.Exec(ctx, "UPDATE "+f.table+" SET "+strings.Join(sets, ",")+" WHERE tenant_id=$1::uuid AND "+strings.Join(conditions, " AND "), args...); err != nil {
		_ = savepoint.Rollback(ctx)
		return false, err
	}
	if err := savepoint.Commit(ctx); err != nil {
		return false, normalizeNodeError(err)
	}
	return true, nil
}

func openBackfillValue(ctx context.Context, sealer *contentseal.Sealer, column backfillColumn, row contentseal.RowKey, envelope []byte, size *int64) ([]byte, error) {
	if !column.segmented {
		return sealer.Open(ctx, column.field, row, envelope)
	}
	if size == nil || *size < 1 {
		return nil, contentseal.ErrCorrupt
	}
	n := contentseal.SegmentCount(*size)
	opened, err := sealer.OpenSegments(ctx, column.field, row, envelope, 0, n, n)
	if err != nil {
		return nil, err
	}
	if int64(len(opened)) != *size {
		clear(opened)
		return nil, contentseal.ErrCorrupt
	}
	return opened, nil
}

// backfillPlaintextBytes is the plaintext a row's (re)sealing handles.
func backfillPlaintextBytes(f backfillFamily, row backfillRow, version uint64) int64 {
	var total int64
	for i, column := range f.columns {
		if len(row.plain[i]) > 0 {
			total += int64(len(row.plain[i]))
			continue
		}
		envelope := row.sealed[i]
		if v, err := contentseal.Version(envelope); envelope == nil || (err == nil && v == version) {
			continue
		}
		segments := 1
		if column.segmented && row.size != nil {
			segments = contentseal.SegmentCount(*row.size)
		}
		total += max(0, int64(len(envelope)-segments*contentseal.Overhead))
	}
	return total
}

// isBackfillRowRefused reports an update the database refused for its data
// or a constraint: that row is skipped, not the batch.
func isBackfillRowRefused(err error) bool {
	var pgError *pgconn.PgError
	return errors.As(err, &pgError) && (strings.HasPrefix(pgError.Code, "22") || strings.HasPrefix(pgError.Code, "23") || pgError.Code == "54000")
}

func stringParts(values []string) [][]byte {
	parts := make([][]byte, len(values))
	for i, value := range values {
		parts[i] = []byte(value)
	}
	return parts
}

// PendingContentSeal counts the tenant's content rows a backfill under
// version would still select: unsealed non-empty rows and rows sealed under
// another version. operations status prints it.
func (r *Repository) PendingContentSeal(ctx context.Context, version uint64) (int64, error) {
	if r == nil || r.pool == nil || version == 0 {
		return 0, errors.New("content seal count is invalid")
	}
	id, err := r.TenantOf(ctx)
	if err != nil {
		return 0, err
	}
	var counts []string
	for _, family := range contentseal.Families {
		f := backfillFamilies[family]
		counts = append(counts, "(SELECT count(*) FROM "+f.table+" WHERE tenant_id=$1::uuid AND "+f.pending("$2")+")")
	}
	var pending int64
	if err := r.pool.QueryRow(ctx, "SELECT "+strings.Join(counts, "+"), id.String(), backfillVersion(version)).Scan(&pending); err != nil {
		return 0, normalizeNodeError(err)
	}
	return pending, nil
}

// ContentSealComplete reports whether the tenant's backfill completed a pass
// under version (node_content_seal_state).
func (r *Repository) ContentSealComplete(ctx context.Context, version uint64) (bool, error) {
	if r == nil || r.pool == nil || version == 0 {
		return false, errors.New("content seal state read is invalid")
	}
	var complete bool
	if err := r.pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM node_content_seal_state WHERE key_version=$1)", version).Scan(&complete); err != nil {
		return false, normalizeNodeError(err)
	}
	return complete, nil
}

// MarkContentSealComplete records that every content row of the tenant is
// sealed under version; a later activation's backfill returns at once.
func (r *Repository) MarkContentSealComplete(ctx context.Context, version uint64) error {
	if r == nil || r.pool == nil || version == 0 {
		return errors.New("content seal state write is invalid")
	}
	_, err := r.pool.Exec(ctx, "INSERT INTO node_content_seal_state(key_version) VALUES($1) ON CONFLICT (tenant_id) DO UPDATE SET key_version=EXCLUDED.key_version, completed_at=clock_timestamp()", version)
	return normalizeNodeError(err)
}

var _ contentseal.BackfillStore = (*Repository)(nil)

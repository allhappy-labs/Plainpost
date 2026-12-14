package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Draft upload bounds (0067). The client API checks the same rules on the wire; the
// repository checks them again so no caller can store an unaligned or oversized chunk.
const (
	// DraftUploadChunkBytes is the one chunk size: chunk i covers bytes [i*512 KiB,
	// min((i+1)*512 KiB, total)).
	DraftUploadChunkBytes = 512 << 10
	// DraftUploadLifetime is how long an upload, complete or not, can be used: from its
	// first chunk, and again from its completion and from each read of it (0068), so a
	// resumed upload outlives the save that names it.
	DraftUploadLifetime = 24 * time.Hour
	// MaxPendingDraftUploadBytes bounds the declared bytes of an account's unexpired
	// uploads: four largest drafts and change. A save of an upload's bytes deletes it
	// (SaveDraft), and uploads a stored draft already holds are evicted first when a new
	// one needs room (a replayed save reads the draft instead), so the bound is reached
	// only by uploads no save has used.
	MaxPendingDraftUploadBytes = 160 << 20
)

var (
	// ErrDraftUploadQuota is a new upload that would take the account's unexpired uploads
	// above MaxPendingDraftUploadBytes. It is a conflict: retrying the same request cannot
	// succeed until earlier uploads expire or are used.
	ErrDraftUploadQuota = fmt.Errorf("%w: draft uploads exceed the account's pending bound", mail.ErrConflict)
	// ErrDraftUploadDigestMismatch is a completed set of chunks whose bytes do not hash to
	// the upload's digest. The upload is gone when this is returned.
	ErrDraftUploadDigestMismatch = fmt.Errorf("%w: draft upload bytes do not match their digest", mail.ErrConflict)
	// ErrDraftUploadChunkConflict is a chunk whose bytes differ from the chunk already
	// stored at its offset.
	ErrDraftUploadChunkConflict = fmt.Errorf("%w: draft upload chunk differs from the stored chunk", mail.ErrConflict)
)

// DraftUploadKey names one upload of an account: the SHA-256 and exact size of the RFC
// 5322 bytes it promises.
type DraftUploadKey struct {
	Digest     [sha256.Size]byte
	TotalBytes int64
}

func (key DraftUploadKey) valid() bool {
	return key.TotalBytes >= 1 && key.TotalBytes <= mail.MaxDraftRFC5322Bytes && key.Digest != [sha256.Size]byte{}
}

func (key DraftUploadKey) chunkCount() int {
	return int((key.TotalBytes + DraftUploadChunkBytes - 1) / DraftUploadChunkBytes)
}

func (key DraftUploadKey) chunkLength(index int) int64 {
	return min(DraftUploadChunkBytes, key.TotalBytes-int64(index)*DraftUploadChunkBytes)
}

// DraftUploadReceived reports an upload's contiguous received prefix: the bytes from
// offset 0 up to the first missing chunk. It equals key.TotalBytes only for a completed
// upload, whose bytes are all present and hash to its digest. An unknown or expired
// upload has received nothing. Reading an unexpired upload moves its expiry to
// DraftUploadLifetime from now: a client resuming it, or about to name it in a save, is
// still using it.
func (r *Repository) DraftUploadReceived(ctx context.Context, account identity.AccountID, key DraftUploadKey, now time.Time) (int64, error) {
	if r == nil || r.pool == nil || ctx == nil || account.IsZero() || !key.valid() || now.IsZero() {
		return 0, mail.ErrConflict
	}
	var received int64
	err := r.transact(ctx, func(tx pgx.Tx) error {
		var err error
		received, err = draftUploadReceived(ctx, tx, account, key, now)
		return err
	})
	if err != nil {
		return 0, normalizeNodeError(err)
	}
	return received, nil
}

// PutDraftUploadChunk stores the chunk at offset (a multiple of DraftUploadChunkBytes,
// exactly DraftUploadChunkBytes long unless it is the content's last) and reports the
// contiguous received prefix afterwards. Chunks may arrive in any order. Re-sending a
// stored chunk with the same bytes is a no-op success, also once the upload is complete;
// different bytes are ErrDraftUploadChunkConflict. The chunk that makes the content whole
// completes the upload when the bytes hash to its digest, and otherwise deletes it and
// returns ErrDraftUploadDigestMismatch. Every write first deletes the account's expired
// uploads; creating an upload may evict uploads stored drafts already hold, and fails
// with ErrDraftUploadQuota when the account's pending bound still has no room.
func (r *Repository) PutDraftUploadChunk(ctx context.Context, account identity.AccountID, key DraftUploadKey, offset int64, chunk []byte, now time.Time) (int64, error) {
	if r == nil || r.pool == nil || ctx == nil || account.IsZero() || !key.valid() || now.IsZero() || offset < 0 || offset%DraftUploadChunkBytes != 0 || offset >= key.TotalBytes {
		return 0, mail.ErrConflict
	}
	index := int(offset / DraftUploadChunkBytes)
	if int64(len(chunk)) != key.chunkLength(index) {
		return 0, mail.ErrConflict
	}
	now = now.UTC()
	chunkRow := draftUploadChunkRow(account.String(), key, index)
	// Sealed before the transaction, so a key lookup holds no row lock.
	sealed, err := r.sealBytes(ctx, contentseal.DraftUploadChunk, chunkRow, chunk)
	if err != nil {
		return 0, err
	}
	var received int64
	var mismatch bool
	err = r.transact(ctx, func(tx pgx.Tx) error {
		received, mismatch = 0, false
		if _, err := tx.Exec(ctx, "DELETE FROM node_draft_uploads WHERE account_id=$1 AND expires_at<=$2", account.String(), now); err != nil {
			return err
		}
		var completed *time.Time
		err := tx.QueryRow(ctx, "SELECT completed_at FROM node_draft_uploads WHERE account_id=$1 AND digest=$2 AND total_bytes=$3 FOR UPDATE", account.String(), key.Digest[:], key.TotalBytes).Scan(&completed)
		if errors.Is(err, pgx.ErrNoRows) {
			if err := reserveDraftUpload(ctx, tx, account, key); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "INSERT INTO node_draft_uploads(account_id,digest,total_bytes,created_at,expires_at) VALUES($1,$2,$3,$4,$5)", account.String(), key.Digest[:], key.TotalBytes, now, now.Add(DraftUploadLifetime)); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		var stored, storedSealed []byte
		err = tx.QueryRow(ctx, "SELECT content, content_sealed FROM node_draft_upload_chunks WHERE account_id=$1 AND digest=$2 AND total_bytes=$3 AND chunk_index=$4", account.String(), key.Digest[:], key.TotalBytes, index).Scan(&stored, &storedSealed)
		switch {
		case err == nil:
			if stored, err = r.openBytes(ctx, contentseal.DraftUploadChunk, chunkRow, stored, storedSealed); err != nil {
				return err
			}
			if !bytes.Equal(stored, chunk) {
				return ErrDraftUploadChunkConflict
			}
		case errors.Is(err, pgx.ErrNoRows):
			if completed != nil {
				// A complete upload holds every chunk; a missing one is corrupt state.
				return mail.ErrConflict
			}
			if _, err := tx.Exec(ctx, "INSERT INTO node_draft_upload_chunks(account_id,digest,total_bytes,chunk_index,content,content_sealed) VALUES($1,$2,$3,$4,''::bytea,$5)", account.String(), key.Digest[:], key.TotalBytes, index, sealed); err != nil {
				return err
			}
		default:
			return err
		}
		if completed == nil {
			var whole bool
			if whole, mismatch, err = r.completeDraftUpload(ctx, tx, account, key, now); err != nil || mismatch {
				// A mismatch commits the upload's deletion and then reports it.
				return err
			}
			if !whole {
				received, err = draftUploadPrefix(ctx, tx, account, key)
				return err
			}
		}
		received = key.TotalBytes
		return nil
	})
	if err != nil {
		return 0, normalizeNodeError(err)
	}
	if mismatch {
		return 0, ErrDraftUploadDigestMismatch
	}
	return received, nil
}

// ReadDraftUploadContent returns the exact bytes a referenced save_draft names: those of
// the account's completed, unexpired upload with this digest and size (whose expiry the
// read moves to DraftUploadLifetime from now), else those of a stored draft of the account
// whose content has that digest and size, which covers a replayed save once its upload was
// used, evicted or expired. Anything else is mail.ErrNotFound.
func (r *Repository) ReadDraftUploadContent(ctx context.Context, account identity.AccountID, digest [sha256.Size]byte, totalBytes int64, now time.Time) ([]byte, error) {
	key := DraftUploadKey{Digest: digest, TotalBytes: totalBytes}
	if r == nil || r.pool == nil || ctx == nil || account.IsZero() || !key.valid() || now.IsZero() {
		return nil, mail.ErrConflict
	}
	var content []byte
	err := r.transact(ctx, func(tx pgx.Tx) error {
		content = nil
		complete, err := touchDraftUpload(ctx, tx, account, key, now)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if complete {
			content, err = r.assembleDraftUpload(ctx, tx, account, key)
			return err
		}
		var id string
		var sealed []byte
		var size *int64
		err = tx.QueryRow(ctx, "SELECT id, rfc5322, rfc5322_sealed, rfc5322_bytes FROM node_drafts WHERE account_id=$1 AND content_digest=$2 AND "+draftContentBytesSQL+"=$3 LIMIT 1", account.String(), digest[:], totalBytes).Scan(&id, &content, &sealed, &size)
		if errors.Is(err, pgx.ErrNoRows) {
			return mail.ErrNotFound
		}
		if err != nil {
			return err
		}
		content, err = r.openDraftContent(ctx, draftRow(account.String(), id), content, sealed, size)
		return err
	})
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	if int64(len(content)) != totalBytes || sha256.Sum256(content) != digest {
		return nil, mail.ErrConflict
	}
	return content, nil
}

// reserveDraftUpload makes room for a new upload of key within the account's pending
// bound, evicting uploads whose content a stored draft of the account already holds.
func reserveDraftUpload(ctx context.Context, tx pgx.Tx, account identity.AccountID, key DraftUploadKey) error {
	const pending = "SELECT COALESCE(sum(total_bytes),0) FROM node_draft_uploads WHERE account_id=$1"
	var used int64
	if err := tx.QueryRow(ctx, pending, account.String()).Scan(&used); err != nil {
		return err
	}
	if used+key.TotalBytes <= MaxPendingDraftUploadBytes {
		return nil
	}
	if _, err := tx.Exec(ctx, `DELETE FROM node_draft_uploads AS upload WHERE upload.account_id=$1 AND EXISTS (
		SELECT 1 FROM node_drafts WHERE node_drafts.account_id=upload.account_id AND node_drafts.content_digest=upload.digest AND `+draftContentBytesSQL+`=upload.total_bytes)`, account.String()); err != nil {
		return err
	}
	if err := tx.QueryRow(ctx, pending, account.String()).Scan(&used); err != nil {
		return err
	}
	if used+key.TotalBytes > MaxPendingDraftUploadBytes {
		return ErrDraftUploadQuota
	}
	return nil
}

// completeDraftUpload completes an upload whose every chunk is present: it hashes the
// chunks in order and sets completed_at when they match the digest, or deletes the upload
// (mismatch) when they do not. whole is false while a chunk is still missing.
func (r *Repository) completeDraftUpload(ctx context.Context, tx pgx.Tx, account identity.AccountID, key DraftUploadKey, now time.Time) (whole, mismatch bool, err error) {
	var count int
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM node_draft_upload_chunks WHERE account_id=$1 AND digest=$2 AND total_bytes=$3", account.String(), key.Digest[:], key.TotalBytes).Scan(&count); err != nil {
		return false, false, err
	}
	if count != key.chunkCount() {
		return false, false, nil
	}
	// The digest is of the opened bytes, read and opened one chunk at a
	// time so at most one chunk is held.
	hash := sha256.New()
	var total int64
	for index := range key.chunkCount() {
		content, err := r.readDraftUploadChunk(ctx, tx, account, key, index)
		if err != nil {
			return false, false, err
		}
		total += int64(len(content))
		hash.Write(content)
	}
	if total != key.TotalBytes || !bytes.Equal(hash.Sum(nil), key.Digest[:]) {
		_, err := tx.Exec(ctx, "DELETE FROM node_draft_uploads WHERE account_id=$1 AND digest=$2 AND total_bytes=$3", account.String(), key.Digest[:], key.TotalBytes)
		return true, err == nil, err
	}
	_, err = tx.Exec(ctx, "UPDATE node_draft_uploads SET completed_at=$4, expires_at=GREATEST(expires_at,$5) WHERE account_id=$1 AND digest=$2 AND total_bytes=$3", account.String(), key.Digest[:], key.TotalBytes, now, now.Add(DraftUploadLifetime))
	return true, false, err
}

// touchDraftUpload reports whether the unexpired upload of key is complete and moves its
// expiry to DraftUploadLifetime from now (never earlier). An unknown or expired upload is
// pgx.ErrNoRows.
func touchDraftUpload(ctx context.Context, tx pgx.Tx, account identity.AccountID, key DraftUploadKey, now time.Time) (bool, error) {
	var complete bool
	now = now.UTC()
	err := tx.QueryRow(ctx, "UPDATE node_draft_uploads SET expires_at=GREATEST(expires_at,$5) WHERE account_id=$1 AND digest=$2 AND total_bytes=$3 AND expires_at>$4 RETURNING completed_at IS NOT NULL", account.String(), key.Digest[:], key.TotalBytes, now, now.Add(DraftUploadLifetime)).Scan(&complete)
	return complete, err
}

// deleteUsedDraftUploadTx deletes the account's upload of content, which a save has just
// stored: a replay of that save reads the stored draft, so the upload no longer counts
// against MaxPendingDraftUploadBytes.
func deleteUsedDraftUploadTx(ctx context.Context, tx pgx.Tx, account identity.AccountID, content, digest []byte) error {
	if len(content) == 0 || len(digest) != sha256.Size {
		return nil
	}
	_, err := tx.Exec(ctx, "DELETE FROM node_draft_uploads WHERE account_id=$1 AND digest=$2 AND total_bytes=$3", account.String(), digest, int64(len(content)))
	return err
}

func draftUploadReceived(ctx context.Context, tx pgx.Tx, account identity.AccountID, key DraftUploadKey, now time.Time) (int64, error) {
	complete, err := touchDraftUpload(ctx, tx, account, key, now)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if complete {
		return key.TotalBytes, nil
	}
	return draftUploadPrefix(ctx, tx, account, key)
}

// draftUploadPrefix is the length of an incomplete upload's contiguous chunks from 0.
func draftUploadPrefix(ctx context.Context, tx pgx.Tx, account identity.AccountID, key DraftUploadKey) (int64, error) {
	rows, err := tx.Query(ctx, "SELECT chunk_index FROM node_draft_upload_chunks WHERE account_id=$1 AND digest=$2 AND total_bytes=$3 ORDER BY chunk_index", account.String(), key.Digest[:], key.TotalBytes)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	next := 0
	for rows.Next() {
		var index int
		if err := rows.Scan(&index); err != nil {
			return 0, err
		}
		if index != next {
			break
		}
		next++
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if next == key.chunkCount() {
		// Every chunk without completion cannot be committed state; report it short so
		// the client re-sends the last chunk, which completes or deletes the upload.
		next--
	}
	return min(int64(next)*DraftUploadChunkBytes, key.TotalBytes), nil
}

func (r *Repository) assembleDraftUpload(ctx context.Context, tx pgx.Tx, account identity.AccountID, key DraftUploadKey) ([]byte, error) {
	var count int
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM node_draft_upload_chunks WHERE account_id=$1 AND digest=$2 AND total_bytes=$3", account.String(), key.Digest[:], key.TotalBytes).Scan(&count); err != nil {
		return nil, err
	}
	if count != key.chunkCount() {
		return nil, mail.ErrConflict
	}
	// One chunk is read and opened at a time, so beside the assembled
	// content at most one chunk is held.
	content := make([]byte, 0, key.TotalBytes)
	for index := range key.chunkCount() {
		chunk, err := r.readDraftUploadChunk(ctx, tx, account, key, index)
		if err != nil {
			return nil, err
		}
		if int64(len(chunk)) != key.chunkLength(index) {
			return nil, mail.ErrConflict
		}
		content = append(content, chunk...)
	}
	return content, nil
}

// readDraftUploadChunk reads and opens one stored chunk: plaintext content (a
// row written before 0077) or ” beside its envelope. A missing chunk is
// mail.ErrConflict.
func (r *Repository) readDraftUploadChunk(ctx context.Context, tx pgx.Tx, account identity.AccountID, key DraftUploadKey, index int) ([]byte, error) {
	var content, sealed []byte
	err := tx.QueryRow(ctx, "SELECT content, content_sealed FROM node_draft_upload_chunks WHERE account_id=$1 AND digest=$2 AND total_bytes=$3 AND chunk_index=$4", account.String(), key.Digest[:], key.TotalBytes, index).Scan(&content, &sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, mail.ErrConflict
	}
	if err != nil {
		return nil, err
	}
	return r.openBytes(ctx, contentseal.DraftUploadChunk, draftUploadChunkRow(account.String(), key, index), content, sealed)
}

// DraftContentRange is one byte range of a stored draft's RFC 5322 content with the draft
// state a held-draft chunk read checks, read without loading the whole content.
type DraftContentRange struct {
	Revision       uint64
	LogicalMailbox []byte
	SyncState      mail.DraftSyncState
	Deleted        bool
	TotalBytes     int64
	Chunk          []byte
}

// ReadDraftContentRange reads length bytes of a draft's RFC 5322 content from offset
// (shorter at the end), with its revision and state. A missing draft is mail.ErrNotFound.
func (r *Repository) ReadDraftContentRange(ctx context.Context, account identity.AccountID, id mail.DraftID, offset, length int64) (DraftContentRange, error) {
	if r == nil || r.pool == nil || ctx == nil || account.IsZero() || id.Validate() != nil || offset < 0 || length < 1 || length > DraftUploadChunkBytes {
		return DraftContentRange{}, mail.ErrConflict
	}
	var value DraftContentRange
	var state string
	var sealed bool
	// A sealed draft (Decision 13) selects only the segments covering
	// [offset, min(offset+length, total)): segment i starts at byte
	// i*(S+Overhead) of rfc5322_sealed. A range at or past the end selects
	// nothing. An unsealed row is sliced as before.
	err := r.pool.QueryRow(ctx, `SELECT revision, logical_mailbox, provider_sync_state, deleted_at IS NOT NULL, size.total, rfc5322_sealed IS NOT NULL,
		CASE WHEN rfc5322_sealed IS NULL THEN substring(rfc5322 FROM $3::integer + 1 FOR $4::integer)
			WHEN $3::bigint >= size.total THEN ''::bytea
			ELSE substring(rfc5322_sealed FROM ($3::integer / $5::integer) * $6::integer + 1
				FOR ((LEAST($3::bigint + $4::bigint, size.total)::integer - 1) / $5::integer - $3::integer / $5::integer + 1) * $6::integer) END
		FROM node_drafts CROSS JOIN LATERAL (SELECT `+draftContentBytesSQL+`::bigint AS total) AS size WHERE account_id=$1 AND id=$2`,
		account.String(), string(id), offset, length, contentseal.SegmentBytes, contentseal.SegmentBytes+contentseal.Overhead).
		Scan(&value.Revision, &value.LogicalMailbox, &state, &value.Deleted, &value.TotalBytes, &sealed, &value.Chunk)
	if errors.Is(err, pgx.ErrNoRows) {
		return DraftContentRange{}, mail.ErrNotFound
	}
	if err != nil {
		return DraftContentRange{}, normalizeNodeError(err)
	}
	value.SyncState = mail.DraftSyncState(state)
	if !sealed || offset >= value.TotalBytes {
		return value, nil
	}
	end := min(offset+length, value.TotalBytes)
	first := int(offset / contentseal.SegmentBytes)
	count := int((end-1)/contentseal.SegmentBytes) - first + 1
	opened, err := r.openDraftSegments(ctx, draftRow(account.String(), string(id)), value.Chunk, first, count, contentseal.SegmentCount(value.TotalBytes))
	if err != nil {
		return DraftContentRange{}, err
	}
	start := offset - int64(first)*contentseal.SegmentBytes
	value.Chunk = opened[start : start+end-offset]
	return value, nil
}

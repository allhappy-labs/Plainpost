package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/retention"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func draftUploadContent(size int, seed byte) []byte {
	content := make([]byte, size)
	for index := range content {
		content[index] = byte(index*7) ^ seed
	}
	return content
}

func draftUploadKeyFor(content []byte) DraftUploadKey {
	return DraftUploadKey{Digest: sha256.Sum256(content), TotalBytes: int64(len(content))}
}

func putDraftUploadChunk(t *testing.T, repository *Repository, key DraftUploadKey, content []byte, index int, now time.Time) int64 {
	t.Helper()
	offset := int64(index) * DraftUploadChunkBytes
	end := min(int64(len(content)), offset+DraftUploadChunkBytes)
	received, err := repository.PutDraftUploadChunk(context.Background(), liveAccount, key, offset, content[offset:end], now)
	if err != nil {
		t.Fatalf("chunk %d = %v", index, err)
	}
	return received
}

func countDraftUploadRows(t *testing.T, repository *Repository) (uploads, chunks int) {
	t.Helper()
	ctx := context.Background()
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_draft_uploads WHERE account_id=$1", liveAccount.String()).Scan(&uploads); err != nil {
		t.Fatal(err)
	}
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_draft_upload_chunks WHERE account_id=$1", liveAccount.String()).Scan(&chunks); err != nil {
		t.Fatal(err)
	}
	return uploads, chunks
}

// Chunks arrive in any order; the received prefix is contiguous; a re-sent chunk is a
// no-op; the chunk that makes the content whole completes it, and the bytes read back.
func TestLiveDraftUploadAssemblesResumesAndIsIdempotent(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	now := time.Date(2026, 10, 25, 9, 0, 0, 0, time.UTC)
	content := draftUploadContent(3*DraftUploadChunkBytes+1234, 1)
	key := draftUploadKeyFor(content)

	if received, err := repository.DraftUploadReceived(ctx, liveAccount, key, now); err != nil || received != 0 {
		t.Fatalf("an unknown upload = %d, %v", received, err)
	}
	if received := putDraftUploadChunk(t, repository, key, content, 0, now); received != DraftUploadChunkBytes {
		t.Fatalf("after chunk 0 = %d", received)
	}
	if received := putDraftUploadChunk(t, repository, key, content, 2, now); received != DraftUploadChunkBytes {
		t.Fatalf("an out-of-order chunk extended the prefix: %d", received)
	}
	if received := putDraftUploadChunk(t, repository, key, content, 0, now); received != DraftUploadChunkBytes {
		t.Fatalf("a re-sent chunk = %d", received)
	}
	if received, err := repository.DraftUploadReceived(ctx, liveAccount, key, now.Add(time.Minute)); err != nil || received != DraftUploadChunkBytes {
		t.Fatalf("resume read = %d, %v", received, err)
	}
	if _, err := repository.ReadDraftUploadContent(ctx, liveAccount, key.Digest, key.TotalBytes, now); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("an incomplete upload was readable: %v", err)
	}
	if received := putDraftUploadChunk(t, repository, key, content, 3, now); received != DraftUploadChunkBytes {
		t.Fatalf("after the short last chunk = %d", received)
	}
	if received := putDraftUploadChunk(t, repository, key, content, 1, now); received != key.TotalBytes {
		t.Fatalf("the completing chunk = %d, want %d", received, key.TotalBytes)
	}
	if received := putDraftUploadChunk(t, repository, key, content, 2, now); received != key.TotalBytes {
		t.Fatalf("a chunk of a complete upload = %d", received)
	}
	if received, err := repository.DraftUploadReceived(ctx, liveAccount, key, now); err != nil || received != key.TotalBytes {
		t.Fatalf("complete read = %d, %v", received, err)
	}
	got, err := repository.ReadDraftUploadContent(ctx, liveAccount, key.Digest, key.TotalBytes, now)
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("content = %d bytes, %v", len(got), err)
	}

	changed := append([]byte(nil), content[DraftUploadChunkBytes:2*DraftUploadChunkBytes]...)
	changed[0] ^= 1
	if _, err := repository.PutDraftUploadChunk(ctx, liveAccount, key, DraftUploadChunkBytes, changed, now); !errors.Is(err, ErrDraftUploadChunkConflict) {
		t.Fatalf("different bytes at a stored offset of a complete upload = %v", err)
	}
	other := draftUploadContent(2*DraftUploadChunkBytes, 2)
	otherKey := draftUploadKeyFor(other)
	putDraftUploadChunk(t, repository, otherKey, other, 0, now)
	changed = append([]byte(nil), other[:DraftUploadChunkBytes]...)
	changed[10] ^= 1
	if _, err := repository.PutDraftUploadChunk(ctx, liveAccount, otherKey, 0, changed, now); !errors.Is(err, ErrDraftUploadChunkConflict) {
		t.Fatalf("different bytes at a stored offset = %v", err)
	}

	for name, call := range map[string]func() error{
		"unaligned offset": func() error {
			_, err := repository.PutDraftUploadChunk(ctx, liveAccount, key, 1, content[1:DraftUploadChunkBytes+1], now)
			return err
		},
		"short middle chunk": func() error {
			_, err := repository.PutDraftUploadChunk(ctx, liveAccount, otherKey, DraftUploadChunkBytes, other[DraftUploadChunkBytes:DraftUploadChunkBytes+10], now)
			return err
		},
		"past the end": func() error {
			_, err := repository.PutDraftUploadChunk(ctx, liveAccount, otherKey, 2*DraftUploadChunkBytes, []byte("x"), now)
			return err
		},
		"over 35 MiB": func() error {
			_, err := repository.PutDraftUploadChunk(ctx, liveAccount, DraftUploadKey{Digest: key.Digest, TotalBytes: mail.MaxDraftRFC5322Bytes + 1}, 0, content[:DraftUploadChunkBytes], now)
			return err
		},
	} {
		if err := call(); !errors.Is(err, mail.ErrConflict) {
			t.Fatalf("%s = %v", name, err)
		}
	}
}

// Bytes that do not hash to the digest delete the whole upload once they are complete.
func TestLiveDraftUploadDigestMismatchDeletesTheUpload(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	now := time.Date(2026, 10, 25, 9, 0, 0, 0, time.UTC)
	content := draftUploadContent(DraftUploadChunkBytes+10, 3)
	key := draftUploadKeyFor(content)
	key.Digest[0] ^= 1
	putDraftUploadChunk(t, repository, key, content, 0, now)
	if _, err := repository.PutDraftUploadChunk(ctx, liveAccount, key, DraftUploadChunkBytes, content[DraftUploadChunkBytes:], now); !errors.Is(err, ErrDraftUploadDigestMismatch) {
		t.Fatalf("a mismatched completion = %v", err)
	}
	if uploads, chunks := countDraftUploadRows(t, repository); uploads != 0 || chunks != 0 {
		t.Fatalf("a mismatched upload kept %d uploads, %d chunks", uploads, chunks)
	}
	if received, err := repository.DraftUploadReceived(ctx, liveAccount, key, now); err != nil || received != 0 {
		t.Fatalf("after a mismatch = %d, %v", received, err)
	}
}

// The account's unexpired uploads stay within 160 MiB; uploads a stored draft already holds
// make room first, and a replayed save reads that draft's bytes instead.
func TestLiveDraftUploadPendingBoundEvictsHeldContentFirst(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	now := time.Date(2026, 10, 25, 9, 0, 0, 0, time.UTC)
	reserve := func(seed byte, total int64) error {
		_, err := repository.PutDraftUploadChunk(ctx, liveAccount, DraftUploadKey{Digest: sha256.Sum256([]byte{seed}), TotalBytes: total}, 0, make([]byte, min(total, DraftUploadChunkBytes)), now)
		return err
	}
	// Four 33 MiB uploads, one chunk each: 132 MiB of the bound is declared.
	for seed := byte(0); seed < 4; seed++ {
		if err := reserve(seed, 33<<20); err != nil {
			t.Fatalf("reservation %d = %v", seed, err)
		}
	}
	if err := reserve(9, 33<<20); !errors.Is(err, ErrDraftUploadQuota) {
		t.Fatalf("an upload over the pending bound = %v", err)
	}
	// A saved draft, then a completed 1 MiB upload of exactly its bytes (another device
	// sending the same content again: a save deletes the upload it used, not a later one).
	rfc := []byte("Message-ID: <held-upload@plainpost.local>\r\nFrom: me@example.test\r\nTo: ada@example.test\r\n\r\nHi Ada" + strings.Repeat("a", 1<<20))
	held := draftUploadKeyFor(rfc)
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "Drafts", 1); err != nil {
		t.Fatal(err)
	}
	draft := markdownTestDraft(logical, "held-upload", "")
	draft.RFC5322, draft.RFCMessageID = rfc, "<held-upload@plainpost.local>"
	draft.ContentDigest = held.Digest[:]
	if err := repository.SaveDraft(ctx, liveAccount, draft, 0); err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 3; index++ {
		putDraftUploadChunk(t, repository, held, rfc, index, now)
	}
	if received, err := repository.DraftUploadReceived(ctx, liveAccount, held, now); err != nil || received != held.TotalBytes {
		t.Fatalf("held upload = %d, %v", received, err)
	}
	// Exactly at the bound fits without evicting anything.
	room := int64(160<<20) - 4*(33<<20) - held.TotalBytes
	if err := reserve(10, room); err != nil {
		t.Fatalf("an upload exactly at the bound = %v", err)
	}
	if uploads, _ := countDraftUploadRows(t, repository); uploads != 6 {
		t.Fatalf("uploads at the bound = %d, want 6", uploads)
	}
	// One byte over: the upload the draft holds goes, the rest stay.
	if err := reserve(11, DraftUploadChunkBytes+1); err != nil {
		t.Fatalf("the held upload did not make room: %v", err)
	}
	var heldLeft int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_draft_uploads WHERE account_id=$1 AND digest=$2", liveAccount.String(), held.Digest[:]).Scan(&heldLeft); err != nil || heldLeft != 0 {
		t.Fatalf("the held upload stayed: %d, %v", heldLeft, err)
	}
	if uploads, _ := countDraftUploadRows(t, repository); uploads != 6 {
		t.Fatalf("uploads after eviction = %d, want 6", uploads)
	}
	// Nothing else is held by a draft, so the bound refuses the next upload.
	if err := reserve(12, 1<<20); !errors.Is(err, ErrDraftUploadQuota) {
		t.Fatalf("an upload with nothing to evict = %v", err)
	}
	// A replayed save still reads its bytes: from the stored draft.
	if got, err := repository.ReadDraftUploadContent(ctx, liveAccount, held.Digest, held.TotalBytes, now); err != nil || !bytes.Equal(got, rfc) {
		t.Fatalf("draft fallback = %q, %v", got, err)
	}
	if _, err := repository.ReadDraftUploadContent(ctx, liveAccount, held.Digest, held.TotalBytes+1, now); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("a size that matches nothing = %v", err)
	}
}

// A head read carries a draft's state, size and digest without its bytes, unless they
// (with the Markdown source) fit the inline bound, and otherwise equals ReadDraft.
func TestLiveDraftHeadReadsStateWithoutTheContent(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "Drafts", 1); err != nil {
		t.Fatal(err)
	}
	header := "Message-ID: <head-draft@plainpost.local>\r\nFrom: me@example.test\r\nTo: ada@example.test\r\n\r\n"
	rfc := []byte(header + strings.Repeat("a", 4<<20))
	draft := markdownTestDraft(logical, "head-draft", "source")
	draft.RFC5322, draft.RFCMessageID = rfc, "<head-draft@plainpost.local>"
	digest := mail.Digest(rfc)
	draft.ContentDigest = digest[:]
	if err := repository.SaveDraft(ctx, liveAccount, draft, 0); err != nil {
		t.Fatal(err)
	}
	full, err := repository.ReadDraft(ctx, liveAccount, draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	head, err := repository.ReadDraftHead(ctx, liveAccount, draft.ID, 0)
	if err != nil || head.Draft.RFC5322 != nil || head.RFC5322Bytes != int64(len(rfc)) || !bytes.Equal(head.Draft.ContentDigest, digest[:]) {
		t.Fatalf("head = %d bytes inline, size %d, %v", len(head.Draft.RFC5322), head.RFC5322Bytes, err)
	}
	head.Draft.RFC5322 = full.RFC5322
	if !reflect.DeepEqual(head.Draft, full) {
		t.Fatalf("head draft differs from ReadDraft:\n%#v\n%#v", head.Draft, full)
	}
	if inline, err := repository.ReadDraftHead(ctx, liveAccount, draft.ID, int64(len(rfc))+int64(len("source"))); err != nil || !bytes.Equal(inline.Draft.RFC5322, rfc) {
		t.Fatalf("inline head = %d bytes, %v", len(inline.Draft.RFC5322), err)
	}
	if short, err := repository.ReadDraftHead(ctx, liveAccount, draft.ID, int64(len(rfc))); err != nil || short.Draft.RFC5322 != nil {
		t.Fatalf("a head whose Markdown pushes it over the bound = %d bytes, %v", len(short.Draft.RFC5322), err)
	}
	if _, err := repository.ReadDraftHead(ctx, liveAccount, "missing", 0); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("a missing draft = %v", err)
	}
}

// A save of an upload's bytes deletes the upload, so editing a large draft again and
// again never fills the pending bound; a replay of that save reads the stored draft.
func TestLiveDraftUploadIsDeletedByTheSaveThatUsesIt(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	now := time.Date(2026, 10, 25, 9, 0, 0, 0, time.UTC)
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "Drafts", 1); err != nil {
		t.Fatal(err)
	}
	draft := markdownTestDraft(logical, "edited-large", "")
	for edit := 0; edit < 6; edit++ {
		// Six 33 MiB edits: without the deletion the fifth would exceed 160 MiB.
		header := fmt.Sprintf("Message-ID: <edited-large@plainpost.local>\r\nFrom: me@example.test\r\nTo: ada@example.test\r\nSubject: edit %d\r\n\r\n", edit)
		rfc := []byte(header + strings.Repeat("a", 33<<20-len(header)))
		key := draftUploadKeyFor(rfc)
		for index := 0; index < key.chunkCount(); index++ {
			if _, err := repository.PutDraftUploadChunk(ctx, liveAccount, key, int64(index)*DraftUploadChunkBytes, rfc[int64(index)*DraftUploadChunkBytes:min(int64(len(rfc)), int64(index+1)*DraftUploadChunkBytes)], now); err != nil {
				t.Fatalf("edit %d chunk %d = %v", edit, index, err)
			}
		}
		got, err := repository.ReadDraftUploadContent(ctx, liveAccount, key.Digest, key.TotalBytes, now)
		if err != nil || !bytes.Equal(got, rfc) {
			t.Fatalf("edit %d upload read = %d bytes, %v", edit, len(got), err)
		}
		next := draft.Clone()
		next.Revision = uint64(edit + 1)
		next.RFC5322, next.ContentDigest = rfc, key.Digest[:]
		if err := repository.SaveDraft(ctx, liveAccount, next, uint64(edit)); err != nil {
			t.Fatalf("edit %d save = %v", edit, err)
		}
		draft = next
		if uploads, chunks := countDraftUploadRows(t, repository); uploads != 0 || chunks != 0 {
			t.Fatalf("edit %d left %d uploads, %d chunks", edit, uploads, chunks)
		}
		if replay, err := repository.ReadDraftUploadContent(ctx, liveAccount, key.Digest, key.TotalBytes, now); err != nil || !bytes.Equal(replay, rfc) {
			t.Fatalf("edit %d replay read = %d bytes, %v", edit, len(replay), err)
		}
	}
}

// An upload's expiry moves to 24 hours after its completion and after each read, so an
// upload resumed late in its first day still serves the save that names it.
func TestLiveDraftUploadExpiryMovesOnCompletionAndRead(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	start := time.Date(2026, 10, 25, 9, 0, 0, 0, time.UTC)
	content := draftUploadContent(DraftUploadChunkBytes+10, 6)
	key := draftUploadKeyFor(content)
	expiry := func() time.Time {
		t.Helper()
		var at time.Time
		if err := repository.pool.QueryRow(ctx, "SELECT expires_at FROM node_draft_uploads WHERE account_id=$1 AND digest=$2", liveAccount.String(), key.Digest[:]).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at.UTC()
	}
	putDraftUploadChunk(t, repository, key, content, 0, start)
	if got := expiry(); !got.Equal(start.Add(DraftUploadLifetime)) {
		t.Fatalf("first chunk expiry = %v", got)
	}
	resumed := start.Add(20 * time.Hour)
	if received, err := repository.DraftUploadReceived(ctx, liveAccount, key, resumed); err != nil || received != DraftUploadChunkBytes {
		t.Fatalf("resume read = %d, %v", received, err)
	}
	if got := expiry(); !got.Equal(resumed.Add(DraftUploadLifetime)) {
		t.Fatalf("expiry after the resume read = %v", got)
	}
	completed := resumed.Add(3 * time.Hour)
	if received := putDraftUploadChunk(t, repository, key, content, 1, completed); received != key.TotalBytes {
		t.Fatalf("completion = %d", received)
	}
	if got := expiry(); !got.Equal(completed.Add(DraftUploadLifetime)) {
		t.Fatalf("expiry after completion = %v", got)
	}
	saved := completed.Add(23 * time.Hour)
	if got, err := repository.ReadDraftUploadContent(ctx, liveAccount, key.Digest, key.TotalBytes, saved); err != nil || !bytes.Equal(got, content) {
		t.Fatalf("a save 46 hours after the first chunk = %d bytes, %v", len(got), err)
	}
	if got := expiry(); !got.Equal(saved.Add(DraftUploadLifetime)) {
		t.Fatalf("expiry after the save's read = %v", got)
	}
	// An earlier clock never moves it back.
	if _, err := repository.DraftUploadReceived(ctx, liveAccount, key, start); err != nil {
		t.Fatal(err)
	}
	if got := expiry(); !got.Equal(saved.Add(DraftUploadLifetime)) {
		t.Fatalf("expiry moved back to %v", got)
	}
}

// Uploads expire after 24 hours: they read as absent, the next write deletes them, and the
// retention pass deletes them at once.
func TestLiveDraftUploadsExpire(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	now := time.Date(2026, 10, 25, 9, 0, 0, 0, time.UTC)
	content := draftUploadContent(100, 4)
	key := draftUploadKeyFor(content)
	if received := putDraftUploadChunk(t, repository, key, content, 0, now); received != 100 {
		t.Fatalf("upload = %d", received)
	}
	later := now.Add(DraftUploadLifetime)
	if received, err := repository.DraftUploadReceived(ctx, liveAccount, key, later); err != nil || received != 0 {
		t.Fatalf("an expired upload = %d, %v", received, err)
	}
	if _, err := repository.ReadDraftUploadContent(ctx, liveAccount, key.Digest, key.TotalBytes, later); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("an expired upload was readable: %v", err)
	}
	other := draftUploadContent(50, 5)
	putDraftUploadChunk(t, repository, draftUploadKeyFor(other), other, 0, later)
	if uploads, chunks := countDraftUploadRows(t, repository); uploads != 1 || chunks != 1 {
		t.Fatalf("the next write left %d uploads, %d chunks", uploads, chunks)
	}
	if deleted := pruneKind(t, repository, retention.KindDraftUploads, later); deleted != 0 {
		t.Fatalf("an unexpired upload was pruned: %d", deleted)
	}
	if deleted := pruneKind(t, repository, retention.KindDraftUploads, later.Add(DraftUploadLifetime)); deleted != 1 {
		t.Fatalf("retention pruned %d expired uploads", deleted)
	}
	if uploads, chunks := countDraftUploadRows(t, repository); uploads != 0 || chunks != 0 {
		t.Fatalf("retention left %d uploads, %d chunks", uploads, chunks)
	}
}

// A 35 MiB draft fits node_drafts; Markdown keeps its inline and referenced bounds; a range
// read returns exactly the requested bytes.
func TestLiveDraftUpToThirtyFiveMiBIsStoredAndReadInRanges(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "Drafts", 1); err != nil {
		t.Fatal(err)
	}
	header := "Message-ID: <large-draft@plainpost.local>\r\nFrom: me@example.test\r\nTo: ada@example.test\r\n\r\n"
	rfc := []byte(header + strings.Repeat("a", mail.MaxDraftRFC5322Bytes-len(header)))
	draft := markdownTestDraft(logical, "large-draft", strings.Repeat("m", 96<<10))
	draft.RFC5322, draft.RFCMessageID, draft.Body = rfc, "<large-draft@plainpost.local>", ""
	digest := mail.Digest(rfc)
	draft.ContentDigest = digest[:]
	if err := repository.SaveDraft(ctx, liveAccount, draft, 0); err != nil {
		t.Fatalf("a 35 MiB draft with 96 KiB of Markdown was refused: %v", err)
	}
	back, err := repository.ReadDraft(ctx, liveAccount, draft.ID)
	if err != nil || !bytes.Equal(back.RFC5322, rfc) {
		t.Fatalf("read back = %d bytes, %v", len(back.RFC5322), err)
	}
	// The row is sealed (0077): the caps read the sealed sizes.
	if _, err := repository.pool.Exec(ctx, "UPDATE node_drafts SET markdown_body_sealed=markdown_body_sealed || '\\x61'::bytea WHERE account_id=$1 AND id=$2", liveAccount.String(), string(draft.ID)); err == nil {
		t.Fatal("Markdown over 96 KiB beside a large draft was stored")
	}
	// One byte more is a 71st segment of 1+Overhead bytes: the shape stays
	// consistent, so only the 35 MiB cap refuses it.
	_, err = repository.pool.Exec(ctx, "UPDATE node_drafts SET rfc5322_bytes=rfc5322_bytes+1, rfc5322_sealed=rfc5322_sealed || $3 WHERE account_id=$1 AND id=$2", liveAccount.String(), string(draft.ID), make([]byte, 1+contentseal.Overhead))
	if pgErr := (*pgconn.PgError)(nil); !errors.As(err, &pgErr) || pgErr.ConstraintName != "node_drafts_rfc5322_bytes_within_draft_cap" {
		t.Fatalf("a draft over 35 MiB = %v, want the node_drafts_rfc5322_bytes_within_draft_cap violation", err)
	}
	value, err := repository.ReadDraftContentRange(ctx, liveAccount, draft.ID, 0, DraftUploadChunkBytes)
	if err != nil || value.TotalBytes != int64(len(rfc)) || !bytes.Equal(value.Chunk, rfc[:DraftUploadChunkBytes]) || value.Revision != 1 || !bytes.Equal(value.LogicalMailbox, logical.Bytes()) || value.SyncState != mail.DraftLocal || value.Deleted {
		t.Fatalf("first range = %#v, %v", value.Revision, err)
	}
	lastOffset := int64(len(rfc)) - int64(len(rfc))%DraftUploadChunkBytes
	if lastOffset == int64(len(rfc)) {
		lastOffset -= DraftUploadChunkBytes
	}
	value, err = repository.ReadDraftContentRange(ctx, liveAccount, draft.ID, lastOffset, DraftUploadChunkBytes)
	if err != nil || !bytes.Equal(value.Chunk, rfc[lastOffset:]) {
		t.Fatalf("last range = %d bytes, %v", len(value.Chunk), err)
	}
	if _, err := repository.ReadDraftContentRange(ctx, liveAccount, "missing", 0, DraftUploadChunkBytes); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("a missing draft = %v", err)
	}
	var other identity.AccountID
	if _, err := repository.ReadDraftContentRange(ctx, other, draft.ID, 0, DraftUploadChunkBytes); !errors.Is(err, mail.ErrConflict) {
		t.Fatalf("a zero account = %v", err)
	}
}

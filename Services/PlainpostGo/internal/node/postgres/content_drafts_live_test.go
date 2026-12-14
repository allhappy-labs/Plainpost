package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// rawDraftContent is a draft row's stored content columns.
type rawDraftContent struct {
	body, markdownSealed, bodySealed, rfc5322, rfc5322Sealed []byte
	markdown                                                 *string
	rfc5322Bytes                                             *int64
}

func readRawDraftContent(t *testing.T, repository *Repository, id mail.DraftID) rawDraftContent {
	t.Helper()
	var raw rawDraftContent
	var body string
	if err := repository.pool.QueryRow(context.Background(), "SELECT body,body_sealed,markdown_body,markdown_body_sealed,rfc5322,rfc5322_sealed,rfc5322_bytes FROM node_drafts WHERE account_id=$1 AND id=$2", liveAccount.String(), string(id)).
		Scan(&body, &raw.bodySealed, &raw.markdown, &raw.markdownSealed, &raw.rfc5322, &raw.rfc5322Sealed, &raw.rfc5322Bytes); err != nil {
		t.Fatal(err)
	}
	raw.body = []byte(body)
	return raw
}

func ensureLiveDrafts(t *testing.T, repository *Repository, logical identity.LogicalMailboxID) {
	t.Helper()
	if err := repository.EnsureProviderMailbox(context.Background(), liveAccount, logical, "Drafts", 1); err != nil {
		t.Fatal(err)
	}
}

// draftWithContent is markdownTestDraft carrying rfc as its RFC 5322 bytes.
func draftWithContent(logical identity.LogicalMailboxID, id, markdown string, rfc []byte) mail.Draft {
	draft := markdownTestDraft(logical, id, markdown)
	digest := mail.Digest(rfc)
	draft.RFC5322, draft.ContentDigest = rfc, digest[:]
	return draft
}

// sameDraft compares the fields a stored draft round-trips exactly: its
// content, identity and headers (a read returns empty lists as empty, not nil,
// and times in the local zone).
func sameDraft(got, want mail.Draft) bool {
	return got.ID == want.ID && got.Revision == want.Revision && got.Subject == want.Subject && got.Body == want.Body && got.MarkdownBody == want.MarkdownBody &&
		bytes.Equal(got.RFC5322, want.RFC5322) && bytes.Equal(got.ContentDigest, want.ContentDigest) && got.RFCMessageID == want.RFCMessageID &&
		got.UpdatedAt.Equal(want.UpdatedAt) && got.LogicalMailbox == want.LogicalMailbox && got.SyncState == want.SyncState &&
		reflect.DeepEqual(got.From, want.From) && reflect.DeepEqual(got.To, want.To)
}

func TestLiveDraftContentSealed(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	ensureLiveDrafts(t, repository, logical)
	rfc := []byte("Message-ID: <sealed-draft@plainpost.local>\r\nSubject: s\r\n\r\nCANARY-RFC")
	draft := draftWithContent(logical, "sealed-draft", "CANARY-MD", rfc)
	draft.Subject, draft.Body = "Readable subject", "CANARY-BODY"
	if err := repository.SaveDraft(ctx, liveAccount, draft, 0); err != nil {
		t.Fatal(err)
	}
	raw := readRawDraftContent(t, repository, draft.ID)
	if len(raw.body) != 0 || raw.markdown != nil || len(raw.rfc5322) != 0 || raw.bodySealed == nil || raw.markdownSealed == nil || raw.rfc5322Sealed == nil || raw.rfc5322Bytes == nil || *raw.rfc5322Bytes != int64(len(rfc)) {
		t.Fatalf("stored body=%q markdown=%v rfc5322=%q sealed=%d/%d/%d bytes=%v; want only sealed columns", raw.body, raw.markdown, raw.rfc5322, len(raw.bodySealed), len(raw.markdownSealed), len(raw.rfc5322Sealed), raw.rfc5322Bytes)
	}
	for _, sealed := range [][]byte{raw.bodySealed, raw.markdownSealed, raw.rfc5322Sealed} {
		if bytes.Contains(sealed, []byte("CANARY")) {
			t.Fatal("a sealed draft column contains a canary")
		}
	}
	var subject, to string
	if err := repository.pool.QueryRow(ctx, "SELECT subject,to_addresses::text FROM node_drafts WHERE account_id=$1 AND id=$2", liveAccount.String(), string(draft.ID)).Scan(&subject, &to); err != nil || subject != "Readable subject" || !strings.Contains(to, "ada@example.test") {
		t.Fatalf("headers subject=%q to=%q, %v; want them readable", subject, to, err)
	}
	back, err := repository.ReadDraft(ctx, liveAccount, draft.ID)
	if err != nil || !sameDraft(back, draft) {
		t.Fatalf("ReadDraft = %#v, %v; want %#v", back, err, draft)
	}
	next := draft.Clone()
	next.Revision = 2
	next.MarkdownBody, next.Body = "CANARY-MD two", "CANARY-BODY two"
	next.RFC5322 = []byte("Message-ID: <sealed-draft@plainpost.local>\r\nSubject: s\r\n\r\nCANARY-RFC two")
	digest := mail.Digest(next.RFC5322)
	next.ContentDigest = digest[:]
	if err := repository.SaveDraft(ctx, liveAccount, next, 1); err != nil {
		t.Fatal(err)
	}
	if back, err := repository.ReadDraft(ctx, liveAccount, draft.ID); err != nil || !sameDraft(back, next) {
		t.Fatalf("ReadDraft after update = %#v, %v", back, err)
	}
	if raw := readRawDraftContent(t, repository, draft.ID); len(raw.rfc5322) != 0 || raw.markdown != nil || bytes.Contains(raw.rfc5322Sealed, []byte("CANARY")) {
		t.Fatal("the update stored plaintext")
	}
	if head, err := repository.ReadDraftHead(ctx, liveAccount, draft.ID, 1<<20); err != nil || !sameDraft(head.Draft, next) || head.RFC5322Bytes != int64(len(next.RFC5322)) {
		t.Fatalf("inline ReadDraftHead = %#v, %v", head, err)
	}
	// A swapped segment never opens as another draft's content.
	other := draftWithContent(logical, "other-draft", "", []byte("Message-ID: <other-draft@plainpost.local>\r\n\r\nother"))
	if err := repository.SaveDraft(ctx, liveAccount, other, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_drafts SET rfc5322_sealed=(SELECT rfc5322_sealed FROM node_drafts WHERE account_id=$1 AND id='other-draft'), rfc5322_bytes=(SELECT rfc5322_bytes FROM node_drafts WHERE account_id=$1 AND id='other-draft') WHERE account_id=$1 AND id=$2", liveAccount.String(), string(draft.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ReadDraft(ctx, liveAccount, draft.ID); !errors.Is(err, contentseal.ErrCorrupt) {
		t.Fatalf("ReadDraft with another draft's content = %v, want ErrCorrupt", err)
	}
}

func TestLiveEmptyDraftStaysUnsealed(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	ensureLiveDrafts(t, repository, logical)
	draft := markdownTestDraft(logical, "empty-draft", "")
	draft.Body, draft.RFC5322, draft.ContentDigest, draft.RFCMessageID = "", nil, nil, ""
	if err := repository.SaveDraft(ctx, liveAccount, draft, 0); err != nil {
		t.Fatal(err)
	}
	raw := readRawDraftContent(t, repository, draft.ID)
	if len(raw.rfc5322) != 0 || raw.rfc5322 == nil || raw.rfc5322Sealed != nil || raw.rfc5322Bytes != nil || raw.bodySealed != nil || raw.markdownSealed != nil || raw.markdown != nil {
		t.Fatalf("empty draft stored rfc5322=%v sealed=%v bytes=%v body_sealed=%v markdown_sealed=%v", raw.rfc5322, raw.rfc5322Sealed, raw.rfc5322Bytes, raw.bodySealed, raw.markdownSealed)
	}
	back, err := repository.ReadDraft(ctx, liveAccount, draft.ID)
	if err != nil || len(back.RFC5322) != 0 || back.Body != "" || back.MarkdownBody != "" {
		t.Fatalf("ReadDraft(empty) = %#v, %v", back, err)
	}
	if head, err := repository.ReadDraftHead(ctx, liveAccount, draft.ID, 0); err != nil || head.RFC5322Bytes != 0 {
		t.Fatalf("ReadDraftHead(empty) = %#v, %v", head, err)
	}
	if value, err := repository.ReadDraftContentRange(ctx, liveAccount, draft.ID, 0, DraftUploadChunkBytes); err != nil || value.TotalBytes != 0 || len(value.Chunk) != 0 {
		t.Fatalf("ReadDraftContentRange(empty) = %#v, %v", value, err)
	}
}

func TestLiveHeldDraftRangeReadOpensOnlyItsSegments(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	ensureLiveDrafts(t, repository, logical)
	header := "Message-ID: <held-range@plainpost.local>\r\nFrom: me@example.test\r\nTo: ada@example.test\r\n\r\n"
	var filler strings.Builder
	for filler.Len() < mail.MaxDraftRFC5322Bytes-len(header) {
		filler.WriteString("CANARY-RANGE 0123456789 ")
	}
	rfc := []byte(header + filler.String()[:mail.MaxDraftRFC5322Bytes-len(header)])
	draft := draftWithContent(logical, "held-range", "", rfc)
	if err := repository.SaveDraft(ctx, liveAccount, draft, 0); err != nil {
		t.Fatal(err)
	}
	raw := readRawDraftContent(t, repository, draft.ID)
	if len(raw.rfc5322) != 0 || raw.rfc5322Bytes == nil || *raw.rfc5322Bytes != 36700160 || int64(len(raw.rfc5322Sealed)) != 36700160+contentseal.Overhead*70 {
		t.Fatalf("stored rfc5322=%d bytes, sealed %d, size %v", len(raw.rfc5322), len(raw.rfc5322Sealed), raw.rfc5322Bytes)
	}
	total := int64(len(rfc))
	lastOffset := total - total%DraftUploadChunkBytes
	if lastOffset == total {
		lastOffset -= DraftUploadChunkBytes
	}
	for _, offset := range []int64{0, 524288, 524288*3 + 100, lastOffset} {
		before := repository.segmentsOpened.Load()
		value, err := repository.ReadDraftContentRange(ctx, liveAccount, draft.ID, offset, DraftUploadChunkBytes)
		opened := repository.segmentsOpened.Load() - before
		end := min(total, offset+DraftUploadChunkBytes)
		if err != nil || value.TotalBytes != 36700160 || !bytes.Equal(value.Chunk, rfc[offset:end]) || value.Revision != 1 || value.SyncState != mail.DraftLocal || value.Deleted {
			t.Fatalf("range at %d = %d bytes (total %d), %v", offset, len(value.Chunk), value.TotalBytes, err)
		}
		if opened < 1 || opened > 2 {
			t.Fatalf("range at %d opened %d segments, want 1 or 2", offset, opened)
		}
	}
	if value, err := repository.ReadDraftContentRange(ctx, liveAccount, draft.ID, total, DraftUploadChunkBytes); err != nil || len(value.Chunk) != 0 || value.TotalBytes != total {
		t.Fatalf("range past the end = %d bytes, %v", len(value.Chunk), err)
	}
	before := repository.segmentsOpened.Load()
	head, err := repository.ReadDraftHead(ctx, liveAccount, draft.ID, 1<<20)
	if err != nil || head.RFC5322Bytes != 36700160 || head.Draft.RFC5322 != nil || !bytes.Equal(head.Draft.ContentDigest, draft.ContentDigest) {
		t.Fatalf("ReadDraftHead = %d inline, size %d, %v", len(head.Draft.RFC5322), head.RFC5322Bytes, err)
	}
	if opened := repository.segmentsOpened.Load() - before; opened != 0 {
		t.Fatalf("ReadDraftHead above the inline bound opened %d segments", opened)
	}
	back, err := repository.ReadDraft(ctx, liveAccount, draft.ID)
	if err != nil || !bytes.Equal(back.RFC5322, rfc) {
		t.Fatalf("ReadDraft = %d bytes, %v", len(back.RFC5322), err)
	}
}

func TestLiveDraftUploadChunksSealed(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	ensureLiveDrafts(t, repository, logical)
	now := time.Date(2026, 10, 27, 9, 0, 0, 0, time.UTC)
	header := "Message-ID: <uploaded@plainpost.local>\r\nFrom: me@example.test\r\nTo: ada@example.test\r\n\r\n"
	size := 1200 << 10
	rfc := []byte(header + strings.Repeat("CANARY-UP ", size/10)[:size-len(header)])
	key := draftUploadKeyFor(rfc)
	if key.chunkCount() != 3 {
		t.Fatalf("chunks = %d", key.chunkCount())
	}
	putDraftUploadChunk(t, repository, key, rfc, 0, now)
	putDraftUploadChunk(t, repository, key, rfc, 1, now)
	rows, err := repository.pool.Query(ctx, "SELECT content, content_sealed FROM node_draft_upload_chunks WHERE account_id=$1", liveAccount.String())
	if err != nil {
		t.Fatal(err)
	}
	var chunks [][2][]byte
	for rows.Next() {
		var content, sealed []byte
		if err := rows.Scan(&content, &sealed); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		chunks = append(chunks, [2][]byte{content, sealed})
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(chunks) != 2 {
		t.Fatalf("stored chunks = %d, %v", len(chunks), err)
	}
	for _, chunk := range chunks {
		if len(chunk[0]) != 0 || chunk[1] == nil || bytes.Contains(chunk[1], []byte("CANARY")) {
			t.Fatalf("stored chunk content=%d bytes sealed=%d bytes; want only a sealed chunk without the canary", len(chunk[0]), len(chunk[1]))
		}
	}
	// The same bytes again are accepted; different bytes conflict.
	putDraftUploadChunk(t, repository, key, rfc, 1, now)
	changed := append([]byte(nil), rfc[DraftUploadChunkBytes:2*DraftUploadChunkBytes]...)
	changed[10] ^= 1
	if _, err := repository.PutDraftUploadChunk(ctx, liveAccount, key, DraftUploadChunkBytes, changed, now); !errors.Is(err, ErrDraftUploadChunkConflict) {
		t.Fatalf("a changed chunk = %v, want ErrDraftUploadChunkConflict", err)
	}
	if received := putDraftUploadChunk(t, repository, key, rfc, 2, now); received != key.TotalBytes {
		t.Fatalf("received after the last chunk = %d", received)
	}
	putDraftUploadChunk(t, repository, key, rfc, 2, now) // a re-sent chunk of a completed upload
	got, err := repository.ReadDraftUploadContent(ctx, liveAccount, key.Digest, key.TotalBytes, now)
	if err != nil || !bytes.Equal(got, rfc) {
		t.Fatalf("ReadDraftUploadContent = %d bytes, %v", len(got), err)
	}
	// Completion checks the digest of the opened bytes: a mismatch deletes the upload.
	wrong := DraftUploadKey{Digest: sha256.Sum256([]byte("other")), TotalBytes: key.TotalBytes}
	putDraftUploadChunk(t, repository, wrong, rfc, 0, now)
	putDraftUploadChunk(t, repository, wrong, rfc, 1, now)
	if _, err := repository.PutDraftUploadChunk(ctx, liveAccount, wrong, 2*DraftUploadChunkBytes, rfc[2*DraftUploadChunkBytes:], now); !errors.Is(err, ErrDraftUploadDigestMismatch) {
		t.Fatalf("a mismatching upload = %v, want ErrDraftUploadDigestMismatch", err)
	}
	draft := draftWithContent(logical, "uploaded", "", rfc)
	if err := repository.SaveDraft(ctx, liveAccount, draft, 0); err != nil {
		t.Fatal(err)
	}
	if uploads, chunks := countDraftUploadRows(t, repository); uploads != 0 || chunks != 0 {
		t.Fatalf("the save left %d uploads, %d chunks", uploads, chunks)
	}
	replay, err := repository.ReadDraftUploadContent(ctx, liveAccount, key.Digest, key.TotalBytes, now)
	if err != nil || !bytes.Equal(replay, rfc) {
		t.Fatalf("replay fallback = %d bytes, %v", len(replay), err)
	}
	if raw := readRawDraftContent(t, repository, draft.ID); raw.rfc5322Sealed == nil || len(raw.rfc5322) != 0 {
		t.Fatal("the fallback did not read a sealed draft")
	}
	if _, err := repository.ReadDraftUploadContent(ctx, liveAccount, key.Digest, key.TotalBytes+1, now); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("a size that matches nothing = %v", err)
	}
}

func TestLiveDraftUploadEvictionUsesSealedSize(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	ensureLiveDrafts(t, repository, logical)
	now := time.Date(2026, 10, 27, 9, 0, 0, 0, time.UTC)
	reserve := func(seed byte, total int64) error {
		_, err := repository.PutDraftUploadChunk(ctx, liveAccount, DraftUploadKey{Digest: sha256.Sum256([]byte{seed}), TotalBytes: total}, 0, make([]byte, min(total, DraftUploadChunkBytes)), now)
		return err
	}
	rfc := []byte("Message-ID: <evicted@plainpost.local>\r\nFrom: me@example.test\r\nTo: ada@example.test\r\n\r\n" + strings.Repeat("e", 1<<20))
	held := draftUploadKeyFor(rfc)
	if err := repository.SaveDraft(ctx, liveAccount, draftWithContent(logical, "evicted", "", rfc), 0); err != nil {
		t.Fatal(err)
	}
	if raw := readRawDraftContent(t, repository, "evicted"); len(raw.rfc5322) != 0 || raw.rfc5322Bytes == nil || *raw.rfc5322Bytes != held.TotalBytes {
		t.Fatal("the held draft is not sealed")
	}
	for index := 0; index < held.chunkCount(); index++ {
		putDraftUploadChunk(t, repository, held, rfc, index, now)
	}
	for seed := byte(0); seed < 4; seed++ {
		if err := reserve(seed, 33<<20); err != nil {
			t.Fatalf("reservation %d = %v", seed, err)
		}
	}
	room := int64(MaxPendingDraftUploadBytes) - 4*(33<<20) - held.TotalBytes
	if err := reserve(10, room); err != nil {
		t.Fatalf("an upload exactly at the bound = %v", err)
	}
	if err := reserve(11, DraftUploadChunkBytes+1); err != nil {
		t.Fatalf("the upload the sealed draft holds did not make room: %v", err)
	}
	var heldLeft int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_draft_uploads WHERE account_id=$1 AND digest=$2", liveAccount.String(), held.Digest[:]).Scan(&heldLeft); err != nil || heldLeft != 0 {
		t.Fatalf("the held upload stayed: %d, %v", heldLeft, err)
	}
}

// saveDraftJournal is a signed save_draft child receipt whose canonical
// bytes carry the draft's RFC 5322.
func saveDraftJournal(t *testing.T, repository *Repository, logical identity.LogicalMailboxID, id string, canonical []byte) mail.OperationJournal {
	t.Helper()
	signer, err := identity.ParseDeviceID("00000000-0000-4000-8000-000000000077")
	if err != nil {
		t.Fatal(err)
	}
	trust, err := identity.NewTrustEpoch(7)
	if err != nil {
		t.Fatal(err)
	}
	return mail.OperationJournal{
		ID: id, Digest: mail.Digest(canonical), LogicalMailbox: logical, AuthorityEpoch: 7, Kind: provider.OperationAppend, Canonical: canonical,
		RecoveryEvidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMessageID, MessageID: "<" + id + "@plainpost.local>"},
		SignerDeviceID:   signer, SignerTrustEpoch: trust,
		DraftChild: mail.DraftChildEvidence{DraftID: mail.DraftID(id), Action: mail.DraftMutationSave, ExpectedRevision: 0, AppendDestination: mail.ProviderMailbox{ID: "Drafts", Epoch: 1}},
	}
}

func rawOperationCanonical(t *testing.T, repository *Repository, id string) (canonical, sealed []byte) {
	t.Helper()
	if err := repository.pool.QueryRow(context.Background(), "SELECT canonical_bytes, canonical_sealed FROM node_operations WHERE account_id=$1 AND id=$2", liveAccount.String(), id).Scan(&canonical, &sealed); err != nil {
		t.Fatal(err)
	}
	return canonical, sealed
}

func TestLiveSignedSaveDraftOperationSealed(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	ensureLiveDrafts(t, repository, logical)
	setLiveLogicalAuthorityEpoch(t, repository, logical, 7)
	canonical := []byte(`{"kind":"save_draft","rfc5322":"Subject: s\r\n\r\nCANARY-RFC","markdown":"CANARY-MD"}`)
	entry := saveDraftJournal(t, repository, logical, "signed-save", canonical)
	recorded, err := repository.RecordDurableOperation(ctx, liveAccount, entry)
	if err != nil || !bytes.Equal(recorded.Canonical, canonical) {
		t.Fatalf("RecordDurableOperation = %q, %v", recorded.Canonical, err)
	}
	plain, sealed := rawOperationCanonical(t, repository, entry.ID)
	if plain != nil || sealed == nil || bytes.Contains(sealed, []byte("CANARY")) {
		t.Fatalf("stored canonical_bytes=%q canonical_sealed=%d bytes; want only a sealed value without the canary", plain, len(sealed))
	}
	if replay, err := repository.RecordDurableOperation(ctx, liveAccount, entry); err != nil || !bytes.Equal(replay.Canonical, canonical) {
		t.Fatalf("an exact retry = %q, %v; want it accepted as identical", replay.Canonical, err)
	}
	changed := entry
	changed.Canonical = append([]byte(nil), canonical...)
	changed.Canonical[len(changed.Canonical)-3] ^= 1
	if _, err := repository.RecordDurableOperation(ctx, liveAccount, changed); !errors.Is(err, mail.ErrConflict) {
		t.Fatalf("a retry with one changed byte = %v, want ErrConflict", err)
	}
	changed.Digest = mail.Digest(changed.Canonical)
	if _, err := repository.RecordDurableOperation(ctx, liveAccount, changed); !errors.Is(err, mail.ErrConflict) {
		t.Fatalf("a retry with one changed byte and its digest = %v, want ErrConflict", err)
	}
	if read, err := repository.ReadDurableOperation(ctx, liveAccount, entry.ID); err != nil || !bytes.Equal(read.Canonical, canonical) {
		t.Fatalf("ReadDurableOperation = %q, %v", read.Canonical, err)
	}
	// A sealed value copied from another operation never opens.
	other := saveDraftJournal(t, repository, logical, "signed-save-other", []byte("other canonical"))
	if _, err := repository.RecordDurableOperation(ctx, liveAccount, other); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "ALTER TABLE node_operations DISABLE TRIGGER USER"); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_operations SET canonical_sealed=(SELECT canonical_sealed FROM node_operations WHERE account_id=$1 AND id='signed-save') WHERE account_id=$1 AND id='signed-save-other'", liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "ALTER TABLE node_operations ENABLE TRIGGER USER"); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ReadDurableOperation(ctx, liveAccount, other.ID); !errors.Is(err, contentseal.ErrCorrupt) {
		t.Fatalf("ReadDurableOperation with another operation's bytes = %v, want ErrCorrupt", err)
	}
}

func TestLiveOperationCanonicalImmutable(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	ensureLiveDrafts(t, repository, logical)
	setLiveLogicalAuthorityEpoch(t, repository, logical, 7)
	entry := saveDraftJournal(t, repository, logical, "immutable-save", []byte("immutable canonical"))
	if _, err := repository.RecordDurableOperation(ctx, liveAccount, entry); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_operations SET canonical_sealed=canonical_sealed || '\\x00'::bytea WHERE account_id=$1 AND id=$2", liveAccount.String(), entry.ID); err == nil {
		t.Fatal("a sealed canonical value was rewritten")
	}
	// A legacy plaintext row (written before 0077): it reads, and may be sealed once.
	legacy := saveDraftJournal(t, repository, logical, "legacy-save", []byte("legacy canonical"))
	err := repository.transact(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "CREATE TEMP TABLE legacy_operation ON COMMIT DROP AS SELECT * FROM node_operations WHERE account_id=$1 AND id=$2", liveAccount.String(), entry.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE legacy_operation SET id=$1, digest=$2, canonical_bytes=$3, canonical_sealed=NULL, draft_id=$1, message_id=$4", legacy.ID, legacy.Digest[:], legacy.Canonical, legacy.RecoveryEvidence.MessageID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "INSERT INTO node_operations SELECT * FROM legacy_operation")
		return err
	})
	if err != nil {
		t.Fatalf("insert a legacy plaintext operation: %v", err)
	}
	if read, err := repository.ReadDurableOperation(ctx, liveAccount, legacy.ID); err != nil || !bytes.Equal(read.Canonical, legacy.Canonical) {
		t.Fatalf("ReadDurableOperation(legacy) = %q, %v", read.Canonical, err)
	}
	sealed, err := repository.sealBytes(ctx, contentseal.OperationCanonical, operationRow(liveAccount.String(), legacy.ID), legacy.Canonical)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_operations SET canonical_bytes=NULL, canonical_sealed=$3 WHERE account_id=$1 AND id=$2", liveAccount.String(), legacy.ID, sealed); err != nil {
		t.Fatalf("sealing a legacy operation = %v", err)
	}
	if read, err := repository.ReadDurableOperation(ctx, liveAccount, legacy.ID); err != nil || !bytes.Equal(read.Canonical, legacy.Canonical) {
		t.Fatalf("ReadDurableOperation(resealed) = %q, %v", read.Canonical, err)
	}
	resealed, err := repository.sealBytes(ctx, contentseal.OperationCanonical, operationRow(liveAccount.String(), legacy.ID), legacy.Canonical)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_operations SET canonical_sealed=$3 WHERE account_id=$1 AND id=$2", liveAccount.String(), legacy.ID, resealed); err == nil {
		t.Fatal("a sealed operation was sealed a second time")
	}
}

func TestLiveAdmissionBoundUnchanged(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "INBOX", 1); err != nil {
		t.Fatal(err)
	}
	record := func(id string, size int) error {
		canonical := bytes.Repeat([]byte{'c'}, size)
		copy(canonical, id)
		_, err := repository.RecordDurableOperation(ctx, liveAccount, mail.OperationJournal{
			ID: id, Digest: mail.Digest(canonical), LogicalMailbox: logical, AuthorityEpoch: 1, Kind: "set_flags",
			RecoveryEvidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMembership, ProviderMailboxID: "INBOX", ProviderEpoch: 1, RawID: "42"},
			Canonical:        canonical,
		})
		return err
	}
	const op = 100
	if err := record("bound-large", maxMailboxOperationCanonicalBytes-op); err != nil {
		t.Fatal(err)
	}
	if plain, sealed := rawOperationCanonical(t, repository, "bound-large"); plain != nil || sealed == nil {
		t.Fatal("the operation is not sealed")
	}
	if err := record("bound-fits", op); err != nil {
		t.Fatalf("an operation that fills the mailbox exactly = %v", err)
	}
	if err := record("bound-over", 1); !errors.Is(err, mail.ErrConflict) {
		t.Fatalf("one byte over the mailbox bound = %v, want ErrConflict", err)
	}
}

// A state-only transition (a scheduled send's begin, a child's finalization)
// keeps the stored envelopes byte for byte; a content change reseals.
func TestLiveDraftStateTransitionKeepsSealedContent(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	ensureLiveDrafts(t, repository, logical)
	rfc := []byte("Message-ID: <transition@plainpost.local>\r\nFrom: me@example.test\r\nTo: ada@example.test\r\n\r\n" + strings.Repeat("t", 3*DraftUploadChunkBytes))
	draft := draftWithContent(logical, "transition", "CANARY-MD", rfc)
	if err := repository.SaveDraft(ctx, liveAccount, draft, 0); err != nil {
		t.Fatal(err)
	}
	before := readRawDraftContent(t, repository, draft.ID)
	transition := func(change func(*mail.Draft)) {
		t.Helper()
		if err := repository.transact(ctx, func(tx pgx.Tx) error {
			current, err := repository.readDraftTx(ctx, tx, liveAccount, draft.ID, true)
			if err != nil {
				return err
			}
			next := current.Clone()
			next.Revision = current.Revision + 1
			change(&next)
			return repository.updateDraftTx(ctx, tx, liveAccount, next, current)
		}); err != nil {
			t.Fatal(err)
		}
	}
	transition(func(next *mail.Draft) { next.SyncState = mail.DraftAppendPending })
	after := readRawDraftContent(t, repository, draft.ID)
	if !bytes.Equal(after.bodySealed, before.bodySealed) || !bytes.Equal(after.markdownSealed, before.markdownSealed) || !bytes.Equal(after.rfc5322Sealed, before.rfc5322Sealed) || *after.rfc5322Bytes != *before.rfc5322Bytes {
		t.Fatal("a state-only transition resealed the draft's content")
	}
	if back, err := repository.ReadDraft(ctx, liveAccount, draft.ID); err != nil || back.Revision != 2 || back.SyncState != mail.DraftAppendPending || !bytes.Equal(back.RFC5322, rfc) || back.MarkdownBody != "CANARY-MD" || back.Body != draft.Body {
		t.Fatalf("after the transition: revision %d, state %s, %d bytes, %v", back.Revision, back.SyncState, len(back.RFC5322), err)
	}
	edited := append(append([]byte(nil), rfc...), " edited"...)
	transition(func(next *mail.Draft) {
		digest := mail.Digest(edited)
		next.RFC5322, next.ContentDigest = edited, digest[:]
	})
	resealed := readRawDraftContent(t, repository, draft.ID)
	if bytes.Equal(resealed.rfc5322Sealed, before.rfc5322Sealed) || *resealed.rfc5322Bytes != int64(len(edited)) || len(resealed.rfc5322) != 0 {
		t.Fatal("a content change was not resealed")
	}
	if back, err := repository.ReadDraft(ctx, liveAccount, draft.ID); err != nil || !bytes.Equal(back.RFC5322, edited) || back.MarkdownBody != "CANARY-MD" {
		t.Fatalf("after the edit: %d bytes, %v", len(back.RFC5322), err)
	}
}

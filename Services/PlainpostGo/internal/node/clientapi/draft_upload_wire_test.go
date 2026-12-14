package clientapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

// largeDraftRFC5322 is a multipart draft with a base64 attachment of attachmentBytes
// bytes: the shape of an iPhone send with a photo.
func largeDraftRFC5322(id string, attachmentBytes int) []byte {
	attachment := make([]byte, attachmentBytes)
	for index := range attachment {
		attachment[index] = byte(index*31 + index/7)
	}
	encoded := base64.StdEncoding.EncodeToString(attachment)
	var body strings.Builder
	for len(encoded) > 76 {
		body.WriteString(encoded[:76] + "\r\n")
		encoded = encoded[76:]
	}
	body.WriteString(encoded + "\r\n")
	return []byte("Message-ID: <" + id + "@example.test>\r\nFrom: sender@example.test\r\nTo: recipient@example.test\r\nSubject: Photo\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=\"b1\"\r\n\r\n" +
		"--b1\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\nHere is the photo=21\r\n" +
		"--b1\r\nContent-Type: image/jpeg\r\nContent-Disposition: attachment; filename=\"photo.jpg\"\r\nContent-Transfer-Encoding: base64\r\n\r\n" +
		body.String() + "--b1--\r\n")
}

func referencedSaveVariant(content, markdown []byte) OperationVariant {
	digest := sha256.Sum256(content)
	return OperationVariant{Kind: "save_draft", DraftID: "drf_large", ExpectedRevision: "0", RFC5322Bytes: uint32(len(content)), RFC5322Digest: digest[:], BodyMarkdown: markdown}
}

func TestReferencedSaveDraftCodecIsCanonicalAndClosed(t *testing.T) {
	content := largeDraftRFC5322("drf_large", 600<<10)
	variant := referencedSaveVariant(content, []byte("**Here** is the photo!"))
	raw, err := encodeOperationVariantV1(variant)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(content)
	wantTail := fmt.Sprintf(`"kind":"save_draft","rfc5322Bytes":%d,"rfc5322Digest":"%s"}`, len(content), base64.RawURLEncoding.EncodeToString(digest[:]))
	if !bytes.HasSuffix(raw, []byte(wantTail)) || bytes.Contains(raw, []byte(`"rfc5322":`)) {
		t.Fatalf("referenced wire = %s", raw)
	}
	decoded, err := decodeOperationVariantV1(raw)
	if err != nil || decoded.RFC5322 != nil || !bytes.Equal(decoded.RFC5322Digest, digest[:]) || decoded.RFC5322Bytes != uint32(len(content)) || string(decoded.BodyMarkdown) != "**Here** is the photo!" {
		t.Fatalf("decoded = %#v, %v", decoded, err)
	}
	signed := testOperation(t, variant, bytes.Repeat([]byte{0x42}, 64))
	if wire, err := EncodeOperationV2(signed); err != nil || len(wire) > 2048 {
		t.Fatalf("a referenced save must stay small: %d bytes, %v", len(wire), err)
	}

	digestText := base64.RawURLEncoding.EncodeToString(digest[:])
	for name, wire := range map[string]string{
		"both bytes and digest": `{"draftID":"d","expectedRevision":"0","kind":"save_draft","rfc5322":"SGk","rfc5322Bytes":2,"rfc5322Digest":"` + digestText + `"}`,
		"neither":               `{"draftID":"d","expectedRevision":"0","kind":"save_draft","rfc5322Bytes":2}`,
		"short digest":          `{"draftID":"d","expectedRevision":"0","kind":"save_draft","rfc5322Bytes":2,"rfc5322Digest":"AAAA"}`,
		"padded digest":         `{"draftID":"d","expectedRevision":"0","kind":"save_draft","rfc5322Bytes":2,"rfc5322Digest":"` + digestText + `="}`,
		"zero size":             `{"draftID":"d","expectedRevision":"0","kind":"save_draft","rfc5322Bytes":0,"rfc5322Digest":"` + digestText + `"}`,
		"over 35 MiB":           `{"draftID":"d","expectedRevision":"0","kind":"save_draft","rfc5322Bytes":36700161,"rfc5322Digest":"` + digestText + `"}`,
		"keys out of order":     `{"draftID":"d","expectedRevision":"0","kind":"save_draft","rfc5322Digest":"` + digestText + `","rfc5322Bytes":2}`,
	} {
		if _, err := decodeOperationVariantV1([]byte(wire)); err == nil {
			t.Fatalf("%s: decoded", name)
		}
	}
	atLimit := `{"draftID":"d","expectedRevision":"0","kind":"save_draft","rfc5322Bytes":36700160,"rfc5322Digest":"` + digestText + `"}`
	if _, err := decodeOperationVariantV1([]byte(atLimit)); err != nil {
		t.Fatalf("a 35 MiB reference was refused: %v", err)
	}

	if _, err := encodeOperationVariantV1(referencedSaveVariant(content, bytes.Repeat([]byte("a"), maxReferencedDraftMarkdownBytes))); err != nil {
		t.Fatalf("96 KiB of Markdown beside a digest was refused: %v", err)
	}
	if _, err := encodeOperationVariantV1(referencedSaveVariant(content, bytes.Repeat([]byte("a"), maxReferencedDraftMarkdownBytes+1))); err == nil {
		t.Fatal("Markdown over 96 KiB beside a digest was accepted")
	}
	both := referencedSaveVariant(content, nil)
	both.RFC5322 = content[:10]
	if _, err := encodeOperationVariantV1(both); err == nil {
		t.Fatal("a variant with both bytes and a digest was encoded")
	}
	other := OperationVariant{Kind: "delete_draft", DraftID: "d", ExpectedRevision: "1", RFC5322Digest: digest[:]}
	if _, err := encodeOperationVariantV1(other); err == nil {
		t.Fatal("a digest on another variant was encoded")
	}
}

func TestParseVerifiedReferencedDraftBindsTheSignedDigest(t *testing.T) {
	logical := mutationVerifierMailbox(t, 93)
	destination := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 97}, ExpectedUIDValidity: 17}
	now := time.Date(2026, 10, 25, 9, 0, 0, 0, time.UTC)
	content := largeDraftRFC5322("drf_large", 2<<20)
	variant := referencedSaveVariant(content, []byte("**Here**"))
	variant.RFC5322 = content
	verified, err := parseVerifiedDraftV1(logical, variant, destination, now)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(content)
	if !bytes.Equal(verified.Draft.RFC5322, content) || !bytes.Equal(verified.Draft.ContentDigest, digest[:]) || verified.Draft.MarkdownBody != "**Here**" || verified.Draft.Subject != "Photo" {
		t.Fatalf("verified draft = %d bytes, digest %x, %q", len(verified.Draft.RFC5322), verified.Draft.ContentDigest, verified.Draft.Subject)
	}
	if verified.Draft.Body != "Here is the photo!\r\n" && verified.Draft.Body != "Here is the photo!" {
		t.Fatalf("a body over 1 MiB keeps its first text part, got %q", verified.Draft.Body)
	}
	tampered := variant
	tampered.RFC5322 = append([]byte(nil), content...)
	tampered.RFC5322[len(tampered.RFC5322)-10] ^= 1
	if _, err := parseVerifiedDraftV1(logical, tampered, destination, now); err == nil {
		t.Fatal("bytes that do not hash to the signed digest were parsed")
	}
	short := variant
	short.RFC5322 = content[:len(content)-1]
	if _, err := parseVerifiedDraftV1(logical, short, destination, now); err == nil {
		t.Fatal("bytes shorter than the signed size were parsed")
	}
	unresolved := referencedSaveVariant(content, nil)
	if _, err := parseVerifiedDraftV1(logical, unresolved, destination, now); err == nil {
		t.Fatal("a reference without its bytes was parsed")
	}
	small := []byte("Message-ID: <drf_small@example.test>\r\nFrom: sender@example.test\r\nTo: recipient@example.test\r\n\r\nHi")
	smallVariant := referencedSaveVariant(small, nil)
	smallVariant.RFC5322 = small
	if parsed, err := parseVerifiedDraftV1(logical, smallVariant, destination, now); err != nil || parsed.Draft.Body != "Hi" {
		t.Fatalf("a small referenced draft = %#v, %v", parsed.Draft, err)
	}
}

func TestDraftTextBodyBoundsALargeBody(t *testing.T) {
	header := "Content-Type: multipart/mixed; boundary=\"x\""
	parsed := func(contentType string) map[string][]string {
		return map[string][]string{"Content-Type": {contentType}}
	}
	big := strings.Repeat("é", mail.MaxTextBytes) // two bytes each: over the bound
	if got := draftTextBody(parsed("text/plain; charset=utf-8"), []byte(big)); len(got) > mail.MaxTextBytes || len(got) < mail.MaxTextBytes-1 || !strings.HasPrefix(big, got) {
		t.Fatalf("a long plain body = %d bytes", len(got))
	}
	multipart := "--x\r\nContent-Type: image/png\r\nContent-Transfer-Encoding: base64\r\n\r\n" + strings.Repeat("QUFB", mail.MaxTextBytes/4+1) + "\r\n--x\r\nContent-Type: text/plain\r\nContent-Transfer-Encoding: base64\r\n\r\nSGVsbG8=\r\n--x--\r\n"
	if got := draftTextBody(parsed(strings.TrimPrefix(header, "Content-Type: ")), []byte(multipart)); got != "Hello" {
		t.Fatalf("first text part = %q", got)
	}
	attachmentsOnly := "--x\r\nContent-Type: text/plain\r\nContent-Disposition: attachment\r\n\r\n" + strings.Repeat("a", mail.MaxTextBytes) + "\r\n--x--\r\n"
	if got := draftTextBody(parsed(strings.TrimPrefix(header, "Content-Type: ")), []byte(attachmentsOnly)); got != "" {
		t.Fatalf("a text attachment is not the body: %d bytes", len(got))
	}
	if got := draftTextBody(parsed("text/plain"), []byte("short")); got != "short" {
		t.Fatalf("a small body changed: %q", got)
	}
}

func TestMutationResolverReadsAReferencedSaveFromItsUpload(t *testing.T) {
	principal := mutationVerifierPrincipal(t)
	logical := mutationVerifierMailbox(t, 94)
	content := largeDraftRFC5322("drf_large", 700<<10)
	digest := sha256.Sum256(content)
	_, unsigned := mutationVerifierOperationWithVariant(t, principal, logical, "referenced-save", referencedSaveVariant(content, nil))
	operation := Operation{Unsigned: unsigned, Signature: make([]byte, 64)}
	store := &mutationResolutionStoreStub{
		destinations: map[provider.SpecialUse]provider.MailboxRef{provider.SpecialUseDrafts: {Logical: logical, Provider: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}, ExpectedUIDValidity: 17}},
		uploads:      map[[sha256.Size]byte][]byte{digest: content},
	}
	resolver, err := newMutationSemanticResolver(store, func() time.Time { return time.Date(2026, 10, 25, 9, 0, 0, 0, time.UTC) })
	if err != nil {
		t.Fatal(err)
	}
	child, err := resolver.ResolveOperationOrdinal(context.Background(), principal, operation, 0)
	if err != nil || child.Draft == nil || !bytes.Equal(child.Draft.Draft.RFC5322, content) || !bytes.Equal(child.Draft.Draft.ContentDigest, digest[:]) || store.uploadCalls != 1 {
		t.Fatalf("resolved = %#v, %v (upload reads %d)", child.Draft, err, store.uploadCalls)
	}
	if operation.Unsigned.Variant.RFC5322 != nil {
		t.Fatal("resolving changed the signed operation")
	}

	missing := &mutationResolutionStoreStub{destinations: store.destinations}
	resolver, _ = newMutationSemanticResolver(missing, time.Now)
	if _, err := resolver.ResolveOperationOrdinal(context.Background(), principal, operation, 0); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("a missing upload = %v; want not found (a terminal conflict)", err)
	}
	broken := &mutationResolutionStoreStub{destinations: store.destinations, uploadErr: errors.New("database down")}
	resolver, _ = newMutationSemanticResolver(broken, time.Now)
	if _, err := resolver.ResolveOperationOrdinal(context.Background(), principal, operation, 0); err == nil || errors.Is(err, mail.ErrNotFound) || errors.Is(err, mail.ErrConflict) {
		t.Fatalf("a repository failure = %v; must stay retryable", err)
	}
}

func TestDraftUploadCodecs(t *testing.T) {
	digest := sha256.Sum256([]byte("content"))
	digestText := base64.RawURLEncoding.EncodeToString(digest[:])
	read := DraftUploadReadRequest{Digest: digest, TotalBytes: 600 << 10}
	raw, err := EncodeDraftUploadReadRequestV1(read)
	want := `{"digest":"` + digestText + `","kind":"node-sync.draft-upload-read-request.v1","totalBytes":614400}`
	if err != nil || string(raw) != want {
		t.Fatalf("read request = %s, %v", raw, err)
	}
	if decoded, err := DecodeDraftUploadReadRequestV1(raw); err != nil || decoded != read {
		t.Fatalf("read round trip = %#v, %v", decoded, err)
	}

	first := DraftUploadChunk{Digest: digest, TotalBytes: 600 << 10, Offset: 0, Chunk: bytes.Repeat([]byte{'a'}, draftUploadChunkBytes)}
	raw, err = EncodeDraftUploadChunkV1(first)
	if err != nil || !bytes.HasPrefix(raw, []byte(`{"chunk":"YWFh`)) || !bytes.HasSuffix(raw, []byte(`","chunkBytes":524288,"digest":"`+digestText+`","kind":"node-sync.draft-upload-chunk.v1","offset":0,"totalBytes":614400}`)) || len(raw) > 1<<20 {
		t.Fatalf("chunk wire = %d bytes, %v", len(raw), err)
	}
	if decoded, err := DecodeDraftUploadChunkV1(raw); err != nil || !bytes.Equal(decoded.Chunk, first.Chunk) || decoded.Offset != 0 {
		t.Fatalf("chunk round trip = %v", err)
	}
	last := DraftUploadChunk{Digest: digest, TotalBytes: 600 << 10, Offset: draftUploadChunkBytes, Chunk: bytes.Repeat([]byte{'b'}, 600<<10-draftUploadChunkBytes)}
	if raw, err := EncodeDraftUploadChunkV1(last); err != nil {
		t.Fatal(err)
	} else if decoded, err := DecodeDraftUploadChunkV1(raw); err != nil || !bytes.Equal(decoded.Chunk, last.Chunk) {
		t.Fatalf("last chunk round trip = %v", err)
	}
	for name, value := range map[string]DraftUploadChunk{
		"short middle chunk": {Digest: digest, TotalBytes: 2 << 20, Offset: 0, Chunk: []byte("short")},
		"unaligned offset":   {Digest: digest, TotalBytes: 2 << 20, Offset: 1, Chunk: bytes.Repeat([]byte{'a'}, draftUploadChunkBytes)},
		"past the end":       {Digest: digest, TotalBytes: 10, Offset: draftUploadChunkBytes, Chunk: []byte("a")},
		"long last chunk":    {Digest: digest, TotalBytes: 10, Offset: 0, Chunk: bytes.Repeat([]byte{'a'}, 11)},
		"zero total":         {Digest: digest, TotalBytes: 0, Offset: 0, Chunk: []byte("a")},
		"over 35 MiB":        {Digest: digest, TotalBytes: maxDraftBytes + 1, Offset: 0, Chunk: bytes.Repeat([]byte{'a'}, draftUploadChunkBytes)},
	} {
		if _, err := EncodeDraftUploadChunkV1(value); err == nil {
			t.Fatalf("%s: encoded", name)
		}
	}
	chunkWire := func(chunk string, chunkBytes, offset, total int) string {
		return fmt.Sprintf(`{"chunk":"%s","chunkBytes":%d,"digest":"%s","kind":"node-sync.draft-upload-chunk.v1","offset":%d,"totalBytes":%d}`, chunk, chunkBytes, digestText, offset, total)
	}
	if _, err := DecodeDraftUploadChunkV1([]byte(chunkWire("YWJj", 3, 0, 3))); err != nil {
		t.Fatalf("a whole small upload in one chunk was refused: %v", err)
	}
	for name, wire := range map[string]string{
		"count mismatch":    chunkWire("YWJj", 2, 0, 2),
		"bytes mismatch":    chunkWire("YWJj", 3, 0, 4),
		"padded chunk":      chunkWire("YWI=", 2, 0, 2),
		"unaligned offset":  chunkWire("YWJj", 3, 1, 4),
		"offset past total": chunkWire("YWJj", 3, 524288, 3),
		"zero total":        chunkWire("YWJj", 3, 0, 0),
		"wrong kind":        strings.Replace(chunkWire("YWJj", 3, 0, 3), "draft-upload-chunk", "draft-upload", 1),
		"extra field":       strings.Replace(chunkWire("YWJj", 3, 0, 3), `"kind"`, `"extra":1,"kind"`, 1),
	} {
		if _, err := DecodeDraftUploadChunkV1([]byte(wire)); err == nil {
			t.Fatalf("%s: decoded", name)
		}
	}

	status := DraftUploadStatus{Digest: digest, TotalBytes: 600 << 10, ReceivedBytes: draftUploadChunkBytes}
	raw, err = EncodeDraftUploadStatusV1(status)
	if err != nil || string(raw) != `{"digest":"`+digestText+`","kind":"node-sync.draft-upload.v1","receivedBytes":524288,"totalBytes":614400}` {
		t.Fatalf("status = %s, %v", raw, err)
	}
	if decoded, err := DecodeDraftUploadStatusV1(raw); err != nil || decoded != status {
		t.Fatalf("status round trip = %#v, %v", decoded, err)
	}
	for name, value := range map[string]DraftUploadStatus{
		"over total":    {Digest: digest, TotalBytes: 10, ReceivedBytes: 11},
		"partial chunk": {Digest: digest, TotalBytes: 2 << 20, ReceivedBytes: 10},
	} {
		if _, err := EncodeDraftUploadStatusV1(value); err == nil {
			t.Fatalf("%s: encoded", name)
		}
	}
}

func TestHeldDraftReferencedFormAndChunkCodecs(t *testing.T) {
	content := largeDraftRFC5322("drf_large", 300<<10)
	digest := sha256.Sum256(content)
	held := HeldDraft{DraftID: "drf_large", Revision: "3", RFC5322Bytes: uint32(len(content)), RFC5322Digest: digest[:], BodyMarkdown: []byte("**Hi**")}
	raw, err := EncodeHeldDraftV1(held)
	want := fmt.Sprintf(`{"bodyMarkdown":"KipIaSoq","bodyMarkdownBytes":6,"draftID":"drf_large","kind":"node-sync.held-draft.v1","revision":"3","rfc5322Bytes":%d,"rfc5322Digest":"%s"}`, len(content), base64.RawURLEncoding.EncodeToString(digest[:]))
	if err != nil || string(raw) != want {
		t.Fatalf("referenced held draft = %s, %v", raw, err)
	}
	if decoded, err := DecodeHeldDraftV1(raw); err != nil || decoded.RFC5322 != nil || !bytes.Equal(decoded.RFC5322Digest, digest[:]) || decoded.RFC5322Bytes != uint32(len(content)) {
		t.Fatalf("referenced round trip = %#v, %v", decoded, err)
	}
	small := held
	small.RFC5322Bytes = 100
	if _, err := EncodeHeldDraftV1(small); err == nil {
		t.Fatal("a draft that fits inline was encoded by reference")
	}
	both := held
	both.RFC5322 = content
	if _, err := EncodeHeldDraftV1(both); err == nil {
		t.Fatal("a held draft with bytes and a digest was encoded")
	}
	inline := HeldDraft{DraftID: "drf_a", Revision: "6", RFC5322: []byte("Message-ID: <drf_a@plainpost.local>\r\n\r\nHi")}
	if raw, err := EncodeHeldDraftV1(inline); err != nil || !bytes.Contains(raw, []byte(`"rfc5322":"`)) || bytes.Contains(raw, []byte("rfc5322Digest")) {
		t.Fatalf("inline held draft = %s, %v", raw, err)
	}

	logical, _ := DecodeLogicalMailboxIDV1("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8")
	request := HeldDraftChunkRequest{LogicalMailboxID: logical, DraftID: "drf_large", Revision: "3", Offset: draftUploadChunkBytes}
	raw, err = EncodeHeldDraftChunkRequestV1(request)
	if err != nil || string(raw) != `{"draftID":"drf_large","kind":"node-sync.held-draft-chunk-request.v1","logicalMailboxID":"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8","offset":524288,"revision":"3"}` {
		t.Fatalf("chunk request = %s, %v", raw, err)
	}
	if decoded, err := DecodeHeldDraftChunkRequestV1(raw); err != nil || decoded != request {
		t.Fatalf("chunk request round trip = %#v, %v", decoded, err)
	}
	if _, err := DecodeHeldDraftChunkRequestV1(bytes.Replace(raw, []byte(`"offset":524288`), []byte(`"offset":1000`), 1)); err == nil {
		t.Fatal("an unaligned chunk request decoded")
	}
	if _, err := DecodeHeldDraftChunkRequestV1(bytes.Replace(raw, []byte(`"revision":"3"`), []byte(`"revision":"0"`), 1)); err == nil {
		t.Fatal("a zero revision decoded")
	}
	chunk := HeldDraftChunk{Offset: draftUploadChunkBytes, Chunk: []byte("abc")}
	raw, err = EncodeHeldDraftChunkV1(chunk)
	if err != nil || string(raw) != `{"chunk":"YWJj","chunkBytes":3,"kind":"node-sync.held-draft-chunk.v1","offset":524288}` {
		t.Fatalf("chunk = %s, %v", raw, err)
	}
	if decoded, err := DecodeHeldDraftChunkV1(raw); err != nil || !bytes.Equal(decoded.Chunk, chunk.Chunk) || decoded.Offset != chunk.Offset {
		t.Fatalf("chunk round trip = %#v, %v", decoded, err)
	}
	if _, err := EncodeHeldDraftChunkV1(HeldDraftChunk{Offset: 0, Chunk: bytes.Repeat([]byte{'a'}, draftUploadChunkBytes+1)}); err == nil {
		t.Fatal("an oversized held chunk was encoded")
	}
}

// heldDraftRangeFake is a heldDraftStore with the repository's range read.
type heldDraftRangeFake struct {
	fakeHeldDraftStore
	rangeCalls int
}

func (f *heldDraftRangeFake) ReadDraftContentRange(_ context.Context, _ identity.AccountID, id mail.DraftID, offset, length int64) (postgres.DraftContentRange, error) {
	f.rangeCalls++
	if id != f.draft.ID {
		return postgres.DraftContentRange{}, mail.ErrNotFound
	}
	end := min(int64(len(f.draft.RFC5322)), offset+length)
	var chunk []byte
	if offset < end {
		chunk = f.draft.RFC5322[offset:end]
	}
	return postgres.DraftContentRange{Revision: f.draft.Revision, LogicalMailbox: f.draft.LogicalMailbox.Bytes(), SyncState: f.draft.SyncState, Deleted: f.draft.DeletedAt != nil, TotalBytes: int64(len(f.draft.RFC5322)), Chunk: chunk}, nil
}

func TestReadHeldDraftServesALargeDraftByReferenceAndInChunks(t *testing.T) {
	logical, _ := DecodeLogicalMailboxIDV1("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8")
	other, _ := DecodeLogicalMailboxIDV1("AQECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8")
	content := largeDraftRFC5322("drf_large", 1300<<10)
	digest := sha256.Sum256(content)
	draft := mail.Draft{ID: "drf_large", Revision: 4, LogicalMailbox: logical, SyncState: mail.DraftAppended, MarkdownBody: "**Hi**", RFC5322: content, ContentDigest: digest[:]}
	for _, store := range []heldDraftStore{fakeHeldDraftStore{draft: draft, holder: true}, &heldDraftRangeFake{fakeHeldDraftStore: fakeHeldDraftStore{draft: draft, holder: true}}} {
		reader := heldDraftReader{store: store}
		held, err := reader.readHeldDraft(context.Background(), identity.AccountID{}, HeldDraftReadRequest{LogicalMailboxID: logical, DraftID: "drf_large"})
		if err != nil || held.RFC5322 != nil || !bytes.Equal(held.RFC5322Digest, digest[:]) || held.RFC5322Bytes != uint32(len(content)) || string(held.BodyMarkdown) != "**Hi**" {
			t.Fatalf("held = %#v, %v", held, err)
		}
		if _, err := EncodeHeldDraftV1(held); err != nil {
			t.Fatalf("the referenced held draft does not encode: %v", err)
		}
		var assembled []byte
		for offset := uint32(0); offset < held.RFC5322Bytes; offset += draftUploadChunkBytes {
			chunk, err := reader.readHeldDraftChunk(context.Background(), identity.AccountID{}, HeldDraftChunkRequest{LogicalMailboxID: logical, DraftID: "drf_large", Revision: held.Revision, Offset: offset})
			if err != nil || chunk.Offset != offset {
				t.Fatalf("chunk %d = %v", offset, err)
			}
			if _, err := EncodeHeldDraftChunkV1(chunk); err != nil {
				t.Fatalf("chunk %d does not encode: %v", offset, err)
			}
			assembled = append(assembled, chunk.Chunk...)
		}
		if sha256.Sum256(assembled) != digest {
			t.Fatal("the chunks do not reassemble the draft")
		}
		for name, request := range map[string]HeldDraftChunkRequest{
			"stale revision": {LogicalMailboxID: logical, DraftID: "drf_large", Revision: "3", Offset: 0},
			"other mailbox":  {LogicalMailboxID: other, DraftID: "drf_large", Revision: "4", Offset: 0},
			"unknown draft":  {LogicalMailboxID: logical, DraftID: "drf_x", Revision: "4", Offset: 0},
		} {
			if _, err := reader.readHeldDraftChunk(context.Background(), identity.AccountID{}, request); !errors.Is(err, errDraftNotFound) {
				t.Fatalf("%s: %v; want not found", name, err)
			}
		}
		if _, err := reader.readHeldDraftChunk(context.Background(), identity.AccountID{}, HeldDraftChunkRequest{LogicalMailboxID: logical, DraftID: "drf_large", Revision: "4", Offset: 8 * draftUploadChunkBytes}); ProblemCategory(err) != ProblemInvalidRequest {
			t.Fatalf("an offset past the end = %v; want invalid request", err)
		}
	}
	notHeld := heldDraftReader{store: fakeHeldDraftStore{draft: draft, holder: false}}
	if _, err := notHeld.readHeldDraftChunk(context.Background(), identity.AccountID{}, HeldDraftChunkRequest{LogicalMailboxID: logical, DraftID: "drf_large", Revision: "4", Offset: 0}); !errors.Is(err, errDraftNotFound) {
		t.Fatalf("a draft no job holds = %v; want not found", err)
	}
}

type fakeDraftUploadStore struct {
	received  int64
	err       error
	lastKey   postgres.DraftUploadKey
	lastChunk []byte
	offset    int64
}

func (f *fakeDraftUploadStore) DraftUploadReceived(_ context.Context, _ identity.AccountID, key postgres.DraftUploadKey, _ time.Time) (int64, error) {
	f.lastKey = key
	return f.received, f.err
}

func (f *fakeDraftUploadStore) PutDraftUploadChunk(_ context.Context, _ identity.AccountID, key postgres.DraftUploadKey, offset int64, chunk []byte, _ time.Time) (int64, error) {
	f.lastKey, f.offset, f.lastChunk = key, offset, chunk
	return f.received, f.err
}

func TestDraftUploadServiceMapsTheRepositoryOutcome(t *testing.T) {
	principal := clientAPIHTTPPrincipalForPolicy()
	current := currentAuthorityLoaderStub{state: accounttrust.Head{Checkpoint: trust.TrustCheckpoint{Epoch: principal.TrustEpoch, Revision: 1}, CommitWire: []byte("verified")}}
	digest := sha256.Sum256([]byte("abc"))
	chunk := DraftUploadChunk{Digest: digest, TotalBytes: 3, Offset: 0, Chunk: []byte("abc")}
	store := &fakeDraftUploadStore{received: 3}
	service := &Service{currentAuthority: current, draftUploads: store}
	if status, err := service.PutDraftUploadChunk(context.Background(), principal, chunk); err != nil || status != (DraftUploadStatus{Digest: digest, TotalBytes: 3, ReceivedBytes: 3}) || store.lastKey.TotalBytes != 3 || string(store.lastChunk) != "abc" {
		t.Fatalf("put = %#v, %v", status, err)
	}
	store.received = 0
	if status, err := service.ReadDraftUpload(context.Background(), principal, DraftUploadReadRequest{Digest: digest, TotalBytes: 3}); err != nil || status.ReceivedBytes != 0 {
		t.Fatalf("read of an unknown upload = %#v, %v", status, err)
	}
	for name, test := range map[string]struct {
		err    error
		want   NodeSyncProblem
		reason ProblemReason
	}{
		"chunk conflict":  {postgres.ErrDraftUploadChunkConflict, ProblemConflict, ReasonDraftUploadChunkConflict},
		"digest mismatch": {postgres.ErrDraftUploadDigestMismatch, ProblemConflict, ReasonDraftUploadDigestMismatch},
		"quota":           {postgres.ErrDraftUploadQuota, ProblemConflict, ReasonDraftUploadQuota},
		"corrupt":         {mail.ErrConflict, ProblemConflict, ""},
		"database":        {errors.New("down"), ProblemUnavailable, ""},
	} {
		store.err = test.err
		if _, err := service.PutDraftUploadChunk(context.Background(), principal, chunk); ProblemCategory(err) != test.want || ProblemReasonOf(err) != test.reason {
			t.Fatalf("%s: %v; want %s %q", name, err, test.want, test.reason)
		}
	}
	stale := currentAuthorityLoaderStub{state: accounttrust.Head{Checkpoint: trust.TrustCheckpoint{Epoch: principal.TrustEpoch + 1, Revision: 1}, CommitWire: []byte("verified")}}
	if _, err := (&Service{currentAuthority: stale, draftUploads: store}).PutDraftUploadChunk(context.Background(), principal, chunk); ProblemCategory(err) != ProblemConflict {
		t.Fatalf("a stale trust epoch = %v; want conflict", err)
	}
	if _, err := (&Service{currentAuthority: current}).PutDraftUploadChunk(context.Background(), principal, chunk); ProblemCategory(err) != ProblemUnavailable {
		t.Fatalf("no upload store = %v; want unavailable", err)
	}
}

type draftUploadRouteService struct {
	*clientAPIHTTPServiceSpy
	status    DraftUploadStatus
	err       error
	lastChunk DraftUploadChunk
	lastRead  DraftUploadReadRequest
	held      HeldDraftChunk
	heldErr   error
}

func (s *draftUploadRouteService) ReadDraftUpload(_ context.Context, _ sessionauth.Principal, request DraftUploadReadRequest) (DraftUploadStatus, error) {
	s.lastRead = request
	return s.status, s.err
}

func (s *draftUploadRouteService) PutDraftUploadChunk(_ context.Context, _ sessionauth.Principal, chunk DraftUploadChunk) (DraftUploadStatus, error) {
	s.lastChunk = chunk
	return s.status, s.err
}

func (s *draftUploadRouteService) ReadHeldDraftChunk(context.Context, sessionauth.Principal, HeldDraftChunkRequest) (HeldDraftChunk, error) {
	return s.held, s.heldErr
}

func TestDraftUploadAndHeldDraftChunkRoutes(t *testing.T) {
	digest := sha256.Sum256([]byte("abc"))
	digestText := base64.RawURLEncoding.EncodeToString(digest[:])
	service := &draftUploadRouteService{clientAPIHTTPServiceSpy: newClientAPIHTTPServiceSpy(t), status: DraftUploadStatus{Digest: digest, TotalBytes: 3, ReceivedBytes: 3}}
	chunkBody := `{"chunk":"YWJj","chunkBytes":3,"digest":"` + digestText + `","kind":"node-sync.draft-upload-chunk.v1","offset":0,"totalBytes":3}`
	wantStatus := `{"digest":"` + digestText + `","kind":"node-sync.draft-upload.v1","receivedBytes":3,"totalBytes":3}`
	if response := serveUserRecord(t, service, http.MethodPost, "/v1/draft-uploads/chunk", chunkBody); response.Code != http.StatusOK || response.Body.String() != wantStatus || string(service.lastChunk.Chunk) != "abc" {
		t.Fatalf("chunk = %d %s", response.Code, response.Body.String())
	}
	readBody := `{"digest":"` + digestText + `","kind":"node-sync.draft-upload-read-request.v1","totalBytes":3}`
	if response := serveUserRecord(t, service, http.MethodPost, "/v1/draft-uploads/read", readBody); response.Code != http.StatusOK || response.Body.String() != wantStatus || service.lastRead.TotalBytes != 3 {
		t.Fatalf("read = %d %s", response.Code, response.Body.String())
	}
	if response := serveUserRecord(t, service, http.MethodGet, "/v1/draft-uploads/read", readBody); response.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d", response.Code)
	}
	if response := serveUserRecord(t, service, http.MethodPost, "/v1/draft-uploads/chunk", strings.Replace(chunkBody, `"chunkBytes":3`, `"chunkBytes":2`, 1)); response.Code != http.StatusBadRequest {
		t.Fatalf("bad chunk = %d", response.Code)
	}
	if response := serveUserRecord(t, service, http.MethodPost, "/v1/draft-uploads/chunk", readBody); response.Code != http.StatusBadRequest {
		t.Fatalf("a read body on the chunk route = %d", response.Code)
	}
	service.err = serviceProblem(ProblemConflict)
	if response := serveUserRecord(t, service, http.MethodPost, "/v1/draft-uploads/chunk", chunkBody); response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), `"conflict"`) {
		t.Fatalf("conflict = %d %s", response.Code, response.Body.String())
	}
	for _, reason := range []ProblemReason{ReasonDraftUploadQuota, ReasonDraftUploadDigestMismatch, ReasonDraftUploadChunkConflict} {
		service.err = serviceProblemBecause(ProblemConflict, reason)
		want := `{"category":"conflict","kind":"node-sync.problem.v1","reason":"` + string(reason) + `"}`
		if response := serveUserRecord(t, service, http.MethodPost, "/v1/draft-uploads/chunk", chunkBody); response.Code != http.StatusConflict || response.Body.String() != want {
			t.Fatalf("%s = %d %s", reason, response.Code, response.Body.String())
		}
	}
	if !ReasonDraftUploadQuota.valid() || ReasonDraftUploadQuota.validForAccount() {
		t.Fatal("an upload reason is not a problem reason, or is an account reason")
	}
	if response := serveUserRecord(t, newClientAPIHTTPServiceSpy(t), http.MethodPost, "/v1/draft-uploads/chunk", chunkBody); response.Code != http.StatusServiceUnavailable {
		t.Fatalf("unsupported service = %d", response.Code)
	}

	service.held = HeldDraftChunk{Offset: 0, Chunk: []byte("abc")}
	heldBody := `{"draftID":"drf_a","kind":"node-sync.held-draft-chunk-request.v1","logicalMailboxID":"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8","offset":0,"revision":"6"}`
	if response := serveUserRecord(t, service, http.MethodPost, "/v1/held-drafts/chunk", heldBody); response.Code != http.StatusOK || response.Body.String() != `{"chunk":"YWJj","chunkBytes":3,"kind":"node-sync.held-draft-chunk.v1","offset":0}` {
		t.Fatalf("held chunk = %d %s", response.Code, response.Body.String())
	}
	service.heldErr = errDraftNotFound
	if response := serveUserRecord(t, service, http.MethodPost, "/v1/held-drafts/chunk", heldBody); response.Code != http.StatusNotFound || !strings.Contains(response.Body.String(), `"conflict"`) {
		t.Fatalf("held chunk not found = %d %s", response.Code, response.Body.String())
	}
	if response := serveUserRecord(t, newClientAPIHTTPServiceSpy(t), http.MethodPost, "/v1/held-drafts/chunk", heldBody); response.Code != http.StatusServiceUnavailable {
		t.Fatalf("unsupported held service = %d", response.Code)
	}
}

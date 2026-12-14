package device

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
)

// mailWithParts is a message with a small PDF, a large archive and a large inline image (the two large ones over
// LazyAttachmentBytes): the bytes of each, by filename.
func mailWithParts(messageID string) (raw []byte, parts map[string][]byte) {
	wrapped := func(payload []byte) string {
		encoded := base64.StdEncoding.EncodeToString(payload)
		var b strings.Builder
		for len(encoded) > 76 {
			b.WriteString(encoded[:76] + "\r\n")
			encoded = encoded[76:]
		}
		return b.String() + encoded + "\r\n"
	}
	parts = map[string][]byte{
		"report.pdf":  []byte("%PDF-1.4 a small report\n"),
		"archive.zip": bytes.Repeat([]byte("large archive payload 0123456789\n"), 40_000),      // 1.32 MB
		"photo.jpg":   bytes.Repeat([]byte{0xFF, 0xD8, 0x11, 0x22, 0x33, 0x44, 0x55}, 180_000), // 1.26 MB
	}
	raw = []byte("Message-ID: " + messageID + "\r\nFrom: Ann <ann@example.test>\r\nTo: " + testEmail +
		"\r\nSubject: Photos\r\nDate: Mon, 2 Nov 2026 11:00:00 +0000\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=b1\r\n\r\n" +
		"--b1\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<p>See <img src=\"cid:photo1@example.test\"></p>\r\n" +
		"--b1\r\nContent-Type: application/pdf; name=report.pdf\r\nContent-Disposition: attachment; filename=report.pdf\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" + wrapped(parts["report.pdf"]) +
		"--b1\r\nContent-Type: application/zip; name=archive.zip\r\nContent-Disposition: attachment; filename=archive.zip\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" + wrapped(parts["archive.zip"]) +
		"--b1\r\nContent-Type: image/jpeg; name=photo.jpg\r\nContent-Disposition: inline; filename=photo.jpg\r\n" +
		"Content-ID: <photo1@example.test>\r\nContent-Transfer-Encoding: base64\r\n\r\n" + wrapped(parts["photo.jpg"]) +
		"--b1--\r\n")
	return raw, parts
}

func partFetches(f *fixture) int {
	n := 0
	for _, command := range f.server.Commands() {
		if strings.HasPrefix(command, "UID FETCH ") && strings.Contains(command, "BODY.PEEK[") &&
			!strings.Contains(command, "HEADER") && !strings.Contains(command, "BODY.PEEK[1]") {
			n++
		}
	}
	return n
}

// Issue #60: a part over LazyAttachmentBytes is not downloaded with its message. The sync stores it without bytes,
// with the size the server declares; a part at or below the bound arrives with the mail. Opening the large part
// downloads it from the server and stores it; opening the message downloads the images its body shows. Nothing
// else is read.
func TestLargeAttachmentsDownloadWhenOpened(t *testing.T) {
	raw, parts := mailWithParts("<lazy@example.test>")
	f := newFixture(t, defaultMailboxes([]providertest.Message{{Raw: raw}}, nil))
	f.sync(Request{})
	ctx := context.Background()
	id := f.subjectID("Photos")
	rows := map[string]map[string]any{}
	for _, row := range f.rows(`SELECT filename, part_path, byte_count, sha256, length(payload) AS held FROM incoming_message_attachments`) {
		rows[row["filename"].(string)] = row
	}
	if small := rows["report.pdf"]; small["held"] != int64(len(parts["report.pdf"])) || small["sha256"] == "" {
		t.Fatalf("the small part: %v, want it downloaded with the mail", small)
	}
	for _, name := range []string{"archive.zip", "photo.jpg"} {
		row := rows[name]
		declared, actual := row["byte_count"].(int64), int64(len(parts[name]))
		if row["held"] != int64(0) || row["sha256"] != "" || declared < actual-64 || declared > actual+64 {
			t.Fatalf("%s: %v, want no bytes and about %d declared", name, row, actual)
		}
	}
	metadata, err := f.store.MessageAttachments(ctx, id)
	if err != nil || len(metadata) != 3 || metadata[0].Pending || !metadata[1].Pending || !metadata[2].Pending {
		t.Fatalf("metadata %+v, %v; want the two large parts pending", metadata, err)
	}
	if _, found, err := f.store.AttachmentBytes(ctx, id, rows["archive.zip"]["part_path"].(string), 0, 10); err != nil || found {
		t.Fatalf("a pending part's bytes: found %v, %v; want none to give", found, err)
	}
	inline, err := f.store.InlineImageParts(ctx, id, 5<<20)
	if err != nil || len(inline) != 1 || !inline[0].Pending || len(inline[0].Data) != 0 {
		t.Fatalf("inline images %+v, %v; want the photo pending", inline, err)
	}

	// Opening the attachment downloads that part alone.
	before := partFetches(f)
	changesBefore := f.count(`SELECT count(*) FROM core_changes`)
	archive := rows["archive.zip"]["part_path"].(string)
	result, err := f.engine.DownloadAttachments(ctx, AttachmentDownload{AccountID: testAccount, MessageID: id, PartPaths: []string{archive}})
	if err != nil || result.Outcome != AttachmentsDownloaded || len(result.Stored) != 1 || result.Stored[0] != archive {
		t.Fatalf("download = %+v, %v", result, err)
	}
	if fetched := partFetches(f) - before; fetched != 1 {
		t.Fatalf("part fetches = %d, want the one part: %v", fetched, f.server.Commands())
	}
	data, found, err := f.store.AttachmentBytes(ctx, id, archive, 0, int64(len(parts["archive.zip"]))+10)
	if err != nil || !found || !bytes.Equal(data, parts["archive.zip"]) {
		t.Fatalf("the downloaded bytes: %d of %d, found %v, %v", len(data), len(parts["archive.zip"]), found, err)
	}
	digest := sha256.Sum256(parts["archive.zip"])
	metadata, _ = f.store.MessageAttachments(ctx, id)
	if metadata[1].Pending || metadata[1].ByteCount != int64(len(parts["archive.zip"])) || metadata[1].SHA256 != hex.EncodeToString(digest[:]) || !metadata[2].Pending {
		t.Fatalf("after the download: %+v", metadata)
	}
	if f.count(`SELECT count(*) FROM core_changes`) != changesBefore+1 {
		t.Fatal("the download didn't log the message as changed")
	}
	// Asked again, it has nothing to do and reads nothing.
	before = partFetches(f)
	if again, err := f.engine.DownloadAttachments(ctx, AttachmentDownload{AccountID: testAccount, MessageID: id, PartPaths: []string{archive}}); err != nil || again.Outcome != AttachmentsDownloaded || len(again.Stored) != 0 || partFetches(f) != before {
		t.Fatalf("a second download = %+v, %v", again, err)
	}

	// Opening the message downloads the images its body can show.
	result, err = f.engine.DownloadAttachments(ctx, AttachmentDownload{AccountID: testAccount, MessageID: id, InlineWithin: 5 << 20})
	if err != nil || result.Outcome != AttachmentsDownloaded || len(result.Stored) != 1 {
		t.Fatalf("inline download = %+v, %v", result, err)
	}
	inline, _ = f.store.InlineImageParts(ctx, id, 5<<20)
	if len(inline) != 1 || inline[0].Pending || !bytes.Equal(inline[0].Data, parts["photo.jpg"]) {
		t.Fatalf("the inline image after its download: pending %v, %d bytes", inline[0].Pending, len(inline[0].Data))
	}

	// The message moves (another client archives it), so the sync reads it again from its new copy: what was
	// downloaded stays.
	f.moveOnServer("1", "Archive")
	f.sync(Request{Mailboxes: []string{"INBOX", "Archive"}})
	if copies, _ := f.copiesIn(id, "Archive"); copies != 1 {
		t.Fatalf("copies in Archive = %d, want the moved message synced there", copies)
	}
	if n := f.count(`SELECT count(*) FROM incoming_message_attachments WHERE message_id = ? AND length(payload) > 0`, id); n != 3 {
		t.Fatalf("parts with bytes after the message synced again = %d, want 3", n)
	}
}

// A download says why it stored nothing: the server can't be read now (the part keeps waiting), or it has no copy of
// the message any more.
func TestAnAttachmentDownloadSaysWhyItFailed(t *testing.T) {
	raw, _ := mailWithParts("<lazy2@example.test>")
	f := newFixture(t, defaultMailboxes([]providertest.Message{{Raw: raw}}, nil))
	f.sync(Request{})
	ctx := context.Background()
	id := f.subjectID("Photos")
	metadata, err := f.store.MessageAttachments(ctx, id)
	if err != nil || len(metadata) != 3 {
		t.Fatalf("metadata %+v, %v", metadata, err)
	}
	archive := metadata[1].PartPath
	ask := func() AttachmentDownloadResult {
		t.Helper()
		result, err := f.engine.DownloadAttachments(ctx, AttachmentDownload{AccountID: testAccount, MessageID: id, PartPaths: []string{archive}})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	// The message left the server (another client deleted it): nothing to download from.
	if !f.server.Remove("INBOX", 1) {
		t.Fatal("the fixture has no such message")
	}
	if result := ask(); result.Outcome != AttachmentsGone || len(result.Stored) != 0 {
		t.Fatalf("gone from the server: %+v", result)
	}
	// The server can't be reached.
	_ = f.server.Close()
	if result := ask(); result.Outcome != AttachmentsUnavailable || len(result.Stored) != 0 {
		t.Fatalf("an unreachable server: %+v", result)
	}
	if still, _ := f.store.MessageAttachments(ctx, id); !still[1].Pending {
		t.Fatal("the part is no longer waiting")
	}
}

package attachment

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestAttachmentInfoRedactsStorageIdentity catches accidental expansion of the
// caller-facing availability value into a storage, cryptographic, or backend
// diagnostic payload.
func TestAttachmentInfoRedactsStorageIdentity(t *testing.T) {
	info := newAttachmentInfo(AttachmentAvailable, 1234, true)
	encoded, err := json.Marshal(info)
	if err != nil {
		t.Fatal("marshal safe attachment availability")
	}
	text := string(encoded) + " " + info.String() + " " + info.GoString()
	for _, forbidden := range []string{"1234", "digest", "blob", "object", "path", "bucket", "version", "key"} {
		if strings.Contains(strings.ToLower(text), forbidden) {
			t.Fatal("attachment availability value exposed storage identity")
		}
	}
	if info.State() != AttachmentAvailable || info.Size() != 1234 || !info.HasVerifiedDigest() {
		t.Fatal("redacted attachment availability value lost its caller-visible facts")
	}
}

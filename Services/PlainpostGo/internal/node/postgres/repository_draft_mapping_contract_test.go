package postgres

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestDraftAttachmentMappingCannotWriteCanonicalProjection protects the
// Task 5/Task 6 ownership boundary independently of a live PostgreSQL
// service. Draft attachment persistence may resolve an authoritative raw
// membership and create remote bindings, but cannot manufacture, overwrite,
// or retarget canonical projection rows.
func TestDraftAttachmentMappingCannotWriteCanonicalProjection(t *testing.T) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate contract test source")
	}
	contents, err := os.ReadFile(filepath.Join(filepath.Dir(file), "repository.go"))
	if err != nil {
		t.Fatal(err)
	}
	source := string(contents)
	start := strings.Index(source, "func persistDraftAttachmentProjection(")
	end := strings.Index(source[start:], "\nfunc (r *Repository) ReadDraft(")
	if start < 0 || end < 0 {
		t.Fatal("locate draft attachment mapping implementation")
	}
	mapping := source[start : start+end]
	for _, required := range []string{
		"SELECT membership.message_id",
		"provider.active",
		"membership.logical_mailbox=$2",
		"membership.provider_mailbox_id=$3",
		"membership.epoch=$4",
		"membership.raw_id=$5",
		"ensureProjectionAttachmentBindings",
		"mail.ErrConflict",
	} {
		if !strings.Contains(mapping, required) {
			t.Fatalf("draft attachment mapping omitted required authority boundary %q", required)
		}
	}
	for _, forbidden := range []string{
		"node_messages",
		"INSERT INTO node_memberships",
		"UPDATE node_memberships",
		"replayProjectionAttachments",
		"draft.RFCMessageID)",
	} {
		if strings.Contains(mapping, forbidden) {
			t.Fatalf("draft attachment mapping must not fabricate canonical projection via %q", forbidden)
		}
	}
}

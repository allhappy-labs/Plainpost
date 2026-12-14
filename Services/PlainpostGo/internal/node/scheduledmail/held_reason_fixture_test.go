package scheduledmail

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The apps decide "not sent" by this exact text, so both sides pin it to the shared vector.
func TestHeldSendReasonMatchesFixture(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "Protocol", "node-sync-v1", "fixtures", "platform-v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `\"lastError\":\"`+HeldSendReason+`\"`) {
		t.Fatalf("no vector carries %q", HeldSendReason)
	}
}

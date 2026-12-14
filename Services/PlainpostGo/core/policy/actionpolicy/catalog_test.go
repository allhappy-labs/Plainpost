package actionpolicy

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/gen/mailactionsv1"
)

// requiredExtras are the required members beyond kind and messageIDs, per action.
var requiredExtras = map[string]map[string]any{
	"mail.move":         {"destination": "Receipts"},
	"mail.label_add":    {"labelID": "lbl_work"},
	"mail.label_remove": {"labelID": "lbl_work"},
}

func actionJSON(t *testing.T, id string, targets int) []byte {
	t.Helper()
	ids := make([]string, targets)
	for i := range ids {
		ids[i] = fmt.Sprintf("m%d", i+1)
	}
	members := map[string]any{"kind": id, "messageIDs": ids}
	for name, value := range requiredExtras[id] {
		members[name] = value
	}
	raw, err := json.Marshal(members)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// Every catalogue entry is an action Validate and Inverse handle, its targets.max is the schema's maxItems, and
// undoing it is offered for the client-runtime design's 10 minutes (owner decision O1 b).
func TestCatalogEntriesAreHandled(t *testing.T) {
	roles := Roles{Inbox: "INBOX", Archive: "Archive", Trash: "Trash", Junk: "Junk"}
	now := time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC)
	for id := range requiredExtras {
		if _, ok := Entry(id); !ok {
			t.Fatalf("requiredExtras names %q, which isn't catalogued", id)
		}
	}
	for _, entry := range mailactionsv1.Catalog() {
		max := int(entry.Targets.Max)
		action, err := Validate(actionJSON(t, entry.ID, max))
		if err != nil {
			t.Fatalf("%s with %d targets: %v", entry.ID, max, err)
		}
		var refused *ValidationError
		if _, err := Validate(actionJSON(t, entry.ID, max+1)); !errors.As(err, &refused) || refused.Reason != ValidationTooMany {
			t.Fatalf("%s with %d targets: %v, want too_many (targets.max and maxItems disagree)", entry.ID, max+1, err)
		}
		if kind, err := kindOf(action); err != nil || kind != entry.ID {
			t.Fatalf("%s decoded as %q (%v)", entry.ID, kind, err)
		}
		undo, err := Inverse(action, Before{Roles: roles}, now)
		if err != nil {
			t.Fatalf("%s: %v", entry.ID, err)
		}
		if entry.Undo.WindowSeconds != 600 || !undo.ExpiresAt.Equal(now.Add(10*time.Minute)) {
			t.Fatalf("%s: undo window %ds, expires %s", entry.ID, entry.Undo.WindowSeconds, undo.ExpiresAt)
		}
	}
}

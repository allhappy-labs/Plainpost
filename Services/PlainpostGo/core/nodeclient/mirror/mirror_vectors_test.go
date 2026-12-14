package mirror

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// TestVectorMirrorPass is the Go reader of node-client-v1's mirror-pass-v1 (P6-m): each scenario runs Mirror over
// nodetest's scripted Node and the core store, and each step's trace entry (the pass or hydrate result, the Node
// requests, request bodies under pinWire, what each commit handed the store, the mirror the store holds) must
// equal the Swift capture's.
func TestVectorMirrorPass(t *testing.T) {
	result := contracttest.Run(t, "node-client-v1", "mirror-pass-v1.json", runMirrorPassVector)
	if result.Ran == 0 {
		t.Fatal("no mirror-pass-v1 case ran")
	}
}

type mirrorPassInput struct {
	Kind  string `json:"kind"`
	Setup struct {
		Accounts []*string `json:"accounts"`
		Listed   []int     `json:"listed"`
		PageSize *int      `json:"pageSize"`
		Window   *int      `json:"window"`
		PinWire  bool      `json:"pinWire"`
		// PinConversationKeys also pins each mirrored message's stored conversation key.
		PinConversationKeys bool `json:"pinConversationKeys"`
	} `json:"setup"`
	Steps []json.RawMessage `json:"steps"`
}

// mirrorStep is the arguments of the ops the reader runs itself (the Node's are the Scripter's).
type mirrorStep struct {
	Op      string `json:"op"`
	Account *int   `json:"account"`
	Mode    string `json:"mode"`
	Limit   *int   `json:"limit"`
	Path    string `json:"path"`
}

func runMirrorPassVector(t *testing.T, c contracttest.Case) {
	var input mirrorPassInput
	c.DecodeInput(t, &input)
	if input.Kind != "scenario" {
		t.Fatalf("kind %q", input.Kind)
	}
	var expect struct {
		Trace []json.RawMessage `json:"trace"`
	}
	c.DecodeExpect(t, &expect)
	if len(expect.Trace) != len(input.Steps) {
		t.Fatalf("%d trace entries for %d steps", len(expect.Trace), len(input.Steps))
	}
	modes := []string{}
	for _, mode := range input.Setup.Accounts {
		if mode == nil {
			modes = append(modes, "")
		} else {
			modes = append(modes, *mode)
		}
	}
	if len(modes) == 0 {
		modes = []string{"node"}
	}
	h := newHarness(t, modes)
	if input.Setup.Listed != nil {
		listed := []any{}
		for _, index := range input.Setup.Listed {
			listed = append(listed, index)
		}
		raw, _ := json.Marshal(map[string]any{"op": "listedAccounts", "accounts": listed})
		if _, err := h.scripter.Apply(raw); err != nil {
			t.Fatal(err)
		}
	}
	pageSize := 50
	if input.Setup.PageSize != nil {
		pageSize = *input.Setup.PageSize
	}
	var commits []Commit
	config := Config{Store: h.db, NodeID: h.nodeID, Client: NewClient(captureSenderSession{h.session}), PageSize: pageSize, Clock: h.clock,
		Jitter: func() float64 { return 1 }, Observe: func(c Commit) { commits = append(commits, c) }}
	// window is the account's current window (a window step changes it; nil keeps the account whole on a device
	// that keeps a window, the iPhone's Keep on this device: All).
	var window *int
	if input.Setup.Window != nil {
		limit := *input.Setup.Window
		window = &limit
		config.Window = func(string) (int, bool) {
			if window == nil {
				return 0, false
			}
			return *window, true
		}
	}
	m := New(config)
	h.node.ClearRequests()
	var observedTrace []map[string]any
	for index, raw := range input.Steps {
		entry := map[string]any{}
		var step mirrorStep
		if err := json.Unmarshal(raw, &step); err != nil {
			t.Fatal(err)
		}
		switch step.Op {
		case "flip", "pass", "hydrate", "window", "pageOlder":
			strict(t, raw, step.Op)
		}
		switch step.Op {
		case "flip":
			account := 0
			if step.Account != nil {
				account = *step.Account
			}
			h.flip(account, step.Mode)
		case "window":
			// The user changed Keep on this device: limit is the new window, null keeps the account whole.
			if input.Setup.Window == nil {
				t.Fatalf("step %d: a window step needs a setup window", index)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(raw, &fields); err != nil {
				t.Fatal(err)
			}
			if _, ok := fields["limit"]; !ok {
				t.Fatalf("step %d: window needs a limit (or null)", index)
			}
			window = step.Limit
		case "pass":
			result, err := m.Pass(h.ctx)
			if err != nil {
				entry["result"] = map[string]any{"error": errorName(err)}
			} else {
				entry["result"] = map[string]any{"committed": result.Committed, "removed": result.Removed,
					"bootstrapped": result.Bootstrapped, "complete": result.Complete, "hasMore": result.HasMore,
					"identityMismatches": result.IdentityMismatches, "coordinateConflicts": result.CoordinateConflicts,
					"skipped": result.Skipped}
			}
		case "pageOlder":
			// Scroll past the window (phase 2): one paging step of the account's folder.
			account := 0
			if step.Account != nil {
				account = *step.Account
			}
			accountID := h.accounts[account]
			result, err := m.PageOlder(h.ctx, accountID, step.Path)
			observed := map[string]any{"loaded": result.Loaded, "exhausted": result.Exhausted,
				"unsupported": result.Unsupported, "closed": result.Closed}
			if err != nil {
				observed = map[string]any{"error": errorName(err)}
			}
			// The folder's edge afterwards (the Node message the next page starts below; null when there is
			// nothing to page: the account or the folder is whole) and whether its last step failed.
			observed["edge"], observed["failed"] = nil, false
			paging, _, err := h.db.NodeMirrorPagingWindow(h.ctx, accountID)
			if err != nil {
				t.Fatal(err)
			}
			if paging != nil {
				if edge, _, open := paging.Edge(step.Path); open {
					observed["edge"] = edge.MessageID
				}
				observed["failed"] = paging.Folders[step.Path].FailedAt != nil
			}
			entry["result"] = observed
		case "hydrate":
			if step.Limit == nil {
				t.Fatalf("step %d: hydrate needs a limit", index)
			}
			hydrated, err := m.Hydrate(h.ctx, *step.Limit)
			if err != nil {
				entry["result"] = map[string]any{"error": errorName(err)}
			} else {
				entry["result"] = map[string]any{"hydrated": hydrated}
			}
		default:
			handled, err := h.scripter.Apply(raw)
			if err != nil {
				t.Fatalf("step %d: %v", index, err)
			}
			if !handled {
				t.Fatalf("step %d: unknown op %q", index, step.Op)
			}
		}
		requests, bodies := h.requests()
		entry["requests"] = requests
		if input.Setup.PinWire {
			entry["bodies"] = bodies
		}
		observed := []any{}
		for _, commit := range commits {
			observed = append(observed, commitObservation(commit))
		}
		commits = nil
		entry["commits"] = observed
		entry["mirror"] = h.mirrorState(input.Setup.PinWire, input.Setup.PinConversationKeys)
		// MIRROR_VECTOR_CAPTURE_DIR: write each case's whole observed trace there and compare nothing, for a
		// change to the pass's requests that the vectors are then updated for (the capture is reviewed as a diff
		// of the fixture: only what was meant to change may).
		if dir := os.Getenv("MIRROR_VECTOR_CAPTURE_DIR"); dir != "" {
			observedTrace = append(observedTrace, entry)
			if index == len(input.Steps)-1 {
				raw, err := json.Marshal(observedTrace)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, c.ID+".json"), raw, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			continue
		}
		if same, want, got := sameJSON(t, expect.Trace[index], entry); !same {
			if dir := os.Getenv("MIRROR_VECTOR_DIFF_DIR"); dir != "" {
				_ = os.WriteFile(filepath.Join(dir, c.ID+".want"), []byte(want), 0o644)
				_ = os.WriteFile(filepath.Join(dir, c.ID+".got"), []byte(got), 0o644)
			}
			t.Fatalf("step %d (%s): trace differs\n--- want\n%s\n--- got\n%s", index, step.Op, want, got)
		}
	}
}

// strict refuses arguments op doesn't take (a reader refuses vocabulary it doesn't know).
func strict(t *testing.T, raw json.RawMessage, op string) {
	t.Helper()
	allowed := map[string][]string{"flip": {"op", "account", "mode"}, "pass": {"op"}, "hydrate": {"op", "limit"},
		"window": {"op", "limit"}, "pageOlder": {"op", "account", "path"}}[op]
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	for key := range fields {
		found := false
		for _, name := range allowed {
			found = found || name == key
		}
		if !found {
			t.Fatalf("step %s: unknown argument %q", op, key)
		}
	}
}

var (
	_ = bytes.Equal
	_ = fmt.Sprint
	_ = strings.Contains
	_ = nodetest.Epoch
)

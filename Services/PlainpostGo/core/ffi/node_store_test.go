package ffi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// P4-e2: the Node store requests through the ABI. P6-f: ApplyMirrorBatch, JournalIntent and QueuedChange are
// DEBUG-only, so these cores open with debugHooks; the release kinds (AccountStoreWrite, HostMirrorWrite,
// HostQueuedWrite) are pinned below and in calls-host-store.json.

var debugHooksConfig = map[string]any{"debugHooks": true}

func nodeCall(t *testing.T, handle int64, request string) api.ResponseEnvelope {
	t.Helper()
	return decodeResponse(t, Call(handle, []byte(`{"request":`+request+`}`)))
}

const cursorOp = `{"kind":"ApplyMirrorBatch","ops":[{"kind":"SaveNodeMirrorCursor","cursor":{"nodeID":"30000000-0000-4000-8000-000000000801","deltaCursor":"c1","revision":"1","complete":false}}]}`

func TestNodeStoreWriterAppliesAndRefuses(t *testing.T) {
	handle, dir := openCore(t, debugHooksConfig, newRecorder().host())
	response := nodeCall(t, handle, cursorOp)
	if !response.Ok || response.Result.MirrorBatchResult == nil || len(response.Result.MirrorBatchResult.Results) != 1 {
		t.Fatalf("SaveNodeMirrorCursor: %+v", response.Error)
	}
	if !exists(filepath.Join(dir, "core-mail.sqlite")) {
		t.Fatal("the first Node op didn't open the core store")
	}
	// Inserting again with expected nil is a compare-and-swap conflict: store_refused + generationConflict.
	response = nodeCall(t, handle, cursorOp)
	if response.Ok || response.Error.Code != api.CoreErrorCodeStoreRefused || response.Error.StoreRefusal == nil ||
		*response.Error.StoreRefusal != api.StoreRefusal("generationConflict") {
		t.Fatalf("second insert: %+v", response.Error)
	}
}

func TestNodeStoreBatchIsAllOrNothing(t *testing.T) {
	handle, _ := openCore(t, debugHooksConfig, newRecorder().host())
	// The first op would insert the cursor, the second conflicts with it: neither stays.
	batch := `{"kind":"ApplyMirrorBatch","ops":[` + cursorOp[len(`{"kind":"ApplyMirrorBatch","ops":[`):len(cursorOp)-2] + `,` +
		cursorOp[len(`{"kind":"ApplyMirrorBatch","ops":[`):len(cursorOp)-2] + `]}`
	if response := nodeCall(t, handle, batch); response.Ok {
		t.Fatal("a batch whose second op conflicts succeeded")
	}
	if response := nodeCall(t, handle, cursorOp); !response.Ok {
		t.Fatalf("the rolled-back batch left its first op: %+v", response.Error)
	}
}

func TestNodeStoreReaderIsForbidden(t *testing.T) {
	handle, dir := openCore(t, map[string]any{"role": "reader", "debugHooks": true}, newRecorder().host())
	for _, request := range []string{
		cursorOp,
		`{"kind":"JournalIntent","ops":[{"kind":"MarkMailIntentReported","operationID":"x"}]}`,
		`{"kind":"QueuedChange","ops":[{"kind":"SettleQueuedMailChange","operationID":"x"}]}`,
		`{"kind":"AccountStoreWrite","ops":[{"kind":"PurgeAccountMail","accountID":"x"}]}`,
		`{"kind":"HostMirrorWrite","ops":[{"kind":"ReleaseNodeBulkJob","jobID":"x"}]}`,
		`{"kind":"HostQueuedWrite","ops":[{"kind":"ShowNodeMailRuleRun","runID":"x","junkFolders":[],"now":1}]}`,
	} {
		response := nodeCall(t, handle, request)
		if response.Ok || response.Error.Code != api.CoreErrorCodeForbidden {
			t.Errorf("reader %s: %+v", request, response.Error)
		}
	}
	if exists(filepath.Join(dir, "core-mail.sqlite")) {
		t.Error("a reader's Node op created the store")
	}
}

func TestNodeStoreUnknownOpIsInvalid(t *testing.T) {
	handle, _ := openCore(t, nil, newRecorder().host())
	response := nodeCall(t, handle, `{"kind":"ApplyMirrorBatch","ops":[]}`)
	if response.Ok || response.Error.Code != api.CoreErrorCodeInvalidRequest {
		t.Fatalf("empty ops: %+v", response.Error)
	}
}

// Every op the store registers is in the schema's union for its family, with its result, and the reverse.
func TestNodeStoreOpsMatchSchema(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	path := filepath.Join(filepath.Dir(file), "../../../../Protocol/core-api-v1/core-api.schema.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Defs map[string]json.RawMessage `json:"$defs"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	kinds := func(union string) []string {
		var def struct {
			OneOf []struct {
				Ref string `json:"$ref"`
			} `json:"oneOf"`
		}
		if err := json.Unmarshal(schema.Defs[union], &def); err != nil {
			t.Fatal(err)
		}
		var list []string
		for _, ref := range def.OneOf {
			var variant struct {
				Properties struct {
					Kind struct {
						Const string `json:"const"`
					} `json:"kind"`
				} `json:"properties"`
			}
			if err := json.Unmarshal(schema.Defs[strings.TrimPrefix(ref.Ref, "#/$defs/")], &variant); err != nil {
				t.Fatal(err)
			}
			list = append(list, variant.Properties.Kind.Const)
		}
		sort.Strings(list)
		return list
	}
	for family, unions := range map[sqlite.OpFamily][2]string{
		sqlite.FamilyMirror:  {"mirrorOp", "mirrorOpResult"},
		sqlite.FamilyJournal: {"journalOp", "journalOpResult"},
		sqlite.FamilyQueued:  {"queuedOp", "queuedOpResult"},
	} {
		registered := sqlite.OpKinds(family)
		if got := kinds(unions[0]); !reflect.DeepEqual(got, registered) {
			t.Errorf("%s: schema ops %v, store ops %v", family, got, registered)
		}
		var results []string
		for _, kind := range registered {
			results = append(results, kind+"Result")
		}
		sort.Strings(results)
		if got := kinds(unions[1]); !reflect.DeepEqual(got, results) {
			t.Errorf("%s: schema results %v, want %v", family, got, results)
		}
	}
}

// P6-f (phase 6 plan, decision 6): the three P4-e2 kinds are DEBUG-only (a release core answers debug_disabled), the
// release kinds that took their host ops are not.
func TestNodeStoreDebugOnlyKinds(t *testing.T) {
	for kind, debugOnly := range map[string]bool{
		api.ApplyMirrorBatchKind:  true,
		api.JournalIntentKind:     true,
		api.QueuedChangeKind:      true,
		api.AccountStoreWriteKind: false,
		api.HostMirrorWriteKind:   false,
		api.HostQueuedWriteKind:   false,
	} {
		spec, ok := submitSpecsByKind[kind]
		if !ok {
			t.Errorf("%s isn't registered", kind)
			continue
		}
		if spec.DebugOnly != debugOnly {
			t.Errorf("%s: DebugOnly = %v, want %v", kind, spec.DebugOnly, debugOnly)
		}
	}
}

// P6-f: each release kind's op union is a subset of its DEBUG-only parent's, so it runs on the parent's family.
func TestHostStoreOpUnionsAreSubsets(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(file), "../../../../Protocol/core-api-v1/core-api.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Defs map[string]struct {
			OneOf []struct {
				Ref string `json:"$ref"`
			} `json:"oneOf"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	for union, parent := range map[string]string{"accountStoreOp": "journalOp", "hostMirrorOp": "mirrorOp", "hostQueuedOp": "queuedOp"} {
		parentRefs := map[string]bool{}
		for _, ref := range schema.Defs[parent].OneOf {
			parentRefs[ref.Ref] = true
		}
		if len(schema.Defs[union].OneOf) == 0 {
			t.Errorf("%s has no ops", union)
		}
		for _, ref := range schema.Defs[union].OneOf {
			if !parentRefs[ref.Ref] {
				t.Errorf("%s's %s isn't in %s", union, ref.Ref, parent)
			}
		}
	}
}

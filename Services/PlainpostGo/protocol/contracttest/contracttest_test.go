package contracttest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type harnessInput struct {
	Op     string            `json:"op"`
	Values []json.RawMessage `json:"values"`
}

type harnessExpect struct {
	Result json.RawMessage `json:"result"`
}

// calculate is the self-test family's tiny calculator (Protocol/contract-harness-v1). Its Swift twin is
// Tests/PlainpostCoreTests/ContractHarnessVectorTests.swift.
func calculate(t *testing.T, in harnessInput) any {
	t.Helper()
	switch in.Op {
	case "add":
		var sum int64
		for _, raw := range in.Values {
			var n int64
			if err := json.Unmarshal(raw, &n); err != nil {
				t.Fatalf("add: %s is not an integer", raw)
			}
			sum += n
		}
		return sum
	case "concat":
		var joined strings.Builder
		for _, raw := range in.Values {
			var s string
			if err := json.Unmarshal(raw, &s); err != nil {
				t.Fatalf("concat: %s is not a string", raw)
			}
			joined.WriteString(s)
		}
		return joined.String()
	case "not":
		var b bool
		if len(in.Values) != 1 || json.Unmarshal(in.Values[0], &b) != nil {
			t.Fatalf("not: want one boolean, got %s", in.Values)
		}
		return !b
	}
	t.Fatalf("unknown op %q", in.Op)
	return nil
}

func TestVectorContractHarness(t *testing.T) {
	result := Run(t, "contract-harness-v1", "self-test.json", func(t *testing.T, c Case) {
		var in harnessInput
		c.DecodeInput(t, &in)
		var want harnessExpect
		c.DecodeExpect(t, &want)
		got, err := json.Marshal(calculate(t, in))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(want.Result) {
			t.Fatalf("[%s] got %s, want %s", c.ID, got, want.Result)
		}
	})
	wantPending := []string{"multiply-not-built-yet", "concat-pending-on-go-only"}
	if result.Ran != 5 || result.Skipped != 2 || !reflect.DeepEqual(result.PendingIDs, wantPending) {
		t.Fatalf("result = %+v, want 5 run and %v skipped", result, wantPending)
	}
}

type loaderInput struct {
	Document string `json:"document"`
}

type loaderExpect struct {
	Accepted bool `json:"accepted"`
}

// TestVectorContractHarnessLoader feeds each loader-v1 document to Parse; the Swift twin is
// ContractHarnessVectorTests.testVectorContractHarnessLoader.
func TestVectorContractHarnessLoader(t *testing.T) {
	result := Run(t, "contract-harness-v1", "loader-v1.json", func(t *testing.T, c Case) {
		var in loaderInput
		c.DecodeInput(t, &in)
		var want loaderExpect
		c.DecodeExpect(t, &want)
		_, err := Parse([]byte(in.Document), "x-v1", "x-v1/fixtures/f.json")
		if accepted := err == nil; accepted != want.Accepted {
			t.Fatalf("[%s] accepted = %v (%v), want %v", c.ID, accepted, err, want.Accepted)
		}
	})
	if result.Ran == 0 || result.Skipped != 0 {
		t.Fatalf("result = %+v, want every loader case run", result)
	}
}

func TestPendingSides(t *testing.T) {
	for raw, want := range map[string]Pending{
		`"A-5"`:                      {Go: "A-5", Swift: "A-5"},
		`{"go":"A-5"}`:               {Go: "A-5"},
		`{"swift":"A-6"}`:            {Swift: "A-6"},
		`{"go":"A-5","swift":"A-6"}`: {Go: "A-5", Swift: "A-6"},
	} {
		var got Pending
		if err := json.Unmarshal([]byte(raw), &got); err != nil || got != want {
			t.Errorf("%s: got %+v, %v; want %+v", raw, got, err, want)
		}
	}
}

func TestProtocolDirFindsRepositoryProtocol(t *testing.T) {
	dir, err := ProtocolDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "contract-harness-v1", "vectors.schema.json")); err != nil {
		t.Fatalf("ProtocolDir() = %s: %v", dir, err)
	}
}

func TestLoadRejectsBadEnvelopes(t *testing.T) {
	good := `{"kind":"x-v1.vectors","schemaVersion":1,"description":"d","source":"spec","cases":[{"id":"a","doc":"d","input":{},"expect":{}}]}`
	for name, tc := range map[string]struct{ body, want string }{
		"wrong kind":       {strings.Replace(good, "x-v1.vectors", "y-v1.vectors", 1), "kind is"},
		"wrong version":    {strings.Replace(good, `"schemaVersion":1`, `"schemaVersion":2`, 1), "schemaVersion 2"},
		"unknown source":   {strings.Replace(good, `"spec"`, `"kotlin"`, 1), "source"},
		"no cases":         {strings.Replace(good, `[{"id":"a","doc":"d","input":{},"expect":{}}]`, `[]`, 1), "no cases"},
		"empty id":         {strings.Replace(good, `"id":"a"`, `"id":""`, 1), "empty id"},
		"duplicate id":     {strings.Replace(good, `}]}`, `},{"id":"a","doc":"d","input":{},"expect":{}}]}`, 1), "duplicate case id"},
		"unknown key":      {strings.Replace(good, `"source"`, `"extra":1,"source"`, 1), "unknown field"},
		"unknown case key": {strings.Replace(good, `"id":"a"`, `"id":"a","junk":1`, 1), "unknown field"},
		"not json":         {"{", "not an E1"},
		"grandfathered":    {`{"kind":"x-v1.vectors","schemaVersion":1,"records":[]}`, "unknown field"},
		"empty pending":    {strings.Replace(good, `"expect":{}`, `"expect":{},"pending":""`, 1), "pending is empty"},
		"huge integer":     {strings.Replace(good, `"input":{}`, `"input":{"n":9223372036854775808}`, 1), "outside the int64 range"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, "x-v1", "fixtures"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "x-v1", "fixtures", "f.json"), []byte(tc.body), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := loadFrom(dir, "x-v1", "f.json")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to mention %q", err, tc.want)
			}
		})
	}
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, "x-v1", "fixtures"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "x-v1", "fixtures", "f.json"), []byte(good), 0o644)
	if vectors, err := loadFrom(dir, "x-v1", "f.json"); err != nil || vectors.Location != "x-v1/fixtures/f.json" || len(vectors.Cases) != 1 {
		t.Fatalf("good file: %+v, %v", vectors, err)
	}
}

func TestDecodeRejectsUnknownFields(t *testing.T) {
	if err := decodeStrict(json.RawMessage(`{"op":"add","values":[1],"extra":true}`), &harnessInput{}); err == nil {
		t.Fatal("an unknown input field was accepted")
	}
}

// Package contracttest reads the shared behaviour vectors under the repository's Protocol/ directory (Spec E, E1):
//
//	{ "kind": "<family>.vectors", "schemaVersion": 1, "description": "…", "source": "go | swift | spec",
//	  "cases": [ { "id": "stable-kebab-id", "doc": "…", "input": {…}, "expect": {…}, "pending": "A-5"? } ] }
//
// "pending" is either a string (both sides skip the case) or {"go": "…", "swift": "…"} with at least one side (only
// the named sides skip it, so the other keeps checking it). Load refuses an empty pending, an unknown envelope or
// case key, and an integer outside the int64 range anywhere in a case (rather than let it lose precision), as the
// Swift reader does.
//
// The Swift twin is Sources/PlainpostTestSupport/ProtocolVectors.swift; Protocol/validate-vectors.mjs checks the
// files against Protocol/<family>/vectors.schema.json. Reader tests are named TestVector… so that
// Scripts/test-contracts.sh finds them with `go test ./... -run '^TestVector'`:
//
//	func TestVectorSnoozePayload(t *testing.T) {
//		contracttest.Run(t, "snooze-v1", "payload-v1.json", func(t *testing.T, c contracttest.Case) {
//			var in payloadInput
//			c.DecodeInput(t, &in)
//			…
//		})
//	}
package contracttest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// File is one vector file: the E1 envelope.
type File struct {
	Kind          string `json:"kind"`
	SchemaVersion int    `json:"schemaVersion"`
	Description   string `json:"description"`
	Source        string `json:"source"`
	Cases         []Case `json:"cases"`
	// Location is "<family>/fixtures/<file>", set by Load.
	Location string `json:"-"`
}

// Case is one vector. Input and Expect are kept as raw JSON so each reader decodes them into its own types.
type Case struct {
	ID     string          `json:"id"`
	Doc    string          `json:"doc"`
	Input  json.RawMessage `json:"input"`
	Expect json.RawMessage `json:"expect"`
	// Pending names what the case waits on (for example "A-5"), per side; Run skips the case when Pending.Go is set.
	Pending Pending `json:"pending"`
}

// Pending is a case's "pending": what each side waits on before it meets the case. An empty side meets it.
type Pending struct {
	Go    string
	Swift string
}

// IsZero reports whether neither side waits.
func (p Pending) IsZero() bool { return p.Go == "" && p.Swift == "" }

// UnmarshalJSON reads "A-5" (both sides) or {"go": "A-5"} / {"swift": "A-5"} / {"go": …, "swift": …}. An empty
// string, null, an empty object, an unknown side or an empty side's reason is refused.
func (p *Pending) UnmarshalJSON(raw []byte) error {
	var both string
	if err := json.Unmarshal(raw, &both); err == nil {
		if strings.TrimSpace(both) == "" {
			return errors.New("pending is empty")
		}
		*p = Pending{Go: both, Swift: both}
		return nil
	}
	var sides struct {
		Go    *string `json:"go"`
		Swift *string `json:"swift"`
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || decodeStrict(raw, &sides) != nil {
		return fmt.Errorf("pending must be a non-empty string or an object of go/swift reasons, got %s", raw)
	}
	if sides.Go == nil && sides.Swift == nil {
		return errors.New("pending names no side")
	}
	for name, reason := range map[string]*string{"go": sides.Go, "swift": sides.Swift} {
		if reason != nil && strings.TrimSpace(*reason) == "" {
			return fmt.Errorf("pending.%s is empty", name)
		}
	}
	if sides.Go != nil {
		p.Go = *sides.Go
	}
	if sides.Swift != nil {
		p.Swift = *sides.Swift
	}
	return nil
}

// Result counts what Run did.
type Result struct {
	Ran        int
	Skipped    int
	PendingIDs []string
}

// DecodeInput decodes the case's input into v, rejecting unknown fields; a failure names the case.
func (c Case) DecodeInput(t testing.TB, v any) {
	t.Helper()
	if err := decodeStrict(c.Input, v); err != nil {
		t.Fatalf("[%s] can't decode input: %v", c.ID, err)
	}
}

// DecodeExpect decodes the case's expect into v, rejecting unknown fields; a failure names the case.
func (c Case) DecodeExpect(t testing.TB, v any) {
	t.Helper()
	if err := decodeStrict(c.Expect, v); err != nil {
		t.Fatalf("[%s] can't decode expect: %v", c.ID, err)
	}
}

func decodeStrict(raw json.RawMessage, v any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	decoder.UseNumber()
	if err := decoder.Decode(v); err != nil {
		return err
	}
	if decoder.More() {
		return errors.New("trailing data")
	}
	return nil
}

// ProtocolDir finds the repository's Protocol/ directory by walking up from the working directory (go test runs
// each package in its own directory, somewhere below Services/PlainpostGo).
func ProtocolDir() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		candidate := filepath.Join(dir, "Protocol")
		if info, err := os.Stat(candidate); err == nil && info.IsDir() {
			// The repo's Protocol/ is the one beside Services/; a stray Protocol dir deeper down isn't it.
			if _, err := os.Stat(filepath.Join(dir, "Services", "PlainpostGo", "go.mod")); err == nil {
				return candidate, nil
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("no Protocol/ directory above the working directory")
		}
		dir = parent
	}
}

// Load reads and checks one vector file: kind "<family>.vectors", schemaVersion 1, a known source, and non-empty
// unique case ids.
func Load(family, file string) (File, error) {
	protocolDir, err := ProtocolDir()
	if err != nil {
		return File{}, err
	}
	return loadFrom(protocolDir, family, file)
}

func loadFrom(protocolDir, family, file string) (File, error) {
	location := family + "/fixtures/" + file
	raw, err := os.ReadFile(filepath.Join(protocolDir, family, "fixtures", file))
	if err != nil {
		return File{}, fmt.Errorf("%s: %w", location, err)
	}
	return Parse(raw, family, location)
}

// Parse checks one vector file's bytes as Load does; location names it in errors. The harness self-test
// (contract-harness-v1/fixtures/loader-v1.json) feeds it documents directly.
func Parse(raw []byte, family, location string) (File, error) {
	var vectors File
	if err := decodeStrict(raw, &vectors); err != nil {
		return File{}, fmt.Errorf("%s: not an E1 vector envelope: %w", location, err)
	}
	vectors.Location = location
	if vectors.Kind != family+".vectors" {
		return File{}, fmt.Errorf("%s: kind is %q, want %q", location, vectors.Kind, family+".vectors")
	}
	if vectors.SchemaVersion != 1 {
		return File{}, fmt.Errorf("%s: schemaVersion %d is not 1", location, vectors.SchemaVersion)
	}
	switch vectors.Source {
	case "go", "swift", "spec":
	default:
		return File{}, fmt.Errorf("%s: source %q is not go, swift or spec", location, vectors.Source)
	}
	if len(vectors.Cases) == 0 {
		return File{}, fmt.Errorf("%s: no cases", location)
	}
	seen := make(map[string]bool, len(vectors.Cases))
	for _, c := range vectors.Cases {
		if c.ID == "" {
			return File{}, fmt.Errorf("%s: a case has an empty id", location)
		}
		if seen[c.ID] {
			return File{}, fmt.Errorf("%s: duplicate case id %q", location, c.ID)
		}
		seen[c.ID] = true
		if len(c.Input) == 0 || len(c.Expect) == 0 {
			return File{}, fmt.Errorf("%s: [%s] is missing input or expect", location, c.ID)
		}
		for part, value := range map[string]json.RawMessage{"input": c.Input, "expect": c.Expect} {
			if err := checkIntegers(value); err != nil {
				return File{}, fmt.Errorf("%s: [%s] %s: %w", location, c.ID, part, err)
			}
		}
	}
	return vectors, nil
}

// checkIntegers refuses a whole number outside the int64 range anywhere in raw: a reader would otherwise round it
// (float64) or the Swift side couldn't hold it (Int64). A whole number not written as a plain integer (1e19, 2.0e16)
// must stay below 2^53, where a float64 holds it exactly: the Swift reader can't see the literal, only its double.
// Fractions are left alone.
func checkIntegers(raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		number, ok := token.(json.Number)
		if !ok {
			continue
		}
		text := number.String()
		if !strings.ContainsAny(text, ".eE") {
			if _, err := strconv.ParseInt(text, 10, 64); err != nil {
				return fmt.Errorf("integer %s is outside the int64 range", text)
			}
			continue
		}
		if value, err := strconv.ParseFloat(text, 64); err == nil && value == math.Trunc(value) && math.Abs(value) >= 1<<53 {
			return fmt.Errorf("whole number %s is too large to read exactly; write an integer within the int64 range", text)
		}
	}
}

// Run loads family/fixtures/file and runs fn in a subtest named by each case id. Cases pending on Go get a skipped
// subtest saying what they wait on, and the count is logged and returned; a case pending on Swift only runs here.
func Run(t *testing.T, family, file string, fn func(t *testing.T, c Case)) Result {
	t.Helper()
	vectors, err := Load(family, file)
	if err != nil {
		t.Fatal(err)
	}
	var result Result
	for _, c := range vectors.Cases {
		if c.Pending.Go != "" {
			result.Skipped++
			result.PendingIDs = append(result.PendingIDs, c.ID)
			t.Run(c.ID, func(t *testing.T) { t.Skipf("pending %s", c.Pending.Go) })
			continue
		}
		result.Ran++
		t.Run(c.ID, func(t *testing.T) { fn(t, c) })
	}
	if result.Skipped > 0 {
		t.Logf("%s: %d case(s) run, %d pending skipped %v", vectors.Location, result.Ran, result.Skipped, result.PendingIDs)
	}
	return result
}

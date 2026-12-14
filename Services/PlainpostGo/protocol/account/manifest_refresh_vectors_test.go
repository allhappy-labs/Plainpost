package account

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

func TestVectorManifestRefresh(t *testing.T) {
	contracttest.Run(t, "account-v1", "manifest-refresh-v1.json", func(t *testing.T, c contracttest.Case) {
		var input struct {
			Op    string `json:"op"`
			Roots []struct {
				RootKeyID string `json:"rootKeyID"`
				Suite     string `json:"suite"`
				PublicKey string `json:"publicKey"`
			} `json:"roots"`
			Bundled json.RawMessage `json:"bundled"`
			Kept    json.RawMessage `json:"kept"`
			Fetched json.RawMessage `json:"fetched"`
			Now     string          `json:"now"`
		}
		c.DecodeInput(t, &input)
		if input.Op != "refresh" {
			t.Fatalf("unknown op %q", input.Op)
		}
		now, err := time.Parse(time.RFC3339, input.Now)
		if err != nil {
			t.Fatal(err)
		}
		roots := make([]PinnedRoot, len(input.Roots))
		for index, root := range input.Roots {
			public, err := base64.RawURLEncoding.DecodeString(root.PublicKey)
			if err != nil {
				t.Fatal(err)
			}
			roots[index] = PinnedRoot{KeyID: root.RootKeyID, Suite: root.Suite, PublicKey: public}
		}
		set, err := NewRootSet(roots...)
		if err != nil {
			t.Fatal(err)
		}
		actual := runManifestRefreshVector(set, input.Bundled, nullable(input.Kept), input.Fetched, now)
		var expect map[string]any
		if err := json.Unmarshal(c.Expect, &expect); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(actual, expect) {
			t.Fatalf("got %v, want %v", actual, expect)
		}
	})
}

func nullable(raw json.RawMessage) []byte {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	return raw
}

func runManifestRefreshVector(roots RootSet, bundledDocument, kept []byte, fetched json.RawMessage, now time.Time) map[string]any {
	bundled, err := ParseBundledManifest(roots, bundledDocument)
	if err != nil {
		return map[string]any{"result": "rejected"}
	}
	held, keep := SelectHeldManifests(roots, bundled, kept)
	keptResult := "none"
	if kept != nil {
		keptResult = "dropped"
		if keep {
			keptResult = "used"
		}
	}
	outcome, reason := "none", RefreshReason("")
	if body := nullable(fetched); body != nil {
		var text string
		if json.Unmarshal(body, &text) == nil {
			body = []byte(text)
		}
		var result RefreshOutcome
		held, result, reason = DecideManifestRefresh(roots, held, body, now)
		outcome = string(result)
	}
	status := HeldManifestStatus(held, now)
	result := map[string]any{
		"result": "ok", "kept": keptResult, "outcome": outcome,
		"source": string(status.Source), "current": strconv.FormatUint(status.Version, 10),
		"expiresAt": status.ExpiresAt.Format(time.RFC3339), "valid": status.Valid, "needsUpdate": status.NeedsUpdate,
	}
	if reason != "" {
		result["reason"] = string(reason)
	}
	return result
}

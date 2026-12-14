package account

import (
	"encoding/base64"
	"encoding/json"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

func TestVectorRootSet(t *testing.T) {
	contracttest.Run(t, "account-v1", "root-set-v1.json", func(t *testing.T, c contracttest.Case) {
		var op struct {
			Op string `json:"op"`
		}
		if err := json.Unmarshal(c.Input, &op); err != nil {
			t.Fatal(err)
		}
		var actual map[string]any
		switch op.Op {
		case "verify-manifests":
			var input struct {
				Op    string `json:"op"`
				Roots []struct {
					RootKeyID string `json:"rootKeyID"`
					Suite     string `json:"suite"`
					PublicKey string `json:"publicKey"`
				} `json:"roots"`
				Response json.RawMessage `json:"response"`
				Now      string          `json:"now"`
			}
			c.DecodeInput(t, &input)
			now, err := time.Parse(time.RFC3339, input.Now)
			if err != nil {
				t.Fatal(err)
			}
			actual = verifyRootSetVector(input.Roots, input.Response, now)
		case "parse-root-set":
			var input struct {
				Op           string          `json:"op"`
				Descriptor   json.RawMessage `json:"descriptor"`
				AllowPending bool            `json:"allowPending"`
			}
			c.DecodeInput(t, &input)
			descriptor, err := ParseRootSetDescriptor(input.Descriptor, input.AllowPending)
			if err != nil {
				actual = map[string]any{"result": "rejected"}
				break
			}
			roots := []any{}
			for _, root := range descriptor.Set.Roots() {
				roots = append(roots, root.KeyID)
			}
			actual = map[string]any{"result": "accepted", "roots": roots, "pending": float64(len(descriptor.Pending))}
		default:
			t.Fatalf("unknown op %q", op.Op)
		}
		var expect map[string]any
		if err := json.Unmarshal(c.Expect, &expect); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(actual, expect) {
			t.Fatalf("got %v, want %v", actual, expect)
		}
	})
}

func verifyRootSetVector(wireRoots []struct {
	RootKeyID string `json:"rootKeyID"`
	Suite     string `json:"suite"`
	PublicKey string `json:"publicKey"`
}, response []byte, now time.Time) map[string]any {
	rejected := map[string]any{"result": "rejected"}
	roots := make([]PinnedRoot, len(wireRoots))
	for index, root := range wireRoots {
		public, err := base64.RawURLEncoding.DecodeString(root.PublicKey)
		if err != nil {
			return rejected
		}
		roots[index] = PinnedRoot{KeyID: root.RootKeyID, Suite: root.Suite, PublicKey: public}
	}
	set, err := NewRootSet(roots...)
	if err != nil {
		return rejected
	}
	manifests, err := ParseManifestResponse(response)
	if err != nil {
		return rejected
	}
	service, err := NewManifestService(ManifestConfig{Roots: set, Manifests: manifests, Clock: func() time.Time { return now }})
	if err != nil {
		return rejected
	}
	current, _, err := service.Distribution(now)
	if err != nil {
		return rejected
	}
	signers := []any{}
	for _, manifest := range manifests {
		signers = append(signers, manifest.RootKeyID)
	}
	return map[string]any{"result": "accepted", "current": strconv.FormatUint(current.Version, 10), "signers": signers}
}

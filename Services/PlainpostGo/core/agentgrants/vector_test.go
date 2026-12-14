package agentgrants

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// nodeAgentDomain is the Node's agent request domain (team-foundations §2.5): a local grant's signature over it must
// never pass here.
const nodeAgentDomain = "Plainpost.NodeAgentRequest.v1"

// withDomain is transcript with its first field (the domain) replaced.
func withDomain(transcript []byte, domain string) []byte {
	rest := transcript[4+len(Domain):]
	out := binary.BigEndian.AppendUint32(nil, uint32(len(domain)))
	return append(append(out, domain...), rest...)
}

func b64(raw []byte) string { return base64.RawURLEncoding.EncodeToString(raw) }

// TestVectorCoreAgentRequests reads Protocol/core-api-v1/fixtures/agent-requests.json: each request's canonical body,
// digest and transcript are this package's, its signature is RFC 6979's under the case's key and verifies, and the
// same key's signature in the Node's agent domain doesn't.
func TestVectorCoreAgentRequests(t *testing.T) {
	result := contracttest.Run(t, "core-api-v1", "agent-requests.json", func(t *testing.T, c contracttest.Case) {
		var input struct {
			PrivateKey string          `json:"privateKey"`
			Request    json.RawMessage `json:"request"`
			Sequence   int64           `json:"sequence"`
			IssuedAt   string          `json:"issuedAt"`
		}
		var expect struct {
			CanonicalBody       string `json:"canonicalBody"`
			BodySHA256          string `json:"bodySHA256"`
			Transcript          string `json:"transcript"`
			PublicKey           string `json:"publicKey"`
			Signature           string `json:"signature"`
			NodeDomainSignature string `json:"nodeDomainSignature"`
		}
		c.DecodeInput(t, &input)
		c.DecodeExpect(t, &expect)
		var request api.PerformAction
		if err := json.Unmarshal(input.Request, &request); err != nil {
			t.Fatalf("[%s] request: %v", c.ID, err)
		}
		request.Signature = &api.AgentRequestSignature{Sequence: input.Sequence, IssuedAt: input.IssuedAt}
		body, err := SignedBody(request)
		if err != nil {
			t.Fatal(err)
		}
		if string(body) != expect.CanonicalBody {
			t.Fatalf("[%s] canonical body\n got %s\nwant %s", c.ID, body, expect.CanonicalBody)
		}
		// The canonical form of the request as written is the same (the decoder keeps nothing it doesn't write back).
		if raw, err := Canonical(input.Request); err != nil || string(raw) != expect.CanonicalBody {
			t.Fatalf("[%s] the request's own canonical form %s, %v", c.ID, raw, err)
		}
		sum := sha256.Sum256(body)
		if b64(sum[:]) != expect.BodySHA256 {
			t.Fatalf("[%s] body SHA-256 %s, want %s", c.ID, b64(sum[:]), expect.BodySHA256)
		}
		transcript, err := RequestTranscript(request)
		if err != nil {
			t.Fatal(err)
		}
		if b64(transcript) != expect.Transcript {
			t.Fatalf("[%s] transcript %s, want %s", c.ID, b64(transcript), expect.Transcript)
		}
		scalar, err := decodeBase64URL(input.PrivateKey)
		if err != nil {
			t.Fatal(err)
		}
		key, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), scalar)
		if err != nil {
			t.Fatal(err)
		}
		public, _ := key.PublicKey.Bytes()
		if b64(public) != expect.PublicKey {
			t.Fatalf("[%s] public key %s, want %s", c.ID, b64(public), expect.PublicKey)
		}
		_, parsed, err := ParseAgentKey(expect.PublicKey)
		if err != nil {
			t.Fatal(err)
		}
		signature, _ := decodeBase64URL(expect.Signature)
		if !Verify(parsed, transcript, signature) {
			t.Fatalf("[%s] the signature doesn't verify", c.ID)
		}
		if deterministic, _ := Sign(key, transcript); b64(deterministic) != expect.Signature {
			t.Fatalf("[%s] signature is not RFC 6979's: %s", c.ID, b64(deterministic))
		}
		node, _ := decodeBase64URL(expect.NodeDomainSignature)
		if deterministic, _ := Sign(key, withDomain(transcript, nodeAgentDomain)); b64(deterministic) != expect.NodeDomainSignature {
			t.Fatalf("[%s] nodeDomainSignature is not RFC 6979's over the Node domain: %s", c.ID, b64(deterministic))
		}
		if Verify(parsed, transcript, node) {
			t.Fatalf("[%s] a signature in the Node's agent domain verifies as a local one", c.ID)
		}
	})
	if result.Ran == 0 {
		t.Fatal("no cases ran")
	}
}

// vectorKey is the call vectors' key with this seed (calls-agent-grants.json's description).
func vectorKey(t *testing.T, seed string) *ecdsa.PrivateKey {
	t.Helper()
	d := sha256.Sum256([]byte(seed))
	key, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), d[:])
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// TestCallVectorSignaturesAreTheVectorKeys: every signed PerformAction in calls-agent-grants.json carries an RFC 6979
// signature of one of the file's vector keys, over its own transcript in the local domain or the Node's. Editing a
// signed request without signing it again fails here with the value to write.
func TestCallVectorSignaturesAreTheVectorKeys(t *testing.T) {
	dir, err := contracttest.ProtocolDir()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "core-api-v1", "fixtures", "calls-agent-grants.json"))
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Cases []struct {
			ID    string `json:"id"`
			Input struct {
				Request struct {
					Request json.RawMessage `json:"request"`
				} `json:"request"`
			} `json:"input"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	const seed = "plainpost core-api-v1 agent grant vector key"
	keys := []*ecdsa.PrivateKey{vectorKey(t, seed), vectorKey(t, seed+": another agent"), vectorKey(t, seed+": a third agent")}
	signed := 0
	for _, c := range file.Cases {
		var probe struct {
			Kind string `json:"kind"`
		}
		_ = json.Unmarshal(c.Input.Request.Request, &probe)
		if probe.Kind != api.PerformActionKind {
			continue
		}
		var request api.PerformAction
		if err := json.Unmarshal(c.Input.Request.Request, &request); err != nil {
			t.Fatalf("[%s] %v", c.ID, err)
		}
		if request.Signature == nil {
			continue
		}
		signed++
		transcript, err := RequestTranscript(request)
		if err != nil {
			t.Fatalf("[%s] %v", c.ID, err)
		}
		matched := false
		for _, key := range keys {
			for _, candidate := range [][]byte{transcript, withDomain(transcript, nodeAgentDomain)} {
				if s, _ := Sign(key, candidate); b64(s) == request.Signature.Value {
					matched = true
				}
			}
		}
		if !matched {
			want, _ := Sign(keys[0], transcript)
			t.Errorf("[%s] signature.value is no vector key's over this request: the grant key's is %s", c.ID, b64(want))
		}
	}
	if signed == 0 {
		t.Fatal("no signed request in calls-agent-grants.json")
	}
}

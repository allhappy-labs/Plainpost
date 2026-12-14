package enrollment

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The golden files under testdata/bootstrap-issue were produced by
// Deploy/sync-node/scripts/provision-owner-bootstrap.py: provision() with
// identity.json, origin bootstrapIssueOrigin, purpose genesis,
// public_origin=True and a random_bytes that returns random.hex in order.
// random.hex starts with an all-zero capability ID and an all-zero
// capability, so both redraws are covered.
const bootstrapIssueOrigin = "https://abcdefghijklmnop.eu.sync.plainpost.dev:443"

func bootstrapIssueGolden(t *testing.T, name string) []byte {
	t.Helper()
	wire, err := os.ReadFile("testdata/bootstrap-issue/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return wire
}

func bootstrapIssueIdentity(t *testing.T) PublicIdentity {
	t.Helper()
	var document struct {
		NodeDeviceID     string `json:"nodeDeviceID"`
		SigningPublicKey string `json:"signingPublicKey"`
	}
	if err := json.Unmarshal(bootstrapIssueGolden(t, "identity.json"), &document); err != nil {
		t.Fatal(err)
	}
	node, err := identity.ParseDeviceID(document.NodeDeviceID)
	if err != nil {
		t.Fatal(err)
	}
	signing, err := base64.RawURLEncoding.DecodeString(document.SigningPublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return PublicIdentity{NodeID: node, SigningPublic: signing}
}

func bootstrapIssueRandom(t *testing.T) *bytes.Reader {
	t.Helper()
	random, err := hex.DecodeString(strings.TrimSpace(string(bootstrapIssueGolden(t, "random.hex"))))
	if err != nil {
		t.Fatal(err)
	}
	return bytes.NewReader(random)
}

func TestIssueGenesisBootstrapMatchesTheScript(t *testing.T) {
	random := bootstrapIssueRandom(t)
	issued, err := IssueGenesisBootstrap(bootstrapIssueIdentity(t), bootstrapIssueOrigin, random)
	if err != nil {
		t.Fatal(err)
	}
	if want := bootstrapIssueGolden(t, "profile.plainpostserver"); !bytes.Equal(issued.ProfileWire, want) {
		t.Fatalf("profile:\n got %q\nwant %q", issued.ProfileWire, want)
	}
	if want := bootstrapIssueGolden(t, "verifier.json"); !bytes.Equal(issued.VerifierWire, want) {
		t.Fatalf("verifier:\n got %q\nwant %q", issued.VerifierWire, want)
	}
	if random.Len() != 0 {
		t.Fatalf("%d random bytes unread; the script reads them all", random.Len())
	}
	// The Node accepts the verifier as it stores it.
	descriptor, err := DecodeBootstrapDescriptor(issued.VerifierWire)
	if err != nil || descriptor.Purpose != BootstrapPurposeGenesis || descriptor.CanonicalOrigin != bootstrapIssueOrigin {
		t.Fatalf("DecodeBootstrapDescriptor = %+v, %v", descriptor, err)
	}
}

func TestIssueGenesisBootstrapRefuses(t *testing.T) {
	public := bootstrapIssueIdentity(t)
	for name, origin := range map[string]string{
		"not canonical": "https://Abcdefghijklmnop.eu.sync.plainpost.dev:443",
		"no port":       "https://abcdefghijklmnop.eu.sync.plainpost.dev",
		"local":         "https://node.local:443",
		"ip literal":    "https://10.0.0.1:443",
		"empty":         "",
	} {
		if _, err := IssueGenesisBootstrap(public, origin, bootstrapIssueRandom(t)); err == nil {
			t.Errorf("%s: IssueGenesisBootstrap(%q) succeeded", name, origin)
		}
	}
	if _, err := IssueGenesisBootstrap(PublicIdentity{SigningPublic: public.SigningPublic}, bootstrapIssueOrigin, bootstrapIssueRandom(t)); err == nil {
		t.Error("IssueGenesisBootstrap with a zero Node ID succeeded")
	}
	if _, err := IssueGenesisBootstrap(PublicIdentity{NodeID: public.NodeID, SigningPublic: public.SigningPublic[:64]}, bootstrapIssueOrigin, bootstrapIssueRandom(t)); err == nil {
		t.Error("IssueGenesisBootstrap with a short signing key succeeded")
	}
	// A random source that only returns zeros never yields a capability.
	if _, err := IssueGenesisBootstrap(public, bootstrapIssueOrigin, bytes.NewReader(make([]byte, 4096))); err == nil {
		t.Error("IssueGenesisBootstrap with all-zero randomness succeeded")
	}
	if _, err := IssueGenesisBootstrap(public, bootstrapIssueOrigin, errorReader{}); err == nil {
		t.Error("IssueGenesisBootstrap with a failing random source succeeded")
	}
}

type errorReader struct{}

func (errorReader) Read([]byte) (int, error) { return 0, errors.New("no randomness") }

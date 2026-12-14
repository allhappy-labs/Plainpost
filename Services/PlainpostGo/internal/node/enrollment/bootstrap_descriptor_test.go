package enrollment

import (
	"bytes"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

const canonicalBootstrapDescriptor = `{"capabilityID":"AQIDBAUGBwgJCgsMDQ4PEA","capabilityVerifier":"6zNRjGPk4JoRGNU83lTPvEivR9aiOX2Hkbqrr8rNvps","canonicalOrigin":"https://node.tailnet.ts.net:18443","kind":"sync-node.bootstrap-verifier.v3","nodeDeviceID":"11111111-1111-4111-8111-111111111111","purpose":"genesis","signingKeyDigest":"ERERERERERERERERERERERERERERERERERERERERERE"}`

func TestBootstrapDescriptorDecodesFrozenCanonicalDocument(t *testing.T) {
	descriptor, err := DecodeBootstrapDescriptor([]byte(canonicalBootstrapDescriptor))
	if err != nil {
		t.Fatal(err)
	}
	if descriptor.Purpose != BootstrapPurposeGenesis || descriptor.CanonicalOrigin != "https://node.tailnet.ts.net:18443" || descriptor.NodeDeviceID.String() != "11111111-1111-4111-8111-111111111111" || descriptor.CapabilityID.String() != "AQIDBAUGBwgJCgsMDQ4PEA" {
		t.Fatal("bootstrap descriptor did not retain its public pins")
	}
	capability, err := base64.RawURLEncoding.DecodeString("paWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaU")
	if err != nil {
		t.Fatal(err)
	}
	var credential BootstrapCredential
	copy(credential.CapabilityID[:], descriptor.CapabilityID[:])
	copy(credential.Capability[:], capability)
	if !descriptor.Authorizes(credential) {
		t.Fatal("frozen descriptor rejected its matching capability")
	}
	credential.Capability[0] ^= 1
	if descriptor.Authorizes(credential) {
		t.Fatal("frozen descriptor accepted a different capability")
	}
}

func TestBootstrapDescriptorRejectsNoncanonicalOrOpenDocuments(t *testing.T) {
	zero16 := base64.RawURLEncoding.EncodeToString(make([]byte, 16))
	zero32 := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	for name, wire := range map[string][]byte{
		"terminal newline": append([]byte(canonicalBootstrapDescriptor), '\n'),
		"unknown field":    []byte(strings.Replace(canonicalBootstrapDescriptor, `{"capabilityID"`, `{"additional":true,"capabilityID"`, 1)),
		"duplicate field":  []byte(strings.Replace(canonicalBootstrapDescriptor, `{"capabilityID":"AQIDBAUGBwgJCgsMDQ4PEA"`, `{"capabilityID":"AQIDBAUGBwgJCgsMDQ4PEA","capabilityID":"AQIDBAUGBwgJCgsMDQ4PEA"`, 1)),
		"padded ID":        []byte(strings.Replace(canonicalBootstrapDescriptor, "AQIDBAUGBwgJCgsMDQ4PEA", "AQIDBAUGBwgJCgsMDQ4PEA==", 1)),
		"zero ID":          []byte(strings.Replace(canonicalBootstrapDescriptor, "AQIDBAUGBwgJCgsMDQ4PEA", zero16, 1)),
		"zero digest":      []byte(strings.Replace(canonicalBootstrapDescriptor, "ERERERERERERERERERERERERERERERERERERERERERE", zero32, 1)),
		"zero verifier":    []byte(strings.Replace(canonicalBootstrapDescriptor, "6zNRjGPk4JoRGNU83lTPvEivR9aiOX2Hkbqrr8rNvps", zero32, 1)),
		"origin path":      []byte(strings.Replace(canonicalBootstrapDescriptor, "https://node.tailnet.ts.net:18443", "https://node.tailnet.ts.net:18443/", 1)),
		"v1 verifier":      []byte(strings.Replace(strings.Replace(canonicalBootstrapDescriptor, "sync-node.bootstrap-verifier.v3", "sync-node.bootstrap-verifier.v1", 1), `,"purpose":"genesis"`, "", 1)),
		"v2 verifier":      []byte(strings.Replace(strings.Replace(canonicalBootstrapDescriptor, "sync-node.bootstrap-verifier.v3", "sync-node.bootstrap-verifier.v2", 1), `"canonicalOrigin":"https://node.tailnet.ts.net:18443",`, `"canonicalOrigin":"https://node.tailnet.ts.net:18443","centralAudience":"plainpost-central-private-beta",`, 1)),
		"no purpose":       []byte(strings.Replace(canonicalBootstrapDescriptor, `,"purpose":"genesis"`, "", 1)),
		"other purpose":    []byte(strings.Replace(canonicalBootstrapDescriptor, `"purpose":"genesis"`, `"purpose":"move"`, 1)),
		"leading space":    append([]byte{' '}, []byte(canonicalBootstrapDescriptor)...),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := DecodeBootstrapDescriptor(wire); !errors.Is(err, ErrRejected) {
				t.Fatalf("DecodeBootstrapDescriptor() = %v, want rejected", err)
			}
		})
	}
	if bytes.Contains([]byte(canonicalBootstrapDescriptor), []byte("paWlpaWl")) {
		t.Fatal("Node verifier descriptor contains the raw capability")
	}
}

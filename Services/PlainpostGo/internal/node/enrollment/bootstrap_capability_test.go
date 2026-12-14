package enrollment

import (
	"bytes"
	"testing"
)

func TestBootstrapCapabilityIDRequiresCanonicalNonzeroSixteenBytes(t *testing.T) {
	const canonical = "AQIDBAUGBwgJCgsMDQ4PEA"
	id, err := ParseBootstrapCapabilityID(canonical)
	if err != nil {
		t.Fatal(err)
	}
	if got := id.String(); got != canonical {
		t.Fatalf("canonical capability ID = %q", got)
	}
	for _, value := range []string{
		canonical + "==",
		"+/v7+/v7+/v7+/v7+/v7+w==",
		"AAAAAAAAAAAAAAAAAAAAAA",
		"AQIDBAUGBwgJCgsMDQ4P",
		canonical + "A",
	} {
		if _, err := ParseBootstrapCapabilityID(value); err == nil {
			t.Fatal("invalid capability ID accepted")
		}
	}
}

func TestBootstrapVerifierUsesTheFrozenDomainSeparatedTranscript(t *testing.T) {
	id, err := ParseBootstrapCapabilityID("AQIDBAUGBwgJCgsMDQ4PEA")
	if err != nil {
		t.Fatal(err)
	}
	capability := bytes.Repeat([]byte{0xa5}, 32)
	want := [32]byte{0xeb, 0x33, 0x51, 0x8c, 0x63, 0xe4, 0xe0, 0x9a, 0x11, 0x18, 0xd5, 0x3c, 0xde, 0x54, 0xcf, 0xbc, 0x48, 0xaf, 0x47, 0xd6, 0xa2, 0x39, 0x7d, 0x87, 0x91, 0xba, 0xab, 0xaf, 0xca, 0xcd, 0xbe, 0x9b}
	got, err := BootstrapCapabilityVerifier(id, capability)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatal("bootstrap verifier does not match the frozen vector")
	}
	if !BootstrapCapabilityMatches(id, capability, want) {
		t.Fatal("matching bootstrap capability rejected")
	}
	wrong := append([]byte(nil), capability...)
	wrong[0] ^= 1
	if BootstrapCapabilityMatches(id, wrong, want) {
		t.Fatal("different bootstrap capability accepted")
	}
}

func TestBootstrapVerifierRejectsInvalidCapabilityMaterial(t *testing.T) {
	id, err := ParseBootstrapCapabilityID("AQIDBAUGBwgJCgsMDQ4PEA")
	if err != nil {
		t.Fatal(err)
	}
	valid := bytes.Repeat([]byte{0x5a}, 32)
	for _, capability := range [][]byte{
		nil,
		bytes.Repeat([]byte{0x5a}, 31),
		bytes.Repeat([]byte{0x5a}, 33),
		make([]byte, 32),
	} {
		if _, err := BootstrapCapabilityVerifier(id, capability); err == nil {
			t.Fatal("invalid capability accepted")
		}
	}
	if BootstrapCapabilityMatches(BootstrapCapabilityID{}, valid, [32]byte{1}) {
		t.Fatal("zero capability ID matched")
	}
	if BootstrapCapabilityMatches(id, valid, [32]byte{}) {
		t.Fatal("zero verifier matched")
	}
}

package account

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// rootSignedManifest signs a one-key manifest that names rootID.
func rootSignedManifest(t *testing.T, rootID string, rootKey []byte, sign func([]byte) []byte, version uint64, now time.Time) SignedManifest {
	t.Helper()
	online := mustP256Key(t)
	manifest := SignedManifest{RootKeyID: rootID, Version: version, NotBefore: now.Add(-time.Hour), ExpiresAt: now.Add(time.Hour), Keys: []ManifestKey{testManifestKey("pagination-"+rootID, PurposeTrustPagination, online, now)}}
	manifest.RootSignature = sign(ManifestTranscript(manifest))
	return manifest
}

func TestNewRootSetRefusesAnInvalidSet(t *testing.T) {
	a, b, c := publicKey(mustP256Key(t)), publicKey(mustP256Key(t)), publicKey(mustP256Key(t))
	for name, roots := range map[string][]PinnedRoot{
		"empty":           nil,
		"three roots":     {{KeyID: "a", Suite: SuiteP256V1, PublicKey: a}, {KeyID: "b", Suite: SuiteP256V1, PublicKey: b}, {KeyID: "c", Suite: SuiteP256V1, PublicKey: c}},
		"duplicate id":    {{KeyID: "a", Suite: SuiteP256V1, PublicKey: a}, {KeyID: "a", Suite: SuiteP256V1, PublicKey: b}},
		"duplicate key":   {{KeyID: "a", Suite: SuiteP256V1, PublicKey: a}, {KeyID: "b", Suite: SuiteP256V1, PublicKey: a}},
		"unknown suite":   {{KeyID: "a", Suite: "p384-v1", PublicKey: a}},
		"no suite":        {{KeyID: "a", PublicKey: a}},
		"invalid key":     {{KeyID: "a", Suite: SuiteP256V1, PublicKey: a[:64]}},
		"invalid key id":  {{KeyID: "a b", Suite: SuiteP256V1, PublicKey: a}},
		"backup is empty": {{KeyID: "a", Suite: SuiteP256V1, PublicKey: a}, {}},
	} {
		if _, err := NewRootSet(roots...); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	set, err := NewRootSet(PinnedRoot{KeyID: "a", Suite: SuiteP256V1, PublicKey: a}, PinnedRoot{KeyID: "b", Suite: SuiteP256V1, PublicKey: b})
	if err != nil || set.Len() != 2 || !set.HoldsKey(b) || set.HoldsKey(c) {
		t.Fatalf("two roots = %v, %v", set, err)
	}
	if root, found := set.Root("b"); !found || !bytes.Equal(root.PublicKey, b) {
		t.Fatal("backup not found by ID")
	}
}

func TestEitherPinnedRootSignsAManifest(t *testing.T) {
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	primary, backup, stranger := mustP256Key(t), mustP256Key(t), mustP256Key(t)
	set, err := NewRootSet(PinnedRoot{KeyID: "root-primary", Suite: SuiteP256V1, PublicKey: publicKey(primary)}, PinnedRoot{KeyID: "root-backup", Suite: SuiteP256V1, PublicKey: publicKey(backup)})
	if err != nil {
		t.Fatal(err)
	}
	signer := func(key *ecdsa.PrivateKey) func([]byte) []byte {
		return func(transcript []byte) []byte { return signLowS(t, key, transcript) }
	}
	byPrimary := rootSignedManifest(t, "root-primary", publicKey(primary), signer(primary), 1, now)
	byBackup := rootSignedManifest(t, "root-backup", publicKey(backup), signer(backup), 2, now)
	accept := func(name string, manifests ...SignedManifest) {
		t.Helper()
		if _, err := NewManifestService(ManifestConfig{Roots: set, Manifests: manifests, Clock: func() time.Time { return now }}); err != nil {
			t.Errorf("%s: refused: %v", name, err)
		}
	}
	refuse := func(name string, manifests ...SignedManifest) {
		t.Helper()
		if _, err := NewManifestService(ManifestConfig{Roots: set, Manifests: manifests, Clock: func() time.Time { return now }}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	accept("primary", byPrimary)
	accept("backup", byBackup)
	accept("backup current, primary overlap", byBackup, byPrimary)

	// A signature by one root under the other root's ID.
	crossed := rootSignedManifest(t, "root-primary", publicKey(primary), signer(backup), 3, now)
	refuse("backup signature naming the primary", crossed)
	// A root the set doesn't pin.
	refuse("unpinned root", rootSignedManifest(t, "root-stranger", publicKey(stranger), signer(stranger), 3, now))
	refuse("unpinned root under a pinned ID", rootSignedManifest(t, "root-backup", publicKey(stranger), signer(stranger), 3, now))
	// One version under two roots.
	refuse("version 1 under both roots", byPrimary, rootSignedManifest(t, "root-backup", publicKey(backup), signer(backup), 1, now))
	// An online key equal to either root.
	leakBackup := byPrimary
	leakBackup.Keys = []ManifestKey{testManifestKey("pagination-root-primary", PurposeTrustPagination, backup, now)}
	leakBackup.RootSignature = signLowS(t, primary, ManifestTranscript(leakBackup))
	refuse("online key equal to the backup root", leakBackup)

	// A verifier that pinned only the backup (after the primary retired)
	// refuses what the primary signs.
	retired, err := SingleRoot("root-backup", publicKey(backup))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewManifestService(ManifestConfig{Roots: retired, Manifests: []SignedManifest{byBackup, byPrimary}, Clock: func() time.Time { return now }}); err == nil {
		t.Error("a retired root's overlap manifest was accepted")
	}
}

func TestOnlinePrivateKeysRefuseEitherRootScalar(t *testing.T) {
	primary, backup := mustP256Key(t), mustP256Key(t)
	set, err := NewRootSet(PinnedRoot{KeyID: "root-primary", Suite: SuiteP256V1, PublicKey: publicKey(primary)}, PinnedRoot{KeyID: "root-backup", Suite: SuiteP256V1, PublicKey: publicKey(backup)})
	if err != nil {
		t.Fatal(err)
	}
	for name, key := range map[string]*ecdsa.PrivateKey{"primary": primary, "backup": backup} {
		scalar := make([]byte, 32)
		key.D.FillBytes(scalar)
		document, _ := json.Marshal(map[string]string{"leaf-1": base64.RawURLEncoding.EncodeToString(scalar)})
		if _, err := ParseOnlinePrivateKeys(document, set); err == nil {
			t.Errorf("%s root scalar accepted as an online key", name)
		}
	}
	if _, err := ParseOnlinePrivateKeys([]byte(`{"leaf-1":"AA"}`), RootSet{}); err == nil {
		t.Error("an empty root set was accepted")
	}
}

func repositoryFile(t *testing.T, parts ...string) []byte {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	path := filepath.Join(append([]string{filepath.Dir(file), "..", "..", "..", ".."}, parts...)...)
	document, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return document
}

// The checked-in descriptor pins the production primary the apps bundle and a
// marked placeholder for the backup, which strict parsing refuses (release
// verification parses leniently and warns, design D3).
func TestProductionRootSetPinsThePrimaryAndAPendingBackup(t *testing.T) {
	document := repositoryFile(t, "Protocol", "account-v1", "fixtures", "production-root-set.json")
	if _, err := ParseRootSetDescriptor(document, false); err == nil {
		t.Fatal("strict parsing accepted the placeholder backup")
	}
	descriptor, err := ParseRootSetDescriptor(document, true)
	if err != nil {
		t.Fatal(err)
	}
	var bundled struct {
		RootKeyID       string `json:"rootKeyID"`
		PublicKey       string `json:"publicKey"`
		PublicKeySHA256 string `json:"publicKeySHA256"`
	}
	if err := json.Unmarshal(repositoryFile(t, "Protocol", "account-v1", "fixtures", "production-root-descriptor.json"), &bundled); err != nil {
		t.Fatal(err)
	}
	primary, found := descriptor.Set.Root(bundled.RootKeyID)
	digest := sha256.Sum256(primary.PublicKey)
	if !found || descriptor.Set.Len() != 1 || hex.EncodeToString(digest[:]) != bundled.PublicKeySHA256 || base64.RawURLEncoding.EncodeToString(primary.PublicKey) != bundled.PublicKey {
		t.Fatalf("primary = %+v, found %v", primary, found)
	}
	if len(descriptor.Pending) != 1 {
		t.Fatalf("pending = %v", descriptor.Pending)
	}
}

func TestRootSetDescriptorRoundTripsAndRefusesMalformedEntries(t *testing.T) {
	primary, backup := publicKey(mustP256Key(t)), publicKey(mustP256Key(t))
	set, err := NewRootSet(PinnedRoot{KeyID: "root-primary", Suite: SuiteP256V1, PublicKey: primary}, PinnedRoot{KeyID: "root-backup", Suite: SuiteP256V1, PublicKey: backup})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := EncodeRootSetDescriptor(set)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseRootSetDescriptor(encoded, false)
	if err != nil || parsed.Set.Len() != 2 || len(parsed.Pending) != 0 {
		t.Fatalf("round trip = %+v, %v", parsed, err)
	}
	entry := func(id string, key []byte, digest string) map[string]string {
		if digest == "" {
			sum := sha256.Sum256(key)
			digest = hex.EncodeToString(sum[:])
		}
		return map[string]string{"rootKeyID": id, "suite": SuiteP256V1, "publicKey": base64.RawURLEncoding.EncodeToString(key), "publicKeySHA256": digest}
	}
	for name, roots := range map[string][]any{
		"only a placeholder":  {map[string]string{"pending": "later"}},
		"empty placeholder":   {entry("root-primary", primary, ""), map[string]string{"pending": ""}},
		"wrong digest":        {entry("root-primary", primary, hex.EncodeToString(make([]byte, 32)))},
		"unknown field":       {map[string]string{"rootKeyID": "root-primary", "suite": SuiteP256V1, "publicKey": base64.RawURLEncoding.EncodeToString(primary), "publicKeySHA256": "00", "custody": "mac"}},
		"three entries":       {entry("root-primary", primary, ""), entry("root-backup", backup, ""), map[string]string{"pending": "third"}},
		"placeholder and key": {map[string]string{"pending": "x", "rootKeyID": "root-primary"}},
	} {
		document, _ := json.Marshal(map[string]any{"kind": RootSetDescriptorKind, "version": 1, "roots": roots})
		if _, err := ParseRootSetDescriptor(document, true); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for name, document := range map[string]string{
		"wrong kind":     `{"kind":"plainpost.offline-root.v1","version":1,"roots":[]}`,
		"wrong version":  `{"kind":"plainpost.offline-root-set.v1","version":2,"roots":[]}`,
		"duplicate keys": `{"kind":"plainpost.offline-root-set.v1","kind":"plainpost.offline-root-set.v1","version":1,"roots":[]}`,
	} {
		if _, err := ParseRootSetDescriptor([]byte(document), true); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestManifestDraftRoundTripsThroughTheCeremony(t *testing.T) {
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	root := mustP256Key(t)
	draft := rootSignedManifest(t, "root-1", publicKey(root), func([]byte) []byte { return nil }, 7, now)
	encoded, err := EncodeManifestDocument(draft)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseManifestDocument(encoded, true)
	if err != nil || !bytes.Equal(ManifestTranscript(parsed), ManifestTranscript(draft)) {
		t.Fatalf("draft round trip: %v", err)
	}
	if _, err := ParseManifestDocument(encoded, false); err == nil {
		t.Fatal("an unsigned draft parsed as a signed manifest")
	}
	parsed.RootSignature = signLowS(t, root, ManifestTranscript(parsed))
	signed, err := EncodeManifestDocument(parsed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseManifestDocument(signed, true); err == nil {
		t.Fatal("a signed manifest parsed as a draft")
	}
	response, err := EncodeManifestResponse(parsed, nil)
	if err != nil {
		t.Fatal(err)
	}
	manifests, err := ParseManifestResponse(response)
	if err != nil || len(manifests) != 1 {
		t.Fatalf("response = %v", err)
	}
	if _, err := NewManifestService(ManifestConfig{Roots: testRoots("root-1", publicKey(root)), Manifests: manifests, Clock: func() time.Time { return now }}); err != nil {
		t.Fatal(err)
	}
}

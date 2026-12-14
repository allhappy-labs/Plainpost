package account

// Writes Protocol/account-v1/fixtures/root-set-v1.json. Every expectation
// below is written by hand from the design
// (docs/plans/2026-11-22-backup-root-design.md §2, §3); this file only builds
// and signs the manifests. Keys are test-only scalars derived from labels and
// signatures are RFC 6979 (deterministic), so the file is reproducible:
// TestRootSetFixtureIsCurrent fails when it differs, and
// PLAINPOST_WRITE_ROOT_SET_FIXTURE=1 rewrites it.

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/asn1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

const rootSetFixtureEnv = "PLAINPOST_WRITE_ROOT_SET_FIXTURE"

func TestRootSetFixtureIsCurrent(t *testing.T) {
	generated := generateRootSetFixture(t)
	path := rootSetFixturePath(t)
	if os.Getenv(rootSetFixtureEnv) == "1" {
		if err := os.WriteFile(path, generated, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	current, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(current, generated) {
		t.Fatalf("%s is stale: run %s=1 go test ./protocol/account -run TestRootSetFixtureIsCurrent", path, rootSetFixtureEnv)
	}
}

func rootSetFixturePath(t *testing.T) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "..", "..", "Protocol", "account-v1", "fixtures", "root-set-v1.json")
}

// fixtureKey derives a test-only P-256 key from a label.
func fixtureKey(label string) *ecdsa.PrivateKey {
	digest := sha256.Sum256([]byte("Plainpost.RootSetFixture.v1/" + label))
	scalar := new(big.Int).SetBytes(digest[:])
	scalar.Mod(scalar, new(big.Int).Sub(elliptic.P256().Params().N, big.NewInt(1)))
	scalar.Add(scalar, big.NewInt(1))
	key := &ecdsa.PrivateKey{D: scalar}
	key.PublicKey.Curve = elliptic.P256()
	key.PublicKey.X, key.PublicKey.Y = elliptic.P256().ScalarBaseMult(scalar.FillBytes(make([]byte, 32)))
	return key
}

func fixtureSign(key *ecdsa.PrivateKey, message []byte) []byte {
	digest := sha256.Sum256(message)
	der, err := key.Sign(nil, digest[:], crypto.SHA256)
	if err != nil {
		panic(err)
	}
	var signature struct{ R, S *big.Int }
	if _, err := asn1.Unmarshal(der, &signature); err != nil {
		panic(err)
	}
	half := new(big.Int).Rsh(elliptic.P256().Params().N, 1)
	if signature.S.Cmp(half) > 0 {
		signature.S.Sub(elliptic.P256().Params().N, signature.S)
	}
	result := make([]byte, 64)
	signature.R.FillBytes(result[:32])
	signature.S.FillBytes(result[32:])
	return result
}

func fixturePublic(key *ecdsa.PrivateKey) string {
	return base64.RawURLEncoding.EncodeToString(elliptic.Marshal(elliptic.P256(), key.X, key.Y))
}

type rootSetFixtureCase struct {
	ID      string            `json:"id"`
	Doc     string            `json:"doc"`
	Input   any               `json:"input"`
	Expect  any               `json:"expect"`
	Pending map[string]string `json:"pending,omitempty"`
}

func generateRootSetFixture(t *testing.T) []byte {
	t.Helper()
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	notBefore, expiresAt := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 11, 1, 0, 0, 0, 0, time.UTC)
	primary, backup, successor, stranger := fixtureKey("primary"), fixtureKey("backup"), fixtureKey("successor"), fixtureKey("stranger")
	root := func(id string, key *ecdsa.PrivateKey, suite string) map[string]string {
		return map[string]string{"rootKeyID": id, "suite": suite, "publicKey": fixturePublic(key)}
	}
	pinnedPB := []any{root("root-primary", primary, SuiteP256V1), root("root-backup", backup, SuiteP256V1)}
	pinnedBS := []any{root("root-backup", backup, SuiteP256V1), root("root-successor", successor, SuiteP256V1)}

	// manifest signs a one-leaf manifest naming rootID with signer.
	manifest := func(rootID string, signer *ecdsa.PrivateKey, version uint64, leaf *ecdsa.PrivateKey) SignedManifest {
		value := SignedManifest{RootKeyID: rootID, Version: version, NotBefore: notBefore, ExpiresAt: expiresAt, Keys: []ManifestKey{{
			ID: "pagination-v" + string(rune('0'+version)), Purpose: PurposeTrustPagination, PublicKey: elliptic.Marshal(elliptic.P256(), leaf.X, leaf.Y),
			NotBefore: notBefore, ExpiresAt: expiresAt, Status: KeyActive,
		}}}
		value.RootSignature = fixtureSign(signer, ManifestTranscript(value))
		return value
	}
	leaf := func(version uint64) *ecdsa.PrivateKey { return fixtureKey("leaf-" + string(rune('0'+version))) }
	response := func(current SignedManifest, overlap ...SignedManifest) json.RawMessage {
		encoded, err := EncodeManifestResponse(current, overlap)
		if err != nil {
			t.Fatal(err)
		}
		return encoded
	}
	verify := func(roots []any, body json.RawMessage) map[string]any {
		return map[string]any{"op": "verify-manifests", "roots": roots, "response": body, "now": now.Format(time.RFC3339)}
	}
	accepted := func(current string, signers ...string) map[string]any {
		return map[string]any{"result": "accepted", "current": current, "signers": signers}
	}
	rejected := map[string]any{"result": "rejected"}

	v1P := manifest("root-primary", primary, 1, leaf(1))
	v2B := manifest("root-backup", backup, 2, leaf(2))
	tampered := v2B
	tampered.Keys = append([]ManifestKey(nil), v2B.Keys...)
	tampered.Keys[0].ExpiresAt = expiresAt.Add(-time.Hour)
	leakedBackup := manifest("root-primary", primary, 1, backup)

	cases := []rootSetFixtureCase{
		{ID: "single-root-signs", Doc: "Today's shape: one pinned root signs the current manifest.", Input: verify([]any{root("root-primary", primary, SuiteP256V1)}, response(v1P)), Expect: accepted("1", "root-primary")},
		{ID: "primary-signs-with-backup-pinned", Doc: "Both roots pinned; the primary signs.", Input: verify(pinnedPB, response(v1P)), Expect: accepted("1", "root-primary")},
		{ID: "backup-signs", Doc: "Both roots pinned; the backup signs the next version (a promotion).", Input: verify(pinnedPB, response(v2B)), Expect: accepted("2", "root-backup")},
		{ID: "backup-current-primary-overlap", Doc: "One response mixes roots: the backup's current manifest and the primary's overlap.", Input: verify(pinnedPB, response(v2B, v1P)), Expect: accepted("2", "root-backup", "root-primary")},
		{ID: "promoted-set-accepts-backup", Doc: "After the primary retires the set pins the backup and its successor; the backup's manifest stays valid.", Input: verify(pinnedBS, response(v2B)), Expect: accepted("2", "root-backup")},
		{ID: "retired-root-overlap-refused", Doc: "After retirement a response still carrying the old primary's overlap is refused as a whole.", Input: verify(pinnedBS, response(v2B, v1P)), Expect: rejected},
		{ID: "retired-root-refused", Doc: "A manifest only the retired primary signed is refused.", Input: verify(pinnedBS, response(v1P)), Expect: rejected},
		{ID: "compromised-root-refused", Doc: "A rogue high version the retired primary signs is refused by the new set.", Input: verify(pinnedBS, response(manifest("root-primary", primary, 9, stranger))), Expect: rejected},
		{ID: "unpinned-root-refused", Doc: "A root the set doesn't pin signs nothing.", Input: verify(pinnedPB, response(manifest("root-stranger", stranger, 3, leaf(3)))), Expect: rejected},
		{ID: "crossed-signature-refused", Doc: "The backup's signature under the primary's ID is refused.", Input: verify(pinnedPB, response(manifest("root-primary", backup, 3, leaf(3)))), Expect: rejected},
		{ID: "pinned-id-foreign-key-refused", Doc: "A stranger's signature under the backup's ID is refused.", Input: verify(pinnedPB, response(manifest("root-backup", stranger, 3, leaf(3)))), Expect: rejected},
		{ID: "same-version-two-roots-refused", Doc: "Versions are one sequence across roots: version 1 under both roots is refused.", Input: verify(pinnedPB, response(manifest("root-backup", backup, 1, leaf(2)), v1P)), Expect: rejected},
		{ID: "online-key-equals-backup-refused", Doc: "No online key may equal any pinned root, the backup included.", Input: verify(pinnedPB, response(leakedBackup)), Expect: rejected},
		{ID: "tampered-backup-manifest-refused", Doc: "A changed key window breaks the backup's signature.", Input: verify(pinnedPB, response(tampered)), Expect: rejected},
		{ID: "three-roots-refused", Doc: "A set holds at most two roots.", Input: verify([]any{root("root-primary", primary, SuiteP256V1), root("root-backup", backup, SuiteP256V1), root("root-successor", successor, SuiteP256V1)}, response(v1P)), Expect: rejected},
		{ID: "unknown-root-suite-refused", Doc: "A root with an unknown suite refuses the whole set: a root is authority, so it isn't kept without authority.", Input: verify([]any{root("root-primary", primary, SuiteP256V1), root("root-backup", backup, "p384-v1")}, response(v1P)), Expect: rejected},
		{ID: "duplicate-root-key-refused", Doc: "Two IDs for one key refuse the set.", Input: verify([]any{root("root-primary", primary, SuiteP256V1), root("root-backup", primary, SuiteP256V1)}, response(v1P)), Expect: rejected},
	}

	entry := func(id string, key *ecdsa.PrivateKey) map[string]string {
		public := elliptic.Marshal(elliptic.P256(), key.X, key.Y)
		digest := sha256.Sum256(public)
		return map[string]string{"rootKeyID": id, "suite": SuiteP256V1, "publicKey": fixturePublic(key), "publicKeySHA256": hex.EncodeToString(digest[:])}
	}
	descriptor := func(roots ...any) map[string]any {
		return map[string]any{"kind": RootSetDescriptorKind, "version": 1, "roots": roots}
	}
	parse := func(document map[string]any, allowPending bool) map[string]any {
		return map[string]any{"op": "parse-root-set", "descriptor": document, "allowPending": allowPending}
	}
	parsed := func(pending int, roots ...string) map[string]any {
		return map[string]any{"result": "accepted", "roots": roots, "pending": pending}
	}
	placeholder := map[string]string{"pending": "backup root: the owner hands over the public key"}
	wrongDigest := entry("root-primary", primary)
	wrongDigest["publicKeySHA256"] = hex.EncodeToString(make([]byte, 32))
	extraField := entry("root-primary", primary)
	extraField["custody"] = "secure-enclave"
	cases = append(cases,
		rootSetFixtureCase{ID: "descriptor-pair", Doc: "A complete descriptor pins both roots in order.", Input: parse(descriptor(entry("root-primary", primary), entry("root-backup", backup)), false), Expect: parsed(0, "root-primary", "root-backup")},
		rootSetFixtureCase{ID: "descriptor-placeholder-lenient", Doc: "A marked placeholder pins the primary only when pending entries are allowed (builds, tests).", Input: parse(descriptor(entry("root-primary", primary), placeholder), true), Expect: parsed(1, "root-primary")},
		rootSetFixtureCase{ID: "descriptor-placeholder-strict", Doc: "Strict parsing refuses a placeholder (the root ceremony; release verification parses leniently and warns, design D3).", Input: parse(descriptor(entry("root-primary", primary), placeholder), false), Expect: rejected},
		rootSetFixtureCase{ID: "descriptor-only-placeholder", Doc: "At least one real root is required.", Input: parse(descriptor(placeholder), true), Expect: rejected},
		rootSetFixtureCase{ID: "descriptor-digest-mismatch", Doc: "publicKeySHA256 must match the key.", Input: parse(descriptor(wrongDigest), true), Expect: rejected},
		rootSetFixtureCase{ID: "descriptor-unknown-field", Doc: "Entries are closed.", Input: parse(descriptor(extraField), true), Expect: rejected},
	)

	var out bytes.Buffer
	out.WriteString("{\n  \"kind\": \"account-v1.vectors\",\n  \"schemaVersion\": 1,\n")
	out.WriteString("  \"description\": \"The pinned offline root set (docs/plans/2026-11-22-backup-root-design.md §2, §3): either of two pinned roots signs a Central key manifest, and the plainpost.offline-root-set.v1 descriptor. Readers: Go protocol/account/root_set_vectors_test.go; Swift RootSetVectorTests (PlainpostAccountProtocolTests). Written by protocol/account/root_set_fixture_test.go from test-only keys with RFC 6979 signatures; each expectation is the design's. A verify-manifests case is accepted when the root set is valid, every manifest in the response verifies under the pinned root it names, and a current manifest exists at now; signers lists each manifest's rootKeyID in response order.\",\n")
	out.WriteString("  \"source\": \"spec\",\n  \"cases\": [\n")
	for index, c := range cases {
		encoded, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		out.WriteString("    ")
		out.Write(encoded)
		if index < len(cases)-1 {
			out.WriteString(",")
		}
		out.WriteString("\n")
	}
	out.WriteString("  ]\n}\n")
	return out.Bytes()
}

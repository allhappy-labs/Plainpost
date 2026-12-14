package account

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"encoding/base64"
	"encoding/json"
	"sort"
	"strconv"
	"testing"
	"time"
)

func TestManifestServiceRejectsEvenByteIdenticalDuplicateVersion(t *testing.T) {
	now := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)
	root := mustP256Key(t)
	online := mustP256Key(t)
	manifest := signedTestManifest(t, root, online, 1, now)
	if _, err := NewManifestService(ManifestConfig{
		Roots:     testRoots("root-1", publicKey(root)),
		Manifests: []SignedManifest{manifest, manifest},
		Clock:     func() time.Time { return now },
	}); err == nil {
		t.Fatal("duplicate manifest version accepted")
	}
}

func TestManifestServiceRejectsOutOfSchemaKeyIDs(t *testing.T) {
	now := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)
	root := mustP256Key(t)
	online := mustP256Key(t)
	manifest := signedTestManifest(t, root, online, 1, now)
	manifest.Keys[0].ID = "bootstrap key"
	manifest.RootSignature = signLowS(t, root, ManifestTranscript(manifest))
	if _, err := NewManifestService(ManifestConfig{
		Roots:     testRoots("root-1", publicKey(root)),
		Manifests: []SignedManifest{manifest},
		Clock:     func() time.Time { return now },
	}); err == nil {
		t.Fatal("space-containing manifest key ID accepted")
	}
}

func TestManifestServiceRejectsOfflineRootAndResponseWidePublicKeyReuse(t *testing.T) {
	now := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)
	root := mustP256Key(t)
	online := mustP256Key(t)
	for name, manifests := range map[string][]SignedManifest{
		"offline root as online":                {signedManifestWithKeys(t, root, 1, now, []ManifestKey{testManifestKey("bootstrap-1", PurposeBootstrapChallenge, root, now)})},
		"same public key under another purpose": {signedManifestWithKeys(t, root, 1, now, []ManifestKey{testManifestKey("bootstrap-1", PurposeBootstrapChallenge, online, now), testManifestKey("pagination-1", PurposeTrustPagination, online, now)})},
		"same public key across overlap":        {signedManifestWithKeys(t, root, 2, now, []ManifestKey{testManifestKey("bootstrap-2", PurposeBootstrapChallenge, online, now)}), signedManifestWithKeys(t, root, 1, now, []ManifestKey{testManifestKey("bootstrap-1", PurposeBootstrapChallenge, online, now)})},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := NewManifestService(ManifestConfig{Roots: testRoots("root-1", publicKey(root)), Manifests: manifests, Clock: func() time.Time { return now }}); err == nil {
				t.Fatal("reused or offline-root online public key accepted")
			}
		})
	}
}

func TestPaginationSignerRequiresACurrentActivePaginationKey(t *testing.T) {
	now := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)
	root := mustP256Key(t)
	base := []ManifestKey{
		testManifestKey("bootstrap-1", PurposeBootstrapChallenge, mustP256Key(t), now),
		testManifestKey("pagination-1", PurposeTrustPagination, mustP256Key(t), now),
		testManifestKey("recovery-1", PurposeRecoveryAuth, mustP256Key(t), now),
	}
	base[0].PrivateKey, base[2].PrivateKey = nil, nil
	for _, mutation := range []struct {
		name string
		edit func([]ManifestKey) []ManifestKey
	}{
		{"missing", func(keys []ManifestKey) []ManifestKey { return []ManifestKey{keys[0], keys[2]} }},
		{"unbound", func(keys []ManifestKey) []ManifestKey { keys[1].PrivateKey = nil; return keys }},
		{"revoked", func(keys []ManifestKey) []ManifestKey { keys[1].Status = KeyRevoked; return keys }},
		{"future", func(keys []ManifestKey) []ManifestKey { keys[1].NotBefore = now.Add(time.Minute); return keys }},
		{"expired", func(keys []ManifestKey) []ManifestKey { keys[1].ExpiresAt = now; return keys }},
	} {
		t.Run(mutation.name, func(t *testing.T) {
			keys := append([]ManifestKey(nil), base...)
			keys = mutation.edit(keys)
			manifest := signedManifestWithKeys(t, root, 1, now, keys)
			service, err := NewManifestService(ManifestConfig{Roots: testRoots("root-1", publicKey(root)), Manifests: []SignedManifest{manifest}, Clock: func() time.Time { return now }})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := service.PaginationSigner(now); err == nil {
				t.Fatal("pagination signer without a current active bound key accepted")
			}
		})
	}
	valid := signedManifestWithKeys(t, root, 1, now, base)
	service, err := NewManifestService(ManifestConfig{Roots: testRoots("root-1", publicKey(root)), Manifests: []SignedManifest{valid}, Clock: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	if signer, err := service.PaginationSigner(now); err != nil || signer.ID != "pagination-1" {
		t.Fatalf("valid pagination key rejected: %#v / %v", signer, err)
	}
}

func TestPaginationSignerRequiresASeparatePurposeBoundPrivateKey(t *testing.T) {
	now := time.Date(2026, 8, 8, 12, 0, 0, 0, time.UTC)
	root := mustP256Key(t)
	bootstrap := mustP256Key(t)
	pagination := mustP256Key(t)
	recovery := mustP256Key(t)
	manifest := signedManifestWithKeys(t, root, 1, now, []ManifestKey{
		testManifestKey("bootstrap-1", PurposeBootstrapChallenge, bootstrap, now),
		testManifestKey("pagination-1", PurposeTrustPagination, pagination, now),
		testManifestKey("recovery-1", PurposeRecoveryAuth, recovery, now),
	})
	for index := range manifest.Keys {
		manifest.Keys[index].PrivateKey = nil
	}
	boundBootstrap, err := BindPurposePrivateKeys([]SignedManifest{manifest}, map[string]*ecdsa.PrivateKey{"bootstrap-1": bootstrap}, PurposeBootstrapChallenge)
	if err != nil {
		t.Fatal(err)
	}
	bound, err := BindPurposePrivateKeys(boundBootstrap, map[string]*ecdsa.PrivateKey{"pagination-1": pagination}, PurposeTrustPagination)
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewManifestService(ManifestConfig{Roots: testRoots(manifest.RootKeyID, publicKeyBytes(&root.PublicKey)), Manifests: bound, Clock: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	signer, err := service.PaginationSigner(now)
	if err != nil || signer.ID != "pagination-1" || signer.PrivateKey != pagination {
		t.Fatalf("pagination signer = %#v/%v", signer, err)
	}
	if _, err := BindPurposePrivateKeys(boundBootstrap, map[string]*ecdsa.PrivateKey{"recovery-1": recovery}, PurposeTrustPagination); err == nil {
		t.Fatal("bound recovery key as pagination signer")
	}
}

func TestPurposeBindingSupportsSeparatePaginationAndRecoveryRotation(t *testing.T) {
	now := time.Date(2026, 8, 8, 12, 0, 0, 0, time.UTC)
	root, bootstrap, currentPagination, overlapPagination, recovery := mustP256Key(t), mustP256Key(t), mustP256Key(t), mustP256Key(t), mustP256Key(t)
	current := signedManifestWithKeys(t, root, 2, now, []ManifestKey{testManifestKey("bootstrap-2", PurposeBootstrapChallenge, bootstrap, now), testManifestKey("pagination-2", PurposeTrustPagination, currentPagination, now), testManifestKey("recovery-2", PurposeRecoveryAuth, recovery, now)})
	overlap := signedManifestWithKeys(t, root, 1, now, []ManifestKey{testManifestKey("pagination-1", PurposeTrustPagination, overlapPagination, now)})
	for index := range current.Keys {
		current.Keys[index].PrivateKey = nil
	}
	for index := range overlap.Keys {
		overlap.Keys[index].PrivateKey = nil
	}
	bootstrapBound, err := BindPurposePrivateKeys([]SignedManifest{current, overlap}, map[string]*ecdsa.PrivateKey{"bootstrap-2": bootstrap}, PurposeBootstrapChallenge)
	if err != nil {
		t.Fatal(err)
	}
	bound, err := BindPurposePrivateKeys(bootstrapBound, map[string]*ecdsa.PrivateKey{"pagination-2": currentPagination, "pagination-1": overlapPagination}, PurposeTrustPagination)
	if err != nil {
		t.Fatal(err)
	}
	bound, err = BindPurposePrivateKeys(bound, map[string]*ecdsa.PrivateKey{"recovery-2": recovery}, PurposeRecoveryAuth)
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewManifestService(ManifestConfig{Roots: testRoots("root-1", publicKey(root)), Manifests: bound, Clock: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("rotating purpose rings rejected: %v", err)
	}
	signer, err := service.PaginationSigner(now)
	if err != nil || signer.ID != "pagination-2" || signer.PrivateKey != currentPagination {
		t.Fatalf("current pagination signer=%#v err=%v", signer, err)
	}
	recoverySigner, err := service.RecoverySigner(now)
	if err != nil || recoverySigner.ID != "recovery-2" || recoverySigner.PrivateKey != recovery {
		t.Fatalf("current recovery signer=%#v err=%v", recoverySigner, err)
	}
}

func TestRecoverySignerRejectsBootstrapPaginationAndOfflineRootMaterial(t *testing.T) {
	now := time.Date(2026, 8, 9, 12, 0, 0, 0, time.UTC)
	root, bootstrap, pagination, recovery := mustP256Key(t), mustP256Key(t), mustP256Key(t), mustP256Key(t)
	manifest := signedManifestWithKeys(t, root, 1, now, []ManifestKey{
		testManifestKey("bootstrap-1", PurposeBootstrapChallenge, bootstrap, now),
		testManifestKey("pagination-1", PurposeTrustPagination, pagination, now),
		testManifestKey("recovery-1", PurposeRecoveryAuth, recovery, now),
	})
	for index := range manifest.Keys {
		manifest.Keys[index].PrivateKey = nil
	}
	for name, key := range map[string]*ecdsa.PrivateKey{"bootstrap-1": bootstrap, "pagination-1": pagination} {
		if _, err := BindPurposePrivateKeys([]SignedManifest{manifest}, map[string]*ecdsa.PrivateKey{name: key}, PurposeRecoveryAuth); err == nil {
			t.Fatalf("bound %s as recovery signer", name)
		}
	}
	if _, err := BindPurposePrivateKeys([]SignedManifest{manifest}, map[string]*ecdsa.PrivateKey{"recovery-1": root}, PurposeRecoveryAuth); err == nil {
		t.Fatal("bound offline root as recovery signer")
	}
}

func TestOnlinePrivateKeyParserRejectsOfflineRootScalar(t *testing.T) {
	root := mustP256Key(t)
	scalar := make([]byte, 32)
	root.D.FillBytes(scalar)
	document := []byte(`{"bootstrap-1":"` + base64.RawURLEncoding.EncodeToString(scalar) + `"}`)
	if _, err := ParseOnlinePrivateKeys(document, testRoots("root-1", publicKey(root))); err == nil {
		t.Fatal("offline root scalar accepted as online key")
	}
}

func TestManifestRejectsPrivateKeyPublicMismatch(t *testing.T) {
	now := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)
	root := mustP256Key(t)
	key := testManifestKey("bootstrap-1", PurposeBootstrapChallenge, mustP256Key(t), now)
	key.PrivateKey = mustP256Key(t)
	manifest := signedManifestWithKeys(t, root, 1, now, []ManifestKey{key})
	if _, err := NewManifestService(ManifestConfig{Roots: testRoots("root-1", publicKey(root)), Manifests: []SignedManifest{manifest}}); err == nil {
		t.Fatal("online private/public mismatch accepted")
	}
}

func TestBindPurposePrivateKeysConsumesOnlyManifestedBootstrapScalars(t *testing.T) {
	now := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)
	root := mustP256Key(t)
	currentBootstrap, overlapBootstrap := mustP256Key(t), mustP256Key(t)
	pagination, recovery := mustP256Key(t), mustP256Key(t)
	current := signedManifestWithKeys(t, root, 2, now, []ManifestKey{
		testManifestKey("bootstrap-current", PurposeBootstrapChallenge, currentBootstrap, now),
		testManifestKey("pagination-current", PurposeTrustPagination, pagination, now),
		testManifestKey("recovery-current", PurposeRecoveryAuth, recovery, now),
	})
	overlap := signedManifestWithKeys(t, root, 1, now, []ManifestKey{
		testManifestKey("bootstrap-overlap", PurposeBootstrapChallenge, overlapBootstrap, now),
	})
	document, err := json.Marshal(manifestResponseOutput{
		Kind: "central.bootstrap-key-manifest-response.v1", Current: manifestOutputFrom(current), Overlap: []manifestOutput{manifestOutputFrom(overlap)},
	})
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseManifestResponse(document)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewManifestService(ManifestConfig{Roots: testRoots("root-1", publicKey(root)), Manifests: parsed}); err != nil {
		t.Fatalf("public manifests are not root-authenticated: %v", err)
	}

	for _, testCase := range []struct {
		name        string
		privateKeys map[string]*ecdsa.PrivateKey
		wantError   bool
	}{
		{"current and overlap bootstrap", map[string]*ecdsa.PrivateKey{"bootstrap-current": currentBootstrap, "bootstrap-overlap": overlapBootstrap}, false},
		{"unknown", map[string]*ecdsa.PrivateKey{"bootstrap-current": currentBootstrap, "unknown": mustP256Key(t)}, true},
		{"nonbootstrap", map[string]*ecdsa.PrivateKey{"bootstrap-current": currentBootstrap, "pagination-current": pagination}, true},
		{"purpose mismatch", map[string]*ecdsa.PrivateKey{"bootstrap-current": pagination}, true},
		{"duplicate alias", map[string]*ecdsa.PrivateKey{"bootstrap-current": currentBootstrap, "bootstrap-alias": currentBootstrap}, true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			bound, err := BindPurposePrivateKeys(parsed, testCase.privateKeys, PurposeBootstrapChallenge)
			if (err != nil) != testCase.wantError {
				t.Fatalf("BindPurposePrivateKeys() error = %v, wantError %v", err, testCase.wantError)
			}
			if !testCase.wantError {
				if bound[0].Keys[0].PrivateKey == nil && bound[0].Keys[1].PrivateKey == nil && bound[0].Keys[2].PrivateKey == nil {
					t.Fatal("current bootstrap scalar was not bound")
				}
				if bound[1].Keys[0].PrivateKey == nil {
					t.Fatal("overlap bootstrap scalar was not bound")
				}
			}
		})
	}
}

func TestBootstrapResponseDistributesPublicCurrentAndOverlapOnly(t *testing.T) {
	now := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)
	root := mustP256Key(t)
	currentKey := mustP256Key(t)
	overlapKey := mustP256Key(t)
	current := signedTestManifest(t, root, currentKey, 2, now)
	overlap := signedTestManifest(t, root, overlapKey, 1, now)
	service, err := NewManifestService(ManifestConfig{
		Roots:     testRoots("root-1", publicKey(root)),
		Manifests: []SignedManifest{overlap, current},
		Clock:     func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	body, etag, expiresAt, err := service.BootstrapResponse(now)
	if err != nil {
		t.Fatal(err)
	}
	if !expiresAt.Equal(current.ExpiresAt) || len(etag) != 66 || !bytes.Contains(body, []byte(`"manifestVersion":"2"`)) || !bytes.Contains(body, []byte(`"manifestVersion":"1"`)) {
		t.Fatalf("bootstrap response body/etag/expiry is invalid: %s %q %s", body, etag, expiresAt)
	}
	privateScalar := make([]byte, 32)
	currentKey.D.FillBytes(privateScalar)
	if bytes.Contains(body, []byte(base64.RawURLEncoding.EncodeToString(privateScalar))) {
		t.Fatal("bootstrap response contains online private scalar")
	}
}

func signedTestManifest(t *testing.T, rootKey, onlineKey *ecdsa.PrivateKey, version uint64, now time.Time) SignedManifest {
	t.Helper()
	return signedManifestWithKeys(t, rootKey, version, now, []ManifestKey{testManifestKey("bootstrap-"+strconv.FormatUint(version, 10), PurposeBootstrapChallenge, onlineKey, now)})
}

func testManifestKey(id string, purpose KeyPurpose, private *ecdsa.PrivateKey, now time.Time) ManifestKey {
	return ManifestKey{ID: id, Purpose: purpose, PublicKey: elliptic.Marshal(elliptic.P256(), private.X, private.Y), PrivateKey: private, NotBefore: now.Add(-time.Hour), ExpiresAt: now.Add(time.Hour), Status: KeyActive}
}

func signedManifestWithKeys(t *testing.T, rootKey *ecdsa.PrivateKey, version uint64, now time.Time, keys []ManifestKey) SignedManifest {
	t.Helper()
	sort.Slice(keys, func(i, j int) bool { return keys[i].ID < keys[j].ID })
	manifest := SignedManifest{
		RootKeyID: "root-1",
		Version:   version,
		NotBefore: now.Add(-time.Hour),
		ExpiresAt: now.Add(time.Hour),
		Keys:      keys,
	}
	manifest.RootSignature = signLowS(t, rootKey, ManifestTranscript(manifest))
	return manifest
}

func testRoots(keyID string, publicKey []byte) RootSet {
	roots, err := SingleRoot(keyID, publicKey)
	if err != nil {
		panic(err)
	}
	return roots
}

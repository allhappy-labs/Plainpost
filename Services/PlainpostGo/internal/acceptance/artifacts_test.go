package acceptance

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/account"
)

func TestGenerateArtifactsProducesTheLinkRuntimeInputs(t *testing.T) {
	fixtures := filepath.Join("..", "..", "..", "..", "Protocol", "account-v1", "fixtures")
	first, second := t.TempDir(), t.TempDir()
	now := time.Date(2026, 8, 9, 12, 0, 0, 0, time.UTC)
	if err := GenerateArtifacts(first, fixtures, now); err != nil {
		t.Fatal(err)
	}
	if err := GenerateArtifacts(second, fixtures, now); err != nil {
		t.Fatal(err)
	}
	for _, name := range ArtifactNames() {
		one, err := os.ReadFile(filepath.Join(first, name))
		if err != nil {
			t.Fatal(err)
		}
		two := mustReadArtifact(t, second, name)
		if !bytes.Equal(one, two) {
			t.Fatalf("artifact %s is nondeterministic", name)
		}
		info, err := os.Stat(filepath.Join(first, name))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o077 != 0 {
			t.Fatalf("artifact %s mode = %o", name, info.Mode().Perm())
		}
	}

	rootText := mustReadArtifact(t, first, AccountRootFile)
	root, err := account.ParseOfflineRootPublicKey(rootText)
	if err != nil {
		t.Fatal(err)
	}
	manifestText := mustReadArtifact(t, first, AccountManifestFile)
	manifests, err := account.ParseManifestResponse(manifestText)
	if err != nil {
		t.Fatal(err)
	}
	pagination, err := account.ParseOnlinePrivateKeys(mustReadArtifact(t, first, AccountPaginationRingFile), testRootSet(AcceptanceAccountRootID, root))
	if err != nil {
		t.Fatal(err)
	}
	manifests, err = account.BindPurposePrivateKeys(manifests, pagination, account.PurposeTrustPagination)
	if err != nil {
		t.Fatal(err)
	}
	service, err := account.NewManifestService(account.ManifestConfig{Roots: testRootSet(AcceptanceAccountRootID, root), Manifests: manifests, Clock: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.PaginationSigner(now); err != nil {
		t.Fatalf("link pagination signer is not ready: %v", err)
	}
	if pepper := mustReadArtifact(t, first, IdentityPepperFile); len(pepper) < 32 {
		t.Fatal("identity pepper is shorter than the link runtime accepts")
	}
}

func mustReadArtifact(t *testing.T, directory, name string) []byte {
	t.Helper()
	document, err := os.ReadFile(filepath.Join(directory, name))
	if err != nil {
		t.Fatal(err)
	}
	return document
}

func testRootSet(keyID string, publicKey []byte) account.RootSet {
	roots, err := account.SingleRoot(keyID, publicKey)
	if err != nil {
		panic(err)
	}
	return roots
}

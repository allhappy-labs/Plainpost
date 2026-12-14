package acceptance

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// The acceptance Central serves links only, so its artifacts are the link
// runtime's inputs: the offline root, the signed key manifest (also mounted
// by the Node), the trust-pagination key and the Apple identity pepper.
const (
	AcceptanceAccountRootID   = "plainpost-root-2026-01"
	AccountRootFile           = "account-root-public.txt"
	AccountManifestFile       = "account-manifest.json"
	AccountPaginationRingFile = "account-pagination-ring.json"
	IdentityPepperFile        = "identity-pepper"
)

func ArtifactNames() []string {
	return []string{AccountRootFile, AccountManifestFile, AccountPaginationRingFile, IdentityPepperFile}
}

func GenerateArtifacts(destination, fixtureDirectory string, now time.Time) error {
	if destination == "" || fixtureDirectory == "" || now.IsZero() {
		return errors.New("invalid acceptance artifact destination")
	}
	if err := os.MkdirAll(destination, 0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(destination)
	if err != nil || len(entries) != 0 {
		return errors.New("acceptance artifact destination must be empty")
	}
	central, err := os.ReadFile(filepath.Join(fixtureDirectory, "central-bootstrap-manifest-test-v1.json"))
	if err != nil {
		return err
	}
	var centralManifest map[string]any
	if json.Unmarshal(central, &centralManifest) != nil {
		return errors.New("invalid central fixture")
	}
	centralResponse, _ := json.Marshal(map[string]any{"kind": "central.bootstrap-key-manifest-response.v1", "current": centralManifest, "overlap": []any{}})

	scalar := func(value byte) string {
		bytes := make([]byte, 32)
		bytes[31] = value
		return base64.RawURLEncoding.EncodeToString(bytes)
	}
	files := map[string][]byte{
		AccountRootFile:           []byte("BGsX0fLhLEJH-Lzm5WOkQPJ3A32BLeszoPShOUXYmMKWT-NC4v4af5uO5-tKfA-eFivOM1drMV7Oy7ZAaDe_UfU\n"),
		AccountManifestFile:       centralResponse,
		AccountPaginationRingFile: mustJSON(map[string]string{"pagination-2026-01": scalar(3)}),
		IdentityPepperFile:        []byte("plainpost-acceptance-identity-pepper-2026"),
	}
	for _, name := range ArtifactNames() {
		if err := os.WriteFile(filepath.Join(destination, name), files[name], 0o600); err != nil {
			return err
		}
	}
	return nil
}

func mustJSON(value any) []byte {
	document, _ := json.Marshal(value)
	return document
}

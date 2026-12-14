package backup

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// SEC-6 removed accepting a durable file authenticated under the mounted root
// key itself. Each store below now refuses such a file at its first read, and
// leaves it as it was: nothing migrates it to the purpose key any more.

func legacyRootFixture(t *testing.T, value any) (path string, data []byte) {
	t.Helper()
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	data, ok := value.([]byte)
	if !ok {
		var err error
		if data, err = json.Marshal(value); err != nil {
			t.Fatal(err)
		}
	}
	path = filepath.Join(parent, "state")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path, data
}

func assertLegacyRootFileUntouched(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("the root-keyed file was rewritten")
	}
}

func TestFileResourceRegistryRefusesRootKeyedFile(t *testing.T) {
	root := [32]byte{31}
	resources := []ActiveReferences{}
	tag := registryTag(resources, root)
	path, data := legacyRootFixture(t, fileResourceRegistryRecord{Resources: resources, Tag: hex.EncodeToString(tag[:])})
	registry, err := NewFileResourceRegistry(path, root)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	if got, err := registry.List(context.Background()); err == nil || err.Error() != "resource registry authentication failed" {
		t.Fatalf("List() = %#v, %v; want the authentication refusal", got, err)
	}
	assertLegacyRootFileUntouched(t, path, data)
}

func TestFileRestoreJournalRefusesRootKeyedFile(t *testing.T) {
	root := [32]byte{32}
	record := RestoreRecord{Version: 1, ContainerDigest: [32]byte{1}, ManifestDigest: [32]byte{2}, AttachmentTreeDigest: [32]byte{3}, DatabaseStage: "restore_0123456789abcdef0123456789abcdef", AttachmentStage: "restore-0123456789abcdef0123456789abcdef", Old: ActiveReferences{Database: "old-db", Attachments: "old-files"}, Phase: RestorePhasePrepared}
	if !validRestoreRecord(record) {
		t.Fatal("fixture record is invalid")
	}
	path, data := legacyRootFixture(t, storedRestoreRecord{Record: record, Tag: restoreJournalTag(record, root)})
	journal, err := NewFileRestoreJournal(path, root)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	if got, err := journal.Load(context.Background()); err == nil || err.Error() != "restore journal integrity failure" {
		t.Fatalf("Load() = %#v, %v; want the integrity refusal", got, err)
	}
	assertLegacyRootFileUntouched(t, path, data)
}

func TestFileExternalCopyObligationsRefuseRootKeyedFile(t *testing.T) {
	root := [32]byte{33}
	account := identity.AccountID{1}
	value := ExternalCopyObligation{Version: 1, AccountID: account.String(), Revision: 1, ContainerDigest: [32]byte{4}, ManifestDigest: [32]byte{5}, Status: ExternalCopyUnknown}
	// The pre-SEC-6 format: the same record and label, tagged under the root.
	sealed, err := (&FileExternalCopyObligations{key: root}).encode(value)
	if err != nil {
		t.Fatal(err)
	}
	path, data := legacyRootFixture(t, sealed)
	store, err := NewFileExternalCopyObligations(path, root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if got, err := store.Status(context.Background(), account); err == nil || err.Error() != "external copy obligation integrity failure" {
		t.Fatalf("Status() = %q, %v; want the integrity refusal", got, err)
	}
	if err := store.RecordBackup(context.Background(), account, Receipt{ContainerDigest: [32]byte{6}, ManifestDigest: [32]byte{7}}); err == nil {
		t.Fatal("a backup was recorded over a root-keyed obligation")
	}
	assertLegacyRootFileUntouched(t, path, data)
}

func TestFileOfflineDeletionEvidenceRefusesRootKeyedFile(t *testing.T) {
	root := [32]byte{34}
	activation := ActivationIdentity{AccountID: identity.AccountID{1}, NodeID: identity.DeviceID{2}}
	issued := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	attestation := OfflineDeletionAttestation{Version: 1, AccountID: activation.AccountID.String(), NodeID: activation.NodeID.String(), State: "clean", IssuedAt: issued, ExpiresAt: issued.Add(time.Hour)}
	attestation.Tag = offlineDeletionTag(attestation, root)
	path, data := legacyRootFixture(t, attestation)
	evidence, err := NewFileOfflineDeletionEvidence(path, root)
	if err != nil {
		t.Fatal(err)
	}
	defer evidence.Close()
	if err := evidence.Verify(context.Background(), activation); !errors.Is(err, ErrRestoreBlockedByDeletion) {
		t.Fatalf("Verify() = %v, want blocked", err)
	}
	assertLegacyRootFileUntouched(t, path, data)
}

package keyderivation

import "testing"

func TestPurposeKeysAreStableAndIndependent(t *testing.T) {
	root := [32]byte{7}
	first, err := DerivePurposeKey(root, PurposeRestoreRegistry)
	if err != nil {
		t.Fatal(err)
	}
	restarted, err := DerivePurposeKey(root, PurposeRestoreRegistry)
	if err != nil {
		t.Fatal(err)
	}
	if first != restarted {
		t.Fatal("purpose key changed across restart")
	}
	for _, purpose := range []string{PurposePurgeJournal, PurposeEraseJournal, PurposeCleanupCheckpoint, PurposeOfflineEvidence, PurposeExternalRecovery, PurposeExternalCopies} {
		other, err := DerivePurposeKey(root, purpose)
		if err != nil {
			t.Fatal(err)
		}
		if first == other {
			t.Fatalf("purpose key reused for %q", purpose)
		}
	}
}

func TestPurposeKeysRejectUnknownLabelsAndZeroRoot(t *testing.T) {
	if _, err := DerivePurposeKey([32]byte{}, PurposeEraseJournal); err == nil {
		t.Fatal("zero root accepted")
	}
	if _, err := DerivePurposeKey([32]byte{1}, "registry"); err == nil {
		t.Fatal("unversioned/unknown purpose accepted")
	}
}

func TestBackupContainerPurposeIsDistinct(t *testing.T) {
	root := [32]byte{1}
	container, err := DerivePurposeKey(root, PurposeBackupContainer)
	if err != nil {
		t.Fatal(err)
	}
	registry, _ := DerivePurposeKey(root, PurposeRestoreRegistry)
	if container == root || container == registry {
		t.Fatal("the backup container key is not a distinct child of the root")
	}
}

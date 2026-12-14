package backup

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestExternalCopyObligationIsDurableFreshAndInvalidatedByNewBackup(t *testing.T) {
	account := identity.AccountID{1}
	root := t.TempDir()
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	var key [32]byte
	key[0] = 3
	store, err := NewFileExternalCopyObligations(filepath.Join(root, "obligations"), key)
	if err != nil {
		t.Fatal(err)
	}
	first := Receipt{ContainerDigest: [32]byte{4}, ManifestDigest: [32]byte{5}}
	second := Receipt{ContainerDigest: [32]byte{6}, ManifestDigest: [32]byte{7}}
	if got, err := store.Status(context.Background(), account); err != nil || got != ExternalCopyUnknown {
		t.Fatalf("initial status = %q/%v, want unknown", got, err)
	}
	if err := store.RecordBackup(context.Background(), account, first); err != nil {
		t.Fatal(err)
	}
	if got, err := store.Status(context.Background(), account); err != nil || got != ExternalCopyUnknown {
		t.Fatalf("unattested status = %q/%v", got, err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if err := store.AttestDeletedAt(context.Background(), account, first, 1, now); err != nil {
		t.Fatal(err)
	}
	if got, err := store.Status(context.Background(), account); err != nil || got != ExternalCopyNone {
		t.Fatalf("fresh clearance = %q/%v", got, err)
	}
	if err := store.RecordBackup(context.Background(), account, second); err != nil {
		t.Fatal(err)
	}
	if got, err := store.Status(context.Background(), account); err != nil || got != ExternalCopyUnknown {
		t.Fatalf("new backup clearance = %q/%v", got, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := NewFileExternalCopyObligations(filepath.Join(root, "obligations"), key)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := restarted.Status(context.Background(), account); err != nil || got != ExternalCopyUnknown {
		t.Fatalf("restart status = %q/%v", got, err)
	}
}

func TestExternalCopyMissingRecordIsBlockingForEveryAccount(t *testing.T) {
	parent := t.TempDir()
	_ = os.Chmod(parent, 0o700)
	var key [32]byte
	key[0] = 11
	store, err := NewFileExternalCopyObligations(filepath.Join(parent, "obligations"), key)
	if err != nil {
		t.Fatal(err)
	}
	for _, account := range []identity.AccountID{{1}, {2}} {
		status, statusErr := store.Status(context.Background(), account)
		if status != ExternalCopyUnknown || statusErr != nil {
			t.Fatalf("missing account %v status = %q/%v, want blocking unknown", account, status, statusErr)
		}
	}
}

func TestExternalCopyReservationBlocksBeforeCaptureAndOnlyCompletionClearsIt(t *testing.T) {
	parent := t.TempDir()
	_ = os.Chmod(parent, 0o700)
	var key [32]byte
	key[0] = 12
	store, err := NewFileExternalCopyObligations(filepath.Join(parent, "obligations"), key)
	if err != nil {
		t.Fatal(err)
	}
	account := identity.AccountID{3}
	reservation, err := store.ReserveBackup(context.Background(), account)
	if err != nil {
		t.Fatal(err)
	}
	if status, statusErr := store.Status(context.Background(), account); status != ExternalCopyUnknown || statusErr != nil {
		t.Fatalf("reserved status = %q/%v, want blocking unknown", status, statusErr)
	}
	receipt := Receipt{ContainerDigest: [32]byte{4}, ManifestDigest: [32]byte{5}}
	if err := store.CompleteBackup(context.Background(), account, reservation, receipt); err != nil {
		t.Fatal(err)
	}
	if status, statusErr := store.Status(context.Background(), account); status != ExternalCopyUnknown || statusErr != nil {
		t.Fatalf("completed-but-unattested status = %q/%v, want blocking unknown", status, statusErr)
	}
	if err := store.AttestDeletedAt(context.Background(), account, receipt, reservation.Revision, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if status, statusErr := store.Status(context.Background(), account); status != ExternalCopyNone || statusErr != nil {
		t.Fatalf("attested status = %q/%v, want none", status, statusErr)
	}
}

func TestExternalCopyObligationRejectsStaleOrTamperedAttestation(t *testing.T) {
	account := identity.AccountID{2}
	root := t.TempDir()
	_ = os.Chmod(root, 0o700)
	var key [32]byte
	key[0] = 8
	store, err := NewFileExternalCopyObligations(filepath.Join(root, "obligations"), key)
	if err != nil {
		t.Fatal(err)
	}
	receipt := Receipt{ContainerDigest: [32]byte{9}, ManifestDigest: [32]byte{10}}
	if err := store.RecordBackup(context.Background(), account, receipt); err != nil {
		t.Fatal(err)
	}
	if err := store.AttestDeletedAt(context.Background(), account, receipt, 2, time.Now().UTC()); err == nil {
		t.Fatal("wrong revision accepted")
	}
	if err := store.AttestDeletedAt(context.Background(), account, Receipt{ContainerDigest: [32]byte{11}, ManifestDigest: receipt.ManifestDigest}, 1, time.Now().UTC()); err == nil {
		t.Fatal("substituted backup accepted")
	}
	if err := os.WriteFile(filepath.Join(root, "obligations"), []byte(`{"version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Status(context.Background(), account); err == nil {
		t.Fatal("tampered obligation accepted")
	}
}

func TestExternalCopyUncertainReservationRetainsReceiptAndCanBeAttested(t *testing.T) {
	account := identity.AccountID{7}
	root := t.TempDir()
	_ = os.Chmod(root, 0o700)
	var key [32]byte
	key[0] = 17
	store, err := NewFileExternalCopyObligations(filepath.Join(root, "obligations"), key)
	if err != nil {
		t.Fatal(err)
	}
	reservation, err := store.ReserveBackup(context.Background(), account)
	if err != nil {
		t.Fatal(err)
	}
	receipt := Receipt{ContainerDigest: [32]byte{8}, ManifestDigest: [32]byte{9}}
	if err := store.RecordUncertainBackup(context.Background(), account, reservation, receipt); err != nil {
		t.Fatal(err)
	}
	latest, err := store.Latest(context.Background(), account)
	if err != nil || !latest.Pending || latest.BackupID != reservation.ID || latest.Revision != reservation.Revision || latest.ContainerDigest != receipt.ContainerDigest || latest.ManifestDigest != receipt.ManifestDigest {
		t.Fatalf("uncertain latest = %#v, %v", latest, err)
	}
	if err := store.AttestDeletedAt(context.Background(), account, receipt, reservation.Revision, time.Now().UTC()); err != nil {
		t.Fatalf("pending attestation = %v", err)
	}
	if status, err := store.Status(context.Background(), account); err != nil || status != ExternalCopyNone {
		t.Fatalf("attested pending status = %q/%v", status, err)
	}
}

func TestExternalCopyFailedReservationCanBeAttestedByExactBinding(t *testing.T) {
	account := identity.AccountID{8}
	root := t.TempDir()
	_ = os.Chmod(root, 0o700)
	var key [32]byte
	key[0] = 18
	store, err := NewFileExternalCopyObligations(filepath.Join(root, "obligations"), key)
	if err != nil {
		t.Fatal(err)
	}
	reservation, err := store.ReserveBackup(context.Background(), account)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AttestReservationDeletedAt(context.Background(), account, reservation, time.Now().UTC()); err != nil {
		t.Fatalf("failed reservation attestation = %v", err)
	}
	if status, err := store.Status(context.Background(), account); err != nil || status != ExternalCopyNone {
		t.Fatalf("failed reservation status = %q/%v", status, err)
	}
	wrong := ExternalCopyReservation{Revision: reservation.Revision, ID: [16]byte{99}}
	if err := store.AttestReservationDeletedAt(context.Background(), account, wrong, time.Now().UTC()); err == nil {
		t.Fatal("wrong reservation binding accepted")
	}
}

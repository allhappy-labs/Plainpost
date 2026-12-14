package main

import (
	"context"
	"crypto/sha256"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/backup"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// SEC-1: startup refuses a quota whose backups the Node could not restore, and
// accepts every ordinary one.
func TestNodeBackupLimitsRefuseAQuotaWhoseBackupsCannotBeRestored(t *testing.T) {
	if _, err := nodeBackupLimits(config.Config{AttachmentQuotaBytes: math.MaxInt64}); err == nil || !strings.Contains(err.Error(), "PLAINPOST_NODE_ATTACHMENT_QUOTA_BYTES") {
		t.Fatalf("nodeBackupLimits(MaxInt64) = %v, want a refusal naming the setting", err)
	}
	limits, err := nodeBackupLimits(config.Config{AttachmentQuotaBytes: 10 << 30})
	if err != nil || limits.AttachmentBytes < 10<<30 {
		t.Fatalf("nodeBackupLimits(10 GiB) = %+v, %v", limits, err)
	}
	if got := buildProductionOperationsConfig(config.Config{AttachmentQuotaBytes: 10 << 30}, nodeResources{}, nil).backupLimits; got != limits {
		t.Fatalf("operations backup limits = %+v, want the quota's %+v", got, limits)
	}
}

type fixedBackupKey [32]byte

func (key fixedBackupKey) Key(context.Context) ([32]byte, error) { return key, nil }

// SEC-1: a receipt is never marked verified for a container whose manifest this
// Node's restore would refuse.
func TestVerifyBackupReceiptRefusesABackupOverTheRestoreLimits(t *testing.T) {
	key := fixedBackupKey{9}
	activation := backup.ActivationIdentity{AccountID: identity.AccountID{1}, NodeID: identity.DeviceID{2}, TrustEpoch: 7, TrustCommitDigest: [32]byte{3}, NodeSchemaVersion: 4}
	manifest := backup.Manifest{AccountID: activation.AccountID, NodeID: activation.NodeID, TrustEpoch: activation.TrustEpoch, TrustCommitDigest: activation.TrustCommitDigest, NodeSchemaVersion: activation.NodeSchemaVersion, PostgreSQLMajor: backup.SupportedPostgreSQLMajor, CreatedAt: time.Now().UTC().Truncate(time.Second)}
	small, err := backup.LimitsForQuota(100 << 20)
	if err != nil {
		t.Fatal(err)
	}
	// The container declares an attachment larger than the small quota's cap.
	entries := []backup.Entry{
		{Name: "attachments/a", Size: small.AttachmentBytes + 1, Mode: 0o600, SHA256: sha256.Sum256([]byte("a"))},
		{Name: "postgres.dump", Size: 2, Mode: 0o600, SHA256: sha256.Sum256([]byte("db"))},
	}
	directory := t.TempDir()
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "managed.ppb")
	writer, err := backup.NewWriter(path, key, manifest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte("dbx")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Finalize(entries); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	manifest.Entries = entries
	manifestDigest, err := backup.CanonicalManifestDigest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	receipt := backup.Receipt{ContainerDigest: writer.Digest(), ManifestDigest: manifestDigest}
	if err := verifyBackupReceipt(context.Background(), backup.PathDestination(path), receipt, key, activation, small); err == nil {
		t.Fatal("verification accepted a backup the restore would refuse")
	}
	large, err := backup.LimitsForQuota(10 << 30)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyBackupReceipt(context.Background(), backup.PathDestination(path), receipt, key, activation, large); err != nil {
		t.Fatalf("verification under limits that admit the backup = %v", err)
	}
}

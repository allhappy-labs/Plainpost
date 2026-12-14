//go:build darwin || linux

package backup

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// testManifestEntryLimit is the bound the entry-limit boundary tests run
// under: small enough that looping to it on disk is cheap, large enough to
// leave the bound's off-by-one edges distinct.
const testManifestEntryLimit = 256

// withManifestEntryLimit lowers the manifest entry bound for one test and
// restores it afterwards. The t.Setenv is what keeps that safe: the testing
// package panics if a test that called Setenv calls t.Parallel (or runs under a
// parallel parent), and top-level parallel tests only start once every
// sequential test has finished, so no other test sees the lowered value.
func withManifestEntryLimit(t *testing.T, limit int) {
	t.Helper()
	t.Setenv("PLAINPOST_BACKUP_TEST_MANIFEST_ENTRY_LIMIT", strconv.Itoa(limit))
	previous := maxManifestEntries
	maxManifestEntries = limit
	t.Cleanup(func() { maxManifestEntries = previous })
}

// Production reads 131,072 entries, the bound the format spec states; the
// boundary tests exercise the same checks under a lowered value instead.
func TestManifestEntryLimitIsTheSpecifiedBound(t *testing.T) {
	if manifestEntryLimit != 131072 || maxManifestEntries != manifestEntryLimit {
		t.Fatalf("manifest entry bound = %d (in effect %d), want 131072", manifestEntryLimit, maxManifestEntries)
	}
	document, err := os.ReadFile("../../../../../Protocol/node-backup-v1/backup-format.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(strings.Fields(string(document)), " "), "at most 131,072 entries") {
		t.Fatal("Protocol/node-backup-v1/backup-format.md no longer states the 131,072-entry bound")
	}
	t.Run("seam-restores", func(t *testing.T) {
		withManifestEntryLimit(t, testManifestEntryLimit)
		if maxManifestEntries != testManifestEntryLimit {
			t.Fatalf("lowered bound = %d", maxManifestEntries)
		}
	})
	if maxManifestEntries != manifestEntryLimit {
		t.Fatalf("bound after the seam = %d, want %d", maxManifestEntries, manifestEntryLimit)
	}
}

// sizedEntries is a manifest's entries for a dump of dumpBytes and
// attachmentBytes split into objects of at most 50 MiB, without the bytes.
func sizedEntries(dumpBytes, attachmentBytes uint64) []Entry {
	entries := []Entry{}
	for index := 0; attachmentBytes > 0; index++ {
		size := attachmentBytes
		if size > 50<<20 {
			size = 50 << 20
		}
		attachmentBytes -= size
		entries = append(entries, Entry{Name: fmt.Sprintf("attachments/%02x/%064x", index%256, index), Size: size, Mode: 0o600, SHA256: sha256.Sum256([]byte{byte(index)})})
	}
	entries = append(entries, Entry{Name: "postgres.dump", Size: dumpBytes, Mode: 0o600, SHA256: sha256.Sum256([]byte("dump"))})
	sortEntries(entries)
	return entries
}

func sortEntries(entries []Entry) {
	for i := 1; i < len(entries); i++ {
		for j := i; j > 0 && entries[j].Name < entries[j-1].Name; j-- {
			entries[j], entries[j-1] = entries[j-1], entries[j]
		}
	}
}

// SEC-1, the auditor's case: a 300 MiB dump and 300 MiB of attachments on a
// Node whose quota admits them is restorable under the derived limits (the old
// fixed 512 MiB cap refused it at restore while capture had published it).
func TestDerivedLimitsRestoreTheAuditorsThreeHundredPlusThreeHundredMiBBackup(t *testing.T) {
	limits, err := LimitsForQuota(300 << 20)
	if err != nil {
		t.Fatal(err)
	}
	entries := sizedEntries(300<<20, 300<<20)
	if err := CheckRestorable(entries, limits); err != nil {
		t.Fatalf("capture check = %v, want the backup accepted", err)
	}
	coordinator := newRestoreCoordinatorForTest(t, nil, nil, nil)
	coordinator.MaxPayloadBytes = limits.PayloadBytes
	manifest := Manifest{AccountID: coordinator.Activation.AccountID, NodeID: coordinator.Activation.NodeID, TrustEpoch: coordinator.Activation.TrustEpoch, TrustCommitDigest: coordinator.Activation.TrustCommitDigest, NodeSchemaVersion: coordinator.Activation.NodeSchemaVersion, PostgreSQLMajor: SupportedPostgreSQLMajor, Entries: entries}
	if err := coordinator.validateManifest(manifest); err != nil {
		t.Fatalf("restore validateManifest = %v, want the backup capture accepted to restore", err)
	}
	// The old fixed cap is what refused it.
	coordinator.MaxPayloadBytes = 512 << 20
	if err := coordinator.validateManifest(manifest); err == nil {
		t.Fatal("the old 512 MiB cap accepted 600 MiB: the regression case no longer reproduces")
	}
}

// Whatever capture accepts, the restore under the same limits accepts: the
// checks are one function, so "verified, then unrestorable" cannot recur.
func TestCaptureCheckAndRestoreAgreeOnEveryCase(t *testing.T) {
	limits, err := LimitsForQuota(100 << 20)
	if err != nil {
		t.Fatal(err)
	}
	coordinator := newRestoreCoordinatorForTest(t, nil, nil, nil)
	coordinator.MaxPayloadBytes = limits.PayloadBytes
	for _, tc := range []struct {
		name                  string
		dump, attachments     uint64
		wantCaptureRestorable bool
	}{
		{"small", 1 << 20, 10 << 20, true},
		{"at the attachment cap", 1 << 20, limits.AttachmentBytes, true},
		{"over the attachment cap", 1 << 20, limits.AttachmentBytes + 1, false},
		{"dump at its cap", MaxDumpBytes, 1, true},
		{"dump over its cap", MaxDumpBytes + 1, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entries := sizedEntries(tc.dump, tc.attachments)
			captureErr := CheckRestorable(entries, limits)
			if (captureErr == nil) != tc.wantCaptureRestorable {
				t.Fatalf("CheckRestorable = %v, want restorable %t", captureErr, tc.wantCaptureRestorable)
			}
			manifest := Manifest{AccountID: coordinator.Activation.AccountID, NodeID: coordinator.Activation.NodeID, TrustEpoch: coordinator.Activation.TrustEpoch, TrustCommitDigest: coordinator.Activation.TrustCommitDigest, NodeSchemaVersion: coordinator.Activation.NodeSchemaVersion, PostgreSQLMajor: SupportedPostgreSQLMajor, Entries: entries}
			if captureErr == nil {
				if err := coordinator.validateManifest(manifest); err != nil {
					t.Fatalf("capture accepted a backup the restore refuses: %v", err)
				}
			}
		})
	}
}

// Backup refuses to publish a capture the restore would refuse: the container
// is aborted, nothing appears at the destination.
func TestBackupRefusesToPublishABackupOverTheRestoreLimits(t *testing.T) {
	limits, err := LimitsForQuota(100 << 20)
	if err != nil {
		t.Fatal(err)
	}
	quiescer := &recordingQuiescer{}
	coordinator, err := NewCoordinator(CoordinatorDependencies{
		Quiescer: quiescer,
		Dump: dumpFunc(func(_ context.Context, writer io.Writer) error {
			_, err := io.WriteString(writer, "database")
			return err
		}),
		Attachments: snapshotFunc(func(_ context.Context, writer io.Writer) ([]Entry, error) {
			if _, err := io.WriteString(writer, "x"); err != nil {
				return nil, err
			}
			// One entry declaring more than the attachment cap.
			return []Entry{{Name: "attachments/a", Size: limits.AttachmentBytes + 1, Mode: 0o600, SHA256: sha256.Sum256([]byte("x"))}}, nil
		}),
		Activation: testActivation(t),
		Key:        keyFunc(func(context.Context) ([32]byte, error) { return testKey(), nil }),
		Limits:     limits,
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "too-big.ppb")
	if _, err := coordinator.Backup(context.Background(), PathDestination(path)); !errors.Is(err, ErrBackupNotRestorable) {
		t.Fatalf("Backup over the restore limits = %v, want ErrBackupNotRestorable", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an unrestorable backup was published: %v", err)
	}
	if quiescer.releases() != 1 {
		t.Fatalf("lease releases = %d", quiescer.releases())
	}
}

// A coordinator built without limits uses the smallest quota's, never none.
func TestCoordinatorWithoutLimitsUsesTheSmallestQuotas(t *testing.T) {
	coordinator, err := NewCoordinator(CoordinatorDependencies{Quiescer: &recordingQuiescer{}, Dump: dumpFunc(func(context.Context, io.Writer) error { return nil }), Attachments: snapshotFunc(func(context.Context, io.Writer) ([]Entry, error) { return nil, nil }), Activation: testActivation(t), Key: keyFunc(func(context.Context) ([32]byte, error) { return testKey(), nil })})
	if err != nil {
		t.Fatal(err)
	}
	want, _ := LimitsForQuota(100 << 20)
	if coordinator.dependencies.Limits != want {
		t.Fatalf("default limits = %+v, want %+v", coordinator.dependencies.Limits, want)
	}
}

// The derived limits scale with the quota and cover its ciphertext; a quota
// whose caps would pass a file offset is refused (startup refuses it).
func TestLimitsForQuota(t *testing.T) {
	for _, quota := range []uint64{100 << 20, 300 << 20, 10 << 30, 1 << 40} {
		limits, err := LimitsForQuota(quota)
		if err != nil {
			t.Fatalf("LimitsForQuota(%d) = %v", quota, err)
		}
		ciphertext := quota + (quota>>20+1)*20 + 64*uint64(maxManifestEntries)
		if limits.AttachmentBytes < ciphertext || limits.PayloadBytes != limits.AttachmentBytes+MaxDumpBytes {
			t.Fatalf("quota %d: limits %+v do not cover its ciphertext %d plus the dump", quota, limits, ciphertext)
		}
	}
	if _, err := LimitsForQuota(math.MaxInt64); !errors.Is(err, ErrBackupLimits) {
		t.Fatalf("LimitsForQuota(MaxInt64) = %v, want ErrBackupLimits", err)
	}
	largest := MaxQuotaForRestorableBackups()
	if _, err := LimitsForQuota(largest); err != nil {
		t.Fatalf("largest accepted quota %d refused: %v", largest, err)
	}
	if _, err := LimitsForQuota(largest + 1); err == nil {
		t.Fatalf("quota %d past the largest accepted", largest+1)
	}
}

// A manifest no reader would open is refused at capture.
func TestCheckRestorableRefusesAManifestOverItsByteLimit(t *testing.T) {
	limits, _ := LimitsForQuota(1 << 40)
	long := make([]byte, maxEntryNameBytes-len("attachments/"))
	for index := range long {
		long[index] = 'a'
	}
	entries := []Entry{}
	for index := 0; encodedManifestSize(entries) <= maxManifestBytes; index++ {
		name := fmt.Sprintf("attachments/%06d%s", index, long[6:])
		entries = append(entries, Entry{Name: name, Size: 1, Mode: 0o600, SHA256: sha256.Sum256([]byte(name))})
	}
	entries = append(entries, Entry{Name: "postgres.dump", Size: 1, Mode: 0o600, SHA256: sha256.Sum256([]byte("dump"))})
	if err := CheckRestorable(entries, limits); !errors.Is(err, ErrBackupNotRestorable) {
		t.Fatalf("CheckRestorable over the manifest byte limit = %v", err)
	}
}

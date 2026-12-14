package backup

import (
	"errors"
	"fmt"
	"math"
)

// MaxDumpBytes bounds the postgres.dump entry of one backup (32 GiB). The
// attachment quota does not bound the database, so this is a fixed allowance: a
// backup whose dump is larger is refused at capture, never published as verified
// and then refused at restore.
const MaxDumpBytes uint64 = 32 << 30

// attachmentCiphertextOverheadShift and attachmentEntryAllowance size the
// attachment cap from the quota: an attachment object's ciphertext is its
// plaintext plus a 64-byte header and 20 bytes per 1 MiB record, so quota +
// quota/2^14 (64 bytes per MiB) + 1 KiB per manifest entry covers every
// object the quota admits, whichever of the two sizes the quota counts.
const (
	attachmentCiphertextOverheadShift = 14
	attachmentEntryAllowance          = 1 << 10
)

// Limits are one Node's backup and restore caps. Capture, verification and
// restore use the same values, so a backup the Node publishes as verified is
// one its own restore accepts (SEC-1).
type Limits struct {
	// AttachmentBytes caps the attachment entries' total size: the filesystem
	// snapshot's MaxBytes and the restore stages' MaxBytes.
	AttachmentBytes uint64
	// PayloadBytes caps every entry together, the restore coordinator's
	// MaxPayloadBytes: AttachmentBytes plus MaxDumpBytes.
	PayloadBytes uint64
}

// ErrBackupLimits is LimitsForQuota's refusal: the quota's backups could not be
// restored (their caps overflow what a file offset can address).
var ErrBackupLimits = errors.New("attachment quota is too large for its backups to be restored")

// LimitsForQuota derives the backup and restore caps from the Node's attachment
// quota (PLAINPOST_NODE_ATTACHMENT_QUOTA_BYTES). It refuses a quota whose caps
// would pass math.MaxInt64, the largest size a restore can stage; startup
// refuses such a configuration.
func LimitsForQuota(quota uint64) (Limits, error) {
	if quota == 0 || quota > math.MaxInt64 {
		return Limits{}, ErrBackupLimits
	}
	entries := uint64(maxManifestEntries) * attachmentEntryAllowance
	overhead := quota >> attachmentCiphertextOverheadShift
	limits := Limits{AttachmentBytes: quota + overhead + entries}
	limits.PayloadBytes = limits.AttachmentBytes + MaxDumpBytes
	if limits.AttachmentBytes < quota || limits.PayloadBytes < limits.AttachmentBytes || limits.PayloadBytes > math.MaxInt64 {
		return Limits{}, ErrBackupLimits
	}
	return limits, nil
}

// MaxQuotaForRestorableBackups is the largest attachment quota LimitsForQuota
// accepts.
func MaxQuotaForRestorableBackups() uint64 {
	low, high := uint64(1), uint64(math.MaxInt64)
	for low < high {
		mid := low + (high-low+1)/2
		if _, err := LimitsForQuota(mid); err == nil {
			low = mid
		} else {
			high = mid - 1
		}
	}
	return low
}

// ErrBackupNotRestorable is Backup's and verification's refusal of a manifest
// this Node's restore would refuse.
var ErrBackupNotRestorable = errors.New("backup exceeds the restore limits")

// CheckRestorable applies to a backup's entries the checks the restore
// coordinator applies (count, names, order, sizes against limits, one database
// payload), plus the dump and attachment caps and the encoded manifest size.
// Backup runs it before publishing, and verification before a receipt is
// marked verified.
func CheckRestorable(entries []Entry, limits Limits) error {
	if limits.PayloadBytes == 0 || limits.AttachmentBytes == 0 {
		return fmt.Errorf("%w: limits are unset", ErrBackupNotRestorable)
	}
	if err := validateRestoreEntries(entries, limits.PayloadBytes); err != nil {
		return fmt.Errorf("%w: %v", ErrBackupNotRestorable, err)
	}
	var attachments uint64
	for _, entry := range entries {
		if entry.Name == "postgres.dump" {
			if entry.Size > MaxDumpBytes {
				return fmt.Errorf("%w: the PostgreSQL dump is %d bytes, over the %d-byte limit", ErrBackupNotRestorable, entry.Size, MaxDumpBytes)
			}
			continue
		}
		attachments += entry.Size
	}
	if attachments > limits.AttachmentBytes {
		return fmt.Errorf("%w: attachments total %d bytes, over the %d-byte limit", ErrBackupNotRestorable, attachments, limits.AttachmentBytes)
	}
	if size := encodedManifestSize(entries); size > maxManifestBytes {
		return fmt.Errorf("%w: the manifest would be %d bytes, over the %d-byte limit", ErrBackupNotRestorable, size, maxManifestBytes)
	}
	return nil
}

// encodedManifestSize is encodeManifest's output length for entries.
func encodedManifestSize(entries []Entry) int {
	const fixed = 16 + 16 + 8 + 32 + 4 + 2 + 8 + 4
	size := fixed
	for _, entry := range entries {
		size += 4 + len(entry.Name) + 8 + 4 + 32
	}
	return size
}

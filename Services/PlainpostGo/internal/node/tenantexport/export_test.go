package tenantexport

import (
	"archive/tar"
	"bytes"
	"context"
	"io"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
)

// ImportReceiptOfArchiveForTest is the receipt an import of the sealed
// archive answers.
func ImportReceiptOfArchiveForTest(ctx context.Context, keys tenantkeys.ArchiveKeys, r io.Reader) (string, error) {
	_, opened, err := openArchive(ctx, keys, r)
	if err != nil {
		return "", err
	}
	body, _, err := readArchiveManifest(tar.NewReader(opened))
	if err != nil {
		return "", err
	}
	return importReceipt(body), nil
}

// OpenArchiveForTest opens a sealed archive: the tenant its key was wrapped
// for, and the tar stream.
func OpenArchiveForTest(ctx context.Context, keys tenantkeys.ArchiveKeys, sealed []byte) (tenant.ID, []byte, error) {
	id, opened, err := openArchive(ctx, keys, bytes.NewReader(sealed))
	if err != nil {
		return tenant.ID{}, nil, err
	}
	plain, err := io.ReadAll(opened)
	return id, plain, err
}

// SealArchiveForTest seals a tar stream as Export does, for tenant id.
func SealArchiveForTest(ctx context.Context, keys tenantkeys.ArchiveKeys, id tenant.ID, plain []byte) ([]byte, error) {
	var out bytes.Buffer
	sealer := newArchiveSealer(ctx, keys, id, &out, 0)
	if _, err := sealer.Write(plain); err != nil {
		return nil, err
	}
	if err := sealer.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// SetEraseCheckedForTest sets the erase watcher's test hook (see
// Exporter.eraseChecked).
func SetEraseCheckedForTest(e *Exporter, hook func(cancelled bool)) { e.eraseChecked = hook }

// SetFrameChunkForTest makes the export's frame records size bytes of the
// tar stream each, so a test's writer sees the stream in many writes.
func SetFrameChunkForTest(e *Exporter, size int) { e.frameChunk = size }

// SetSpoolLimitForTest caps the export spool at limit bytes (Exporter.spoolLimit).
func SetSpoolLimitForTest(e *Exporter, limit int64) { e.spoolLimit = limit }

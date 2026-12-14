package tenantexport

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"testing"

	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/tenantkeystest"
)

func archiveKeysForTest(t *testing.T) tenantkeys.ArchiveKeys {
	t.Helper()
	keys, ok := tenantkeystest.NewEphemeral().(tenantkeys.ArchiveKeys)
	if !ok {
		t.Fatal("the ephemeral provider has no archive key wrap")
	}
	return keys
}

func sealForTest(t *testing.T, keys tenantkeys.ArchiveKeys, id tenant.ID, plain []byte, writes int) []byte {
	t.Helper()
	var out bytes.Buffer
	sealer := newArchiveSealer(context.Background(), keys, id, &out, 0)
	step := max(1, len(plain)/max(1, writes))
	for rest := plain; len(rest) > 0; {
		n := min(step, len(rest))
		if written, err := sealer.Write(rest[:n]); err != nil || written != n {
			t.Fatalf("Write = %d, %v", written, err)
		}
		rest = rest[n:]
	}
	if err := sealer.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func openForTest(keys tenantkeys.ArchiveKeys, sealed []byte) (tenant.ID, []byte, error) {
	id, opener, err := openArchive(context.Background(), keys, bytes.NewReader(sealed))
	if err != nil {
		return tenant.ID{}, nil, err
	}
	plain, err := io.ReadAll(opener)
	return id, plain, err
}

// recordOffsets is where each record of sealed starts, after the header.
func recordOffsets(t *testing.T, sealed []byte) []int {
	t.Helper()
	offset := frameFixedSize + int(binary.BigEndian.Uint16(sealed[frameFixedSize-2:]))
	var offsets []int
	for offset < len(sealed) {
		offsets = append(offsets, offset)
		offset += 5 + int(binary.BigEndian.Uint32(sealed[offset+1:]))
	}
	if offset != len(sealed) {
		t.Fatal("records do not end at the archive's end")
	}
	return offsets
}

// A sealed archive opens to exactly its bytes, across chunk boundaries and
// however the writer was fed; an empty stream is just the final record.
func TestArchiveFrameRoundTrip(t *testing.T) {
	keys := archiveKeysForTest(t)
	id := tenant.NewID()
	for _, size := range []int{0, 1, frameChunkSize - 1, frameChunkSize, frameChunkSize + 1, 3*frameChunkSize + 17} {
		plain := make([]byte, size)
		_, _ = rand.Read(plain)
		for _, writes := range []int{1, 7} {
			sealed := sealForTest(t, keys, id, plain, writes)
			if bytes.Contains(sealed, plain[:min(len(plain), 64)]) && size >= 64 {
				t.Fatalf("size %d: the sealed archive holds its plaintext", size)
			}
			got, opened, err := openForTest(keys, sealed)
			if err != nil || got != id || !bytes.Equal(opened, plain) {
				t.Fatalf("size %d, %d writes: open = %v (tenant %t, equal %t)", size, writes, err, got == id, bytes.Equal(opened, plain))
			}
			if want := (size+frameChunkSize-1)/frameChunkSize + 1; len(recordOffsets(t, sealed)) != want {
				t.Fatalf("size %d: %d records, want %d", size, len(recordOffsets(t, sealed)), want)
			}
		}
	}
}

// A changed, reordered, cut or extended archive does not open, nor one whose
// header names another tenant or version, nor a bare tar (version 1).
func TestArchiveFrameRefusesTampering(t *testing.T) {
	keys := archiveKeysForTest(t)
	id, other := tenant.NewID(), tenant.NewID()
	plain := make([]byte, 2*frameChunkSize+100)
	_, _ = rand.Read(plain)
	sealed := sealForTest(t, keys, id, plain, 1)
	offsets := recordOffsets(t, sealed)
	if len(offsets) != 4 {
		t.Fatalf("records = %d", len(offsets))
	}
	edit := func(change func([]byte) []byte) []byte { return change(bytes.Clone(sealed)) }
	cases := map[string][]byte{
		"flipped chunk byte": edit(func(b []byte) []byte { b[offsets[1]+40] ^= 1; return b }),
		"flipped tag byte":   edit(func(b []byte) []byte { b[offsets[2]-1] ^= 1; return b }),
		"flipped prefix":     edit(func(b []byte) []byte { b[len(frameMagic)+1+16] ^= 1; return b }),
		"flipped wrap":       edit(func(b []byte) []byte { b[frameFixedSize+12] ^= 1; return b }),
		"other tenant":       edit(func(b []byte) []byte { copy(b[len(frameMagic)+1:], other[:]); return b }),
		"version 1":          edit(func(b []byte) []byte { b[len(frameMagic)] = 1; return b }),
		"bad magic":          edit(func(b []byte) []byte { b[0] = 'X'; return b }),
		"no final record":    sealed[:offsets[3]],
		"cut in a chunk":     sealed[:offsets[1]+1000],
		"cut in the header":  sealed[:frameFixedSize-1],
		"empty":              {},
		"trailing byte":      append(bytes.Clone(sealed), 0),
		"final relabelled":   edit(func(b []byte) []byte { b[offsets[3]] = recordChunk; return b }),
		"chunks swapped": edit(func(b []byte) []byte {
			first, second := bytes.Clone(b[offsets[0]:offsets[1]]), bytes.Clone(b[offsets[1]:offsets[2]])
			return append(append(append(b[:offsets[0]:offsets[0]], second...), first...), b[offsets[2]:]...)
		}),
		"chunk dropped": edit(func(b []byte) []byte { return append(b[:offsets[1]:offsets[1]], b[offsets[2]:]...) }),
		"bare tar":      append([]byte("manifest.json"), make([]byte, 1024)...),
	}
	// Another archive's records under this header do not open either.
	again := sealForTest(t, keys, id, plain, 1)
	cases["records of another archive"] = append(bytes.Clone(sealed[:offsets[0]]), again[recordOffsets(t, again)[0]:]...)
	for name, tampered := range cases {
		if _, opened, err := openForTest(keys, tampered); !errors.Is(err, ErrInvalidArchive) {
			t.Errorf("%s: open = %v (%d bytes), want ErrInvalidArchive", name, err, len(opened))
		}
	}
	if _, _, err := openForTest(keys, sealed); err != nil {
		t.Fatalf("the untouched archive: %v", err)
	}
}

// A reader never sees a byte of a record before the record authenticated.
func TestArchiveFrameReleasesOnlyAuthenticatedBytes(t *testing.T) {
	keys := archiveKeysForTest(t)
	id := tenant.NewID()
	plain := bytes.Repeat([]byte{7}, frameChunkSize+10)
	sealed := sealForTest(t, keys, id, plain, 1)
	offsets := recordOffsets(t, sealed)
	sealed[offsets[1]-1] ^= 1 // the first chunk's tag
	_, opener, err := openArchive(context.Background(), keys, bytes.NewReader(sealed))
	if err != nil {
		t.Fatal(err)
	}
	n, err := opener.Read(make([]byte, 16))
	if n != 0 || !errors.Is(err, ErrInvalidArchive) {
		t.Fatalf("Read of a forged first chunk = %d, %v", n, err)
	}
}

// Once the tenant's key is destroyed (its erase), its archives do not open;
// a new export is refused before anything is written.
func TestArchiveFrameOfAnErasedTenantDoesNotOpen(t *testing.T) {
	provider := tenantkeystest.NewEphemeral()
	keys := provider.(tenantkeys.ArchiveKeys)
	id := tenant.NewID()
	sealed := sealForTest(t, keys, id, []byte("rows"), 1)
	if err := provider.Destroy(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if _, _, err := openForTest(keys, sealed); !errors.Is(err, nodepostgres.ErrTenantErased) {
		t.Fatalf("open after the erase = %v, want ErrTenantErased", err)
	}
	var out bytes.Buffer
	sealer := newArchiveSealer(context.Background(), keys, id, &out, 0)
	if _, err := sealer.Write([]byte("rows")); !errors.Is(err, tenantkeys.ErrDestroyed) || out.Len() != 0 {
		t.Fatalf("Write after the erase = %v (%d bytes written)", err, out.Len())
	}
	if err := sealer.Close(); err == nil {
		t.Fatal("Close after a failed Write succeeded")
	}
}

// A read error of the source (the import limit) passes through unchanged.
func TestArchiveFrameKeepsTheSourceError(t *testing.T) {
	keys := archiveKeysForTest(t)
	sealed := sealForTest(t, keys, tenant.NewID(), bytes.Repeat([]byte{1}, 4096), 1)
	limited := &limitedArchive{r: bytes.NewReader(sealed), remaining: int64(len(sealed) - 10)}
	_, opener, err := openArchive(context.Background(), keys, limited)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(opener); !errors.Is(err, ErrArchiveTooLarge) {
		t.Fatalf("ReadAll past the limit = %v, want ErrArchiveTooLarge", err)
	}
}

package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"github.com/allhappy-labs/plainpost/services/internal/node/keyderivation"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestFormatRoundTripEncryptsManifestAndChunks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "backup.ppb")
	key := testKey()
	manifest := testManifest(t)
	entries := testEntries()
	plain := bytes.Repeat([]byte("plainpost-backup-chunk\n"), (MaxPlaintextChunk/(len("plainpost-backup-chunk\n")))+1)

	writer, err := NewWriter(path, key, manifest)
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	if _, err := writer.Write(plain); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := writer.Finalize(entries); err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("Close writer: %v", err)
	}

	container, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read container: %v", err)
	}
	if bytes.Contains(container, []byte(manifest.AccountID.String())) || bytes.Contains(container, plain[:128]) {
		t.Fatal("container persisted plaintext metadata or payload")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat container: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("container mode = %#o, want 0600", got)
	}

	reader, gotManifest, err := Open(path, key)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer reader.Close()
	if got, want := gotManifest.AccountID, manifest.AccountID; got != want {
		t.Fatalf("manifest account = %s, want %s", got, want)
	}
	if got, want := gotManifest.Entries, entries; len(got) != len(want) || got[0] != want[0] {
		t.Fatalf("manifest entries = %#v, want %#v", got, want)
	}
	gotPlain, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read decrypted payload: %v", err)
	}
	if !bytes.Equal(gotPlain, plain) {
		t.Fatal("decrypted payload differs")
	}
}

func TestFormatFinalizesEntryDigestFromSameWriteStream(t *testing.T) {
	path := filepath.Join(t.TempDir(), "backup.ppb")
	base := testManifest(t)
	base.Entries = nil
	writer, err := NewWriter(path, testKey(), base)
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("one live pg_dump stream")
	hash := sha256.New()
	if _, err := writer.Write(payload[:7]); err != nil {
		t.Fatal(err)
	}
	_, _ = hash.Write(payload[:7])
	if _, err := writer.Write(payload[7:]); err != nil {
		t.Fatal(err)
	}
	_, _ = hash.Write(payload[7:])
	var digest [32]byte
	copy(digest[:], hash.Sum(nil))
	final := base
	final.Entries = []Entry{{Name: "postgres.dump", Size: uint64(len(payload)), Mode: 0o600, SHA256: digest}}
	if err := writer.Finalize(final.Entries); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	reader, manifest, err := Open(path, testKey())
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if got := manifest.Entries[0]; got != final.Entries[0] {
		t.Fatalf("final entry = %#v, want %#v", got, final.Entries[0])
	}
	got, err := io.ReadAll(reader)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("read = %q, %v", got, err)
	}
}

func TestFormatRejectsEntriesInFrozenBase(t *testing.T) {
	base := testManifest(t)
	base.Entries = testEntries()
	if _, err := NewWriter(filepath.Join(t.TempDir(), "backup.ppb"), testKey(), base); err == nil {
		t.Fatal("base entries accepted")
	}
}

func TestFormatDigestCoversExactPublishedContainer(t *testing.T) {
	path := writeTestContainer(t, []byte("digest"))
	bytesOnDisk, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256(bytesOnDisk)
	reader, _, err := Open(path, testKey())
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if got := reader.Digest(); got != want {
		t.Fatalf("reader digest = %x, want %x", got, want)
	}
	if _, err := io.ReadAll(reader); err != nil {
		t.Fatal(err)
	}
}

type backupContainerFixture struct {
	Format               string `json:"format"`
	Version              int    `json:"version"`
	TestKeyHex           string `json:"testKeyHex"`
	ContainerKeyPurpose  string `json:"containerKeyPurpose"`
	ContainerKeyHex      string `json:"containerKeyHex"`
	NonceNamespaceHex    string `json:"nonceNamespaceHex"`
	PlaintextUTF8        string `json:"plaintextUTF8"`
	CanonicalManifestHex string `json:"canonicalManifestHex"`
	ContainerHex         string `json:"containerHex"`
	WholeContainerSHA256 string `json:"wholeContainerSHA256"`
}

func readBackupContainerFixture(t *testing.T, name string) backupContainerFixture {
	t.Helper()
	document, err := os.ReadFile("../../../../../Protocol/node-backup-v1/fixtures/" + name)
	if err != nil {
		t.Fatal(err)
	}
	var fixture backupContainerFixture
	decoder := json.NewDecoder(bytes.NewReader(document))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&fixture); err != nil {
		t.Fatal(err)
	}
	return fixture
}

// openFixtureContainer writes the fixture's container to disk and opens it under
// the fixture's test (root) key, checking its payload, manifest and digest.
func openFixtureContainer(t *testing.T, fixture backupContainerFixture) {
	t.Helper()
	container, _ := hex.DecodeString(fixture.ContainerHex)
	wantManifest, _ := hex.DecodeString(fixture.CanonicalManifestHex)
	wantDigest, _ := hex.DecodeString(fixture.WholeContainerSHA256)
	path := filepath.Join(t.TempDir(), "fixture.ppb")
	if err := os.WriteFile(path, container, 0o600); err != nil {
		t.Fatal(err)
	}
	reader, manifest, err := Open(path, testKey())
	if err != nil {
		t.Fatalf("Open(v%d fixture) = %v", fixture.Version, err)
	}
	got, err := io.ReadAll(reader)
	digest := reader.Digest()
	closeErr := reader.Close()
	if err != nil || closeErr != nil || string(got) != fixture.PlaintextUTF8 || !bytes.Equal(digest[:], wantDigest) {
		t.Fatalf("v%d fixture readback = %q, %v, %v, digest %x", fixture.Version, got, err, closeErr, digest)
	}
	wire, err := encodeManifest(manifest)
	if err != nil || !bytes.Equal(wire, wantManifest) {
		t.Fatalf("v%d fixture manifest = %x, %v", fixture.Version, wire, err)
	}
}

// TestVectorBackupContainer reads Protocol/node-backup-v1/fixtures: v2 is what a
// writer writes, byte for byte, sealed under the "backup-container" purpose key;
// v1 (sealed under the root key itself) is refused with ErrLegacyContainer since
// reading it was removed (SEC-6).
func TestVectorBackupContainer(t *testing.T) {
	t.Run("v2-written-and-read", func(t *testing.T) {
		fixture := readBackupContainerFixture(t, "backup-v2.json")
		key := testKey()
		if fixture.Version != 2 || fixture.TestKeyHex != hex.EncodeToString(key[:]) || fixture.ContainerKeyPurpose != keyderivation.PurposeBackupContainer {
			t.Fatalf("fixture header = %+v", fixture)
		}
		derived, err := keyderivation.DerivePurposeKey(key, keyderivation.PurposeBackupContainer)
		if err != nil || hex.EncodeToString(derived[:]) != fixture.ContainerKeyHex {
			t.Fatalf("container key = %x, %v; want the fixture's %s", derived, err, fixture.ContainerKeyHex)
		}
		path := filepath.Join(t.TempDir(), "written.ppb")
		base := testManifest(t)
		payload := []byte(fixture.PlaintextUTF8)
		namespace, _ := hex.DecodeString(fixture.NonceNamespaceHex)
		writer, err := newWriter(path, key, base, bytes.NewReader(namespace))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write(payload); err != nil {
			t.Fatal(err)
		}
		entries := []Entry{{Name: "postgres.dump", Size: uint64(len(payload)), Mode: 0o600, SHA256: sha256.Sum256(payload)}}
		if err := writer.Finalize(entries); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		container, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if want, _ := hex.DecodeString(fixture.ContainerHex); !bytes.Equal(container, want) {
			t.Fatalf("written container = %x, want the v2 fixture", container)
		}
		openFixtureContainer(t, fixture)
		// Relabelled v1, the same bytes are refused before any key is used.
		relabelled := append([]byte(nil), container...)
		relabelled[len(containerMagic)] = containerVersionLegacy
		relabelledPath := filepath.Join(t.TempDir(), "relabelled.ppb")
		if err := os.WriteFile(relabelledPath, relabelled, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := Open(relabelledPath, key); !errors.Is(err, ErrLegacyContainer) {
			t.Fatalf("Open(relabelled v1) = %v, want ErrLegacyContainer", err)
		}
	})
	t.Run("v1-refused", func(t *testing.T) {
		fixture := readBackupContainerFixture(t, "backup-v1.json")
		if fixture.Version != 1 {
			t.Fatalf("fixture version = %d", fixture.Version)
		}
		container, _ := hex.DecodeString(fixture.ContainerHex)
		path := filepath.Join(t.TempDir(), "v1.ppb")
		if err := os.WriteFile(path, container, 0o600); err != nil {
			t.Fatal(err)
		}
		if reader, _, err := Open(path, testKey()); !errors.Is(err, ErrLegacyContainer) || reader != nil {
			t.Fatalf("Open(v1 fixture) = %v, %v; want ErrLegacyContainer", reader, err)
		}
		// A restore of it fails at reader-open and says why.
		_, _, _, err := (fileRestoreReader{}).Open(context.Background(), FileSource{Path: path}, testKey())
		if !errors.Is(err, ErrRestoreRejected) || !errors.Is(err, ErrLegacyContainer) {
			t.Fatalf("restore reader Open(v1) = %v, want ErrRestoreRejected carrying ErrLegacyContainer", err)
		}
		failure := &RestorePrepareFailure{Step: RestorePrepareStepReaderOpen, cause: err}
		if !strings.Contains(failure.Error(), "backup container v1 is no longer supported") {
			t.Fatalf("prepare failure = %q, want it to name the v1 refusal", failure.Error())
		}
	})
}

func TestBackupManifestUsesSupportedPostgreSQLMajor(t *testing.T) {
	key := testKey()
	coordinator, err := NewCoordinator(CoordinatorDependencies{
		Quiescer: &recordingQuiescer{},
		Dump: dumpFunc(func(_ context.Context, writer io.Writer) error {
			_, err := io.WriteString(writer, "database")
			return err
		}),
		Attachments: snapshotFunc(func(context.Context, io.Writer) ([]Entry, error) { return nil, nil }),
		Activation:  testActivation(t),
		Key:         keyFunc(func(context.Context) ([32]byte, error) { return key, nil }),
	})
	if err != nil {
		t.Fatalf("NewCoordinator: %v", err)
	}
	path := filepath.Join(t.TempDir(), "backup.ppb")
	if _, err := coordinator.Backup(context.Background(), PathDestination(path)); err != nil {
		t.Fatalf("Backup: %v", err)
	}
	reader, manifest, err := Open(path, key)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer reader.Close()
	if got, want := manifest.PostgreSQLMajor, uint16(18); got != want {
		t.Fatalf("backup manifest PostgreSQL major = %d, want %d", got, want)
	}
}

func TestFormatCloseBeforeEOFReportsIncompleteConsumption(t *testing.T) {
	reader, _, err := Open(writeTestContainer(t, []byte("payload")), testKey())
	if err != nil {
		t.Fatal(err)
	}
	if err := reader.Close(); err == nil {
		t.Fatal("early Close accepted")
	}
}

func TestFormatWriteFailureIsStickyAndUnpublished(t *testing.T) {
	path := filepath.Join(t.TempDir(), "backup.ppb")
	writer, err := NewWriter(path, testKey(), testManifest(t))
	if err != nil {
		t.Fatal(err)
	}
	original := writer.file
	staging := writer.staging
	failing := &failingFile{backupFile: original, err: errDiskFailed}
	writer.file = failing
	if _, err := writer.Write(bytes.Repeat([]byte("x"), MaxPlaintextChunk)); err == nil {
		t.Fatal("write accepted failure")
	}
	if err := writer.Close(); !errors.Is(err, errDiskFailed) {
		t.Fatalf("Close error = %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("destination published after write failure")
	}
	if _, err := os.Stat(staging); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("staging remained after terminal failure")
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("unexpected destination entries: %#v", entries)
	}
	if !failing.closed || !writer.closed {
		t.Fatal("terminal write failure did not close writer")
	}
	if _, err := writer.Write([]byte("again")); !errors.Is(err, errDiskFailed) {
		t.Fatalf("subsequent write = %v", err)
	}
}

var errDiskFailed = errors.New("disk failed")

type failingFile struct {
	backupFile
	err    error
	failed bool
	closed bool
}

func (f *failingFile) Close() error { f.closed = true; return f.backupFile.Close() }

func (f *failingFile) Write(p []byte) (int, error) {
	if !f.failed {
		f.failed = true
		n, _ := f.backupFile.Write(p[:min(3, len(p))])
		return n, f.err
	}
	return 0, f.err
}

func TestManifestDecodeRejectsCanonicalViolations(t *testing.T) {
	base := testManifest(t)
	base.Entries = testEntries()
	wire, err := encodeManifest(base)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name   string
		mutate func([]byte)
	}{
		{"zero trust digest", func(v []byte) { clear(v[40:72]) }},
		{"invalid UTF8", func(v []byte) { v[94] = 0xff }},
		{"nul entry", func(v []byte) { v[94] = 0 }},
		{"zero entry digest", func(v []byte) { clear(v[119:151]) }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			value := append([]byte(nil), wire...)
			test.mutate(value)
			if _, err := decodeManifest(value); err == nil {
				t.Fatal("non-canonical manifest decoded")
			}
		})
	}
}

func TestManifestRejectsNon0600EntryMode(t *testing.T) {
	manifest := testManifest(t)
	manifest.Entries = []Entry{{Name: "postgres.dump", Size: 1, Mode: 0o644, SHA256: sha256.Sum256([]byte("x"))}}
	if _, err := encodeManifest(manifest); err == nil {
		t.Fatal("non-0600 mode encoded")
	}
	manifest.Entries[0].Mode = 0o600
	wire, err := encodeManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	binary.BigEndian.PutUint32(wire[115:119], 0o644)
	if _, err := decodeManifest(wire); err == nil {
		t.Fatal("non-0600 mode decoded")
	}
}

func TestManifestRejectsZeroEntryDigestOnEncode(t *testing.T) {
	manifest := testManifest(t)
	manifest.Entries = []Entry{{Name: "postgres.dump", Size: 0, Mode: 0o600}}
	if _, err := encodeManifest(manifest); err == nil {
		t.Fatal("zero entry digest encoded")
	}
}

func TestPublicationUncertaintyPreservesVisibleDestination(t *testing.T) {
	path := filepath.Join(t.TempDir(), "backup.ppb")
	writer, err := NewWriter(path, testKey(), testManifest(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte("published")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Finalize(testEntries()); err != nil {
		t.Fatal(err)
	}
	staging := writer.staging
	calls := 0
	writer.syncDirectory = func() error {
		calls++
		if calls == 2 {
			return errors.New("sync failed")
		}
		return writer.directory.Sync()
	}
	err = writer.Close()
	if !errors.Is(err, ErrPublicationUncertain) {
		t.Fatalf("Close=%v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("published destination missing")
	}
	if _, err := os.Stat(staging); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("staging remains")
	}
	bytesOnDisk, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	wantDigest := sha256.Sum256(bytesOnDisk)
	reader, manifest, err := Open(path, testKey())
	if err != nil {
		t.Fatal(err)
	}
	got, readErr := io.ReadAll(reader)
	closeErr := reader.Close()
	if readErr != nil || closeErr != nil || !bytes.Equal(got, []byte("published")) || len(manifest.Entries) != 1 || manifest.Entries[0].Mode != 0o600 || reader.Digest() != wantDigest {
		t.Fatal("published backup readback differs")
	}
	writer.Abort()
	if _, err := os.Stat(path); err != nil {
		t.Fatal("Abort deleted published destination")
	}
	reader, _, err = Open(path, testKey())
	if err != nil {
		t.Fatal("Abort corrupted destination")
	}
	_, _ = io.ReadAll(reader)
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestRecoverPublishedBackupReestablishesDirectoryDurabilityAndAuthenticatesReceipt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "published.ppb")
	key := testKey()
	manifest := testManifest(t)
	writer, err := NewWriter(path, key, manifest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte("payload")); err != nil {
		t.Fatal(err)
	}
	entry := Entry{Name: "postgres.dump", Size: 7, Mode: 0o600, SHA256: sha256.Sum256([]byte("payload"))}
	if err := writer.Finalize([]Entry{entry}); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	receipt := Receipt{ContainerDigest: writer.Digest(), ManifestDigest: mustManifestDigest(t, Manifest{AccountID: manifest.AccountID, NodeID: manifest.NodeID, TrustEpoch: manifest.TrustEpoch, TrustCommitDigest: manifest.TrustCommitDigest, NodeSchemaVersion: manifest.NodeSchemaVersion, PostgreSQLMajor: manifest.PostgreSQLMajor, CreatedAt: manifest.CreatedAt, Entries: []Entry{entry}})}
	if err := RecoverPublishedBackup(context.Background(), PathDestination(path), key, receipt); err != nil {
		t.Fatalf("RecoverPublishedBackup: %v", err)
	}
}

func clear(value []byte) {
	for i := range value {
		value[i] = 0
	}
}

func TestFormatRejectsTamperingAndTruncation(t *testing.T) {
	path := writeTestContainer(t, bytes.Repeat([]byte("x"), MaxPlaintextChunk+19))
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name   string
		mutate func([]byte) []byte
		key    [32]byte
	}{
		{"wrong key", func(value []byte) []byte { return value }, [32]byte{99}},
		{"altered header", func(value []byte) []byte { value[0] ^= 1; return value }, testKey()},
		{"altered manifest", func(value []byte) []byte { value[recordPayloadOffset(value, 0)] ^= 1; return value }, testKey()},
		{"truncated", func(value []byte) []byte { return value[:len(value)-1] }, testKey()},
		{"trailing data", func(value []byte) []byte { return append(value, 1) }, testKey()},
		{"reordered chunks", swapFirstTwoChunks, testKey()},
		{"duplicate counter", func(value []byte) []byte {
			first, second := chunkOffsets(value)
			copy(value[second+1:second+5], value[first+1:first+5])
			return value
		}, testKey()},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			candidate := append([]byte(nil), original...)
			candidate = test.mutate(candidate)
			candidatePath := filepath.Join(t.TempDir(), "mutated.ppb")
			if err := os.WriteFile(candidatePath, candidate, 0o600); err != nil {
				t.Fatal(err)
			}
			reader, _, err := Open(candidatePath, test.key)
			if err == nil {
				_, err = io.ReadAll(reader)
				_ = reader.Close()
			}
			if err == nil {
				t.Fatal("tampered container was accepted")
			}
		})
	}
}

func TestFormatRefusesOverwrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "backup.ppb")
	if err := os.WriteFile(path, []byte("do not overwrite"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewWriter(path, testKey(), testManifest(t)); err == nil {
		t.Fatal("NewWriter accepted an existing destination")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, []byte("do not overwrite")) {
		t.Fatal("existing destination changed")
	}
}

func TestFormatFailsBeforeCounterReuse(t *testing.T) {
	writer, err := NewWriter(filepath.Join(t.TempDir(), "backup.ppb"), testKey(), testManifest(t))
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Abort()
	writer.nextCounter = math.MaxUint32
	if _, err := writer.Write([]byte("one chunk")); !errors.Is(err, ErrCounterExhausted) {
		t.Fatalf("Write error = %v, want ErrCounterExhausted", err)
	}
}

func TestFormatWritesAllBytesToPartialDestination(t *testing.T) {
	var dst shortWriter
	if err := writeAll(&dst, []byte("partial destination writes must be completed")); err != nil {
		t.Fatalf("writeAll: %v", err)
	}
	if got, want := dst.Bytes(), []byte("partial destination writes must be completed"); !bytes.Equal(got, want) {
		t.Fatalf("destination = %q, want %q", got, want)
	}
}

func FuzzFormatRejectsMalformedContainers(f *testing.F) {
	f.Add([]byte("PLAINPOST-NODE-BACKUP"))
	f.Add(append([]byte("PLAINPOST-NODE-BACKUP"), make([]byte, headerSize-len("PLAINPOST-NODE-BACKUP"))...))
	f.Add(fuzzValidContainer(f))
	f.Fuzz(func(t *testing.T, data []byte) {
		path := filepath.Join(t.TempDir(), "fuzz.ppb")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		reader, _, err := Open(path, testKey())
		if err == nil {
			_, _ = io.ReadAll(reader)
			_ = reader.Close()
		}
	})
}

func fuzzValidContainer(f *testing.F) []byte {
	f.Helper()
	directory, err := os.MkdirTemp("", "plainpost-backup-fuzz-")
	if err != nil {
		f.Fatal(err)
	}
	defer os.RemoveAll(directory)
	path := filepath.Join(directory, "backup.ppb")
	account, _ := identity.ParseAccountID("11111111-1111-4111-8111-111111111111")
	node, _ := identity.ParseDeviceID("22222222-2222-4222-8222-222222222222")
	epoch, _ := identity.NewTrustEpoch(7)
	manifest := Manifest{AccountID: account, NodeID: node, TrustEpoch: epoch, TrustCommitDigest: sha256.Sum256([]byte("trust commit")), NodeSchemaVersion: 3, PostgreSQLMajor: 18, CreatedAt: time.Date(2026, 8, 20, 1, 2, 3, 0, time.UTC)}
	writer, err := NewWriter(path, testKey(), manifest)
	if err != nil {
		f.Fatal(err)
	}
	if _, err := writer.Write([]byte("fuzz seed")); err != nil {
		f.Fatal(err)
	}
	if err := writer.Finalize(nil); err != nil {
		f.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		f.Fatal(err)
	}
	value, err := os.ReadFile(path)
	if err != nil {
		f.Fatal(err)
	}
	return value
}

type shortWriter struct{ bytes.Buffer }

func (w *shortWriter) Write(value []byte) (int, error) {
	if len(value) > 3 {
		value = value[:3]
	}
	return w.Buffer.Write(value)
}

func testKey() [32]byte {
	var key [32]byte
	for index := range key {
		key[index] = byte(index + 1)
	}
	return key
}

func testManifest(t *testing.T) Manifest {
	t.Helper()
	account, err := identity.ParseAccountID("11111111-1111-4111-8111-111111111111")
	if err != nil {
		t.Fatal(err)
	}
	node, err := identity.ParseDeviceID("22222222-2222-4222-8222-222222222222")
	if err != nil {
		t.Fatal(err)
	}
	epoch, err := identity.NewTrustEpoch(7)
	if err != nil {
		t.Fatal(err)
	}
	return Manifest{
		AccountID:         account,
		NodeID:            node,
		TrustEpoch:        epoch,
		TrustCommitDigest: sha256.Sum256([]byte("trust commit")),
		NodeSchemaVersion: 3,
		PostgreSQLMajor:   18,
		CreatedAt:         time.Date(2026, 8, 20, 1, 2, 3, 0, time.UTC),
		Entries:           nil,
	}
}

func testEntries() []Entry {
	return []Entry{{Name: "postgres.dump", Size: 4, Mode: 0o600, SHA256: sha256.Sum256([]byte("dump"))}}
}

func writeTestContainer(t testing.TB, plain []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "backup.ppb")
	writer, err := NewWriter(path, testKey(), testManifestForTB(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write(plain); err != nil {
		t.Fatal(err)
	}
	if err := writer.Finalize(testEntries()); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func testManifestForTB(t testing.TB) Manifest {
	t.Helper()
	account, _ := identity.ParseAccountID("11111111-1111-4111-8111-111111111111")
	node, _ := identity.ParseDeviceID("22222222-2222-4222-8222-222222222222")
	epoch, _ := identity.NewTrustEpoch(7)
	return Manifest{AccountID: account, NodeID: node, TrustEpoch: epoch, TrustCommitDigest: sha256.Sum256([]byte("trust commit")), NodeSchemaVersion: 3, PostgreSQLMajor: 18, CreatedAt: time.Date(2026, 8, 20, 1, 2, 3, 0, time.UTC)}
}

func recordPayloadOffset(value []byte, record int) int {
	offset := headerSize
	for index := 0; index < record; index++ {
		length := int(readU32(value[offset+5 : offset+9]))
		offset += 9 + length
	}
	return offset + 9
}

func chunkOffsets(value []byte) (int, int) {
	offset := headerSize
	found := make([]int, 0, 2)
	for offset < len(value) {
		if value[offset] == recordChunk {
			found = append(found, offset)
			if len(found) == 2 {
				return found[0], found[1]
			}
		}
		offset += 9 + int(readU32(value[offset+5:offset+9]))
	}
	panic("missing two chunk records")
}

func swapFirstTwoChunks(value []byte) []byte {
	first, second := chunkOffsets(value)
	firstEnd := first + 9 + int(readU32(value[first+5:first+9]))
	secondEnd := second + 9 + int(readU32(value[second+5:second+9]))
	result := append([]byte(nil), value[:first]...)
	result = append(result, value[second:secondEnd]...)
	result = append(result, value[first:firstEnd]...)
	return append(result, value[secondEnd:]...)
}

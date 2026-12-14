package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// This owner deliberately passes actual Task 1 Writer/Open bytes through the
// production FileSource reader. The mutations are at the authenticated
// container boundary, before either restore stage is created.
func TestRestoreRejectsAuthenticContainerCryptographicCorruptionBeforeStages(t *testing.T) {
	for _, mutation := range []struct {
		name   string
		mutate func(*testing.T, string)
	}{
		{"wrong_key", func(t *testing.T, _ string) { t.Helper() }},
		{"header", func(t *testing.T, path string) { mutateRestoreContainerByte(t, path, 0) }},
		{"ciphertext", func(t *testing.T, path string) { mutateRestoreContainerByte(t, path, headerSize+6) }},
		{"final", func(t *testing.T, path string) {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			data[len(data)-1] ^= 1
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"truncated", func(t *testing.T, path string) {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, data[:len(data)-1], 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"trailing", func(t *testing.T, path string) {
			file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := file.Write([]byte{1}); err != nil {
				t.Fatal(err)
			}
			if err := file.Close(); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(mutation.name, func(t *testing.T) {
			path, coordinator, database, attachments := authenticRestoreCandidate(t)
			if mutation.name == "wrong_key" {
				coordinator.Key = fixedRestoreKey{key: [32]byte{8}}
			} else {
				mutation.mutate(t, path)
			}
			if _, err := coordinator.Prepare(context.Background(), FileSource{Path: path}); !errors.Is(err, ErrRestoreRejected) {
				t.Fatalf("Prepare() = %v, want rejected", err)
			}
			if database.created || attachments.created {
				t.Fatal("container rejection created a restore stage")
			}
		})
	}
}

func TestFileDescriptorRestorePreservesCallerDescriptorOwnership(t *testing.T) {
	path := writeTestContainer(t, []byte("payload"))
	source, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	payload, _, _, err := fileRestoreReader{}.Open(context.Background(), FileDescriptorSource{File: source}, testKey())
	if err != nil {
		_ = source.Close()
		t.Fatalf("open descriptor source: %v", err)
	}
	if _, err := io.Copy(io.Discard, payload); err != nil {
		_ = payload.Close()
		_ = source.Close()
		t.Fatalf("consume descriptor source: %v", err)
	}
	if err := payload.Close(); err != nil {
		_ = source.Close()
		t.Fatalf("close restore payload: %v", err)
	}
	if err := source.Close(); err != nil {
		t.Fatalf("caller-owned descriptor was closed by restore reader: %v", err)
	}
}

func TestFileDescriptorRestoreDuplicateIsCloseOnExec(t *testing.T) {
	path := writeTestContainer(t, []byte("payload"))
	source, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	payload, _, _, err := fileRestoreReader{}.Open(context.Background(), FileDescriptorSource{File: source}, testKey())
	if err != nil {
		_ = source.Close()
		t.Fatalf("open descriptor source: %v", err)
	}
	reader, ok := payload.(*Reader)
	if !ok || reader.file == nil {
		_ = payload.Close()
		_ = source.Close()
		t.Fatal("descriptor source did not return a file-backed restore reader")
	}
	flags, err := unix.FcntlInt(reader.file.Fd(), unix.F_GETFD, 0)
	if err != nil {
		_ = payload.Close()
		_ = source.Close()
		t.Fatalf("inspect restore descriptor flags: %v", err)
	}
	if flags&unix.FD_CLOEXEC == 0 {
		_ = payload.Close()
		_ = source.Close()
		t.Fatal("restore descriptor is not close-on-exec")
	}
	if err := payload.Close(); err == nil {
		// The payload was intentionally not consumed; Close must report the
		// incomplete reader while still releasing only the duplicate.
		t.Fatal("incomplete restore payload close unexpectedly succeeded")
	}
	if err := source.Close(); err != nil {
		t.Fatalf("caller-owned descriptor was closed by restore reader: %v", err)
	}
}

func TestFileDescriptorRestoreRejectsMalformedSourceWithoutClosingCaller(t *testing.T) {
	path := filepath.Join(t.TempDir(), "malformed.ppb")
	if err := os.WriteFile(path, []byte("malformed"), 0o600); err != nil {
		t.Fatal(err)
	}
	source, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := (fileRestoreReader{}).Open(context.Background(), FileDescriptorSource{File: source}, testKey()); !errors.Is(err, ErrRestoreRejected) {
		_ = source.Close()
		t.Fatalf("malformed descriptor source error = %v, want rejection", err)
	}
	if err := source.Close(); err != nil {
		t.Fatalf("caller-owned descriptor close after malformed source: %v", err)
	}
}

func TestRestoreRejectsActualContainerSemanticBoundaryMatrixBeforeStages(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*Manifest)
		quota  bool
	}{
		{"account", func(m *Manifest) { m.AccountID[0]++ }, false},
		{"node", func(m *Manifest) { m.NodeID[0]++ }, false},
		{"trust-epoch", func(m *Manifest) { m.TrustEpoch++ }, false},
		{"trust-digest", func(m *Manifest) { m.TrustCommitDigest[0]++ }, false},
		{"postgres-major", func(m *Manifest) { m.PostgreSQLMajor = 16 }, false},
		{"schema", func(m *Manifest) { m.NodeSchemaVersion-- }, false},
		{"zero-identity", func(m *Manifest) { m.AccountID = [16]byte{} }, false},
		{"unknown-namespace", func(m *Manifest) { m.Entries[0].Name = "unknown" }, false},
		{"traversal", func(m *Manifest) { m.Entries[0].Name = "attachments/../x" }, false},
		{"malformed-component", func(m *Manifest) { m.Entries[0].Name = "attachments/a.b" }, false},
		{"wrong-mode", func(m *Manifest) { m.Entries[0].Mode = 0o644 }, false},
		{"zero-digest", func(m *Manifest) { m.Entries[0].SHA256 = [32]byte{} }, false},
		{"zero-database", func(m *Manifest) { m.Entries[0].Size = 0 }, false},
		{"duplicate", func(m *Manifest) { m.Entries = append(m.Entries, m.Entries[0]) }, false},
		{"multiple-database", func(m *Manifest) { m.Entries = append(m.Entries, m.Entries[0]); m.Entries[1].SHA256[0]++ }, false},
		{"quota", func(*Manifest) {}, true},
		{"depth", func(m *Manifest) {
			name := "attachments"
			for range maxRestoreAttachmentDepth + 1 {
				name += "/a"
			}
			m.Entries = append(m.Entries, Entry{Name: name, Size: 1, Mode: 0o600, SHA256: [32]byte{1}})
		}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			path, coordinator, database, attachments := authenticRestoreCandidate(t)
			if test.quota {
				coordinator.MaxPayloadBytes = 1
			}
			coordinator.Reader = mutatingRestoreReader{mutate: test.mutate}
			if _, err := coordinator.Prepare(context.Background(), FileSource{Path: path}); !errors.Is(err, ErrRestoreRejected) {
				t.Fatalf("Prepare() = %v, want rejected", err)
			}
			if database.created || attachments.created {
				t.Fatal("semantic rejection created a restore stage")
			}
		})
	}
}

func TestRestoreRejectsPostgreSQL17And19ContainersBeforeStages(t *testing.T) {
	for _, major := range []uint16{17, 19} {
		t.Run(fmt.Sprintf("major-%d", major), func(t *testing.T) {
			path, coordinator, database, attachments := authenticRestoreCandidateWithMajor(t, major)
			if _, err := coordinator.Prepare(context.Background(), FileSource{Path: path}); !errors.Is(err, ErrRestoreRejected) {
				t.Fatalf("Prepare() = %v, want rejected PostgreSQL %d container", err, major)
			}
			if database.created || attachments.created {
				t.Fatal("wrong-major container created a restore stage")
			}
		})
	}
}

// TestWriteReleaseRestoreNegativeFixture is an acceptance-only fixture
// producer. It copies an already authenticated production backup and
// re-encrypts the payload with exactly one manifest-bound mutation. The
// resulting file is consumed by the release image's operations CLI; this test
// never bypasses the image or changes the happy-path backup.
func TestWriteReleaseRestoreNegativeFixture(t *testing.T) {
	output := os.Getenv("PLAINPOST_RESTORE_NEGATIVE_FIXTURE_OUTPUT")
	source := os.Getenv("PLAINPOST_RESTORE_NEGATIVE_SOURCE")
	keyPath := os.Getenv("PLAINPOST_RESTORE_NEGATIVE_KEY")
	caseName := os.Getenv("PLAINPOST_RESTORE_NEGATIVE_CASE")
	if output == "" && source == "" && keyPath == "" && caseName == "" {
		t.Skip("release restore negative fixture producer is acceptance-only")
	}
	if output == "" || source == "" || keyPath == "" {
		t.Fatal("negative fixture requires output, source, and key paths")
	}
	keyBytes, err := os.ReadFile(keyPath)
	if err != nil || len(keyBytes) != 32 {
		t.Fatalf("read backup key: %v", err)
	}
	var key [32]byte
	copy(key[:], keyBytes)
	for index := range keyBytes {
		keyBytes[index] = 0
	}
	reader, manifest, err := Open(source, key)
	if err != nil {
		t.Fatalf("open authenticated source: %v", err)
	}
	defer reader.Close()
	switch caseName {
	case "wrong-account":
		manifest.AccountID[0]++
	case "wrong-trust-identity":
		manifest.TrustEpoch++
	case "semantic-mismatch":
		manifest.NodeSchemaVersion++
	case "unsupported-postgresql-major":
		manifest.PostgreSQLMajor = 17
	case "wrong-key":
		// The source is copied without a manifest mutation. The release CLI
		// receives a separately mounted wrong key for this case.
	case "":
		t.Fatal("negative fixture case is required")
	default:
		t.Fatalf("unsupported negative fixture case %q", caseName)
	}
	base := manifest
	base.Entries = nil
	writer, err := NewWriter(output, key, base)
	if err != nil {
		t.Fatalf("create negative fixture: %v", err)
	}
	committed := false
	defer func() {
		if !committed {
			writer.Abort()
		}
	}()
	buffer := make([]byte, MaxPlaintextChunk)
	for {
		count, readErr := reader.Read(buffer)
		if count > 0 {
			if _, err := writer.Write(buffer[:count]); err != nil {
				t.Fatalf("copy authenticated payload: %v", err)
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			t.Fatalf("read authenticated payload: %v", readErr)
		}
	}
	if err := writer.Finalize(manifest.Entries); err != nil {
		t.Fatalf("finalize negative fixture: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("publish negative fixture: %v", err)
	}
	committed = true
}

type mutatingRestoreReader struct{ mutate func(*Manifest) }

func (reader mutatingRestoreReader) Open(ctx context.Context, source Source, key [32]byte) (PayloadReader, Manifest, [32]byte, error) {
	payload, manifest, digest, err := fileRestoreReader{}.Open(ctx, source, key)
	if err != nil {
		return nil, Manifest{}, [32]byte{}, err
	}
	// The Task 1 file is genuinely authenticated first; this decorator models a
	// malicious later reader implementation so the coordinator owns all semantic
	// boundaries independently of container-format validation.
	if reader.mutate != nil {
		copy := manifest
		copy.Entries = append([]Entry(nil), manifest.Entries...)
		reader.mutate(&copy)
		manifest = copy
	}
	return payload, manifest, digest, nil
}

func authenticRestoreCandidate(t *testing.T) (string, *RestoreCoordinator, *restoreDatabaseStage, *restoreAttachmentStage) {
	return authenticRestoreCandidateWithMajor(t, SupportedPostgreSQLMajor)
}

func authenticRestoreCandidateWithMajor(t *testing.T, major uint16) (string, *RestoreCoordinator, *restoreDatabaseStage, *restoreAttachmentStage) {
	t.Helper()
	manifest := restoreManifest(t, []Entry{restoreEntry("postgres.dump", "db")})
	manifest.PostgreSQLMajor = major
	path := filepath.Join(t.TempDir(), "restore.ppb")
	key := [32]byte{9}
	writer, err := NewWriter(path, key, Manifest{AccountID: manifest.AccountID, NodeID: manifest.NodeID, TrustEpoch: manifest.TrustEpoch, TrustCommitDigest: manifest.TrustCommitDigest, NodeSchemaVersion: manifest.NodeSchemaVersion, PostgreSQLMajor: manifest.PostgreSQLMajor, CreatedAt: manifest.CreatedAt})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte("db")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Finalize(manifest.Entries); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	database, attachments := &restoreDatabaseStage{id: "new-db"}, &restoreAttachmentStage{id: "new-files"}
	coordinator := newRestoreCoordinatorForTest(t, &restoreSource{}, database, attachments)
	coordinator.Reader = fileRestoreReader{}
	coordinator.Key = fixedRestoreKey{key: key}
	return path, coordinator, database, attachments
}

type fixedRestoreKey struct{ key [32]byte }

func (key fixedRestoreKey) Key(context.Context) ([32]byte, error) { return key.key, nil }

func mutateRestoreContainerByte(t *testing.T, path string, index int) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if index >= len(data) {
		t.Fatalf("container has no byte %d", index)
	}
	data[index] ^= 1
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

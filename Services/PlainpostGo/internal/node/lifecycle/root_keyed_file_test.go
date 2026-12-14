package lifecycle

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// SEC-6 removed accepting a checkpoint or erase journal tagged under the
// mounted root key itself. Such a file is now refused at its first read and
// left as it was: nothing migrates it to the purpose key any more.

func TestFileCheckpointRefusesRootKeyedFile(t *testing.T) {
	root := [32]byte{5}
	capability := Capability{TargetHandle: [32]byte{1}, Credential: [32]byte{2}, Generation: 3}
	checkpoint := authenticateCheckpoint(capability, Checkpoint{Version: 1, TargetHandle: capability.TargetHandle, Generation: capability.Generation, Phase: PhasePrepared})
	path, data := writeRootKeyedJSON(t, fileCheckpointRecord{Checkpoint: checkpoint, Tag: checkpointTag(checkpoint, root)})
	journal, err := NewFileCheckpointJournal(path, root)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	if got, err := journal.Load(); !errors.Is(err, ErrConflict) || got != nil {
		t.Fatalf("Load() = %#v, %v; want ErrConflict", got, err)
	}
	assertRootKeyedFileUntouched(t, path, data)
}

func TestFileEraseJournalRefusesRootKeyedFile(t *testing.T) {
	root := [32]byte{9}
	record := EraseRecord{Version: 1, TargetHandle: [32]byte{1}, Generation: 2, Phase: ErasePhasePrepared, AuthenticationTag: [32]byte{3}}
	tag := eraseJournalTag(record, root)
	path, data := writeRootKeyedJSON(t, fileEraseJournalRecord{Record: record, Tag: hex.EncodeToString(tag[:])})
	journal, err := NewFileEraseJournal(path, root)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	if got, err := journal.Load(context.Background()); !errors.Is(err, ErrConflict) || got != nil {
		t.Fatalf("Load() = %#v, %v; want ErrConflict", got, err)
	}
	assertRootKeyedFileUntouched(t, path, data)
}

func writeRootKeyedJSON(t *testing.T, value any) (string, []byte) {
	t.Helper()
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(parent, "state")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path, data
}

func assertRootKeyedFileUntouched(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("the root-keyed file was rewritten")
	}
}

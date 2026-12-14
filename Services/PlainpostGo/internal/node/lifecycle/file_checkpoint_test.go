package lifecycle

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestFileCheckpointSurvivesMailDatabaseDropAndRejectsRollback(t *testing.T) {
	parent := t.TempDir()
	_ = os.Chmod(parent, 0o700)
	var key [32]byte
	key[0] = 5
	j, err := NewFileCheckpointJournal(filepath.Join(parent, "state"), key)
	if err != nil {
		t.Fatal(err)
	}
	capability := Capability{TargetHandle: [32]byte{1}, Credential: [32]byte{2}, Generation: 3}
	prepared := authenticateCheckpoint(capability, Checkpoint{Version: 1, TargetHandle: capability.TargetHandle, Generation: capability.Generation, Phase: PhasePrepared})
	if err := j.Save(prepared); err != nil {
		t.Fatal(err)
	}
	stopped := authenticateCheckpoint(capability, Checkpoint{Version: 1, TargetHandle: capability.TargetHandle, Generation: capability.Generation, Phase: PhaseStopped})
	if err := j.Save(stopped); err != nil {
		t.Fatal(err)
	}
	if err := j.Save(prepared); !errors.Is(err, ErrConflict) {
		t.Fatalf("rollback=%v", err)
	}
	if err := os.Remove(filepath.Join(parent, "mail.db")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	restarted, err := NewFileCheckpointJournal(filepath.Join(parent, "state"), key)
	if err != nil {
		t.Fatal(err)
	}
	got, err := restarted.Load()
	if err != nil || got == nil || got.Phase != PhaseStopped {
		t.Fatalf("restart=%#v/%v", got, err)
	}
}

func TestFileCheckpointRejectsTamperedRecord(t *testing.T) {
	parent := t.TempDir()
	_ = os.Chmod(parent, 0o700)
	var key [32]byte
	key[0] = 7
	j, err := NewFileCheckpointJournal(filepath.Join(parent, "state"), key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, "state"), []byte(`{"checkpoint":{},"tag":"00"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := j.Load(); !errors.Is(err, ErrConflict) {
		t.Fatalf("tampered=%v", err)
	}
}

func TestFileCheckpointRequiresPreparedFirstWrite(t *testing.T) {
	parent := t.TempDir()
	_ = os.Chmod(parent, 0o700)
	var key [32]byte
	key[0] = 3
	j, err := NewFileCheckpointJournal(filepath.Join(parent, "state"), key)
	if err != nil {
		t.Fatal(err)
	}
	capability := Capability{TargetHandle: [32]byte{1}, Generation: 1, Credential: [32]byte{2}}
	terminal := authenticateCheckpoint(capability, Checkpoint{Version: 1, TargetHandle: capability.TargetHandle, Generation: capability.Generation, Phase: PhaseAcknowledged, ResultDigest: [32]byte{4}})
	if err := j.Save(terminal); !errors.Is(err, ErrConflict) {
		t.Fatalf("terminal first write = %v, want conflict", err)
	}
	prepared := authenticateCheckpoint(capability, Checkpoint{Version: 1, TargetHandle: capability.TargetHandle, Generation: capability.Generation, Phase: PhasePrepared})
	if err := j.Save(prepared); err != nil {
		t.Fatalf("prepared first write = %v", err)
	}
}

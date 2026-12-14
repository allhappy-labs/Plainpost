package lifecycle

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestFileEraseJournalSurvivesRestartWithoutMailDatabase(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	var key [32]byte
	key[0] = 7
	j, err := NewFileEraseJournal(filepath.Join(parent, "state"), key)
	if err != nil {
		t.Fatal(err)
	}
	record := EraseRecord{Version: 1, TargetHandle: [32]byte{1}, Generation: 2, Phase: ErasePhasePrepared, AuthenticationTag: [32]byte{3}}
	if err := j.Save(context.Background(), record); err != nil {
		t.Fatal(err)
	}
	restarted, err := NewFileEraseJournal(filepath.Join(parent, "state"), key)
	if err != nil {
		t.Fatal(err)
	}
	got, err := restarted.Load(context.Background())
	if err != nil || got == nil || *got != record {
		t.Fatalf("restart record = %#v, %v", got, err)
	}
	if _, err := NewFileEraseJournal(filepath.Join(parent, "state"), [32]byte{}); err == nil {
		t.Fatal("zero journal key accepted")
	}
}

func TestFileEraseJournalRejectsTamperingAndMissingIsClean(t *testing.T) {
	parent := t.TempDir()
	var key [32]byte
	key[0] = 9
	if _, err := NewFileEraseJournal(filepath.Join(parent, "state"), key); err == nil {
		t.Fatal("non-private parent accepted")
	}
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	j, err := NewFileEraseJournal(filepath.Join(parent, "state"), key)
	if err != nil {
		t.Fatal(err)
	}
	if record, err := j.Load(context.Background()); err != nil || record != nil {
		t.Fatalf("missing journal = %#v, %v", record, err)
	}
	if err := os.WriteFile(filepath.Join(parent, "state"), []byte(`{"record":{},"tag":"00"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := j.Load(context.Background()); !errors.Is(err, ErrConflict) {
		t.Fatalf("tampered journal = %v, want conflict", err)
	}
}

func TestFileEraseJournalRequiresPreparedFirstWrite(t *testing.T) {
	parent := t.TempDir()
	_ = os.Chmod(parent, 0o700)
	var key [32]byte
	key[0] = 3
	j, err := NewFileEraseJournal(filepath.Join(parent, "state"), key)
	if err != nil {
		t.Fatal(err)
	}
	record := EraseRecord{Version: 1, TargetHandle: [32]byte{1}, Generation: 1, Phase: ErasePhaseAcknowledged, ResultDigest: [32]byte{4}, OuterResultDigest: [32]byte{5}, AuthenticationTag: [32]byte{6}}
	if err := j.Save(context.Background(), record); !errors.Is(err, ErrConflict) {
		t.Fatalf("terminal first write = %v, want conflict", err)
	}
	record = EraseRecord{Version: 1, TargetHandle: [32]byte{1}, Generation: 1, Phase: ErasePhasePrepared, AuthenticationTag: [32]byte{6}}
	if err := j.Save(context.Background(), record); err != nil {
		t.Fatalf("prepared first write = %v", err)
	}
}

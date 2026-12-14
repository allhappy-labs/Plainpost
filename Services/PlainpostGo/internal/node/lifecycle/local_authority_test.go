package lifecycle

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func newTestLocalAuthority(t *testing.T, dir string) *LocalCleanupAuthority {
	t.Helper()
	authority, err := NewLocalCleanupAuthority(LocalCleanupAuthorityPath(dir), [32]byte{9})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = authority.Close() })
	return authority
}

func TestLocalCleanupAuthorityDrivesTheRestoreGateWithoutCentral(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	authority := newTestLocalAuthority(t, dir)
	capability := fixtureCapability()
	journal := &memoryJournal{}
	managed := &finalizingManagedStub{journal: journal}
	gate, err := NewRestoreGate(journal, managed, authority)
	if err != nil {
		t.Fatal(err)
	}
	// No erase requested: the Node is ready and nothing is touched.
	if err := gate.CheckBeforeReady(ctx, capability); err != nil || managed.stopCalls != 0 || hasLocalCleanupAuthority(dir) {
		t.Fatalf("ready = %v stops=%d", err, managed.stopCalls)
	}
	// The account asks to erase; the gate stops, purges and acknowledges
	// against the local record.
	if err := authority.RequestErase(ctx, capability); err != nil || !hasLocalCleanupAuthority(dir) {
		t.Fatalf("RequestErase = %v", err)
	}
	if err := gate.CheckBeforeReady(ctx, capability); !errors.Is(err, ErrErased) {
		t.Fatalf("gate after a local erase request = %v, want erased", err)
	}
	if managed.stopCalls == 0 || managed.purgeCalls != 1 || managed.finalizeCalls != 1 || journal.checkpoint.Phase != PhaseAcknowledged {
		t.Fatalf("erase = stops %d purges %d finalize %d phase %s", managed.stopCalls, managed.purgeCalls, managed.finalizeCalls, journal.checkpoint.Phase)
	}
	directive, found, err := authority.Check(ctx, capability)
	if err != nil || !found || directive.Status != StatusErased {
		t.Fatalf("directive = %+v %t %v", directive, found, err)
	}
	// A restarted Node with the same record stays erased.
	reopened := newTestLocalAuthority(t, filepath.Join(dir))
	if directive, found, err := reopened.Check(ctx, capability); err != nil || !found || directive.Status != StatusErased {
		t.Fatalf("reopened directive = %+v %t %v", directive, found, err)
	}
	// A record for another capability, or a tampered one, is a conflict.
	other := capability
	other.Credential[0] ^= 1
	if _, _, err := authority.Check(ctx, other); !errors.Is(err, ErrConflict) {
		t.Fatalf("other credential = %v", err)
	}
	path := LocalCleanupAuthorityPath(dir)
	data, _ := os.ReadFile(path)
	data[len(data)-3] ^= 1
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := reopened.Check(ctx, capability); err == nil {
		t.Fatal("a tampered local record was accepted")
	}
}

// hasLocalCleanupAuthority reports whether dataDir holds a local deletion
// directive.
func hasLocalCleanupAuthority(dataDir string) bool {
	_, err := os.Lstat(LocalCleanupAuthorityPath(dataDir))
	return err == nil
}

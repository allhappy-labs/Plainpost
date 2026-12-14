//go:build darwin || linux

package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func restoreFilesystemAuthority() SchemaAuthority {
	return SchemaAuthority{Version: 1, Entries: []Migration{{Version: 1, Name: "001_node", Checksum: [32]byte{1}}}}
}

type purgeResourceRegistry struct {
	resources []ActiveReferences
	listed    bool
	cleared   int
	closed    int
}

type retireResourceRegistry struct {
	removed   []ActiveReferences
	removeErr error
}

func (registry *retireResourceRegistry) Register(context.Context, ActiveReferences) error { return nil }
func (registry *retireResourceRegistry) Remove(_ context.Context, refs ActiveReferences) error {
	registry.removed = append(registry.removed, refs)
	return registry.removeErr
}
func (registry *retireResourceRegistry) List(context.Context) ([]ActiveReferences, error) {
	return nil, nil
}
func (registry *retireResourceRegistry) Close() error { return nil }

type purgePlanStore struct {
	data      []byte
	failSaves int
	saveCalls int
}

func (store *purgePlanStore) Load(context.Context) ([]byte, error) {
	if store.data == nil {
		return nil, os.ErrNotExist
	}
	return append([]byte(nil), store.data...), nil
}
func (store *purgePlanStore) Save(_ context.Context, data []byte) error {
	store.saveCalls++
	if store.failSaves > 0 && store.saveCalls > 1 {
		store.failSaves--
		return fmt.Errorf("checkpoint failed")
	}
	store.data = append([]byte(nil), data...)
	return nil
}
func (store *purgePlanStore) Clear(context.Context) error {
	store.data = nil
	return nil
}

func (registry *purgeResourceRegistry) Register(context.Context, ActiveReferences) error { return nil }
func (registry *purgeResourceRegistry) Remove(context.Context, ActiveReferences) error   { return nil }
func (registry *purgeResourceRegistry) List(context.Context) ([]ActiveReferences, error) {
	registry.listed = true
	return append([]ActiveReferences(nil), registry.resources...), nil
}
func (registry *purgeResourceRegistry) PurgeAll(context.Context) error {
	registry.cleared++
	registry.resources = nil
	return nil
}
func (registry *purgeResourceRegistry) Close() error {
	registry.closed++
	return nil
}

func TestFilesystemRestoreStagesCloseClosesOwnedRegistryExactlyOnce(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	registry := &purgeResourceRegistry{}
	stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{Parent: parent, MaxBytes: 1 << 20, Registry: registry})
	if err != nil {
		t.Fatal(err)
	}
	if err := stages.Close(); err != nil {
		t.Fatal(err)
	}
	if err := stages.Close(); err != nil {
		t.Fatal(err)
	}
	if registry.closed != 1 {
		t.Fatalf("registry close calls = %d, want exactly one", registry.closed)
	}
}

func TestFilesystemRestoreStagesRetireLeavesFreshInstallationActivePairAlone(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	registry := &retireResourceRegistry{}
	stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{
		Parent: parent, MaxBytes: 1 << 20, Registry: registry,
		CleanupDatabase: func(context.Context, string) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stages.Close()
	if err := stages.Retire(context.Background(), ActiveReferences{Database: "active", Attachments: "active"}); err != nil {
		t.Fatalf("Retire() = %v, want active installation pair preserved", err)
	}
	if len(registry.removed) != 0 {
		t.Fatalf("Retire() removed active installation pair: %#v", registry.removed)
	}
}

func TestFilesystemRestoreStagesRetireHandlesGeneratedAndFixedReferences(t *testing.T) {
	token := strings.Repeat("a", 32)
	generated := ActiveReferences{Database: "restore_" + token, Attachments: "restore-" + token}
	cases := []struct {
		name       string
		old        ActiveReferences
		removeErr  error
		wantErr    bool
		wantRemove bool
	}{
		{name: "generated-removes-registry-entry", old: generated, wantRemove: true},
		{name: "generated-propagates-registry-error", old: generated, removeErr: errors.New("registry removal failed"), wantErr: true, wantRemove: true},
		{name: "inconsistent-fixed-generated-fails-closed", old: ActiveReferences{Database: generated.Database, Attachments: generated.Attachments, Fixed: true}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parent := t.TempDir()
			if err := os.Chmod(parent, 0o700); err != nil {
				t.Fatal(err)
			}
			registry := &retireResourceRegistry{removeErr: tc.removeErr}
			stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{
				Parent: parent, MaxBytes: 1 << 20, Registry: registry,
				CleanupDatabase: func(context.Context, string) error { return nil },
			})
			if err != nil {
				t.Fatal(err)
			}
			defer stages.Close()
			err = stages.Retire(context.Background(), tc.old)
			if (err != nil) != tc.wantErr {
				t.Fatalf("Retire() error = %v, wantErr %t", err, tc.wantErr)
			}
			if (len(registry.removed) != 0) != tc.wantRemove {
				t.Fatalf("registry removals = %#v, wantRemove %t", registry.removed, tc.wantRemove)
			}
		})
	}
}

func TestPurgeManagedRestoreResourcesValidatesRegistryBeforeMutation(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	registry := &purgeResourceRegistry{resources: []ActiveReferences{{Database: "restore_" + strings.Repeat("a", 32), Attachments: "restore-" + strings.Repeat("b", 32)}}}
	var databaseDeletes int
	stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{
		Parent: parent, MaxBytes: 1 << 20, Registry: registry,
		CleanupDatabase:    func(context.Context, string) error { databaseDeletes++; return nil },
		ListDatabaseStages: func(context.Context) ([]string, error) { return nil, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stages.Close()
	if err := stages.PurgeManagedRestoreResources(context.Background()); err == nil {
		t.Fatal("invalid generated pair was accepted")
	}
	if !registry.listed || databaseDeletes != 0 || registry.cleared != 0 {
		t.Fatalf("invalid registry mutated resources: listed=%t db=%d cleared=%d", registry.listed, databaseDeletes, registry.cleared)
	}
}

func TestPurgeManagedRestoreResourcesDeletesExactGeneratedPairs(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	token := strings.Repeat("a", 32)
	databaseName, attachmentName := "restore_"+token, "restore-"+token
	if err := os.Mkdir(filepath.Join(parent, attachmentName), 0o700); err != nil {
		t.Fatal(err)
	}
	fixedRoot := filepath.Join(t.TempDir(), "fixed")
	if err := os.Mkdir(fixedRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	fixedRoot, err := filepath.EvalSymlinks(fixedRoot)
	if err != nil {
		t.Fatal(err)
	}
	registry := &purgeResourceRegistry{resources: []ActiveReferences{
		{Database: "plainpost_sync_node", Attachments: fixedRoot, Fixed: true},
		{Database: databaseName, Attachments: attachmentName},
	}}
	journal := &purgePlanStore{}
	var databases []string
	databasePresent := true
	stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{
		Parent: parent, MaxBytes: 1 << 20, Registry: registry, PurgePlanJournal: journal,
		CleanupDatabase: func(_ context.Context, name string) error {
			databases = append(databases, name)
			databasePresent = false
			return nil
		},
		ListDatabaseStages: func(context.Context) ([]string, error) {
			if databasePresent {
				return []string{"plainpost_sync_node", databaseName}, nil
			}
			return []string{"plainpost_sync_node"}, nil
		},
		VerifyFixedResources:          func(context.Context, []ActiveReferences) error { return nil },
		VerifyFixedPurgePostcondition: func(context.Context, []ActiveReferences) error { return nil },
		PurgeFixedResources:           func(context.Context, []ActiveReferences) error { return nil },
		PurgeFixedDatabase:            func(context.Context, string) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stages.Close()
	if err := stages.PurgeManagedRestoreResources(context.Background()); err != nil {
		t.Fatal(err)
	}
	if registry.cleared != 0 {
		t.Fatalf("registry cleared during purge: %d", registry.cleared)
	}
	if _, err := journal.Load(context.Background()); err != nil {
		t.Fatalf("purge journal cleared before outer checkpoint: %v", err)
	}
	if len(databases) != 1 || databases[0] != databaseName {
		t.Fatalf("database deletes = %#v", databases)
	}
	if _, err := os.Stat(filepath.Join(parent, attachmentName)); !os.IsNotExist(err) {
		t.Fatalf("generated attachment still exists, stat error=%v", err)
	}
}

func TestFinalizeManagedRestoreResourcesClearsAuthorityAfterOuterCheckpoint(t *testing.T) {
	parent := t.TempDir()
	_ = os.Chmod(parent, 0o700)
	fixedRoot := filepath.Join(t.TempDir(), "fixed")
	_ = os.Mkdir(fixedRoot, 0o700)
	fixedRoot, _ = filepath.EvalSymlinks(fixedRoot)
	registry := &purgeResourceRegistry{resources: []ActiveReferences{{Database: "plainpost_sync_node", Attachments: fixedRoot, Fixed: true}}}
	journal := &purgePlanStore{}
	stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{
		Parent: parent, MaxBytes: 1 << 20, Registry: registry, PurgePlanJournal: journal,
		CleanupDatabase:               func(context.Context, string) error { return nil },
		ListDatabaseStages:            func(context.Context) ([]string, error) { return []string{"plainpost_sync_node"}, nil },
		VerifyFixedResources:          func(context.Context, []ActiveReferences) error { return nil },
		VerifyFixedPurgePostcondition: func(context.Context, []ActiveReferences) error { return nil },
		PurgeFixedResources:           func(context.Context, []ActiveReferences) error { return nil },
		PurgeFixedDatabase:            func(context.Context, string) error { return nil },
		VerifyFixedDatabase:           func(context.Context, string) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stages.Close()
	if err := stages.PurgeManagedRestoreResources(context.Background()); err != nil {
		t.Fatal(err)
	}
	if registry.cleared != 0 {
		t.Fatal("registry was cleared before outer checkpoint")
	}
	if err := stages.FinalizeManagedRestoreResources(context.Background()); err != nil {
		t.Fatal(err)
	}
	if registry.cleared != 1 {
		t.Fatalf("registry clears = %d, want 1", registry.cleared)
	}
	if _, err := journal.Load(context.Background()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal after finalization = %v", err)
	}
}

func TestPurgeManagedRestoreResourcesRejectsMissingPendingTarget(t *testing.T) {
	parent := t.TempDir()
	_ = os.Chmod(parent, 0o700)
	token := strings.Repeat("a", 32)
	databaseName, attachmentName := "restore_"+token, "restore-"+token
	fixedRoot := filepath.Join(t.TempDir(), "fixed")
	_ = os.Mkdir(fixedRoot, 0o700)
	fixedRoot, _ = filepath.EvalSymlinks(fixedRoot)
	// The plan journal is durable, but the later pending attachment is absent.
	registry := &purgeResourceRegistry{resources: []ActiveReferences{{Database: "plainpost_sync_node", Attachments: fixedRoot, Fixed: true}, {Database: databaseName, Attachments: attachmentName}}}
	journal := &purgePlanStore{}
	plan := newManagedRestorePurgeJournalRecord(managedRestorePurgePlan{fixed: registry.resources[0], generated: []ActiveReferences{registry.resources[1]}})
	if err := saveManagedRestorePurgeJournal(context.Background(), journal, &plan); err != nil {
		t.Fatal(err)
	}
	stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{
		Parent: parent, MaxBytes: 1 << 20, Registry: registry, PurgePlanJournal: journal,
		CleanupDatabase:               func(context.Context, string) error { return nil },
		ListDatabaseStages:            func(context.Context) ([]string, error) { return []string{"plainpost_sync_node", databaseName}, nil },
		VerifyFixedResources:          func(context.Context, []ActiveReferences) error { return nil },
		VerifyFixedPurgePostcondition: func(context.Context, []ActiveReferences) error { return nil },
		PurgeFixedResources:           func(context.Context, []ActiveReferences) error { return nil },
		PurgeFixedDatabase:            func(context.Context, string) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stages.Close()
	if err := stages.PurgeManagedRestoreResources(context.Background()); err == nil {
		t.Fatal("purge accepted a missing pending attachment")
	}
}

func TestPurgeManagedRestoreResourcesResumesAfterCheckpointFailure(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	token := strings.Repeat("a", 32)
	databaseName, attachmentName := "restore_"+token, "restore-"+token
	if err := os.Mkdir(filepath.Join(parent, attachmentName), 0o700); err != nil {
		t.Fatal(err)
	}
	fixedRoot := filepath.Join(t.TempDir(), "fixed")
	if err := os.Mkdir(fixedRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	fixedRoot, err := filepath.EvalSymlinks(fixedRoot)
	if err != nil {
		t.Fatal(err)
	}
	registry := &purgeResourceRegistry{resources: []ActiveReferences{
		{Database: "plainpost_sync_node", Attachments: fixedRoot, Fixed: true},
		{Database: databaseName, Attachments: attachmentName},
	}}
	journal := &purgePlanStore{}
	databasePresent := true
	var databaseCalls int
	makeStages := func() *FilesystemRestoreStages {
		stages, stageErr := OpenFilesystemRestoreStages(FilesystemRestoreStages{
			Parent: parent, MaxBytes: 1 << 20, Registry: registry, PurgePlanJournal: journal,
			CleanupDatabase: func(_ context.Context, name string) error {
				databaseCalls++
				if name == databaseName {
					databasePresent = false
				}
				return nil
			},
			ListDatabaseStages: func(context.Context) ([]string, error) {
				if databasePresent {
					return []string{"plainpost_sync_node", databaseName}, nil
				}
				return []string{"plainpost_sync_node"}, nil
			},
			VerifyFixedResources:          func(context.Context, []ActiveReferences) error { return nil },
			VerifyFixedPurgePostcondition: func(context.Context, []ActiveReferences) error { return nil },
			PurgeFixedResources:           func(context.Context, []ActiveReferences) error { return nil },
			PurgeFixedDatabase:            func(context.Context, string) error { return nil },
		})
		if stageErr != nil {
			t.Fatal(stageErr)
		}
		return stages
	}
	journal.failSaves = 1 // the first completion checkpoint is lost after the plan itself is durable.
	first := makeStages()
	if err := first.PurgeManagedRestoreResources(context.Background()); err == nil {
		t.Fatal("purge unexpectedly succeeded despite checkpoint failure")
	}
	_ = first.Close()
	second := makeStages()
	defer second.Close()
	if err := second.PurgeManagedRestoreResources(context.Background()); err != nil {
		t.Fatalf("restart purge = %v", err)
	}
	if databaseCalls != 1 {
		t.Fatalf("database calls = %d, want postcondition-based recovery without replay", databaseCalls)
	}
}

func TestPurgeManagedRestoreResourcesDoesNotCompleteFixedResourcesOnIdentityAlone(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	fixedRoot := filepath.Join(t.TempDir(), "fixed")
	if err := os.Mkdir(fixedRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	fixedRoot, err := filepath.EvalSymlinks(fixedRoot)
	if err != nil {
		t.Fatal(err)
	}
	registry := &purgeResourceRegistry{resources: []ActiveReferences{{Database: "plainpost_sync_node", Attachments: fixedRoot, Fixed: true}}}
	journal := &purgePlanStore{}
	var verifyPostconditions int
	stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{
		Parent: parent, MaxBytes: 1 << 20, Registry: registry, PurgePlanJournal: journal,
		CleanupDatabase:      func(context.Context, string) error { return nil },
		ListDatabaseStages:   func(context.Context) ([]string, error) { return []string{"plainpost_sync_node"}, nil },
		VerifyFixedResources: func(context.Context, []ActiveReferences) error { return nil },
		VerifyFixedPurgePostcondition: func(context.Context, []ActiveReferences) error {
			verifyPostconditions++
			return errors.New("fixed resources still contain managed content")
		},
		PurgeFixedResources: func(context.Context, []ActiveReferences) error { return nil },
		PurgeFixedDatabase:  func(context.Context, string) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stages.Close()
	if err := stages.PurgeManagedRestoreResources(context.Background()); err == nil {
		t.Fatal("purge accepted identity-only fixed-resource verification")
	}
	if verifyPostconditions == 0 {
		t.Fatal("fixed-resource purge postcondition was not checked")
	}
}

func TestPurgeManagedRestoreResourcesRestartsAfterEveryAction(t *testing.T) {
	actions := []string{purgeActionDatabase, purgeActionAttachments, purgeActionFixedResources, purgeActionFixedDatabase, purgeActionVerify, purgeActionRegistryClear}
	for _, crashAfter := range actions {
		t.Run(crashAfter, func(t *testing.T) {
			parent := t.TempDir()
			if err := os.Chmod(parent, 0o700); err != nil {
				t.Fatal(err)
			}
			token := strings.Repeat("a", 32)
			databaseName, attachmentName := "restore_"+token, "restore-"+token
			if err := os.Mkdir(filepath.Join(parent, attachmentName), 0o700); err != nil {
				t.Fatal(err)
			}
			fixedRoot := filepath.Join(t.TempDir(), "fixed")
			if err := os.Mkdir(fixedRoot, 0o700); err != nil {
				t.Fatal(err)
			}
			fixedRoot, err := filepath.EvalSymlinks(fixedRoot)
			if err != nil {
				t.Fatal(err)
			}
			registry := &purgeResourceRegistry{resources: []ActiveReferences{{Database: "plainpost_sync_node", Attachments: fixedRoot, Fixed: true}, {Database: databaseName, Attachments: attachmentName}}}
			journal := &purgePlanStore{}
			databasePresent := true
			crashed := false
			makeStages := func() *FilesystemRestoreStages {
				stages, stageErr := OpenFilesystemRestoreStages(FilesystemRestoreStages{
					Parent: parent, MaxBytes: 1 << 20, Registry: registry, PurgePlanJournal: journal,
					CleanupDatabase: func(_ context.Context, name string) error {
						if name == databaseName {
							databasePresent = false
						}
						return nil
					},
					ListDatabaseStages: func(context.Context) ([]string, error) {
						if databasePresent {
							return []string{"plainpost_sync_node", databaseName}, nil
						}
						return []string{"plainpost_sync_node"}, nil
					},
					VerifyFixedResources:          func(context.Context, []ActiveReferences) error { return nil },
					VerifyFixedPurgePostcondition: func(context.Context, []ActiveReferences) error { return nil },
					PurgeFixedResources:           func(context.Context, []ActiveReferences) error { return nil },
					PurgeFixedDatabase:            func(context.Context, string) error { return nil },
					PurgeActionHook: func(kind string, before bool) error {
						if !before && kind == crashAfter && !crashed {
							crashed = true
							return errors.New("simulated crash")
						}
						return nil
					},
				})
				if stageErr != nil {
					t.Fatal(stageErr)
				}
				return stages
			}
			first := makeStages()
			if err := first.PurgeManagedRestoreResources(context.Background()); err == nil {
				t.Fatal("purge unexpectedly survived injected crash")
			}
			_ = first.Close()
			second := makeStages()
			defer second.Close()
			if err := second.PurgeManagedRestoreResources(context.Background()); err != nil {
				t.Fatalf("restart purge = %v", err)
			}
		})
	}
}

func TestPurgeManagedRestoreResourcesRejectsRegistryMismatchOnResume(t *testing.T) {
	parent := t.TempDir()
	_ = os.Chmod(parent, 0o700)
	token := strings.Repeat("a", 32)
	databaseName, attachmentName := "restore_"+token, "restore-"+token
	_ = os.Mkdir(filepath.Join(parent, attachmentName), 0o700)
	fixedRoot := filepath.Join(t.TempDir(), "fixed")
	_ = os.Mkdir(fixedRoot, 0o700)
	fixedRoot, _ = filepath.EvalSymlinks(fixedRoot)
	registry := &purgeResourceRegistry{resources: []ActiveReferences{{Database: "plainpost_sync_node", Attachments: fixedRoot, Fixed: true}, {Database: databaseName, Attachments: attachmentName}}}
	journal := &purgePlanStore{}
	makeStages := func() *FilesystemRestoreStages {
		stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{
			Parent: parent, MaxBytes: 1 << 20, Registry: registry, PurgePlanJournal: journal,
			CleanupDatabase:               func(context.Context, string) error { return nil },
			ListDatabaseStages:            func(context.Context) ([]string, error) { return []string{"plainpost_sync_node", databaseName}, nil },
			VerifyFixedResources:          func(context.Context, []ActiveReferences) error { return nil },
			VerifyFixedPurgePostcondition: func(context.Context, []ActiveReferences) error { return nil },
			PurgeFixedResources:           func(context.Context, []ActiveReferences) error { return nil },
			PurgeFixedDatabase:            func(context.Context, string) error { return nil },
			PurgeActionHook: func(kind string, before bool) error {
				if !before && kind == purgeActionDatabase {
					return errors.New("simulated crash")
				}
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return stages
	}
	first := makeStages()
	if err := first.PurgeManagedRestoreResources(context.Background()); err == nil {
		t.Fatal("purge unexpectedly survived injected crash")
	}
	_ = first.Close()
	registry.resources = append(registry.resources, ActiveReferences{Database: "restore_" + strings.Repeat("b", 32), Attachments: "restore-" + strings.Repeat("b", 32)})
	second := makeStages()
	defer second.Close()
	if err := second.PurgeManagedRestoreResources(context.Background()); err == nil {
		t.Fatal("purge accepted a changed registry")
	}
}

func TestPurgeManagedRestoreResourcesLeavesOrphanPrefixUntouched(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	orphan := "restore-" + strings.Repeat("c", 32)
	if err := os.Mkdir(filepath.Join(parent, orphan), 0o700); err != nil {
		t.Fatal(err)
	}
	registry := &purgeResourceRegistry{}
	var databaseDeletes int
	stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{
		Parent: parent, MaxBytes: 1 << 20, Registry: registry,
		CleanupDatabase:    func(context.Context, string) error { databaseDeletes++; return nil },
		ListDatabaseStages: func(context.Context) ([]string, error) { return nil, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stages.Close()
	if err := stages.PurgeManagedRestoreResources(context.Background()); err == nil {
		t.Fatal("orphan prefix resource was accepted")
	}
	if databaseDeletes != 0 || registry.cleared != 0 {
		t.Fatalf("orphan validation mutated resources: db=%d cleared=%d", databaseDeletes, registry.cleared)
	}
	if _, err := os.Stat(filepath.Join(parent, orphan)); err != nil {
		t.Fatalf("orphan prefix resource was touched: %v", err)
	}
}

func TestPurgeManagedRestoreResourcesRejectsUnregisteredActiveEntry(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	token := strings.Repeat("a", 32)
	databaseName, attachmentName := "restore_"+token, "restore-"+token
	if err := os.Mkdir(filepath.Join(parent, attachmentName), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(parent, "active"), 0o700); err != nil {
		t.Fatal(err)
	}
	fixedRoot := filepath.Join(t.TempDir(), "fixed")
	if err := os.Mkdir(fixedRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	registry := &purgeResourceRegistry{resources: []ActiveReferences{
		{Database: "plainpost_sync_node", Attachments: fixedRoot, Fixed: true},
		{Database: databaseName, Attachments: attachmentName},
	}}
	var databaseDeletes int
	stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{
		Parent: parent, MaxBytes: 1 << 20, Registry: registry,
		CleanupDatabase:     func(_ context.Context, _ string) error { databaseDeletes++; return nil },
		ListDatabaseStages:  func(context.Context) ([]string, error) { return []string{"plainpost_sync_node", databaseName}, nil },
		PurgeFixedResources: func(context.Context, []ActiveReferences) error { return nil },
		PurgeFixedDatabase:  func(context.Context, string) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stages.Close()
	if err := stages.PurgeManagedRestoreResources(context.Background()); err == nil {
		t.Fatal("purge accepted unregistered active stage-parent entry")
	}
	if databaseDeletes != 0 || registry.cleared != 0 {
		t.Fatalf("unregistered entry caused mutation: db=%d cleared=%d", databaseDeletes, registry.cleared)
	}
}

func TestPurgeManagedRestoreResourcesRejectsGeneratedOnlyRegistry(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	token := strings.Repeat("a", 32)
	databaseName, attachmentName := "restore_"+token, "restore-"+token
	if err := os.Mkdir(filepath.Join(parent, attachmentName), 0o700); err != nil {
		t.Fatal(err)
	}
	registry := &purgeResourceRegistry{resources: []ActiveReferences{{Database: databaseName, Attachments: attachmentName}}}
	var databaseDeletes int
	stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{
		Parent: parent, MaxBytes: 1 << 20, Registry: registry,
		CleanupDatabase:    func(_ context.Context, _ string) error { databaseDeletes++; return nil },
		ListDatabaseStages: func(context.Context) ([]string, error) { return []string{databaseName}, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stages.Close()
	if err := stages.PurgeManagedRestoreResources(context.Background()); err == nil {
		t.Fatal("purge accepted registry without exactly one fixed pair")
	}
	if databaseDeletes != 0 || registry.cleared != 0 {
		t.Fatalf("generated-only registry caused mutation: db=%d cleared=%d", databaseDeletes, registry.cleared)
	}
}

func TestPurgeManagedRestoreResourcesRejectsMissingRegisteredResourceBeforeMutation(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	token := strings.Repeat("a", 32)
	databaseName, attachmentName := "restore_"+token, "restore-"+token
	fixedRoot := filepath.Join(t.TempDir(), "fixed")
	if err := os.Mkdir(fixedRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	registry := &purgeResourceRegistry{resources: []ActiveReferences{
		{Database: "plainpost_sync_node", Attachments: fixedRoot, Fixed: true},
		{Database: databaseName, Attachments: attachmentName},
	}}
	var databaseDeletes int
	stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{
		Parent: parent, MaxBytes: 1 << 20, Registry: registry,
		CleanupDatabase:     func(_ context.Context, _ string) error { databaseDeletes++; return nil },
		ListDatabaseStages:  func(context.Context) ([]string, error) { return []string{"plainpost_sync_node"}, nil },
		PurgeFixedResources: func(context.Context, []ActiveReferences) error { return nil },
		PurgeFixedDatabase:  func(context.Context, string) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stages.Close()
	if err := stages.PurgeManagedRestoreResources(context.Background()); err == nil {
		t.Fatal("purge accepted missing registered generated pair")
	}
	if databaseDeletes != 0 || registry.cleared != 0 {
		t.Fatalf("missing registered resource caused mutation: db=%d cleared=%d", databaseDeletes, registry.cleared)
	}
}

func TestPurgeManagedRestoreResourcesRejectsMissingFixedRootBeforeMutation(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	fixedRoot := filepath.Join(t.TempDir(), "missing-fixed")
	registry := &purgeResourceRegistry{resources: []ActiveReferences{{
		Database: "plainpost_sync_node", Attachments: fixedRoot, Fixed: true,
	}}}
	var databaseDeletes int
	stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{
		Parent: parent, MaxBytes: 1 << 20, Registry: registry,
		CleanupDatabase:    func(_ context.Context, _ string) error { databaseDeletes++; return nil },
		ListDatabaseStages: func(context.Context) ([]string, error) { return []string{"plainpost_sync_node"}, nil },
		VerifyFixedResources: func(context.Context, []ActiveReferences) error {
			t.Fatal("fixed-resource verification ran for a missing root")
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stages.Close()
	if err := stages.PurgeManagedRestoreResources(context.Background()); err == nil {
		t.Fatal("purge accepted missing registered fixed root")
	}
	if databaseDeletes != 0 || registry.cleared != 0 {
		t.Fatalf("missing fixed root caused mutation: db=%d cleared=%d", databaseDeletes, registry.cleared)
	}
}

func TestFilesystemRestoreStagesRequireConfiguredByteCap(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{Parent: parent}); err == nil {
		t.Fatal("OpenFilesystemRestoreStages accepted a zero byte cap")
	}
	if stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{Parent: parent, MaxBytes: 1}); err != nil {
		t.Fatalf("OpenFilesystemRestoreStages configured cap = %v", err)
	} else if err := stages.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestFilesystemRestoreSealUsesConfiguredByteCap(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{Parent: parent, MaxBytes: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer stages.Close()
	plan, err := stages.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	stage, err := stages.CreateAttachments(context.Background(), plan.Attachments)
	if err != nil {
		t.Fatal(err)
	}
	value := []byte("two")
	entry := Entry{Name: "attachments/over-cap", Size: uint64(len(value)), Mode: 0o600, SHA256: sha256.Sum256(value)}
	if err := stage.Write(context.Background(), entry, bytes.NewReader(value)); err != nil {
		t.Fatal(err)
	}
	if _, err := stage.Seal(context.Background()); err == nil {
		t.Fatal("Seal accepted bytes beyond configured cap")
	}
}

func TestScanRestoreTreeReservesAncestorChildrenBeforeNestedPayload(t *testing.T) {
	withManifestEntryLimit(t, testManifestEntryLimit)
	// The tree is the root, "a", "a/payload" and siblings of "a". With
	// limit-3 siblings it is exactly the node bound and scans; one sibling
	// more leaves "a" no reserved capacity, so its payload is refused even
	// though the root page was read first. The byte cap is ample, so only the
	// node bound can refuse it.
	scan := func(t *testing.T, siblings int) error {
		t.Helper()
		root := t.TempDir()
		if err := os.Chmod(root, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(root, "a"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "a", "payload"), []byte("payload"), 0o600); err != nil {
			t.Fatal(err)
		}
		for index := 0; index < siblings; index++ {
			if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("z%04d", index)), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		fd, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer unix.Close(fd)
		_, err = scanRestoreTree(context.Background(), fd, 1<<20)
		return err
	}
	if err := scan(t, maxManifestEntries-3); err != nil {
		t.Fatalf("scan refused a tree at exactly the node bound: %v", err)
	}
	if err := scan(t, maxManifestEntries-2); err == nil {
		t.Fatal("scan accepted nested payload beyond globally reserved node limit")
	}
}

func TestScanRestoreTreeAcceptsExactFilesystemBackendObject(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	objectName := strings.Repeat("ab", 32) + ".blob"
	objectDirectory := filepath.Join(root, "plainpost", "attachments", "v1", "ab")
	if err := os.MkdirAll(objectDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(objectDirectory, objectName), []byte("ciphertext"), 0o600); err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	entries, err := scanRestoreTree(context.Background(), fd, 1<<20)
	if err != nil {
		t.Fatalf("scanRestoreTree: %v", err)
	}
	want := "plainpost/attachments/v1/ab/" + objectName
	found := false
	for _, entry := range entries {
		if entry.name == want {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("scan entries do not contain %q: %#v", want, entries)
	}
}

func TestFilesystemRestoreCleanupKeepsLeaseOnPartialFailureAndRetries(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, "outside-sentinel"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{Parent: parent, MaxBytes: 1 << 20, CleanupDatabase: func(context.Context, string) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := stages.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	stage, err := stages.CreateAttachments(context.Background(), plan.Attachments)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"attachments/one", "attachments/two"} {
		value := []byte(name)
		entry := Entry{Name: name, Size: uint64(len(value)), Mode: 0o600, SHA256: sha256.Sum256(value)}
		if err := stage.Write(context.Background(), entry, bytes.NewReader(value)); err != nil {
			t.Fatal(err)
		}
	}
	oldUnlink, oldSync := restoreTreeUnlinkat, restoreTreeFsync
	t.Cleanup(func() { restoreTreeUnlinkat, restoreTreeFsync = oldUnlink, oldSync })
	removed, fsyncs := false, 0
	restoreTreeUnlinkat = func(fd int, name string, flags int) error {
		if removed && name == "two" && flags == 0 {
			return unix.EIO
		}
		err := oldUnlink(fd, name, flags)
		if err == nil && name == "one" && flags == 0 {
			removed = true
		}
		return err
	}
	restoreTreeFsync = func(fd int) error { fsyncs++; return oldSync(fd) }
	record := RestoreRecord{DatabaseStage: "restore_0123456789abcdef0123456789abcdef", AttachmentStage: plan.Attachments}
	if err := stages.Cleanup(context.Background(), record); err == nil {
		t.Fatal("cleanup succeeded after injected second unlink failure")
	}
	if !removed || fsyncs == 0 {
		t.Fatalf("cleanup did not sync its mutated directory: removed=%v fsyncs=%d", removed, fsyncs)
	}
	if _, err := os.Stat(filepath.Join(parent, plan.Attachments)); err != nil {
		t.Fatalf("failed cleanup removed restart stage: %v", err)
	}
	if _, err := os.Stat(filepath.Join(parent, "outside-sentinel")); err != nil {
		t.Fatalf("failed cleanup touched sentinel: %v", err)
	}
	restoreTreeUnlinkat, restoreTreeFsync = oldUnlink, oldSync
	if err := stages.Cleanup(context.Background(), record); err != nil {
		t.Fatalf("cleanup retry = %v", err)
	}
	if _, err := os.Stat(filepath.Join(parent, plan.Attachments)); !os.IsNotExist(err) {
		t.Fatalf("cleanup retry retained stage: %v", err)
	}
	if err := stages.Close(); err != nil {
		t.Fatalf("cleanup retry retained lease: %v", err)
	}
}

func TestFilesystemRestoreCleanupRejectsReplacementWithoutRemovingSentinel(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{Parent: parent, MaxBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer stages.Close()
	plan, err := stages.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	stage, err := stages.CreateAttachments(context.Background(), plan.Attachments)
	if err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(parent, "moved")
	if err := os.Rename(filepath.Join(parent, plan.Attachments), moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(parent, plan.Attachments), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, plan.Attachments, "sentinel"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := stage.Cleanup(context.Background()); err == nil {
		t.Fatal("cleanup accepted a replacement directory")
	}
	if _, err := os.Stat(filepath.Join(parent, plan.Attachments, "sentinel")); err != nil {
		t.Fatalf("cleanup removed replacement sentinel: %v", err)
	}
}

func TestFilesystemRestoreCleanupLeasePreventsCloseUntilRemovalCompletes(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{Parent: parent, MaxBytes: 1 << 20, CleanupDatabase: func(context.Context, string) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := stages.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	stage, err := stages.CreateAttachments(context.Background(), plan.Attachments)
	if err != nil {
		t.Fatal(err)
	}
	value := []byte("value")
	entry := Entry{Name: "attachments/nested/file", Size: uint64(len(value)), Mode: 0o600, SHA256: sha256.Sum256(value)}
	if err := stage.Write(context.Background(), entry, bytes.NewReader(value)); err != nil {
		t.Fatal(err)
	}
	oldHook := restoreTreeBeforeOpenDirectory
	t.Cleanup(func() { restoreTreeBeforeOpenDirectory = oldHook })
	entered, release := make(chan struct{}, 1), make(chan struct{})
	restoreTreeBeforeOpenDirectory = func(_ int, name string) {
		if name == "nested" {
			entered <- struct{}{}
			<-release
		}
	}
	cleanup := make(chan error, 1)
	go func() {
		cleanup <- stages.Cleanup(context.Background(), RestoreRecord{DatabaseStage: "restore_0123456789abcdef0123456789abcdef", AttachmentStage: plan.Attachments})
	}()
	<-entered
	if err := stages.Close(); err == nil {
		t.Fatal("Close succeeded while Cleanup held its parent lease")
	}
	close(release)
	if err := <-cleanup; err != nil {
		t.Fatalf("Cleanup() = %v", err)
	}
	if err := stages.Close(); err != nil {
		t.Fatalf("Close after Cleanup = %v", err)
	}
}

func TestFilesystemRestoreCleanupRejectsSwappedChildDirectory(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{Parent: parent, MaxBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer stages.Close()
	plan, err := stages.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	stage, err := stages.CreateAttachments(context.Background(), plan.Attachments)
	if err != nil {
		t.Fatal(err)
	}
	value := []byte("value")
	entry := Entry{Name: "attachments/nested/file", Size: uint64(len(value)), Mode: 0o600, SHA256: sha256.Sum256(value)}
	if err := stage.Write(context.Background(), entry, bytes.NewReader(value)); err != nil {
		t.Fatal(err)
	}
	oldHook := restoreTreeBeforeOpenDirectory
	t.Cleanup(func() { restoreTreeBeforeOpenDirectory = oldHook })
	swapped := false
	restoreTreeBeforeOpenDirectory = func(_ int, name string) {
		if swapped || name != "nested" {
			return
		}
		swapped = true
		root := filepath.Join(parent, plan.Attachments)
		if err := os.Rename(filepath.Join(root, "nested"), filepath.Join(root, "moved")); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(root, "nested"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "nested", "sentinel"), []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := stage.Cleanup(context.Background()); err == nil {
		t.Fatal("cleanup accepted a swapped child directory")
	}
	if _, err := os.Stat(filepath.Join(parent, plan.Attachments, "nested", "sentinel")); err != nil {
		t.Fatalf("cleanup deleted swapped child sentinel: %v", err)
	}
}

func TestFilesystemRestoreStageWriteSealCleanupRace(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{Parent: parent, MaxBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := stages.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	stage, err := stages.CreateAttachments(context.Background(), plan.Attachments)
	if err != nil {
		t.Fatal(err)
	}
	value := []byte("value")
	entry := Entry{Name: "attachments/file", Size: uint64(len(value)), Mode: 0o600, SHA256: sha256.Sum256(value)}
	started, release := make(chan struct{}), make(chan struct{})
	reader := &restoreBlockingReader{started: started, release: release, data: value}
	writeResult := make(chan error, 1)
	sealResult := make(chan error, 1)
	cleanupResult := make(chan error, 1)
	go func() { writeResult <- stage.Write(context.Background(), entry, reader) }()
	<-started
	go func() { _, err := stage.Seal(context.Background()); sealResult <- err }()
	go func() { cleanupResult <- stage.Cleanup(context.Background()) }()
	close(release)
	if err := <-writeResult; err != nil {
		t.Fatalf("Write() = %v", err)
	}
	_ = <-sealResult
	if err := <-cleanupResult; err != nil {
		t.Fatalf("Cleanup() = %v", err)
	}
	if err := stages.Close(); err != nil {
		t.Fatalf("Close() after raced operations = %v", err)
	}
}

func TestSyncRestoreDirectoriesRejectsChildReplacementAfterFsync(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "nested", "file"), []byte("value"), 0o600); err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	oldHook := restoreTreeAfterSyncDirectory
	t.Cleanup(func() { restoreTreeAfterSyncDirectory = oldHook })
	restoreTreeAfterSyncDirectory = func(_ int, name string) {
		if name != "nested" {
			return
		}
		if err := os.Rename(filepath.Join(root, "nested"), filepath.Join(root, "moved")); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(root, "nested"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "nested", "sentinel"), []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := syncRestoreDirectories(context.Background(), fd); err == nil {
		t.Fatal("sync accepted a child replacement after fsync")
	}
	if _, err := os.Stat(filepath.Join(root, "nested", "sentinel")); err != nil {
		t.Fatalf("sync touched replacement sentinel: %v", err)
	}
}

func TestFilesystemRestoreSealRejectsRootReplacementAfterSync(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{Parent: parent, MaxBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer stages.Close()
	plan, err := stages.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	stage, err := stages.CreateAttachments(context.Background(), plan.Attachments)
	if err != nil {
		t.Fatal(err)
	}
	value := []byte("value")
	entry := Entry{Name: "attachments/nested/file", Size: uint64(len(value)), Mode: 0o600, SHA256: sha256.Sum256(value)}
	if err := stage.Write(context.Background(), entry, bytes.NewReader(value)); err != nil {
		t.Fatal(err)
	}
	oldHook := restoreTreeAfterSyncDirectory
	t.Cleanup(func() { restoreTreeAfterSyncDirectory = oldHook })
	replaced := false
	restoreTreeAfterSyncDirectory = func(_ int, name string) {
		if replaced || name != "nested" {
			return
		}
		replaced = true
		root := filepath.Join(parent, plan.Attachments)
		if err := os.Rename(root, filepath.Join(parent, "moved")); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(root, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "sentinel"), []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := stage.Seal(context.Background()); err == nil {
		t.Fatal("Seal accepted a replacement root directory")
	}
	if _, err := os.Stat(filepath.Join(parent, plan.Attachments, "sentinel")); err != nil {
		t.Fatalf("Seal touched replacement root sentinel: %v", err)
	}
}

type restoreBlockingReader struct {
	started chan<- struct{}
	release <-chan struct{}
	data    []byte
	read    bool
}

func (reader *restoreBlockingReader) Read(buffer []byte) (int, error) {
	if reader.read {
		return 0, io.EOF
	}
	reader.read = true
	close(reader.started)
	<-reader.release
	copy(buffer, reader.data)
	return len(reader.data), io.EOF
}

func TestFilesystemRestoreStageSealsAndDetectsTreeTamper(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{Parent: parent, MaxBytes: 1 << 20, VerifyDatabase: func(context.Context, string, SchemaAuthority) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer stages.Close()
	plan, err := stages.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	stage, err := stages.CreateAttachments(context.Background(), plan.Attachments)
	if err != nil {
		t.Fatal(err)
	}
	value := []byte("attachment")
	entry := Entry{Name: "attachments/nested/file", Size: uint64(len(value)), Mode: 0o600, SHA256: sha256.Sum256(value)}
	if err := stage.Write(context.Background(), entry, bytes.NewReader(value)); err != nil {
		t.Fatal(err)
	}
	zero := Entry{Name: "attachments/zero", Mode: 0o600, SHA256: sha256.Sum256(nil)}
	if err := stage.Write(context.Background(), zero, bytes.NewReader(nil)); err != nil {
		t.Fatal(err)
	}
	digest, err := stage.Seal(context.Background())
	if err != nil || digest == [32]byte{} {
		t.Fatalf("Seal() = %x, %v", digest, err)
	}
	record := RestoreRecord{Version: 1, ContainerDigest: [32]byte{1}, ManifestDigest: [32]byte{2}, AttachmentTreeDigest: digest, DatabaseStage: "restore_0123456789abcdef0123456789abcdef", AttachmentStage: plan.Attachments, Old: ActiveReferences{Database: "old-db", Attachments: "old-files"}, Phase: RestorePhasePrepared}
	if err := stages.Verify(context.Background(), record, restoreFilesystemAuthority()); err != nil {
		t.Fatalf("Verify() = %v", err)
	}
	if err := os.WriteFile(filepath.Join(parent, plan.Attachments, "nested", "file"), []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := stages.Verify(context.Background(), record, restoreFilesystemAuthority()); err == nil {
		t.Fatal("tampered tree verified")
	}
}

func TestFilesystemRestoreSealRejectsMutationBeforeSeal(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{Parent: parent, MaxBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer stages.Close()
	plan, err := stages.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	stage, err := stages.CreateAttachments(context.Background(), plan.Attachments)
	if err != nil {
		t.Fatal(err)
	}
	value := []byte("authenticated")
	entry := Entry{Name: "attachments/file", Size: uint64(len(value)), Mode: 0o600, SHA256: sha256.Sum256(value)}
	if err := stage.Write(context.Background(), entry, bytes.NewReader(value)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, plan.Attachments, "file"), []byte("unauthentica"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := stage.Seal(context.Background()); err == nil {
		t.Fatal("Seal accepted pre-seal byte mutation")
	}
}

func TestFilesystemRestoreSealRejectsExtraEmptyDirectoryBeforeSeal(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{Parent: parent, MaxBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer stages.Close()
	plan, err := stages.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	stage, err := stages.CreateAttachments(context.Background(), plan.Attachments)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(parent, plan.Attachments, "extra"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := stage.Seal(context.Background()); err == nil {
		t.Fatal("Seal accepted extra pre-seal directory")
	}
}

func TestFilesystemRestoreSealAcceptsTwoFilesInOneExpectedDirectory(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{Parent: parent, MaxBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer stages.Close()
	plan, _ := stages.Plan(context.Background())
	stage, err := stages.CreateAttachments(context.Background(), plan.Attachments)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"attachments/nested/one", "attachments/nested/two"} {
		value := []byte(name)
		entry := Entry{Name: name, Size: uint64(len(value)), Mode: 0o600, SHA256: sha256.Sum256(value)}
		if err := stage.Write(context.Background(), entry, bytes.NewReader(value)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := stage.Seal(context.Background()); err != nil {
		t.Fatalf("Seal() = %v", err)
	}
}

func TestFilesystemRestoreSealReleasesHandleButRetainsTree(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{Parent: parent, MaxBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	plan, _ := stages.Plan(context.Background())
	stage, err := stages.CreateAttachments(context.Background(), plan.Attachments)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stage.Seal(context.Background()); err != nil {
		t.Fatal(err)
	}
	if handle := stage.(*filesystemAttachmentStage); handle.fd >= 0 {
		t.Fatal("Seal retained its stage descriptor")
	}
	if err := stages.Close(); err != nil {
		t.Fatalf("Close after Seal = %v", err)
	}
	if _, err := os.Stat(filepath.Join(parent, plan.Attachments)); err != nil {
		t.Fatalf("sealed tree removed: %v", err)
	}
}

func TestFilesystemRestoreSealedCleanupFailsClosedAfterStagesClose(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{Parent: parent, MaxBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := stages.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	stage, err := stages.CreateAttachments(context.Background(), plan.Attachments)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stage.Seal(context.Background()); err != nil {
		t.Fatal(err)
	}
	if stage.(*filesystemAttachmentStage).owner == nil {
		t.Fatal("sealed stage discarded its parent operation owner")
	}
	if err := stages.Close(); err != nil {
		t.Fatal(err)
	}
	if err := stage.Cleanup(context.Background()); err == nil {
		t.Fatal("sealed cleanup succeeded after parent Close")
	}
	if _, err := os.Stat(filepath.Join(parent, plan.Attachments)); err != nil {
		t.Fatalf("sealed cleanup after Close removed stage: %v", err)
	}
}

func TestFilesystemRestoreSealedCleanupLeasePreventsClose(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{Parent: parent, MaxBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := stages.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	stage, err := stages.CreateAttachments(context.Background(), plan.Attachments)
	if err != nil {
		t.Fatal(err)
	}
	value := []byte("value")
	entry := Entry{Name: "attachments/nested/file", Size: uint64(len(value)), Mode: 0o600, SHA256: sha256.Sum256(value)}
	if err := stage.Write(context.Background(), entry, bytes.NewReader(value)); err != nil {
		t.Fatal(err)
	}
	if _, err := stage.Seal(context.Background()); err != nil {
		t.Fatal(err)
	}
	oldHook := restoreTreeBeforeOpenDirectory
	t.Cleanup(func() { restoreTreeBeforeOpenDirectory = oldHook })
	entered, release := make(chan struct{}, 1), make(chan struct{})
	restoreTreeBeforeOpenDirectory = func(_ int, name string) {
		if name == "nested" {
			entered <- struct{}{}
			<-release
		}
	}
	cleanup := make(chan error, 1)
	go func() { cleanup <- stage.Cleanup(context.Background()) }()
	<-entered
	if err := stages.Close(); err == nil {
		t.Fatal("Close succeeded while sealed Cleanup held a parent lease")
	}
	close(release)
	if err := <-cleanup; err != nil {
		t.Fatalf("sealed Cleanup() = %v", err)
	}
	if _, err := os.Stat(filepath.Join(parent, plan.Attachments)); !os.IsNotExist(err) {
		t.Fatalf("sealed Cleanup retained stage: %v", err)
	}
	if err := stages.Close(); err != nil {
		t.Fatalf("Close after sealed Cleanup = %v", err)
	}
}

func TestFilesystemRestorePreSealCleanupReleasesLeaseOnlyOnceAcrossRetry(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{Parent: parent, MaxBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := stages.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	stage, err := stages.CreateAttachments(context.Background(), plan.Attachments)
	if err != nil {
		t.Fatal(err)
	}
	if err := stage.Cleanup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := stage.Cleanup(context.Background()); err != nil {
		t.Fatalf("cleanup retry = %v", err)
	}
	stages.lifecycle.mu.RLock()
	active := stages.lifecycle.active
	stages.lifecycle.mu.RUnlock()
	if active != 0 {
		t.Fatalf("pre-seal cleanup active lease = %d, want 0", active)
	}
	if err := stages.Close(); err != nil {
		t.Fatalf("Close after retry = %v", err)
	}
}

func TestFilesystemRestoreStageSealsAndVerifiesEmptyTree(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{Parent: parent, MaxBytes: 1 << 20, VerifyDatabase: func(context.Context, string, SchemaAuthority) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer stages.Close()
	plan, err := stages.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	stage, err := stages.CreateAttachments(context.Background(), plan.Attachments)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := stage.Seal(context.Background())
	if err != nil || digest == [32]byte{} {
		t.Fatalf("Seal() = %x, %v", digest, err)
	}
	record := RestoreRecord{Version: 1, ContainerDigest: [32]byte{1}, ManifestDigest: [32]byte{2}, AttachmentTreeDigest: digest, DatabaseStage: "restore_0123456789abcdef0123456789abcdef", AttachmentStage: plan.Attachments, Old: ActiveReferences{Database: "old-db", Attachments: "old-files"}, Phase: RestorePhasePrepared}
	if err := stages.Verify(context.Background(), record, restoreFilesystemAuthority()); err != nil {
		t.Fatalf("Verify empty tree = %v", err)
	}
	if err := stage.Cleanup(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestFilesystemRestoreVerificationRejectsTreeShapeMutations(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(string) error
	}{
		{"extra-empty-directory", func(root string) error { return os.Mkdir(filepath.Join(root, "extra"), 0o700) }},
		{"missing-file", func(root string) error { return os.Remove(filepath.Join(root, "nested", "file")) }},
		{"symlink", func(root string) error { return os.Symlink("file", filepath.Join(root, "nested", "link")) }},
		{"hardlink", func(root string) error {
			return os.Link(filepath.Join(root, "nested", "file"), filepath.Join(root, "nested", "linked"))
		}},
		{"mode", func(root string) error { return os.Chmod(filepath.Join(root, "nested", "file"), 0o640) }},
		{"fifo", func(root string) error { return unix.Mkfifo(filepath.Join(root, "nested", "pipe"), 0o600) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			parent, stages, plan, stage, record := sealedFilesystemStage(t)
			defer stages.Close()
			root := filepath.Join(parent, plan.Attachments)
			if err := test.mutate(root); err != nil {
				t.Fatal(err)
			}
			if err := stages.Verify(context.Background(), record, restoreFilesystemAuthority()); err == nil {
				t.Fatal("mutated tree verified")
			}
			_ = stage.Cleanup(context.Background())
		})
	}
}

func TestFilesystemRestoreVerificationRejectsPreparedTreeDigestTamper(t *testing.T) {
	_, stages, _, stage, record := sealedFilesystemStage(t)
	defer stages.Close()
	defer stage.Cleanup(context.Background())
	record.AttachmentTreeDigest[0] ^= 1
	if err := stages.Verify(context.Background(), record, restoreFilesystemAuthority()); err == nil {
		t.Fatal("tampered prepared tree digest verified")
	}
}

func TestFilesystemRestorePartialWriteAndSwapCleanupStayContained(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{Parent: parent, MaxBytes: 1 << 20, VerifyDatabase: func(context.Context, string, SchemaAuthority) error { return nil }, CleanupDatabase: func(context.Context, string) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer stages.Close()
	plan, err := stages.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	stage, err := stages.CreateAttachments(context.Background(), plan.Attachments)
	if err != nil {
		t.Fatal(err)
	}
	entry := Entry{Name: "attachments/nested/file", Size: 10, Mode: 0o600, SHA256: sha256.Sum256([]byte("0123456789"))}
	if err := stage.Write(context.Background(), entry, &failingReader{}); err == nil {
		t.Fatal("short write succeeded")
	}
	if _, err := os.Stat(filepath.Join(parent, plan.Attachments, "nested", "file")); !os.IsNotExist(err) {
		t.Fatalf("partial file remained: %v", err)
	}
	if err := stage.Cleanup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/", filepath.Join(parent, plan.Attachments)); err != nil {
		t.Fatal(err)
	}
	record := RestoreRecord{Version: 1, ContainerDigest: [32]byte{1}, ManifestDigest: [32]byte{2}, DatabaseStage: "restore_0123456789abcdef0123456789abcdef", AttachmentStage: plan.Attachments, Old: ActiveReferences{Database: "old-db", Attachments: "old-files"}, Phase: RestorePhaseStaging}
	if err := stages.Cleanup(context.Background(), record); err == nil {
		t.Fatal("symlink swap cleanup succeeded")
	}
	if _, err := os.Lstat(filepath.Join(parent, plan.Attachments)); err != nil {
		t.Fatal("cleanup removed swapped sentinel")
	}
}

func TestFilesystemRestoreRejectsDepthBoundBeforeFileCreation(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{Parent: parent, MaxBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer stages.Close()
	plan, err := stages.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	stage, err := stages.CreateAttachments(context.Background(), plan.Attachments)
	if err != nil {
		t.Fatal(err)
	}
	parts := make([]string, maxRestoreAttachmentDepth+1)
	for index := range parts {
		parts[index] = "d"
	}
	entry := Entry{Name: "attachments/" + filepath.Join(parts...), Size: 0, Mode: 0o600, SHA256: sha256.Sum256(nil)}
	if err := stage.Write(context.Background(), entry, bytes.NewReader(nil)); err == nil {
		t.Fatal("depth bound accepted")
	}
	if err := stage.Cleanup(context.Background()); err != nil {
		t.Fatal(err)
	}
}

type failingReader struct{ wrote bool }

func (reader *failingReader) Read(buffer []byte) (int, error) {
	if reader.wrote {
		return 0, io.ErrUnexpectedEOF
	}
	reader.wrote = true
	copy(buffer, "partial")
	return len("partial"), io.ErrUnexpectedEOF
}

func sealedFilesystemStage(t *testing.T) (string, *FilesystemRestoreStages, StagePlan, AttachmentStage, RestoreRecord) {
	t.Helper()
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	stages, err := OpenFilesystemRestoreStages(FilesystemRestoreStages{Parent: parent, MaxBytes: 1 << 20, VerifyDatabase: func(context.Context, string, SchemaAuthority) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := stages.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	stage, err := stages.CreateAttachments(context.Background(), plan.Attachments)
	if err != nil {
		t.Fatal(err)
	}
	value := []byte("attachment")
	entry := Entry{Name: "attachments/nested/file", Size: uint64(len(value)), Mode: 0o600, SHA256: sha256.Sum256(value)}
	if err := stage.Write(context.Background(), entry, bytes.NewReader(value)); err != nil {
		t.Fatal(err)
	}
	digest, err := stage.Seal(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return parent, stages, plan, stage, RestoreRecord{Version: 1, ContainerDigest: [32]byte{1}, ManifestDigest: [32]byte{2}, AttachmentTreeDigest: digest, DatabaseStage: "restore_0123456789abcdef0123456789abcdef", AttachmentStage: plan.Attachments, Old: ActiveReferences{Database: "old-db", Attachments: "old-files"}, Phase: RestorePhasePrepared}
}

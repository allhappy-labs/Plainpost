package backup

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

func TestRestorePlanIsDurableBeforeEitherStageCreate(t *testing.T) {
	manifest := restoreManifest(t, []Entry{restoreEntry("postgres.dump", "db")})
	source := &restoreSource{manifest: manifest, payload: []byte("db")}
	database, attachments := &restoreDatabaseStage{id: "new-db"}, &restoreAttachmentStage{id: "new-files"}
	coordinator := newRestoreCoordinatorForTest(t, source, database, attachments)
	database.beforeCreate = func() {
		record := coordinator.journal.(*restoreJournal).record
		if record == nil || record.Phase != RestorePhaseStaging || record.DatabaseStage != "new-db" || record.AttachmentStage != "new-files" {
			t.Errorf("database create before durable complete plan: %#v", record)
		}
	}
	if _, err := coordinator.Prepare(context.Background(), source); err != nil {
		t.Fatal(err)
	}
}

func TestRestoreInitialStagingSaveFailureCreatesNoStage(t *testing.T) {
	manifest := restoreManifest(t, []Entry{restoreEntry("postgres.dump", "db")})
	source := &restoreSource{manifest: manifest, payload: []byte("db")}
	database, attachments := &restoreDatabaseStage{id: "new-db"}, &restoreAttachmentStage{id: "new-files"}
	coordinator := newRestoreCoordinatorForTest(t, source, database, attachments)
	coordinator.journal.(*restoreJournal).saveErr = errors.New("disk")
	if _, err := coordinator.Prepare(context.Background(), source); !errors.Is(err, ErrRestoreRejected) {
		t.Fatalf("Prepare() = %v", err)
	}
	if database.created || attachments.created {
		t.Fatal("failed staging journal created a stage")
	}
}

func TestRestoreCreateFailureWithCleanupFailurePreservesStagingJournal(t *testing.T) {
	for _, phase := range []string{"database", "attachments"} {
		t.Run(phase, func(t *testing.T) {
			manifest := restoreManifest(t, []Entry{restoreEntry("postgres.dump", "db")})
			source := &restoreSource{manifest: manifest, payload: []byte("db")}
			database, attachments := &restoreDatabaseStage{id: "new-db"}, &restoreAttachmentStage{id: "new-files"}
			coordinator := newRestoreCoordinatorForTest(t, source, database, attachments)
			stages := coordinator.Stages.(*restoreStages)
			stages.cleanupErr = errors.New("cleanup")
			if phase == "database" {
				stages.databaseErr = errors.New("database create")
			} else {
				stages.attachmentErr = errors.New("attachment create")
			}
			if _, err := coordinator.Prepare(context.Background(), source); !errors.Is(err, ErrRestoreRecoveryRequired) {
				t.Fatalf("Prepare() = %v", err)
			}
			record := coordinator.journal.(*restoreJournal).record
			if record == nil || record.Phase != RestorePhaseStaging {
				t.Fatalf("staging journal = %#v", record)
			}
			if err := coordinator.RecoverBeforeReady(context.Background()); !errors.Is(err, ErrRestoreRecoveryRequired) {
				t.Fatalf("RecoverBeforeReady() = %v", err)
			}
			if coordinator.journal.(*restoreJournal).record == nil {
				t.Fatal("failed cleanup erased recovery identity")
			}
		})
	}
}

func TestRestoreRejectsInvalidPlannedIDsBeforeCreate(t *testing.T) {
	manifest := restoreManifest(t, []Entry{restoreEntry("postgres.dump", "db")})
	source := &restoreSource{manifest: manifest, payload: []byte("db")}
	database, attachments := &restoreDatabaseStage{id: "same"}, &restoreAttachmentStage{id: "same"}
	coordinator := newRestoreCoordinatorForTest(t, source, database, attachments)
	if _, err := coordinator.Prepare(context.Background(), source); !errors.Is(err, ErrRestoreRejected) {
		t.Fatalf("Prepare() = %v", err)
	}
	if database.created || attachments.created || coordinator.journal.(*restoreJournal).record != nil {
		t.Fatal("invalid plan created stage or journal")
	}
}

func TestRestorePrepareJournalsStagingBeforePayloadAndPreparedBeforeReturn(t *testing.T) {
	manifest := restoreManifest(t, []Entry{restoreEntry("postgres.dump", "db")})
	source := &restoreSource{manifest: manifest, payload: []byte("db")}
	database, attachments := &restoreDatabaseStage{id: "new-db"}, &restoreAttachmentStage{id: "new-files"}
	coordinator := newRestoreCoordinatorForTest(t, source, database, attachments)
	database.beforeRestore = func() {
		record := coordinator.journal.(*restoreJournal).record
		if record == nil || record.Phase != RestorePhaseStaging {
			t.Errorf("payload started with journal %#v", record)
		}
	}
	prepared, err := coordinator.Prepare(context.Background(), source)
	if err != nil {
		t.Fatalf("Prepare() = %v", err)
	}
	if record := coordinator.journal.(*restoreJournal).record; record == nil || record.Phase != RestorePhasePrepared {
		t.Fatalf("prepared journal = %#v", record)
	}
	if err := prepared.Abort(context.Background()); err != nil {
		t.Fatalf("Abort() = %v", err)
	}
	if !database.cleaned || !attachments.cleaned || coordinator.journal.(*restoreJournal).record != nil {
		t.Fatal("Abort did not clean exact prepared state")
	}
}

func TestRestoreRecoveryCleansPreparedStagesBeforeReadiness(t *testing.T) {
	manifest := restoreManifest(t, []Entry{restoreEntry("postgres.dump", "db")})
	source := &restoreSource{manifest: manifest, payload: []byte("db")}
	database, attachments := &restoreDatabaseStage{id: "new-db"}, &restoreAttachmentStage{id: "new-files"}
	coordinator := newRestoreCoordinatorForTest(t, source, database, attachments)
	if _, err := coordinator.Prepare(context.Background(), source); err != nil {
		t.Fatal(err)
	}
	if err := coordinator.RecoverBeforeReady(context.Background()); err != nil {
		t.Fatalf("RecoverBeforeReady() = %v", err)
	}
	if !database.cleaned || !attachments.cleaned || coordinator.journal.(*restoreJournal).record != nil {
		t.Fatal("prepared recovery did not clean stages and journal")
	}
}

func TestRestoreCommitRequiresItsExactPreparedJournal(t *testing.T) {
	manifest := restoreManifest(t, []Entry{restoreEntry("postgres.dump", "db")})
	source := &restoreSource{manifest: manifest, payload: []byte("db")}
	database, attachments := &restoreDatabaseStage{id: "new-db"}, &restoreAttachmentStage{id: "new-files"}
	coordinator := newRestoreCoordinatorForTest(t, source, database, attachments)
	prepared, err := coordinator.Prepare(context.Background(), source)
	if err != nil {
		t.Fatal(err)
	}
	coordinator.journal.(*restoreJournal).record.ManifestDigest[0] ^= 1
	if err := prepared.Commit(context.Background()); !errors.Is(err, ErrRestoreRecoveryRequired) {
		t.Fatalf("Commit() = %v", err)
	}
	if coordinator.references.(*restoreReferences).database != "old-db" {
		t.Fatal("mismatched prepared journal switched data")
	}
}

func TestRestoreRecoveryIsIdempotentAcrossDurableFailpoints(t *testing.T) {
	for _, phase := range []RestorePhase{RestorePhaseStaging, RestorePhasePrepared, RestorePhaseIntent, RestorePhaseDatabaseSwitching, RestorePhaseDatabaseSwitched, RestorePhaseAttachmentSwitching, RestorePhaseAttachmentsSwitched, RestorePhaseActivationRevoked, RestorePhaseRetiringOld, RestorePhaseRetired, RestorePhaseCommitted} {
		t.Run(string(phase), func(t *testing.T) {
			manifest := restoreManifest(t, []Entry{restoreEntry("postgres.dump", "db")})
			source := &restoreSource{manifest: manifest, payload: []byte("db")}
			database, attachments := &restoreDatabaseStage{id: "new-db"}, &restoreAttachmentStage{id: "new-files"}
			coordinator := newRestoreCoordinatorForTest(t, source, database, attachments)
			coordinator.failpoint = func(actual RestorePhase) error {
				if actual == phase {
					return errors.New("crash")
				}
				return nil
			}
			prepared, err := coordinator.Prepare(context.Background(), source)
			if phase == RestorePhaseStaging || phase == RestorePhasePrepared {
				if !errors.Is(err, ErrRestoreRecoveryRequired) {
					t.Fatalf("Prepare() = %v", err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if err := prepared.Commit(context.Background()); !errors.Is(err, ErrRestoreRecoveryRequired) {
					t.Fatalf("Commit() = %v", err)
				}
			}
			coordinator.failpoint = nil
			if err := coordinator.RecoverBeforeReady(context.Background()); err != nil {
				t.Fatalf("RecoverBeforeReady() = %v", err)
			}
			references := coordinator.references.(*restoreReferences)
			if phase == RestorePhaseStaging || phase == RestorePhasePrepared {
				if references.database != "old-db" || references.attachments != "old-files" {
					t.Fatalf("pre-commit recovery changed active refs: %#v", references)
				}
			} else if references.database != "new-db" || references.attachments != "new-files" {
				t.Fatalf("commit recovery refs = %#v", references)
			}
			if coordinator.journal.(*restoreJournal).record != nil {
				t.Fatal("recovery left journal")
			}
		})
	}
}

func TestRestoreDeletionAfterIntentStaysRecoveryRequired(t *testing.T) {
	manifest := restoreManifest(t, []Entry{restoreEntry("postgres.dump", "db")})
	source := &restoreSource{manifest: manifest, payload: []byte("db")}
	database, attachments := &restoreDatabaseStage{id: "new-db"}, &restoreAttachmentStage{id: "new-files"}
	coordinator := newRestoreCoordinatorForTest(t, source, database, attachments)
	prepared, err := coordinator.Prepare(context.Background(), source)
	if err != nil {
		t.Fatal(err)
	}
	coordinator.deletion.(*restoreDeletion).pendingOnCall = 3
	if err := prepared.Commit(context.Background()); !errors.Is(err, ErrRestoreRecoveryRequired) {
		t.Fatalf("Commit() = %v", err)
	}
	if coordinator.journal.(*restoreJournal).record == nil {
		t.Fatal("deletion conflict cleared durable intent")
	}
}

func TestRestoreRecoverySuppliesCompleteAuthorityToStages(t *testing.T) {
	manifest := restoreManifest(t, []Entry{restoreEntry("postgres.dump", "db")})
	source := &restoreSource{manifest: manifest, payload: []byte("db")}
	database, attachments := &restoreDatabaseStage{id: "new-db"}, &restoreAttachmentStage{id: "new-files"}
	coordinator := newRestoreCoordinatorForTest(t, source, database, attachments)
	prepared, err := coordinator.Prepare(context.Background(), source)
	if err != nil {
		t.Fatal(err)
	}
	coordinator.failpoint = func(phase RestorePhase) error {
		if phase == RestorePhaseIntent {
			return errors.New("crash")
		}
		return nil
	}
	if err := prepared.Commit(context.Background()); !errors.Is(err, ErrRestoreRecoveryRequired) {
		t.Fatalf("Commit() = %v", err)
	}
	coordinator.failpoint = nil
	if err := coordinator.RecoverBeforeReady(context.Background()); err != nil {
		t.Fatalf("RecoverBeforeReady() = %v", err)
	}
	if got, want := coordinator.Stages.(*restoreStages).verifiedAuthority, coordinator.Authority; !reflect.DeepEqual(got, want) {
		t.Fatalf("recovery authority = %#v, want %#v", got, want)
	}
}

func TestRecoveryCoordinatorCanRecoverBeforeActivationOrDatabaseOpen(t *testing.T) {
	manifest := restoreManifest(t, []Entry{restoreEntry("postgres.dump", "db")})
	source := &restoreSource{manifest: manifest, payload: []byte("db")}
	database, attachments := &restoreDatabaseStage{id: "new-db"}, &restoreAttachmentStage{id: "new-files"}
	full := newRestoreCoordinatorForTest(t, source, database, attachments)
	prepared, err := full.Prepare(context.Background(), source)
	if err != nil {
		t.Fatal(err)
	}
	record := prepared.record
	record.Phase = RestorePhaseIntent
	if err := full.journal.Save(context.Background(), record); err != nil {
		t.Fatal(err)
	}

	recovery, err := NewRecoveryCoordinator(RestoreCoordinatorDependencies{
		PostgreSQLMajor: full.PostgreSQLMajor,
		MaxPayloadBytes: full.MaxPayloadBytes,
		Authority:       full.Authority,
		Stages:          full.Stages,
		References:      full.references,
		Journal:         full.journal,
		Deletion:        full.deletion,
	})
	if err != nil {
		t.Fatalf("NewRecoveryCoordinator() = %v", err)
	}
	if recovery.Activation != (ActivationIdentity{}) || recovery.Reader != nil || recovery.Key != nil || recovery.deletion != nil {
		t.Fatal("recovery-only coordinator opened activation, payload, key, or deletion authority")
	}
	if recovery.MaxPayloadBytes != full.MaxPayloadBytes {
		t.Fatalf("recovery-only coordinator MaxPayloadBytes = %d, want %d", recovery.MaxPayloadBytes, full.MaxPayloadBytes)
	}
	if err := recovery.RecoverBeforeReady(context.Background()); !errors.Is(err, ErrRestoreRecoveryRequired) {
		t.Fatalf("RecoverBeforeReady() = %v, want recovery-required without account gate", err)
	}
	refs := full.references.(*restoreReferences)
	if refs.database != "old-db" || refs.attachments != "old-files" || full.journal.(*restoreJournal).record == nil {
		t.Fatalf("recovery-only coordinator switched refs without an account gate: refs=%#v journal=%#v", refs, full.journal.(*restoreJournal).record)
	}
	if err := recovery.ConfigureActivation(full.Activation, full.deletion, full.Key, full.Reader); err != nil {
		t.Fatalf("ConfigureActivation() after recovery-only construction = %v", err)
	}
}

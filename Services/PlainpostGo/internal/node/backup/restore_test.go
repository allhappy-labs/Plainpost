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
	"sort"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestRestorePrepareStreamsDatabaseBeforeLexicalAttachments(t *testing.T) {
	manifest := restoreManifest(t, []Entry{restoreEntry("attachments/z", "z"), restoreEntry("attachments/a", "a"), restoreEntry("postgres.dump", "db")})
	source := &restoreSource{manifest: manifest, payload: []byte("dbaz")}
	database := &restoreDatabaseStage{id: "new-db"}
	attachments := &restoreAttachmentStage{id: "new-files"}
	coordinator := newRestoreCoordinatorForTest(t, source, database, attachments)
	prepared, err := coordinator.Prepare(context.Background(), source)
	if err != nil {
		t.Fatalf("Prepare() = %v", err)
	}
	if got := string(database.dump); got != "db" {
		t.Fatalf("database stream = %q, want db", got)
	}
	if got := attachments.names; len(got) != 2 || got[0] != "attachments/a" || got[1] != "attachments/z" {
		t.Fatalf("attachment order = %v", got)
	}
	if err := prepared.Commit(context.Background()); err != nil {
		t.Fatalf("Commit() = %v", err)
	}
}

func TestRestorePrepareRejectsWrongTrustBeforeStaging(t *testing.T) {
	manifest := restoreManifest(t, []Entry{restoreEntry("postgres.dump", "db")})
	manifest.TrustEpoch++
	source := &restoreSource{manifest: manifest, payload: []byte("db")}
	database, attachments := &restoreDatabaseStage{id: "new-db"}, &restoreAttachmentStage{id: "new-files"}
	coordinator := newRestoreCoordinatorForTest(t, source, database, attachments)
	if _, err := coordinator.Prepare(context.Background(), source); !errors.Is(err, ErrRestoreRejected) {
		t.Fatalf("Prepare() = %v, want rejected", err)
	}
	if database.created || attachments.created {
		t.Fatal("identity rejection created a stage")
	}
}

func TestRestorePrepareRejectsOverQuotaAndTooDeepEntriesBeforeStaging(t *testing.T) {
	manifest := restoreManifest(t, []Entry{restoreEntry("postgres.dump", "db")})
	manifest.Entries[0].Size = 3
	source := &restoreSource{manifest: manifest, payload: []byte("dbx")}
	database, attachments := &restoreDatabaseStage{id: "new-db"}, &restoreAttachmentStage{id: "new-files"}
	coordinator := newRestoreCoordinatorForTest(t, source, database, attachments)
	coordinator.MaxPayloadBytes = 2
	if _, err := coordinator.Prepare(context.Background(), source); !errors.Is(err, ErrRestoreRejected) {
		t.Fatalf("quota Prepare() = %v", err)
	}
	if database.created || attachments.created {
		t.Fatal("quota rejection created a stage")
	}

	parts := "attachments"
	for range maxRestoreAttachmentDepth + 1 {
		parts += "/a"
	}
	manifest = restoreManifest(t, []Entry{restoreEntry("postgres.dump", "db"), restoreEntry(parts, "a")})
	source = &restoreSource{manifest: manifest, payload: []byte("dba")}
	database, attachments = &restoreDatabaseStage{id: "new-db"}, &restoreAttachmentStage{id: "new-files"}
	coordinator = newRestoreCoordinatorForTest(t, source, database, attachments)
	if _, err := coordinator.Prepare(context.Background(), source); !errors.Is(err, ErrRestoreRejected) {
		t.Fatalf("depth Prepare() = %v", err)
	}
	if database.created || attachments.created {
		t.Fatal("depth rejection created a stage")
	}
}

func TestRestorePrepareFailureCleansBothStagesWithoutSwitchingReferences(t *testing.T) {
	manifest := restoreManifest(t, []Entry{restoreEntry("postgres.dump", "db"), restoreEntry("attachments/a", "a")})
	source := &restoreSource{manifest: manifest, payload: []byte("dbX")}
	database, attachments := &restoreDatabaseStage{id: "new-db"}, &restoreAttachmentStage{id: "new-files"}
	coordinator := newRestoreCoordinatorForTest(t, source, database, attachments)
	if _, err := coordinator.Prepare(context.Background(), source); err == nil {
		t.Fatal("Prepare() succeeded with attachment digest mismatch")
	}
	if !database.cleaned || !attachments.cleaned {
		t.Fatal("failed staging did not clean both stages")
	}
	if got := coordinator.references.(*restoreReferences).database; got != "old-db" {
		t.Fatalf("database reference = %q", got)
	}
	if got := coordinator.references.(*restoreReferences).attachments; got != "old-files" {
		t.Fatalf("attachment reference = %q", got)
	}
}

func TestRestorePrepareFailureOwnersCleanStagesWithoutSwitchingReferences(t *testing.T) {
	for _, configure := range []struct {
		name     string
		wantStep RestorePrepareStep
		apply    func(*RestoreCoordinator, *restoreDatabaseStage, *restoreAttachmentStage, *restoreSource)
	}{
		{"database-stream", RestorePrepareStepPayloadDatabase, func(_ *RestoreCoordinator, database *restoreDatabaseStage, _ *restoreAttachmentStage, _ *restoreSource) {
			database.restoreErr = errors.New("dump")
			database.restoreUnread = true
		}},
		{"database-client", RestorePrepareStepPayloadDatabaseClient, func(_ *RestoreCoordinator, database *restoreDatabaseStage, _ *restoreAttachmentStage, _ *restoreSource) {
			database.restoreErr = &PostgresRestoreFailure{Step: PostgresRestoreStepClient, cause: errors.New("private client failure")}
		}},
		{"database-connection", RestorePrepareStepPayloadDatabaseConnection, func(_ *RestoreCoordinator, database *restoreDatabaseStage, _ *restoreAttachmentStage, _ *restoreSource) {
			database.restoreErr = &PostgresRestoreFailure{Step: PostgresRestoreStepConnection, cause: errors.New("private connection failure")}
		}},
		{"database-archive-input", RestorePrepareStepPayloadDatabaseArchiveInput, func(_ *RestoreCoordinator, database *restoreDatabaseStage, _ *restoreAttachmentStage, _ *restoreSource) {
			database.restoreErr = &PostgresRestoreFailure{Step: PostgresRestoreStepArchiveInput, cause: errors.New("private archive failure")}
		}},
		{"database-sql-execution", RestorePrepareStepPayloadDatabaseSQLExecution, func(_ *RestoreCoordinator, database *restoreDatabaseStage, _ *restoreAttachmentStage, _ *restoreSource) {
			database.restoreErr = &PostgresRestoreFailure{Step: PostgresRestoreStepSQLExecution, cause: errors.New("private SQL failure")}
		}},
		{"database-process", RestorePrepareStepPayloadDatabaseProcess, func(_ *RestoreCoordinator, database *restoreDatabaseStage, _ *restoreAttachmentStage, _ *restoreSource) {
			database.restoreErr = &PostgresRestoreFailure{Step: PostgresRestoreStepProcess, cause: errors.New("private process failure")}
		}},
		{"database-context", RestorePrepareStepPayloadDatabaseContext, func(_ *RestoreCoordinator, database *restoreDatabaseStage, _ *restoreAttachmentStage, _ *restoreSource) {
			database.restoreErr = &PostgresRestoreFailure{Step: PostgresRestoreStepContext, cause: errors.New("private context failure")}
		}},
		{"attachment-write", RestorePrepareStepPayloadAttachment, func(_ *RestoreCoordinator, _ *restoreDatabaseStage, attachments *restoreAttachmentStage, _ *restoreSource) {
			attachments.writeErr = errors.New("attachment")
		}},
		{"payload-integrity", RestorePrepareStepPayloadIntegrity, func(_ *RestoreCoordinator, _ *restoreDatabaseStage, attachments *restoreAttachmentStage, source *restoreSource) {
			source.payload = []byte("dbX")
			// Let stagePayload, rather than the test owner, observe the
			// canonical digest mismatch.
			attachments.skipDigest = true
		}},
		{"database-validation", RestorePrepareStepDatabaseValidate, func(_ *RestoreCoordinator, database *restoreDatabaseStage, _ *restoreAttachmentStage, _ *restoreSource) {
			database.validateErr = errors.New("ledger")
		}},
		{"attachment-seal", RestorePrepareStepAttachmentsSeal, func(_ *RestoreCoordinator, _ *restoreDatabaseStage, attachments *restoreAttachmentStage, _ *restoreSource) {
			attachments.sealErr = errors.New("seal")
		}},
		{"trailing-payload", RestorePrepareStepPayloadEOF, func(_ *RestoreCoordinator, _ *restoreDatabaseStage, _ *restoreAttachmentStage, source *restoreSource) {
			source.payload = []byte("dbax")
		}},
	} {
		t.Run(configure.name, func(t *testing.T) {
			manifest := restoreManifest(t, []Entry{restoreEntry("postgres.dump", "db"), restoreEntry("attachments/a", "a")})
			source := &restoreSource{manifest: manifest, payload: []byte("dba")}
			database, attachments := &restoreDatabaseStage{id: "new-db"}, &restoreAttachmentStage{id: "new-files"}
			coordinator := newRestoreCoordinatorForTest(t, source, database, attachments)
			configure.apply(coordinator, database, attachments, source)
			if _, err := coordinator.Prepare(context.Background(), source); !errors.Is(err, ErrRestoreRejected) {
				t.Fatalf("Prepare() = %v, want rejected", err)
			} else {
				var failure *RestorePrepareFailure
				if !errors.As(err, &failure) || failure.Step != configure.wantStep {
					t.Fatalf("Prepare() failure step = %v, want %v", failure, configure.wantStep)
				}
			}
			if !database.cleaned || !attachments.cleaned || coordinator.journal.(*restoreJournal).record != nil {
				t.Fatalf("failure did not clean exact stages and journal: database=%t attachment=%t journal=%#v", database.cleaned, attachments.cleaned, coordinator.journal.(*restoreJournal).record)
			}
			refs := coordinator.references.(*restoreReferences)
			if refs.database != "old-db" || refs.attachments != "old-files" {
				t.Fatalf("failure switched active references: %#v", refs)
			}
		})
	}
}

func TestRestorePreparePayloadContextFailureReportsFixedStep(t *testing.T) {
	manifest := restoreManifest(t, []Entry{restoreEntry("postgres.dump", "db")})
	source := &restoreSource{manifest: manifest, payload: []byte("db")}
	database, attachments := &restoreDatabaseStage{id: "new-db"}, &restoreAttachmentStage{id: "new-files"}
	coordinator := newRestoreCoordinatorForTest(t, source, database, attachments)
	ctx, cancel := context.WithCancel(context.Background())
	database.beforeRestore = cancel
	if _, err := coordinator.Prepare(ctx, source); !errors.Is(err, ErrRestoreRejected) {
		t.Fatalf("Prepare() = %v, want rejected", err)
	} else {
		var failure *RestorePrepareFailure
		if !errors.As(err, &failure) || failure.Step != RestorePrepareStepPayloadContext {
			t.Fatalf("Prepare() failure step = %v, want payload-context", failure)
		}
	}
}

func TestRestorePrepareFailureReportsFixedStepWithoutChangingSentinel(t *testing.T) {
	if RestorePrepareStepValid(RestorePrepareStepUnknown) {
		t.Fatal("unknown Prepare step must remain outside the forwarding allowlist")
	}
	if got := normalizeRestorePrepareStep(RestorePrepareStep("private-step")); got != RestorePrepareStepUnknown {
		t.Fatalf("invalid Prepare step = %q, want %q", got, RestorePrepareStepUnknown)
	}
	manifest := restoreManifest(t, []Entry{restoreEntry("postgres.dump", "db")})
	source := &restoreSource{manifest: manifest, payload: []byte("db")}
	database, attachments := &restoreDatabaseStage{id: "new-db", restoreErr: errors.New("private postgres failure")}, &restoreAttachmentStage{id: "new-files"}
	coordinator := newRestoreCoordinatorForTest(t, source, database, attachments)
	_, err := coordinator.Prepare(context.Background(), source)
	if !errors.Is(err, ErrRestoreRejected) {
		t.Fatalf("Prepare() = %v, want rejected", err)
	}
	var failure *RestorePrepareFailure
	if !errors.As(err, &failure) {
		t.Fatalf("Prepare() = %v, want fixed-step failure", err)
	}
	if failure.Step != RestorePrepareStepPayloadDatabase {
		t.Fatalf("Prepare() step = %q, want %q", failure.Step, RestorePrepareStepPayloadDatabase)
	}
}

func TestRestoreCommitFailureReportsFixedStepWithoutChangingSentinel(t *testing.T) {
	manifest := restoreManifest(t, []Entry{restoreEntry("postgres.dump", "db")})
	source := &restoreSource{manifest: manifest, payload: []byte("db")}
	database, attachments := &restoreDatabaseStage{id: "new-db"}, &restoreAttachmentStage{id: "new-files"}
	coordinator := newRestoreCoordinatorForTest(t, source, database, attachments)
	prepared, err := coordinator.Prepare(context.Background(), source)
	if err != nil {
		t.Fatal(err)
	}
	coordinator.failpoint = func(phase RestorePhase) error {
		if phase == RestorePhaseRetiringOld {
			return errors.New("private coordinator failure")
		}
		return nil
	}
	err = prepared.Commit(context.Background())
	if !errors.Is(err, ErrRestoreRecoveryRequired) {
		t.Fatalf("Commit() = %v, want recovery sentinel", err)
	}
	var failure *RestoreCommitFailure
	if !errors.As(err, &failure) {
		t.Fatalf("Commit() = %v, want fixed-step failure", err)
	}
	if failure.Step != RestoreCommitStepRetirement {
		t.Fatalf("Commit() step = %q, want %q", failure.Step, RestoreCommitStepRetirement)
	}
}

func TestRestoreCommitFailureReportsEveryPracticalStep(t *testing.T) {
	cases := []struct {
		name      string
		step      RestoreCommitStep
		configure func(*RestoreCoordinator, *restoreStages, *restoreReferences, *restoreJournal)
	}{
		{name: "journal-intent", step: RestoreCommitStepJournalIntent, configure: func(_ *RestoreCoordinator, _ *restoreStages, _ *restoreReferences, journal *restoreJournal) {
			journal.saveErrPhase = RestorePhaseIntent
		}},
		{name: "verify-current", step: RestoreCommitStepVerifyCurrent, configure: func(_ *RestoreCoordinator, stages *restoreStages, _ *restoreReferences, _ *restoreJournal) {
			stages.verifyErr = errors.New("verify")
		}},
		{name: "database-check", step: RestoreCommitStepDatabaseCheck, configure: func(_ *RestoreCoordinator, _ *restoreStages, refs *restoreReferences, _ *restoreJournal) {
			refs.currentErrOnCall = 2
			refs.currentErr = errors.New("database check")
		}},
		{name: "database-switch", step: RestoreCommitStepDatabaseSwitch, configure: func(_ *RestoreCoordinator, _ *restoreStages, refs *restoreReferences, _ *restoreJournal) {
			refs.databaseSwitchErr = errors.New("database switch")
		}},
		{name: "attachment-check", step: RestoreCommitStepAttachmentCheck, configure: func(_ *RestoreCoordinator, _ *restoreStages, refs *restoreReferences, _ *restoreJournal) {
			refs.currentErrOnCall = 3
			refs.currentErr = errors.New("attachment check")
		}},
		{name: "attachment-switch", step: RestoreCommitStepAttachmentSwitch, configure: func(_ *RestoreCoordinator, _ *restoreStages, refs *restoreReferences, _ *restoreJournal) {
			refs.attachmentSwitchErr = errors.New("attachment switch")
		}},
		{name: "activation", step: RestoreCommitStepActivation, configure: func(coordinator *RestoreCoordinator, stages *restoreStages, _ *restoreReferences, _ *restoreJournal) {
			coordinator.Stages = &restoreActivationStages{restoreStages: stages, verifyInitialErr: errors.New("not active"), activationErr: errors.New("activation")}
		}},
		{name: "active-verification", step: RestoreCommitStepActiveVerification, configure: func(coordinator *RestoreCoordinator, stages *restoreStages, _ *restoreReferences, _ *restoreJournal) {
			coordinator.Stages = &restoreActivationStages{restoreStages: stages, verifyActiveErr: errors.New("active verification")}
		}},
		{name: "retirement", step: RestoreCommitStepRetirement, configure: func(coordinator *RestoreCoordinator, _ *restoreStages, _ *restoreReferences, _ *restoreJournal) {
			coordinator.failpoint = func(phase RestorePhase) error {
				if phase == RestorePhaseRetiringOld {
					return errors.New("retirement")
				}
				return nil
			}
		}},
		{name: "committed-journal", step: RestoreCommitStepCommittedJournal, configure: func(_ *RestoreCoordinator, _ *restoreStages, _ *restoreReferences, journal *restoreJournal) {
			journal.clearErr = errors.New("journal clear")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			manifest := restoreManifest(t, []Entry{restoreEntry("postgres.dump", "db")})
			source := &restoreSource{manifest: manifest, payload: []byte("db")}
			database, attachments := &restoreDatabaseStage{id: "new-db"}, &restoreAttachmentStage{id: "new-files"}
			coordinator := newRestoreCoordinatorForTest(t, source, database, attachments)
			stages := coordinator.Stages.(*restoreStages)
			refs := coordinator.references.(*restoreReferences)
			journal := coordinator.journal.(*restoreJournal)
			tc.configure(coordinator, stages, refs, journal)
			prepared, err := coordinator.Prepare(context.Background(), source)
			if err != nil {
				t.Fatalf("Prepare() = %v", err)
			}
			err = prepared.Commit(context.Background())
			if !errors.Is(err, ErrRestoreRecoveryRequired) {
				t.Fatalf("Commit() = %v, want recovery sentinel", err)
			}
			var failure *RestoreCommitFailure
			if !errors.As(err, &failure) {
				t.Fatalf("Commit() = %v, want fixed-step failure", err)
			}
			if failure.Step != tc.step {
				t.Fatalf("Commit() step = %q, want %q", failure.Step, tc.step)
			}
		})
	}
}

func TestRestoreReaderCloseFailureCleansStagesAndKeepsReferences(t *testing.T) {
	manifest := restoreManifest(t, []Entry{restoreEntry("postgres.dump", "db")})
	source := &restoreSource{manifest: manifest, payload: []byte("db")}
	database, attachments := &restoreDatabaseStage{id: "new-db"}, &restoreAttachmentStage{id: "new-files"}
	coordinator := newRestoreCoordinatorForTest(t, source, database, attachments)
	coordinator.Reader = restoreReaderOpener{source: source, closeErr: errors.New("close")}
	if _, err := coordinator.Prepare(context.Background(), source); !errors.Is(err, ErrRestoreRejected) {
		t.Fatalf("Prepare() = %v, want rejected", err)
	}
	if !database.cleaned || !attachments.cleaned || coordinator.journal.(*restoreJournal).record != nil {
		t.Fatal("reader-close failure did not clean stages and journal")
	}
}

func TestRestoreCancellationAtPrePlanAndPreparedTransitionIsFailClosed(t *testing.T) {
	for _, phase := range []string{"pre-plan", "prepared"} {
		t.Run(phase, func(t *testing.T) {
			manifest := restoreManifest(t, []Entry{restoreEntry("postgres.dump", "db")})
			source := &restoreSource{manifest: manifest, payload: []byte("db")}
			database, attachments := &restoreDatabaseStage{id: "new-db"}, &restoreAttachmentStage{id: "new-files"}
			coordinator := newRestoreCoordinatorForTest(t, source, database, attachments)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if phase == "pre-plan" {
				cancel()
			} else {
				coordinator.failpoint = func(actual RestorePhase) error {
					if actual == RestorePhasePrepared {
						cancel()
					}
					return nil
				}
			}
			if _, err := coordinator.Prepare(ctx, source); !errors.Is(err, ErrRestoreRejected) && !errors.Is(err, ErrRestoreRecoveryRequired) {
				t.Fatalf("Prepare() = %v", err)
			}
			if phase == "pre-plan" {
				if database.created || attachments.created || coordinator.journal.(*restoreJournal).record != nil {
					t.Fatal("pre-plan cancellation created state")
				}
				refs := coordinator.references.(*restoreReferences)
				if refs.database != "old-db" || refs.attachments != "old-files" {
					t.Fatal("pre-plan cancellation switched references")
				}
			}
		})
	}
}

func TestRestorePrepareCancellationMatrixCleansExactStages(t *testing.T) {
	for _, phase := range []string{"staging", "create_database", "restore", "create_attachments", "write", "validate", "seal", "prepared"} {
		t.Run(phase, func(t *testing.T) {
			manifest := restoreManifest(t, []Entry{restoreEntry("postgres.dump", "db"), restoreEntry("attachments/a", "a")})
			source := &restoreSource{manifest: manifest, payload: []byte("dba")}
			database, attachments := &restoreDatabaseStage{id: "new-db"}, &restoreAttachmentStage{id: "new-files"}
			coordinator := newRestoreCoordinatorForTest(t, source, database, attachments)
			stages := coordinator.Stages.(*restoreStages)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch phase {
			case "staging", "prepared":
				coordinator.failpoint = func(actual RestorePhase) error {
					if string(actual) == phase {
						cancel()
					}
					return nil
				}
			case "create_database":
				database.beforeCreate = cancel
			case "restore":
				database.beforeRestore = cancel
			case "create_attachments":
				stages.beforeAttachments = cancel
			case "write":
				attachments.beforeWrite = cancel
			case "validate":
				database.beforeValidate = cancel
			case "seal":
				attachments.beforeSeal = cancel
			}
			if _, err := coordinator.Prepare(ctx, source); !errors.Is(err, ErrRestoreRejected) {
				t.Fatalf("Prepare() = %v", err)
			}
			if !database.cleaned || !attachments.cleaned || coordinator.journal.(*restoreJournal).record != nil {
				t.Fatal("cleanable cancellation did not clean exact stages and journal")
			}
			refs := coordinator.references.(*restoreReferences)
			if refs.database != "old-db" || refs.attachments != "old-files" {
				t.Fatal("cancellation switched active references")
			}
		})
	}
}

func TestRestoreCancellationCleanupFailurePreservesJournal(t *testing.T) {
	manifest := restoreManifest(t, []Entry{restoreEntry("postgres.dump", "db")})
	source := &restoreSource{manifest: manifest, payload: []byte("db")}
	database, attachments := &restoreDatabaseStage{id: "new-db"}, &restoreAttachmentStage{id: "new-files"}
	coordinator := newRestoreCoordinatorForTest(t, source, database, attachments)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	database.beforeRestore = cancel
	coordinator.Stages.(*restoreStages).cleanupErr = errors.New("cleanup")
	if _, err := coordinator.Prepare(ctx, source); !errors.Is(err, ErrRestoreRecoveryRequired) {
		t.Fatalf("Prepare() = %v", err)
	}
	if !database.cleaned || !attachments.cleaned {
		t.Fatal("uncertain cancellation did not attempt both cleanups")
	}
	if coordinator.journal.(*restoreJournal).record == nil {
		t.Fatal("uncertain cancellation cleared recovery journal")
	}
	refs := coordinator.references.(*restoreReferences)
	if refs.database != "old-db" || refs.attachments != "old-files" {
		t.Fatal("uncertain cancellation switched references")
	}
}

func TestRestoreCommitRechecksDeletionImmediatelyBeforeReferenceSwitch(t *testing.T) {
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
	if coordinator.references.(*restoreReferences).database != "old-db" || coordinator.references.(*restoreReferences).attachments != "old-files" {
		t.Fatal("deletion conflict switched references")
	}
}

func TestRestorePrepareDeletionBeforePreparedTransitionCleansStages(t *testing.T) {
	manifest := restoreManifest(t, []Entry{restoreEntry("postgres.dump", "db")})
	source := &restoreSource{manifest: manifest, payload: []byte("db")}
	database, attachments := &restoreDatabaseStage{id: "new-db"}, &restoreAttachmentStage{id: "new-files"}
	coordinator := newRestoreCoordinatorForTest(t, source, database, attachments)
	coordinator.deletion.(*restoreDeletion).pendingOnCall = 2
	if _, err := coordinator.Prepare(context.Background(), source); !errors.Is(err, ErrRestoreBlockedByDeletion) {
		t.Fatalf("Prepare() = %v", err)
	}
	if !database.cleaned || !attachments.cleaned || coordinator.journal.(*restoreJournal).record != nil {
		t.Fatal("deletion did not clean staged restore")
	}
	refs := coordinator.references.(*restoreReferences)
	if refs.database != "old-db" || refs.attachments != "old-files" {
		t.Fatal("deletion switched active references")
	}
}

func TestRestoreRecoveryResumesJournaledDatabaseSwitchIdempotently(t *testing.T) {
	manifest := restoreManifest(t, []Entry{restoreEntry("postgres.dump", "db")})
	source := &restoreSource{manifest: manifest, payload: []byte("db")}
	database, attachments := &restoreDatabaseStage{id: "new-db"}, &restoreAttachmentStage{id: "new-files"}
	coordinator := newRestoreCoordinatorForTest(t, source, database, attachments)
	prepared, err := coordinator.Prepare(context.Background(), source)
	if err != nil {
		t.Fatal(err)
	}
	coordinator.failpoint = func(phase RestorePhase) error {
		if phase == RestorePhaseDatabaseSwitched {
			return errors.New("crash")
		}
		return nil
	}
	if err := prepared.Commit(context.Background()); !errors.Is(err, ErrRestoreRecoveryRequired) {
		t.Fatalf("Commit() = %v", err)
	}
	if coordinator.references.(*restoreReferences).database != "new-db" || coordinator.references.(*restoreReferences).attachments != "old-files" {
		t.Fatal("unexpected crash reference state")
	}
	coordinator.failpoint = nil
	if err := coordinator.RecoverBeforeReady(context.Background()); err != nil {
		t.Fatalf("RecoverBeforeReady() = %v", err)
	}
	if coordinator.references.(*restoreReferences).database != "new-db" || coordinator.references.(*restoreReferences).attachments != "new-files" {
		t.Fatal("recovery did not complete reference switch")
	}
	if coordinator.journal.(*restoreJournal).record != nil {
		t.Fatal("completed recovery retained journal")
	}
}

func TestRestoreConcurrentPrepareFailsClosedWithoutWaiting(t *testing.T) {
	manifest := restoreManifest(t, []Entry{restoreEntry("postgres.dump", "db")})
	source := &restoreSource{manifest: manifest, payload: []byte("db")}
	database, attachments := &restoreDatabaseStage{id: "new-db"}, &restoreAttachmentStage{id: "new-files"}
	coordinator := newRestoreCoordinatorForTest(t, source, database, attachments)
	started, release := make(chan struct{}), make(chan struct{})
	database.beforeRestore = func() { close(started); <-release }
	first := make(chan error, 1)
	go func() {
		prepared, err := coordinator.Prepare(context.Background(), source)
		if err == nil {
			err = prepared.Abort(context.Background())
		}
		first <- err
	}()
	<-started
	done := make(chan error, 1)
	go func() {
		_, err := coordinator.Prepare(context.Background(), source)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, ErrRestoreRejected) {
			t.Fatalf("contended Prepare() = %v, want rejected", err)
		}
	case <-time.After(time.Second):
		t.Fatal("contended Prepare waited behind active operation")
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatalf("active Prepare() = %v", err)
	}
}

func TestRestoreConcurrentCommitAbortAndRecoverFailClosedWithoutWaiting(t *testing.T) {
	manifest := restoreManifest(t, []Entry{restoreEntry("postgres.dump", "db")})
	source := &restoreSource{manifest: manifest, payload: []byte("db")}
	database, attachments := &restoreDatabaseStage{id: "new-db"}, &restoreAttachmentStage{id: "new-files"}
	coordinator := newRestoreCoordinatorForTest(t, source, database, attachments)
	prepared, err := coordinator.Prepare(context.Background(), source)
	if err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	coordinator.references.(*restoreReferences).beforeDatabase = func() { close(started); <-release }
	commit := make(chan error, 1)
	go func() { commit <- prepared.Commit(context.Background()) }()
	<-started
	for _, call := range []func(context.Context) error{prepared.Abort, coordinator.RecoverBeforeReady} {
		done := make(chan error, 1)
		go func(call func(context.Context) error) { done <- call(context.Background()) }(call)
		select {
		case err := <-done:
			if !errors.Is(err, ErrRestoreRecoveryRequired) {
				t.Fatalf("contended operation = %v, want recovery-required", err)
			}
		case <-time.After(time.Second):
			t.Fatal("contended restore operation waited behind active commit")
		}
	}
	close(release)
	if err := <-commit; err != nil {
		t.Fatalf("Commit() = %v", err)
	}
}

func TestRestoreDeletionBeforeAttachmentSwitchLeavesSecondReferenceOld(t *testing.T) {
	manifest := restoreManifest(t, []Entry{restoreEntry("postgres.dump", "db")})
	source := &restoreSource{manifest: manifest, payload: []byte("db")}
	database, attachments := &restoreDatabaseStage{id: "new-db"}, &restoreAttachmentStage{id: "new-files"}
	coordinator := newRestoreCoordinatorForTest(t, source, database, attachments)
	prepared, err := coordinator.Prepare(context.Background(), source)
	if err != nil {
		t.Fatal(err)
	}
	coordinator.deletion.(*restoreDeletion).pendingOnCall = 4
	if err := prepared.Commit(context.Background()); !errors.Is(err, ErrRestoreRecoveryRequired) {
		t.Fatalf("Commit() = %v", err)
	}
	refs := coordinator.references.(*restoreReferences)
	if refs.database != "new-db" || refs.attachments != "old-files" {
		t.Fatalf("deletion edge references = %#v, want only authorized database switch", refs)
	}
}

type restoreSource struct {
	manifest Manifest
	payload  []byte
}

func (s *restoreSource) Open(context.Context, [32]byte) (*Reader, Manifest, error) {
	return nil, Manifest{}, errors.New("test source must use reader factory")
}

// restoreReaderFactory is deliberately test-only: production Source authenticates with Open.
func (s *restoreSource) reader() io.ReadCloser { return io.NopCloser(bytes.NewReader(s.payload)) }
func (s *restoreSource) Identity() [32]byte    { return sha256.Sum256(s.payload) }

type restoreDatabaseStage struct {
	id               string
	dump             []byte
	created, cleaned bool
	beforeCreate     func()
	beforeRestore    func()
	beforeValidate   func()
	restoreErr       error
	restoreUnread    bool
	validateErr      error
}

func (s *restoreDatabaseStage) ID() string { return s.id }
func (s *restoreDatabaseStage) Restore(_ context.Context, source io.Reader) error {
	if s.beforeRestore != nil {
		s.beforeRestore()
	}
	if s.restoreUnread {
		_, _ = source.Read(make([]byte, 1))
		return s.restoreErr
	}
	s.dump, _ = io.ReadAll(source)
	return s.restoreErr
}
func (s *restoreDatabaseStage) Validate(context.Context, SchemaAuthority) error {
	if s.beforeValidate != nil {
		s.beforeValidate()
	}
	return s.validateErr
}
func (s *restoreDatabaseStage) Cleanup(context.Context) error { s.cleaned = true; return nil }

type restoreAttachmentStage struct {
	id               string
	names            []string
	created, cleaned bool
	writeErr         error
	skipDigest       bool
	sealErr          error
	beforeWrite      func()
	beforeSeal       func()
}

func (s *restoreAttachmentStage) ID() string { return s.id }
func (s *restoreAttachmentStage) Write(_ context.Context, entry Entry, source io.Reader) error {
	if s.beforeWrite != nil {
		s.beforeWrite()
	}
	value, _ := io.ReadAll(source)
	if !s.skipDigest && sha256.Sum256(value) != entry.SHA256 {
		return errors.New("digest")
	}
	s.names = append(s.names, entry.Name)
	return s.writeErr
}
func (s *restoreAttachmentStage) Seal(context.Context) ([32]byte, error) {
	if s.beforeSeal != nil {
		s.beforeSeal()
	}
	return [32]byte{1}, s.sealErr
}
func (s *restoreAttachmentStage) Cleanup(context.Context) error { s.cleaned = true; return nil }

type restoreStages struct {
	database                                        *restoreDatabaseStage
	attachments                                     *restoreAttachmentStage
	planErr, databaseErr, attachmentErr, cleanupErr error
	verifyErr                                       error
	beforeAttachments                               func()
	verifiedAuthority                               SchemaAuthority
}

type restoreActivationStages struct {
	*restoreStages
	activationErr    error
	verifyCalls      int
	verifyInitialErr error
	verifyActiveErr  error
}

func (s *restoreActivationStages) Activate(context.Context, ActiveReferences) error {
	return s.activationErr
}

func (s *restoreActivationStages) VerifyActive(context.Context, ActiveReferences, SchemaAuthority) error {
	s.verifyCalls++
	if s.verifyCalls == 1 && s.verifyInitialErr != nil {
		return s.verifyInitialErr
	}
	if s.verifyCalls > 1 {
		return s.verifyActiveErr
	}
	return nil
}

func (s *restoreStages) Plan(context.Context) (StagePlan, error) {
	if s.planErr != nil {
		return StagePlan{}, s.planErr
	}
	return StagePlan{Database: s.database.id, Attachments: s.attachments.id}, nil
}
func (s *restoreStages) CreateDatabase(_ context.Context, id string) (DatabaseStage, error) {
	if s.database.beforeCreate != nil {
		s.database.beforeCreate()
	}
	if s.databaseErr != nil {
		return nil, s.databaseErr
	}
	if id != s.database.id {
		return nil, errors.New("unexpected database plan")
	}
	s.database.created = true
	return s.database, nil
}
func (s *restoreStages) CreateAttachments(_ context.Context, id string) (AttachmentStage, error) {
	if s.beforeAttachments != nil {
		s.beforeAttachments()
	}
	if s.attachmentErr != nil {
		return nil, s.attachmentErr
	}
	if id != s.attachments.id {
		return nil, errors.New("unexpected attachment plan")
	}
	s.attachments.created = true
	return s.attachments, nil
}
func (s *restoreStages) Verify(_ context.Context, _ RestoreRecord, authority SchemaAuthority) error {
	s.verifiedAuthority = authority
	return s.verifyErr
}
func (s *restoreStages) Cleanup(ctx context.Context, _ RestoreRecord) error {
	return errors.Join(s.attachments.Cleanup(ctx), s.database.Cleanup(ctx), s.cleanupErr)
}

type restoreReferences struct {
	database, attachments string
	beforeDatabase        func()
	currentCalls          int
	currentErrOnCall      int
	currentErr            error
	databaseSwitchErr     error
	attachmentSwitchErr   error
}

func (r *restoreReferences) Current(context.Context) (ActiveReferences, error) {
	r.currentCalls++
	if r.currentErrOnCall == r.currentCalls {
		return ActiveReferences{}, r.currentErr
	}
	return ActiveReferences{Database: r.database, Attachments: r.attachments}, nil
}
func (r *restoreReferences) SwitchDatabase(_ context.Context, id string) error {
	if r.databaseSwitchErr != nil {
		return r.databaseSwitchErr
	}
	if r.beforeDatabase != nil {
		r.beforeDatabase()
	}
	r.database = id
	return nil
}
func (r *restoreReferences) SwitchAttachments(_ context.Context, id string) error {
	if r.attachmentSwitchErr != nil {
		return r.attachmentSwitchErr
	}
	r.attachments = id
	return nil
}

type restoreJournal struct {
	record       *RestoreRecord
	saveErr      error
	saveErrPhase RestorePhase
	clearErr     error
}

func (j *restoreJournal) Load(context.Context) (*RestoreRecord, error) { return j.record, nil }
func (j *restoreJournal) Save(_ context.Context, value RestoreRecord) error {
	if j.saveErr != nil {
		return j.saveErr
	}
	if j.saveErrPhase != "" && value.Phase == j.saveErrPhase {
		return errors.New("save")
	}
	copy := value
	j.record = &copy
	return nil
}
func (j *restoreJournal) Clear(context.Context) error {
	if j.clearErr != nil {
		return j.clearErr
	}
	j.record = nil
	return nil
}

type restoreDeletion struct {
	calls, pendingOnCall int
	err                  error
}

func (d *restoreDeletion) Check(context.Context) (bool, error) {
	d.calls++
	if d.err != nil {
		return false, d.err
	}
	return d.calls == d.pendingOnCall, nil
}

func newRestoreCoordinatorForTest(t *testing.T, source *restoreSource, database *restoreDatabaseStage, attachments *restoreAttachmentStage) *RestoreCoordinator {
	t.Helper()
	activation := ActivationIdentity{AccountID: identity.AccountID{1}, NodeID: identity.DeviceID{2}, TrustEpoch: 7, TrustCommitDigest: [32]byte{3}, NodeSchemaVersion: 15}
	authority := SchemaAuthority{Version: 15, Entries: make([]Migration, 15)}
	for index := range authority.Entries {
		authority.Entries[index] = Migration{Version: uint32(index + 1), Name: "test", Checksum: [32]byte{byte(index + 1)}}
	}
	return &RestoreCoordinator{Key: restoreKey{}, Activation: activation, PostgreSQLMajor: SupportedPostgreSQLMajor, MaxPayloadBytes: 1 << 20, Authority: authority, Reader: restoreReaderOpener{source: source}, Stages: &restoreStages{database: database, attachments: attachments}, references: &restoreReferences{database: "old-db", attachments: "old-files"}, journal: &restoreJournal{}, deletion: &restoreDeletion{}}
}

func TestNewOfflineRestoreCoordinatorRejectsMissingDeletionEvidence(t *testing.T) {
	activation := ActivationIdentity{AccountID: identity.AccountID{1}, NodeID: identity.DeviceID{2}, TrustEpoch: 7, TrustCommitDigest: [32]byte{3}, NodeSchemaVersion: 1}
	authority := SchemaAuthority{Version: 1, Entries: []Migration{{Version: 1, Name: "test", Checksum: [32]byte{1}}}}
	coordinator, err := NewOfflineRestoreCoordinator(OfflineRestoreCoordinatorDependencies{
		Key: restoreKey{}, Activation: activation, PostgreSQLMajor: SupportedPostgreSQLMajor, MaxPayloadBytes: 1 << 20,
		Authority: authority, Reader: restoreReaderOpener{}, Stages: &restoreStages{},
		References: &restoreReferences{}, Journal: &restoreJournal{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := coordinator.checkDeletion(context.Background()); !errors.Is(err, ErrRestoreBlockedByDeletion) {
		t.Fatalf("offline deletion gate = %v, want blocked", err)
	}
}

func TestRestoreConstructorsEnforceSupportedPostgreSQLMajor(t *testing.T) {
	activation := ActivationIdentity{AccountID: identity.AccountID{1}, NodeID: identity.DeviceID{2}, TrustEpoch: 7, TrustCommitDigest: [32]byte{3}, NodeSchemaVersion: 1}
	authority := SchemaAuthority{Version: 1, Entries: []Migration{{Version: 1, Name: "test", Checksum: [32]byte{1}}}}
	for _, major := range []uint16{17, SupportedPostgreSQLMajor, 19} {
		t.Run(fmt.Sprintf("major-%d", major), func(t *testing.T) {
			deps := RestoreCoordinatorDependencies{
				Key: restoreKey{}, Activation: activation, PostgreSQLMajor: major, MaxPayloadBytes: 1 << 20,
				Authority: authority, Reader: restoreReaderOpener{}, Stages: &restoreStages{},
				References: &restoreReferences{}, Journal: &restoreJournal{}, Deletion: &restoreDeletion{},
			}
			_, restoreErr := NewRestoreCoordinator(deps)
			_, recoveryErr := NewRecoveryCoordinator(deps)
			offlineErr := func() error {
				_, err := NewOfflineRestoreCoordinator(OfflineRestoreCoordinatorDependencies{
					Key: deps.Key, Activation: deps.Activation, PostgreSQLMajor: major, MaxPayloadBytes: deps.MaxPayloadBytes,
					Authority: deps.Authority, Reader: deps.Reader, Stages: deps.Stages, References: deps.References, Journal: deps.Journal,
				})
				return err
			}()
			if major == SupportedPostgreSQLMajor {
				if restoreErr != nil || recoveryErr != nil || offlineErr != nil {
					t.Fatalf("supported major rejected: restore=%v recovery=%v offline=%v", restoreErr, recoveryErr, offlineErr)
				}
				return
			}
			if restoreErr == nil || recoveryErr == nil || offlineErr == nil {
				t.Fatalf("unsupported major accepted: restore=%v recovery=%v offline=%v", restoreErr, recoveryErr, offlineErr)
			}
		})
	}
}

func TestFileOfflineDeletionEvidenceRequiresFreshAuthenticatedCleanReceipt(t *testing.T) {
	activation := ActivationIdentity{AccountID: identity.AccountID{1}, NodeID: identity.DeviceID{2}}
	path := filepath.Join(t.TempDir(), "attestation")
	evidence, err := NewFileOfflineDeletionEvidence(path, [32]byte{9})
	if err != nil {
		t.Fatal(err)
	}
	if err := evidence.SaveClean(context.Background(), activation, time.Hour); err != nil {
		t.Fatalf("SaveClean() = %v", err)
	}
	if err := evidence.Verify(context.Background(), activation); err != nil {
		t.Fatalf("Verify() = %v", err)
	}
	value, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	value[len(value)-2] ^= 1
	if err := os.WriteFile(path, value, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := evidence.Verify(context.Background(), activation); !errors.Is(err, ErrRestoreBlockedByDeletion) {
		t.Fatalf("tampered Verify() = %v, want blocked", err)
	}
}

func TestFileOfflineDeletionEvidenceRejectsWrongActivationAndStaleReceipt(t *testing.T) {
	activation := ActivationIdentity{AccountID: identity.AccountID{1}, NodeID: identity.DeviceID{2}}
	evidence, err := NewFileOfflineDeletionEvidence(filepath.Join(t.TempDir(), "attestation"), [32]byte{9})
	if err != nil {
		t.Fatal(err)
	}
	if err := evidence.SaveClean(context.Background(), activation, time.Nanosecond); err != nil {
		t.Fatalf("SaveClean() = %v", err)
	}
	if err := evidence.Verify(context.Background(), ActivationIdentity{AccountID: identity.AccountID{3}, NodeID: activation.NodeID}); !errors.Is(err, ErrRestoreBlockedByDeletion) {
		t.Fatalf("wrong activation Verify() = %v, want blocked", err)
	}
	time.Sleep(2 * time.Millisecond)
	if err := evidence.Verify(context.Background(), activation); !errors.Is(err, ErrRestoreBlockedByDeletion) {
		t.Fatalf("stale Verify() = %v, want blocked", err)
	}
}

type restoreKey struct{}

func (restoreKey) Key(context.Context) ([32]byte, error) { return [32]byte{9}, nil }

type restoreReaderOpener struct {
	source   *restoreSource
	closeErr error
}

func (o restoreReaderOpener) Open(_ context.Context, source Source, _ [32]byte) (PayloadReader, Manifest, [32]byte, error) {
	if source != o.source {
		return nil, Manifest{}, [32]byte{}, errors.New("wrong source")
	}
	return closeErrorPayloadReader{PayloadReader: o.source.reader(), err: o.closeErr}, o.source.manifest, o.source.Identity(), nil
}

type closeErrorPayloadReader struct {
	PayloadReader
	err error
}

func (reader closeErrorPayloadReader) Close() error {
	if reader.err != nil {
		_ = reader.PayloadReader.Close()
		return reader.err
	}
	return reader.PayloadReader.Close()
}
func restoreManifest(t *testing.T, entries []Entry) Manifest {
	t.Helper()
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	return Manifest{AccountID: identity.AccountID{1}, NodeID: identity.DeviceID{2}, TrustEpoch: 7, TrustCommitDigest: [32]byte{3}, NodeSchemaVersion: 15, PostgreSQLMajor: SupportedPostgreSQLMajor, CreatedAt: time.Unix(0, 0).UTC(), Entries: entries}
}
func restoreEntry(name, body string) Entry {
	return Entry{Name: name, Size: uint64(len(body)), Mode: 0o600, SHA256: sha256.Sum256([]byte(body))}
}

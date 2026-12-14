package backup

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestClassifyBackupFailureCoversClosedStageVocabulary(t *testing.T) {
	stages := []FailureStage{
		FailureStageObligationReserve,
		FailureStageQuiesce,
		FailureStageKey,
		FailureStageStagingCleanupContainerCreate,
		FailureStagePostgresDump,
		FailureStageAttachments,
		FailureStageManifestFinalize,
		FailureStagePublication,
		FailureStageObligationComplete,
	}
	for _, stage := range stages {
		t.Run(string(stage), func(t *testing.T) {
			cause := errors.New("private backup failure")
			wrapped := &backupFailure{stage: stage, err: cause}
			if got := ClassifyBackupFailure(wrapped); got != stage {
				t.Fatalf("classified stage = %q, want %q", got, stage)
			}
			if !errors.Is(wrapped, cause) {
				t.Fatal("stage wrapper did not preserve errors.Is")
			}
		})
	}
}

func TestClassifyBackupFailureUsesUnknownForUnclassifiedErrors(t *testing.T) {
	if got := ClassifyBackupFailure(errors.New("private failure")); got != FailureStageUnknown {
		t.Fatalf("unclassified stage = %q, want %q", got, FailureStageUnknown)
	}
	if got := ClassifyBackupFailure(&backupFailure{stage: FailureStage("secret-stage"), err: errors.New("private failure")}); got != FailureStageUnknown {
		t.Fatalf("invalid stage = %q, want %q", got, FailureStageUnknown)
	}
}

func TestSanitizedBackupFailureKeepsOnlyStageAndGenericError(t *testing.T) {
	cause := errors.New("pg_dump url=postgres://user:secret@example.test/db path=/private/secrets/db")
	err := SanitizeBackupFailure(FailureStagePostgresDump)
	if got := ClassifyBackupFailure(err); got != FailureStagePostgresDump {
		t.Fatalf("sanitized stage = %q, want %q", got, FailureStagePostgresDump)
	}
	if err.Error() != "backup operation unavailable" {
		t.Fatalf("sanitized error = %q", err)
	}
	if errors.Is(err, cause) {
		t.Fatal("sanitized error unexpectedly unwraps a sensitive cause")
	}
}

func TestCoordinatorBackupClassifiesOperationalStages(t *testing.T) {
	cases := []struct {
		name  string
		stage FailureStage
		build func(*testing.T, error) CoordinatorDependencies
	}{
		{name: "obligation-reserve", stage: FailureStageObligationReserve, build: func(_ *testing.T, cause error) CoordinatorDependencies {
			return CoordinatorDependencies{ExternalCopies: diagnosticExternalCopies{reserveErr: cause}}
		}},
		{name: "quiesce", stage: FailureStageQuiesce, build: func(_ *testing.T, cause error) CoordinatorDependencies {
			return CoordinatorDependencies{Quiescer: diagnosticQuiescer{err: cause}}
		}},
		{name: "key", stage: FailureStageKey, build: func(_ *testing.T, cause error) CoordinatorDependencies {
			return CoordinatorDependencies{Key: keyFuncForDiagnostic(func(context.Context) ([32]byte, error) { return [32]byte{}, cause })}
		}},
		{name: "staging-cleanup-container-create", stage: FailureStageStagingCleanupContainerCreate, build: func(_ *testing.T, cause error) CoordinatorDependencies {
			return CoordinatorDependencies{containerFactory: func(string, [32]byte, Manifest) (containerWriter, error) { return nil, cause }}
		}},
		{name: "postgres-dump", stage: FailureStagePostgresDump, build: func(_ *testing.T, cause error) CoordinatorDependencies {
			return CoordinatorDependencies{Dump: dumpFuncForDiagnostic(func(context.Context, io.Writer) error { return cause })}
		}},
		{name: "attachments", stage: FailureStageAttachments, build: func(_ *testing.T, cause error) CoordinatorDependencies {
			return CoordinatorDependencies{Attachments: snapshotFuncForDiagnostic(func(context.Context, io.Writer) ([]Entry, error) { return nil, cause })}
		}},
		{name: "manifest-finalize", stage: FailureStageManifestFinalize, build: func(_ *testing.T, _ error) CoordinatorDependencies {
			return CoordinatorDependencies{Attachments: snapshotFuncForDiagnostic(func(context.Context, io.Writer) ([]Entry, error) {
				entry := entryFor("attachments/duplicate", "payload")
				return []Entry{entry, entry}, nil
			})}
		}},
		{name: "publication", stage: FailureStagePublication, build: func(_ *testing.T, _ error) CoordinatorDependencies {
			return CoordinatorDependencies{containerFactory: func(string, [32]byte, Manifest) (containerWriter, error) { return &uncertainContainer{}, nil }}
		}},
		{name: "obligation-complete", stage: FailureStageObligationComplete, build: func(_ *testing.T, cause error) CoordinatorDependencies {
			return CoordinatorDependencies{ExternalCopies: diagnosticExternalCopies{completeErr: cause}}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cause := errors.New("diagnostic cause")
			dependencies := diagnosticCoordinatorDependencies(t)
			override := tc.build(t, cause)
			if override.Quiescer != nil {
				dependencies.Quiescer = override.Quiescer
			}
			if override.Dump != nil {
				dependencies.Dump = override.Dump
			}
			if override.Attachments != nil {
				dependencies.Attachments = override.Attachments
			}
			if override.Key != nil {
				dependencies.Key = override.Key
			}
			if override.ExternalCopies != nil {
				dependencies.ExternalCopies = override.ExternalCopies
			}
			if override.containerFactory != nil {
				dependencies.containerFactory = override.containerFactory
			}
			coordinator, err := NewCoordinator(dependencies)
			if err != nil {
				t.Fatal(err)
			}
			_, err = coordinator.Backup(context.Background(), PathDestination(filepath.Join(t.TempDir(), "backup.ppb")))
			if err == nil {
				t.Fatal("backup unexpectedly succeeded")
			}
			if got := ClassifyBackupFailure(err); got != tc.stage {
				t.Fatalf("classified stage = %q, want %q (error %v)", got, tc.stage, err)
			}
			if tc.name != "manifest-finalize" && tc.name != "publication" && !errors.Is(err, cause) {
				t.Fatal("classified error did not preserve its cause")
			}
		})
	}
}

func diagnosticCoordinatorDependencies(t *testing.T) CoordinatorDependencies {
	return CoordinatorDependencies{
		Quiescer: &recordingQuiescer{},
		Dump: dumpFunc(func(_ context.Context, writer io.Writer) error {
			_, err := io.WriteString(writer, "database")
			return err
		}),
		Attachments: snapshotFunc(func(context.Context, io.Writer) ([]Entry, error) { return nil, nil }),
		Activation:  testActivation(t),
		Key:         keyFunc(func(context.Context) ([32]byte, error) { return testKey(), nil }),
	}
}

type keyFuncForDiagnostic func(context.Context) ([32]byte, error)

func (fn keyFuncForDiagnostic) Key(ctx context.Context) ([32]byte, error) { return fn(ctx) }

type dumpFuncForDiagnostic func(context.Context, io.Writer) error

func (fn dumpFuncForDiagnostic) Dump(ctx context.Context, writer io.Writer) error {
	return fn(ctx, writer)
}

type snapshotFuncForDiagnostic func(context.Context, io.Writer) ([]Entry, error)

func (fn snapshotFuncForDiagnostic) WriteTo(ctx context.Context, writer io.Writer) ([]Entry, error) {
	return fn(ctx, writer)
}

type diagnosticQuiescer struct{ err error }

func (quiescer diagnosticQuiescer) Quiesce(context.Context) (func(), error) {
	return func() {}, quiescer.err
}

type diagnosticExternalCopies struct {
	reserveErr  error
	completeErr error
}

func (copies diagnosticExternalCopies) ReserveBackup(context.Context, identity.AccountID) (ExternalCopyReservation, error) {
	if copies.reserveErr != nil {
		return ExternalCopyReservation{}, copies.reserveErr
	}
	return ExternalCopyReservation{Revision: 1, ID: [16]byte{1}}, nil
}

func (copies diagnosticExternalCopies) CompleteBackup(context.Context, identity.AccountID, ExternalCopyReservation, Receipt) error {
	return copies.completeErr
}

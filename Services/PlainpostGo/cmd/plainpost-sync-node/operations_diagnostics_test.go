package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/backup"
)

func TestLocalBackupFailureDiagnosticUsesClosedCategories(t *testing.T) {
	sensitive := errors.New("pg_dump failed url=postgres://user:secret@example.test/db path=/private/secrets/db token=private")
	cases := []struct {
		name     string
		category localBackupFailureCategory
		want     string
	}{
		{name: "auth", category: localBackupFailureAuthConfig, want: "auth-config"},
		{name: "runtime", category: localBackupFailureRuntimeStart, want: "runtime-start"},
		{name: "backup", category: localBackupFailureBackupExecute, want: "backup-execute"},
		{name: "stop", category: localBackupFailureRuntimeStopOutput, want: "runtime-stop/output"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := formatLocalBackupFailureDiagnostic(&localBackupStageError{category: tc.category, err: sensitive})
			want := "ERROR operations-backup-failure category=" + tc.want
			if got != want {
				t.Fatalf("diagnostic = %q, want %q", got, want)
			}
			if strings.Contains(got, "postgres://") || strings.Contains(got, "secret") || strings.Contains(got, "/private/") {
				t.Fatalf("diagnostic leaked sensitive error details: %q", got)
			}
		})
	}
}

func TestLocalBackupFailureDiagnosticIncludesOnlyClassifiedBackupStage(t *testing.T) {
	sanitized := backup.SanitizeBackupFailure(backup.FailureStagePostgresDump)
	got := formatLocalBackupFailureDiagnostic(&localBackupStageError{
		category:    localBackupFailureBackupExecute,
		backupStage: backup.ClassifyBackupFailure(sanitized),
		err:         sanitized,
	})
	if got != "ERROR operations-backup-failure category=backup-execute stage=postgres-dump" {
		t.Fatalf("diagnostic = %q", got)
	}
	if strings.Contains(got, "postgres://") || strings.Contains(got, "secret") || strings.Contains(got, "/private/") {
		t.Fatalf("diagnostic leaked sensitive error details: %q", got)
	}
}

func TestLocalBackupFailureDiagnosticMapsUnknownErrorsToUnknown(t *testing.T) {
	got := formatLocalBackupFailureDiagnostic(errors.New("unexpected private error: postgres://user:secret@example.test/db"))
	if got != "ERROR operations-backup-failure category=unknown" {
		t.Fatalf("diagnostic = %q, want unknown category", got)
	}
	got = formatLocalBackupFailureDiagnostic(&localBackupStageError{
		category: localBackupFailureCategory("credential-leak"),
		err:      errors.New("private"),
	})
	if got != "ERROR operations-backup-failure category=unknown" {
		t.Fatalf("unrecognized diagnostic category = %q, want unknown", got)
	}
}

func TestOperationsFailureDiagnosticOnlyReportsBackupFailures(t *testing.T) {
	if got, ok := operationsFailureDiagnostic([]string{"erase"}, errors.New("private")); ok || got != "" {
		t.Fatalf("erase diagnostic = %q, %v; want no diagnostic", got, ok)
	}
	got, ok := operationsFailureDiagnostic([]string{"backup"}, errors.New("private"))
	if !ok || got != "ERROR operations-backup-failure category=unknown" {
		t.Fatalf("backup diagnostic = %q, %v", got, ok)
	}
}

func TestLocalRestoreFailureDiagnosticUsesClosedCategories(t *testing.T) {
	sensitive := errors.New("restore failed url=postgres://user:secret@example.test/db path=/private/secrets/restore-key")
	cases := []struct {
		name     string
		category localRestoreFailureCategory
		want     string
	}{
		{name: "config", category: localRestoreFailureConfig, want: "config"},
		{name: "lock", category: localRestoreFailureLock, want: "lock"},
		{name: "source", category: localRestoreFailureSource, want: "source"},
		{name: "assembly", category: localRestoreFailureAssembly, want: "assembly"},
		{name: "prepare", category: localRestoreFailurePrepare, want: "prepare"},
		{name: "digest", category: localRestoreFailureDigest, want: "digest"},
		{name: "commit", category: localRestoreFailureCommit, want: "commit"},
		{name: "teardown", category: localRestoreFailureTeardown, want: "teardown"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := formatLocalRestoreFailureDiagnostic(&localRestoreStageError{category: tc.category, err: sensitive})
			want := "ERROR operations-restore-failure category=" + tc.want
			if got != want {
				t.Fatalf("diagnostic = %q, want %q", got, want)
			}
			if strings.Contains(got, "postgres://") || strings.Contains(got, "secret") || strings.Contains(got, "/private/") {
				t.Fatalf("diagnostic leaked sensitive error details: %q", got)
			}
		})
	}
}

func TestLocalRestorePrepareDiagnosticReportsOnlyFixedStep(t *testing.T) {
	err := &localRestoreStageError{
		category:    localRestoreFailurePrepare,
		prepareStep: backup.RestorePrepareStepPayload,
		err:         errors.New("offline restore rejected: pg error postgres://user:secret@example.test/db"),
	}
	got := formatLocalRestoreFailureDiagnostic(err)
	want := "ERROR operations-restore-failure category=prepare\nERROR operations-restore-prepare step=payload"
	if got != want {
		t.Fatalf("diagnostic = %q, want %q", got, want)
	}
	if strings.Contains(got, "postgres://") || strings.Contains(got, "secret") {
		t.Fatalf("diagnostic leaked sensitive error details: %q", got)
	}
}

func TestWrapLocalRestorePrepareFailurePropagatesFixedStep(t *testing.T) {
	cases := []struct {
		name string
		step backup.RestorePrepareStep
	}{
		{name: "early", step: backup.RestorePrepareStepManifest},
		{name: "staging", step: backup.RestorePrepareStepJournalStaging},
		{name: "database", step: backup.RestorePrepareStepPayloadDatabase},
		{name: "database-client", step: backup.RestorePrepareStepPayloadDatabaseClient},
		{name: "database-connection", step: backup.RestorePrepareStepPayloadDatabaseConnection},
		{name: "database-archive-input", step: backup.RestorePrepareStepPayloadDatabaseArchiveInput},
		{name: "database-sql-execution", step: backup.RestorePrepareStepPayloadDatabaseSQLExecution},
		{name: "database-process", step: backup.RestorePrepareStepPayloadDatabaseProcess},
		{name: "database-context", step: backup.RestorePrepareStepPayloadDatabaseContext},
		{name: "attachment", step: backup.RestorePrepareStepPayloadAttachment},
		{name: "integrity", step: backup.RestorePrepareStepPayloadIntegrity},
		{name: "context", step: backup.RestorePrepareStepPayloadContext},
		{name: "terminal", step: backup.RestorePrepareStepJournalPrepared},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prepareFailure := &backup.RestorePrepareFailure{Step: tc.step}
			wrapped := fmt.Errorf("restore operation: %w", prepareFailure)
			got := wrapLocalRestorePrepareFailure(wrapped)

			var stageErr *localRestoreStageError
			if !errors.As(got, &stageErr) {
				t.Fatalf("wrapped failure type = %T, want localRestoreStageError", got)
			}
			if stageErr.category != localRestoreFailurePrepare {
				t.Fatalf("category = %q, want prepare", stageErr.category)
			}
			if stageErr.prepareStep != tc.step {
				t.Fatalf("prepare step = %q, want %q", stageErr.prepareStep, tc.step)
			}
			wantDiagnostic := "ERROR operations-restore-failure category=prepare\nERROR operations-restore-prepare step=" + string(tc.step)
			if gotDiagnostic := formatLocalRestoreFailureDiagnostic(got); gotDiagnostic != wantDiagnostic {
				t.Fatalf("diagnostic = %q, want %q", gotDiagnostic, wantDiagnostic)
			}
		})
	}
}

func TestWrapLocalRestoreCommitFailurePropagatesFixedStep(t *testing.T) {
	commitFailure := &backup.RestoreCommitFailure{Step: backup.RestoreCommitStepRetirement}
	wrapped := fmt.Errorf("restore operation: %w", commitFailure)
	got := wrapLocalRestoreCommitFailure(wrapped)
	var stageErr *localRestoreStageError
	if !errors.As(got, &stageErr) {
		t.Fatalf("wrapped failure type = %T, want localRestoreStageError", got)
	}
	if stageErr.category != localRestoreFailureCommit {
		t.Fatalf("category = %q, want commit", stageErr.category)
	}
	if stageErr.commitStep != backup.RestoreCommitStepRetirement {
		t.Fatalf("commit step = %q, want %q", stageErr.commitStep, backup.RestoreCommitStepRetirement)
	}
	want := "ERROR operations-restore-failure category=commit\nERROR operations-restore-commit step=retirement"
	if diagnostic := formatLocalRestoreFailureDiagnostic(got); diagnostic != want {
		t.Fatalf("diagnostic = %q, want %q", diagnostic, want)
	}
}

func TestLocalRestoreFailureDiagnosticMapsUnknownErrorsToUnknown(t *testing.T) {
	if got := formatLocalRestoreFailureDiagnostic(errors.New("private restore error: postgres://user:secret@example.test/db")); got != "ERROR operations-restore-failure category=unknown" {
		t.Fatalf("diagnostic = %q, want unknown category", got)
	}
	if got := formatLocalRestoreFailureDiagnostic(&localRestoreStageError{category: localRestoreFailureCategory("credential-leak"), err: errors.New("private")}); got != "ERROR operations-restore-failure category=unknown" {
		t.Fatalf("unrecognized diagnostic category = %q, want unknown", got)
	}
}

func TestLocalRestoreTeardownFailureIsClassifiedWithoutOverridingPrimary(t *testing.T) {
	sensitive := errors.New("restore teardown failed url=postgres://user:secret@example.test/db")
	got := joinLocalRestoreTeardownErrors(nil, func() error { return sensitive })
	if classifyLocalRestoreFailure(got) != localRestoreFailureTeardown {
		t.Fatalf("teardown category = %q, want %q", classifyLocalRestoreFailure(got), localRestoreFailureTeardown)
	}
	primary := wrapLocalRestoreFailure(localRestoreFailureDigest, errors.New("restore digest mismatch"))
	got = joinLocalRestoreTeardownErrors(primary, func() error { return sensitive })
	if classifyLocalRestoreFailure(got) != localRestoreFailureDigest {
		t.Fatalf("primary category = %q, want %q", classifyLocalRestoreFailure(got), localRestoreFailureDigest)
	}
	diagnostic := formatLocalRestoreFailureDiagnostic(got)
	if diagnostic != "ERROR operations-restore-failure category=digest" || strings.Contains(diagnostic, "secret") {
		t.Fatalf("diagnostic = %q", diagnostic)
	}
}

func TestLocalRestoreSourceAndDigestFailuresRemainDistinct(t *testing.T) {
	if got := formatLocalRestoreFailureDiagnostic(wrapLocalRestoreFailure(localRestoreFailureSource, errors.New("restore container is unavailable"))); got != "ERROR operations-restore-failure category=source" {
		t.Fatalf("source diagnostic = %q", got)
	}
	if got := formatLocalRestoreFailureDiagnostic(wrapLocalRestoreFailure(localRestoreFailureDigest, errors.New("restore digest mismatch"))); got != "ERROR operations-restore-failure category=digest" {
		t.Fatalf("digest diagnostic = %q", got)
	}
}

func TestOperationsFailureDiagnosticReportsRestoreOnlyAsFixedCategory(t *testing.T) {
	got, ok := operationsFailureDiagnostic([]string{"restore"}, &localRestoreStageError{
		category: localRestoreFailureDigest,
		err:      errors.New("restore digest mismatch private=secret"),
	})
	if !ok || got != "ERROR operations-restore-failure category=digest" {
		t.Fatalf("restore diagnostic = %q, %v", got, ok)
	}
	if strings.Contains(got, "secret") {
		t.Fatalf("restore diagnostic leaked sensitive details: %q", got)
	}
}

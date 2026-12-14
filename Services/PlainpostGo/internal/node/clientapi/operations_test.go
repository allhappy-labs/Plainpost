package clientapi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/backup"
	"github.com/allhappy-labs/plainpost/services/internal/node/lifecycle"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestServiceBackupRequiresAuthenticatedPrincipalAndCallsOperator(t *testing.T) {
	operator := &operationsSpy{}
	service := &Service{operations: operator}
	principal := operationsPrincipal(t)

	result, err := service.Backup(context.Background(), principal, BackupRequest{})
	if err != nil || result.State != "verified" || !operator.backupCalled {
		t.Fatalf("backup = %#v, %v; calls=%v", result, err, operator.backupCalled)
	}
	if _, err := service.Backup(context.Background(), sessionauth.Principal{}, BackupRequest{}); ProblemCategory(err) != ProblemUnauthorized {
		t.Fatalf("unauthenticated backup problem = %q", ProblemCategory(err))
	}
}

func TestServiceEraseRequiresExactConfirmationAndNeverReturnsSecrets(t *testing.T) {
	operator := &operationsSpy{}
	service := &Service{operations: operator}
	principal := operationsPrincipal(t)

	if _, err := service.Erase(context.Background(), principal, EraseRequest{Confirmation: "erase"}); ProblemCategory(err) != ProblemInvalidRequest {
		t.Fatalf("wrong erase confirmation problem = %q", ProblemCategory(err))
	}
	result, err := service.Erase(context.Background(), principal, EraseRequest{Confirmation: EraseConfirmation})
	if err != nil || result.State != "erased" || !operator.eraseCalled {
		t.Fatalf("erase = %#v, %v; calls=%v", result, err, operator.eraseCalled)
	}
	if safe := result.SecretFree(); safe.State != result.State || safe.CentralLinkDeletionOrder != nil {
		t.Fatalf("operation result exposes non-safe representation: %q", result.String())
	}
}

func TestHTTPOperationsAreAuthenticatedAndUseTypedJSONEnvelopes(t *testing.T) {
	principal := operationsPrincipal(t)
	service := newClientAPIHTTPServiceSpy(t)
	handler := authenticatedClientAPIHTTPHandler(principal, service)
	backupBody, err := EncodeBackupRequestV1(BackupRequest{})
	if err != nil {
		t.Fatalf("encode backup request: %v", err)
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/operations/backup", bytes.NewReader(backupBody))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("backup HTTP status = %d: %s", response.Code, response.Body.String())
	}
	if _, err := DecodeOperationResultV1(response.Body.Bytes()); err != nil {
		t.Fatalf("decode backup result: %v", err)
	}

	eraseBody, err := EncodeEraseRequestV1(EraseRequest{Confirmation: EraseConfirmation})
	if err != nil {
		t.Fatalf("encode erase request: %v", err)
	}
	request = httptest.NewRequest(http.MethodPost, "/v1/operations/erase", bytes.NewReader(eraseBody))
	request.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	authenticatedClientAPIHTTPHandler(principal, service).ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("erase HTTP status = %d: %s", response.Code, response.Body.String())
	}
	if _, err := DecodeOperationResultV1(response.Body.Bytes()); err != nil {
		t.Fatalf("decode erase result: %v", err)
	}
}

func TestServiceEraseRefusesMemberDevice(t *testing.T) {
	operator := &operationsSpy{}
	service := &Service{operations: operator}
	member := operationsPrincipal(t)
	for _, role := range []string{"member", "", "future-role"} {
		member.Role = role
		if _, err := service.Erase(context.Background(), member, EraseRequest{Confirmation: EraseConfirmation}); ProblemCategory(err) != ProblemUnauthorized {
			t.Fatalf("role %q erase problem = %q, want unauthorized", role, ProblemCategory(err))
		}
	}
	if operator.eraseCalled {
		t.Fatal("a non-admin erase reached the operator")
	}
}

func TestServiceBackupRefusesMemberDevice(t *testing.T) {
	operator := &operationsSpy{}
	service := &Service{operations: operator}
	member := operationsPrincipal(t)
	for _, role := range []string{"member", "", "future-role"} {
		member.Role = role
		if _, err := service.Backup(context.Background(), member, BackupRequest{}); ProblemCategory(err) != ProblemUnauthorized {
			t.Fatalf("role %q backup problem = %q, want unauthorized", role, ProblemCategory(err))
		}
	}
	if operator.backupCalled {
		t.Fatal("a non-admin backup reached the operator")
	}
}

func TestHTTPOperationsBackupRefusesMemberDevice(t *testing.T) {
	backupBody, err := EncodeBackupRequestV1(BackupRequest{})
	if err != nil {
		t.Fatalf("encode backup request: %v", err)
	}
	service := newClientAPIHTTPServiceSpy(t)
	member := operationsPrincipal(t)
	for _, role := range []string{"member", "", "future-role"} {
		member.Role = role
		request := httptest.NewRequest(http.MethodPost, "/v1/operations/backup", bytes.NewReader(backupBody))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		authenticatedClientAPIHTTPHandler(member, service).ServeHTTP(response, request)
		if response.Code != http.StatusForbidden {
			t.Fatalf("role %q backup HTTP status = %d: %s", role, response.Code, response.Body.String())
		}
		problem, err := DecodeProblemV1(response.Body.Bytes())
		if err != nil || problem.Category != ProblemUnauthorized {
			t.Fatalf("role %q backup problem = %#v, %v", role, problem, err)
		}
	}
	if service.backupCalls != 0 {
		t.Fatalf("member backup reached the service %d times", service.backupCalls)
	}
}

func TestHTTPOperationsEraseRefusesMemberDevice(t *testing.T) {
	member := operationsPrincipal(t)
	member.Role = "member"
	service := newClientAPIHTTPServiceSpy(t)
	eraseBody, err := EncodeEraseRequestV1(EraseRequest{Confirmation: EraseConfirmation})
	if err != nil {
		t.Fatalf("encode erase request: %v", err)
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/operations/erase", bytes.NewReader(eraseBody))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	authenticatedClientAPIHTTPHandler(member, service).ServeHTTP(response, request)
	if response.Code != http.StatusForbidden {
		t.Fatalf("member erase HTTP status = %d: %s", response.Code, response.Body.String())
	}
	problem, err := DecodeProblemV1(response.Body.Bytes())
	if err != nil || problem.Category != ProblemUnauthorized {
		t.Fatalf("member erase problem = %#v, %v", problem, err)
	}
	if service.eraseCalls != 0 {
		t.Fatalf("member erase reached the service %d times", service.eraseCalls)
	}
}

func TestOperationResultsRejectUnknownStates(t *testing.T) {
	if _, err := EncodeBackupOperationResultV1(BackupOperationResult{State: BackupOperationState("future")}); err == nil {
		t.Fatal("unknown backup state was encoded")
	}
	if _, err := EncodeEraseOperationResultV1(EraseOperationResult{State: EraseOperationState("future")}); err == nil {
		t.Fatal("unknown erase state was encoded")
	}
}

func TestCoordinatorErasePreservesRecoveryAndOperatorPriority(t *testing.T) {
	account := operationsPrincipal(t).AccountID
	for _, test := range []struct {
		name  string
		phase lifecycle.ErasePhase
		op    bool
		want  EraseOperationState
	}{
		{name: "receipt still needs recovery", phase: lifecycle.ErasePhaseReceiptWritten, want: EraseOperationRecoveryRequired},
		{name: "receipt has operator obligation", phase: lifecycle.ErasePhaseReceiptWritten, op: true, want: EraseOperationOperatorActionRequired},
		{name: "acknowledged is erased", phase: lifecycle.ErasePhaseAcknowledged, want: EraseOperationErased},
		{name: "operator obligation wins after acknowledgement", phase: lifecycle.ErasePhaseAcknowledged, op: true, want: EraseOperationOperatorActionRequired},
	} {
		t.Run(test.name, func(t *testing.T) {
			operations := CoordinatorOperations{AccountID: account, EraseSaga: &statusSaga{status: lifecycle.EraseStatus{Phase: test.phase, OperatorActionRequired: test.op}}}
			got, err := operations.Erase(context.Background(), account)
			if err != nil || got.State != test.want {
				t.Fatalf("Erase() = %#v, %v; want %q", got, err, test.want)
			}
		})
	}
}

func TestCoordinatorDiagnosticsKeepsPendingExternalBackupBlocked(t *testing.T) {
	account := operationsPrincipal(t).AccountID
	operations := CoordinatorOperations{
		AccountID:   account,
		Destination: backup.PathDestination("/var/lib/plainpost/backups/pending.ppb"),
		LoadReceipt: func() (backup.Destination, backup.Receipt, error) {
			return backup.PathDestination("/var/lib/plainpost/backups/pending.ppb"), backup.Receipt{ContainerDigest: [32]byte{1}, ManifestDigest: [32]byte{2}}, nil
		},
		VerifyReceipt: func(context.Context, backup.Destination, backup.Receipt) error { return nil },
		ExternalBackupStatus: func(context.Context, identity.AccountID) (backup.ExternalCopyStatus, error) {
			return backup.ExternalCopyUnknown, nil
		},
	}
	status, err := operations.Diagnostics(context.Background(), account)
	if err != nil || status.Backup != "missing" || status.UpdateStatus != "blocked" {
		t.Fatalf("pending diagnostics = %#v/%v", status, err)
	}
}

func TestCoordinatorOperationsBackupPreservesSanitizedFailureStage(t *testing.T) {
	account := operationsPrincipal(t).AccountID
	cause := errors.New("pg_dump url=postgres://user:secret@example.test/db path=/private/secrets/db")
	coordinator := productionPathCoordinator(t, account, productionPathDump(func(context.Context, io.Writer) error { return cause }))
	operations := CoordinatorOperations{
		AccountID:         account,
		BackupCoordinator: coordinator,
		Destination:       backup.PathDestination(filepath.Join(t.TempDir(), "backup.ppb")),
	}
	_, err := operations.Backup(context.Background(), account)
	assertSanitizedBackupFailure(t, err, backup.FailureStagePostgresDump, cause)
}

func TestCoordinatorOperationsBackupSanitizesExternalObligationFailures(t *testing.T) {
	account := operationsPrincipal(t).AccountID
	for _, test := range []struct {
		name      string
		stage     backup.FailureStage
		configure func(*CoordinatorOperations, error)
	}{
		{
			name:  "reserve",
			stage: backup.FailureStageObligationReserve,
			configure: func(operations *CoordinatorOperations, cause error) {
				operations.ReserveExternalBackup = func(context.Context, identity.AccountID) (backup.ExternalCopyReservation, error) {
					return backup.ExternalCopyReservation{}, cause
				}
			},
		},
		{
			name:  "complete",
			stage: backup.FailureStageObligationComplete,
			configure: func(operations *CoordinatorOperations, cause error) {
				operations.CompleteExternalBackup = func(context.Context, identity.AccountID, backup.ExternalCopyReservation, backup.Receipt) error {
					return cause
				}
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			cause := errors.New("external obligation url=postgres://user:secret@example.test/db path=/private/secrets/obligation")
			coordinator := productionPathCoordinator(t, account, productionPathDump(func(_ context.Context, writer io.Writer) error {
				_, err := io.WriteString(writer, "database")
				return err
			}))
			operations := CoordinatorOperations{
				AccountID:         account,
				BackupCoordinator: coordinator,
				Destination:       backup.PathDestination(filepath.Join(t.TempDir(), "backup.ppb")),
			}
			test.configure(&operations, cause)
			_, err := operations.Backup(context.Background(), account)
			assertSanitizedBackupFailure(t, err, test.stage, cause)
		})
	}
}

func productionPathCoordinator(t *testing.T, account identity.AccountID, dump productionPathDump) *backup.Coordinator {
	t.Helper()
	coordinator, err := backup.NewCoordinator(backup.CoordinatorDependencies{
		Quiescer:    productionPathQuiescer{},
		Dump:        dump,
		Attachments: productionPathAttachments{},
		Activation: backup.ActivationIdentity{
			AccountID: account, NodeID: identity.DeviceID{1}, TrustEpoch: 1,
			TrustCommitDigest: [32]byte{2}, NodeSchemaVersion: 1,
		},
		Key: productionPathKey{},
	})
	if err != nil {
		t.Fatal(err)
	}
	return coordinator
}

func assertSanitizedBackupFailure(t *testing.T, err error, stage backup.FailureStage, cause error) {
	t.Helper()
	if err == nil {
		t.Fatal("Backup unexpectedly succeeded")
	}
	if got := backup.ClassifyBackupFailure(err); got != stage {
		t.Fatalf("sanitized stage = %q, want %q", got, stage)
	}
	if err.Error() != "backup operation unavailable" {
		t.Fatalf("sanitized error = %q", err)
	}
	if errors.Is(err, cause) || strings.Contains(err.Error(), "postgres://") || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "/private/") {
		t.Fatalf("sanitized error exposed sensitive cause: %v", err)
	}
}

type statusSaga struct{ status lifecycle.EraseStatus }

func (s *statusSaga) Stop(context.Context) error              { return nil }
func (s *statusSaga) Purge(context.Context) ([32]byte, error) { return [32]byte{1}, nil }
func (s *statusSaga) EraseStatus(context.Context) (lifecycle.EraseStatus, error) {
	return s.status, nil
}

func operationsPrincipal(t *testing.T) sessionauth.Principal {
	t.Helper()
	account, _ := identity.ParseAccountID("40000000-0000-4000-8000-000000000901")
	client, _ := identity.ParseDeviceID("11111111-2222-4333-8444-555555555555")
	node, _ := identity.ParseDeviceID("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
	return sessionauth.Principal{AccountID: account, ClientID: client, NodeID: node, TrustEpoch: 1, Role: sessionauth.RoleAdmin}
}

type operationsSpy struct {
	backupCalled bool
	eraseCalled  bool
}

type productionPathQuiescer struct{}

func (productionPathQuiescer) Quiesce(context.Context) (func(), error) { return func() {}, nil }

type productionPathDump func(context.Context, io.Writer) error

func (dump productionPathDump) Dump(ctx context.Context, writer io.Writer) error {
	return dump(ctx, writer)
}

type productionPathAttachments struct{}

func (productionPathAttachments) WriteTo(context.Context, io.Writer) ([]backup.Entry, error) {
	return nil, nil
}

type productionPathKey struct{}

func (productionPathKey) Key(context.Context) ([32]byte, error) { return [32]byte{3}, nil }

func (spy *operationsSpy) Backup(context.Context, identity.AccountID) (BackupOperationResult, error) {
	spy.backupCalled = true
	return BackupOperationResult{State: "verified", CompletedAt: "2026-08-27T10:00:00Z"}, nil
}

func (spy *operationsSpy) Erase(context.Context, identity.AccountID) (EraseOperationResult, error) {
	spy.eraseCalled = true
	return EraseOperationResult{State: "erased"}, nil
}

package clientapi

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/mutation"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	nodesession "github.com/allhappy-labs/plainpost/services/internal/node/session"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Provider setup returns only safe discovery facts. Public provisioning must
// bind the authenticated account, preserve those facts, and never manufacture
// a logical-mailbox assignment before the explicit assignment operation.
func TestClientRuntimeServiceGoogleAdaptersBindPrincipalAndExposeOnlySafeDTOs(t *testing.T) {
	principal := clientPrincipal(t, "40000000-0000-4000-8000-000000000901")
	logical := clientMailbox(t, 91)
	setup := &clientAPIGoogleSetupStub{
		provision: provider.GoogleProvisionResult{ProviderIdentity: "mail@example.test", Mailboxes: []provider.GoogleDiscoveredMailbox{{DisplayName: "Inbox", Handle: strings.Repeat("A", 43), Role: "inbox"}, {DisplayName: "Other", Handle: strings.Repeat("B", 43), Role: "other"}}},
		assign:    []provider.GoogleDiscoveredMailbox{{DisplayName: "Inbox", Handle: strings.Repeat("A", 43), Role: "inbox"}, {DisplayName: "Other", Handle: strings.Repeat("B", 43), Role: "other"}},
	}
	service := &Service{google: setup}

	provision, err := service.ConfigureGoogleAccount(context.Background(), principal, GoogleProvisionRequest{AuthorizationCode: "authorization-code", ClientID: "client-id", CodeVerifier: strings.Repeat("a", 43), RedirectURI: "https://plainpost.example.test/oauth"})
	if err != nil {
		t.Fatalf("provision = %v", err)
	}
	if setup.provisionAccount != principal.AccountID || setup.provisionAuthorization.ClientID != "client-id" || setup.provisionAuthorization.CodeVerifier != strings.Repeat("a", 43) {
		t.Fatalf("provision binding = account %v, authorization %#v", setup.provisionAccount, setup.provisionAuthorization)
	}
	if provision.ProviderIdentity != "mail@example.test" || len(provision.DiscoveredMailboxes) != 2 || provision.DiscoveredMailboxes[0].LogicalMailboxID != nil || provision.DiscoveredMailboxes[1].MailboxHandle != strings.Repeat("B", 43) || provision.DiscoveredMailboxes[1].Role != "other" {
		t.Fatalf("provision public DTO = %#v", provision)
	}

	assigned, err := service.AssignMailbox(context.Background(), principal, MailboxAssignmentsRequest{Assignments: []MailboxAssignment{{LogicalMailboxID: logical, MailboxHandle: strings.Repeat("A", 43)}, {LogicalMailboxID: logical, MailboxHandle: strings.Repeat("B", 43)}}})
	if err != nil {
		t.Fatalf("assignment = %v", err)
	}
	if setup.assignAccount != principal.AccountID || len(setup.assignments) != 2 || setup.assignments[0].LogicalMailboxID != logical || setup.assignments[1].Handle != strings.Repeat("B", 43) {
		t.Fatalf("assignment binding = account %v, assignments %#v", setup.assignAccount, setup.assignments)
	}
	if len(assigned.Assignments) != 2 || assigned.Assignments[0].MailboxHandle != strings.Repeat("A", 43) || assigned.Assignments[0].Role != "inbox" || assigned.Assignments[0].LogicalMailboxID == nil || *assigned.Assignments[0].LogicalMailboxID != logical || assigned.Assignments[1].MailboxHandle != strings.Repeat("B", 43) || assigned.Assignments[1].Role != "other" || assigned.Assignments[1].LogicalMailboxID == nil || *assigned.Assignments[1].LogicalMailboxID != logical {
		t.Fatalf("assignment public DTO = %#v", assigned)
	}
	if _, err := (&Service{}).ConfigureGoogleAccount(context.Background(), principal, GoogleProvisionRequest{AuthorizationCode: "authorization-code", ClientID: "client-id", CodeVerifier: strings.Repeat("a", 43), RedirectURI: "https://plainpost.example.test/oauth"}); ProblemCategory(err) != ProblemUnavailable {
		t.Fatalf("nil Google provision problem = %q, want unavailable", ProblemCategory(err))
	}
	if _, err := (&Service{}).AssignMailbox(context.Background(), principal, MailboxAssignmentsRequest{Assignments: []MailboxAssignment{{LogicalMailboxID: logical, MailboxHandle: strings.Repeat("A", 43)}}}); ProblemCategory(err) != ProblemUnavailable {
		t.Fatalf("nil Google assignment problem = %q, want unavailable", ProblemCategory(err))
	}
}

func TestClientRuntimeServiceGoogleAdapterMapsOnlyFrozenProblems(t *testing.T) {
	principal := clientPrincipal(t, "40000000-0000-4000-8000-000000000902")
	request := GoogleProvisionRequest{AuthorizationCode: "authorization-code", ClientID: "client-id", CodeVerifier: strings.Repeat("a", 43), RedirectURI: "https://plainpost.example.test/oauth"}
	for _, test := range []struct {
		name string
		err  error
		want NodeSyncProblem
	}{
		{name: "invalid", err: provider.NewError(provider.TagInvalid, provider.RetryNever, 0, nil), want: ProblemInvalidRequest},
		{name: "resource limit", err: provider.NewError(provider.TagResourceLimit, provider.RetryNever, 0, nil), want: ProblemInvalidRequest},
		{name: "authentication", err: provider.NewError(provider.TagAuthentication, provider.RetryNever, 0, nil), want: ProblemUnauthorized},
		{name: "permission", err: provider.NewError(provider.TagPermission, provider.RetryNever, 0, nil), want: ProblemUnauthorized},
		{name: "not found", err: provider.NewError(provider.TagNotFound, provider.RetryNever, 0, nil), want: ProblemConflict},
		{name: "conflict", err: provider.NewError(provider.TagConflict, provider.RetryNever, 0, nil), want: ProblemConflict},
		{name: "transient", err: provider.NewError(provider.TagUnavailable, provider.RetrySafe, 0, nil), want: ProblemUnavailable},
		{name: "canceled", err: context.Canceled, want: ProblemUnavailable},
		{name: "deadline", err: context.DeadlineExceeded, want: ProblemUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &Service{google: &clientAPIGoogleSetupStub{provisionErr: test.err}}
			_, err := service.ConfigureGoogleAccount(context.Background(), principal, request)
			if got := ProblemCategory(err); got != test.want {
				t.Fatalf("problem = %q for %v, want %q", got, err, test.want)
			}
		})
	}
}

// AssignGoogleMailboxes returns safe discovery fields, not a public assignment
// DTO. The adapter may add the requested logical mailbox only after proving
// that the returned discovery is the exact requested handle set. In
// particular, it must not stamp an assignment onto an injected mailbox.
func TestClientRuntimeServiceAssignmentRejectsSubstitutedDiscoveryAndPreservesProviderOrder(t *testing.T) {
	principal := clientPrincipal(t, "40000000-0000-4000-8000-000000000905")
	logical := clientMailbox(t, 95)
	handleA, handleB, handleC := strings.Repeat("A", 43), strings.Repeat("B", 43), strings.Repeat("C", 43)
	request := MailboxAssignmentsRequest{Assignments: []MailboxAssignment{{LogicalMailboxID: logical, MailboxHandle: handleA}, {LogicalMailboxID: logical, MailboxHandle: handleB}}}
	for _, test := range []struct {
		name   string
		output []provider.GoogleDiscoveredMailbox
		want   NodeSyncProblem
	}{
		{name: "extra unknown handle", output: []provider.GoogleDiscoveredMailbox{{DisplayName: "Inbox", Handle: handleA, Role: "inbox"}, {DisplayName: "Other", Handle: handleB, Role: "other"}, {DisplayName: "Injected", Handle: handleC, Role: "other"}}, want: ProblemConflict},
		{name: "duplicate returned handle", output: []provider.GoogleDiscoveredMailbox{{DisplayName: "Inbox", Handle: handleA, Role: "inbox"}, {DisplayName: "Duplicate", Handle: handleA, Role: "other"}}, want: ProblemConflict},
		{name: "missing requested handle", output: []provider.GoogleDiscoveredMailbox{{DisplayName: "Inbox", Handle: handleA, Role: "inbox"}}, want: ProblemConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &Service{google: &clientAPIGoogleSetupStub{assign: test.output}}
			if _, err := service.AssignMailbox(context.Background(), principal, request); ProblemCategory(err) != test.want {
				t.Fatalf("assignment problem = %q, want %q", ProblemCategory(err), test.want)
			}
		})
	}

	service := &Service{google: &clientAPIGoogleSetupStub{assign: []provider.GoogleDiscoveredMailbox{{DisplayName: "Other", Handle: handleB, Role: "other"}, {DisplayName: "Inbox", Handle: handleA, Role: "inbox"}}}}
	result, err := service.AssignMailbox(context.Background(), principal, request)
	if err != nil || len(result.Assignments) != 2 || result.Assignments[0].MailboxHandle != handleB || result.Assignments[1].MailboxHandle != handleA || result.Assignments[0].LogicalMailboxID == nil || *result.Assignments[0].LogicalMailboxID != logical || result.Assignments[1].LogicalMailboxID == nil || *result.Assignments[1].LogicalMailboxID != logical {
		t.Fatalf("reordered provider discovery = %#v, %v; want exact provider order and requested logical", result, err)
	}
}

func TestClientRuntimeServiceStatusUsesProjectionHeadAndStrictRuntimeReadiness(t *testing.T) {
	principal := clientPrincipal(t, "40000000-0000-4000-8000-000000000903")
	for _, test := range []struct {
		name         string
		head         uint64
		headErr      error
		strictErr    error
		wantState    string
		wantRevision string
		want         NodeSyncProblem
	}{
		{name: "ready", head: 71, wantState: "ready"},
		{name: "degraded", head: 71, strictErr: errors.New("worker baseline delayed"), wantState: "degraded"},
		{name: "strict canceled", head: 71, strictErr: context.Canceled, want: ProblemUnavailable},
		{name: "strict deadline", head: 71, strictErr: context.DeadlineExceeded, want: ProblemUnavailable},
		{name: "zero head onboarding", head: 0, wantState: "degraded", wantRevision: "0"},
		{name: "head unavailable", headErr: errors.New("projection unavailable"), want: ProblemUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			status := &clientAPIStatusStub{head: test.head, headErr: test.headErr, strictErr: test.strictErr}
			service := &Service{status: status}
			result, err := service.Status(context.Background(), principal, StatusRequest{})
			if test.want != "" {
				if got := ProblemCategory(err); got != test.want {
					t.Fatalf("problem = %q, want %q", got, test.want)
				}
				return
			}
			wantRevision := test.wantRevision
			if wantRevision == "" {
				wantRevision = "71"
			}
			if err != nil || result.Revision != wantRevision || result.State != test.wantState || status.account != principal.AccountID {
				t.Fatalf("status = %#v, %v; account %v", result, err, status.account)
			}
		})
	}
	if _, err := (&Service{}).Status(context.Background(), principal, StatusRequest{}); ProblemCategory(err) != ProblemUnavailable {
		t.Fatalf("nil status problem = %q, want unavailable", ProblemCategory(err))
	}
}

func TestClientRuntimeServiceStatusUsesInjectedProductionDiagnostics(t *testing.T) {
	principal := clientPrincipal(t, "40000000-0000-4000-8000-000000000907")
	status := &clientAPIStatusStub{head: 12}
	diagnostics := &clientAPIDiagnosticsStub{value: StatusDiagnostics{
		Version:      "plainpost@v-test",
		Reachability: "reachable",
		SyncLag:      "7s",
		Storage:      "12/100 bytes",
		Backup:       "verified",
		Endpoint:     "https://node.example.test",
		UpdateStatus: "current",
	}}
	result, err := (&Service{status: status, diagnostics: diagnostics}).Status(context.Background(), principal, StatusRequest{})
	if err != nil {
		t.Fatalf("status = %v", err)
	}
	if result.Version != "plainpost@v-test" || result.Reachability != "reachable" || result.SyncLag != "7s" || result.Storage != "12/100 bytes" || result.Backup != "verified" || result.Endpoint != "https://node.example.test" || result.UpdateStatus != "current" {
		t.Fatalf("status diagnostics = %#v", result)
	}
	if diagnostics.account != principal.AccountID || diagnostics.head != 12 {
		t.Fatalf("diagnostics binding = account %v head %d", diagnostics.account, diagnostics.head)
	}
}

func TestPostgresRuntimeDiagnosticsReportsAuthenticatedNodeReachability(t *testing.T) {
	account := identity.AccountID{}
	diagnostics := postgresRuntimeDiagnostics{repository: &clientAPIProjectionDiagnosticsRepository{
		updatedAt:  time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC),
		usedBytes:  12,
		limitBytes: 100,
	}}
	result, err := diagnostics.Read(context.Background(), account, 12)
	if err != nil {
		t.Fatalf("diagnostics = %v", err)
	}
	if result.Reachability != "reachable" || result.Storage != "12/100 bytes" || result.SyncLag == "unknown" {
		t.Fatalf("diagnostics projection = %#v", result)
	}
}

func TestClientRuntimeServiceReadsDurableMailboxAssignmentsWithoutMutation(t *testing.T) {
	principal := clientPrincipal(t, "40000000-0000-4000-8000-000000000904")
	logical := clientMailbox(t, 94)
	reader := &clientAPIMailboxAssignmentReaderStub{rows: []postgres.MailboxAssignment{{
		LogicalMailboxID: logical, MailboxHandle: strings.Repeat("A", 43), DisplayName: "Inbox", Role: provider.SpecialUseInbox,
	}}}
	result, err := (&Service{assignments: reader}).ReadMailboxAssignments(context.Background(), principal)
	if err != nil || len(result.Assignments) != 1 {
		t.Fatalf("assignments = %#v, %v", result, err)
	}
	if reader.account != principal.AccountID || result.Assignments[0].MailboxHandle != strings.Repeat("A", 43) || result.Assignments[0].LogicalMailboxID == nil || *result.Assignments[0].LogicalMailboxID != logical {
		t.Fatalf("read assignment = %#v; account=%v", result, reader.account)
	}
}

func TestClientRuntimeServiceReadsGenericMailboxAssignmentProjection(t *testing.T) {
	principal := clientPrincipal(t, "40000000-0000-4000-8000-000000000906")
	logical := clientMailbox(t, 106)
	reader := &clientAPIMailboxAssignmentReaderStub{rows: []postgres.MailboxAssignment{{
		LogicalMailboxID: logical, MailboxHandle: strings.Repeat("D", 43), DisplayName: "Inbox", Role: provider.SpecialUseInbox,
		ProviderIdentity: "acceptance@example.test", ProviderKind: provider.ProviderGeneric,
	}}}
	result, err := (&Service{assignments: reader}).ReadMailboxAssignments(context.Background(), principal)
	if err != nil || len(result.Assignments) != 1 || result.Assignments[0].Role != "inbox" {
		t.Fatalf("generic assignments = %#v, %v", result, err)
	}
}

func TestClientRuntimeServiceStatusCarriesDurableProviderAuthority(t *testing.T) {
	principal := clientPrincipal(t, "40000000-0000-4000-8000-000000000905")
	logical := clientMailbox(t, 95)
	reader := &clientAPIMailboxAssignmentReaderStub{rows: []postgres.MailboxAssignment{{
		LogicalMailboxID: logical, MailboxHandle: strings.Repeat("B", 43), DisplayName: "Inbox", Role: provider.SpecialUseInbox, ProviderIdentity: "user@example.com",
	}}}
	status := &clientAPIStatusStub{head: 9}
	result, err := (&Service{status: status, assignments: reader}).Status(context.Background(), principal, StatusRequest{})
	if err != nil || result.ProviderIdentity != "user@example.com" || len(result.Assignments) != 1 {
		t.Fatalf("status = %#v, %v", result, err)
	}
	if result.Assignments[0].LogicalMailboxID == nil || *result.Assignments[0].LogicalMailboxID != logical {
		t.Fatalf("status assignment = %#v", result.Assignments[0])
	}
}

func TestClientRuntimeServiceStatusFailsClosedWhenAnyAssignmentHasNoComposingIdentity(t *testing.T) {
	principal := clientPrincipal(t, "40000000-0000-4000-8000-000000000907")
	reader := &clientAPIMailboxAssignmentReaderStub{rows: []postgres.MailboxAssignment{
		{LogicalMailboxID: clientMailbox(t, 97), MailboxHandle: strings.Repeat("E", 43), DisplayName: "Legacy", Role: provider.SpecialUseInbox},
		{LogicalMailboxID: clientMailbox(t, 98), MailboxHandle: strings.Repeat("F", 43), DisplayName: "Explicit", Role: provider.SpecialUseSent, ProviderIdentity: "sender@example.test"},
	}}
	result, err := (&Service{status: &clientAPIStatusStub{head: 9}, assignments: reader}).Status(context.Background(), principal, StatusRequest{})
	if err != nil || result.ProviderIdentity != "" || len(result.Assignments) != 2 {
		t.Fatalf("read-only mixed status = %#v, %v; want assignments without composing identity", result, err)
	}
}

func TestClientRuntimeServiceMapsDurableUnclassifiedRoleToPublicOther(t *testing.T) {
	logical := clientMailbox(t, 96)
	value := provider.GoogleDiscoveredMailbox{DisplayName: "Projects", Handle: strings.Repeat("C", 43), Role: string(provider.SpecialUseNone)}
	result, ok := mapDiscoveredMailbox(value.DisplayName, value.Handle, value.Role, &logical)
	if !ok || result.Role != "other" || result.LogicalMailboxID == nil || *result.LogicalMailboxID != logical {
		t.Fatalf("mapped durable mailbox = %#v, ok=%v; want role other and logical identity", result, ok)
	}
}

// New runtime-facing calls must retain the same request-bound principal gate
// as the existing read service; no control, status, or durable mutation work
// may be reachable with an incomplete outer session principal.
func TestClientRuntimeServiceAdaptersRejectInvalidPrincipalBeforeDependencies(t *testing.T) {
	invalid := sessionauth.Principal{}
	logical := clientMailbox(t, 96)
	google := &clientAPIGoogleSetupStub{}
	status := &clientAPIStatusStub{head: 1}
	mutations := &clientAPIWakeMutationStub{}
	service := &Service{google: google, status: status, mutations: mutations}
	provision := GoogleProvisionRequest{AuthorizationCode: "authorization-code", ClientID: "client-id", CodeVerifier: strings.Repeat("a", 43), RedirectURI: "https://plainpost.example.test/oauth"}
	assignment := MailboxAssignmentsRequest{Assignments: []MailboxAssignment{{LogicalMailboxID: logical, MailboxHandle: strings.Repeat("A", 43)}}}
	canonical := clientAPIHTTPMutation(t)
	for _, call := range []struct {
		name string
		err  error
	}{
		{name: "provision", err: func() error {
			_, err := service.ConfigureGoogleAccount(context.Background(), invalid, provision)
			return err
		}()},
		{name: "assignment", err: func() error { _, err := service.AssignMailbox(context.Background(), invalid, assignment); return err }()},
		{name: "status", err: func() error { _, err := service.Status(context.Background(), invalid, StatusRequest{}); return err }()},
		{name: "mutation", err: func() error {
			_, err := service.ApplyMutation(context.Background(), invalid, MutationRequest{CanonicalOperation: canonical})
			return err
		}()},
	} {
		t.Run(call.name, func(t *testing.T) {
			if ProblemCategory(call.err) != ProblemUnauthorized {
				t.Fatalf("problem = %q, want unauthorized", ProblemCategory(call.err))
			}
		})
	}
	if google.provisionCalls != 0 || google.assignCalls != 0 || status.calls != 0 || mutations.calls != 0 {
		t.Fatalf("invalid principal reached dependencies: provision=%d assignment=%d status=%d mutation=%d", google.provisionCalls, google.assignCalls, status.calls, mutations.calls)
	}
}

// Runtime assembly gets a stable read/control service first. Its dynamic
// mutation dependency is separately rebuilt as owner generations change, so
// an account with no active provider owner still exposes safe cached reads and
// Google/status controls while mutations fail closed.
func TestNewRuntimeServiceKeepsStableAPIWhenMutationOwnersAreAbsent(t *testing.T) {
	google := &clientAPIGoogleSetupStub{}
	stable, err := NewRuntimeService(RuntimeServiceDependencies{
		Repository:  &postgres.Repository{},
		SecretStore: &clientProjectionSecretStore{key: cursorKey(9)},
		Attachments: &clientAttachmentIssuer{},
		Google:      google,
		StrictReady: clientAPIReadinessStub{},
	})
	if err != nil || stable == nil || stable.google != google || stable.status == nil || stable.diagnostics == nil || stable.mutations != nil {
		t.Fatalf("stable runtime service = %#v, %v", stable, err)
	}
	if _, ok := stable.diagnostics.(postgresRuntimeDiagnostics); !ok {
		t.Fatalf("default status diagnostics = %T, want postgresRuntimeDiagnostics", stable.diagnostics)
	}
	principal := clientPrincipal(t, "40000000-0000-4000-8000-000000000906")
	canonical := clientAPIHTTPMutation(t)
	wakes := 0
	dependencies := RuntimeMutationDependencies{
		Repository:   &postgres.Repository{},
		Account:      principal.AccountID,
		Authority:    &clientAPIMutationAuthorityStub{},
		DraftCleanup: malformedDraftFlowCleanup{},
		WakeRecovery: func() { wakes++ },
		BeginMutation: func(context.Context) (func(), error) {
			return func() {}, nil
		},
	}
	for _, test := range []struct {
		name string
		deps RuntimeMutationDependencies
	}{
		{name: "repository", deps: RuntimeMutationDependencies{Account: dependencies.Account, Authority: dependencies.Authority, DraftCleanup: dependencies.DraftCleanup, WakeRecovery: dependencies.WakeRecovery, BeginMutation: dependencies.BeginMutation}},
		{name: "account", deps: RuntimeMutationDependencies{Repository: dependencies.Repository, Authority: dependencies.Authority, DraftCleanup: dependencies.DraftCleanup, WakeRecovery: dependencies.WakeRecovery, BeginMutation: dependencies.BeginMutation}},
		{name: "authority", deps: RuntimeMutationDependencies{Repository: dependencies.Repository, Account: dependencies.Account, DraftCleanup: dependencies.DraftCleanup, WakeRecovery: dependencies.WakeRecovery, BeginMutation: dependencies.BeginMutation}},
		{name: "cleanup", deps: RuntimeMutationDependencies{Repository: dependencies.Repository, Account: dependencies.Account, Authority: dependencies.Authority, WakeRecovery: dependencies.WakeRecovery, BeginMutation: dependencies.BeginMutation}},
		{name: "wake", deps: RuntimeMutationDependencies{Repository: dependencies.Repository, Account: dependencies.Account, Authority: dependencies.Authority, DraftCleanup: dependencies.DraftCleanup, BeginMutation: dependencies.BeginMutation}},
		{name: "admission", deps: RuntimeMutationDependencies{Repository: dependencies.Repository, Account: dependencies.Account, Authority: dependencies.Authority, DraftCleanup: dependencies.DraftCleanup, WakeRecovery: dependencies.WakeRecovery}},
	} {
		t.Run("zero owners validates "+test.name, func(t *testing.T) {
			if _, err := NewRuntimeMutationService(test.deps); ProblemCategory(err) != ProblemUnavailable {
				t.Fatalf("problem = %q, want unavailable", ProblemCategory(err))
			}
		})
	}
	zeroOwners, err := NewRuntimeMutationService(dependencies)
	if err != nil || zeroOwners == nil {
		t.Fatalf("zero-owner mutation service = %#v, %v", zeroOwners, err)
	}
	if _, err := zeroOwners.ApplyMutation(context.Background(), principal, MutationRequest{CanonicalOperation: canonical}); ProblemCategory(err) != ProblemUnavailable {
		t.Fatalf("zero-owner mutation problem = %q, want unavailable", ProblemCategory(err))
	}
	if wakes != 0 {
		t.Fatalf("zero-owner mutation wakes = %d, want 0", wakes)
	}

	logical := clientMailbox(t, 97)
	owner, err := nodesession.New(logical, &malformedDraftFlowProviderSession{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = owner.Close() })
	if _, err := NewRuntimeMutationService(RuntimeMutationDependencies{Account: principal.AccountID, Owners: []*nodesession.Owner{owner}}); ProblemCategory(err) != ProblemUnavailable {
		t.Fatalf("invalid mutation construction problem = %q, want unavailable", ProblemCategory(err))
	}

	dependencies.Owners = []*nodesession.Owner{owner}
	active, err := NewRuntimeMutationService(dependencies)
	if err != nil || active == nil {
		t.Fatalf("active mutation service = %#v, %v", active, err)
	}
	if _, err := active.ApplyMutation(context.Background(), principal, MutationRequest{CanonicalOperation: canonical}); err == nil {
		t.Fatal("nonzero-owner mutation unexpectedly succeeded")
	}
	if wakes != 1 {
		t.Fatalf("nonzero-owner mutation wakes = %d, want exactly 1", wakes)
	}
}

// The wake is owned by the service/applier boundary, so malformed wire input
// cannot poke recovery while every canonical dispatch attempt can coalesce a
// retry after its durable outcome is known.
func TestClientRuntimeServiceWakesRecoveryOnlyAfterCanonicalMutationDispatch(t *testing.T) {
	principal := clientPrincipal(t, "40000000-0000-4000-8000-000000000904")
	canonical := clientAPIHTTPMutation(t)
	for _, test := range []struct {
		name    string
		outcome provider.OperationOutcome
		err     error
	}{
		{name: "applied", outcome: provider.OperationOutcome{State: provider.OutcomeApplied}},
		{name: "pending", err: mutation.ErrInProgress},
		{name: "post dispatch unavailable", err: mutation.ErrProviderUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			applier := &clientAPIWakeMutationStub{outcome: test.outcome, err: test.err}
			wakes := 0
			service := &Service{mutations: applier, wakeRecovery: func() { wakes++ }}
			_, _ = service.ApplyMutation(context.Background(), principal, MutationRequest{CanonicalOperation: canonical})
			if applier.calls != 1 || wakes != 1 {
				t.Fatalf("canonical mutation calls/wakes = %d/%d, want 1/1", applier.calls, wakes)
			}
		})
	}

	applier := &clientAPIWakeMutationStub{}
	wakes := 0
	service := &Service{mutations: applier, wakeRecovery: func() { wakes++ }}
	_, _ = service.ApplyMutation(context.Background(), principal, MutationRequest{CanonicalOperation: []byte("not canonical")})
	if applier.calls != 0 || wakes != 0 {
		t.Fatalf("malformed mutation calls/wakes = %d/%d, want 0/0", applier.calls, wakes)
	}
	if _, err := (&Service{}).ApplyMutation(context.Background(), principal, MutationRequest{CanonicalOperation: canonical}); ProblemCategory(err) != ProblemUnavailable {
		t.Fatalf("nil mutation applier problem = %q, want unavailable", ProblemCategory(err))
	}
}

// Every dispatch is counted in flight by the runtime's admission from before
// the applier runs until it has returned, so a blocked-recovery retry can wait
// for it. A closed admission rejects the request before any dispatch or wake.
func TestClientRuntimeServiceCountsMutationInFlightAcrossDispatch(t *testing.T) {
	principal := clientPrincipal(t, "40000000-0000-4000-8000-000000000907")
	canonical := clientAPIHTTPMutation(t)
	admitted, released, wakes := 0, 0, 0
	applier := &clientAPIWakeMutationStub{outcome: provider.OperationOutcome{State: provider.OutcomeApplied}}
	applier.onApply = func() {
		if admitted != 1 || released != 0 {
			t.Errorf("during dispatch admitted/released = %d/%d, want 1/0", admitted, released)
		}
	}
	begin := func(context.Context) (func(), error) {
		admitted++
		return func() { released++ }, nil
	}
	service := &Service{mutations: applier, wakeRecovery: func() { wakes++ }, beginMutation: begin}
	if result, err := service.ApplyMutation(context.Background(), principal, MutationRequest{CanonicalOperation: canonical}); err != nil || result.State != "applied" {
		t.Fatalf("ApplyMutation() = %#v, %v", result, err)
	}
	if applier.calls != 1 || admitted != 1 || released != 1 || wakes != 1 {
		t.Fatalf("calls/admitted/released/wakes = %d/%d/%d/%d, want 1/1/1/1", applier.calls, admitted, released, wakes)
	}

	closed := &Service{mutations: applier, wakeRecovery: func() { wakes++ }, beginMutation: func(context.Context) (func(), error) {
		return nil, errors.New("sync runtime client API is unavailable")
	}}
	if _, err := closed.ApplyMutation(context.Background(), principal, MutationRequest{CanonicalOperation: canonical}); ProblemCategory(err) != ProblemUnavailable {
		t.Fatalf("closed admission problem = %q, want unavailable", ProblemCategory(err))
	}
	if applier.calls != 1 || wakes != 1 {
		t.Fatalf("closed admission calls/wakes = %d/%d, want no dispatch and no wake", applier.calls, wakes)
	}
}

type clientAPIGoogleSetupStub struct {
	provision              provider.GoogleProvisionResult
	provisionErr           error
	assign                 []provider.GoogleDiscoveredMailbox
	assignErr              error
	provisionAccount       identity.AccountID
	provisionAuthorization provider.GoogleAuthorizationCode
	assignAccount          identity.AccountID
	assignments            []provider.GoogleMailboxAssignment
	provisionCalls         int
	assignCalls            int
}

func (stub *clientAPIGoogleSetupStub) ProvisionGoogle(_ context.Context, account identity.AccountID, authorization provider.GoogleAuthorizationCode) (provider.GoogleProvisionResult, error) {
	stub.provisionCalls++
	stub.provisionAccount, stub.provisionAuthorization = account, authorization
	return stub.provision, stub.provisionErr
}

func (stub *clientAPIGoogleSetupStub) AssignGoogleMailboxes(_ context.Context, account identity.AccountID, assignments []provider.GoogleMailboxAssignment) ([]provider.GoogleDiscoveredMailbox, error) {
	stub.assignCalls++
	stub.assignAccount, stub.assignments = account, append([]provider.GoogleMailboxAssignment(nil), assignments...)
	return append([]provider.GoogleDiscoveredMailbox(nil), stub.assign...), stub.assignErr
}

type clientAPIStatusStub struct {
	head      uint64
	headErr   error
	strictErr error
	account   identity.AccountID
	calls     int
}

type clientAPIDiagnosticsStub struct {
	value   StatusDiagnostics
	err     error
	account identity.AccountID
	head    uint64
}

type clientAPIProjectionDiagnosticsRepository struct {
	updatedAt  time.Time
	usedBytes  uint64
	limitBytes uint64
}

func (stub *clientAPIProjectionDiagnosticsRepository) ClientProjectionDiagnostics(context.Context, identity.AccountID) (time.Time, uint64, uint64, error) {
	return stub.updatedAt, stub.usedBytes, stub.limitBytes, nil
}

func (stub *clientAPIDiagnosticsStub) Read(_ context.Context, account identity.AccountID, head uint64) (StatusDiagnostics, error) {
	stub.account = account
	stub.head = head
	return stub.value, stub.err
}

type clientAPIMailboxAssignmentReaderStub struct {
	rows    []postgres.MailboxAssignment
	account identity.AccountID
}

func (stub *clientAPIMailboxAssignmentReaderStub) LoadPrimaryMailboxAssignments(_ context.Context, account identity.AccountID) ([]postgres.MailboxAssignment, error) {
	stub.account = account
	return append([]postgres.MailboxAssignment(nil), stub.rows...), nil
}

func (stub *clientAPIStatusStub) ProjectionHead(_ context.Context, account identity.AccountID) (uint64, error) {
	stub.calls++
	stub.account = account
	return stub.head, stub.headErr
}

func (stub *clientAPIStatusStub) Ready(context.Context) error { return stub.strictErr }

type clientAPIReadinessStub struct{ err error }

func (stub clientAPIReadinessStub) Ready(context.Context) error { return stub.err }

type clientAPIWakeMutationStub struct {
	outcome provider.OperationOutcome
	err     error
	calls   int
	onApply func()
}

type clientAPIMutationAuthorityStub struct{ err error }

func (stub *clientAPIMutationAuthorityStub) VerifyNodeSyncMutation(context.Context, sessionauth.Principal, []byte, []byte) error {
	return stub.err
}

func (stub *clientAPIWakeMutationStub) Apply(context.Context, sessionauth.Principal, []byte) (provider.OperationOutcome, error) {
	if stub.onApply != nil {
		stub.onApply()
	}
	stub.calls++
	return stub.outcome, stub.err
}

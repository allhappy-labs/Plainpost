package postgres

import (
	"context"
	"encoding/base64"
	"errors"
	"github.com/allhappy-labs/plainpost/services/core/host"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// livePendingGoogleProvisionReconciler is the narrow desired durable seam:
// Setup may resume only a committed, unassigned discovery generation and must
// distinguish it from an orphaned account-scoped pending credential.
type livePendingGoogleProvisionReconciler interface {
	ResolvePendingGoogleProvision(context.Context, identity.AccountID) (provider.GoogleDiscovery, bool, error)
}

func TestLiveGoogleSetupAssignsFreshExplicitLogicalMailboxAtomically(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	var before int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_logical_mailboxes WHERE account_id=$1", liveAccount.String()).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if before != 0 {
		t.Fatalf("EnsureAccount seeded %d logical mailboxes", before)
	}
	pending := provider.PendingGoogleProvision{Account: liveAccount, ProviderIdentity: "fresh-assign@example.test", Mailboxes: googleSetupMailboxes(31)}
	discovery, err := repository.SavePendingGoogle(ctx, pending)
	if err != nil {
		t.Fatal(err)
	}
	assignment := provider.PendingGoogleAssignment{LogicalMailboxID: logical, Handles: googleDiscoveryHandles(discovery)}
	if err := repository.ValidatePendingGoogleAssignment(ctx, liveAccount, assignment); err != nil {
		t.Fatalf("fresh explicit logical assignment validation = %v", err)
	}
	assigned, err := repository.AssignPendingGoogle(ctx, liveAccount, assignment)
	if err != nil {
		t.Fatalf("fresh explicit logical assignment = %v", err)
	}
	if len(assigned.Mailboxes) != len(discovery.Mailboxes) {
		t.Fatalf("assigned discovery = %#v", assigned)
	}
	var logicalRows, configRows, mailboxRows int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_logical_mailboxes WHERE account_id=$1 AND id=$2", liveAccount.String(), logical.Bytes()).Scan(&logicalRows); err != nil {
		t.Fatal(err)
	}
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_provider_session_configs WHERE account_id=$1 AND logical_mailbox=$2 AND enabled", liveAccount.String(), logical.Bytes()).Scan(&configRows); err != nil {
		t.Fatal(err)
	}
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_provider_mailboxes WHERE account_id=$1 AND logical_mailbox=$2 AND active", liveAccount.String(), logical.Bytes()).Scan(&mailboxRows); err != nil {
		t.Fatal(err)
	}
	if logicalRows != 1 || configRows != 1 || mailboxRows != len(discovery.Mailboxes) {
		t.Fatalf("fresh assignment was not atomically configured: logical=%d config=%d mailboxes=%d", logicalRows, configRows, mailboxRows)
	}
	if err := repository.ValidatePendingGoogleAssignment(ctx, liveAccount, assignment); !errors.Is(err, provider.ErrConflict) {
		t.Fatalf("configured explicit logical target = %v, want conflict", err)
	}
}

// This full provider Setup owner begins with EnsureAccount-only state and a
// real encrypted Postgres SecretStore. It catches the ordering dependency
// between the mailbox-scoped OAuth secret foreign key and logical-mailbox
// materialization, including the bounded reservation left after a secret Put
// failure.
func TestLiveGoogleSetupReservesFreshLogicalBeforePromotingCredential(t *testing.T) {
	t.Run("fresh assignment promotes real mailbox secret", func(t *testing.T) {
		repository, logical := liveRepository(t)
		store := newGoogleSetupPostgresSecretStore(t, repository)
		setup := newGoogleSetupIntegration(t, &googleSetupIntegrationTransport{}, store, repository, &googleSetupIntegrationReconfigurer{}, &googleSetupIntegrationOpener{})
		result, err := setup.ProvisionGoogle(context.Background(), liveAccount, googleSetupIntegrationAuthorization())
		if err != nil {
			t.Fatalf("provision = %v", err)
		}
		assigned, err := setup.AssignGoogleMailboxes(context.Background(), liveAccount, []provider.GoogleMailboxAssignment{{LogicalMailboxID: logical, Handle: result.Mailboxes[0].Handle}})
		if err != nil || len(assigned) != 1 {
			t.Fatalf("fresh account assignment = %#v, %v", assigned, err)
		}
		logicalRows, configRows, mailboxRows := googleSetupAssignmentRows(t, repository, logical)
		if logicalRows != 1 || configRows != 1 || mailboxRows != 1 {
			t.Fatalf("fresh account assignment rows = logical=%d config=%d provider=%d", logicalRows, configRows, mailboxRows)
		}
		mailboxRef, err := secrets.NewMailboxSecretRef(liveAccount, logical, secrets.SecretKindProviderOAuthCredential)
		if err != nil {
			t.Fatal(err)
		}
		credential, err := store.Get(context.Background(), mailboxRef)
		if err != nil || len(credential) == 0 {
			t.Fatalf("promoted mailbox credential = bytes:%d err:%v", len(credential), err)
		}
		for index := range credential {
			credential[index] = 0
		}
	})

	t.Run("post-reservation secret failure leaves no configuration and exact retry succeeds", func(t *testing.T) {
		repository, logical := liveRepository(t)
		durable := newGoogleSetupPostgresSecretStore(t, repository)
		mailboxRef, err := secrets.NewMailboxSecretRef(liveAccount, logical, secrets.SecretKindProviderOAuthCredential)
		if err != nil {
			t.Fatal(err)
		}
		store := &googleSetupFailingMailboxPutStore{SecretStore: durable, failRef: mailboxRef, fail: true}
		setup := newGoogleSetupIntegration(t, &googleSetupIntegrationTransport{}, store, repository, &googleSetupIntegrationReconfigurer{}, &googleSetupIntegrationOpener{})
		result, err := setup.ProvisionGoogle(context.Background(), liveAccount, googleSetupIntegrationAuthorization())
		if err != nil {
			t.Fatalf("provision = %v", err)
		}
		assignment := []provider.GoogleMailboxAssignment{{LogicalMailboxID: logical, Handle: result.Mailboxes[0].Handle}}
		if _, err := setup.AssignGoogleMailboxes(context.Background(), liveAccount, assignment); !errors.Is(err, provider.ErrUnavailable) {
			t.Fatalf("post-reservation secret failure = %v", err)
		}
		logicalRows, configRows, mailboxRows := googleSetupAssignmentRows(t, repository, logical)
		if logicalRows != 1 || configRows != 0 || mailboxRows != 0 {
			t.Fatalf("failed secret promotion rows = logical=%d config=%d provider=%d", logicalRows, configRows, mailboxRows)
		}
		if credential, getErr := durable.Get(context.Background(), mailboxRef); !errors.Is(getErr, secrets.ErrNotFound) || len(credential) != 0 {
			for index := range credential {
				credential[index] = 0
			}
			t.Fatalf("failed secret promotion persisted a mailbox credential: bytes:%d err:%v", len(credential), getErr)
		}

		store.fail = false
		assigned, err := setup.AssignGoogleMailboxes(context.Background(), liveAccount, assignment)
		if err != nil || len(assigned) != 1 {
			t.Fatalf("exact retry after reservation = %#v, %v", assigned, err)
		}
		logicalRows, configRows, mailboxRows = googleSetupAssignmentRows(t, repository, logical)
		if logicalRows != 1 || configRows != 1 || mailboxRows != 1 {
			t.Fatalf("retry rows = logical=%d config=%d provider=%d", logicalRows, configRows, mailboxRows)
		}
	})
}

func TestLiveGoogleSetupConcurrentFreshExplicitAssignmentCreatesOneConfiguration(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	pending := provider.PendingGoogleProvision{Account: liveAccount, ProviderIdentity: "fresh-concurrent@example.test", Mailboxes: googleSetupMailboxes(51)}
	discovery, err := repository.SavePendingGoogle(ctx, pending)
	if err != nil {
		t.Fatal(err)
	}
	assignment := provider.PendingGoogleAssignment{LogicalMailboxID: logical, Handles: googleDiscoveryHandles(discovery)}
	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, assignErr := repository.AssignPendingGoogle(context.Background(), liveAccount, assignment)
			results <- assignErr
		}()
	}
	successes := 0
	for range 2 {
		if err := <-results; err == nil {
			successes++
		}
	}
	if successes != 1 {
		t.Fatalf("concurrent fresh assignment successes = %d, want exactly one", successes)
	}
	var logicalRows, configRows, mailboxRows int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_logical_mailboxes WHERE account_id=$1 AND id=$2", liveAccount.String(), logical.Bytes()).Scan(&logicalRows); err != nil {
		t.Fatal(err)
	}
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_provider_session_configs WHERE account_id=$1 AND logical_mailbox=$2", liveAccount.String(), logical.Bytes()).Scan(&configRows); err != nil {
		t.Fatal(err)
	}
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_provider_mailboxes WHERE account_id=$1 AND logical_mailbox=$2 AND active", liveAccount.String(), logical.Bytes()).Scan(&mailboxRows); err != nil {
		t.Fatal(err)
	}
	if logicalRows != 1 || configRows != 1 || mailboxRows != len(discovery.Mailboxes) {
		t.Fatalf("concurrent fresh assignment durable rows = logical=%d config=%d mailboxes=%d", logicalRows, configRows, mailboxRows)
	}
}

// Prepare and Assign share the same reservation lock order. This owner races
// the pre-secret reservation with the direct assignment path so a future
// ordering change cannot leave either transaction waiting beyond its bounded
// request context.
func TestLiveGoogleSetupConcurrentPreparationAndAssignmentAreBounded(t *testing.T) {
	repository, logical := liveRepository(t)
	pending := provider.PendingGoogleProvision{Account: liveAccount, ProviderIdentity: "prepare-assign-concurrent@example.test", Mailboxes: googleSetupMailboxes(61)}
	discovery, err := repository.SavePendingGoogle(context.Background(), pending)
	if err != nil {
		t.Fatal(err)
	}
	assignment := provider.PendingGoogleAssignment{LogicalMailboxID: logical, Handles: googleDiscoveryHandles(discovery)}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	type outcome struct {
		prepare bool
		err     error
	}
	results := make(chan outcome, 2)
	go func() {
		results <- outcome{prepare: true, err: repository.PreparePendingGoogleAssignment(ctx, liveAccount, assignment)}
	}()
	go func() {
		_, assignErr := repository.AssignPendingGoogle(ctx, liveAccount, assignment)
		results <- outcome{err: assignErr}
	}()
	prepareErr := error(nil)
	assignErr := error(nil)
	for range 2 {
		select {
		case result := <-results:
			if result.prepare {
				prepareErr = result.err
			} else {
				assignErr = result.err
			}
		case <-ctx.Done():
			t.Fatalf("concurrent prepare/assign did not complete: %v", ctx.Err())
		}
	}
	if assignErr != nil {
		t.Fatalf("direct assignment = %v", assignErr)
	}
	if prepareErr != nil && !errors.Is(prepareErr, provider.ErrConflict) {
		t.Fatalf("concurrent reservation = %v", prepareErr)
	}
	logicalRows, configRows, mailboxRows := googleSetupAssignmentRows(t, repository, logical)
	if logicalRows != 1 || configRows != 1 || mailboxRows != len(discovery.Mailboxes) {
		t.Fatalf("concurrent reservation rows = logical=%d config=%d provider=%d", logicalRows, configRows, mailboxRows)
	}
}

func TestLiveGoogleSetupReconcilesOnlyDurablyPendingProvision(t *testing.T) {
	t.Run("committed discovery", func(t *testing.T) {
		repository, _ := liveRepository(t)
		pending := provider.PendingGoogleProvision{Account: liveAccount, ProviderIdentity: "reconcile@example.test", Mailboxes: googleSetupMailboxes(71)}
		discovery, err := repository.SavePendingGoogle(context.Background(), pending)
		if err != nil {
			t.Fatal(err)
		}
		reconciler, ok := any(repository).(livePendingGoogleProvisionReconciler)
		if !ok {
			t.Fatal("repository does not expose pending Google provision reconciliation")
		}
		resolved, found, err := reconciler.ResolvePendingGoogleProvision(context.Background(), liveAccount)
		if err != nil || !found || resolved.ProviderIdentity != "reconcile@example.test" || len(resolved.Mailboxes) != len(discovery.Mailboxes) {
			t.Fatalf("durably committed pending discovery = %#v found=%t err=%v", resolved, found, err)
		}
		for _, mailbox := range resolved.Mailboxes {
			if mailbox.Handle == "" || mailbox.Handle == "INBOX" || mailbox.Role == "" {
				t.Fatalf("reconciliation leaked provider mailbox coordinates: %#v", mailbox)
			}
		}
	})

	t.Run("orphan has no durable discovery", func(t *testing.T) {
		repository, _ := liveRepository(t)
		reconciler, ok := any(repository).(livePendingGoogleProvisionReconciler)
		if !ok {
			t.Fatal("repository does not expose pending Google provision reconciliation")
		}
		resolved, found, err := reconciler.ResolvePendingGoogleProvision(context.Background(), liveAccount)
		if err != nil || found || len(resolved.Mailboxes) != 0 || resolved.ProviderIdentity != "" {
			t.Fatalf("orphan durable reconciliation = %#v found=%t err=%v", resolved, found, err)
		}
	})
}

// This is the Task 3 durable Gmail-setup owner. It proves the repository does
// not manufacture an active session before explicit handle assignment, and
// preserves the independently-versioned provider views Task 3 mutation
// resolution later consumes.
func TestLiveGoogleSetupPersistsCurrentBoundedDiscoveryAndExplicitAssignment(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	ensureGoogleSetupLogical(t, repository, logical)
	first := provider.PendingGoogleProvision{
		Account:          liveAccount,
		ProviderIdentity: "user@example.test",
		Mailboxes:        googleSetupMailboxes(1),
	}
	discovery, err := repository.SavePendingGoogle(ctx, first)
	if err != nil {
		t.Fatalf("SavePendingGoogle() = %v", err)
	}
	if discovery.ProviderIdentity != first.ProviderIdentity || len(discovery.Mailboxes) != len(first.Mailboxes) {
		t.Fatalf("safe discovery = %#v", discovery)
	}
	for _, mailbox := range discovery.Mailboxes {
		if mailbox.Handle == "" || mailbox.Role == "" {
			t.Fatalf("discovery leaked raw provider state: %#v", mailbox)
		}
	}
	if _, err := repository.LoadGoogleMailboxSetup(ctx, liveAccount, logical); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("discovery activated runtime state: %v", err)
	}

	if _, err := repository.SavePendingGoogle(ctx, first); !errors.Is(err, provider.ErrConflict) {
		t.Fatalf("duplicate normalized Google identity = %v", err)
	}
	foreign := mustAccountID("00000000-0000-0000-0000-000000000099")
	if err := repository.ValidatePendingGoogleAssignment(ctx, foreign, provider.PendingGoogleAssignment{LogicalMailboxID: logical, Handles: []string{googleSetupHandle(1)}}); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("foreign account observed setup state: %v", err)
	}

	assignment := provider.PendingGoogleAssignment{LogicalMailboxID: logical, Handles: googleSetupHandles(1, 9)}
	if err := repository.ValidatePendingGoogleAssignment(ctx, liveAccount, assignment); err != nil {
		t.Fatalf("ValidatePendingGoogleAssignment() = %v", err)
	}
	assigned, err := repository.AssignPendingGoogle(ctx, liveAccount, assignment)
	if err != nil {
		t.Fatalf("AssignPendingGoogle() = %v", err)
	}
	if len(assigned.Mailboxes) != 9 {
		t.Fatalf("assigned safe result = %#v", assigned)
	}
	snapshot, err := repository.LoadGoogleMailboxSetup(ctx, liveAccount, logical)
	if err != nil {
		t.Fatalf("LoadGoogleMailboxSetup() = %v", err)
	}
	if snapshot.AuthorityEpoch != 1 || snapshot.ProviderIdentity != "user@example.test" || len(snapshot.Mailboxes) != 9 || snapshot.Session.IMAPUsername != "user@example.test" || snapshot.Session.SMTPUsername != "user@example.test" {
		t.Fatalf("active Gmail setup = %#v", snapshot)
	}
	roles := map[provider.SpecialUse]int{}
	for _, mailbox := range snapshot.Mailboxes {
		if mailbox.ProviderMailbox.ID == "" || mailbox.ProviderMailbox.Epoch == 0 {
			t.Fatalf("incomplete durable role mailbox = %#v", mailbox)
		}
		roles[mailbox.Role]++
	}
	for _, role := range []provider.SpecialUse{provider.SpecialUseInbox, provider.SpecialUseSent, provider.SpecialUseDrafts, provider.SpecialUseTrash, provider.SpecialUseJunk, provider.SpecialUseArchive, provider.SpecialUseAll} {
		if roles[role] != 1 {
			t.Fatalf("role %q count = %d", role, roles[role])
		}
	}
	if roles[provider.SpecialUseNone] != 2 {
		t.Fatalf("durable other role count = %d", roles[provider.SpecialUseNone])
	}
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "INBOX", 7); err != nil {
		t.Fatal(err)
	}
	snapshot, err = repository.LoadGoogleMailboxSetup(ctx, liveAccount, logical)
	if err != nil || snapshot.AuthorityEpoch != 1 || snapshot.ProviderMailboxEpoch("INBOX") != 7 || mailboxRole(snapshot, "INBOX") != provider.SpecialUseInbox {
		t.Fatalf("logical authority/provider epoch conflation = %#v, %v", snapshot, err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_provider_session_configs SET imap_username='mismatch@example.test' WHERE account_id=$1 AND logical_mailbox=$2", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.LoadGoogleMailboxSetup(ctx, liveAccount, logical); !errors.Is(err, provider.ErrConflict) {
		t.Fatalf("mismatched Gmail session identity = %v", err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_provider_session_configs SET imap_username='user@example.test' WHERE account_id=$1 AND logical_mailbox=$2", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "DELETE FROM node_provider_mailbox_roles WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id='INBOX' AND provider_epoch=7", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.LoadGoogleMailboxSetup(ctx, liveAccount, logical); !errors.Is(err, provider.ErrConflict) {
		t.Fatalf("missing active mailbox role yielded partial setup: %v", err)
	}
}

func TestLiveGoogleSetupRejectsDuplicateRolesStaleHandlesAndRollsBack(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	ensureGoogleSetupLogical(t, repository, logical)
	invalid := provider.PendingGoogleProvision{Account: liveAccount, ProviderIdentity: "roles@example.test", Mailboxes: []provider.PendingGoogleMailbox{
		{Handle: googleSetupHandle(11), ProviderMailboxID: "INBOX", DisplayName: "Inbox", Selectable: true, Role: provider.SpecialUseInbox},
		{Handle: googleSetupHandle(12), ProviderMailboxID: "Inbox-2", DisplayName: "Inbox 2", Selectable: true, Role: provider.SpecialUseInbox},
	}}
	if _, err := repository.SavePendingGoogle(ctx, invalid); !errors.Is(err, provider.ErrConflict) {
		t.Fatalf("duplicate selectable special-use role = %v", err)
	}
	if _, err := repository.LoadGoogleMailboxSetup(ctx, liveAccount, logical); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("invalid discovery created active state: %v", err)
	}
	valid := provider.PendingGoogleProvision{Account: liveAccount, ProviderIdentity: "roles@example.test", Mailboxes: []provider.PendingGoogleMailbox{{Handle: googleSetupHandle(13), ProviderMailboxID: "INBOX", DisplayName: "Inbox", Selectable: true, Role: provider.SpecialUseInbox}}}
	if _, err := repository.SavePendingGoogle(ctx, valid); err != nil {
		t.Fatal(err)
	}
	for _, assignment := range []provider.PendingGoogleAssignment{
		{LogicalMailboxID: logical, Handles: []string{googleSetupHandle(13), googleSetupHandle(13)}},
		{LogicalMailboxID: logical, Handles: []string{googleSetupHandle(14)}},
	} {
		if err := repository.ValidatePendingGoogleAssignment(ctx, liveAccount, assignment); err == nil {
			t.Fatalf("ValidatePendingGoogleAssignment(%#v) accepted invalid handle set", assignment)
		}
		if _, err := repository.LoadGoogleMailboxSetup(ctx, liveAccount, logical); !errors.Is(err, provider.ErrNotFound) {
			t.Fatalf("rejected assignment left partial state: %v", err)
		}
	}
}

func TestLiveGoogleSetupRejectsUnknownAccountAndCapsDiscoveryAndAssignment(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()

	pending := provider.PendingGoogleProvision{
		Account:          liveAccount,
		ProviderIdentity: "unknown-account@example.test",
		Mailboxes:        googleSetupMailboxes(100),
	}
	discovery, err := repository.SavePendingGoogle(ctx, pending)
	if err != nil {
		t.Fatal(err)
	}
	foreign := mustAccountID("00000000-0000-0000-0000-000000000098")
	assignment := provider.PendingGoogleAssignment{LogicalMailboxID: logical, Handles: googleDiscoveryHandles(discovery)}
	if err := repository.ValidatePendingGoogleAssignment(ctx, foreign, assignment); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("unknown account validation = %v", err)
	}
	if _, err := repository.AssignPendingGoogle(ctx, foreign, assignment); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("unknown account assignment = %v", err)
	}
	var foreignRows int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_logical_mailboxes WHERE account_id=$1", foreign.String()).Scan(&foreignRows); err != nil {
		t.Fatal(err)
	}
	if foreignRows != 0 {
		t.Fatalf("unknown account assignment created %d logical rows", foreignRows)
	}

}

func TestLiveGoogleSetupCapsDiscoveryAndAssignment(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	ensureGoogleSetupLogical(t, repository, logical)

	exact := provider.PendingGoogleProvision{Account: liveAccount, ProviderIdentity: "exact-cap@example.test", Mailboxes: googleSetupMailboxRange(200, 1)}
	if result, err := repository.SavePendingGoogle(ctx, exact); err != nil || len(result.Mailboxes) != 200 {
		t.Fatalf("200 mailbox discovery = %#v, %v", result, err)
	}
	over := provider.PendingGoogleProvision{Account: liveAccount, ProviderIdentity: "over-cap@example.test", Mailboxes: googleSetupMailboxRange(201, 2)}
	if _, err := repository.SavePendingGoogle(ctx, over); !errors.Is(err, provider.ErrResourceLimit) {
		t.Fatalf("201 mailbox discovery = %v", err)
	}
	tooManyHandles := googleSetupHandlesFromPendingMailboxes(exact.Mailboxes)
	tooManyHandles = append(tooManyHandles, googleSetupRangeHandle(250))
	if err := repository.ValidatePendingGoogleAssignment(ctx, liveAccount, provider.PendingGoogleAssignment{LogicalMailboxID: logical, Handles: tooManyHandles}); !errors.Is(err, provider.ErrResourceLimit) {
		t.Fatalf("201 mailbox assignment = %v", err)
	}
}

func TestLiveGoogleSetupRejectsConfiguredLogicalDuringReadOnlyValidation(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	ensureGoogleSetupLogical(t, repository, logical)
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "existing-provider-mailbox", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_provider_session_configs(account_id,logical_mailbox,provider_kind,imap_username,smtp_username,enabled) VALUES($1,$2,'gmail','existing@example.test','existing@example.test',true)", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	pending := provider.PendingGoogleProvision{Account: liveAccount, ProviderIdentity: "configured-target@example.test", Mailboxes: googleSetupMailboxes(40)}
	discovery, err := repository.SavePendingGoogle(ctx, pending)
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.ValidatePendingGoogleAssignment(ctx, liveAccount, provider.PendingGoogleAssignment{LogicalMailboxID: logical, Handles: googleDiscoveryHandles(discovery)}); !errors.Is(err, provider.ErrConflict) {
		t.Fatalf("configured logical validation = %v", err)
	}
}

func TestLiveGoogleSetupResolvesOnlyExactCommittedAssignment(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	ensureGoogleSetupLogical(t, repository, logical)
	pending := provider.PendingGoogleProvision{Account: liveAccount, ProviderIdentity: "resume@example.test", Mailboxes: googleSetupMailboxes(60)}
	discovery, err := repository.SavePendingGoogle(ctx, pending)
	if err != nil {
		t.Fatal(err)
	}
	assignment := provider.PendingGoogleAssignment{LogicalMailboxID: logical, Handles: googleDiscoveryHandles(discovery)}
	if _, err := repository.AssignPendingGoogle(ctx, liveAccount, assignment); err != nil {
		t.Fatal(err)
	}
	resolved, exact, err := repository.ResolveCommittedGoogleAssignment(ctx, liveAccount, assignment)
	if err != nil || !exact || resolved.ProviderIdentity != pending.ProviderIdentity || len(resolved.Mailboxes) != len(discovery.Mailboxes) {
		t.Fatalf("exact committed assignment = %#v exact=%t err=%v", resolved, exact, err)
	}
	alteredHandles := provider.PendingGoogleAssignment{LogicalMailboxID: logical, Handles: append([]string(nil), assignment.Handles...)}
	alteredHandles.Handles[0] = googleSetupHandle(90)
	if _, exact, err := repository.ResolveCommittedGoogleAssignment(ctx, liveAccount, alteredHandles); err != nil || exact {
		t.Fatalf("altered committed handles = exact=%t err=%v", exact, err)
	}
	otherLogical := logicalMailboxID(t, []byte("11111111111111111111111111111111"))
	ensureGoogleSetupLogical(t, repository, otherLogical)
	if _, exact, err := repository.ResolveCommittedGoogleAssignment(ctx, liveAccount, provider.PendingGoogleAssignment{LogicalMailboxID: otherLogical, Handles: assignment.Handles}); err != nil || exact {
		t.Fatalf("altered committed target = exact=%t err=%v", exact, err)
	}
	if _, err := repository.pool.Exec(ctx, "DELETE FROM node_provider_mailboxes WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id='INBOX' AND epoch=1", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	if _, exact, err := repository.ResolveCommittedGoogleAssignment(ctx, liveAccount, assignment); err != nil || exact {
		t.Fatalf("partial active committed assignment = exact=%t err=%v", exact, err)
	}
}

// This owner joins the real database generation with a retained pending
// credential across a reconstructed Setup. The wrapper simulates only the
// response-loss boundary; all durable reads and successful writes use the
// production Repository.
func TestLiveGoogleSetupReconstructsProvisionAfterAmbiguousPersistence(t *testing.T) {
	for _, tc := range []struct {
		name        string
		firstSave   func(*googleSetupSaveOutcomeRepository)
		assertRetry func(*testing.T, provider.GoogleProvisionResult, *googleSetupSaveOutcomeRepository, *googleSetupIntegrationSecrets, *googleSetupIntegrationTransport, *googleSetupIntegrationOpener)
	}{
		{
			name: "committed discovery resumes without OAuth replay",
			firstSave: func(repository *googleSetupSaveOutcomeRepository) {
				repository.commitThenUnavailable = true
			},
			assertRetry: func(t *testing.T, result provider.GoogleProvisionResult, repository *googleSetupSaveOutcomeRepository, store *googleSetupIntegrationSecrets, transport *googleSetupIntegrationTransport, opener *googleSetupIntegrationOpener) {
				t.Helper()
				if result.ProviderIdentity != "integration@example.test" || len(result.Mailboxes) != 1 || result.Mailboxes[0].Handle == "" || result.Mailboxes[0].Handle == "INBOX" || result.Mailboxes[0].Role != "inbox" {
					t.Fatalf("resumed discovery is not the exact safe shape: %#v", result)
				}
				if repository.realSaveCalls != 1 || repository.resolveCalls != 1 || store.deletes != 0 || transport.exchangeCalls != 1 || transport.profileCalls != 1 || opener.discoverCalls() != 1 {
					t.Fatalf("committed discovery replayed OAuth or changed private state: saves=%d resolves=%d deletes=%d exchanges=%d profiles=%d discoveries=%d", repository.realSaveCalls, repository.resolveCalls, store.deletes, transport.exchangeCalls, transport.profileCalls, opener.discoverCalls())
				}
			},
		},
		{
			name: "proven orphan deletes before bounded fresh provision",
			firstSave: func(repository *googleSetupSaveOutcomeRepository) {
				repository.skipSave = true
			},
			assertRetry: func(t *testing.T, result provider.GoogleProvisionResult, repository *googleSetupSaveOutcomeRepository, store *googleSetupIntegrationSecrets, transport *googleSetupIntegrationTransport, opener *googleSetupIntegrationOpener) {
				t.Helper()
				if result.ProviderIdentity != "integration@example.test" || len(result.Mailboxes) != 1 || result.Mailboxes[0].Handle == "" {
					t.Fatalf("fresh orphan recovery result = %#v", result)
				}
				if repository.realSaveCalls != 1 || repository.resolveCalls != 1 || store.deletes != 1 || transport.exchangeCalls != 2 || transport.profileCalls != 2 || opener.discoverCalls() != 2 {
					t.Fatalf("orphan recovery did not delete before one fresh bounded provision: saves=%d resolves=%d deletes=%d exchanges=%d profiles=%d discoveries=%d", repository.realSaveCalls, repository.resolveCalls, store.deletes, transport.exchangeCalls, transport.profileCalls, opener.discoverCalls())
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repository, _ := liveRepository(t)
			store := newGoogleSetupIntegrationSecrets()
			transport := &googleSetupIntegrationTransport{}
			opener := &googleSetupIntegrationOpener{}
			reconfigurer := &googleSetupIntegrationReconfigurer{}
			wrapped := &googleSetupSaveOutcomeRepository{GoogleSetupRepository: repository}
			tc.firstSave(wrapped)
			first := newGoogleSetupIntegration(t, transport, store, wrapped, reconfigurer, opener)
			if _, err := first.ProvisionGoogle(context.Background(), liveAccount, googleSetupIntegrationAuthorization()); !errors.Is(err, provider.ErrUnavailable) {
				t.Fatalf("ambiguous first persistence = %v", err)
			}
			wrapped.commitThenUnavailable, wrapped.skipSave = false, false
			restarted := newGoogleSetupIntegration(t, transport, store, wrapped, reconfigurer, opener)
			result, err := restarted.ProvisionGoogle(context.Background(), liveAccount, googleSetupIntegrationAuthorization())
			if err != nil {
				t.Fatalf("reconstructed provision recovery = %v", err)
			}
			tc.assertRetry(t, result, wrapped, store, transport, opener)
		})
	}
}

func TestLiveGoogleSetupReconstructsProvisionWithCanonicalDiscoveryOrder(t *testing.T) {
	repository, _ := liveRepository(t)
	store := newGoogleSetupIntegrationSecrets()
	transport := &googleSetupIntegrationTransport{}
	opener := &googleSetupIntegrationOpener{catalog: provider.MailboxCatalog{Mailboxes: []provider.ProviderMailboxDescriptor{
		{ID: "three", DisplayName: "Three", Selectable: true, SpecialUse: provider.SpecialUseNone},
		{ID: "one", DisplayName: "One", Selectable: true, SpecialUse: provider.SpecialUseInbox},
		{ID: "two", DisplayName: "Two", Selectable: true, SpecialUse: provider.SpecialUseSent},
	}}}
	wrapped := &googleSetupSaveOutcomeRepository{
		GoogleSetupRepository: repository,
		commitThenUnavailable: true,
		mutateProvisionForTest: func(input provider.PendingGoogleProvision) provider.PendingGoogleProvision {
			input.Mailboxes[0].Handle = googleSetupHandle(3)
			input.Mailboxes[1].Handle = googleSetupHandle(1)
			input.Mailboxes[2].Handle = googleSetupHandle(2)
			return input
		},
	}
	first := newGoogleSetupIntegration(t, transport, store, wrapped, &googleSetupIntegrationReconfigurer{}, opener)
	if _, err := first.ProvisionGoogle(context.Background(), liveAccount, googleSetupIntegrationAuthorization()); !errors.Is(err, provider.ErrUnavailable) {
		t.Fatalf("ambiguous nonlexical discovery persistence = %v", err)
	}
	if len(wrapped.firstDiscovery.Mailboxes) != 3 || wrapped.firstDiscovery.Mailboxes[0].Handle > wrapped.firstDiscovery.Mailboxes[1].Handle || wrapped.firstDiscovery.Mailboxes[1].Handle > wrapped.firstDiscovery.Mailboxes[2].Handle {
		t.Fatalf("first public discovery was not canonicalized by handle: %#v", wrapped.firstDiscovery)
	}
	wrapped.commitThenUnavailable = false
	restarted := newGoogleSetupIntegration(t, transport, store, wrapped, &googleSetupIntegrationReconfigurer{}, opener)
	result, err := restarted.ProvisionGoogle(context.Background(), liveAccount, googleSetupIntegrationAuthorization())
	if err != nil {
		t.Fatalf("reconstructed nonlexical discovery = %v", err)
	}
	if !sameGoogleProvisionOrder(result, wrapped.firstDiscovery) {
		t.Fatalf("reconstructed discovery reordered handles: first=%#v resumed=%#v", wrapped.firstDiscovery, result)
	}
	if transport.exchangeCalls != 1 || transport.profileCalls != 1 || opener.discoverCalls() != 1 {
		t.Fatalf("ordered reconstruction replayed OAuth/discovery: exchanges=%d profiles=%d discoveries=%d", transport.exchangeCalls, transport.profileCalls, opener.discoverCalls())
	}
}

// This integration owner keeps Setup's recovery dispatch coupled to the real
// repository's validation result, rather than relying on a fake error shape.
func TestLiveGoogleSetupFullRetryResumesPostCommitFailure(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure func(*googleSetupIntegrationSecrets, *googleSetupIntegrationReconfigurer)
		recover   func(*googleSetupIntegrationSecrets, *googleSetupIntegrationReconfigurer)
	}{
		{
			name: "pending cleanup failure",
			configure: func(store *googleSetupIntegrationSecrets, _ *googleSetupIntegrationReconfigurer) {
				store.deleteErr = errors.New("cleanup unavailable")
			},
			recover: func(store *googleSetupIntegrationSecrets, _ *googleSetupIntegrationReconfigurer) {
				store.deleteErr = nil
			},
		},
		{
			name: "runtime reconfiguration failure",
			configure: func(_ *googleSetupIntegrationSecrets, reconfigurer *googleSetupIntegrationReconfigurer) {
				reconfigurer.err = errors.New("runtime unavailable")
			},
			recover: func(_ *googleSetupIntegrationSecrets, reconfigurer *googleSetupIntegrationReconfigurer) {
				reconfigurer.err = nil
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repository, logical := liveRepository(t)
			ensureGoogleSetupLogical(t, repository, logical)
			store := newGoogleSetupIntegrationSecrets()
			reconfigurer := &googleSetupIntegrationReconfigurer{}
			setup := newGoogleSetupIntegration(t, &googleSetupIntegrationTransport{}, store, repository, reconfigurer, &googleSetupIntegrationOpener{})
			result, err := setup.ProvisionGoogle(context.Background(), liveAccount, googleSetupIntegrationAuthorization())
			if err != nil || len(result.Mailboxes) != 1 {
				t.Fatalf("ProvisionGoogle() = %#v, %v", result, err)
			}
			assignment := []provider.GoogleMailboxAssignment{{LogicalMailboxID: logical, Handle: result.Mailboxes[0].Handle}}
			tc.configure(store, reconfigurer)
			if _, err := setup.AssignGoogleMailboxes(context.Background(), liveAccount, assignment); !errors.Is(err, provider.ErrUnavailable) {
				t.Fatalf("first committed assignment = %v", err)
			}
			tc.recover(store, reconfigurer)
			resumed, err := setup.AssignGoogleMailboxes(context.Background(), liveAccount, assignment)
			if err != nil || len(resumed) != 1 || repositoryValidatePendingGoogleAssignment(t, repository, logical, result.Mailboxes[0].Handle) != provider.ErrConflict {
				t.Fatalf("exact real-repository retry = %#v, %v", resumed, err)
			}
		})
	}
}

func repositoryValidatePendingGoogleAssignment(t *testing.T, repository *Repository, logical identity.LogicalMailboxID, handle string) error {
	t.Helper()
	return repository.ValidatePendingGoogleAssignment(context.Background(), liveAccount, provider.PendingGoogleAssignment{LogicalMailboxID: logical, Handles: []string{handle}})
}

func newGoogleSetupIntegration(t *testing.T, transport *googleSetupIntegrationTransport, store secrets.SecretStore, repository provider.GoogleSetupRepository, reconfigurer provider.GoogleRuntimeReconfigurer, opener *googleSetupIntegrationOpener) *provider.Setup {
	t.Helper()
	setup, err := provider.NewGoogleSetup(provider.GoogleOAuthConfig{ClientID: "client.apps.googleusercontent.com", RedirectURI: "https://node.example.test/oauth/google"}, &http.Client{Transport: transport}, nil, secrets.CorePort(store), repository, reconfigurer, opener)
	if err != nil {
		t.Fatal(err)
	}
	return setup
}

func googleSetupIntegrationAuthorization() provider.GoogleAuthorizationCode {
	return provider.GoogleAuthorizationCode{AuthorizationCode: "synthetic-authorization-code", ClientID: "client.apps.googleusercontent.com", CodeVerifier: strings.Repeat("a", 64), RedirectURI: "https://node.example.test/oauth/google"}
}

type googleSetupLiveMasterKeySource struct{}

func (googleSetupLiveMasterKeySource) LoadMasterKeys() (secrets.KeySet, error) {
	keys := secrets.KeySet{CurrentVersion: 1}
	for index := range keys.Current {
		keys.Current[index] = byte(index + 1)
	}
	return keys, nil
}

func newGoogleSetupPostgresSecretStore(t *testing.T, repository *Repository) *secrets.PostgresSecretStore {
	t.Helper()
	store, err := repository.NewSecretStore(context.Background(), googleSetupLiveMasterKeySource{}, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	return store
}

type googleSetupFailingMailboxPutStore struct {
	secrets.SecretStore
	failRef secrets.SecretRef
	fail    bool
}

func (store *googleSetupFailingMailboxPutStore) Put(ctx context.Context, ref secrets.SecretRef, value []byte) error {
	if store.fail && ref == store.failRef {
		return errors.New("synthetic mailbox credential persistence failure")
	}
	return store.SecretStore.Put(ctx, ref, value)
}

func googleSetupAssignmentRows(t *testing.T, repository *Repository, logical identity.LogicalMailboxID) (logicalRows, configRows, mailboxRows int) {
	t.Helper()
	ctx := context.Background()
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_logical_mailboxes WHERE account_id=$1 AND id=$2", liveAccount.String(), logical.Bytes()).Scan(&logicalRows); err != nil {
		t.Fatal(err)
	}
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_provider_session_configs WHERE account_id=$1 AND logical_mailbox=$2", liveAccount.String(), logical.Bytes()).Scan(&configRows); err != nil {
		t.Fatal(err)
	}
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_provider_mailboxes WHERE account_id=$1 AND logical_mailbox=$2 AND active", liveAccount.String(), logical.Bytes()).Scan(&mailboxRows); err != nil {
		t.Fatal(err)
	}
	return logicalRows, configRows, mailboxRows
}

type googleSetupSaveOutcomeRepository struct {
	provider.GoogleSetupRepository
	commitThenUnavailable  bool
	skipSave               bool
	mutateProvisionForTest func(provider.PendingGoogleProvision) provider.PendingGoogleProvision
	firstDiscovery         provider.GoogleDiscovery
	saveCalls              int
	realSaveCalls          int
	resolveCalls           int
}

func (repository *googleSetupSaveOutcomeRepository) SavePendingGoogle(ctx context.Context, input provider.PendingGoogleProvision) (provider.GoogleDiscovery, error) {
	repository.saveCalls++
	if repository.skipSave {
		return provider.GoogleDiscovery{}, provider.ErrUnavailable
	}
	if repository.mutateProvisionForTest != nil {
		input = repository.mutateProvisionForTest(input)
	}
	discovery, err := repository.GoogleSetupRepository.SavePendingGoogle(ctx, input)
	if err != nil {
		return provider.GoogleDiscovery{}, err
	}
	repository.realSaveCalls++
	repository.firstDiscovery = discovery
	if repository.commitThenUnavailable {
		return provider.GoogleDiscovery{}, provider.ErrUnavailable
	}
	return discovery, nil
}

func sameGoogleProvisionOrder(result provider.GoogleProvisionResult, discovery provider.GoogleDiscovery) bool {
	if result.ProviderIdentity != discovery.ProviderIdentity || len(result.Mailboxes) != len(discovery.Mailboxes) {
		return false
	}
	for index := range result.Mailboxes {
		if result.Mailboxes[index] != discovery.Mailboxes[index] {
			return false
		}
	}
	return true
}

func (repository *googleSetupSaveOutcomeRepository) ResolvePendingGoogleProvision(ctx context.Context, account identity.AccountID) (provider.GoogleDiscovery, bool, error) {
	repository.resolveCalls++
	return repository.GoogleSetupRepository.ResolvePendingGoogleProvision(ctx, account)
}

type googleSetupIntegrationTransport struct{ exchangeCalls, profileCalls int }

func (transport *googleSetupIntegrationTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	switch request.URL.String() {
	case "https://oauth2.googleapis.com/token":
		transport.exchangeCalls++
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"access_token":"integration-access-token","refresh_token":"integration-refresh-token","token_type":"Bearer","expires_in":3600,"scope":"https://mail.google.com/"}`))}, nil
	case "https://gmail.googleapis.com/gmail/v1/users/me/profile":
		transport.profileCalls++
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"emailAddress":"integration@example.test"}`))}, nil
	default:
		return nil, errors.New("unexpected Google endpoint")
	}
}

type googleSetupIntegrationOpener struct {
	session *googleSetupIntegrationSession
	catalog provider.MailboxCatalog
}

func (opener *googleSetupIntegrationOpener) Open(context.Context, provider.SessionConfig, host.SecretStore) (provider.ProviderSession, error) {
	if opener.session == nil {
		opener.session = &googleSetupIntegrationSession{catalog: opener.catalog}
	}
	return opener.session, nil
}

type googleSetupIntegrationSession struct {
	discovered int
	catalog    provider.MailboxCatalog
}

func (session *googleSetupIntegrationSession) DiscoverMailboxes(context.Context) (provider.MailboxCatalog, error) {
	session.discovered++
	if len(session.catalog.Mailboxes) != 0 {
		return session.catalog, nil
	}
	return provider.MailboxCatalog{Mailboxes: []provider.ProviderMailboxDescriptor{{ID: "INBOX", DisplayName: "Inbox", Selectable: true, SpecialUse: provider.SpecialUseInbox}}}, nil
}
func (*googleSetupIntegrationSession) Synchronize(context.Context, provider.SyncRequest) (provider.SyncPage, error) {
	return provider.SyncPage{}, nil
}
func (*googleSetupIntegrationSession) FetchPart(context.Context, provider.PartRequest) (provider.FetchedPart, error) {
	return nil, nil
}
func (*googleSetupIntegrationSession) Apply(context.Context, provider.Operation) (provider.OperationOutcome, error) {
	return provider.OperationOutcome{}, nil
}
func (*googleSetupIntegrationSession) WaitForChange(context.Context, provider.ChangeRequest) (provider.ChangeSignal, error) {
	return provider.ChangeSignal{}, nil
}
func (*googleSetupIntegrationSession) Capabilities() provider.ProviderCapabilities {
	return provider.ProviderCapabilities{}
}
func (*googleSetupIntegrationSession) Close() error { return nil }

func (opener *googleSetupIntegrationOpener) discoverCalls() int {
	if opener.session == nil {
		return 0
	}
	return opener.session.discovered
}

type googleSetupIntegrationSecrets struct {
	values    map[secrets.SecretRef][]byte
	deleteErr error
	deletes   int
}

func newGoogleSetupIntegrationSecrets() *googleSetupIntegrationSecrets {
	return &googleSetupIntegrationSecrets{values: make(map[secrets.SecretRef][]byte)}
}
func (store *googleSetupIntegrationSecrets) Put(_ context.Context, ref secrets.SecretRef, value []byte) error {
	store.values[ref] = append([]byte(nil), value...)
	return nil
}
func (store *googleSetupIntegrationSecrets) Get(_ context.Context, ref secrets.SecretRef) ([]byte, error) {
	value, ok := store.values[ref]
	if !ok {
		return nil, secrets.ErrNotFound
	}
	return append([]byte(nil), value...), nil
}
func (store *googleSetupIntegrationSecrets) Delete(_ context.Context, ref secrets.SecretRef) error {
	store.deletes++
	if store.deleteErr != nil {
		return store.deleteErr
	}
	delete(store.values, ref)
	return nil
}
func (*googleSetupIntegrationSecrets) Rotate(context.Context, secrets.KeyVersion) error { return nil }

type googleSetupIntegrationReconfigurer struct{ err error }

func (reconfigurer *googleSetupIntegrationReconfigurer) Reconfigure(context.Context, identity.AccountID) error {
	return reconfigurer.err
}

func ensureGoogleSetupLogical(t *testing.T, repository *Repository, logical identity.LogicalMailboxID) {
	t.Helper()
	if _, err := repository.pool.Exec(context.Background(), "INSERT INTO node_logical_mailboxes(account_id,id) VALUES($1,$2)", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
}

func googleSetupHandle(seed byte) string {
	value := make([]byte, 32)
	for index := range value {
		value[index] = seed
	}
	return base64.RawURLEncoding.EncodeToString(value)
}

func googleSetupHandles(start, end byte) []string {
	handles := make([]string, 0, int(end-start)+1)
	for seed := start; seed <= end; seed++ {
		handles = append(handles, googleSetupHandle(seed))
	}
	return handles
}

func googleSetupMailboxes(start byte) []provider.PendingGoogleMailbox {
	return []provider.PendingGoogleMailbox{
		{Handle: googleSetupHandle(start), ProviderMailboxID: "INBOX", DisplayName: "Inbox", Selectable: true, Role: provider.SpecialUseInbox},
		{Handle: googleSetupHandle(start + 1), ProviderMailboxID: "[Gmail]/Sent Mail", DisplayName: "Sent", Selectable: true, Role: provider.SpecialUseSent},
		{Handle: googleSetupHandle(start + 2), ProviderMailboxID: "[Gmail]/Drafts", DisplayName: "Drafts", Selectable: true, Role: provider.SpecialUseDrafts},
		{Handle: googleSetupHandle(start + 3), ProviderMailboxID: "[Gmail]/Trash", DisplayName: "Trash", Selectable: true, Role: provider.SpecialUseTrash},
		{Handle: googleSetupHandle(start + 4), ProviderMailboxID: "[Gmail]/Spam", DisplayName: "Junk", Selectable: true, Role: provider.SpecialUseJunk},
		{Handle: googleSetupHandle(start + 5), ProviderMailboxID: "[Gmail]/Archive", DisplayName: "Archive", Selectable: true, Role: provider.SpecialUseArchive},
		{Handle: googleSetupHandle(start + 6), ProviderMailboxID: "[Gmail]/All Mail", DisplayName: "All", Selectable: true, Role: provider.SpecialUseAll},
		{Handle: googleSetupHandle(start + 7), ProviderMailboxID: "Projects", DisplayName: "Projects", Selectable: true, Role: provider.SpecialUseNone},
		{Handle: googleSetupHandle(start + 8), ProviderMailboxID: "Receipts", DisplayName: "", Selectable: true, Role: provider.SpecialUseNone},
	}
}

func googleSetupMailboxRange(count int, start byte) []provider.PendingGoogleMailbox {
	mailboxes := make([]provider.PendingGoogleMailbox, count)
	for index := range mailboxes {
		mailboxes[index] = provider.PendingGoogleMailbox{Handle: googleSetupRangeHandle(int(start) + index), ProviderMailboxID: "mailbox-" + string(rune('a'+index%26)) + string(rune('a'+index/26)), DisplayName: "", Selectable: true, Role: provider.SpecialUseNone}
	}
	return mailboxes
}

func googleSetupRangeHandle(value int) string {
	encoded := make([]byte, 32)
	encoded[0], encoded[1], encoded[2], encoded[3] = byte(value>>24), byte(value>>16), byte(value>>8), byte(value)
	return base64.RawURLEncoding.EncodeToString(encoded)
}

func mailboxRole(snapshot GoogleMailboxSetup, id string) provider.SpecialUse {
	for _, mailbox := range snapshot.Mailboxes {
		if mailbox.ProviderMailbox.ID == id {
			return mailbox.Role
		}
	}
	return ""
}

func googleDiscoveryHandles(discovery provider.GoogleDiscovery) []string {
	handles := make([]string, len(discovery.Mailboxes))
	for index, mailbox := range discovery.Mailboxes {
		handles[index] = mailbox.Handle
	}
	return handles
}

func googleSetupHandlesFromPendingMailboxes(mailboxes []provider.PendingGoogleMailbox) []string {
	handles := make([]string, len(mailboxes))
	for index, mailbox := range mailboxes {
		handles[index] = mailbox.Handle
	}
	return handles
}

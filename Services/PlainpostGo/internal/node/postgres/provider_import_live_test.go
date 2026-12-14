package postgres

import (
	"context"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"sort"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestMailModeLiveRemoveErasesCredentialsAndOrphanMessages(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	store := liveSecretStore(t, repository)
	seedLiveImportedGmail(t, repository, store, liveAccount, logical, "ada@example.test")
	removed, err := repository.RemoveProviderImport(ctx, liveAccount, logical, "ada@example.test")
	if err != nil || !removed {
		t.Fatalf("removed=%v err=%v", removed, err)
	}
	var secrets, messages, identities int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_secrets WHERE account_id=$1 AND logical_mailbox=$2", liveAccount.String(), logical.Bytes()).Scan(&secrets); err != nil {
		t.Fatal(err)
	}
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_messages WHERE account_id=$1", liveAccount.String()).Scan(&messages); err != nil {
		t.Fatal(err)
	}
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_google_provider_identities WHERE account_id=$1 AND provider_identity_normalized=$2", liveAccount.String(), "ada@example.test").Scan(&identities); err != nil {
		t.Fatal(err)
	}
	if secrets != 0 || messages != 0 || identities != 0 {
		t.Fatalf("secrets=%d messages=%d identities=%d after remove", secrets, messages, identities)
	}
	for _, table := range []string{"node_logical_mailboxes", "node_provider_imports", "node_provider_session_configs", "node_provider_mailboxes", "node_memberships", "node_threads", "node_projection_changes"} {
		var remaining int
		if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM "+table+" WHERE account_id=$1", liveAccount.String()).Scan(&remaining); err != nil || remaining != 0 {
			t.Fatalf("%s retained %d rows (%v)", table, remaining, err)
		}
	}
	if removed, err := repository.RemoveProviderImport(ctx, liveAccount, logical, "ada@example.test"); err != nil || removed {
		t.Fatalf("second remove removed=%v err=%v, want absent", removed, err)
	}
}

func TestMailModeLiveReimportAfterRemoveIsCreated(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	store := liveSecretStore(t, repository)
	seedLiveImportedGmail(t, repository, store, liveAccount, logical, "ada@example.test")
	if found, err := repository.DisableProviderImport(ctx, liveAccount, logical, "grace@example.test"); !errors.Is(err, provider.ErrAuthentication) || found {
		t.Fatalf("disable with the wrong identity found=%v err=%v", found, err)
	}
	if removed, err := repository.RemoveProviderImport(ctx, liveAccount, logical, "grace@example.test"); !errors.Is(err, provider.ErrAuthentication) || removed {
		t.Fatalf("remove with the wrong identity removed=%v err=%v", removed, err)
	}
	if found, err := repository.DisableProviderImport(ctx, liveAccount, logical, "ada@example.test"); err != nil || !found {
		t.Fatalf("disable found=%v err=%v", found, err)
	}
	if _, _, err := repository.LoadProviderImport(ctx, liveAccount, logical); !errors.Is(err, provider.ErrConflict) {
		t.Fatalf("load of a disabled import err=%v, want conflict", err)
	}
	if removed, err := repository.RemoveProviderImport(ctx, liveAccount, logical, "ada@example.test"); err != nil || !removed {
		t.Fatalf("removed=%v err=%v", removed, err)
	}
	if found, err := repository.DisableProviderImport(ctx, liveAccount, logical, "ada@example.test"); err != nil || found {
		t.Fatalf("disable after remove found=%v err=%v", found, err)
	}
	if err := repository.ReserveProviderImport(ctx, liveAccount, logical); err != nil {
		t.Fatal(err)
	}
	state, _, err := repository.CommitProviderImport(ctx, liveGmailImportRecord(logical, "ada@example.test", 7))
	if err != nil || state != "created" {
		t.Fatalf("re-import state=%q err=%v", state, err)
	}
}

func TestMailModeLiveImportCommitListsAssignmentsAndRefusesConflicts(t *testing.T) {
	repository, gmail := liveRepository(t)
	generic := logicalMailboxID(t, []byte("generic-imported-account-0123456"))
	web := logicalMailboxID(t, []byte("web-configured-gmail-account-012"))
	ctx := context.Background()

	if err := repository.ReserveProviderImport(ctx, liveAccount, gmail); err != nil {
		t.Fatal(err)
	}
	record := liveGmailImportRecord(gmail, "ada@example.test", 1)
	state, mailboxes, err := repository.CommitProviderImport(ctx, record)
	if err != nil || state != "created" || len(mailboxes) != 5 {
		t.Fatalf("state=%q mailboxes=%+v err=%v", state, mailboxes, err)
	}
	if state, again, err := repository.CommitProviderImport(ctx, record); err != nil || state != "unchanged" || fmt.Sprint(again) != fmt.Sprint(mailboxes) {
		t.Fatalf("repeat state=%q mailboxes=%+v err=%v", state, again, err)
	}
	stored, found, err := repository.LoadProviderImport(ctx, liveAccount, gmail)
	if err != nil || !found || stored.Digest != record.Digest || stored.ProviderIdentity != "ada@example.test" || stored.ProviderKind != provider.ProviderGmail || stored.Session.GoogleOAuthClient != provider.GoogleOAuthClientDesktop || fmt.Sprint(stored.Mailboxes) != fmt.Sprint(mailboxes) || len(stored.Catalog.Mailboxes) != 5 {
		t.Fatalf("stored=%+v found=%v err=%v", stored, found, err)
	}
	if byIdentity, found, err := repository.LookupProviderImportByIdentity(ctx, liveAccount, "ada@example.test"); err != nil || !found || byIdentity.Logical != gmail {
		t.Fatalf("lookup=%+v found=%v err=%v", byIdentity, found, err)
	}
	if _, found, err := repository.LookupProviderImportByIdentity(ctx, liveAccount, "nobody@example.test"); err != nil || found {
		t.Fatalf("lookup of an unknown identity found=%v err=%v", found, err)
	}
	setup, err := repository.LoadGoogleMailboxSetup(ctx, liveAccount, gmail)
	if err != nil || setup.Session.GoogleOAuthClient != provider.GoogleOAuthClientDesktop || setup.ProviderIdentity != "ada@example.test" || len(setup.Mailboxes) != 5 {
		t.Fatalf("Gmail runtime setup = %+v, %v", setup, err)
	}

	// The same identity under another logical mailbox conflicts for either kind.
	if err := repository.ReserveProviderImport(ctx, liveAccount, generic); err != nil {
		t.Fatal(err)
	}
	if _, _, err := repository.CommitProviderImport(ctx, liveGenericImportRecord(generic, "ada@example.test", 2)); !errors.Is(err, provider.ErrConflict) {
		t.Fatalf("duplicate identity err=%v, want conflict", err)
	}
	// A declared role that contradicts the path's inferred role conflicts.
	contradicting := liveGenericImportRecord(generic, "grace@example.test", 2)
	contradicting.Catalog.Mailboxes[4].ID = "Junk"
	if _, _, err := repository.CommitProviderImport(ctx, contradicting); !errors.Is(err, provider.ErrConflict) {
		t.Fatalf("contradicting role err=%v, want conflict", err)
	}
	genericState, genericMailboxes, err := repository.CommitProviderImport(ctx, liveGenericImportRecord(generic, "grace@example.test", 2))
	if err != nil || genericState != "created" || len(genericMailboxes) != 5 {
		t.Fatalf("generic state=%q mailboxes=%+v err=%v", genericState, genericMailboxes, err)
	}

	accounts, err := repository.LoadMailAccounts(ctx, liveAccount)
	if err != nil || len(accounts) != 2 || accounts[0].LogicalMailboxID != gmail || !accounts[0].Primary || accounts[1].LogicalMailboxID != generic || accounts[1].ProviderIdentity != "grace@example.test" {
		t.Fatalf("accounts=%+v err=%v", accounts, err)
	}
	for index, want := range [][]provider.GoogleDiscoveredMailbox{mailboxes, genericMailboxes} {
		if got := liveAssignmentsAsDiscovered(accounts[index].Assignments); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("account %d listed assignments %+v, import returned %+v", index, got, want)
		}
	}
	var raw []bool
	for _, logical := range []identity.LogicalMailboxID{gmail, generic} {
		var value bool
		if err := repository.pool.QueryRow(ctx, "SELECT raw_provider_ids FROM node_logical_mailboxes WHERE account_id=$1 AND id=$2", liveAccount.String(), logical.Bytes()).Scan(&value); err != nil {
			t.Fatal(err)
		}
		raw = append(raw, value)
	}
	if !raw[0] || raw[1] {
		t.Fatalf("raw provider IDs = %v, want only the first configured mailbox raw", raw)
	}

	// A logical mailbox configured through /v1/providers/google is not
	// importable and is never overwritten.
	seedLiveGmailLogicalMailbox(t, repository, liveAccount, web, "web@example.test", provider.GoogleOAuthClientWeb)
	if err := repository.ReserveProviderImport(ctx, liveAccount, web); !errors.Is(err, provider.ErrConflict) {
		t.Fatalf("reserve of a web-configured mailbox err=%v, want conflict", err)
	}
	if _, _, err := repository.CommitProviderImport(ctx, liveGmailImportRecord(web, "web2@example.test", 3)); !errors.Is(err, provider.ErrConflict) {
		t.Fatalf("import over a web-configured mailbox err=%v, want conflict", err)
	}
	if _, _, err := repository.CommitProviderImport(ctx, liveGmailImportRecord(generic, "web@example.test", 3)); !errors.Is(err, provider.ErrConflict) {
		t.Fatalf("import of a web identity err=%v, want conflict", err)
	}
}

func TestMailModeLiveReplaceClearsAuthenticationRequired(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	store := liveSecretStore(t, repository)
	seedLiveImportedGmail(t, repository, store, liveAccount, logical, "ada@example.test")
	if _, err := repository.pool.Exec(ctx, "UPDATE node_provider_mailboxes SET blocked_error_tag='authentication',failure_count=3,next_attempt_at=NULL WHERE account_id=$1 AND logical_mailbox=$2", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	accounts, err := repository.LoadMailAccounts(ctx, liveAccount)
	if err != nil || len(accounts) != 1 || accounts[0].BlockedErrorTag != "authentication" {
		t.Fatalf("blocked accounts=%+v err=%v", accounts, err)
	}
	before, err := repository.LoadRuntimeProviderMailboxViewsForAccount(ctx, liveAccount, 16, 16)
	if err != nil || len(before) == 0 || before[0].Session.CredentialGeneration != 1 {
		t.Fatalf("views before replace = %+v, %v", before, err)
	}

	state, _, err := repository.CommitProviderImport(ctx, liveGmailImportRecord(logical, "ada@example.test", 2))
	if err != nil || state != "replaced" {
		t.Fatalf("replace state=%q err=%v", state, err)
	}
	accounts, err = repository.LoadMailAccounts(ctx, liveAccount)
	if err != nil || len(accounts) != 1 || accounts[0].BlockedErrorTag != "" || !accounts[0].Primary {
		t.Fatalf("accounts after replace=%+v err=%v", accounts, err)
	}
	after, err := repository.LoadRuntimeProviderMailboxViewsForAccount(ctx, liveAccount, 16, 16)
	if err != nil || len(after) != len(before) || after[0].Session.CredentialGeneration != 2 || after[0].Session == before[0].Session {
		t.Fatalf("views after replace = %+v, %v; a replaced credential must reopen its session owner", after, err)
	}
	var generation uint64
	var failures int
	if err := repository.pool.QueryRow(ctx, "SELECT generation,(SELECT max(failure_count) FROM node_provider_mailboxes WHERE account_id=$1 AND logical_mailbox=$2) FROM node_provider_imports WHERE account_id=$1 AND logical_mailbox=$2", liveAccount.String(), logical.Bytes()).Scan(&generation, &failures); err != nil || generation != 2 || failures != 0 {
		t.Fatalf("generation=%d failures=%d err=%v", generation, failures, err)
	}
	if state, _, err := repository.CommitProviderImport(ctx, liveGmailImportRecord(logical, "ada@example.test", 2)); err != nil || state != "unchanged" {
		t.Fatalf("repeat replace state=%q err=%v", state, err)
	}
	moved := liveGmailImportRecord(logical, "ada@example.test", 3)
	moved.Catalog.Mailboxes[3].ID = "[Gmail]/Bin"
	if _, _, err := repository.CommitProviderImport(ctx, moved); !errors.Is(err, provider.ErrConflict) {
		t.Fatalf("replace with a different role mapping err=%v, want conflict", err)
	}
	if _, _, err := repository.CommitProviderImport(ctx, liveGmailImportRecord(logical, "grace@example.test", 3)); !errors.Is(err, provider.ErrConflict) {
		t.Fatalf("replace with a different identity err=%v, want conflict", err)
	}
}

// A new credential clears every durable worker block, not only an
// authentication one: a TLS, protocol or availability block may have been
// caused by the replaced credential's session. An unchanged import (same
// digest) is not a new credential and leaves every block in place. A mailbox
// that is only in backoff (failures and a retry deadline, no block) keeps both
// across an unchanged import and a replace.
func TestMailModeLiveReplaceClearsEveryDurableBlock(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	store := liveSecretStore(t, repository)
	seedLiveImportedGmail(t, repository, store, liveAccount, logical, "ada@example.test")
	blocks := map[string]string{"INBOX": "tls", "[Gmail]/Sent Mail": "protocol", "[Gmail]/Drafts": "unavailable", "[Gmail]/Trash": "rate_limited", "[Gmail]/All Mail": "closed"}
	for mailbox, tag := range blocks {
		result, err := repository.pool.Exec(ctx, "UPDATE node_provider_mailboxes SET blocked_error_tag=$4,failure_count=5,next_attempt_at=NULL WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3", liveAccount.String(), logical.Bytes(), mailbox, tag)
		if err != nil || result.RowsAffected() == 0 {
			t.Fatalf("seed block for %s affected=%d err=%v", mailbox, result.RowsAffected(), err)
		}
	}
	const backoffMailbox = "Backoff"
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, backoffMailbox, 1); err != nil {
		t.Fatal(err)
	}
	backoffDeadline := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	if result, err := repository.pool.Exec(ctx, "UPDATE node_provider_mailboxes SET blocked_error_tag=NULL,failure_count=3,next_attempt_at=$4 WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3", liveAccount.String(), logical.Bytes(), backoffMailbox, backoffDeadline); err != nil || result.RowsAffected() != 1 {
		t.Fatalf("seed backoff affected=%d err=%v", result.RowsAffected(), err)
	}
	assertBackoffKept := func(stage string) {
		t.Helper()
		var failures int
		var next *time.Time
		var tag *string
		if err := repository.pool.QueryRow(ctx, "SELECT failure_count,next_attempt_at,blocked_error_tag FROM node_provider_mailboxes WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3", liveAccount.String(), logical.Bytes(), backoffMailbox).Scan(&failures, &next, &tag); err != nil {
			t.Fatal(err)
		}
		if failures != 3 || next == nil || !next.Equal(backoffDeadline) || tag != nil {
			t.Fatalf("backoff-only mailbox after %s: failures=%d next=%v tag=%v; want 3 failures, deadline %v, no block", stage, failures, next, tag, backoffDeadline)
		}
	}
	stored := func() map[string]string {
		t.Helper()
		rows, err := repository.pool.Query(ctx, "SELECT provider_mailbox_id,COALESCE(blocked_error_tag,''),failure_count FROM node_provider_mailboxes WHERE account_id=$1 AND logical_mailbox=$2", liveAccount.String(), logical.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		got := map[string]string{}
		for rows.Next() {
			var mailbox, tag string
			var failures int
			if err := rows.Scan(&mailbox, &tag, &failures); err != nil {
				t.Fatal(err)
			}
			if tag == "" && failures != 0 && mailbox != backoffMailbox {
				t.Fatalf("%s cleared its block but kept failure_count=%d", mailbox, failures)
			}
			if tag != "" {
				got[mailbox] = tag
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if state, _, err := repository.CommitProviderImport(ctx, liveGmailImportRecord(logical, "ada@example.test", 1)); err != nil || state != "unchanged" {
		t.Fatalf("unchanged import state=%q err=%v", state, err)
	}
	if got := stored(); fmt.Sprint(got) != fmt.Sprint(blocks) {
		t.Fatalf("blocks after an unchanged import = %v, want %v retained", got, blocks)
	}
	assertBackoffKept("an unchanged import")
	if state, _, err := repository.CommitProviderImport(ctx, liveGmailImportRecord(logical, "ada@example.test", 2)); err != nil || state != "replaced" {
		t.Fatalf("replace state=%q err=%v", state, err)
	}
	if got := stored(); len(got) != 0 {
		t.Fatalf("blocks after replace = %v, want every durable block cleared", got)
	}
	assertBackoffKept("a replace")
}

// A replace compares only the required roles; optional roles follow the new
// catalog. A mailbox that loses its optional role stays active without a role
// (its synced messages remain), and a newly discovered one is activated.
func TestMailModeLiveReplaceUpdatesOptionalRoles(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	store := liveSecretStore(t, repository)
	seedLiveImportedGmail(t, repository, store, liveAccount, logical, "ada@example.test")
	roles := func() map[string]string {
		t.Helper()
		rows, err := repository.pool.Query(ctx, `SELECT provider.provider_mailbox_id,COALESCE(role.special_use,'') FROM node_provider_mailboxes AS provider
			LEFT JOIN node_provider_mailbox_roles AS role ON role.account_id=provider.account_id AND role.logical_mailbox=provider.logical_mailbox AND role.provider_mailbox_id=provider.provider_mailbox_id AND role.provider_epoch=provider.epoch
			WHERE provider.account_id=$1 AND provider.logical_mailbox=$2 AND provider.active`, liveAccount.String(), logical.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		result := map[string]string{}
		for rows.Next() {
			var id, role string
			if err := rows.Scan(&id, &role); err != nil {
				t.Fatal(err)
			}
			result[id] = role
		}
		return result
	}

	withoutAllMail := liveGmailImportRecord(logical, "ada@example.test", 2)
	withoutAllMail.Catalog.Mailboxes[4] = provider.ProviderMailboxDescriptor{ID: "[Gmail]/Spam", DisplayName: "Spam", Selectable: true, SpecialUse: provider.SpecialUseJunk}
	state, mailboxes, err := repository.CommitProviderImport(ctx, withoutAllMail)
	if err != nil || state != "replaced" || len(mailboxes) != 6 {
		t.Fatalf("replace with different optional roles state=%q mailboxes=%+v err=%v", state, mailboxes, err)
	}
	want := map[string]string{"INBOX": "inbox", "[Gmail]/Sent Mail": "sent", "[Gmail]/Drafts": "drafts", "[Gmail]/Trash": "trash", "[Gmail]/All Mail": "none", "[Gmail]/Spam": "junk"}
	if got := roles(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("roles after replace = %v, want %v", got, want)
	}
	stored, found, err := repository.LoadProviderImport(ctx, liveAccount, logical)
	if err != nil || !found || len(stored.Catalog.Mailboxes) != 5 || fmt.Sprint(stored.Mailboxes) != fmt.Sprint(mailboxes) {
		t.Fatalf("stored import = %+v, %v, %v", stored, found, err)
	}
	accounts, err := repository.LoadMailAccounts(ctx, liveAccount)
	if err != nil || len(accounts) != 1 || fmt.Sprint(liveAssignmentsAsDiscovered(accounts[0].Assignments)) != fmt.Sprint(mailboxes) {
		t.Fatalf("listed accounts = %+v, %v; want the replaced mailboxes %+v", accounts, err, mailboxes)
	}
	if setup, err := repository.LoadGoogleMailboxSetup(ctx, liveAccount, logical); err != nil || len(setup.Mailboxes) != 6 {
		t.Fatalf("Gmail runtime setup after replace = %+v, %v", setup, err)
	}

	state, _, err = repository.CommitProviderImport(ctx, liveGmailImportRecord(logical, "ada@example.test", 3))
	if err != nil || state != "replaced" {
		t.Fatalf("replace restoring All Mail state=%q err=%v", state, err)
	}
	want["[Gmail]/All Mail"], want["[Gmail]/Spam"] = "all", "none"
	if got := roles(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("roles after restoring All Mail = %v, want %v", got, want)
	}
	var epochs int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_provider_mailboxes WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id='[Gmail]/All Mail'", liveAccount.String(), logical.Bytes()).Scan(&epochs); err != nil || epochs != 1 {
		t.Fatalf("All Mail provider rows = %d, %v; want its one active epoch reused", epochs, err)
	}
}

// A commit whose credential digest is unchanged still applies a freshly
// discovered catalog's optional roles. The state stays unchanged (the import
// contract describes the credential) and the generation does not advance.
func TestMailModeLiveUnchangedCredentialAppliesOptionalRoles(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	store := liveSecretStore(t, repository)
	seedLiveImportedGmail(t, repository, store, liveAccount, logical, "ada@example.test")
	generation := func() int64 {
		t.Helper()
		var value int64
		if err := repository.pool.QueryRow(ctx, "SELECT generation FROM node_provider_imports WHERE account_id=$1 AND logical_mailbox=$2", liveAccount.String(), logical.Bytes()).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	before := generation()
	sameCredential := liveGmailImportRecord(logical, "ada@example.test", 1)
	sameCredential.Catalog.Mailboxes[4] = provider.ProviderMailboxDescriptor{ID: "[Gmail]/Spam", DisplayName: "Spam", Selectable: true, SpecialUse: provider.SpecialUseJunk}
	state, mailboxes, err := repository.CommitProviderImport(ctx, sameCredential)
	if err != nil || state != provider.ImportStateUnchanged {
		t.Fatalf("same credential with different optional roles state=%q err=%v", state, err)
	}
	stored, found, err := repository.LoadProviderImport(ctx, liveAccount, logical)
	if err != nil || !found {
		t.Fatalf("stored import = %+v, %v, %v", stored, found, err)
	}
	roles := map[string]provider.SpecialUse{}
	for _, mailbox := range stored.Catalog.Mailboxes {
		roles[mailbox.ID] = mailbox.SpecialUse
	}
	if len(roles) != 5 || roles["[Gmail]/Spam"] != provider.SpecialUseJunk || roles["[Gmail]/All Mail"] != "" || fmt.Sprint(stored.Mailboxes) != fmt.Sprint(mailboxes) {
		t.Fatalf("role catalog after unchanged commit = %v (mailboxes %+v), want Spam as junk and All Mail without a role", roles, mailboxes)
	}
	if after := generation(); after != before {
		t.Fatalf("generation = %d, want unchanged %d", after, before)
	}
}

func TestMailModeLiveRemovingPrimaryPromotesOldestRemainingAccount(t *testing.T) {
	repository, primary := liveRepository(t)
	secondary := logicalMailboxID(t, []byte("secondary-imported-account-01234"))
	third := logicalMailboxID(t, []byte("third-imported-account-012345678"))
	ctx := context.Background()
	store := liveSecretStore(t, repository)
	primaryMessage := seedLiveImportedGmail(t, repository, store, liveAccount, primary, "ada@example.test")
	secondaryMessage := seedLiveImportedGmail(t, repository, store, liveAccount, secondary, "grace@example.test")
	seedLiveImportedGmail(t, repository, store, liveAccount, third, "hopper@example.test")
	if assignments, err := repository.LoadPrimaryMailboxAssignments(ctx, liveAccount); err != nil || assignments[0].ProviderIdentity != "ada@example.test" {
		t.Fatalf("legacy status identity before = %+v, %v", assignments, err)
	}
	rawBefore := liveRawProviderIDs(t, repository)

	if found, err := repository.DisableProviderImport(ctx, liveAccount, primary, "ada@example.test"); err != nil || !found {
		t.Fatalf("disable found=%v err=%v", found, err)
	}
	// While removal is in progress the listing stays valid: the oldest
	// remaining configured account is already primary.
	if accounts, err := repository.LoadMailAccounts(ctx, liveAccount); err != nil || len(accounts) != 2 || accounts[0].LogicalMailboxID != secondary || !accounts[0].Primary {
		t.Fatalf("accounts during removal = %+v, %v", accounts, err)
	}
	if removed, err := repository.RemoveProviderImport(ctx, liveAccount, primary, "ada@example.test"); err != nil || !removed {
		t.Fatalf("removed=%v err=%v", removed, err)
	}
	promoted, found, err := repository.PrimaryLogicalMailbox(ctx, liveAccount)
	if err != nil || !found || promoted != secondary {
		t.Fatalf("primary after remove = %x found=%v err=%v", promoted.Bytes(), found, err)
	}
	if assignments, err := repository.LoadPrimaryMailboxAssignments(ctx, liveAccount); err != nil || assignments[0].ProviderIdentity != "grace@example.test" {
		t.Fatalf("legacy status identity after = %+v, %v", assignments, err)
	}
	// The removed account's message IDs are gone; the promoted account keeps
	// its namespaced IDs.
	for id, want := range map[mail.MessageID]int{primaryMessage: 0, secondaryMessage: 1} {
		var count int
		if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_messages WHERE account_id=$1 AND id=$2", liveAccount.String(), string(id)).Scan(&count); err != nil || count != want {
			t.Fatalf("message %q count=%d want %d (%v)", id, count, want, err)
		}
	}
	rawAfter := liveRawProviderIDs(t, repository)
	delete(rawBefore, string(primary.Bytes()))
	if fmt.Sprint(rawAfter) != fmt.Sprint(rawBefore) {
		t.Fatalf("raw provider IDs changed by promotion: before=%v after=%v", rawBefore, rawAfter)
	}
}

func TestMailModeLiveRemoveClearsCalendarSendingMailbox(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	store := liveSecretStore(t, repository)
	seedLiveImportedGmail(t, repository, store, liveAccount, logical, "ada@example.test")
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_calendar_connections(account_id,id,generation,enabled,provider_kind,sending_mailbox,delivery_owner) VALUES($1,'10000000-0000-4000-8000-000000000001',1,true,'caldav',$2,'email')", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	if found, err := repository.DisableProviderImport(ctx, liveAccount, logical, "ada@example.test"); err != nil || !found {
		t.Fatalf("disable found=%v err=%v", found, err)
	}
	if removed, err := repository.RemoveProviderImport(ctx, liveAccount, logical, "ada@example.test"); err != nil || !removed {
		t.Fatalf("removed=%v err=%v, want removal to clear the calendar sender", removed, err)
	}
	var mailbox []byte
	var generation uint64
	var enabled bool
	if err := repository.pool.QueryRow(ctx, "SELECT sending_mailbox,generation,enabled FROM node_calendar_connections WHERE account_id=$1", liveAccount.String()).Scan(&mailbox, &generation, &enabled); err != nil || mailbox != nil || generation != 1 || !enabled {
		t.Fatalf("calendar connection sending_mailbox=%x generation=%d enabled=%v err=%v", mailbox, generation, enabled, err)
	}
}

func TestMailModeLiveEraseCascadesImports(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	store := liveSecretStore(t, repository)
	digest := provider.NewProviderImportDigest(secrets.CorePort(store))
	first, err := digest(ctx, liveAccount, []byte("google\x00ada@example.test\x001//token"))
	if err != nil {
		t.Fatal(err)
	}
	again, err := digest(ctx, liveAccount, []byte("google\x00ada@example.test\x001//token"))
	if err != nil || again != first {
		t.Fatalf("digest is not stable: %x %x %v", first, again, err)
	}
	if other, err := digest(ctx, liveAccount, []byte("google\x00ada@example.test\x001//other")); err != nil || other == first {
		t.Fatalf("digest ignores the credential: %v", err)
	}
	var keys int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_secrets WHERE account_id=$1 AND scope='account' AND secret_kind='provider_import_digest_key'", liveAccount.String()).Scan(&keys); err != nil || keys != 1 {
		t.Fatalf("digest keys=%d err=%v", keys, err)
	}
	seedLiveImportedGmail(t, repository, store, liveAccount, logical, "ada@example.test")
	if _, err := repository.PurgeAccount(ctx, liveAccount); err != nil {
		t.Fatal(err)
	}
	if err := repository.PurgeSecretsAndRoot(ctx, liveAccount); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"node_provider_imports", "node_secrets", "node_google_provider_identities", "node_logical_mailboxes"} {
		var remaining int
		if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM "+table+" WHERE account_id=$1", liveAccount.String()).Scan(&remaining); err != nil || remaining != 0 {
			t.Fatalf("%s retained %d rows after erase (%v)", table, remaining, err)
		}
	}
}

// --- helpers ---

func liveSecretStore(t *testing.T, repository *Repository) *secrets.PostgresSecretStore {
	t.Helper()
	var key [32]byte
	key[0] = 77
	store, err := repository.NewSecretStore(context.Background(), calendarKeySource{keys: secrets.KeySet{CurrentVersion: 1, Current: key}}, secrets.StoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	return store
}

// seedLiveImportedGmail commits one imported Gmail account exactly as the
// importer does (reservation, sealed credential, import commit) and one
// projected INBOX message with its membership.
func seedLiveImportedGmail(t *testing.T, repository *Repository, store secrets.SecretStore, account identity.AccountID, logical identity.LogicalMailboxID, providerIdentity string) mail.MessageID {
	t.Helper()
	ctx := context.Background()
	if err := repository.ReserveProviderImport(ctx, account, logical); err != nil {
		t.Fatal(err)
	}
	ref, err := secrets.NewMailboxSecretRef(account, logical, secrets.SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, ref, []byte(`{"synthetic":"credential"}`)); err != nil {
		t.Fatal(err)
	}
	if state, _, err := repository.CommitProviderImport(ctx, liveGmailImportRecord(logical, providerIdentity, 1)); err != nil || state != "created" {
		t.Fatalf("seed import state=%q err=%v", state, err)
	}
	return seedLiveProjectedMessageRaw(t, repository, account, logical, "1789")
}

func liveGmailImportRecord(logical identity.LogicalMailboxID, providerIdentity string, digest byte) provider.ProviderImportRecord {
	return provider.ProviderImportRecord{
		Account: liveAccount, Logical: logical, ProviderIdentity: providerIdentity, ProviderKind: provider.ProviderGmail, Digest: [32]byte{digest},
		Session: provider.SessionConfig{Account: liveAccount, Logical: logical, Provider: provider.ProviderGmail, IMAPUsername: providerIdentity, SMTPUsername: providerIdentity, GoogleOAuthClient: provider.GoogleOAuthClientDesktop},
		Catalog: provider.MailboxCatalog{Mailboxes: []provider.ProviderMailboxDescriptor{
			{ID: "INBOX", DisplayName: "INBOX", Selectable: true, SpecialUse: provider.SpecialUseInbox},
			{ID: "[Gmail]/Sent Mail", DisplayName: "Sent Mail", Selectable: true, SpecialUse: provider.SpecialUseSent},
			{ID: "[Gmail]/Drafts", DisplayName: "Drafts", Selectable: true, SpecialUse: provider.SpecialUseDrafts},
			{ID: "[Gmail]/Trash", DisplayName: "Trash", Selectable: true, SpecialUse: provider.SpecialUseTrash},
			{ID: "[Gmail]/All Mail", DisplayName: "All Mail", Selectable: true, SpecialUse: provider.SpecialUseAll},
		}},
	}
}

func liveGenericImportRecord(logical identity.LogicalMailboxID, providerIdentity string, digest byte) provider.ProviderImportRecord {
	config := liveGenericSessionConfig(logical, providerIdentity)
	config.IMAPUsername, config.SMTPUsername = "login-"+providerIdentity, "login-"+providerIdentity
	config.Generic.Authentication, config.Generic.SentPolicy = provider.AuthenticationPassword, provider.SentAppendRequired
	config.Generic.Overrides = provider.MailboxOverrides{SentID: "Sent Items", TrashID: "Deleted Items"}
	return provider.ProviderImportRecord{
		Account: liveAccount, Logical: logical, ProviderIdentity: providerIdentity, ProviderKind: provider.ProviderGeneric, Digest: [32]byte{digest},
		Session: config,
		Catalog: provider.MailboxCatalog{Mailboxes: []provider.ProviderMailboxDescriptor{
			{ID: "INBOX", DisplayName: "INBOX", Selectable: true, SpecialUse: provider.SpecialUseInbox},
			{ID: "Sent Items", DisplayName: "Sent Items", Selectable: true, SpecialUse: provider.SpecialUseSent},
			{ID: "Drafts", DisplayName: "Drafts", Selectable: true, SpecialUse: provider.SpecialUseDrafts},
			{ID: "Deleted Items", DisplayName: "Deleted Items", Selectable: true, SpecialUse: provider.SpecialUseTrash},
			{ID: "Archive", DisplayName: "Archive", Selectable: true, SpecialUse: provider.SpecialUseArchive},
		}},
	}
}

func liveAssignmentsAsDiscovered(assignments []MailboxAssignment) []provider.GoogleDiscoveredMailbox {
	result := make([]provider.GoogleDiscoveredMailbox, 0, len(assignments))
	for _, assignment := range assignments {
		role := string(assignment.Role)
		if assignment.Role == provider.SpecialUseNone {
			role = "other"
		}
		result = append(result, provider.GoogleDiscoveredMailbox{DisplayName: assignment.DisplayName, Handle: assignment.MailboxHandle, Role: role})
	}
	sort.Slice(result, func(left, right int) bool { return result[left].Handle < result[right].Handle })
	return result
}

func liveRawProviderIDs(t *testing.T, repository *Repository) map[string]bool {
	t.Helper()
	rows, err := repository.pool.Query(context.Background(), "SELECT id,raw_provider_ids FROM node_logical_mailboxes WHERE account_id=$1", liveAccount.String())
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	result := map[string]bool{}
	for rows.Next() {
		var id []byte
		var raw bool
		if err := rows.Scan(&id, &raw); err != nil {
			t.Fatal(err)
		}
		result[string(id)] = raw
	}
	return result
}

func liveGmailAppPasswordImportRecord(logical identity.LogicalMailboxID, providerIdentity string, digest byte) provider.ProviderImportRecord {
	record := liveGmailImportRecord(logical, providerIdentity, digest)
	record.Session.GoogleOAuthClient, record.Session.GmailAuthentication = "", provider.GmailAppPassword
	return record
}

// A Gmail account imported with an app password keeps provider kind gmail and
// its GmailAuthentication across the commit, the import load and the runtime
// views; an OAuth Gmail import is stored exactly as before (column default).
func TestMailModeLiveGmailAppPasswordImportRoundTrips(t *testing.T) {
	repository, oauth := liveRepository(t)
	password := logicalMailboxID(t, []byte("gmail-app-password-account-01234"))
	ctx := context.Background()
	for _, logical := range []identity.LogicalMailboxID{oauth, password} {
		if err := repository.ReserveProviderImport(ctx, liveAccount, logical); err != nil {
			t.Fatal(err)
		}
	}
	if state, _, err := repository.CommitProviderImport(ctx, liveGmailImportRecord(oauth, "ada@example.test", 1)); err != nil || state != "created" {
		t.Fatalf("OAuth import state=%q err=%v", state, err)
	}
	record := liveGmailAppPasswordImportRecord(password, "me@gmail.com", 2)
	state, mailboxes, err := repository.CommitProviderImport(ctx, record)
	if err != nil || state != "created" || len(mailboxes) != 5 {
		t.Fatalf("app-password import state=%q mailboxes=%+v err=%v", state, mailboxes, err)
	}
	if state, _, err := repository.CommitProviderImport(ctx, record); err != nil || state != "unchanged" {
		t.Fatalf("repeat state=%q err=%v", state, err)
	}
	replaced := liveGmailAppPasswordImportRecord(password, "me@gmail.com", 3)
	if state, _, err := repository.CommitProviderImport(ctx, replaced); err != nil || state != "replaced" {
		t.Fatalf("replace state=%q err=%v", state, err)
	}
	// An OAuth credential never replaces an app password in place (the
	// reverse is TestMailModeLiveGmailOAuthAccountSwitchesToAppPasswordInPlace).
	if _, _, err := repository.CommitProviderImport(ctx, liveGmailImportRecord(password, "me@gmail.com", 4)); !errors.Is(err, provider.ErrConflict) {
		t.Fatalf("OAuth over app password err=%v, want conflict", err)
	}

	stored, found, err := repository.LoadProviderImport(ctx, liveAccount, password)
	if err != nil || !found || stored.ProviderKind != provider.ProviderGmail || stored.Session.GmailAuthentication != provider.GmailAppPassword || stored.Session.GoogleOAuthClient != "" || stored.Digest != replaced.Digest {
		t.Fatalf("stored app-password import = %+v found=%v err=%v", stored, found, err)
	}
	stored, found, err = repository.LoadProviderImport(ctx, liveAccount, oauth)
	if err != nil || !found || stored.Session.GmailAuthentication != provider.GmailOAuth || stored.Session.GoogleOAuthClient != provider.GoogleOAuthClientDesktop {
		t.Fatalf("stored OAuth import = %+v found=%v err=%v", stored, found, err)
	}
	var columns []string
	rows, err := repository.pool.Query(ctx, "SELECT gmail_authentication FROM node_provider_session_configs WHERE account_id=$1 ORDER BY imap_username", liveAccount.String())
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			t.Fatal(err)
		}
		columns = append(columns, value)
	}
	rows.Close()
	if fmt.Sprint(columns) != "[oauth app_password]" {
		t.Fatalf("gmail_authentication column = %v", columns)
	}

	views, err := repository.LoadRuntimeProviderMailboxViewsForAccount(ctx, liveAccount, 16, 64)
	if err != nil || len(views) != 10 {
		t.Fatalf("runtime views = %d, %v", len(views), err)
	}
	for _, view := range views {
		want := provider.GmailOAuth
		if view.Session.Logical == password {
			want = provider.GmailAppPassword
		}
		if view.Session.Provider != provider.ProviderGmail || view.Session.GmailAuthentication != want || provider.ValidateSessionConfig(view.Session) != nil {
			t.Fatalf("runtime view session = %+v", view.Session)
		}
	}
	accounts, err := repository.LoadMailAccounts(ctx, liveAccount)
	if err != nil || len(accounts) != 2 {
		t.Fatalf("accounts=%+v err=%v", accounts, err)
	}
	for _, account := range accounts {
		if account.ProviderKind != provider.ProviderGmail {
			t.Fatalf("account %+v is not gmail", account)
		}
	}
	// The database refuses any other value.
	if _, err := repository.pool.Exec(ctx, "UPDATE node_provider_session_configs SET gmail_authentication='password' WHERE account_id=$1", liveAccount.String()); err == nil {
		t.Fatal("an unknown gmail_authentication value was stored")
	}
}

// Issue #50: a Gmail account on the Node with Google sign-in switches to an
// app password in place. The import is replaced (new digest, next generation),
// the session configuration says app_password with no OAuth client, a durable
// block clears, and the runtime views open it with the password. It never
// switches back in place.
func TestMailModeLiveGmailOAuthAccountSwitchesToAppPasswordInPlace(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.ReserveProviderImport(ctx, liveAccount, logical); err != nil {
		t.Fatal(err)
	}
	if state, _, err := repository.CommitProviderImport(ctx, liveGmailImportRecord(logical, "me@gmail.com", 1)); err != nil || state != "created" {
		t.Fatalf("OAuth import state=%q err=%v", state, err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_provider_mailboxes SET blocked_error_tag='authentication' WHERE account_id=$1 AND logical_mailbox=$2", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	var generation int64
	if err := repository.pool.QueryRow(ctx, "SELECT generation FROM node_provider_imports WHERE account_id=$1 AND logical_mailbox=$2", liveAccount.String(), logical.Bytes()).Scan(&generation); err != nil {
		t.Fatal(err)
	}

	switched := liveGmailAppPasswordImportRecord(logical, "me@gmail.com", 2)
	if state, mailboxes, err := repository.CommitProviderImport(ctx, switched); err != nil || state != "replaced" || len(mailboxes) != 5 {
		t.Fatalf("switch state=%q mailboxes=%d err=%v", state, len(mailboxes), err)
	}
	stored, found, err := repository.LoadProviderImport(ctx, liveAccount, logical)
	if err != nil || !found || stored.ProviderKind != provider.ProviderGmail || stored.Session.GmailAuthentication != provider.GmailAppPassword || stored.Session.GoogleOAuthClient != "" || stored.Digest != switched.Digest {
		t.Fatalf("stored after the switch = %+v found=%v err=%v", stored, found, err)
	}
	var authentication, client string
	var after int64
	var blocked int
	if err := repository.pool.QueryRow(ctx, "SELECT gmail_authentication,oauth_client FROM node_provider_session_configs WHERE account_id=$1 AND logical_mailbox=$2", liveAccount.String(), logical.Bytes()).Scan(&authentication, &client); err != nil {
		t.Fatal(err)
	}
	if err := repository.pool.QueryRow(ctx, "SELECT generation FROM node_provider_imports WHERE account_id=$1 AND logical_mailbox=$2", liveAccount.String(), logical.Bytes()).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_provider_mailboxes WHERE account_id=$1 AND logical_mailbox=$2 AND blocked_error_tag IS NOT NULL", liveAccount.String(), logical.Bytes()).Scan(&blocked); err != nil {
		t.Fatal(err)
	}
	if authentication != "app_password" || client != "web" || after != generation+1 || blocked != 0 {
		t.Fatalf("after the switch: gmail_authentication=%q oauth_client=%q generation %d -> %d, %d blocked", authentication, client, generation, after, blocked)
	}
	views, err := repository.LoadRuntimeProviderMailboxViewsForAccount(ctx, liveAccount, 16, 64)
	if err != nil || len(views) != 5 {
		t.Fatalf("runtime views = %d, %v", len(views), err)
	}
	for _, view := range views {
		if view.Session.GmailAuthentication != provider.GmailAppPassword || provider.ValidateSessionConfig(view.Session) != nil {
			t.Fatalf("runtime view session after the switch = %+v", view.Session)
		}
	}
	if _, _, err := repository.CommitProviderImport(ctx, liveGmailImportRecord(logical, "me@gmail.com", 3)); !errors.Is(err, provider.ErrConflict) {
		t.Fatalf("OAuth over the switched account err=%v, want conflict", err)
	}
}

// Gmail addresses compare canonically for import conflicts: dots and +tags in
// the local part and googlemail.com don't make another mailbox. The stored and
// signed-in address stays the one typed.
func TestMailModeLiveGmailAddressVariantsAreTheSameMailbox(t *testing.T) {
	repository, first := liveRepository(t)
	ctx := context.Background()
	second := logicalMailboxID(t, []byte("gmail-variant-account-0123456789"))
	third := logicalMailboxID(t, []byte("gmail-variant-other-domain-01234"))
	for _, logical := range []identity.LogicalMailboxID{first, second, third} {
		if err := repository.ReserveProviderImport(ctx, liveAccount, logical); err != nil {
			t.Fatal(err)
		}
	}
	if state, _, err := repository.CommitProviderImport(ctx, liveGmailAppPasswordImportRecord(first, "ada.l@gmail.com", 1)); err != nil || state != "created" {
		t.Fatalf("first import state=%q err=%v", state, err)
	}
	stored, _, err := repository.LoadProviderImport(ctx, liveAccount, first)
	if err != nil || stored.ProviderIdentity != "ada.l@gmail.com" || stored.Session.IMAPUsername != "ada.l@gmail.com" {
		t.Fatalf("stored = %+v, %v", stored, err)
	}
	for _, variant := range []string{"adal@gmail.com", "a.d.a.l+news@gmail.com", "adal@googlemail.com", "ada.l@googlemail.com"} {
		found, ok, err := repository.LookupProviderImportByIdentity(ctx, liveAccount, variant)
		if err != nil || !ok || found.Logical != first || found.ProviderIdentity != "ada.l@gmail.com" {
			t.Fatalf("lookup %q = %+v found=%v err=%v", variant, found, ok, err)
		}
		if _, _, err := repository.CommitProviderImport(ctx, liveGmailAppPasswordImportRecord(second, variant, 2)); !errors.Is(err, provider.ErrConflict) {
			t.Fatalf("app-password import of %q err=%v, want conflict", variant, err)
		}
		if _, _, err := repository.CommitProviderImport(ctx, liveGmailImportRecord(second, variant, 2)); !errors.Is(err, provider.ErrConflict) {
			t.Fatalf("OAuth import of %q err=%v, want conflict", variant, err)
		}
	}
	if _, ok, err := repository.LookupProviderImportByIdentity(ctx, liveAccount, "adal2@gmail.com"); err != nil || ok {
		t.Fatalf("another Gmail address found=%v err=%v", ok, err)
	}
	// Other domains keep dots and +tags.
	if state, _, err := repository.CommitProviderImport(ctx, liveGenericImportRecord(second, "ada.l@example.test", 3)); err != nil || state != "created" {
		t.Fatalf("generic ada.l state=%q err=%v", state, err)
	}
	if state, _, err := repository.CommitProviderImport(ctx, liveGenericImportRecord(third, "adal@example.test", 4)); err != nil || state != "created" {
		t.Fatalf("generic adal state=%q err=%v", state, err)
	}
}

// A Microsoft account is a generic row whose JSONB profile carries the issuer. It
// comes back unchanged through every reader the runtime uses.
func TestMailModeLiveMicrosoftProfileRoundTrips(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	record := liveGenericImportRecord(logical, "ada@contoso.example", 0x4d)
	profile := provider.MicrosoftGenericProfile("ada@contoso.example", "Sent Items", "Deleted Items")
	record.Session.Generic, record.Session.IMAPUsername, record.Session.SMTPUsername = &profile, "ada@contoso.example", "ada@contoso.example"
	if err := repository.ReserveProviderImport(ctx, liveAccount, logical); err != nil {
		t.Fatal(err)
	}
	// A Microsoft credential's subject comes only from Graph: without its
	// metadata the commit is refused.
	if _, _, err := repository.CommitProviderImport(ctx, record); !errors.Is(err, provider.ErrInvalid) {
		t.Fatalf("commit without metadata err=%v, want invalid", err)
	}
	subject := provider.CredentialSubject{Issuer: "microsoft", ID: "00000000-0000-0000-0000-0000000000bb", Address: "Grace@Contoso.example"}
	record.Credential = provider.CredentialMetadata{Provider: provider.CredentialProviderMicrosoft, Subject: subject, Grant: provider.GrantDelegated}
	if state, _, err := repository.CommitProviderImport(ctx, record); err != nil || state != provider.ImportStateCreated {
		t.Fatalf("commit state=%q err=%v", state, err)
	}
	var metaProvider, metaAddress, metaGrant string
	var metaDigest []byte
	if err := repository.pool.QueryRow(ctx, "SELECT provider,subject_address,subject_digest,grant_kind FROM node_mailbox_credential_meta WHERE account_id=$1 AND logical_mailbox=$2", liveAccount.String(), logical.Bytes()).Scan(&metaProvider, &metaAddress, &metaDigest, &metaGrant); err != nil {
		t.Fatal(err)
	}
	if digest := subject.SubjectDigest(); metaProvider != "microsoft" || metaAddress != "Grace@Contoso.example" || string(metaDigest) != string(digest[:]) || metaGrant != "delegated" {
		t.Fatalf("meta = %q %q %x %q", metaProvider, metaAddress, metaDigest, metaGrant)
	}
	stored, found, err := repository.LoadProviderImport(ctx, liveAccount, logical)
	if err != nil || !found || stored.Session.Generic == nil || stored.Session.Generic.OAuth != provider.GenericOAuthMicrosoft || stored.ProviderKind != provider.ProviderGeneric {
		t.Fatalf("load = %+v found=%v err=%v", stored, found, err)
	}
	if err := provider.ValidateSessionConfig(stored.Session); err != nil {
		t.Fatalf("stored profile = %v", err)
	}
	if capabilities := provider.ProfileCapabilities(stored.Session); capabilities.Authentication != provider.AuthenticationOAuthBearer || capabilities.SentPolicy != provider.SentProviderManaged {
		t.Fatalf("capabilities = %+v", capabilities)
	}
	views, err := repository.LoadRuntimeProviderMailboxViewsForAccount(ctx, liveAccount, 16, 16)
	if err != nil || len(views) == 0 || views[0].Session.Generic == nil || views[0].Session.Generic.OAuth != provider.GenericOAuthMicrosoft {
		t.Fatalf("runtime views = %+v err=%v", views, err)
	}
}

// Every committed credential has its metadata row (0120): who imported it, and
// for a password the mailbox as its subject. When the importing person leaves
// a team tenant (MarkCredentialSubjectLeft) the mailbox is parked: its views
// are blocked with authentication, an operator unblock leaves it parked, and
// the account reports credential_subject_left until a new credential replaces
// the row. Another person's departure, and a repeat, mark nothing.
func TestMailModeLiveCredentialMetaAndSubjectLeft(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.ReserveProviderImport(ctx, liveAccount, logical); err != nil {
		t.Fatal(err)
	}
	person, device := [16]byte{0x50, 1}, identity.DeviceID{0x44, 2}
	record := liveGmailAppPasswordImportRecord(logical, "ada@example.test", 1)
	record.Credential, _ = record.CredentialMetadata()
	record.Credential.ImportedBy = provider.CredentialImporter{PersonID: person, DeviceID: device}
	if state, _, err := repository.CommitProviderImport(ctx, record); err != nil || state != provider.ImportStateCreated {
		t.Fatalf("commit state=%q err=%v", state, err)
	}
	var metaProvider, metaAddress, metaGrant, metaPerson, metaDevice string
	if err := repository.pool.QueryRow(ctx, "SELECT provider,subject_address,grant_kind,imported_by_person::text,imported_by_device::text FROM node_mailbox_credential_meta WHERE account_id=$1 AND logical_mailbox=$2", liveAccount.String(), logical.Bytes()).Scan(&metaProvider, &metaAddress, &metaGrant, &metaPerson, &metaDevice); err != nil {
		t.Fatal(err)
	}
	if metaProvider != "gmail" || metaAddress != "ada@example.test" || metaGrant != "password" || metaPerson != uuid.UUID(person).String() || metaDevice != device.String() {
		t.Fatalf("meta = %q %q %q %q %q", metaProvider, metaAddress, metaGrant, metaPerson, metaDevice)
	}
	if marked, err := repository.MarkCredentialSubjectLeft(ctx, liveAccount, [16]byte{0x51}); err != nil || marked != 0 {
		t.Fatalf("another person's departure marked %d, %v", marked, err)
	}
	if marked, err := repository.MarkCredentialSubjectLeft(ctx, liveAccount, person); err != nil || marked != 1 {
		t.Fatalf("mark = %d, %v", marked, err)
	}
	if marked, err := repository.MarkCredentialSubjectLeft(ctx, liveAccount, person); err != nil || marked != 0 {
		t.Fatalf("repeat mark = %d, %v", marked, err)
	}
	accounts, err := repository.LoadMailAccounts(ctx, liveAccount)
	if err != nil || len(accounts) != 1 || !accounts[0].CredentialSubjectLeft || accounts[0].BlockedErrorTag != "authentication" {
		t.Fatalf("accounts after the subject left = %+v, %v", accounts, err)
	}
	if _, err := repository.UnblockMailAccount(ctx, logical); err != nil {
		t.Fatal(err)
	}
	if accounts, err = repository.LoadMailAccounts(ctx, liveAccount); err != nil || len(accounts) != 1 || accounts[0].BlockedErrorTag != "authentication" {
		t.Fatalf("an operator unblock released a parked credential: %+v, %v", accounts, err)
	}
	replacement := liveGmailAppPasswordImportRecord(logical, "ada@example.test", 2)
	if state, _, err := repository.CommitProviderImport(ctx, replacement); err != nil || state != provider.ImportStateReplaced {
		t.Fatalf("replace state=%q err=%v", state, err)
	}
	accounts, err = repository.LoadMailAccounts(ctx, liveAccount)
	if err != nil || len(accounts) != 1 || accounts[0].CredentialSubjectLeft || accounts[0].BlockedErrorTag != "" {
		t.Fatalf("accounts after a new sign-in = %+v, %v", accounts, err)
	}
	var left bool
	var personAfter *string
	if err := repository.pool.QueryRow(ctx, "SELECT subject_left_at IS NOT NULL,imported_by_person::text FROM node_mailbox_credential_meta WHERE account_id=$1 AND logical_mailbox=$2", liveAccount.String(), logical.Bytes()).Scan(&left, &personAfter); err != nil || left || personAfter != nil {
		t.Fatalf("meta after replace: left=%v person=%v err=%v", left, personAfter, err)
	}
	if _, err := repository.DisableProviderImport(ctx, liveAccount, logical, "ada@example.test"); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.RemoveProviderImport(ctx, liveAccount, logical, "ada@example.test"); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_mailbox_credential_meta").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("meta rows after removal = %d, %v", rows, err)
	}
}

// NL-2: an import that redeemed an authorization code stores the request's
// digest with its commit, so a repeat is answered after a restart. A token or
// password import (no digest) stores nothing.
func TestLiveAnAuthorizationReplayIsStoredWithTheImportCommit(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.ReserveProviderImport(ctx, liveAccount, logical); err != nil {
		t.Fatal(err)
	}
	replay := [32]byte{7, 7, 7}
	if _, found, err := repository.LoadAuthorizationReplay(ctx, liveAccount, replay, time.Now().Add(-time.Minute)); err != nil || found {
		t.Fatalf("before any import: found=%v err=%v", found, err)
	}
	record := liveGenericImportRecord(logical, "ada@example.test", 3)
	record.AuthorizationReplay = replay
	state, _, err := repository.CommitProviderImport(ctx, record)
	if err != nil || state != provider.ImportStateCreated {
		t.Fatalf("created state=%q err=%v", state, err)
	}
	stored, found, err := repository.LoadAuthorizationReplay(ctx, liveAccount, replay, time.Now().Add(-time.Minute))
	if err != nil || !found || stored.Logical != logical || stored.State != provider.ImportStateCreated || stored.CredentialDigest != record.Digest {
		t.Fatalf("stored=%+v found=%v err=%v", stored, found, err)
	}
	// Another request's digest, or a window that starts after the commit, finds nothing.
	if _, found, err := repository.LoadAuthorizationReplay(ctx, liveAccount, [32]byte{8}, time.Now().Add(-time.Minute)); err != nil || found {
		t.Fatalf("another digest: found=%v err=%v", found, err)
	}
	if _, found, err := repository.LoadAuthorizationReplay(ctx, liveAccount, replay, time.Now().Add(time.Minute)); err != nil || found {
		t.Fatalf("past the window: found=%v err=%v", found, err)
	}
	// An import without a redeemed request leaves the stored one as it is and adds none.
	record.AuthorizationReplay = [32]byte{}
	if _, _, err := repository.CommitProviderImport(ctx, record); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_provider_authorization_replays WHERE account_id=$1", liveAccount.String()).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("rows=%d err=%v", rows, err)
	}
}

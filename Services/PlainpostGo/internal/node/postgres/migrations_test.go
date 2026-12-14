package postgres

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestLoadNodeMigrationsRejectsNonContiguousHistory(t *testing.T) {
	files := fstest.MapFS{
		"migrations/0001_first.sql": {Data: []byte("SELECT 1;")},
		"migrations/0003_third.sql": {Data: []byte("SELECT 3;")},
	}
	if _, err := loadNodeMigrations(files, "migrations"); err == nil {
		t.Fatal("loadNodeMigrations() accepted non-contiguous versions")
	}
}

func TestNotificationRecipientsMigrationIsCurrentSignedAuthorityOnly(t *testing.T) {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	var found string
	for _, migration := range migrations {
		if migration.name == "0023_notification_recipients.sql" {
			found = string(migration.contents)
			break
		}
	}
	if found == "" {
		t.Fatal("notification recipients migration is missing")
	}
	for _, required := range []string{
		"CREATE TABLE node_notification_recipients",
		"trust_head BYTEA NOT NULL CHECK (octet_length(trust_head) = 32)",
		"routing_handle BYTEA NOT NULL CHECK (octet_length(routing_handle) = 32)",
		"agreement_public_key BYTEA NOT NULL CHECK (octet_length(agreement_public_key) = 65)",
		"WHERE active",
	} {
		if !strings.Contains(found, required) {
			t.Fatalf("recipient migration omits %q", required)
		}
	}
	for _, forbidden := range []string{"apns_token", "endpoint", "publication_recipients"} {
		if strings.Contains(strings.ToLower(found), forbidden) {
			t.Fatalf("recipient migration stores historical or transport field %q", forbidden)
		}
	}
}

func TestNotificationPolicyWatermarkMigrationIsForwardOnlyAndBounded(t *testing.T) {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	var found string
	for _, migration := range migrations {
		if migration.name == "0024_notification_policy_watermarks.sql" {
			found = strings.ToLower(string(migration.contents))
			break
		}
	}
	if found == "" {
		t.Fatal("notification policy/watermark migration is missing")
	}
	for _, required := range []string{
		"create table node_notification_policy_defaults",
		"create table node_notification_mailbox_policies",
		"create table node_mail_notification_watermarks",
		"policy_version",
		"logical_mailbox",
		"revision",
	} {
		if !strings.Contains(found, required) {
			t.Fatalf("policy migration omits %q", required)
		}
	}
	if strings.Contains(found, "create table node_notification_watermarks") {
		t.Fatal("policy migration repurposes the existing client notification watermark")
	}
}

func TestNotificationPolicyOperationsMigrationBindsExactRetryAndVersionBounds(t *testing.T) {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	var found string
	for _, migration := range migrations {
		if migration.name == "0025_notification_policy_operations.sql" {
			found = strings.ToLower(string(migration.contents))
			break
		}
	}
	if found == "" {
		t.Fatal("notification policy operations migration is missing")
	}
	for _, required := range []string{"primary key (account_id, idempotency_key)", "request_digest", "device_id", "trust_epoch", "expected_version", "between 1 and 65535"} {
		if !strings.Contains(found, required) {
			t.Fatalf("policy operation migration omits %q", required)
		}
	}
	for _, forbidden := range []string{"provider_message", "provider_mailbox", "apns_token", "plaintext"} {
		if strings.Contains(found, forbidden) {
			t.Fatalf("policy operation migration stores forbidden %q", forbidden)
		}
	}
}

func TestOptionalAddressValidatorMigrationCapturesCurrentSearchPath(t *testing.T) {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	var contents string
	for _, migration := range migrations {
		if migration.name == "0027_capture_optional_address_search_path.sql" {
			contents = strings.ToLower(string(migration.contents))
			break
		}
	}
	if contents == "" {
		t.Fatal("optional address validator migration is missing")
	}
	for _, required := range []string{
		"create or replace function node_valid_optional_address(value jsonb)",
		"set search_path from current",
		"node_valid_address_array(jsonb_build_array(value))",
	} {
		if !strings.Contains(contents, required) {
			t.Fatalf("optional address validator migration omits %q", required)
		}
	}
	if strings.Contains(contents, "function public.node_valid_optional_address") || strings.Contains(contents, "public.node_valid_address_array") {
		t.Fatal("optional address validator migration hardcodes the public schema")
	}
}

// This catches a release-ordering regression: Task 5's accepted unified 0009
// remains immutable, and Task 6 contributes exactly one additive attachment
// catalog migration rather than splitting object metadata across deployment
// states that an interrupted release could expose.
func TestTask6AttachmentSchemaFollowsUnifiedTask5Migration(t *testing.T) {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatalf("loadNodeMigrations() = %v", err)
	}
	next, err := nextContiguousMigrationVersion(migrations)
	if err != nil || next != len(migrations)+1 || len(migrations) < 28 {
		t.Fatalf("migration head = %d with %d migrations, want contiguous migration head including calendar state", next, len(migrations))
	}
	if got := migrations[8].name; got != "0009_continuous_sync_ledger.sql" {
		t.Fatalf("Task 5 migration name = %q, want the one domain-named continuous-sync ledger migration", got)
	}
	if got := migrations[9].name; got != "0010_attachment_blobs.sql" {
		t.Fatalf("Task 6 migration name = %q, want the one domain-named attachment catalog migration", got)
	}
	if got := migrations[10].name; got != "0011_node_activation.sql" {
		t.Fatalf("Task 3 migration name = %q, want installation activation state", got)
	}
	if got := migrations[11].name; got != "0012_cleanup_checkpoint.sql" {
		t.Fatalf("Task 4 migration name = %q, want authenticated cleanup checkpoint", got)
	}
}

func TestTask4CleanupCheckpointMigrationIsMinimalAndAuthenticated(t *testing.T) {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	contents := string(migrations[11].contents)
	for _, required := range []string{
		"CREATE TABLE node_cleanup_checkpoint", "singleton BOOLEAN PRIMARY KEY", "version SMALLINT NOT NULL", "target_handle BYTEA NOT NULL", "deletion_generation BIGINT NOT NULL", "phase TEXT NOT NULL", "result_digest BYTEA NOT NULL", "authentication_tag BYTEA NOT NULL", "updated_at TIMESTAMPTZ NOT NULL",
	} {
		if !strings.Contains(contents, required) {
			t.Fatalf("cleanup checkpoint migration misses %q", required)
		}
	}
	for _, forbidden := range []string{"account_id", "credential", "endpoint", "session", "provider", "mail", "private_key"} {
		if strings.Contains(strings.ToLower(contents), forbidden) {
			t.Fatalf("cleanup checkpoint migration stores forbidden %q material", forbidden)
		}
	}
}

func TestTask5ClientSequenceMigrationFollowsCleanupCheckpoint(t *testing.T) {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	next, err := nextContiguousMigrationVersion(migrations)
	if err != nil || next != len(migrations)+1 || len(migrations) < 28 || migrations[12].name != "0013_client_sequences.sql" {
		t.Fatalf("migration head = %d/%d with migration 13 %q, want contiguous/current/0013_client_sequences.sql", next, len(migrations), migrations[12].name)
	}
	contents := string(migrations[12].contents)
	for _, required := range []string{"CREATE TABLE node_client_sequences", "account_id UUID NOT NULL", "client_id UUID NOT NULL", "node_id UUID NOT NULL", "trust_epoch NUMERIC(20,0) NOT NULL", "last_sequence NUMERIC(20,0) NOT NULL", "PRIMARY KEY (account_id, client_id, node_id, trust_epoch)"} {
		if !strings.Contains(contents, required) {
			t.Fatalf("sequence migration misses %q", required)
		}
	}
	for _, forbidden := range []string{"signature", "credential", "lease", "body", "endpoint", "public_key"} {
		if strings.Contains(strings.ToLower(contents), forbidden) {
			t.Fatalf("sequence migration stores forbidden %q", forbidden)
		}
	}
}

func TestTask5ACurrentAuthorityStateMigrationFollowsClientSequences(t *testing.T) {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	next, err := nextContiguousMigrationVersion(migrations)
	if err != nil || next != len(migrations)+1 || len(migrations) < 28 || migrations[13].name != "0014_current_authority_state.sql" {
		t.Fatalf("migration head = %d/%d/%q, want contiguous/current/0014_current_authority_state.sql", next, len(migrations), migrations[len(migrations)-1].name)
	}
	contents := string(migrations[13].contents)
	for _, required := range []string{"CREATE TABLE node_current_authority_state", "singleton BOOLEAN PRIMARY KEY", "account_id UUID NOT NULL", "node_id UUID NOT NULL", "state_revision BIGINT NOT NULL", "payload_nonce BYTEA NOT NULL", "payload_ciphertext BYTEA NOT NULL", "key_version NUMERIC(20,0)", "wrap_nonce BYTEA NOT NULL", "wrapped_data_key BYTEA NOT NULL", "UNIQUE (payload_nonce)", "UNIQUE (key_version, wrap_nonce)"} {
		if !strings.Contains(contents, required) {
			t.Fatalf("current-authority migration misses %q", required)
		}
	}
}

func TestTask6ConsumedSequenceDigestMigrationIsAdditiveAndPrivate(t *testing.T) {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	contents := string(migrations[14].contents)
	if migrations[14].name != "0015_client_sequence_digest.sql" || !strings.Contains(contents, "ADD COLUMN last_request_digest BYTEA NOT NULL") || !strings.Contains(contents, "octet_length(last_request_digest) = 32") {
		t.Fatalf("consumed digest migration = %q", migrations[14].name)
	}
	for _, forbidden := range []string{"body", "signature", "credential", "endpoint", "public_key"} {
		if strings.Contains(strings.ToLower(contents), forbidden) {
			t.Fatalf("consumed digest migration stores forbidden %q material", forbidden)
		}
	}
}

func TestTask3GoogleSetupMigrationIsForwardOnlyPrivateAndRoleComplete(t *testing.T) {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	if len(migrations) < 16 || migrations[15].name != "0016_google_setup.sql" {
		t.Fatalf("Google setup migration = %d/%q, want at least 16 with 0016_google_setup.sql", len(migrations), migrations[len(migrations)-1].name)
	}
	contents := string(migrations[15].contents)
	for _, required := range []string{
		"ALTER TABLE node_logical_mailboxes ADD COLUMN authority_epoch", "DEFAULT 1", "node_google_provider_identities", "UNIQUE(account_id,provider_identity_normalized)", "node_google_discovery_generations", "node_google_discovery_mailboxes", "octet_length(display_name) BETWEEN 0 AND 512", "node_provider_mailbox_roles", "node_provider_mailboxes", "node_provider_session_configs", "provider_identity_normalized", "mailbox_handle", "special_use", "assigned_at", "UNIQUE", "provider_oauth_pending_credential",
	} {
		if !strings.Contains(contents, required) {
			t.Fatalf("Google setup migration misses %q", required)
		}
	}
	for _, forbidden := range []string{"access_token", "refresh_token", "client_secret", "authorization_code", "code_verifier", "redirect_uri"} {
		if strings.Contains(strings.ToLower(contents), forbidden) {
			t.Fatalf("Google setup migration stores forbidden %q", forbidden)
		}
	}
	if strings.Contains(contents, "node_google_active_mailboxes") {
		t.Fatal("Google setup migration creates a parallel active mailbox source")
	}
}

func TestTask3ClientAttachmentCapabilityMigrationIsOpaqueAndCascading(t *testing.T) {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	if len(migrations) < 24 || migrations[16].name != "0017_client_attachment_capabilities.sql" {
		t.Fatalf("capability migration = %d/%q, want current/0017_client_attachment_capabilities.sql", len(migrations), migrations[len(migrations)-1].name)
	}
	contents := string(migrations[16].contents)
	for _, required := range []string{
		"node_client_attachment_capabilities", "octet_length(handle)=43", "^[A-Za-z0-9_-]{42}[AEIMQUYcgkosw048]$", "UNIQUE(handle)", "PRIMARY KEY(account_id,logical_mailbox,message_id,part_id)", "declared_size BIGINT", "declared_digest BYTEA", "metadata_digest BYTEA", "node_accounts(id) ON DELETE CASCADE", "node_attachments(account_id,message_id,part_id) ON DELETE CASCADE",
	} {
		if !strings.Contains(contents, required) {
			t.Fatalf("capability migration misses %q", required)
		}
	}
	for _, forbidden := range []string{"provider_mailbox_id", "object_key", "filesystem", "s3", "path", "credential"} {
		if strings.Contains(strings.ToLower(contents), forbidden) {
			t.Fatalf("capability migration stores forbidden %q", forbidden)
		}
	}
}

func TestTask4EraseSagaJournalMigrationIsAuthenticatedAndAccountFree(t *testing.T) {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	if len(migrations) < 24 || migrations[18].name != "0019_erase_saga.sql" {
		t.Fatalf("erase migration = %d/%q, want current history retaining 0019_erase_saga.sql", len(migrations), migrations[len(migrations)-1].name)
	}
	contents := strings.ToLower(string(migrations[18].contents))
	for _, required := range []string{"create table node_erase_journal", "singleton boolean primary key", "target_handle bytea not null", "deletion_generation bigint not null", "repository_digest bytea not null", "result_digest bytea not null", "outer_result_digest bytea not null", "authentication_tag bytea not null"} {
		if !strings.Contains(contents, required) {
			t.Fatalf("erase migration misses %q", required)
		}
	}
	for _, forbidden := range []string{"account_id", "credential", "provider", "mail", "endpoint", "backup_key", "raw_error"} {
		if strings.Contains(contents, forbidden) {
			t.Fatalf("erase migration stores forbidden %q", forbidden)
		}
	}
}

func TestGenericProviderSessionMigrationKeepsProfileNonSecretAndBoundToKind(t *testing.T) {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	if len(migrations) < 24 || migrations[20].name != "0021_generic_provider_sessions.sql" {
		t.Fatalf("generic provider migration = %d/%q", len(migrations), migrations[len(migrations)-1].name)
	}
	contents := strings.ToLower(string(migrations[20].contents))
	for _, required := range []string{"provider_kind in ('gmail','generic')", "generic_profile jsonb", "provider_kind = 'generic'", "generic_profile is not null"} {
		if !strings.Contains(contents, required) {
			t.Fatalf("generic provider migration misses %q", required)
		}
	}
	for _, forbidden := range []string{"provider_password", "access_token", "refresh_token"} {
		if strings.Contains(contents, forbidden) {
			t.Fatalf("generic provider migration stores forbidden %q", forbidden)
		}
	}
}

func TestAttachmentPublicationReceiptMigrationRequiresRecordedReceiptForAvailability(t *testing.T) {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	if len(migrations) < 24 || migrations[21].name != "0022_attachment_publication_receipts.sql" {
		t.Fatalf("attachment receipt migration = %d/%q", len(migrations), migrations[len(migrations)-1].name)
	}
	contents := strings.ToLower(string(migrations[21].contents))
	for _, required := range []string{"backend_receipt_recorded boolean not null default true", "state <> 'available' OR backend_receipt_recorded"} {
		if !strings.Contains(contents, strings.ToLower(required)) {
			t.Fatalf("attachment receipt migration misses %q", required)
		}
	}
}

func TestAttachmentPublicationReceiptMigrationBackfillsLegacyRowsConservatively(t *testing.T) {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	contents := strings.ToLower(string(migrations[21].contents))
	for _, required := range []string{
		"backend_receipt_recorded boolean not null default true",
		"alter column backend_receipt_recorded set default false",
		"set backend_receipt_recorded = false",
		"state = 'publishing'",
		"backend_version = ''",
		"validate constraint node_attachment_backend_receipt_state",
	} {
		if !strings.Contains(contents, required) {
			t.Fatalf("attachment receipt migration misses conservative backfill clause %q", required)
		}
	}
	if validateIndex, updateIndex := strings.Index(contents, "validate constraint node_attachment_backend_receipt_state"), strings.Index(contents, "update node_attachment_blobs"); validateIndex < 0 || updateIndex < 0 || validateIndex > updateIndex {
		t.Fatal("attachment receipt migration must validate before its final backfill update")
	}
}

func TestTask3InstallationStateIsSingletonEncryptedAndAccountFreeUntilActivation(t *testing.T) {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	if len(migrations) < 11 {
		t.Fatalf("installation migration count = %d, want frozen Task 3 migration through 0011", len(migrations))
	}
	if got := migrations[10].name; got != "0011_node_activation.sql" {
		t.Fatalf("Task 3 migration = %q, want immutable 0011_node_activation.sql", got)
	}
	contents := string(migrations[10].contents)
	for _, required := range []string{
		"CREATE TABLE node_installation_state", "singleton BOOLEAN PRIMARY KEY", "state_revision BIGINT", "payload_nonce BYTEA", "payload_ciphertext BYTEA", "key_version", "wrap_nonce BYTEA", "wrapped_data_key BYTEA",
	} {
		if !strings.Contains(contents, required) {
			t.Fatalf("installation migration misses %q", required)
		}
	}
	if strings.Contains(contents, "account_id UUID") {
		t.Fatal("installation state must not manufacture an account before activation")
	}
}

// Task 6's lease, quota, generation, and deadline values enter Go as bounded
// uint64 values.  BIGINT is the frozen SQL representation: NUMERIC accepts
// values that cannot round-trip through the repository's checked conversion.
// Keep this contract close to the embedded migration so a later schema edit
// cannot quietly weaken every lifecycle CAS predicate.
func TestTask6MigrationUsesBigintForAttachmentLifecycleCounters(t *testing.T) {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal("load attachment migration")
	}
	contents := string(migrations[9].contents)
	if strings.Contains(contents, "NUMERIC") {
		t.Fatal("attachment migration uses NUMERIC lifecycle counters")
	}
	for _, column := range []string{
		"descriptor_generation BIGINT",
		"plaintext_size BIGINT",
		"ciphertext_size BIGINT",
		"reserved_bytes BIGINT",
		"limit_bytes BIGINT",
		"used_bytes BIGINT",
	} {
		if !strings.Contains(contents, column) {
			t.Fatal("attachment migration misses frozen BIGINT lifecycle column")
		}
	}
}

// Task 7's G2 account-scoped envelope refs are introduced in Go before the
// Central-session adapter exists.  The still-unshipped attachment migration
// owns the current node_secrets constraint, so it must accept those exact
// kinds without weakening the closed-world SQL contract.
func TestTask6MigrationAdmitsTask7AccountScopedSecretKindsOnly(t *testing.T) {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal("load attachment migration")
	}
	contents := string(migrations[9].contents)
	accountKinds := []string{
		"node_signing_private_key",
		"node_agreement_private_key",
		"search_cursor_authentication_key",
		"attachment_blob_root_key",
		"node_noise_static_private_key",
		"account_matching_key",
		"account_metadata_key",
		"node_central_session_credentials",
	}
	mailboxKinds := []string{
		"provider_oauth_credential",
		"provider_password",
		"draft_content_key",
	}
	assertMigrationSecretKindSet(t, contents, "node_secrets_secret_kind", append(append([]string{}, accountKinds...), mailboxKinds...))
	assertMigrationSecretKindSet(t, contents, "scope='account'", accountKinds)
	assertMigrationSecretKindSet(t, contents, "scope='mailbox'", mailboxKinds)
	if strings.Contains(contents, "secret_kind TEXT") {
		t.Fatal("attachment migration weakens node_secrets to an unconstrained secret kind")
	}
}

func assertMigrationSecretKindSet(t *testing.T, contents, marker string, want []string) {
	t.Helper()
	start := strings.Index(contents, marker)
	if start < 0 {
		t.Fatalf("attachment migration omits %q", marker)
	}
	kindStart := strings.Index(contents[start:], "secret_kind IN (")
	if kindStart < 0 {
		t.Fatalf("attachment migration omits secret-kind list after %q", marker)
	}
	start += kindStart
	end := strings.Index(contents[start:], ")")
	if end < 0 {
		t.Fatalf("attachment migration does not close %q", marker)
	}
	got := make(map[string]bool)
	for _, match := range regexp.MustCompile(`'([^']+)'`).FindAllStringSubmatch(contents[start:start+end], -1) {
		got[match[1]] = true
	}
	if len(got) != len(want) {
		t.Fatalf("%s accepts %d kinds, want exactly %d: %#v", marker, len(got), len(want), got)
	}
	for _, kind := range want {
		if !got[kind] {
			t.Fatalf("%s omits secret kind %q", marker, kind)
		}
	}
}

// The provider projection owns canonical deletion truth. This source-level
// gate complements the live transaction test: a zero-reference blob is moved
// to deleting immediately. A provider confirmation anchors its deadline;
// ordinary final membership revocation uses the distinct ordinary-GC branch.
func TestTask6MigrationSchedulesZeroReferenceDeletionImmediately(t *testing.T) {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal("load attachment migration")
	}
	contents := string(migrations[9].contents)
	for _, required := range []string{
		"node_schedule_unreferenced_attachment_blob",
		"AFTER DELETE OR UPDATE OF blob_id,state ON node_attachment_bindings",
		"state='deleting',delete_after=scheduled",
		"confirmed IS NULL THEN scheduled + interval '24 hours'",
		"confirmed + interval '24 hours'",
		"provider_confirmed",
	} {
		if !strings.Contains(contents, required) {
			t.Fatal("attachment migration does not preserve the provider-confirmed zero-reference deletion transition")
		}
	}
	if strings.Contains(contents, "attachment_membership_revocation") {
		t.Fatal("attachment migration suppresses ordinary final-membership zero-reference cleanup")
	}
}

func TestTask6MigrationEnforcesExactAttachmentStorageAccounting(t *testing.T) {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal("load attachment migration")
	}
	contents := string(migrations[9].contents)
	if !strings.Contains(contents, "ciphertext_size BETWEEN 0 AND 52436992") || strings.Contains(contents, "ciphertext_size BETWEEN 0 AND 52428864") {
		t.Fatal("attachment orphan cleanup does not use the exact ciphertext cap")
	}
	for _, required := range []string{
		"node_assert_attachment_quota_integrity",
		"COALESCE(sum(plaintext_size),0)",
		"COALESCE(sum(reserved_bytes),0)",
		"DEFERRABLE INITIALLY DEFERRED",
		"AFTER INSERT OR UPDATE OR DELETE ON node_attachment_blobs",
		"AFTER INSERT OR UPDATE OR DELETE ON node_attachment_bindings",
		"AFTER INSERT OR UPDATE OR DELETE ON node_attachment_quota",
	} {
		if !strings.Contains(contents, required) {
			t.Fatal("attachment migration lacks deferred exact-sum quota integrity")
		}
	}
}

func TestNormalizeNodeErrorMapsConstraintFamiliesToDomainErrors(t *testing.T) {
	for _, test := range []struct {
		code string
		want error
	}{
		{"23503", mail.ErrNotFound},
		{"23505", mail.ErrConflict},
		{"23514", mail.ErrConflict},
		{"22001", mail.ErrConflict},
		{"22003", mail.ErrConflict},
		{"22021", mail.ErrConflict},
		{"22P02", mail.ErrConflict},
	} {
		if got := normalizeNodeError(&pgconn.PgError{Code: test.code}); !errors.Is(got, test.want) {
			t.Fatalf("normalizeNodeError(%s) = %v, want %v", test.code, got, test.want)
		}
	}
	original := context.DeadlineExceeded
	if got := normalizeNodeError(original); !errors.Is(got, original) {
		t.Fatalf("normalizeNodeError(non-constraint) = %v, want original", got)
	}
}

// The trust handoff migration only adds its table: an older binary's tables
// and rows are untouched, and the handoff row is the only new state.
func TestTrustHandoffMigrationOnlyAddsItsTable(t *testing.T) {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	var last nodeMigration
	for _, migration := range migrations {
		if migration.name == "0065_node_trust_handoff.sql" {
			last = migration
		}
	}
	if last.name == "" {
		t.Fatal("0065 is missing")
	}
	statements := 0
	for _, line := range strings.Split(string(last.contents), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "--") {
			continue
		}
		upper := strings.ToUpper(trimmed)
		for _, forbidden := range []string{"ALTER ", "DROP ", "UPDATE ", "DELETE ", "INSERT ", "TRIGGER", "REFERENCES"} {
			if strings.Contains(upper, forbidden) {
				t.Fatalf("0065 changes existing state: %q", trimmed)
			}
		}
		if strings.HasPrefix(upper, "CREATE ") {
			statements++
			if !strings.HasPrefix(upper, "CREATE TABLE NODE_TRUST_HANDOFF ") {
				t.Fatalf("0065 creates more than its table: %q", trimmed)
			}
		}
	}
	if statements != 1 {
		t.Fatalf("0065 has %d CREATE statements, want 1", statements)
	}
}

// The Central link migration only adds its three tables (Batch 7).
func TestCentralLinkMigrationOnlyAddsItsTables(t *testing.T) {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	if len(migrations) < 66 {
		t.Fatalf("migrations = %d", len(migrations))
	}
	last := migrations[65]
	if last.name != "0066_central_link.sql" {
		t.Fatalf("migration 66 = %s", last.name)
	}
	allowed := map[string]bool{"CREATE TABLE NODE_CENTRAL_LINK (": true, "CREATE TABLE NODE_PUSH_TOKENS (": true, "CREATE TABLE NODE_CENTRAL_LINK_SYNC (": true}
	statements := 0
	for _, line := range strings.Split(string(last.contents), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "--") {
			continue
		}
		upper := strings.ToUpper(trimmed)
		for _, forbidden := range []string{"ALTER ", "DROP ", "UPDATE ", "DELETE ", "INSERT ", "TRIGGER", "REFERENCES"} {
			if strings.Contains(upper, forbidden) {
				t.Fatalf("0066 changes existing state: %q", trimmed)
			}
		}
		if strings.HasPrefix(upper, "CREATE ") {
			statements++
			if !allowed[upper] {
				t.Fatalf("0066 creates %q", trimmed)
			}
		}
	}
	if statements != 3 {
		t.Fatalf("0066 has %d CREATE statements, want 3", statements)
	}
}

// The cleanup migration only drops the tables the deleted Central-era code
// used (cleanup batch): nothing is created, altered or rewritten.
func TestNodeAccountOnlyMigrationOnlyDropsDeletedTables(t *testing.T) {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	var last nodeMigration
	for _, migration := range migrations {
		if migration.name == "0067_node_account_only.sql" {
			last = migration
		}
	}
	if last.name == "" {
		t.Fatal("node account only migration is missing")
	}
	allowed := map[string]bool{
		"DROP TABLE IF EXISTS NODE_CURRENT_AUTHORITY_STATE;": true,
		"DROP TABLE IF EXISTS NODE_TRUST_HANDOFF;":           true,
		"DROP TABLE IF EXISTS NODE_NOTIFICATION_SESSION;":    true,
		"DROP TABLE IF EXISTS NODE_NOTIFICATION_RECIPIENTS;": true,
	}
	seen := 0
	for _, line := range strings.Split(string(last.contents), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "--") {
			continue
		}
		if !allowed[strings.ToUpper(trimmed)] {
			t.Fatalf("0067 statement %q", trimmed)
		}
		seen++
	}
	if seen != len(allowed) {
		t.Fatalf("0067 has %d statements, want %d", seen, len(allowed))
	}
}

// The draft upload migration adds its two tables and replaces exactly the two draft caps
// a 35 MiB draft would break (0009's 1 MiB RFC 5322 bound, 0049's inline Markdown cap).
func TestDraftUploadMigrationAddsUploadsAndRaisesOnlyTheDraftCaps(t *testing.T) {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	var last nodeMigration
	for _, migration := range migrations {
		if migration.name == "0068_draft_uploads.sql" {
			last = migration
		}
	}
	if last.name == "" {
		t.Fatal("draft upload migration is missing")
	}
	contents := string(last.contents)
	for _, required := range []string{
		"CREATE TABLE node_draft_uploads (",
		"account_id UUID NOT NULL REFERENCES node_accounts(id) ON DELETE CASCADE",
		"total_bytes BIGINT NOT NULL CHECK (total_bytes BETWEEN 1 AND 36700160)",
		"CHECK (expires_at = created_at + interval '24 hours')",
		"CREATE TABLE node_draft_upload_chunks (",
		"REFERENCES node_draft_uploads(account_id, digest, total_bytes) ON DELETE CASCADE",
		"octet_length(content) = LEAST(524288::bigint, total_bytes - chunk_index::bigint * 524288)",
		"DROP CONSTRAINT node_drafts_rfc5322_bound",
		"DROP CONSTRAINT node_drafts_markdown_within_draft_cap",
		"CHECK (octet_length(rfc5322) <= 36700160)",
		"octet_length(markdown_body) + octet_length(rfc5322) <= 184320 OR octet_length(markdown_body) <= 98304",
	} {
		if !strings.Contains(contents, required) {
			t.Fatalf("0068 omits %q", required)
		}
	}
	for _, line := range strings.Split(contents, "\n") {
		upper := strings.ToUpper(strings.TrimSpace(line))
		if strings.HasPrefix(upper, "ALTER TABLE") && upper != "ALTER TABLE NODE_DRAFTS" {
			t.Fatalf("0068 alters another table: %q", line)
		}
		for _, forbidden := range []string{"UPDATE ", "DELETE FROM", "INSERT ", "TRIGGER"} {
			if !strings.HasPrefix(upper, "--") && strings.Contains(upper, forbidden) {
				t.Fatalf("0068 changes existing rows: %q", line)
			}
		}
	}
	if mail.MaxDraftRFC5322Bytes != 36700160 || DraftUploadChunkBytes != 524288 {
		t.Fatal("the migration's bounds drifted from the Go bounds")
	}
}

// 0069 only loosens the upload lifetime check so an upload's expiry can move forward
// (completion, reads); it touches no other table and no rows.
func TestDraftUploadExpiryMigrationOnlyLoosensTheLifetime(t *testing.T) {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	last := migrations[68]
	if last.name != "0069_draft_upload_expiry.sql" {
		t.Fatalf("migration 69 = %s", last.name)
	}
	contents := string(last.contents)
	for _, required := range []string{
		"ALTER TABLE node_draft_uploads",
		"DROP CONSTRAINT node_draft_uploads_lifetime",
		"ADD CONSTRAINT node_draft_uploads_lifetime CHECK (expires_at >= created_at + interval '24 hours')",
	} {
		if !strings.Contains(contents, required) {
			t.Fatalf("0069 omits %q", required)
		}
	}
	for _, line := range strings.Split(contents, "\n") {
		upper := strings.ToUpper(strings.TrimSpace(line))
		if strings.HasPrefix(upper, "--") {
			continue
		}
		if strings.HasPrefix(upper, "ALTER TABLE") && upper != "ALTER TABLE NODE_DRAFT_UPLOADS" {
			t.Fatalf("0069 alters another table: %q", line)
		}
		for _, forbidden := range []string{"UPDATE ", "DELETE FROM", "INSERT ", "TRIGGER", "CREATE "} {
			if strings.Contains(upper, forbidden) {
				t.Fatalf("0069 does more than loosen the check: %q", line)
			}
		}
	}
}

// 0077 adds the sealed twin of each content column and loosens, never drops,
// the checks that named the plaintext column. It is not expand: a binary that
// does not know the sealed columns would read them as empty.
func TestContentSealingMigrationLoosensChecksAndAddsSealedColumns(t *testing.T) {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	migration := migrations[76]
	if migration.name != "0077_content_sealing.sql" || migration.expand {
		t.Fatalf("migration 77 = %s expand=%t, want 0077_content_sealing.sql without the expand header", migration.name, migration.expand)
	}
	contents := string(migration.contents)
	for _, required := range []string{
		"ALTER TABLE node_message_bodies ADD COLUMN body_sealed bytea, ADD COLUMN html_body_sealed bytea",
		"DROP CONSTRAINT node_message_bodies_text_value",
		"DROP CONSTRAINT node_message_bodies_html_value",
		"(html_state='complete') = (html_body IS NOT NULL OR html_body_sealed IS NOT NULL)",
		"ADD COLUMN rfc5322_sealed bytea, ADD COLUMN rfc5322_bytes bigint",
		"DROP CONSTRAINT node_drafts_markdown_within_draft_cap",
		"rfc5322_bytes + 49*ceil(rfc5322_bytes/524288.0)",
		"DROP CONSTRAINT node_draft_upload_chunks_length",
		"ALTER TABLE node_operations ADD COLUMN canonical_sealed bytea",
		"DROP CONSTRAINT node_operations_canonical",
		"DROP CONSTRAINT node_operations_identity_shape",
		"CREATE OR REPLACE FUNCTION node_operation_transition_guard()",
		"ALTER TABLE node_user_records ADD COLUMN payload_sealed bytea",
		"DROP CONSTRAINT node_user_records_check",
		"ALTER TABLE node_notification_events ADD COLUMN preview_sealed bytea",
		"CREATE TABLE node_content_seal_state (",
		"tenant_id uuid PRIMARY KEY DEFAULT plainpost_tenant_default() REFERENCES node_tenants(tenant_id) ON DELETE CASCADE",
		"key_version numeric(20,0) NOT NULL CHECK (key_version BETWEEN 1 AND 18446744073709551615)",
		"ALTER TABLE node_content_seal_state ENABLE ROW LEVEL SECURITY",
		"ALTER TABLE node_content_seal_state FORCE ROW LEVEL SECURITY",
		"CREATE POLICY tenant_isolation ON node_content_seal_state",
	} {
		if !strings.Contains(contents, required) {
			t.Fatalf("0077 omits %q", required)
		}
	}
	upper := strings.ToUpper(contents)
	for _, forbidden := range []string{"SECURITY DEFINER", "UPDATE NODE_", "DELETE FROM", "INSERT INTO", "DROP COLUMN", "DROP TABLE"} {
		if strings.Contains(upper, forbidden) {
			t.Fatalf("0077 contains %q", forbidden)
		}
	}
	var statements strings.Builder
	for _, line := range strings.Split(contents, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "--") {
			statements.WriteString(line + "\n")
		}
	}
	if code := statements.String(); strings.Count(code, "NOT VALID") != strings.Count(code, "VALIDATE CONSTRAINT") {
		t.Fatal("every NOT VALID constraint in 0077 must be validated in the same migration")
	}
}

func TestSearchSettingsMigrationIsContractAndTenantScoped(t *testing.T) {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	migration := migrations[80]
	if migration.name != "0081_search_settings.sql" || migration.expand {
		t.Fatalf("migration 81 = %s expand=%t, want 0081_search_settings.sql without the expand header", migration.name, migration.expand)
	}
	contents := string(migration.contents)
	for _, table := range []string{"node_search_settings", "node_search_mailbox_overrides", "node_search_rebuilds", "node_search_applied"} {
		for _, required := range []string{
			"CREATE TABLE " + table + " (\n  tenant_id uuid NOT NULL DEFAULT plainpost_tenant_default() REFERENCES node_tenants(tenant_id) ON DELETE CASCADE,",
			"ALTER TABLE " + table + " ENABLE ROW LEVEL SECURITY",
			"ALTER TABLE " + table + " FORCE ROW LEVEL SECURITY",
			"CREATE POLICY tenant_isolation ON " + table + "\n  USING (tenant_id = plainpost_current_tenant())\n  WITH CHECK (tenant_id = plainpost_current_tenant());",
		} {
			if !strings.Contains(contents, required) {
				t.Fatalf("0081 omits %q", required)
			}
		}
	}
	for _, required := range []string{
		"ALTER TABLE node_messages ADD COLUMN search_scope smallint NOT NULL DEFAULT 2;",
		"CHECK (search_scope IN (1, 2)) NOT VALID",
		"VALIDATE CONSTRAINT node_messages_search_scope",
	} {
		if !strings.Contains(contents, required) {
			t.Fatalf("0081 omits %q", required)
		}
	}
	upper := strings.ToUpper(contents)
	for _, forbidden := range []string{"TRIGGER", "SECURITY DEFINER", "UPDATE NODE_", "DELETE FROM", "INSERT INTO", "DROP "} {
		if strings.Contains(upper, forbidden) {
			t.Fatalf("0081 contains %q", forbidden)
		}
	}
}

// The sealed draft segment and the upload chunk are the same size, so a range
// read of a sealed draft and an upload chunk cover the same offsets.
func TestSealedDraftSegmentIsTheUploadChunk(t *testing.T) {
	if contentseal.SegmentBytes != DraftUploadChunkBytes {
		t.Fatalf("contentseal.SegmentBytes = %d, DraftUploadChunkBytes = %d; want equal", contentseal.SegmentBytes, DraftUploadChunkBytes)
	}
	if contentseal.Overhead != 54 {
		t.Fatalf("contentseal.Overhead = %d; 0121's bounds assume 54", contentseal.Overhead)
	}
}

// 0082 only adds nullable, bounded columns to node_message_bodies: the two
// List-Unsubscribe envelopes and their never-written plaintext twins (for the
// content backfill), so the 0081 binary keeps working on it (expand).
func TestListUnsubscribeMigrationIsExpand(t *testing.T) {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	if len(migrations) < 82 {
		t.Fatalf("%d migrations, want 0082", len(migrations))
	}
	migration := migrations[81]
	if migration.name != "0082_list_unsubscribe.sql" || !migration.expand {
		t.Fatalf("migration 82 = %s expand=%t, want 0082_list_unsubscribe.sql with the expand header", migration.name, migration.expand)
	}
	contents := string(migration.contents)
	for _, required := range []string{
		"ALTER TABLE node_message_bodies",
		"ADD COLUMN list_unsubscribe TEXT CHECK (list_unsubscribe IS NULL)",
		"ADD COLUMN list_unsubscribe_sealed bytea CHECK (list_unsubscribe_sealed IS NULL OR octet_length(list_unsubscribe_sealed) BETWEEN 1+49 AND 4096+49)",
		"ADD COLUMN list_unsubscribe_post TEXT CHECK (list_unsubscribe_post IS NULL)",
		"ADD COLUMN list_unsubscribe_post_sealed bytea CHECK (list_unsubscribe_post_sealed IS NULL OR octet_length(list_unsubscribe_post_sealed) BETWEEN 1+49 AND 4096+49)",
	} {
		if !strings.Contains(contents, required) {
			t.Fatalf("0082 omits %q", required)
		}
	}
	if strings.Contains(contents, "NOT NULL") || strings.Contains(contents, "DROP") || strings.Contains(contents, "node_messages ") {
		t.Fatal("0082 must stay additive, nullable and on node_message_bodies")
	}
	if mail.MaxListUnsubscribeBytes != 4096 {
		t.Fatalf("bounds moved: MaxListUnsubscribeBytes=%d, want the CHECK's 4096", mail.MaxListUnsubscribeBytes)
	}
}

// 0121 restates every check that names the content seal overhead with the
// 0x02 format's 54 bytes (contentseal.Overhead), and keeps no 49-byte bound:
// the cutover erases every 0x01 value, so nothing reads that format.
func TestContentSealKeyScopeMigrationRestatesTheOverhead(t *testing.T) {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	migration := migrations[120]
	if migration.name != "0121_content_seal_key_scope.sql" || migration.expand {
		t.Fatalf("migration 121 = %s expand=%t, want 0121_content_seal_key_scope.sql without the expand header", migration.name, migration.expand)
	}
	if contentseal.Overhead != 54 {
		t.Fatalf("contentseal.Overhead = %d; 0121's bounds assume 54", contentseal.Overhead)
	}
	var code strings.Builder
	for _, line := range strings.Split(string(migration.contents), "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "--") {
			code.WriteString(line + "\n")
		}
	}
	contents := code.String()
	for _, constraint := range []string{
		"node_message_bodies_body_sealed_bound", "node_message_bodies_html_sealed_bound",
		"node_message_bodies_list_unsubscribe_sealed_check", "node_message_bodies_list_unsubscribe_post_sealed_check",
		"node_drafts_markdown_within_draft_cap", "node_drafts_body_sealed_bound", "node_drafts_markdown_sealed_bound",
		"node_drafts_rfc5322_sealed_segments", "node_draft_upload_chunks_length", "node_operations_canonical",
		"node_user_records_payload_sealed_bound", "node_tenant_records_payload_sealed_check",
		"node_notification_events_preview_sealed_bound",
	} {
		if !strings.Contains(contents, "DROP CONSTRAINT "+constraint+",") || !strings.Contains(contents, "ADD CONSTRAINT "+constraint+" CHECK") && !strings.Contains(contents, "ADD CONSTRAINT "+constraint+"\n") {
			t.Fatalf("0121 does not restate %s", constraint)
		}
	}
	if strings.Contains(contents, "49") || strings.Contains(contents, "NOT VALID") {
		t.Fatal("0121 keeps a 49-byte bound or an unvalidated check")
	}
	// A migration after 0121 (conversation objects, 0123) bounds its sealed
	// columns with the 0x02 overhead from the start: 0121 restated only the
	// tables before it.
	for _, later := range migrations[120:] {
		if strings.Contains(string(later.contents), "+49") || strings.Contains(string(later.contents), "49*") {
			t.Fatalf("%s bounds a sealed column with the 0x01 overhead (49); use 54", later.name)
		}
	}
}

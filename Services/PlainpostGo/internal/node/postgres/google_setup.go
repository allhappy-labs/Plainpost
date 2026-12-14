package postgres

import (
	"context"
	"encoding/base64"
	"errors"
	netmail "net/mail"
	"sort"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/jackc/pgx/v5"
)

// GoogleActiveMailbox is an internal runtime/mutation-resolution row. Unlike
// discovery results, it may carry the private provider mailbox identifier.
type GoogleActiveMailbox struct {
	ProviderMailbox mail.ProviderMailbox
	Role            provider.SpecialUse
}

// GoogleMailboxSetup is the bounded durable Gmail setup snapshot. Authority
// Epoch fences logical-mailbox writers only; ProviderMailbox epochs remain
// independent provider UIDVALIDITY generations.
type GoogleMailboxSetup struct {
	AuthorityEpoch   uint64
	ProviderIdentity string
	Mailboxes        []GoogleActiveMailbox
	Session          provider.SessionConfig
}

// GoogleMailboxAssignment is the secret-free, client-facing view of an
// active mailbox assignment. Provider mailbox IDs never cross this boundary.
type GoogleMailboxAssignment struct {
	LogicalMailboxID identity.LogicalMailboxID
	AuthorityEpoch   uint64
	MailboxHandle    string
	DisplayName      string
	Role             provider.SpecialUse
	ProviderIdentity string
}

func (setup GoogleMailboxSetup) ProviderMailboxEpoch(id string) uint64 {
	for _, mailbox := range setup.Mailboxes {
		if mailbox.ProviderMailbox.ID == id {
			return mailbox.ProviderMailbox.Epoch
		}
	}
	return 0
}

func (repository *Repository) SavePendingGoogle(ctx context.Context, input provider.PendingGoogleProvision) (provider.GoogleDiscovery, error) {
	if repository == nil || repository.pool == nil || input.Account.IsZero() {
		return provider.GoogleDiscovery{}, provider.ErrInvalid
	}
	if len(input.Mailboxes) > provider.GoogleSetupMailboxLimit {
		return provider.GoogleDiscovery{}, provider.ErrResourceLimit
	}
	if err := googleProvisionInputError(input); err != nil {
		return provider.GoogleDiscovery{}, err
	}
	var result provider.GoogleDiscovery
	err := repository.transact(ctx, func(tx pgx.Tx) error {
		var accountExists bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM node_accounts WHERE id=$1)", input.Account.String()).Scan(&accountExists); err != nil {
			return err
		}
		if !accountExists {
			return mail.ErrNotFound
		}
		if _, err := tx.Exec(ctx, "INSERT INTO node_google_provider_identities(account_id,provider_identity_normalized) VALUES($1,$2)", input.Account.String(), input.ProviderIdentity); err != nil {
			return err
		}
		var generation int64
		if err := tx.QueryRow(ctx, "INSERT INTO node_google_discovery_generations(account_id,provider_identity_normalized) VALUES($1,$2) RETURNING id", input.Account.String(), input.ProviderIdentity).Scan(&generation); err != nil {
			return err
		}
		for _, mailbox := range input.Mailboxes {
			if _, err := tx.Exec(ctx, "INSERT INTO node_google_discovery_mailboxes(generation_id,mailbox_handle,provider_mailbox_id,display_name,selectable,special_use) VALUES($1,$2,$3,$4,true,$5)", generation, mailbox.Handle, mailbox.ProviderMailboxID, mailbox.DisplayName, string(mailbox.Role)); err != nil {
				return err
			}
		}
		result = googleDiscovery(input.ProviderIdentity, input.Mailboxes)
		return nil
	})
	return result, googleSetupError(err)
}

func (repository *Repository) ValidatePendingGoogleAssignment(ctx context.Context, account identity.AccountID, assignment provider.PendingGoogleAssignment) error {
	if repository == nil || repository.pool == nil || account.IsZero() {
		return provider.ErrInvalid
	}
	if len(assignment.Handles) > provider.GoogleSetupMailboxLimit {
		return provider.ErrResourceLimit
	}
	if !validGoogleAssignment(account, assignment) {
		return provider.ErrInvalid
	}
	tx, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return googleSetupError(err)
	}
	defer tx.Rollback(ctx)
	if err := validatePendingGoogleAssignment(ctx, tx, account, assignment, false); err != nil {
		return googleSetupError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return googleSetupError(err)
	}
	return nil
}

// PreparePendingGoogleAssignment materializes only the explicit logical
// mailbox and its search revision before Setup promotes a mailbox-scoped
// credential. It never writes runtime configuration or assigns the discovery
// generation, so a later secret-store failure leaves a bounded, retryable
// unconfigured reservation.
func (repository *Repository) PreparePendingGoogleAssignment(ctx context.Context, account identity.AccountID, assignment provider.PendingGoogleAssignment) error {
	if repository == nil || repository.pool == nil || account.IsZero() {
		return provider.ErrInvalid
	}
	if len(assignment.Handles) > provider.GoogleSetupMailboxLimit {
		return provider.ErrResourceLimit
	}
	if !validGoogleAssignment(account, assignment) {
		return provider.ErrInvalid
	}
	err := repository.transact(ctx, func(tx pgx.Tx) error {
		exists, err := googleSetupAccountExists(ctx, tx, account)
		if err != nil {
			return err
		}
		if !exists {
			return mail.ErrNotFound
		}
		if _, err := tx.Exec(ctx, insertLogicalMailboxSQL, account.String(), assignment.LogicalMailboxID.Bytes()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "INSERT INTO node_search_revisions(account_id,logical_mailbox) VALUES($1,$2) ON CONFLICT DO NOTHING", account.String(), assignment.LogicalMailboxID.Bytes()); err != nil {
			return err
		}
		if err := validateGoogleLogicalMailbox(ctx, tx, account, assignment.LogicalMailboxID, true); err != nil {
			return err
		}
		generation, _, err := pendingGoogleGeneration(ctx, tx, account, true)
		if err != nil {
			return err
		}
		return validatePendingGoogleAssignmentForGeneration(ctx, tx, generation, assignment, true)
	})
	return googleSetupError(err)
}

func (repository *Repository) AssignPendingGoogle(ctx context.Context, account identity.AccountID, assignment provider.PendingGoogleAssignment) (provider.GoogleDiscovery, error) {
	if repository == nil || repository.pool == nil || account.IsZero() {
		return provider.GoogleDiscovery{}, provider.ErrInvalid
	}
	if len(assignment.Handles) > provider.GoogleSetupMailboxLimit {
		return provider.GoogleDiscovery{}, provider.ErrResourceLimit
	}
	if !validGoogleAssignment(account, assignment) {
		return provider.GoogleDiscovery{}, provider.ErrInvalid
	}
	var result provider.GoogleDiscovery
	err := repository.transact(ctx, func(tx pgx.Tx) error {
		exists, err := googleSetupAccountExists(ctx, tx, account)
		if err != nil {
			return err
		}
		if !exists {
			return mail.ErrNotFound
		}
		// A newly activated account deliberately has no implicit logical mailbox.
		// The explicit client target is therefore created here, in the same
		// transaction that validates the pending discovery and publishes its
		// runtime configuration. Nothing at account activation invents a
		// mailbox identity.
		if _, err := tx.Exec(ctx, insertLogicalMailboxSQL, account.String(), assignment.LogicalMailboxID.Bytes()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "INSERT INTO node_search_revisions(account_id,logical_mailbox) VALUES($1,$2) ON CONFLICT DO NOTHING", account.String(), assignment.LogicalMailboxID.Bytes()); err != nil {
			return err
		}
		if err := validateGoogleLogicalMailbox(ctx, tx, account, assignment.LogicalMailboxID, true); err != nil {
			return err
		}
		generation, identityValue, err := pendingGoogleGeneration(ctx, tx, account, true)
		if err != nil {
			return err
		}
		if err := validatePendingGoogleAssignmentForGeneration(ctx, tx, generation, assignment, true); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, "SELECT mailbox_handle,provider_mailbox_id,display_name,special_use FROM node_google_discovery_mailboxes WHERE generation_id=$1 ORDER BY mailbox_handle FOR UPDATE", generation)
		if err != nil {
			return err
		}
		mailboxes := make([]provider.PendingGoogleMailbox, 0, len(assignment.Handles))
		for rows.Next() {
			var row provider.PendingGoogleMailbox
			var role string
			if err := rows.Scan(&row.Handle, &row.ProviderMailboxID, &row.DisplayName, &role); err != nil {
				rows.Close()
				return err
			}
			row.Selectable, row.Role = true, provider.SpecialUse(role)
			mailboxes = append(mailboxes, row)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		if len(mailboxes) != len(assignment.Handles) {
			return mail.ErrConflict
		}
		if err := repository.checkMailboxCap(ctx, tx, account, assignment.LogicalMailboxID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "INSERT INTO node_provider_session_configs(account_id,logical_mailbox,provider_kind,imap_username,smtp_username,enabled) VALUES($1,$2,'gmail',$3,$3,true)", account.String(), assignment.LogicalMailboxID.Bytes(), identityValue); err != nil {
			return err
		}
		if err := claimConfiguredLogicalMailbox(ctx, tx, account, assignment.LogicalMailboxID, true); err != nil {
			return err
		}
		for _, mailbox := range mailboxes {
			if _, err := tx.Exec(ctx, "INSERT INTO node_provider_mailboxes(account_id,logical_mailbox,provider_mailbox_id,epoch,active) VALUES($1,$2,$3,1,true)", account.String(), assignment.LogicalMailboxID.Bytes(), mailbox.ProviderMailboxID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "INSERT INTO node_provider_mailbox_roles(account_id,logical_mailbox,provider_mailbox_id,provider_epoch,special_use) VALUES($1,$2,$3,1,$4)", account.String(), assignment.LogicalMailboxID.Bytes(), mailbox.ProviderMailboxID, string(mailbox.Role)); err != nil {
				return err
			}
		}
		command, err := tx.Exec(ctx, "UPDATE node_google_discovery_generations SET assigned_at=clock_timestamp() WHERE id=$1 AND assigned_at IS NULL", generation)
		if err != nil {
			return err
		}
		if command.RowsAffected() != 1 {
			return mail.ErrConflict
		}
		result = googleDiscovery(identityValue, mailboxes)
		return nil
	})
	return result, googleSetupError(err)
}

// ResolvePendingGoogleProvision recognizes one durable, unassigned Google
// discovery generation after a caller lost SavePendingGoogle's result. It is
// read-only and returns only the public discovery shape, never an OAuth value
// or the provider's raw mailbox coordinates.
func (repository *Repository) ResolvePendingGoogleProvision(ctx context.Context, account identity.AccountID) (provider.GoogleDiscovery, bool, error) {
	if repository == nil || repository.pool == nil || account.IsZero() {
		return provider.GoogleDiscovery{}, false, provider.ErrInvalid
	}
	tx, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return provider.GoogleDiscovery{}, false, googleSetupError(err)
	}
	defer tx.Rollback(ctx)

	var generation int64
	var identityValue string
	err = tx.QueryRow(ctx, `SELECT generation.id,generation.provider_identity_normalized
		FROM node_google_discovery_generations AS generation
		JOIN node_google_provider_identities AS identity
			ON identity.account_id=generation.account_id
			AND identity.provider_identity_normalized=generation.provider_identity_normalized
		WHERE generation.account_id=$1 AND generation.assigned_at IS NULL`, account.String()).Scan(&generation, &identityValue)
	if errors.Is(err, pgx.ErrNoRows) {
		exists, existsErr := googleSetupAccountExists(ctx, tx, account)
		if existsErr != nil {
			return provider.GoogleDiscovery{}, false, googleSetupError(existsErr)
		}
		if !exists {
			return provider.GoogleDiscovery{}, false, provider.ErrNotFound
		}
		if err := tx.Commit(ctx); err != nil {
			return provider.GoogleDiscovery{}, false, googleSetupError(err)
		}
		return provider.GoogleDiscovery{}, false, nil
	}
	if err != nil {
		return provider.GoogleDiscovery{}, false, googleSetupError(err)
	}
	if !validGoogleIdentity(identityValue) {
		return provider.GoogleDiscovery{}, false, provider.ErrConflict
	}

	rows, err := tx.Query(ctx, "SELECT mailbox_handle,display_name,special_use FROM node_google_discovery_mailboxes WHERE generation_id=$1 ORDER BY mailbox_handle", generation)
	if err != nil {
		return provider.GoogleDiscovery{}, false, googleSetupError(err)
	}
	discovery := provider.GoogleDiscovery{ProviderIdentity: identityValue}
	for rows.Next() {
		var mailbox provider.GoogleDiscoveredMailbox
		var role string
		if err := rows.Scan(&mailbox.Handle, &mailbox.DisplayName, &role); err != nil {
			rows.Close()
			return provider.GoogleDiscovery{}, false, googleSetupError(err)
		}
		if !validGoogleHandle(mailbox.Handle) || !validGoogleText(mailbox.DisplayName, false) || !validGoogleRole(provider.SpecialUse(role)) {
			rows.Close()
			return provider.GoogleDiscovery{}, false, provider.ErrConflict
		}
		mailbox.Role = role
		if mailbox.Role == string(provider.SpecialUseNone) {
			mailbox.Role = "other"
		}
		discovery.Mailboxes = append(discovery.Mailboxes, mailbox)
		if len(discovery.Mailboxes) > provider.GoogleSetupMailboxLimit {
			rows.Close()
			return provider.GoogleDiscovery{}, false, provider.ErrConflict
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return provider.GoogleDiscovery{}, false, googleSetupError(err)
	}
	rows.Close()
	// PostgreSQL's configured text collation is not the wire-order contract
	// for opaque base64url handles. Sort in Go so this resolver matches every
	// other GoogleDiscovery producer irrespective of database locale.
	sort.Slice(discovery.Mailboxes, func(left, right int) bool {
		return discovery.Mailboxes[left].Handle < discovery.Mailboxes[right].Handle
	})
	if len(discovery.Mailboxes) == 0 {
		return provider.GoogleDiscovery{}, false, provider.ErrConflict
	}
	if err := tx.Commit(ctx); err != nil {
		return provider.GoogleDiscovery{}, false, googleSetupError(err)
	}
	return discovery, true, nil
}

// ResolveCommittedGoogleAssignment recognizes only an exact, fully durable
// Gmail activation after a caller lost a post-commit response. It is a
// read-only reconciliation seam: it neither activates arbitrary configured
// mailboxes nor repairs partial state.
func (repository *Repository) ResolveCommittedGoogleAssignment(ctx context.Context, account identity.AccountID, assignment provider.PendingGoogleAssignment) (provider.GoogleDiscovery, bool, error) {
	if repository == nil || repository.pool == nil || account.IsZero() || !validGoogleAssignment(account, assignment) {
		return provider.GoogleDiscovery{}, false, provider.ErrInvalid
	}
	tx, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return provider.GoogleDiscovery{}, false, googleSetupError(err)
	}
	defer tx.Rollback(ctx)

	var generation int64
	var identityValue string
	err = tx.QueryRow(ctx, `SELECT generation.id,generation.provider_identity_normalized
		FROM node_google_discovery_generations AS generation
		JOIN node_google_provider_identities AS identity
			ON identity.account_id=generation.account_id
			AND identity.provider_identity_normalized=generation.provider_identity_normalized
		WHERE generation.account_id=$1 AND generation.assigned_at IS NOT NULL`, account.String()).Scan(&generation, &identityValue)
	if errors.Is(err, pgx.ErrNoRows) {
		return provider.GoogleDiscovery{}, false, nil
	}
	if err != nil {
		return provider.GoogleDiscovery{}, false, googleSetupError(err)
	}

	var authorityEpoch uint64
	var rawLogical []byte
	var providerKind string
	var imapUsername, smtpUsername string
	err = tx.QueryRow(ctx, `SELECT logical.authority_epoch,config.logical_mailbox,config.provider_kind,config.imap_username,config.smtp_username
		FROM node_provider_session_configs AS config
		JOIN node_logical_mailboxes AS logical ON logical.account_id=config.account_id AND logical.id=config.logical_mailbox
		WHERE config.account_id=$1 AND config.logical_mailbox=$2 AND config.enabled`, account.String(), assignment.LogicalMailboxID.Bytes()).Scan(&authorityEpoch, &rawLogical, &providerKind, &imapUsername, &smtpUsername)
	if errors.Is(err, pgx.ErrNoRows) {
		return provider.GoogleDiscovery{}, false, nil
	}
	if err != nil {
		return provider.GoogleDiscovery{}, false, googleSetupError(err)
	}
	parsedLogical, parseErr := identity.NewLogicalMailboxID(rawLogical)
	if parseErr != nil || parsedLogical != assignment.LogicalMailboxID || authorityEpoch == 0 || providerKind != string(provider.ProviderGmail) || !validGoogleIdentity(identityValue) || imapUsername != identityValue || smtpUsername != identityValue {
		return provider.GoogleDiscovery{}, false, nil
	}

	rows, err := tx.Query(ctx, "SELECT mailbox_handle,provider_mailbox_id,display_name,special_use FROM node_google_discovery_mailboxes WHERE generation_id=$1 ORDER BY mailbox_handle", generation)
	if err != nil {
		return provider.GoogleDiscovery{}, false, googleSetupError(err)
	}
	mailboxes := make([]provider.PendingGoogleMailbox, 0, len(assignment.Handles))
	for rows.Next() {
		var mailbox provider.PendingGoogleMailbox
		var role string
		if err := rows.Scan(&mailbox.Handle, &mailbox.ProviderMailboxID, &mailbox.DisplayName, &role); err != nil {
			rows.Close()
			return provider.GoogleDiscovery{}, false, googleSetupError(err)
		}
		mailbox.Selectable, mailbox.Role = true, provider.SpecialUse(role)
		mailboxes = append(mailboxes, mailbox)
		if len(mailboxes) > provider.GoogleSetupMailboxLimit {
			rows.Close()
			return provider.GoogleDiscovery{}, false, nil
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return provider.GoogleDiscovery{}, false, googleSetupError(err)
	}
	rows.Close()
	if googleProvisionInputError(provider.PendingGoogleProvision{Account: account, ProviderIdentity: identityValue, Mailboxes: mailboxes}) != nil || !sameGoogleAssignmentHandles(assignment.Handles, mailboxes) {
		return provider.GoogleDiscovery{}, false, nil
	}

	rows, err = tx.Query(ctx, `SELECT mailbox.provider_mailbox_id,mailbox.epoch,COALESCE(role.special_use,'')
		FROM node_provider_mailboxes AS mailbox
		LEFT JOIN node_provider_mailbox_roles AS role ON role.account_id=mailbox.account_id AND role.logical_mailbox=mailbox.logical_mailbox AND role.provider_mailbox_id=mailbox.provider_mailbox_id AND role.provider_epoch=mailbox.epoch
		WHERE mailbox.account_id=$1 AND mailbox.logical_mailbox=$2 AND mailbox.active
		ORDER BY mailbox.provider_mailbox_id,mailbox.epoch`, account.String(), assignment.LogicalMailboxID.Bytes())
	if err != nil {
		return provider.GoogleDiscovery{}, false, googleSetupError(err)
	}
	active := make(map[string]provider.SpecialUse, len(mailboxes))
	for rows.Next() {
		var providerMailbox mail.ProviderMailbox
		var role string
		if err := rows.Scan(&providerMailbox.ID, &providerMailbox.Epoch, &role); err != nil {
			rows.Close()
			return provider.GoogleDiscovery{}, false, googleSetupError(err)
		}
		if providerMailbox.Validate() != nil || !validGoogleRole(provider.SpecialUse(role)) {
			rows.Close()
			return provider.GoogleDiscovery{}, false, nil
		}
		if _, exists := active[providerMailbox.ID]; exists {
			rows.Close()
			return provider.GoogleDiscovery{}, false, nil
		}
		active[providerMailbox.ID] = provider.SpecialUse(role)
		if len(active) > provider.GoogleSetupMailboxLimit {
			rows.Close()
			return provider.GoogleDiscovery{}, false, nil
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return provider.GoogleDiscovery{}, false, googleSetupError(err)
	}
	rows.Close()
	if len(active) != len(mailboxes) {
		return provider.GoogleDiscovery{}, false, nil
	}
	for _, mailbox := range mailboxes {
		if active[mailbox.ProviderMailboxID] != mailbox.Role {
			return provider.GoogleDiscovery{}, false, nil
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return provider.GoogleDiscovery{}, false, googleSetupError(err)
	}
	return googleDiscovery(identityValue, mailboxes), true, nil
}

func sameGoogleAssignmentHandles(handles []string, mailboxes []provider.PendingGoogleMailbox) bool {
	if len(handles) != len(mailboxes) {
		return false
	}
	seen := make(map[string]struct{}, len(handles))
	for _, handle := range handles {
		seen[handle] = struct{}{}
	}
	for _, mailbox := range mailboxes {
		if _, exists := seen[mailbox.Handle]; !exists {
			return false
		}
	}
	return true
}

func (repository *Repository) LoadGoogleMailboxSetup(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID) (GoogleMailboxSetup, error) {
	if repository == nil || repository.pool == nil || account.IsZero() || logical == (identity.LogicalMailboxID{}) {
		return GoogleMailboxSetup{}, provider.ErrInvalid
	}
	tx, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return GoogleMailboxSetup{}, googleSetupError(err)
	}
	defer tx.Rollback(ctx)
	var result GoogleMailboxSetup
	var rawLogical []byte
	var identityValue string
	var providerKind string
	var oauthClient, gmailAuthentication string
	var matchedIdentity *string
	// Several Google identities may belong to one account; the session's own
	// identity row is the one whose normalized identity is its IMAP username.
	// An account without identity rows has no Google setup (not found); a
	// session whose identity row is missing is a conflict, exactly as when the
	// account could hold only one identity row.
	err = tx.QueryRow(ctx, `SELECT logical.authority_epoch,config.logical_mailbox,identity.provider_identity_normalized,config.provider_kind,config.imap_username,config.smtp_username,config.oauth_client,config.gmail_authentication
		FROM node_provider_session_configs AS config
		JOIN node_logical_mailboxes AS logical ON logical.account_id=config.account_id AND logical.id=config.logical_mailbox
		LEFT JOIN node_google_provider_identities AS identity ON identity.account_id=config.account_id AND identity.provider_identity_normalized=config.imap_username
		WHERE config.account_id=$1 AND config.logical_mailbox=$2 AND config.enabled
		  AND EXISTS(SELECT 1 FROM node_google_provider_identities WHERE account_id=config.account_id)`, account.String(), logical.Bytes()).Scan(&result.AuthorityEpoch, &rawLogical, &matchedIdentity, &providerKind, &result.Session.IMAPUsername, &result.Session.SMTPUsername, &oauthClient, &gmailAuthentication)
	if errors.Is(err, pgx.ErrNoRows) {
		return GoogleMailboxSetup{}, provider.ErrNotFound
	}
	if err != nil {
		return GoogleMailboxSetup{}, googleSetupError(err)
	}
	if matchedIdentity == nil {
		return GoogleMailboxSetup{}, provider.ErrConflict
	}
	identityValue = *matchedIdentity
	parsedLogical, err := identity.NewLogicalMailboxID(rawLogical)
	if err != nil || parsedLogical != logical || result.AuthorityEpoch == 0 || providerKind != string(provider.ProviderGmail) || !validGoogleIdentity(identityValue) || result.Session.IMAPUsername != identityValue || result.Session.SMTPUsername != identityValue {
		return GoogleMailboxSetup{}, provider.ErrConflict
	}
	result.ProviderIdentity = identityValue
	result.Session.Account, result.Session.Logical, result.Session.Provider = account, logical, provider.ProviderGmail
	if result.Session.GoogleOAuthClient, err = sessionOAuthClient(oauthClient); err != nil {
		return GoogleMailboxSetup{}, provider.ErrConflict
	}
	if result.Session.GmailAuthentication, err = sessionGmailAuthentication(gmailAuthentication); err != nil {
		return GoogleMailboxSetup{}, provider.ErrConflict
	}
	rows, err := tx.Query(ctx, `SELECT provider.provider_mailbox_id,provider.epoch,COALESCE(role.special_use,'')
		FROM node_provider_mailboxes AS provider
		LEFT JOIN node_provider_mailbox_roles AS role ON role.account_id=provider.account_id AND role.logical_mailbox=provider.logical_mailbox AND role.provider_mailbox_id=provider.provider_mailbox_id AND role.provider_epoch=provider.epoch
		WHERE provider.account_id=$1 AND provider.logical_mailbox=$2 AND provider.active
		ORDER BY provider.provider_mailbox_id,provider.epoch`, account.String(), logical.Bytes())
	if err != nil {
		return GoogleMailboxSetup{}, googleSetupError(err)
	}
	defer rows.Close()
	for rows.Next() {
		var mailbox GoogleActiveMailbox
		var role string
		if err := rows.Scan(&mailbox.ProviderMailbox.ID, &mailbox.ProviderMailbox.Epoch, &role); err != nil {
			return GoogleMailboxSetup{}, googleSetupError(err)
		}
		mailbox.Role = provider.SpecialUse(role)
		if mailbox.ProviderMailbox.Validate() != nil || !validGoogleRole(mailbox.Role) {
			return GoogleMailboxSetup{}, provider.ErrConflict
		}
		result.Mailboxes = append(result.Mailboxes, mailbox)
		if len(result.Mailboxes) > provider.GoogleSetupMailboxLimit {
			return GoogleMailboxSetup{}, provider.ErrResourceLimit
		}
	}
	if err := rows.Err(); err != nil {
		return GoogleMailboxSetup{}, googleSetupError(err)
	}
	if len(result.Mailboxes) == 0 {
		return GoogleMailboxSetup{}, provider.ErrNotFound
	}
	if err := tx.Commit(ctx); err != nil {
		return GoogleMailboxSetup{}, googleSetupError(err)
	}
	return result, nil
}

// LoadGoogleMailboxAssignments reads the durable active assignment contract
// without requiring a caller to send an empty mutation request. It joins the
// active runtime rows to the assigned discovery generation so the returned
// handles/display names are the exact values previously accepted by Setup.
func (repository *Repository) LoadGoogleMailboxAssignments(ctx context.Context, account identity.AccountID) ([]GoogleMailboxAssignment, error) {
	return repository.loadGoogleMailboxAssignments(ctx, account, nil)
}

func (repository *Repository) loadGoogleMailboxAssignments(ctx context.Context, account identity.AccountID, logicalFilter *identity.LogicalMailboxID) ([]GoogleMailboxAssignment, error) {
	if repository == nil || repository.pool == nil || account.IsZero() {
		return nil, provider.ErrInvalid
	}
	rows, err := repository.pool.Query(ctx, `SELECT DISTINCT ON (provider.logical_mailbox,provider.provider_mailbox_id) provider.logical_mailbox,logical.authority_epoch,discovery.mailbox_handle,discovery.display_name,discovery.special_use,google.provider_identity_normalized
		FROM node_provider_session_configs AS config
		JOIN node_logical_mailboxes AS logical ON logical.account_id=config.account_id AND logical.id=config.logical_mailbox
		JOIN node_provider_mailboxes AS provider ON provider.account_id=config.account_id AND provider.logical_mailbox=config.logical_mailbox AND provider.active
		JOIN node_provider_mailbox_roles AS role ON role.account_id=provider.account_id AND role.logical_mailbox=provider.logical_mailbox AND role.provider_mailbox_id=provider.provider_mailbox_id AND role.provider_epoch=provider.epoch
		JOIN node_google_provider_identities AS google ON google.account_id=config.account_id
		JOIN node_google_discovery_generations AS generation ON generation.account_id=google.account_id AND generation.provider_identity_normalized=google.provider_identity_normalized AND generation.assigned_at IS NOT NULL
		JOIN node_google_discovery_mailboxes AS discovery ON discovery.generation_id=generation.id AND discovery.provider_mailbox_id=provider.provider_mailbox_id
		WHERE config.account_id=$1 AND config.provider_kind=$2 AND config.enabled AND google.provider_identity_normalized=config.imap_username
		  AND ($3::bytea IS NULL OR config.logical_mailbox=$3::bytea)
		ORDER BY provider.logical_mailbox,provider.provider_mailbox_id,generation.id DESC`, account.String(), string(provider.ProviderGmail), optionalLogicalMailboxBytes(logicalFilter))
	if err != nil {
		return nil, googleSetupError(err)
	}
	defer rows.Close()
	assignments := make([]GoogleMailboxAssignment, 0, provider.GoogleSetupMailboxLimit)
	for rows.Next() {
		var rawLogical []byte
		var assignment GoogleMailboxAssignment
		var role string
		if err := rows.Scan(&rawLogical, &assignment.AuthorityEpoch, &assignment.MailboxHandle, &assignment.DisplayName, &role, &assignment.ProviderIdentity); err != nil {
			return nil, googleSetupError(err)
		}
		logical, err := identity.NewLogicalMailboxID(rawLogical)
		if err != nil || !validGoogleRole(provider.SpecialUse(role)) {
			return nil, provider.ErrConflict
		}
		assignment.LogicalMailboxID, assignment.Role = logical, provider.SpecialUse(role)
		if !validGoogleIdentity(assignment.ProviderIdentity) {
			return nil, provider.ErrConflict
		}
		assignments = append(assignments, assignment)
		if len(assignments) > provider.GoogleSetupMailboxLimit {
			return nil, provider.ErrResourceLimit
		}
	}
	if err := rows.Err(); err != nil {
		return nil, googleSetupError(err)
	}
	if len(assignments) == 0 {
		return nil, provider.ErrNotFound
	}
	return assignments, nil
}

func validatePendingGoogleAssignment(ctx context.Context, tx pgx.Tx, account identity.AccountID, assignment provider.PendingGoogleAssignment, lock bool) error {
	if err := validateGoogleLogicalMailbox(ctx, tx, account, assignment.LogicalMailboxID, lock); err != nil {
		return err
	}
	generation, _, err := pendingGoogleGeneration(ctx, tx, account, lock)
	if err != nil {
		return err
	}
	return validatePendingGoogleAssignmentForGeneration(ctx, tx, generation, assignment, lock)
}

func validateGoogleLogicalMailbox(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID, lock bool) error {
	query := "SELECT authority_epoch FROM node_logical_mailboxes WHERE account_id=$1 AND id=$2"
	if lock {
		query += " FOR NO KEY UPDATE"
	}
	var authorityEpoch uint64
	err := tx.QueryRow(ctx, query, account.String(), logical.Bytes()).Scan(&authorityEpoch)
	if errors.Is(err, pgx.ErrNoRows) {
		exists, existsErr := googleSetupAccountExists(ctx, tx, account)
		if existsErr != nil {
			return existsErr
		}
		if !exists {
			return mail.ErrNotFound
		}
		// Validation is intentionally read-only. An activated account may name
		// an explicit logical target before that target is materialized by the
		// assignment transaction; no configured target can exist without the
		// logical row due to the database foreign key.
		return nil
	}
	if err != nil {
		return err
	}
	if authorityEpoch == 0 {
		return mail.ErrConflict
	}
	var configured bool
	err = tx.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1 FROM node_provider_session_configs
		WHERE account_id=$1 AND logical_mailbox=$2
	) OR EXISTS(
		SELECT 1 FROM node_provider_mailboxes
		WHERE account_id=$1 AND logical_mailbox=$2 AND active
	)`, account.String(), logical.Bytes()).Scan(&configured)
	if err != nil {
		return err
	}
	if configured {
		return mail.ErrConflict
	}
	return nil
}

func googleSetupAccountExists(ctx context.Context, tx pgx.Tx, account identity.AccountID) (bool, error) {
	var exists bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM node_accounts WHERE id=$1)", account.String()).Scan(&exists); err != nil {
		return false, err
	}
	return exists, nil
}

func pendingGoogleGeneration(ctx context.Context, tx pgx.Tx, account identity.AccountID, lock bool) (int64, string, error) {
	var generation int64
	var identityValue string
	query := "SELECT generation.id,generation.provider_identity_normalized FROM node_google_discovery_generations AS generation WHERE generation.account_id=$1 AND generation.assigned_at IS NULL"
	if lock {
		query += " FOR UPDATE"
	}
	err := tx.QueryRow(ctx, query, account.String()).Scan(&generation, &identityValue)
	if errors.Is(err, pgx.ErrNoRows) {
		var exists bool
		if check := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM node_accounts WHERE id=$1)", account.String()).Scan(&exists); check != nil {
			return 0, "", check
		}
		if !exists {
			return 0, "", mail.ErrNotFound
		}
		return 0, "", mail.ErrNotFound
	}
	if err != nil {
		return 0, "", err
	}
	return generation, identityValue, nil
}

func validatePendingGoogleAssignmentForGeneration(ctx context.Context, tx pgx.Tx, generation int64, assignment provider.PendingGoogleAssignment, lock bool) error {
	query := "SELECT mailbox_handle FROM node_google_discovery_mailboxes WHERE generation_id=$1"
	if lock {
		query += " FOR UPDATE"
	}
	rows, err := tx.Query(ctx, query, generation)
	if err != nil {
		return err
	}
	defer rows.Close()
	available := make(map[string]struct{}, len(assignment.Handles))
	for rows.Next() {
		var handle string
		if err := rows.Scan(&handle); err != nil {
			return err
		}
		available[handle] = struct{}{}
		if len(available) > provider.GoogleSetupMailboxLimit {
			return provider.ErrResourceLimit
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(available) != len(assignment.Handles) {
		return mail.ErrConflict
	}
	for _, handle := range assignment.Handles {
		if _, exists := available[handle]; !exists {
			return mail.ErrNotFound
		}
	}
	return nil
}

func googleProvisionInputError(input provider.PendingGoogleProvision) error {
	if input.Account.IsZero() || !validGoogleIdentity(input.ProviderIdentity) || len(input.Mailboxes) == 0 {
		return provider.ErrInvalid
	}
	handles, ids, roles := make(map[string]struct{}, len(input.Mailboxes)), make(map[string]struct{}, len(input.Mailboxes)), make(map[provider.SpecialUse]struct{})
	for _, mailbox := range input.Mailboxes {
		if !mailbox.Selectable || !validGoogleHandle(mailbox.Handle) || !validGoogleText(mailbox.ProviderMailboxID, true) || !validGoogleText(mailbox.DisplayName, false) || !validGoogleRole(mailbox.Role) {
			return provider.ErrInvalid
		}
		if _, exists := handles[mailbox.Handle]; exists {
			return provider.ErrConflict
		}
		handles[mailbox.Handle] = struct{}{}
		if _, exists := ids[mailbox.ProviderMailboxID]; exists {
			return provider.ErrConflict
		}
		ids[mailbox.ProviderMailboxID] = struct{}{}
		if mailbox.Role != provider.SpecialUseNone {
			if _, exists := roles[mailbox.Role]; exists {
				return provider.ErrConflict
			}
			roles[mailbox.Role] = struct{}{}
		}
	}
	return nil
}

func validGoogleAssignment(account identity.AccountID, assignment provider.PendingGoogleAssignment) bool {
	if account.IsZero() || assignment.LogicalMailboxID == (identity.LogicalMailboxID{}) || len(assignment.Handles) == 0 || len(assignment.Handles) > provider.GoogleSetupMailboxLimit {
		return false
	}
	seen := make(map[string]struct{}, len(assignment.Handles))
	for _, handle := range assignment.Handles {
		if !validGoogleHandle(handle) {
			return false
		}
		if _, exists := seen[handle]; exists {
			return false
		}
		seen[handle] = struct{}{}
	}
	return true
}

func validGoogleIdentity(value string) bool {
	if len(value) < 3 || len(value) > 320 || value != strings.ToLower(value) || strings.TrimSpace(value) != value || strings.ContainsAny(value, "\r\n\x00") {
		return false
	}
	parsed, err := netmail.ParseAddress(value)
	return err == nil && parsed.Address == value && strings.Count(value, "@") == 1
}
func validGoogleHandle(value string) bool {
	decoded, err := base64.RawURLEncoding.DecodeString(value)
	return err == nil && len(decoded) == 32 && base64.RawURLEncoding.EncodeToString(decoded) == value
}
func validGoogleText(value string, required bool) bool {
	return (!required || value != "") && len(value) <= 512 && !strings.ContainsAny(value, "\r\n\x00")
}
func validGoogleRole(value provider.SpecialUse) bool {
	switch value {
	case provider.SpecialUseNone, provider.SpecialUseInbox, provider.SpecialUseSent, provider.SpecialUseDrafts, provider.SpecialUseTrash, provider.SpecialUseJunk, provider.SpecialUseArchive, provider.SpecialUseAll:
		return true
	}
	return false
}
func googleDiscovery(identityValue string, mailboxes []provider.PendingGoogleMailbox) provider.GoogleDiscovery {
	ordered := append([]provider.PendingGoogleMailbox(nil), mailboxes...)
	sort.Slice(ordered, func(left, right int) bool { return ordered[left].Handle < ordered[right].Handle })
	result := provider.GoogleDiscovery{ProviderIdentity: identityValue, Mailboxes: make([]provider.GoogleDiscoveredMailbox, len(ordered))}
	for index, mailbox := range ordered {
		role := string(mailbox.Role)
		if mailbox.Role == provider.SpecialUseNone {
			role = "other"
		}
		result.Mailboxes[index] = provider.GoogleDiscoveredMailbox{DisplayName: mailbox.DisplayName, Handle: mailbox.Handle, Role: role}
	}
	return result
}

// googleSetupError is the provider setup port's complete external error
// vocabulary. The generic repository retains mail errors for its own callers,
// but setup callers must never infer database details or accidentally map a
// durable conflict into an unavailable OAuth outcome.
func googleSetupError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, provider.ErrInvalid) || errors.Is(err, provider.ErrNotFound) || errors.Is(err, provider.ErrConflict) || errors.Is(err, provider.ErrUnavailable) || errors.Is(err, provider.ErrResourceLimit) || errors.Is(err, provider.ErrMailboxLimit) {
		return err
	}
	err = normalizeNodeError(err)
	switch {
	case errors.Is(err, mail.ErrNotFound):
		return provider.ErrNotFound
	case errors.Is(err, mail.ErrConflict), errors.Is(err, mail.ErrStaleEpoch), errors.Is(err, mail.ErrRevisionMismatch):
		return provider.ErrConflict
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return provider.ErrUnavailable
	default:
		return provider.ErrUnavailable
	}
}

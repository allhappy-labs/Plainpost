package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// MailboxAssignment is the provider-neutral, secret-free view used by the
// authenticated client read surface. MailboxHandle is deterministic but
// opaque; the provider mailbox ID, endpoint and credential never cross this
// boundary.
type MailboxAssignment struct {
	LogicalMailboxID identity.LogicalMailboxID
	AuthorityEpoch   uint64
	MailboxHandle    string
	DisplayName      string
	Role             provider.SpecialUse
	ProviderIdentity string
	ProviderKind     provider.ProviderKind
}

// LoadMailboxAssignments reads active assignments for every supported
// provider. Google discovery remains owned by LoadGoogleMailboxAssignments;
// this method only composes that existing read with the generic projection so
// Google setup and mutation semantics stay provider-specific.
func (repository *Repository) LoadMailboxAssignments(ctx context.Context, account identity.AccountID) ([]MailboxAssignment, error) {
	return repository.loadMailboxAssignments(ctx, account, nil)
}

// LoadPrimaryMailboxAssignments is the legacy single-account projection of
// LoadMailboxAssignments: the primary provider account's active assignments
// only. It returns provider.ErrNotFound when the account has no primary
// account or that account has no active assignment.
func (repository *Repository) LoadPrimaryMailboxAssignments(ctx context.Context, account identity.AccountID) ([]MailboxAssignment, error) {
	if repository == nil || repository.pool == nil || account.IsZero() {
		return nil, provider.ErrInvalid
	}
	primary, found, err := repository.PrimaryLogicalMailbox(ctx, account)
	if err != nil {
		return nil, googleSetupError(err)
	}
	if !found {
		return nil, provider.ErrNotFound
	}
	return repository.loadMailboxAssignments(ctx, account, &primary)
}

// loadMailboxAssignments optionally narrows every provider read to one logical
// mailbox, so the per-read row bound applies to that provider account alone.
func (repository *Repository) loadMailboxAssignments(ctx context.Context, account identity.AccountID, logical *identity.LogicalMailboxID) ([]MailboxAssignment, error) {
	if repository == nil || repository.pool == nil || account.IsZero() || logical != nil && *logical == (identity.LogicalMailboxID{}) {
		return nil, provider.ErrInvalid
	}
	result := make([]MailboxAssignment, 0, provider.GoogleSetupMailboxLimit)
	google, err := repository.loadGoogleMailboxAssignments(ctx, account, logical)
	if err != nil && !errors.Is(err, provider.ErrNotFound) {
		return nil, err
	}
	for _, row := range google {
		result = append(result, MailboxAssignment{
			LogicalMailboxID: row.LogicalMailboxID,
			AuthorityEpoch:   row.AuthorityEpoch,
			MailboxHandle:    row.MailboxHandle,
			DisplayName:      row.DisplayName,
			Role:             row.Role,
			ProviderIdentity: row.ProviderIdentity,
			ProviderKind:     provider.ProviderGmail,
		})
	}

	imported, err := repository.loadImportedGoogleMailboxAssignments(ctx, account, logical, provider.GoogleSetupMailboxLimit-len(result))
	if err != nil {
		return nil, err
	}
	result = append(result, imported...)

	generic, err := repository.loadGenericMailboxAssignments(ctx, account, logical, provider.GoogleSetupMailboxLimit-len(result))
	if err != nil {
		return nil, err
	}
	result = append(result, generic...)
	if len(result) == 0 {
		return nil, provider.ErrNotFound
	}
	return result, nil
}

func (repository *Repository) loadGenericMailboxAssignments(ctx context.Context, account identity.AccountID, logicalFilter *identity.LogicalMailboxID, limit int) ([]MailboxAssignment, error) {
	if limit < 0 {
		return nil, provider.ErrResourceLimit
	}
	if limit == 0 {
		return nil, nil
	}
	rows, err := repository.pool.Query(ctx, `SELECT config.logical_mailbox,logical.authority_epoch,provider.provider_mailbox_id,provider.epoch,
		config.imap_username,config.smtp_username,config.generic_profile,COALESCE(role.special_use,'none')
		FROM node_provider_session_configs AS config
		JOIN node_logical_mailboxes AS logical
		  ON logical.account_id=config.account_id AND logical.id=config.logical_mailbox
		JOIN node_provider_mailboxes AS provider
		  ON provider.account_id=config.account_id
		 AND provider.logical_mailbox=config.logical_mailbox
		 AND provider.active
		LEFT JOIN node_provider_mailbox_roles AS role
		  ON role.account_id=provider.account_id
		 AND role.logical_mailbox=provider.logical_mailbox
		 AND role.provider_mailbox_id=provider.provider_mailbox_id
		 AND role.provider_epoch=provider.epoch
		WHERE config.account_id=$1 AND config.provider_kind=$2 AND config.enabled
		  AND ($4::bytea IS NULL OR config.logical_mailbox=$4::bytea)
		ORDER BY config.logical_mailbox,provider.provider_mailbox_id,provider.epoch
		LIMIT $3`, account.String(), string(provider.ProviderGeneric), limit+1, optionalLogicalMailboxBytes(logicalFilter))
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer rows.Close()
	result := make([]MailboxAssignment, 0, limit)
	for rows.Next() {
		if len(result) == limit {
			return nil, provider.ErrResourceLimit
		}
		var rawLogical []byte
		var providerMailbox, imapUsername, smtpUsername string
		var authorityEpoch uint64
		var epoch uint64
		var rawProfile []byte
		var rawRole string
		if err := rows.Scan(&rawLogical, &authorityEpoch, &providerMailbox, &epoch, &imapUsername, &smtpUsername, &rawProfile, &rawRole); err != nil {
			return nil, normalizeNodeError(err)
		}
		logical, err := identity.NewLogicalMailboxID(rawLogical)
		if err != nil || len(rawProfile) == 0 {
			return nil, provider.ErrConflict
		}
		var profile provider.GenericProfile
		if err := json.Unmarshal(rawProfile, &profile); err != nil {
			return nil, provider.ErrConflict
		}
		config := provider.SessionConfig{Account: account, Logical: logical, Provider: provider.ProviderGeneric, IMAPUsername: imapUsername, SMTPUsername: smtpUsername, Generic: &profile}
		if err := provider.ValidateSessionConfig(config); err != nil {
			return nil, provider.ErrConflict
		}
		role := provider.SpecialUse(rawRole)
		assignment, err := projectGenericMailboxAssignment(account, logical, providerMailbox, epoch, profile, role)
		if err != nil {
			return nil, err
		}
		assignment.AuthorityEpoch = authorityEpoch
		result = append(result, assignment)
	}
	if err := rows.Err(); err != nil {
		return nil, normalizeNodeError(err)
	}
	return result, nil
}

func optionalLogicalMailboxBytes(logical *identity.LogicalMailboxID) []byte {
	if logical == nil {
		return nil
	}
	return logical.Bytes()
}

func projectGenericMailboxAssignment(account identity.AccountID, logical identity.LogicalMailboxID, providerMailbox string, epoch uint64, profile provider.GenericProfile, declaredRole provider.SpecialUse) (MailboxAssignment, error) {
	if account.IsZero() || logical == (identity.LogicalMailboxID{}) || (&mail.ProviderMailbox{ID: providerMailbox, Epoch: epoch}).Validate() != nil || strings.ContainsAny(providerMailbox, "\x00\r\n") {
		return MailboxAssignment{}, provider.ErrConflict
	}
	providerIdentity, composing := profile.ComposingIdentity()
	if profile.ProviderIdentity != "" && !composing {
		return MailboxAssignment{}, provider.ErrConflict
	}
	displayName, inferredRole := genericMailboxFacts(providerMailbox, profile)
	if declaredRole != provider.SpecialUseNone && !validAssignmentRole(declaredRole) {
		return MailboxAssignment{}, provider.ErrConflict
	}
	if declaredRole != provider.SpecialUseNone && inferredRole != provider.SpecialUseNone && declaredRole != inferredRole {
		return MailboxAssignment{}, provider.ErrConflict
	}
	role := declaredRole
	if role == provider.SpecialUseNone {
		role = inferredRole
	}
	hash := sha256.New()
	hash.Write([]byte("plainpost.generic.mailbox.v1\x00"))
	hash.Write([]byte(account.String()))
	hash.Write([]byte{0})
	hash.Write(logical.Bytes())
	hash.Write([]byte{0})
	hash.Write([]byte(providerMailbox))
	hash.Write([]byte{0})
	hash.Write([]byte(strconv.FormatUint(epoch, 10)))
	digest := hash.Sum(nil)
	return MailboxAssignment{
		LogicalMailboxID: logical,
		MailboxHandle:    base64.RawURLEncoding.EncodeToString(digest),
		DisplayName:      displayName,
		Role:             role,
		ProviderIdentity: providerIdentity,
		ProviderKind:     provider.ProviderGeneric,
	}, nil
}

func validAssignmentRole(role provider.SpecialUse) bool {
	switch role {
	case provider.SpecialUseNone, provider.SpecialUseInbox, provider.SpecialUseSent, provider.SpecialUseDrafts, provider.SpecialUseTrash, provider.SpecialUseJunk, provider.SpecialUseArchive, provider.SpecialUseAll:
		return true
	default:
		return false
	}
}

func genericMailboxFacts(providerMailbox string, profile provider.GenericProfile) (string, provider.SpecialUse) {
	if strings.EqualFold(providerMailbox, "inbox") {
		return "Inbox", provider.SpecialUseInbox
	}
	if profile.Overrides.SentID != "" && strings.EqualFold(providerMailbox, profile.Overrides.SentID) {
		return "Sent", provider.SpecialUseSent
	}
	if profile.Overrides.TrashID != "" && strings.EqualFold(providerMailbox, profile.Overrides.TrashID) {
		return "Trash", provider.SpecialUseTrash
	}
	switch strings.ToLower(providerMailbox) {
	case "sent":
		return "Sent", provider.SpecialUseSent
	case "drafts":
		return "Drafts", provider.SpecialUseDrafts
	case "trash", "deleted", "deleted messages":
		return "Trash", provider.SpecialUseTrash
	case "junk", "spam":
		return "Junk", provider.SpecialUseJunk
	case "archive", "all mail":
		return "Archive", provider.SpecialUseArchive
	case "all":
		return "All Mail", provider.SpecialUseAll
	default:
		return providerMailbox, provider.SpecialUseNone
	}
}

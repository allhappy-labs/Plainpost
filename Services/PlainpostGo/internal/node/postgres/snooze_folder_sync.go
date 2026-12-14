package postgres

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// SyncsNewProviderMailboxes reports whether the logical mailbox's sync scope takes in a
// folder the Node adds (snooze's Plainpost/Snoozed), so the folder ensurer can refuse before
// it creates anything: Gmail syncs every folder; a generic profile only when it has no
// explicit SyncMailboxIDs list (GenericProfile.SyncsMailbox, syncProviderMailboxIncluded).
// A mailbox with no enabled session configuration is ErrNotFound.
func (r *Repository) SyncsNewProviderMailboxes(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID) (bool, error) {
	if r == nil || r.pool == nil || account.IsZero() {
		return false, mail.ErrConflict
	}
	kind, rawProfile, err := r.sessionProviderKind(ctx, account, logical)
	if err != nil {
		return false, err
	}
	switch kind {
	case string(provider.ProviderGmail):
		return true, nil
	case string(provider.ProviderGeneric):
		var profile provider.GenericProfile
		if len(rawProfile) == 0 || json.Unmarshal(rawProfile, &profile) != nil {
			return false, mail.ErrConflict
		}
		return len(profile.SyncMailboxIDs) == 0, nil
	}
	return false, mail.ErrConflict
}

// sessionProviderKind reads the enabled session configuration's provider kind and generic
// profile of a logical mailbox.
func (r *Repository) sessionProviderKind(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID) (string, []byte, error) {
	var kind string
	var rawProfile []byte
	err := r.pool.QueryRow(ctx, `SELECT provider_kind, generic_profile FROM node_provider_session_configs WHERE account_id=$1 AND logical_mailbox=$2 AND enabled`,
		account.String(), logical.Bytes()).Scan(&kind, &rawProfile)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil, mail.ErrNotFound
	}
	if err != nil {
		return "", nil, normalizeNodeError(err)
	}
	return kind, rawProfile, nil
}

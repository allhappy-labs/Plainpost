package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// maxIngestActionAttempts mirrors the node_ingest_actions attempts CHECK and
// ingest.maxActionAttempts.
const maxIngestActionAttempts = 6

type IngestActionState struct {
	ID        string
	MessageID string
	State     string
	LastError string
	// CompletedAt is when a done or failed action ended; zero while it is pending or running.
	CompletedAt time.Time
}

// ingestActionClassFilters are the claim's source predicates. They are literals, not
// parameters, so the planner can use each class's partial work index (0093).
var ingestActionClassFilters = map[ingest.ActionClass]string{
	ingest.AllActions:        "",
	ingest.ForegroundActions: " AND source<>'" + ingest.BulkMailSource + "'",
	ingest.BulkMailActions:   " AND source='" + ingest.BulkMailSource + "'",
}

func (r *Repository) ClaimIngestActions(ctx context.Context, owner string, now time.Time, lease time.Duration, limit int, class ingest.ActionClass) ([]ingest.ClaimedAction, error) {
	filter, known := ingestActionClassFilters[class]
	if r == nil || r.pool == nil || owner == "" || limit < 1 || !known {
		return nil, errors.New("ingest action claim is invalid")
	}
	query := `SELECT account_id::text,id::text,logical_mailbox,message_id,kind,destination_path,destination_role,seen,source,source_ref,attempts,deferred_since FROM node_ingest_actions
			WHERE ((state='pending' AND next_attempt_at<=$1) OR (state='running' AND lease_until<=$1))` + filter + `
			ORDER BY next_attempt_at,created_at LIMIT 1 FOR UPDATE SKIP LOCKED`
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer tx.Rollback(ctx)
	var claims []ingest.ClaimedAction
	for len(claims) < limit {
		var claim ingest.ClaimedAction
		var account string
		var logical []byte
		var path, role *string
		var seen *bool
		var deferredSince *time.Time
		err := tx.QueryRow(ctx, query, now).Scan(&account, &claim.ID, &logical, &claim.Action.MessageID, &claim.Action.Kind, &path, &role, &seen, &claim.Action.Source, &claim.Action.SourceRef, &claim.Attempts, &deferredSince)
		if errors.Is(err, pgx.ErrNoRows) {
			break
		}
		if err != nil {
			return nil, normalizeNodeError(err)
		}
		if claim.Attempts >= maxIngestActionAttempts {
			// The lease of a final attempt expired: the worker died or hung mid-run.
			// The action is out of attempts, so it fails rather than running again.
			if _, err := tx.Exec(ctx, "UPDATE node_ingest_actions SET state='failed',lease_owner=NULL,lease_until=NULL,last_error='lease_expired_attempts_exhausted',completed_at=clock_timestamp() WHERE account_id=$1 AND id=$2", account, claim.ID); err != nil {
				return nil, normalizeNodeError(err)
			}
			continue
		}
		if claim.Account, err = identity.ParseAccountID(account); err != nil {
			return nil, err
		}
		if claim.Mailbox, err = identity.NewLogicalMailboxID(logical); err != nil {
			return nil, err
		}
		claim.Action.AccountID, claim.Action.MailboxID = account, identity.EncodeLogicalMailboxID(claim.Mailbox)
		if path != nil {
			claim.Action.DestinationPath = *path
		}
		if role != nil {
			claim.Action.DestinationRole = *role
		}
		if seen != nil {
			claim.Action.Seen = *seen
		}
		if deferredSince != nil {
			claim.DeferredSince = deferredSince.UTC()
		}
		claim.Attempts++
		claim.Owner = owner
		if _, err := tx.Exec(ctx, "UPDATE node_ingest_actions SET state='running',lease_owner=$3,lease_until=$4,attempts=$5 WHERE account_id=$1 AND id=$2", account, claim.ID, owner, now.Add(lease), claim.Attempts); err != nil {
			return nil, normalizeNodeError(err)
		}
		claims = append(claims, claim)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, normalizeNodeError(err)
	}
	return claims, nil
}

func (r *Repository) FinishIngestAction(ctx context.Context, claim ingest.ClaimedAction, outcome ingest.ActionOutcome) error {
	var reason any
	if outcome.Reason != "" {
		reason = outcome.Reason
	}
	var tag interface{ RowsAffected() int64 }
	var err error
	switch outcome.State {
	case "done", "failed":
		tag, err = r.pool.Exec(ctx, "UPDATE node_ingest_actions SET state=$4,lease_owner=NULL,lease_until=NULL,last_error=$5,completed_at=clock_timestamp() WHERE account_id=$1 AND id=$2 AND lease_owner=$3", claim.Account.String(), claim.ID, claim.Owner, outcome.State, reason)
	case "pending":
		// A real provider try: a later deferral counts its day from scratch.
		tag, err = r.pool.Exec(ctx, "UPDATE node_ingest_actions SET state='pending',lease_owner=NULL,lease_until=NULL,last_error=$4,next_attempt_at=$5,deferred_since=NULL WHERE account_id=$1 AND id=$2 AND lease_owner=$3", claim.Account.String(), claim.ID, claim.Owner, reason, outcome.NextAttempt)
	case "deferred":
		// The lane never ran it: the claim's attempt is given back.
		if outcome.DeferredSince.IsZero() {
			return errors.New("ingest action outcome is invalid")
		}
		tag, err = r.pool.Exec(ctx, "UPDATE node_ingest_actions SET state='pending',lease_owner=NULL,lease_until=NULL,last_error=$4,next_attempt_at=$5,attempts=GREATEST(attempts-1,0),deferred_since=COALESCE(deferred_since,$6) WHERE account_id=$1 AND id=$2 AND lease_owner=$3", claim.Account.String(), claim.ID, claim.Owner, reason, outcome.NextAttempt, outcome.DeferredSince)
	default:
		return errors.New("ingest action outcome is invalid")
	}
	if err != nil {
		return normalizeNodeError(err)
	}
	if tag.RowsAffected() != 1 {
		return errors.New("ingest action lease was lost")
	}
	return nil
}

func (r *Repository) IngestActionStatus(ctx context.Context, account identity.AccountID, source, sourceRef string) ([]IngestActionState, error) {
	rows, err := r.pool.Query(ctx, "SELECT id::text,message_id,state,COALESCE(last_error,''),completed_at FROM node_ingest_actions WHERE account_id=$1 AND source=$2 AND source_ref=$3 ORDER BY created_at", account.String(), source, sourceRef)
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer rows.Close()
	var states []IngestActionState
	for rows.Next() {
		var state IngestActionState
		var completed *time.Time
		if err := rows.Scan(&state.ID, &state.MessageID, &state.State, &state.LastError, &completed); err != nil {
			return nil, normalizeNodeError(err)
		}
		if completed != nil {
			state.CompletedAt = completed.UTC()
		}
		states = append(states, state)
	}
	return states, rows.Err()
}

// currentLogicalAuthorityEpoch is the Node's own writer fence for a mailbox it
// acts on without a device: the current epoch, never a client-supplied one.
func (r *Repository) currentLogicalAuthorityEpoch(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID) (uint64, error) {
	var epoch uint64
	if err := r.pool.QueryRow(ctx, "SELECT authority_epoch FROM node_logical_mailboxes WHERE account_id=$1 AND id=$2", account.String(), logical.Bytes()).Scan(&epoch); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, mail.ErrNotFound
		}
		return 0, normalizeNodeError(err)
	}
	if epoch == 0 {
		return 0, ingest.ErrMailboxUnavailable
	}
	return epoch, nil
}

func (r *Repository) ResolveNodeActionMessage(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, messageID string) (provider.ProviderMessageRef, error) {
	epoch, err := r.currentLogicalAuthorityEpoch(ctx, account, logical)
	if err != nil {
		return provider.ProviderMessageRef{}, err
	}
	return r.ResolveClientMutationMessage(ctx, account, logical, epoch, messageID)
}

func (r *Repository) ResolveNodeActionMailboxPath(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, path string) (provider.MailboxRef, error) {
	epoch, err := r.currentLogicalAuthorityEpoch(ctx, account, logical)
	if err != nil {
		return provider.MailboxRef{}, err
	}
	return r.ResolveClientMutationMailboxPath(ctx, account, logical, epoch, path)
}

func (r *Repository) ResolveNodeActionSpecialUse(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, role provider.SpecialUse) (provider.MailboxRef, error) {
	epoch, err := r.currentLogicalAuthorityEpoch(ctx, account, logical)
	if err != nil {
		return provider.MailboxRef{}, err
	}
	return r.ResolveClientMutationSpecialUseMailbox(ctx, account, logical, epoch, role)
}

var (
	_ ingest.ActionStore    = (*Repository)(nil)
	_ ingest.ActionResolver = (*Repository)(nil)
)

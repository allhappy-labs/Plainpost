package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/rules"
	"github.com/allhappy-labs/plainpost/services/internal/node/userrecord"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

var (
	_ rules.ApplyStore  = (*Repository)(nil)
	_ rules.StatusStore = (*Repository)(nil)
)

// RuleRecordsTx returns the payloads of the account's live mail_rule.v1 user records,
// read inside the caller's transaction (the projection commit).
func (r *Repository) RuleRecordsTx(ctx context.Context, tx pgx.Tx, account identity.AccountID) ([][]byte, error) {
	records, err := r.userRecordsOfKind(ctx, tx, account, userrecord.KindMailRule)
	if err != nil {
		return nil, err
	}
	result := make([][]byte, 0, len(records))
	for _, record := range records {
		result = append(result, record.Payload)
	}
	return result, nil
}

// RuleRecord reads one live mail_rule.v1 payload outside any transaction.
func (r *Repository) RuleRecord(ctx context.Context, account identity.AccountID, ruleID string) ([]byte, bool, error) {
	return r.liveUserRecordPayload(ctx, account, userrecord.KindMailRule, ruleID)
}

// liveUserRecordPayload reads one live record's payload, opening it when it
// is sealed.
func (r *Repository) liveUserRecordPayload(ctx context.Context, account identity.AccountID, kind, recordID string) ([]byte, bool, error) {
	var payload, sealed []byte
	err := r.pool.QueryRow(ctx, `SELECT payload,payload_sealed FROM node_user_records WHERE account_id=$1 AND kind=$2 AND record_id=$3 AND NOT deleted`, account.String(), kind, recordID).Scan(&payload, &sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, normalizeNodeError(err)
	}
	payload, err = r.openBytes(ctx, contentseal.UserRecordPayload, userRecordRow(account.String(), kind, recordID), payload, sealed)
	if err != nil {
		return nil, false, err
	}
	return payload, true, nil
}

// ProviderIdentityTx is the address of the logical mailbox's provider account, the one
// devices derive its account ID from. Empty when it has no enabled configuration.
func (r *Repository) ProviderIdentityTx(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID) (string, error) {
	return providerIdentity(ctx, tx, account, logical)
}

func providerIdentity(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, account identity.AccountID, logical identity.LogicalMailboxID) (string, error) {
	var kind, imapUsername string
	var rawProfile []byte
	err := q.QueryRow(ctx, `SELECT provider_kind,imap_username,generic_profile FROM node_provider_session_configs WHERE account_id=$1 AND logical_mailbox=$2 AND enabled`, account.String(), logical.Bytes()).Scan(&kind, &imapUsername, &rawProfile)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", normalizeNodeError(err)
	}
	_, identityValue, err := providerIdentityFromConfig(kind, imapUsername, rawProfile)
	return identityValue, err
}

// MailboxIdentities lists every configured logical mailbox with its provider address.
func (r *Repository) MailboxIdentities(ctx context.Context, account identity.AccountID) ([]rules.MailboxIdentity, error) {
	accounts, err := r.LoadMailAccounts(ctx, account)
	if err != nil {
		return nil, err
	}
	result := make([]rules.MailboxIdentity, 0, len(accounts))
	for _, row := range accounts {
		result = append(result, rules.MailboxIdentity{Logical: row.LogicalMailboxID, ProviderIdentity: row.ProviderIdentity})
	}
	return result, nil
}

// DecidedRuleMessagesTx returns the message IDs among keys that a rule already acted
// on in this logical mailbox: a decision row for the message ID, or for another
// message with the same Message-ID header that is no longer in the Inbox, or whose
// rule move is done (a generic IMAP message the user moved back to the Inbox gets a
// new message ID, and sync may still list the moved copy until it reconciles). The ingest
// hook never acts again on them, so mail the user rescued from Junk stays where they
// put it. A second copy that arrives while the decided one is still in the Inbox is
// a duplicate delivery and is decided on its own.
func (r *Repository) DecidedRuleMessagesTx(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID, keys []rules.DecisionKey) (map[string]bool, error) {
	decided := map[string]bool{}
	if len(keys) == 0 {
		return decided, nil
	}
	messageIDs := make([]string, len(keys))
	rfcIDs := make([]string, len(keys))
	for index, key := range keys {
		messageIDs[index], rfcIDs[index] = key.MessageID, key.RFCMessageID
	}
	rows, err := tx.Query(ctx, `SELECT candidate.message_id FROM unnest($3::text[],$4::text[]) AS candidate(message_id,rfc_message_id)
		WHERE EXISTS (SELECT 1 FROM node_rule_message_actions AS decision
			WHERE decision.account_id=$1 AND decision.logical_mailbox=$2
				AND (decision.message_id=candidate.message_id
					OR (candidate.rfc_message_id<>'' AND decision.rfc_message_id=candidate.rfc_message_id
						-- the same message under a new ID only once the decided copy left
						-- the Inbox: its rule move is done (generic IMAP sync sees the
						-- removal only at the next reconcile) or it has no Inbox copy left.
						-- A second copy beside a copy still in the Inbox is a duplicate,
						-- decided anew.
						AND (EXISTS (SELECT 1 FROM node_rule_message_actions AS moved
							WHERE moved.account_id=decision.account_id AND moved.logical_mailbox=decision.logical_mailbox
								AND moved.message_id=decision.message_id AND moved.action IN ('moveToJunk','skipInbox')
								AND moved.state='done' AND moved.last_error IS NULL)
						OR NOT EXISTS (SELECT 1 FROM node_memberships AS membership
							JOIN node_provider_mailboxes AS source ON source.account_id=membership.account_id AND source.logical_mailbox=membership.logical_mailbox
								AND source.provider_mailbox_id=membership.provider_mailbox_id AND source.epoch=membership.epoch AND source.active
							JOIN node_provider_mailbox_roles AS role ON role.account_id=source.account_id AND role.logical_mailbox=source.logical_mailbox
								AND role.provider_mailbox_id=source.provider_mailbox_id AND role.provider_epoch=source.epoch AND role.special_use='inbox'
							WHERE membership.account_id=decision.account_id AND membership.logical_mailbox=decision.logical_mailbox
								AND membership.message_id=decision.message_id)))))`,
		account.String(), logical.Bytes(), messageIDs, rfcIDs)
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer rows.Close()
	for rows.Next() {
		var messageID string
		if err := rows.Scan(&messageID); err != nil {
			return nil, normalizeNodeError(err)
		}
		decided[messageID] = true
	}
	return decided, normalizeNodeError(rows.Err())
}

// InsertRuleActionsTx records decisions idempotently: a retried or replayed commit
// changes nothing, and a decision once made is never re-armed, by ingest or by an
// existing-mail run, so a message the user moved back to the Inbox stays there.
func (r *Repository) InsertRuleActionsTx(ctx context.Context, tx pgx.Tx, rows []rules.ActionRow) error {
	for _, row := range rows {
		ruleIDs, err := json.Marshal(row.RuleIDs)
		if err != nil || row.RuleIDs == nil {
			return mail.ErrConflict
		}
		if _, err := tx.Exec(ctx, `INSERT INTO node_rule_message_actions(account_id,logical_mailbox,message_id,rfc_message_id,action,rule_ids,run_id,state)
			VALUES($1,$2,$3,$4,$5,$6::jsonb,$7,$8)
			ON CONFLICT(tenant_id,account_id,logical_mailbox,message_id,action) DO NOTHING`,
			row.Account.String(), row.Logical.Bytes(), row.MessageID, nullableString(row.RFCMessageID), string(row.Action), string(ruleIDs), nullableString(row.RunID), string(row.State)); err != nil {
			return normalizeNodeError(err)
		}
	}
	return nil
}

// PendingApplyRequests lists the account's live mail_rule_apply.v1 requests that
// reached this Node no later than olderThan and have no run yet, oldest first. A
// request's age is its arrival here (the record's updated_at), so a device's clock
// never shortens the wait. A request whose payload no longer opens
// (contentseal.ErrCorrupt) is left out and recorded as a failed run, so it is
// never returned again; any other failure to open fails the page.
func (r *Repository) PendingApplyRequests(ctx context.Context, account identity.AccountID, olderThan time.Time, limit int) ([]rules.ApplyRequest, error) {
	if limit < 1 {
		return nil, mail.ErrConflict
	}
	rows, err := r.pool.Query(ctx, `SELECT record.record_id,record.payload,record.payload_sealed,record.updated_at FROM node_user_records AS record
		WHERE record.account_id=$1 AND record.kind=$2 AND NOT record.deleted AND record.updated_at<=$3
			AND NOT EXISTS (SELECT 1 FROM node_rule_runs AS run WHERE run.account_id=record.account_id AND run.run_id=record.record_id)
		ORDER BY record.updated_at,record.record_id LIMIT $4`, account.String(), userrecord.KindMailRuleApply, olderThan, limit)
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer rows.Close()
	var result []rules.ApplyRequest
	var sealed [][]byte
	for rows.Next() {
		var request rules.ApplyRequest
		var payloadSealed []byte
		if err := rows.Scan(&request.RunID, &request.Payload, &payloadSealed, &request.ArrivedAt); err != nil {
			return nil, normalizeNodeError(err)
		}
		result = append(result, request)
		sealed = append(sealed, payloadSealed)
	}
	if err := rows.Err(); err != nil {
		return nil, normalizeNodeError(err)
	}
	rows.Close()
	opened := result[:0]
	corrupt := 0
	for i := range result {
		payload, err := r.openBytes(ctx, contentseal.UserRecordPayload, userRecordRow(account.String(), userrecord.KindMailRuleApply, result[i].RunID), result[i].Payload, sealed[i])
		if errors.Is(err, contentseal.ErrCorrupt) {
			// A request that can never open must not stall the account's rule
			// queue for good: it is recorded as a run that matched nothing, so it
			// is never returned again. node_rule_runs has no failed state, and
			// a status record would need the payload this row can't give (its
			// rule ID is sealed in it), so "failed" here means closed with
			// rule '-' and 0 matched: the requesting device sees the run end
			// without moving anything. A key outage (ErrUnavailable, or the
			// key destroyed) still fails the page and records nothing.
			if _, err := r.pool.Exec(ctx, `INSERT INTO node_rule_runs(account_id,run_id,rule_id,matched) VALUES($1,$2,'-',0) ON CONFLICT DO NOTHING`, account.String(), result[i].RunID); err != nil {
				return nil, normalizeNodeError(err)
			}
			corrupt++
			continue
		}
		if err != nil {
			return nil, err
		}
		result[i].Payload = payload
		opened = append(opened, result[i])
	}
	if corrupt > 0 {
		slog.Warn("rule apply requests do not open; recorded as failed runs", "error_class", "apply_request_corrupt", "requests", corrupt)
	}
	return opened, nil
}

// InboxEnvelopes lists the logical mailbox's Inbox messages, newest first, with what
// rules match on, read as the ingest hook reads it: the first From address (the
// sender when there is none), To and Cc.
func (r *Repository) InboxEnvelopes(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, limit int) ([]rules.Envelope, error) {
	if limit < 1 {
		return nil, mail.ErrConflict
	}
	rows, err := r.pool.Query(ctx, `SELECT m.id,COALESCE(m.rfc_message_id,''),COALESCE(NULLIF(m.from_addresses->0->>'mailbox',''),m.sender),
			ARRAY(SELECT a->>'mailbox' FROM jsonb_array_elements(COALESCE(m.to_addresses,'[]'::jsonb)) AS a WHERE a->>'mailbox' IS NOT NULL),
			ARRAY(SELECT a->>'mailbox' FROM jsonb_array_elements(COALESCE(m.cc_addresses,'[]'::jsonb)) AS a WHERE a->>'mailbox' IS NOT NULL),
			m.subject,
			ARRAY(SELECT value FROM jsonb_array_elements_text(m.in_reply_to) WITH ORDINALITY AS e(value, position) ORDER BY position),
			ARRAY(SELECT value FROM jsonb_array_elements_text(m.message_references) WITH ORDINALITY AS e(value, position) ORDER BY position)
		FROM node_messages AS m
		WHERE m.account_id=$1 AND EXISTS (SELECT 1 FROM node_memberships AS membership
			JOIN node_provider_mailboxes AS source ON source.account_id=membership.account_id AND source.logical_mailbox=membership.logical_mailbox
				AND source.provider_mailbox_id=membership.provider_mailbox_id AND source.epoch=membership.epoch AND source.active
			JOIN node_provider_mailbox_roles AS role ON role.account_id=source.account_id AND role.logical_mailbox=source.logical_mailbox
				AND role.provider_mailbox_id=source.provider_mailbox_id AND role.provider_epoch=source.epoch AND role.special_use='inbox'
			WHERE membership.account_id=m.account_id AND membership.logical_mailbox=$2 AND membership.message_id=m.id)
		ORDER BY m.received_at DESC,m.id LIMIT $3`, account.String(), logical.Bytes(), limit)
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer rows.Close()
	var result []rules.Envelope
	for rows.Next() {
		var envelope rules.Envelope
		if err := rows.Scan(&envelope.MessageID, &envelope.RFCMessageID, &envelope.Message.From, &envelope.Message.To, &envelope.Message.CC, &envelope.Message.Subject,
			&envelope.Message.InReplyTo, &envelope.Message.References); err != nil {
			return nil, normalizeNodeError(err)
		}
		envelope.Message.RFCMessageID = envelope.RFCMessageID
		result = append(result, envelope)
	}
	return result, normalizeNodeError(rows.Err())
}

// RecordRuleRun queues an existing-mail run's actions and closes its request in one
// transaction, so a request is processed exactly once:
//   - a request deleted meanwhile (the device's Undo arrived late) queues nothing;
//   - a message a rule already acted on is left out, by message ID or, like the ingest
//     hook, by its Message-ID header once the decided copy left the Inbox: the Node's
//     marker is per message, so mail the user rescued from Junk never moves again.
//
// The run's matched count is the number of messages it queued work for.
func (r *Repository) RecordRuleRun(ctx context.Context, account identity.AccountID, runID, ruleID string, rows []rules.ActionRow) error {
	if account.IsZero() || runID == "" {
		return mail.ErrConflict
	}
	if ruleID == "" {
		ruleID = "-"
	}
	return r.transact(ctx, func(tx pgx.Tx) error {
		var deleted bool
		err := tx.QueryRow(ctx, `SELECT deleted FROM node_user_records WHERE account_id=$1 AND kind=$2 AND record_id=$3 FOR SHARE`,
			account.String(), userrecord.KindMailRuleApply, runID).Scan(&deleted)
		if errors.Is(err, pgx.ErrNoRows) {
			deleted = true
		} else if err != nil {
			return normalizeNodeError(err)
		}
		var queued []rules.ActionRow
		if !deleted {
			if queued, err = r.undecidedRuleRows(ctx, tx, account, rows); err != nil {
				return err
			}
		}
		if err := r.InsertRuleActionsTx(ctx, tx, queued); err != nil {
			return err
		}
		messages := map[string]bool{}
		for _, row := range queued {
			messages[string(row.Logical.Bytes())+"\x00"+row.MessageID] = true
		}
		_, err = tx.Exec(ctx, `INSERT INTO node_rule_runs(account_id,run_id,rule_id,matched) VALUES($1,$2,$3,$4) ON CONFLICT DO NOTHING`, account.String(), runID, ruleID, len(messages))
		return normalizeNodeError(err)
	})
}

// undecidedRuleRows keeps the rows whose message no rule has acted on yet.
func (r *Repository) undecidedRuleRows(ctx context.Context, tx pgx.Tx, account identity.AccountID, rows []rules.ActionRow) ([]rules.ActionRow, error) {
	byLogical := map[identity.LogicalMailboxID][]rules.DecisionKey{}
	var order []identity.LogicalMailboxID
	for _, row := range rows {
		if _, ok := byLogical[row.Logical]; !ok {
			order = append(order, row.Logical)
		}
		byLogical[row.Logical] = append(byLogical[row.Logical], rules.DecisionKey{MessageID: row.MessageID, RFCMessageID: row.RFCMessageID})
	}
	decided := map[identity.LogicalMailboxID]map[string]bool{}
	for _, logical := range order {
		ids, err := r.DecidedRuleMessagesTx(ctx, tx, account, logical, byLogical[logical])
		if err != nil {
			return nil, err
		}
		decided[logical] = ids
	}
	result := make([]rules.ActionRow, 0, len(rows))
	for _, row := range rows {
		if !decided[row.Logical][row.MessageID] {
			result = append(result, row)
		}
	}
	return result, nil
}

// ClaimRuleActions leases the account's due actions. An action whose last attempt's
// lease expired (the worker died mid-run) fails instead of running again.
func (r *Repository) ClaimRuleActions(ctx context.Context, account identity.AccountID, owner string, now time.Time, lease time.Duration, limit int) ([]rules.ClaimedAction, error) {
	if r == nil || r.pool == nil || account.IsZero() || owner == "" || limit < 1 || lease <= 0 {
		return nil, mail.ErrConflict
	}
	if _, err := r.pool.Exec(ctx, `UPDATE node_rule_message_actions SET state='failed',last_error='lease_expired_attempts_exhausted',lease_owner=NULL,lease_until=NULL,updated_at=clock_timestamp()
		WHERE account_id=$1 AND state='running' AND lease_until<=$2 AND attempts>=$3`, account.String(), now, rules.MaxAttempts); err != nil {
		return nil, normalizeNodeError(err)
	}
	rows, err := r.pool.Query(ctx, `WITH due AS (
			SELECT logical_mailbox,message_id,action FROM node_rule_message_actions
			WHERE account_id=$1 AND ((state='pending' AND available_at<=$2) OR (state='running' AND lease_until<=$2))
			ORDER BY available_at,message_id,action LIMIT $3 FOR UPDATE SKIP LOCKED)
		UPDATE node_rule_message_actions AS action SET state='running',lease_owner=$4,lease_until=$5,
			attempts=action.attempts+1,updated_at=clock_timestamp()
		FROM due WHERE action.account_id=$1 AND action.logical_mailbox=due.logical_mailbox AND action.message_id=due.message_id AND action.action=due.action
		RETURNING action.logical_mailbox,action.message_id,action.action,action.rule_ids,action.attempts,action.deferred_since,action.available_at`,
		account.String(), now, limit, owner, now.Add(lease))
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer rows.Close()
	type claimedRow struct {
		claim       rules.ClaimedAction
		availableAt time.Time
	}
	var claimed []claimedRow
	for rows.Next() {
		var rawLogical, rawRuleIDs []byte
		var row claimedRow
		var action string
		var deferredSince *time.Time
		if err := rows.Scan(&rawLogical, &row.claim.MessageID, &action, &rawRuleIDs, &row.claim.Attempts, &deferredSince, &row.availableAt); err != nil {
			return nil, normalizeNodeError(err)
		}
		logical, err := identity.NewLogicalMailboxID(rawLogical)
		if err != nil || json.Unmarshal(rawRuleIDs, &row.claim.RuleIDs) != nil {
			return nil, mail.ErrConflict
		}
		row.claim.Logical, row.claim.Action = logical, rules.Action(action)
		if deferredSince != nil {
			row.claim.DeferredSince = deferredSince.UTC()
		}
		claimed = append(claimed, row)
	}
	if err := rows.Err(); err != nil {
		return nil, normalizeNodeError(err)
	}
	// UPDATE … RETURNING does not keep the CTE's order: restore it, so a message's
	// Mark as Read runs before its move, as the hook queued them.
	slices.SortFunc(claimed, func(a, b claimedRow) int {
		if c := a.availableAt.Compare(b.availableAt); c != 0 {
			return c
		}
		if c := strings.Compare(a.claim.MessageID, b.claim.MessageID); c != 0 {
			return c
		}
		return strings.Compare(string(a.claim.Action), string(b.claim.Action))
	})
	result := make([]rules.ClaimedAction, 0, len(claimed))
	for _, row := range claimed {
		result = append(result, row.claim)
	}
	return result, nil
}

// FinishRuleAction ends a leased action as done, failed or skipped.
func (r *Repository) FinishRuleAction(ctx context.Context, account identity.AccountID, action rules.ClaimedAction, owner string, state rules.ActionState, lastError string) error {
	switch state {
	case rules.StateDone, rules.StateFailed, rules.StateSkipped:
	default:
		return mail.ErrConflict
	}
	tag, err := r.pool.Exec(ctx, `UPDATE node_rule_message_actions SET state=$6,last_error=$7,lease_owner=NULL,lease_until=NULL,updated_at=clock_timestamp()
		WHERE account_id=$1 AND logical_mailbox=$2 AND message_id=$3 AND action=$4 AND lease_owner=$5 AND state='running'`,
		account.String(), action.Logical.Bytes(), action.MessageID, string(action.Action), owner, string(state), nullableString(truncateRuleError(lastError)))
	return ruleLeaseResult(tag.RowsAffected(), err)
}

// RetryRuleAction returns a leased action to pending at availableAt; the attempt counts.
// The provider was tried, so any waiting for an unreachable mailbox is over.
func (r *Repository) RetryRuleAction(ctx context.Context, account identity.AccountID, action rules.ClaimedAction, owner string, availableAt time.Time, lastError string) error {
	tag, err := r.pool.Exec(ctx, `UPDATE node_rule_message_actions SET state='pending',deferred_since=NULL,available_at=$6,last_error=$7,lease_owner=NULL,lease_until=NULL,updated_at=clock_timestamp()
		WHERE account_id=$1 AND logical_mailbox=$2 AND message_id=$3 AND action=$4 AND lease_owner=$5 AND state='running'`,
		account.String(), action.Logical.Bytes(), action.MessageID, string(action.Action), owner, availableAt, nullableString(truncateRuleError(lastError)))
	return ruleLeaseResult(tag.RowsAffected(), err)
}

// DeferRuleAction returns a leased action to pending at availableAt and gives its
// attempt back: the mailbox lane was unavailable (or the mailbox not synced yet), so
// no provider work started. The first deferral starts the bounded wait.
func (r *Repository) DeferRuleAction(ctx context.Context, account identity.AccountID, action rules.ClaimedAction, owner string, availableAt time.Time, lastError string) error {
	tag, err := r.pool.Exec(ctx, `UPDATE node_rule_message_actions SET state='pending',attempts=GREATEST(attempts-1,0),deferred_since=COALESCE(deferred_since,clock_timestamp()),available_at=$6,last_error=$7,lease_owner=NULL,lease_until=NULL,updated_at=clock_timestamp()
		WHERE account_id=$1 AND logical_mailbox=$2 AND message_id=$3 AND action=$4 AND lease_owner=$5 AND state='running'`,
		account.String(), action.Logical.Bytes(), action.MessageID, string(action.Action), owner, availableAt, nullableString(truncateRuleError(lastError)))
	return ruleLeaseResult(tag.RowsAffected(), err)
}

var errRuleLeaseLost = errors.New("rule action lease was lost")

func ruleLeaseResult(affected int64, err error) error {
	if err != nil {
		return normalizeNodeError(err)
	}
	if affected != 1 {
		return errRuleLeaseLost
	}
	return nil
}

func truncateRuleError(value string) string {
	if len(value) > 512 {
		return strings.ToValidUTF8(value[:512], "")
	}
	return value
}

// RuleActionTarget resolves, when the action runs, where a rule action acts: the
// message's Inbox copy (for SpecialUseNone, which marks read, any active copy, the
// Inbox first) and, for a move, the account's mailbox with the destination role.
// mail.ErrNotFound when the message has no such copy any more (or the logical
// mailbox is gone); rules.ErrNoDestination when the account has no mailbox with
// the role; a retryable error while either mailbox has not been synced yet.
func (r *Repository) RuleActionTarget(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, messageID string, destination provider.SpecialUse) (provider.ProviderMessageRef, provider.MailboxRef, error) {
	if _, err := r.currentLogicalAuthorityEpoch(ctx, account, logical); err != nil {
		return provider.ProviderMessageRef{}, provider.MailboxRef{}, err
	}
	inboxOnly := destination != provider.SpecialUseNone
	var providerID, rawID string
	var epoch uint64
	var uidValidity *uint32
	err := r.pool.QueryRow(ctx, `SELECT membership.provider_mailbox_id,membership.epoch,membership.raw_id,source.observed_uid_validity
		FROM node_memberships AS membership
		JOIN node_provider_mailboxes AS source ON source.account_id=membership.account_id AND source.logical_mailbox=membership.logical_mailbox
			AND source.provider_mailbox_id=membership.provider_mailbox_id AND source.epoch=membership.epoch AND source.active
		LEFT JOIN node_provider_mailbox_roles AS role ON role.account_id=source.account_id AND role.logical_mailbox=source.logical_mailbox
			AND role.provider_mailbox_id=source.provider_mailbox_id AND role.provider_epoch=source.epoch AND role.special_use='inbox'
		WHERE membership.account_id=$1 AND membership.logical_mailbox=$2 AND membership.message_id=$3
			AND (NOT $4 OR role.special_use IS NOT NULL)
		ORDER BY (role.special_use IS NOT NULL) DESC,membership.provider_mailbox_id,membership.epoch,membership.raw_id
		LIMIT 1`, account.String(), logical.Bytes(), messageID, inboxOnly).Scan(&providerID, &epoch, &rawID, &uidValidity)
	if errors.Is(err, pgx.ErrNoRows) {
		return provider.ProviderMessageRef{}, provider.MailboxRef{}, mail.ErrNotFound
	}
	if err != nil {
		return provider.ProviderMessageRef{}, provider.MailboxRef{}, normalizeNodeError(err)
	}
	if uidValidity == nil || *uidValidity == 0 {
		return provider.ProviderMessageRef{}, provider.MailboxRef{}, rules.ErrTargetNotReady
	}
	ref := provider.ProviderMessageRef{Mailbox: provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: providerID, Epoch: epoch}, ExpectedUIDValidity: *uidValidity}, RawID: rawID}
	if !inboxOnly {
		return ref, provider.MailboxRef{}, nil
	}
	var destinationID string
	var destinationEpoch uint64
	var destinationValidity *uint32
	err = r.pool.QueryRow(ctx, `SELECT target.provider_mailbox_id,target.epoch,target.observed_uid_validity
		FROM node_provider_mailbox_roles AS role
		JOIN node_provider_mailboxes AS target ON target.account_id=role.account_id AND target.logical_mailbox=role.logical_mailbox
			AND target.provider_mailbox_id=role.provider_mailbox_id AND target.epoch=role.provider_epoch AND target.active
		WHERE role.account_id=$1 AND role.logical_mailbox=$2 AND role.special_use=$3
		ORDER BY target.provider_mailbox_id,target.epoch LIMIT 1`, account.String(), logical.Bytes(), string(destination)).Scan(&destinationID, &destinationEpoch, &destinationValidity)
	if errors.Is(err, pgx.ErrNoRows) {
		return provider.ProviderMessageRef{}, provider.MailboxRef{}, rules.ErrNoDestination
	}
	if err != nil {
		return provider.ProviderMessageRef{}, provider.MailboxRef{}, normalizeNodeError(err)
	}
	if destinationValidity == nil || *destinationValidity == 0 {
		return provider.ProviderMessageRef{}, provider.MailboxRef{}, rules.ErrTargetNotReady
	}
	return ref, provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: destinationID, Epoch: destinationEpoch}, ExpectedUIDValidity: *destinationValidity}, nil
}

// RuleActionCounts is each rule's results, in messages: applied (done with no error, so
// a message that had already left the Inbox or was gone when its move ran is not
// counted, nor is a notification silenced), failed and skipped, the latest failure's
// code, and the mailboxes where a Junk move was skipped that still have no Junk folder.
func (r *Repository) RuleActionCounts(ctx context.Context, account identity.AccountID, ruleIDs []string) ([]rules.RuleCounts, error) {
	if len(ruleIDs) == 0 {
		return nil, nil
	}
	rows, err := r.pool.Query(ctx, `SELECT rule_id,
			count(DISTINCT (action.logical_mailbox,action.message_id)) FILTER (WHERE action.state='done' AND action.action<>'suppressNotification' AND action.last_error IS NULL),
			count(DISTINCT (action.logical_mailbox,action.message_id)) FILTER (WHERE action.state='failed'),
			count(DISTINCT (action.logical_mailbox,action.message_id)) FILTER (WHERE action.state='skipped'),
			COALESCE((array_agg(action.last_error ORDER BY action.updated_at DESC) FILTER (WHERE action.state='failed' AND action.last_error IS NOT NULL))[1],''),
			COALESCE(array_agg(DISTINCT action.logical_mailbox) FILTER (WHERE action.state='skipped' AND action.last_error='no_junk_mailbox' AND junk.present IS NULL),'{}')
		FROM node_rule_message_actions AS action
		CROSS JOIN LATERAL jsonb_array_elements_text(action.rule_ids) AS rule_id
		LEFT JOIN LATERAL (SELECT true AS present FROM node_provider_mailbox_roles AS role
			JOIN node_provider_mailboxes AS box ON box.account_id=role.account_id AND box.logical_mailbox=role.logical_mailbox
				AND box.provider_mailbox_id=role.provider_mailbox_id AND box.epoch=role.provider_epoch AND box.active
			WHERE role.account_id=action.account_id AND role.logical_mailbox=action.logical_mailbox AND role.special_use='junk' LIMIT 1) AS junk ON action.state='skipped'
		WHERE action.account_id=$1 AND rule_id=ANY($2)
		GROUP BY rule_id ORDER BY rule_id`, account.String(), ruleIDs)
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer rows.Close()
	var result []rules.RuleCounts
	for rows.Next() {
		var count rules.RuleCounts
		var noJunk [][]byte
		if err := rows.Scan(&count.RuleID, &count.Applied, &count.Failed, &count.Skipped, &count.LastError, &noJunk); err != nil {
			return nil, normalizeNodeError(err)
		}
		for _, raw := range noJunk {
			logical, err := identity.NewLogicalMailboxID(raw)
			if err != nil {
				return nil, mail.ErrConflict
			}
			count.NoJunkLogical = append(count.NoJunkLogical, logical)
		}
		result = append(result, count)
	}
	return result, normalizeNodeError(rows.Err())
}

// RequeueRuleMovesAwaitingJunk returns to pending the Junk moves that were skipped for
// want of a Junk folder in mailboxes that now have one (a generic IMAP account gains
// its Junk role after the decision). It reports how many it requeued. The worker runs
// them as usual: a message no longer in the Inbox ends as not_in_inbox.
func (r *Repository) RequeueRuleMovesAwaitingJunk(ctx context.Context, account identity.AccountID) (int64, error) {
	tag, err := r.pool.Exec(ctx, `UPDATE node_rule_message_actions AS action SET state='pending',last_error=NULL,attempts=0,deferred_since=NULL,
			available_at=clock_timestamp(),updated_at=clock_timestamp()
		WHERE action.account_id=$1 AND action.state='skipped' AND action.action='moveToJunk' AND action.last_error='no_junk_mailbox'
			AND EXISTS (SELECT 1 FROM node_provider_mailbox_roles AS role
				JOIN node_provider_mailboxes AS box ON box.account_id=role.account_id AND box.logical_mailbox=role.logical_mailbox
					AND box.provider_mailbox_id=role.provider_mailbox_id AND box.epoch=role.provider_epoch AND box.active
				WHERE role.account_id=action.account_id AND role.logical_mailbox=action.logical_mailbox AND role.special_use='junk')`,
		account.String())
	if err != nil {
		return 0, normalizeNodeError(err)
	}
	return tag.RowsAffected(), nil
}

// RuleStatusWriter writes the Node's mail_rule_status.v1 records through the user-record
// repository directly, as the Node's own device: the client API refuses this kind from
// devices.
func (r *Repository) RuleStatusWriter(node identity.DeviceID) rules.StatusWriter {
	return rules.StatusWriterFunc(func(ctx context.Context, account identity.AccountID, ruleID string, payload []byte) error {
		_, err := r.ApplyUserRecordWrite(ctx, account, userrecord.Write{
			OperationID: "rule-status-" + uuid.NewString(), Kind: userrecord.KindMailRuleStatus,
			RecordID: ruleID, Payload: payload, Device: node,
		})
		return err
	})
}

// RuleStatusRecord reads a rule's live mail_rule_status.v1 payload.
func (r *Repository) RuleStatusRecord(ctx context.Context, account identity.AccountID, ruleID string) ([]byte, bool, error) {
	return r.liveUserRecordPayload(ctx, account, userrecord.KindMailRuleStatus, ruleID)
}

// ruleSilencesNotification evaluates the account's enabled rules against a message
// about to notify, for when the rules hook recorded nothing for it (it failed and
// was rolled back, or the message is a copy it skipped). A message a rule would
// silence or junk never notifies. With no rule records it costs one query.
func (r *Repository) ruleSilencesNotification(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, message mail.Message) (bool, error) {
	records, err := r.userRecordsOfKind(ctx, r.pool, account, userrecord.KindMailRule)
	if err != nil || len(records) == 0 {
		return false, err
	}
	var enabled []rules.Rule
	for _, record := range records {
		if rule, err := rules.DecodeRecord(record.Payload); err == nil && rule.IsEnabled {
			enabled = append(enabled, rule)
		}
	}
	if len(enabled) == 0 {
		return false, nil
	}
	address, err := providerIdentity(ctx, r.pool, account, logical)
	if err != nil {
		return false, err
	}
	accountID := ""
	if address != "" {
		accountID = rules.StableAccountID(address)
	}
	return rules.Silences(rules.Evaluate(ruleMessage(message), accountID, enabled)), nil
}

// persistentRuleReadError reports whether a rules read for a notification failed
// for a reason retrying won't fix: a malformed provider configuration or an invalid
// user-record query. Database and context errors stay retryable.
func persistentRuleReadError(err error) bool {
	return errors.Is(err, provider.ErrConflict) || errors.Is(err, userrecord.ErrInvalid)
}

// ruleMessage is what a rule sees of a stored message, as the ingest hook loads it:
// the first From address (the sender when there is none), To and Cc, and the
// Message-ID headers a thread rule matches.
func ruleMessage(message mail.Message) rules.Message {
	from := message.Sender
	if len(message.From) > 0 && message.From[0].Mailbox != "" {
		from = message.From[0].Mailbox
	}
	mailboxes := func(addresses []mail.Address) []string {
		result := make([]string, 0, len(addresses))
		for _, address := range addresses {
			if address.Mailbox != "" {
				result = append(result, address.Mailbox)
			}
		}
		return result
	}
	return rules.Message{
		From: from, To: mailboxes(message.To), CC: mailboxes(message.CC), Subject: message.Subject,
		RFCMessageID: message.RFCMessageID, InReplyTo: message.InReplyTo, References: message.References,
	}
}

package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// NotificationPolicy returns the mailbox override when present, otherwise
// the account default. The fallback is the architecture's Rich Preview v1
// default and requires no caller-managed configuration row.
func (repository *Repository) NotificationPolicy(ctx context.Context, account identity.AccountID, mailbox identity.LogicalMailboxID) (notification.MailboxPolicy, error) {
	if repository == nil || repository.pool == nil || ctx == nil || account.IsZero() || mailbox == (identity.LogicalMailboxID{}) {
		return notification.MailboxPolicy{}, fmt.Errorf("%w: notification policy database", notification.ErrConflict)
	}
	var mode string
	var version int32
	err := repository.pool.QueryRow(ctx, `SELECT mode,policy_version FROM node_notification_mailbox_policies WHERE account_id=$1 AND logical_mailbox=$2 AND NOT cleared`, account.String(), mailbox.Bytes()).Scan(&mode, &version)
	if errors.Is(err, pgx.ErrNoRows) {
		err = repository.pool.QueryRow(ctx, `SELECT mode,policy_version FROM node_notification_policy_defaults WHERE account_id=$1`, account.String()).Scan(&mode, &version)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return notification.MailboxPolicy{Mode: notification.PolicyRich, Version: 1}, nil
	}
	if err != nil {
		return notification.MailboxPolicy{}, normalizeNodeError(err)
	}
	policy := notification.MailboxPolicy{Mode: notification.PolicyMode(mode), Version: uint16(version)}
	if err := validateNotificationPolicy(policy); err != nil {
		return notification.MailboxPolicy{}, err
	}
	return policy, nil
}

func (repository *Repository) NotificationPolicyState(ctx context.Context, account identity.AccountID, mailbox *identity.LogicalMailboxID) (notification.PolicyState, error) {
	if repository == nil || repository.pool == nil || ctx == nil || account.IsZero() {
		return notification.PolicyState{}, fmt.Errorf("%w: notification policy database", notification.ErrConflict)
	}
	return repository.readNotificationPolicyState(ctx, repository.pool, account, mailbox, false)
}

func (repository *Repository) readNotificationPolicyState(ctx context.Context, queryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, account identity.AccountID, mailbox *identity.LogicalMailboxID, lock bool) (notification.PolicyState, error) {
	lockSuffix := ""
	if lock {
		lockSuffix = " FOR UPDATE"
	}
	mode, version, err := readPolicyRow(ctx, queryer, `SELECT mode,policy_version FROM node_notification_policy_defaults WHERE account_id=$1`+lockSuffix, account.String())
	if errors.Is(err, pgx.ErrNoRows) {
		mode, version = string(notification.PolicyRich), 1
	} else if err != nil {
		return notification.PolicyState{}, normalizeNodeError(err)
	}
	state := notification.PolicyState{Mode: notification.PolicyMode(mode), Version: uint16(version), ScopeVersion: uint16(version)}
	if mailbox == nil {
		return state, validatePolicyState(state)
	}
	var overrideMode string
	var overrideVersion int32
	var cleared bool
	err = queryer.QueryRow(ctx, `SELECT mode,policy_version,cleared FROM node_notification_mailbox_policies WHERE account_id=$1 AND logical_mailbox=$2`+lockSuffix, account.String(), mailbox.Bytes()).Scan(&overrideMode, &overrideVersion, &cleared)
	if errors.Is(err, pgx.ErrNoRows) {
		return state, validatePolicyState(state)
	}
	if err != nil {
		return notification.PolicyState{}, normalizeNodeError(err)
	}
	state.ScopeVersion = uint16(overrideVersion)
	if !cleared {
		state.Mode, state.Version, state.Override = notification.PolicyMode(overrideMode), uint16(overrideVersion), true
	}
	return state, validatePolicyState(state)
}

func (repository *Repository) ApplyNotificationPolicy(ctx context.Context, account identity.AccountID, update notification.PolicyUpdate) (notification.PolicyState, error) {
	if repository == nil || repository.pool == nil || ctx == nil || account.IsZero() || update.Device.IsZero() || update.Epoch == 0 || update.IdempotencyKey == "" || update.Expected == 0 {
		return notification.PolicyState{}, fmt.Errorf("%w: notification policy request", notification.ErrConflict)
	}
	if update.Clear {
		if update.Mailbox == nil || update.Mode != "" {
			return notification.PolicyState{}, fmt.Errorf("%w: notification policy clear", notification.ErrConflict)
		}
	} else if update.Mode != notification.PolicyRich && update.Mode != notification.PolicySenderSubject && update.Mode != notification.PolicyGeneric && update.Mode != notification.PolicyOff {
		return notification.PolicyState{}, fmt.Errorf("%w: notification policy mode", notification.ErrConflict)
	}
	digest := notificationPolicyUpdateDigest(update)
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return notification.PolicyState{}, normalizeNodeError(err)
	}
	defer tx.Rollback(ctx)
	// The policy row may not exist on the first write, so locking that row
	// with SELECT ... FOR UPDATE would leave concurrent first writers
	// unsynchronized. The account row is present for every valid request and
	// provides the stable per-account CAS fence for both absent and existing
	// default/override rows.
	var lockedAccount string
	if err := tx.QueryRow(ctx, `SELECT id::text FROM node_accounts WHERE id=$1 FOR UPDATE`, account.String()).Scan(&lockedAccount); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return notification.PolicyState{}, fmt.Errorf("%w: notification account", notification.ErrConflict)
		}
		return notification.PolicyState{}, normalizeNodeError(err)
	}
	var storedDigest []byte
	var resultMode string
	var resultVersion, resultScope int32
	var resultOverride bool
	err = tx.QueryRow(ctx, `SELECT request_digest,result_mode,result_version,result_scope_version,result_override FROM node_notification_policy_operations WHERE account_id=$1 AND idempotency_key=$2`, account.String(), update.IdempotencyKey).Scan(&storedDigest, &resultMode, &resultVersion, &resultScope, &resultOverride)
	if err == nil {
		if !equalDigest(storedDigest, digest) {
			return notification.PolicyState{}, fmt.Errorf("%w: notification policy idempotency key", notification.ErrConflict)
		}
		return notification.PolicyState{Mode: notification.PolicyMode(resultMode), Version: uint16(resultVersion), ScopeVersion: uint16(resultScope), Override: resultOverride}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return notification.PolicyState{}, normalizeNodeError(err)
	}
	state, err := repository.readNotificationPolicyState(ctx, tx, account, update.Mailbox, true)
	if err != nil {
		return notification.PolicyState{}, err
	}
	if update.Expected != state.ScopeVersion {
		return notification.PolicyState{}, fmt.Errorf("%w: stale notification policy version", notification.ErrConflict)
	}
	if update.Clear && !state.Override {
		return notification.PolicyState{}, fmt.Errorf("%w: notification mailbox override absent", notification.ErrConflict)
	}
	if state.ScopeVersion == ^uint16(0) {
		return notification.PolicyState{}, fmt.Errorf("%w: notification policy version exhausted", notification.ErrConflict)
	}
	next := state.ScopeVersion + 1
	if update.Mailbox == nil {
		if update.Clear {
			return notification.PolicyState{}, fmt.Errorf("%w: notification default cannot clear", notification.ErrConflict)
		}
		_, err = tx.Exec(ctx, `INSERT INTO node_notification_policy_defaults(account_id,mode,policy_version) VALUES($1,$2,$3) ON CONFLICT(tenant_id,account_id) DO UPDATE SET mode=EXCLUDED.mode,policy_version=EXCLUDED.policy_version,updated_at=clock_timestamp()`, account.String(), string(update.Mode), int32(next))
		state = notification.PolicyState{Mode: update.Mode, Version: next, ScopeVersion: next}
	} else {
		if update.Clear {
			_, err = tx.Exec(ctx, `UPDATE node_notification_mailbox_policies SET cleared=true,policy_version=$3,updated_at=clock_timestamp() WHERE account_id=$1 AND logical_mailbox=$2`, account.String(), update.Mailbox.Bytes(), int32(next))
			effective, readErr := repository.readNotificationPolicyState(ctx, tx, account, nil, false)
			if readErr != nil {
				return notification.PolicyState{}, readErr
			}
			effective.ScopeVersion, effective.Override = next, false
			state = effective
		} else {
			_, err = tx.Exec(ctx, `INSERT INTO node_notification_mailbox_policies(account_id,logical_mailbox,mode,policy_version,cleared) VALUES($1,$2,$3,$4,false) ON CONFLICT(tenant_id,account_id,logical_mailbox) DO UPDATE SET mode=EXCLUDED.mode,policy_version=EXCLUDED.policy_version,cleared=false,updated_at=clock_timestamp()`, account.String(), update.Mailbox.Bytes(), string(update.Mode), int32(next))
			state = notification.PolicyState{Mode: update.Mode, Version: next, ScopeVersion: next, Override: true}
		}
	}
	if err != nil {
		return notification.PolicyState{}, normalizeNodeError(err)
	}
	_, err = tx.Exec(ctx, `INSERT INTO node_notification_policy_operations(account_id,device_id,trust_epoch,idempotency_key,request_digest,logical_mailbox,clear_override,requested_mode,expected_version,result_mode,result_version,result_scope_version,result_override) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`, account.String(), update.Device.String(), update.Epoch, update.IdempotencyKey, digest[:], logicalBytes(update.Mailbox), update.Clear, nullablePolicyMode(update), update.Expected, string(state.Mode), int32(state.Version), int32(state.ScopeVersion), state.Override)
	if err != nil {
		return notification.PolicyState{}, normalizeNodeError(err)
	}
	if err = tx.Commit(ctx); err != nil {
		return notification.PolicyState{}, normalizeNodeError(err)
	}
	return state, nil
}

func readPolicyRow(ctx context.Context, queryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, query string, args ...any) (string, int32, error) {
	var mode string
	var version int32
	err := queryer.QueryRow(ctx, query, args...).Scan(&mode, &version)
	return mode, version, err
}
func validatePolicyState(state notification.PolicyState) error {
	return validateNotificationPolicy(notification.MailboxPolicy{Mode: state.Mode, Version: state.Version})
}
func logicalBytes(mailbox *identity.LogicalMailboxID) []byte {
	if mailbox == nil {
		return nil
	}
	return mailbox.Bytes()
}
func nullablePolicyMode(update notification.PolicyUpdate) any {
	if update.Clear {
		return nil
	}
	return string(update.Mode)
}
func equalDigest(left []byte, right [32]byte) bool {
	return len(left) == len(right) && string(left) == string(right[:])
}
func notificationPolicyUpdateDigest(update notification.PolicyUpdate) [32]byte {
	h := sha256.New()
	h.Write([]byte("Plainpost.NodeNotificationPolicy.v1"))
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], update.Epoch)
	h.Write(n[:])
	h.Write(update.Device[:])
	if update.Mailbox != nil {
		h.Write(update.Mailbox[:])
	}
	h.Write([]byte{0})
	h.Write([]byte(update.Mode))
	h.Write([]byte{0, boolByte(update.Clear)})
	binary.BigEndian.PutUint16(n[:2], update.Expected)
	h.Write(n[:2])
	h.Write([]byte(update.IdempotencyKey))
	var result [32]byte
	copy(result[:], h.Sum(nil))
	return result
}
func boolByte(value bool) byte {
	if value {
		return 1
	}
	return 0
}

// SetNotificationDefaultPolicy advances the account default policy version.
// Versions are monotonic so replay/deduplication cannot reinterpret an old
// envelope under a newly selected presentation policy.
func (repository *Repository) SetNotificationDefaultPolicy(ctx context.Context, account identity.AccountID, policy notification.MailboxPolicy) error {
	if repository == nil || repository.pool == nil || ctx == nil || account.IsZero() {
		return fmt.Errorf("%w: notification default policy database", notification.ErrConflict)
	}
	if err := validateNotificationPolicy(policy); err != nil {
		return err
	}
	_, err := repository.pool.Exec(ctx, `INSERT INTO node_notification_policy_defaults(account_id,mode,policy_version) VALUES($1,$2,$3) ON CONFLICT(tenant_id,account_id) DO UPDATE SET mode=EXCLUDED.mode,policy_version=EXCLUDED.policy_version,updated_at=clock_timestamp() WHERE EXCLUDED.policy_version > node_notification_policy_defaults.policy_version`, account.String(), string(policy.Mode), int32(policy.Version))
	return normalizeNodeError(err)
}

// SetNotificationMailboxPolicy advances one mailbox override independently
// from the global default. An override remains account-scoped and contains no
// message or provider data.
func (repository *Repository) SetNotificationMailboxPolicy(ctx context.Context, account identity.AccountID, mailbox identity.LogicalMailboxID, policy notification.MailboxPolicy) error {
	if repository == nil || repository.pool == nil || ctx == nil || account.IsZero() || mailbox == (identity.LogicalMailboxID{}) {
		return fmt.Errorf("%w: notification mailbox policy database", notification.ErrConflict)
	}
	if err := validateNotificationPolicy(policy); err != nil {
		return err
	}
	_, err := repository.pool.Exec(ctx, `INSERT INTO node_notification_mailbox_policies(account_id,logical_mailbox,mode,policy_version,cleared) VALUES($1,$2,$3,$4,false) ON CONFLICT(tenant_id,account_id,logical_mailbox) DO UPDATE SET mode=EXCLUDED.mode,policy_version=EXCLUDED.policy_version,cleared=false,updated_at=clock_timestamp() WHERE EXCLUDED.policy_version > node_notification_mailbox_policies.policy_version`, account.String(), mailbox.Bytes(), string(policy.Mode), int32(policy.Version))
	return normalizeNodeError(err)
}

func (repository *Repository) ClearNotificationMailboxPolicy(ctx context.Context, account identity.AccountID, mailbox identity.LogicalMailboxID) error {
	if repository == nil || repository.pool == nil || ctx == nil || account.IsZero() || mailbox == (identity.LogicalMailboxID{}) {
		return fmt.Errorf("%w: notification mailbox policy database", notification.ErrConflict)
	}
	_, err := repository.pool.Exec(ctx, `DELETE FROM node_notification_mailbox_policies WHERE account_id=$1 AND logical_mailbox=$2`, account.String(), mailbox.Bytes())
	return normalizeNodeError(err)
}

// NotificationWatermark is the last committed projection revision consumed
// for one logical mailbox. Missing rows intentionally read as revision zero.
func (repository *Repository) NotificationWatermark(ctx context.Context, account identity.AccountID, mailbox identity.LogicalMailboxID) (notification.NotificationWatermark, error) {
	if repository == nil || repository.pool == nil || ctx == nil || account.IsZero() || mailbox == (identity.LogicalMailboxID{}) {
		return notification.NotificationWatermark{}, fmt.Errorf("%w: notification watermark database", notification.ErrConflict)
	}
	var revision uint64
	err := repository.pool.QueryRow(ctx, `SELECT revision FROM node_mail_notification_watermarks WHERE account_id=$1 AND logical_mailbox=$2`, account.String(), mailbox.Bytes()).Scan(&revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return notification.NotificationWatermark{}, nil
	}
	if err != nil {
		return notification.NotificationWatermark{}, normalizeNodeError(err)
	}
	return notification.NotificationWatermark{Revision: revision}, nil
}

// AdvanceNotificationWatermark is an atomic monotonic CAS. Concurrent
// producers may race, but a stale revision can never move the watermark back.
func (repository *Repository) AdvanceNotificationWatermark(ctx context.Context, account identity.AccountID, mailbox identity.LogicalMailboxID, revision uint64) error {
	if repository == nil || repository.pool == nil || ctx == nil || account.IsZero() || mailbox == (identity.LogicalMailboxID{}) || revision == 0 {
		return fmt.Errorf("%w: notification watermark advance", notification.ErrConflict)
	}
	_, err := repository.pool.Exec(ctx, `INSERT INTO node_mail_notification_watermarks(account_id,logical_mailbox,revision) VALUES($1,$2,$3) ON CONFLICT(tenant_id,account_id,logical_mailbox) DO UPDATE SET revision=EXCLUDED.revision,updated_at=clock_timestamp() WHERE EXCLUDED.revision > node_mail_notification_watermarks.revision`, account.String(), mailbox.Bytes(), revision)
	return normalizeNodeError(err)
}

func validateNotificationPolicy(policy notification.MailboxPolicy) error {
	if policy.Version == 0 {
		return fmt.Errorf("%w: notification policy version", notification.ErrConflict)
	}
	switch policy.Mode {
	case notification.PolicyRich, notification.PolicySenderSubject, notification.PolicyGeneric, notification.PolicyOff:
		return nil
	default:
		return fmt.Errorf("%w: notification policy mode", notification.ErrConflict)
	}
}

var _ notification.PolicySource = (*Repository)(nil)
var _ notification.WatermarkSource = (*Repository)(nil)

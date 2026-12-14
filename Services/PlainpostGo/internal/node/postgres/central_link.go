package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

// PushTokenRow is one member iPhone's APNs route as it sent it to the Node
// (PUT /v1/devices/self/push-token, Batch 7), with the routing handle
// Central gave it once the Node registered it under its Central link.
type PushTokenRow struct {
	DeviceID           identity.DeviceID
	APNsToken          []byte
	Topic              string
	Environment        string
	AgreementPublicKey []byte
	TrustHead          trust.TrustCheckpoint
	RoutingHandle      *[32]byte
}

// RoutingHandleUpdate is Central's answer for one push-token route: the
// handle applies only while the row still holds APNsToken.
type RoutingHandleUpdate struct {
	DeviceID      identity.DeviceID
	APNsToken     []byte
	RoutingHandle [32]byte
}

func bumpCentralLinkSyncTx(ctx context.Context, tx pgx.Tx, account identity.AccountID) error {
	_, err := tx.Exec(ctx, `INSERT INTO node_central_link_sync(account_id,generation,synced_generation) VALUES($1,1,0)
		ON CONFLICT (tenant_id,account_id) DO UPDATE SET generation=node_central_link_sync.generation+1,updated_at=clock_timestamp()`, account.String())
	return err
}

// PutPushToken stores device's route. A changed token, topic or environment
// forgets the old routing handle (the next sync asks Central again). The
// device's legacy recipient row is switched off in the same transaction: a
// push-token route supersedes it. The Central recipient list is marked
// changed.
func (repository *Repository) PutPushToken(ctx context.Context, account identity.AccountID, row PushTokenRow) error {
	if repository == nil || repository.pool == nil || ctx == nil || account.IsZero() || row.DeviceID.IsZero() || len(row.APNsToken) == 0 || len(row.APNsToken) > 128 || len(row.AgreementPublicKey) != 65 || row.TrustHead.Epoch == 0 || row.TrustHead.Revision == 0 {
		return fmt.Errorf("push token is invalid")
	}
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return opaqueNotificationError(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `INSERT INTO node_push_tokens(account_id,device_id,apns_token,apns_topic,apns_environment,agreement_public_key,trust_epoch,trust_revision,trust_head,routing_handle,active)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,NULL,TRUE)
		ON CONFLICT (tenant_id,account_id,device_id) DO UPDATE SET
		  routing_handle=CASE WHEN node_push_tokens.apns_token=EXCLUDED.apns_token AND node_push_tokens.apns_topic=EXCLUDED.apns_topic AND node_push_tokens.apns_environment=EXCLUDED.apns_environment AND node_push_tokens.active THEN node_push_tokens.routing_handle ELSE NULL END,
		  apns_token=EXCLUDED.apns_token, apns_topic=EXCLUDED.apns_topic, apns_environment=EXCLUDED.apns_environment,
		  agreement_public_key=EXCLUDED.agreement_public_key, trust_epoch=EXCLUDED.trust_epoch, trust_revision=EXCLUDED.trust_revision,
		  trust_head=EXCLUDED.trust_head, active=TRUE, updated_at=clock_timestamp()`,
		account.String(), row.DeviceID.String(), row.APNsToken, row.Topic, row.Environment, row.AgreementPublicKey, int64(row.TrustHead.Epoch.Uint64()), int64(row.TrustHead.Revision), row.TrustHead.CommitDigest[:]); err != nil {
		return opaqueNotificationError(err)
	}
	// The device's Central-registered route (if any) stays: it carries the
	// device's push until this route has a handle under the link (the
	// producer and the recipient sync prefer the push token then), and it
	// is all a Node without a link uses.
	if err := bumpCentralLinkSyncTx(ctx, tx, account); err != nil {
		return opaqueNotificationError(err)
	}
	return opaqueNotificationError(tx.Commit(ctx))
}

// RemovePushToken switches device's route off (idempotent).
func (repository *Repository) RemovePushToken(ctx context.Context, account identity.AccountID, device identity.DeviceID) error {
	if repository == nil || repository.pool == nil || ctx == nil || account.IsZero() || device.IsZero() {
		return fmt.Errorf("push token is invalid")
	}
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return opaqueNotificationError(err)
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `UPDATE node_push_tokens SET active=FALSE,updated_at=clock_timestamp() WHERE account_id=$1 AND device_id=$2 AND active`, account.String(), device.String())
	if err != nil {
		return opaqueNotificationError(err)
	}
	if tag.RowsAffected() > 0 {
		if err := bumpCentralLinkSyncTx(ctx, tx, account); err != nil {
			return opaqueNotificationError(err)
		}
	}
	return opaqueNotificationError(tx.Commit(ctx))
}

func scanCheckpoint(epoch, revision int64, head []byte) (trust.TrustCheckpoint, error) {
	value, err := identity.NewTrustEpoch(uint64(epoch))
	if err != nil || revision <= 0 || len(head) != 32 {
		return trust.TrustCheckpoint{}, errors.New("stored checkpoint is malformed")
	}
	result := trust.TrustCheckpoint{Epoch: value, Revision: uint64(revision)}
	copy(result.CommitDigest[:], head)
	return result, nil
}

// PushTokens returns the active push-token routes in device order.
func (repository *Repository) PushTokens(ctx context.Context, account identity.AccountID) ([]PushTokenRow, error) {
	if repository == nil || repository.pool == nil || ctx == nil || account.IsZero() {
		return nil, fmt.Errorf("push tokens are unavailable")
	}
	rows, err := repository.pool.Query(ctx, `SELECT device_id::text,apns_token,apns_topic,apns_environment,agreement_public_key,trust_epoch,trust_revision,trust_head,routing_handle FROM node_push_tokens WHERE account_id=$1 AND active ORDER BY device_id::text`, account.String())
	if err != nil {
		return nil, opaqueNotificationError(err)
	}
	defer rows.Close()
	var result []PushTokenRow
	for rows.Next() {
		var device string
		var epoch, revision int64
		var head, handle []byte
		var row PushTokenRow
		if err := rows.Scan(&device, &row.APNsToken, &row.Topic, &row.Environment, &row.AgreementPublicKey, &epoch, &revision, &head, &handle); err != nil {
			return nil, opaqueNotificationError(err)
		}
		if row.DeviceID, err = identity.ParseDeviceID(device); err != nil {
			return nil, errors.New("stored push token is malformed")
		}
		if row.TrustHead, err = scanCheckpoint(epoch, revision, head); err != nil {
			return nil, err
		}
		if len(handle) == 32 {
			row.RoutingHandle = new([32]byte)
			copy(row.RoutingHandle[:], handle)
		}
		result = append(result, row)
	}
	return result, opaqueNotificationError(rows.Err())
}

// SetRoutingHandles records Central's handles, each only on the row that
// still holds the token it was given for.
func (repository *Repository) SetRoutingHandles(ctx context.Context, account identity.AccountID, updates []RoutingHandleUpdate) error {
	if repository == nil || repository.pool == nil || ctx == nil || account.IsZero() {
		return fmt.Errorf("push tokens are unavailable")
	}
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return opaqueNotificationError(err)
	}
	defer tx.Rollback(ctx)
	for _, update := range updates {
		if _, err := tx.Exec(ctx, `UPDATE node_push_tokens SET routing_handle=$4,updated_at=clock_timestamp() WHERE account_id=$1 AND device_id=$2 AND apns_token=$3 AND active AND routing_handle IS DISTINCT FROM $4`, account.String(), update.DeviceID.String(), update.APNsToken, update.RoutingHandle[:]); err != nil {
			return opaqueNotificationError(err)
		}
	}
	return opaqueNotificationError(tx.Commit(ctx))
}

// PushTokenRegistered reports whether device has an active route Central
// already gave a handle for.
func (repository *Repository) PushTokenRegistered(ctx context.Context, account identity.AccountID, device identity.DeviceID, token []byte) (bool, error) {
	if repository == nil || repository.pool == nil || ctx == nil {
		return false, fmt.Errorf("push tokens are unavailable")
	}
	var handle, stored []byte
	err := repository.pool.QueryRow(ctx, `SELECT apns_token,routing_handle FROM node_push_tokens WHERE account_id=$1 AND device_id=$2 AND active`, account.String(), device.String()).Scan(&stored, &handle)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, opaqueNotificationError(err)
	}
	return len(handle) == 32 && bytes.Equal(stored, token), nil
}

// EraseUnderway reports whether an erase of this Node got past its first
// step (the erase journal past "prepared": writers are stopped, and it is no
// longer undone). The Central link makes no call to Central from then on.
func (repository *Repository) EraseUnderway(ctx context.Context) (bool, error) {
	if repository == nil || repository.pool == nil || ctx == nil {
		return false, fmt.Errorf("erase journal is unavailable")
	}
	var underway bool
	if err := repository.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM node_erase_journal WHERE phase <> 'prepared')`).Scan(&underway); err != nil {
		return false, opaqueNotificationError(err)
	}
	return underway, nil
}

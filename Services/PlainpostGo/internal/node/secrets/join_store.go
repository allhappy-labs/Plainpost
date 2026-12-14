package secrets

import (
	"context"
	"errors"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/jackc/pgx/v5"
)

// ErrJoinOfferUsed means an admission tried to consume a join offer that is
// unknown or already consumed. Nothing is written.
var ErrJoinOfferUsed = errors.New("node join offer is unknown or already used")

// JoinOfferRow is one registered join code. The store keeps it as given; the
// accounttrust package owns its meaning.
type JoinOfferRow struct {
	OfferID          [16]byte
	Account          identity.AccountID
	Creator          identity.DeviceID
	Operator         bool
	OfferWire        []byte
	MACKey           [32]byte
	ExpiresAt        time.Time
	UsedCommitDigest *[32]byte
}

// PendingDeviceRow is the one verified join request of an offer.
type PendingDeviceRow struct {
	OfferID     [16]byte
	Account     identity.AccountID
	Device      identity.DeviceID
	RequestWire []byte
	RequestMAC  [32]byte
	PendingWire []byte
	ExpiresAt   time.Time
}

// JoinEffects are written in the same transaction as a trust head: the join
// offer an admission consumes and the label of the device it admits.
type JoinEffects struct {
	ConsumeOffer *[16]byte
	CommitDigest [32]byte
	LabelDevice  identity.DeviceID
	Label        string
	// Members are every device of the new head: when set, the membership
	// effects (applyMembershipEffects) run in the same transaction.
	Members []identity.DeviceID
	// InTransaction, when set, runs in the same transaction after the rest.
	InTransaction func(ctx context.Context, tx pgx.Tx) error
}

// joinOfferRetention keeps expired offers for a day, so a late status read
// still finds them, and then drops them with their pending devices.
const joinOfferRetention = 24 * time.Hour

// PutJoinOffer stores a new offer. Storing the same offer again is a no-op;
// another offer under the same ID is ErrConflict.
func (s *PostgresSecretStore) PutJoinOffer(ctx context.Context, row JoinOfferRow, now time.Time) error {
	if row.OfferID == ([16]byte{}) || row.Account.IsZero() || row.Creator.IsZero() || len(row.OfferWire) == 0 || len(row.OfferWire) > 4096 || row.MACKey == ([32]byte{}) || row.UsedCommitDigest != nil {
		return ErrInvalid
	}
	release, err := s.beginOperation(ctx)
	if err != nil {
		return err
	}
	defer release()
	err = s.withTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM node_join_offers WHERE expires_at < $1`, now.Add(-joinOfferRetention)); err != nil {
			return unavailable(err)
		}
		tag, err := tx.Exec(ctx, `INSERT INTO node_join_offers(offer_id,account_id,creator_device_id,operator,offer_wire,mac_key,expires_at) VALUES($1,$2,$3,$4,$5,$6,$7) ON CONFLICT (tenant_id,offer_id) DO NOTHING`, identity.AccountID(row.OfferID).String(), row.Account.String(), row.Creator.String(), row.Operator, row.OfferWire, row.MACKey[:], row.ExpiresAt.UTC())
		if err != nil {
			return unavailable(err)
		}
		if tag.RowsAffected() == 1 {
			return nil
		}
		stored, found, err := loadJoinOffer(ctx, tx, row.OfferID)
		if err != nil {
			return err
		}
		if !found || stored.Account != row.Account || stored.Creator != row.Creator || stored.Operator != row.Operator || !bytesEqual(stored.OfferWire, row.OfferWire) || stored.MACKey != row.MACKey {
			return ErrConflict
		}
		return nil
	})
	return publicOperationError(err)
}

// PruneJoinOffers wipes the MAC key of every expired offer and deletes
// offers (with their pending devices) a day after they expired. The Node
// runs it with its head watch, so a MAC key outlives its offer by seconds.
func (s *PostgresSecretStore) PruneJoinOffers(ctx context.Context, now time.Time) error {
	release, err := s.beginOperation(ctx)
	if err != nil {
		return err
	}
	defer release()
	err = s.withTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE node_join_offers SET mac_key=$2 WHERE expires_at <= $1 AND mac_key <> $2`, now, make([]byte, 32)); err != nil {
			return unavailable(err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM node_join_offers WHERE expires_at < $1`, now.Add(-joinOfferRetention)); err != nil {
			return unavailable(err)
		}
		return nil
	})
	return publicOperationError(err)
}

// DiscardUnactivatedTrust deletes every trust head, chain, join and label
// row. Only a Node with no active account may call it: it clears what an
// interrupted genesis left, so the owner's next genesis can start over.
func (s *PostgresSecretStore) DiscardUnactivatedTrust(ctx context.Context) error {
	release, err := s.beginOperation(ctx)
	if err != nil {
		return err
	}
	defer release()
	err = s.withTx(ctx, func(tx pgx.Tx) error {
		for _, table := range []string{"node_pending_devices", "node_join_offers", "node_device_labels", "node_trust_commits", "node_trust_head"} {
			if _, err := tx.Exec(ctx, "DELETE FROM "+table); err != nil {
				return unavailable(err)
			}
		}
		return nil
	})
	return publicOperationError(err)
}

// LoadJoinOffer returns the offer, if the store still holds it.
func (s *PostgresSecretStore) LoadJoinOffer(ctx context.Context, offerID [16]byte) (JoinOfferRow, bool, error) {
	release, err := s.beginOperation(ctx)
	if err != nil {
		return JoinOfferRow{}, false, err
	}
	defer release()
	return loadJoinOffer(ctx, s.pool, offerID)
}

type joinQueryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func loadJoinOffer(ctx context.Context, queryer joinQueryer, offerID [16]byte) (JoinOfferRow, bool, error) {
	var row JoinOfferRow
	var account, creator string
	var macKey, used []byte
	err := queryer.QueryRow(ctx, `SELECT account_id,creator_device_id,operator,offer_wire,mac_key,expires_at,used_commit_digest FROM node_join_offers WHERE offer_id=$1`, identity.AccountID(offerID).String()).Scan(&account, &creator, &row.Operator, &row.OfferWire, &macKey, &row.ExpiresAt, &used)
	if errors.Is(err, pgx.ErrNoRows) {
		return JoinOfferRow{}, false, nil
	}
	if err != nil {
		return JoinOfferRow{}, false, unavailable(err)
	}
	accountID, accountErr := identity.ParseAccountID(account)
	creatorID, creatorErr := identity.ParseDeviceID(creator)
	if accountErr != nil || creatorErr != nil || len(macKey) != 32 || (used != nil && len(used) != 32) {
		return JoinOfferRow{}, false, ErrCorrupt
	}
	row.OfferID, row.Account, row.Creator, row.ExpiresAt = offerID, accountID, creatorID, row.ExpiresAt.UTC()
	copy(row.MACKey[:], macKey)
	if used != nil {
		var digest [32]byte
		copy(digest[:], used)
		row.UsedCommitDigest = &digest
	}
	return row, true, nil
}

// PutPendingDevice stores an offer's one verified join request. Storing the
// same request again is a no-op; another request for the offer is
// ErrConflict.
func (s *PostgresSecretStore) PutPendingDevice(ctx context.Context, row PendingDeviceRow) error {
	if row.OfferID == ([16]byte{}) || row.Account.IsZero() || row.Device.IsZero() || len(row.RequestWire) == 0 || len(row.RequestWire) > 4096 || len(row.PendingWire) == 0 || len(row.PendingWire) > 8192 {
		return ErrInvalid
	}
	release, err := s.beginOperation(ctx)
	if err != nil {
		return err
	}
	defer release()
	err = s.withTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO node_pending_devices(offer_id,account_id,device_id,request_wire,request_mac,pending_wire,expires_at) VALUES($1,$2,$3,$4,$5,$6,$7) ON CONFLICT (tenant_id,offer_id) DO NOTHING`, identity.AccountID(row.OfferID).String(), row.Account.String(), row.Device.String(), row.RequestWire, row.RequestMAC[:], row.PendingWire, row.ExpiresAt.UTC())
		if err != nil {
			return unavailable(err)
		}
		if tag.RowsAffected() == 1 {
			return nil
		}
		stored, found, err := loadPendingDevice(ctx, tx, row.OfferID)
		if err != nil {
			return err
		}
		if !found || stored.Device != row.Device || !bytesEqual(stored.RequestWire, row.RequestWire) || stored.RequestMAC != row.RequestMAC {
			return ErrConflict
		}
		return nil
	})
	return publicOperationError(err)
}

// LoadPendingDevice returns the offer's verified join request, if any.
func (s *PostgresSecretStore) LoadPendingDevice(ctx context.Context, offerID [16]byte) (PendingDeviceRow, bool, error) {
	release, err := s.beginOperation(ctx)
	if err != nil {
		return PendingDeviceRow{}, false, err
	}
	defer release()
	return loadPendingDevice(ctx, s.pool, offerID)
}

func loadPendingDevice(ctx context.Context, queryer joinQueryer, offerID [16]byte) (PendingDeviceRow, bool, error) {
	var row PendingDeviceRow
	var account, device string
	var mac []byte
	err := queryer.QueryRow(ctx, `SELECT account_id,device_id,request_wire,request_mac,pending_wire,expires_at FROM node_pending_devices WHERE offer_id=$1`, identity.AccountID(offerID).String()).Scan(&account, &device, &row.RequestWire, &mac, &row.PendingWire, &row.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return PendingDeviceRow{}, false, nil
	}
	if err != nil {
		return PendingDeviceRow{}, false, unavailable(err)
	}
	accountID, accountErr := identity.ParseAccountID(account)
	deviceID, deviceErr := identity.ParseDeviceID(device)
	if accountErr != nil || deviceErr != nil || len(mac) != 32 {
		return PendingDeviceRow{}, false, ErrCorrupt
	}
	row.OfferID, row.Account, row.Device, row.ExpiresAt = offerID, accountID, deviceID, row.ExpiresAt.UTC()
	copy(row.RequestMAC[:], mac)
	return row, true, nil
}

// DeviceLabels returns every stored device label of account.
func (s *PostgresSecretStore) DeviceLabels(ctx context.Context, account identity.AccountID) (map[identity.DeviceID]string, error) {
	release, err := s.beginOperation(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	rows, err := s.pool.Query(ctx, `SELECT device_id,label FROM node_device_labels WHERE account_id=$1`, account.String())
	if err != nil {
		return nil, unavailable(err)
	}
	defer rows.Close()
	result := make(map[identity.DeviceID]string)
	for rows.Next() {
		var device, label string
		if err := rows.Scan(&device, &label); err != nil {
			return nil, unavailable(err)
		}
		id, err := identity.ParseDeviceID(device)
		if err != nil {
			return nil, ErrCorrupt
		}
		result[id] = label
	}
	if err := rows.Err(); err != nil {
		return nil, unavailable(err)
	}
	return result, nil
}

// CompareAndSwapTrustHeadWithJoin is CompareAndSwapTrustHead that also
// consumes a join offer and stores a device label in the same transaction.
// An offer that is unknown or already consumed is ErrJoinOfferUsed.
func (s *PostgresSecretStore) CompareAndSwapTrustHeadWithJoin(ctx context.Context, account identity.AccountID, node identity.DeviceID, expected uint64, next []byte, commits []TrustCommitRow, effects JoinEffects) (TrustHeadRecord, error) {
	if (effects.Label == "") != effects.LabelDevice.IsZero() || len(effects.Label) > 128 {
		return TrustHeadRecord{}, ErrInvalid
	}
	return s.compareAndSwapTrustHead(ctx, account, node, expected, next, commits, func(ctx context.Context, tx pgx.Tx) error {
		if effects.ConsumeOffer != nil {
			// The MAC key is wiped with the offer's use: nothing needs it again.
			tag, err := tx.Exec(ctx, `UPDATE node_join_offers SET used_commit_digest=$2, mac_key=$4 WHERE offer_id=$1 AND account_id=$3 AND used_commit_digest IS NULL`, identity.AccountID(*effects.ConsumeOffer).String(), effects.CommitDigest[:], account.String(), make([]byte, 32))
			if err != nil {
				return unavailable(err)
			}
			if tag.RowsAffected() != 1 {
				return ErrJoinOfferUsed
			}
		}
		if effects.Label != "" {
			if _, err := tx.Exec(ctx, `INSERT INTO node_device_labels(account_id,device_id,label) VALUES($1,$2,$3) ON CONFLICT (tenant_id,account_id,device_id) DO UPDATE SET label=EXCLUDED.label,updated_at=clock_timestamp()`, account.String(), effects.LabelDevice.String(), effects.Label); err != nil {
				return unavailable(err)
			}
		}
		if effects.Members != nil {
			if err := applyMembershipEffects(ctx, tx, account, effects.Members); err != nil {
				return err
			}
		}
		if effects.InTransaction != nil {
			if err := effects.InTransaction(ctx, tx); err != nil {
				return unavailable(err)
			}
		}
		return nil
	})
}

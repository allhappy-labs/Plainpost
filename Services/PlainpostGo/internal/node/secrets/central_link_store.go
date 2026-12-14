package secrets

import (
	"context"
	"errors"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/jackc/pgx/v5"
)

const centralLinkAlgorithm = "aes-256-gcm+hkdf-sha256-central-link-envelope-v1"

var centralLinkSpec = boundSingletonSpec{
	algorithm:    centralLinkAlgorithm,
	payloadLabel: "Plainpost.NodeCentralLink.Payload.v1",
	wrapLabel:    "Plainpost.NodeCentralLink.Wrap.v1",
	wrapKeyLabel: "Plainpost.NodeCentralLink.WrapKey.v1",
	maxPlaintext: 131072,
}

// CentralLinkRecord is opaque canonical plaintext owned by the centrallink
// package: the Node's Central link (Batch 7). The store only provides the
// encrypted CAS envelope bound to the activated account and Node.
type CentralLinkRecord struct {
	Revision  uint64
	Plaintext []byte
}

// LoadCentralLink returns the stored link record. found is false when there
// is none, or it belongs to another account or Node.
func (s *PostgresSecretStore) LoadCentralLink(ctx context.Context, account identity.AccountID, node identity.DeviceID) (CentralLinkRecord, bool, error) {
	revision, _, plain, found, err := s.loadBoundSingleton(ctx, "node_central_link", centralLinkSpec, account, node)
	return CentralLinkRecord{Revision: revision, Plaintext: plain}, found, err
}

// CompareAndSwapCentralLink writes next when the stored revision is expected
// (0 creates, or replaces another activation's row).
func (s *PostgresSecretStore) CompareAndSwapCentralLink(ctx context.Context, account identity.AccountID, node identity.DeviceID, expected uint64, next []byte) (CentralLinkRecord, error) {
	revision, err := s.compareAndSwapBoundSingleton(ctx, "node_central_link", centralLinkSpec, account, node, expected, next, nil)
	if err != nil {
		return CentralLinkRecord{}, err
	}
	return CentralLinkRecord{Revision: revision, Plaintext: append([]byte(nil), next...)}, nil
}

// applyMembershipEffects runs with every trust head write that knows the new
// head's members (Batch 7): the push routes of every device the head no
// longer holds are switched off in
// the same transaction, and the Central recipient list is marked changed so
// the Node syncs it. A removed device so never gets another push from this
// Node, and Central learns it at the next sync.
func applyMembershipEffects(ctx context.Context, tx pgx.Tx, account identity.AccountID, members []identity.DeviceID) error {
	ids := make([]string, 0, len(members))
	for _, member := range members {
		ids = append(ids, member.String())
	}
	tokens, err := tx.Exec(ctx, `UPDATE node_push_tokens SET active=FALSE,updated_at=clock_timestamp() WHERE account_id=$1 AND active AND NOT (device_id = ANY($2::uuid[]))`, account.String(), ids)
	if err != nil {
		return unavailable(err)
	}
	// A head that drops a member of the previous head voids every deletion
	// order issued before now (the removed device may hold one): the Node
	// sends the time with its next recipient sync.
	var removed bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM node_central_link_sync, unnest(members) AS previous(id) WHERE account_id=$1 AND members IS NOT NULL AND NOT (previous.id = ANY($2::uuid[])))`, account.String(), ids).Scan(&removed); err != nil {
		return unavailable(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO node_central_link_sync(account_id,generation,synced_generation,members,orders_not_before) VALUES($1,0,0,$2::uuid[],NULL)
		ON CONFLICT (tenant_id,account_id) DO UPDATE SET members=$2::uuid[],
		  orders_not_before=CASE WHEN $3 THEN date_trunc('second', clock_timestamp()) + interval '1 second' ELSE node_central_link_sync.orders_not_before END,
		  updated_at=clock_timestamp()`, account.String(), ids, removed); err != nil {
		return unavailable(err)
	}
	if tokens.RowsAffected() == 0 && !removed {
		return nil
	}
	return bumpCentralLinkSync(ctx, tx, account)
}

func bumpCentralLinkSync(ctx context.Context, tx pgx.Tx, account identity.AccountID) error {
	if _, err := tx.Exec(ctx, `INSERT INTO node_central_link_sync(account_id,generation,synced_generation) VALUES($1,1,0)
		ON CONFLICT (tenant_id,account_id) DO UPDATE SET generation=node_central_link_sync.generation+1,updated_at=clock_timestamp()`, account.String()); err != nil {
		return unavailable(err)
	}
	return nil
}

// CompareAndSwapTrustHeadWithMembers is CompareAndSwapTrustHead that also
// applies the membership effects of the new head (members are every device
// of the new head, of any platform). inTransaction, when set, runs in the
// same transaction after them.
func (s *PostgresSecretStore) CompareAndSwapTrustHeadWithMembers(ctx context.Context, account identity.AccountID, node identity.DeviceID, expected uint64, next []byte, commits []TrustCommitRow, members []identity.DeviceID, inTransaction func(ctx context.Context, tx pgx.Tx) error) (TrustHeadRecord, error) {
	if members == nil {
		return TrustHeadRecord{}, ErrInvalid
	}
	return s.compareAndSwapTrustHead(ctx, account, node, expected, next, commits, func(ctx context.Context, tx pgx.Tx) error {
		if err := applyMembershipEffects(ctx, tx, account, members); err != nil {
			return err
		}
		if inTransaction != nil {
			return unavailable(inTransaction(ctx, tx))
		}
		return nil
	})
}

// CentralLinkSyncGeneration returns the recipient generation and the last
// one Central acknowledged.
func (s *PostgresSecretStore) CentralLinkSyncGeneration(ctx context.Context, account identity.AccountID) (generation, synced uint64, err error) {
	if account.IsZero() {
		return 0, 0, ErrInvalid
	}
	release, err := s.beginOperation(ctx)
	if err != nil {
		return 0, 0, err
	}
	defer release()
	var g, sg int64
	err = s.pool.QueryRow(ctx, `SELECT generation,synced_generation FROM node_central_link_sync WHERE account_id=$1`, account.String()).Scan(&g, &sg)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, publicOperationError(unavailable(err))
	}
	return uint64(g), uint64(sg), nil
}

// MarkCentralLinkChanged bumps the recipient generation (a push token
// changed, a link was installed, or the Node starts).
func (s *PostgresSecretStore) MarkCentralLinkChanged(ctx context.Context, account identity.AccountID) error {
	if account.IsZero() {
		return ErrInvalid
	}
	release, err := s.beginOperation(ctx)
	if err != nil {
		return err
	}
	defer release()
	return publicOperationError(s.withTx(ctx, func(tx pgx.Tx) error { return bumpCentralLinkSync(ctx, tx, account) }))
}

// CentralLinkOrdersNotBefore is when a trust head last removed a member, or
// nil.
func (s *PostgresSecretStore) CentralLinkOrdersNotBefore(ctx context.Context, account identity.AccountID) (*time.Time, error) {
	if account.IsZero() {
		return nil, ErrInvalid
	}
	release, err := s.beginOperation(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	var value *time.Time
	err = s.pool.QueryRow(ctx, `SELECT orders_not_before FROM node_central_link_sync WHERE account_id=$1`, account.String()).Scan(&value)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, publicOperationError(unavailable(err))
	}
	if value != nil {
		utc := value.UTC().Truncate(time.Second)
		value = &utc
	}
	return value, nil
}

// MarkCentralLinkSynced records that Central holds the list of generation.
func (s *PostgresSecretStore) MarkCentralLinkSynced(ctx context.Context, account identity.AccountID, generation uint64) error {
	if account.IsZero() {
		return ErrInvalid
	}
	release, err := s.beginOperation(ctx)
	if err != nil {
		return err
	}
	defer release()
	_, err = s.pool.Exec(ctx, `INSERT INTO node_central_link_sync(account_id,generation,synced_generation) VALUES($1,$2,$2)
		ON CONFLICT (tenant_id,account_id) DO UPDATE SET synced_generation=GREATEST(node_central_link_sync.synced_generation,LEAST($2,node_central_link_sync.generation)),updated_at=clock_timestamp()`, account.String(), int64(generation))
	return publicOperationError(unavailable(err))
}

package secrets

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// RecoveryRoutesHeld says the database was restored since a member device last confirmed this
// account's head. A restored head may hold a recovery key since used or replaced.
func (s *PostgresSecretStore) RecoveryRoutesHeld(ctx context.Context, account identity.AccountID) (bool, error) {
	release, err := s.beginOperation(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	var held bool
	err = s.withTx(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT (SELECT generation FROM node_restore_generation) > COALESCE((SELECT generation FROM node_recovery_confirmations WHERE account_id=$1), 0)`, account.String()).Scan(&held)
	})
	if err != nil {
		return false, unavailable(err)
	}
	return held, nil
}

// ConfirmRecoveryRoutes records that a member device confirmed this account's head.
func (s *PostgresSecretStore) ConfirmRecoveryRoutes(ctx context.Context, account identity.AccountID) error {
	release, err := s.beginOperation(ctx)
	if err != nil {
		return err
	}
	defer release()
	return s.withTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO node_recovery_confirmations(account_id, generation) SELECT $1, generation FROM node_restore_generation ON CONFLICT (tenant_id, account_id) DO UPDATE SET generation=EXCLUDED.generation`, account.String()); err != nil {
			return unavailable(err)
		}
		return nil
	})
}

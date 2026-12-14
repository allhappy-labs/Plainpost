package secrets

import "context"

// nodeGenesisLockID names an installation's genesis lock ("PLNGENES"),
// apart from nodeSecretLockID so it never waits on secret writes.
const nodeGenesisLockID int64 = 0x504c4e47454e4553

// HoldGenesisLock holds this installation's genesis lock until release is
// called: an advisory lock on a transaction of its own, so two geneses for
// one installation never interleave, in one process or in several. A
// genesis holds it from its first load of the installation to its commit;
// the transaction keeps one pool connection for that long.
func (s *PostgresSecretStore) HoldGenesisLock(ctx context.Context) (func(), error) {
	release, err := s.beginOperation(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		release()
		return nil, unavailable(err)
	}
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended(coalesce(current_setting('plainpost.tenant_id', true), ''), $1))", nodeGenesisLockID); err != nil {
		_ = tx.Rollback(context.WithoutCancel(ctx))
		release()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, unavailable(err)
	}
	return func() {
		_ = tx.Rollback(context.WithoutCancel(ctx))
		release()
	}, nil
}

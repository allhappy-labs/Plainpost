package sqlite

import (
	"context"
	"database/sql"
	"errors"
)

// PerformAction's idempotency keys and spent confirmation tokens (agent-actions slice 5; schema 22: action_requests,
// action_tokens). The executor (core/actions) claims a key before it changes anything: a key is bound to the first
// action it ran, and a card's token to the first key that spent it.

// ActionRequestKeyLifetime is how long a key stays bound to its action (seconds): well past any undo window, so a key
// re-used within it is refused rather than joining what the first action journaled.
const ActionRequestKeyLifetime = 30 * 24 * 60 * 60

var (
	// ErrActionKeyReused: the key already ran an action with another fingerprint.
	ErrActionKeyReused = errors.New("core store: the idempotency key already ran another action")
	// ErrActionTokenSpent: the confirmation token was spent by another key.
	ErrActionTokenSpent = errors.New("core store: the confirmation token was spent by another request")
)

// ActionRequestClaim is one PerformAction about to run: its key, the fingerprint of what it runs, and (for an
// approval) its token's hash and expiry. Now is seconds since 1970.
type ActionRequestClaim struct {
	IdempotencyKey string
	Fingerprint    string
	TokenHash      string
	TokenExpiresAt float64
	Now            float64
}

// ClaimActionRequest binds claim's key to its fingerprint and spends its token, in one transaction. The same key with
// the same fingerprint (a retry) passes and changes nothing; the key with another fingerprint is ErrActionKeyReused;
// a token another key spent is ErrActionTokenSpent. Keys past ActionRequestKeyLifetime and tokens past their expiry
// are trimmed.
func (d *DB) ClaimActionRequest(ctx context.Context, claim ActionRequestClaim) error {
	return d.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM action_tokens WHERE expires_at <= ?`, claim.Now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM action_requests WHERE created_at < ?`, claim.Now-ActionRequestKeyLifetime); err != nil {
			return err
		}
		if claim.TokenHash != "" {
			var spentBy string
			switch err := tx.QueryRowContext(ctx, `SELECT idempotency_key FROM action_tokens WHERE token_hash = ?`, claim.TokenHash).Scan(&spentBy); {
			case err == nil && spentBy != claim.IdempotencyKey:
				return ErrActionTokenSpent
			case err != nil && !errors.Is(err, sql.ErrNoRows):
				return err
			}
		}
		var fingerprint string
		switch err := tx.QueryRowContext(ctx, `SELECT fingerprint FROM action_requests WHERE idempotency_key = ?`, claim.IdempotencyKey).Scan(&fingerprint); {
		case err == nil && fingerprint != claim.Fingerprint:
			return ErrActionKeyReused
		case err != nil && !errors.Is(err, sql.ErrNoRows):
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO action_requests (idempotency_key, fingerprint, created_at) VALUES (?, ?, ?)`,
			claim.IdempotencyKey, claim.Fingerprint, claim.Now); err != nil {
			return err
		}
		if claim.TokenHash != "" {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO action_tokens (token_hash, idempotency_key, expires_at) VALUES (?, ?, ?)`,
				claim.TokenHash, claim.IdempotencyKey, claim.TokenExpiresAt); err != nil {
				return err
			}
		}
		return nil
	})
}

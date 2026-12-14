//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"errors"
	"testing"
)

// ClaimActionRequest (schema 22): a key is bound to the first action it ran, a token to the first key that spent it.
func TestClaimActionRequestBindsKeysAndSpendsTokens(t *testing.T) {
	db := journalStore(t)
	ctx := context.Background()
	const now = 1_763_600_000.0
	claim := func(key, fingerprint, token string, at float64) error {
		return db.ClaimActionRequest(ctx, ActionRequestClaim{IdempotencyKey: key, Fingerprint: fingerprint, TokenHash: token,
			TokenExpiresAt: now + 600, Now: at})
	}
	if err := claim("k1", "archive m1", "", now); err != nil {
		t.Fatal(err)
	}
	if err := claim("k1", "archive m1", "", now+1); err != nil {
		t.Fatalf("a retry: %v", err)
	}
	if err := claim("k1", "flag m2", "", now+1); !errors.Is(err, ErrActionKeyReused) {
		t.Fatalf("the key for another action: %v", err)
	}
	if err := claim("k2", "trash m2", "t1", now); err != nil {
		t.Fatal(err)
	}
	if err := claim("k2", "trash m2", "t1", now+1); err != nil {
		t.Fatalf("the approval's retry: %v", err)
	}
	if err := claim("k3", "trash m1", "t1", now+1); !errors.Is(err, ErrActionTokenSpent) {
		t.Fatalf("the token under another key: %v", err)
	}
	if err := claim("k3", "trash m1", "", now+1); err != nil {
		t.Fatalf("a refused claim must leave the key free: %v", err)
	}
	// Past its expiry the token row goes (checkToken refuses an expired token first); past 30 days the key is free.
	if err := claim("k4", "x", "", now+601); err != nil {
		t.Fatal(err)
	}
	rows, err := db.DumpRows(ctx, `SELECT count(*) AS n FROM action_tokens`)
	if err != nil || rows[0]["n"].(int64) != 0 {
		t.Fatalf("tokens %+v %v", rows, err)
	}
	if err := claim("k1", "flag m2", "", now+ActionRequestKeyLifetime+2); err != nil {
		t.Fatalf("a key past its lifetime: %v", err)
	}
}

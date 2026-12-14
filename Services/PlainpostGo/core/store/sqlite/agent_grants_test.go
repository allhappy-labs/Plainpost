//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

func testGrant(id string, key byte) AgentGrantRecord {
	agentKey := bytes.Repeat([]byte{key}, 65)
	agentKey[0] = 4
	return AgentGrantRecord{GrantID: id, IssueFingerprint: "fp-" + id, Label: "Claude Desktop", ClientName: "claude-desktop",
		AgentKey: agentKey, Capabilities: []string{"read", "change"}, NotBefore: 100, ExpiresAt: 1000, IssuedAt: 100,
		IssuedBy: `{"origin":"human","surface":"ui"}`}
}

// The agent grants (schema 24): issued once per key, one in force per agent key, at most MaxInForce in force, ended
// ones pruned; revoked once; a sequence claimed only above the last.
func TestAgentGrantsIssueRevokeAndClaim(t *testing.T) {
	db := journalStore(t)
	ctx := context.Background()
	issue := func(g AgentGrantRecord, now float64) (AgentGrantRecord, error) {
		return db.IssueAgentGrant(ctx, AgentGrantIssue{Grant: g, MaxInForce: 2, PruneBefore: now - 500, Now: now})
	}
	first := testGrant("g1", 1)
	first.LogicalMailboxIDs = []string{"acct"}
	stored, err := issue(first, 100)
	if err != nil {
		t.Fatal(err)
	}
	if stored.GrantID != "g1" || len(stored.LogicalMailboxIDs) != 1 || stored.RevokedAt != nil || stored.LastSequence != 0 || stored.IssuedAt != 100 {
		t.Fatalf("stored %+v", stored)
	}
	// A retry answers the stored row; the ID with another request is refused.
	retry := first
	retry.IssuedAt = 200
	if again, err := issue(retry, 200); err != nil || again.IssuedAt != 100 {
		t.Fatalf("retry %+v, %v", again, err)
	}
	other := first
	other.IssueFingerprint = "another"
	if _, err := issue(other, 200); !errors.Is(err, ErrAgentGrantKeyReused) {
		t.Fatalf("the key for another grant: %v", err)
	}
	if _, err := issue(testGrant("g2", 1), 200); !errors.Is(err, ErrAgentKeyHeld) {
		t.Fatalf("a second grant for the key: %v", err)
	}
	if _, err := issue(testGrant("g2", 2), 200); err != nil {
		t.Fatal(err)
	}
	if _, err := issue(testGrant("g3", 3), 200); !errors.Is(err, ErrAgentGrantLimit) {
		t.Fatalf("over the limit: %v", err)
	}

	// The sequence: above the last only, and an unknown grant is named.
	if _, err := db.ClaimAgentGrantSequence(ctx, "g1", 3, 300); err != nil {
		t.Fatal(err)
	}
	for _, seq := range []int64{3, 2} {
		if _, err := db.ClaimAgentGrantSequence(ctx, "g1", seq, 301); !errors.Is(err, ErrAgentSequenceReplayed) {
			t.Fatalf("sequence %d again: %v", seq, err)
		}
	}
	if _, err := db.ClaimAgentGrantSequence(ctx, "none", 1, 300); !errors.Is(err, ErrAgentGrantNotFound) {
		t.Fatalf("an unknown grant: %v", err)
	}
	got, err := db.AgentGrant(ctx, "g1")
	if err != nil || got == nil || got.LastSequence != 3 || got.LastUsedAt == nil || *got.LastUsedAt != 300 {
		t.Fatalf("after the claim %+v, %v", got, err)
	}

	// Revoked once; the key is free again, and the limit counts it no longer.
	revoked, err := db.RevokeAgentGrant(ctx, "g1", `{"origin":"human","surface":"ui"}`, 400)
	if err != nil || revoked.RevokedAt == nil || *revoked.RevokedAt != 400 || revoked.RevokedBy == nil {
		t.Fatalf("revoked %+v, %v", revoked, err)
	}
	if again, err := db.RevokeAgentGrant(ctx, "g1", `{"origin":"human","surface":"shortcut"}`, 500); err != nil || *again.RevokedAt != 400 ||
		*again.RevokedBy != `{"origin":"human","surface":"ui"}` {
		t.Fatalf("a second revoke %+v, %v", again, err)
	}
	// A claim after the revoke answers the grant as revoked (the policy denies it).
	if claimed, err := db.ClaimAgentGrantSequence(ctx, "g1", 4, 410); err != nil || claimed.RevokedAt == nil || claimed.LastSequence != 4 {
		t.Fatalf("a claim after the revoke: %+v, %v", claimed, err)
	}
	if _, err := db.RevokeAgentGrant(ctx, "none", "{}", 400); !errors.Is(err, ErrAgentGrantNotFound) {
		t.Fatalf("revoke unknown: %v", err)
	}
	fourth := testGrant("g4", 1)
	fourth.IssuedAt = 450
	if _, err := issue(fourth, 450); err != nil {
		t.Fatalf("the key after its revoke: %v", err)
	}

	// Newest first; a grant that ended before PruneBefore goes at the next issue.
	list, err := db.AgentGrants(ctx)
	if err != nil || len(list) != 3 || list[0].GrantID != "g4" {
		t.Fatalf("list %+v, %v", list, err)
	}
	if _, err := issue(testGrant("g5", 5), 1600); err != nil { // g1 (revoked at 400), g2 and g4 (expired at 1000) end before 1100
		t.Fatal(err)
	}
	if list, _ := db.AgentGrants(ctx); len(list) != 1 || list[0].GrantID != "g5" {
		t.Fatalf("after the prune %+v", list)
	}
}

// Schema 22 and 23 files carry into 24 with no agent grant; the v24 seed's grant reads back whole (its carry is
// TestCarryOverFromEveryFrozenSchema's at the next bump).
func TestSchemas22And23CarryIntoAgentGrants(t *testing.T) {
	requireSQLite(t)
	for _, version := range []int{22, 23} {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			ddl, err := os.ReadFile(frozenSchemaPath(version))
			if err != nil {
				t.Fatal(err)
			}
			seed, err := os.ReadFile(frozenSeedPath(version))
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			raw := rawOpen(t, filepath.Join(dir, store.FileName))
			mustExec(t, raw, `PRAGMA journal_mode = WAL`)
			mustExec(t, raw, string(ddl))
			mustExec(t, raw, fmt.Sprintf(`PRAGMA user_version = %d`, version))
			mustExec(t, raw, string(seed))
			requests := count(t, raw, `SELECT count(*) FROM action_requests`)
			_ = raw.Close()

			db := openStore(t, dir, store.Writer)
			if kept, err := db.CarryOverFailed(); kept != "" {
				t.Fatalf("carry-over given up: %s: %v", kept, err)
			}
			if n := count(t, db.db, `SELECT count(*) FROM agent_grants`); n != 0 {
				t.Fatalf("agent_grants holds %d rows after a carry from %d", n, version)
			}
			if n := count(t, db.db, `SELECT count(*) FROM action_requests`); n != requests || n == 0 {
				t.Fatalf("action_requests: %d of %d rows", n, requests)
			}
			if _, err := db.IssueAgentGrant(context.Background(), AgentGrantIssue{Grant: testGrant("g1", 1), Now: 100}); err != nil {
				t.Fatalf("a grant after the carry: %v", err)
			}
		})
	}
	// The v24 seed's grant, read through the store's own scan.
	ddl, err := os.ReadFile(frozenSchemaPath(24))
	if err != nil {
		t.Fatal(err)
	}
	seed, err := os.ReadFile(frozenSeedPath(24))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	raw := rawOpen(t, filepath.Join(dir, store.FileName))
	mustExec(t, raw, string(ddl))
	mustExec(t, raw, string(seed))
	g, err := scanAgentGrant(raw.QueryRow(`SELECT ` + agentGrantColumns + ` FROM agent_grants`))
	if err != nil {
		t.Fatal(err)
	}
	if len(g.AgentKey) != 65 || g.AgentKey[0] != 4 || len(g.Capabilities) != 2 || len(g.LogicalMailboxIDs) != 1 || g.RevokedAt == nil ||
		g.RevokedBy == nil || g.LastSequence != 7 || g.LastUsedAt == nil {
		t.Fatalf("seeded grant %+v", g)
	}
}

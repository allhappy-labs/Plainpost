package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

// The local agent grants (agent-actions slice 7; schema 24: agent_grants). The core issues a grant when a person
// approves an MCP client in Settings (IssueAgentGrant), lists them for Settings (AgentGrants), revokes one
// (RevokeAgentGrant), and loads one for each signed PerformAction, whose sequence it claims before anything runs
// (core/actions). What a grant may say is core/agentgrants'; the store keeps it and enforces the issue rules that
// need the other rows (one in-force grant per key, the in-force limit).

var (
	// ErrAgentGrantKeyReused: the grant ID (its issue key) was issued with another request.
	ErrAgentGrantKeyReused = errors.New("core store: the idempotency key already issued another grant")
	// ErrAgentKeyHeld: an unrevoked, unexpired grant already holds the agent key.
	ErrAgentKeyHeld = errors.New("core store: another grant in force holds this agent key")
	// ErrAgentGrantLimit: as many grants as allowed are in force.
	ErrAgentGrantLimit = errors.New("core store: too many agent grants are in force")
	// ErrAgentSequenceReplayed: the signed request's sequence isn't above the grant's last accepted one.
	ErrAgentSequenceReplayed = errors.New("core store: the request's sequence is not above the grant's last")
	// ErrAgentGrantNotFound: no grant has the ID.
	ErrAgentGrantNotFound = errors.New("core store: no agent grant has this ID")
)

// AgentGrantRecord is one agent_grants row. Capabilities are class names; LogicalMailboxIDs nil is every mailbox.
// IssuedBy and RevokedBy are actor JSON. Times are seconds since 1970.
type AgentGrantRecord struct {
	GrantID           string
	IssueFingerprint  string
	Label             string
	ClientName        string
	AgentKey          []byte
	Capabilities      []string
	LogicalMailboxIDs []string
	NotBefore         float64
	ExpiresAt         float64
	IssuedAt          float64
	IssuedBy          string
	RevokedAt         *float64
	RevokedBy         *string
	LastSequence      int64
	LastUsedAt        *float64
}

// AgentGrantIssue is IssueAgentGrant's write: the grant, how many may be in force at once, and the time before which
// an ended grant (expired or revoked) is dropped. Now is seconds since 1970.
type AgentGrantIssue struct {
	Grant       AgentGrantRecord
	MaxInForce  int
	PruneBefore float64
	Now         float64
}

const agentGrantColumns = `grant_id, issue_fingerprint, label, client_name, agent_key, capabilities, logical_mailbox_ids,
	not_before, expires_at, issued_at, issued_by, revoked_at, revoked_by, last_sequence, last_used_at`

type rowScanner interface{ Scan(dest ...any) error }

func scanAgentGrant(row rowScanner) (AgentGrantRecord, error) {
	var g AgentGrantRecord
	var capabilities string
	var mailboxes, revokedBy sql.NullString
	var revokedAt, lastUsedAt sql.NullFloat64
	if err := row.Scan(&g.GrantID, &g.IssueFingerprint, &g.Label, &g.ClientName, &g.AgentKey, &capabilities, &mailboxes,
		&g.NotBefore, &g.ExpiresAt, &g.IssuedAt, &g.IssuedBy, &revokedAt, &revokedBy, &g.LastSequence, &lastUsedAt); err != nil {
		return g, err
	}
	if err := json.Unmarshal([]byte(capabilities), &g.Capabilities); err != nil {
		return g, err
	}
	if mailboxes.Valid {
		if err := json.Unmarshal([]byte(mailboxes.String), &g.LogicalMailboxIDs); err != nil {
			return g, err
		}
		if g.LogicalMailboxIDs == nil {
			g.LogicalMailboxIDs = []string{}
		}
	}
	if revokedAt.Valid {
		g.RevokedAt = &revokedAt.Float64
	}
	if revokedBy.Valid {
		g.RevokedBy = &revokedBy.String
	}
	if lastUsedAt.Valid {
		g.LastUsedAt = &lastUsedAt.Float64
	}
	return g, nil
}

// IssueAgentGrant stores issue's grant in one transaction and answers the stored row. A grant with the same ID and
// fingerprint (a retry) is answered as stored; with another fingerprint it is ErrAgentGrantKeyReused. A key an
// unrevoked grant unexpired at Now holds is ErrAgentKeyHeld, and MaxInForce such grants are ErrAgentGrantLimit. Grants
// that ended before PruneBefore are dropped first.
func (d *DB) IssueAgentGrant(ctx context.Context, issue AgentGrantIssue) (AgentGrantRecord, error) {
	var stored AgentGrantRecord
	g := issue.Grant
	err := d.Update(ctx, func(tx *sql.Tx) error {
		existing, err := scanAgentGrant(tx.QueryRowContext(ctx, `SELECT `+agentGrantColumns+` FROM agent_grants WHERE grant_id = ?`, g.GrantID))
		switch {
		case err == nil && existing.IssueFingerprint == g.IssueFingerprint:
			stored = existing
			return nil
		case err == nil:
			return ErrAgentGrantKeyReused
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM agent_grants WHERE (revoked_at IS NOT NULL AND revoked_at < ?) OR expires_at < ?`,
			issue.PruneBefore, issue.PruneBefore); err != nil {
			return err
		}
		var held int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM agent_grants WHERE agent_key = ? AND revoked_at IS NULL AND expires_at > ?`,
			g.AgentKey, issue.Now).Scan(&held); err != nil {
			return err
		}
		if held > 0 {
			return ErrAgentKeyHeld
		}
		var inForce int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM agent_grants WHERE revoked_at IS NULL AND expires_at > ?`, issue.Now).Scan(&inForce); err != nil {
			return err
		}
		if issue.MaxInForce > 0 && inForce >= issue.MaxInForce {
			return ErrAgentGrantLimit
		}
		capabilities, err := json.Marshal(g.Capabilities)
		if err != nil {
			return err
		}
		var mailboxes any
		if g.LogicalMailboxIDs != nil {
			raw, err := json.Marshal(g.LogicalMailboxIDs)
			if err != nil {
				return err
			}
			mailboxes = string(raw)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO agent_grants (grant_id, issue_fingerprint, label, client_name, agent_key,
			capabilities, logical_mailbox_ids, not_before, expires_at, issued_at, issued_by) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			g.GrantID, g.IssueFingerprint, g.Label, g.ClientName, g.AgentKey, string(capabilities), mailboxes, g.NotBefore,
			g.ExpiresAt, g.IssuedAt, g.IssuedBy); err != nil {
			return err
		}
		stored, err = scanAgentGrant(tx.QueryRowContext(ctx, `SELECT `+agentGrantColumns+` FROM agent_grants WHERE grant_id = ?`, g.GrantID))
		return err
	})
	return stored, err
}

// AgentGrant is the grant with id, or nil.
func (d *DB) AgentGrant(ctx context.Context, id string) (*AgentGrantRecord, error) {
	g, err := scanAgentGrant(d.db.QueryRowContext(ctx, `SELECT `+agentGrantColumns+` FROM agent_grants WHERE grant_id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &g, nil
}

// AgentGrants are every grant, newest issue first.
func (d *DB) AgentGrants(ctx context.Context) ([]AgentGrantRecord, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT `+agentGrantColumns+` FROM agent_grants ORDER BY issued_at DESC, grant_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	grants := []AgentGrantRecord{}
	for rows.Next() {
		g, err := scanAgentGrant(rows)
		if err != nil {
			return nil, err
		}
		grants = append(grants, g)
	}
	return grants, rows.Err()
}

// RevokeAgentGrant revokes the grant with id at now by the actor JSON by, and answers it. A revoked grant keeps its
// first revocation. ErrAgentGrantNotFound when no grant has the ID.
func (d *DB) RevokeAgentGrant(ctx context.Context, id, by string, now float64) (AgentGrantRecord, error) {
	var stored AgentGrantRecord
	err := d.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE agent_grants SET revoked_at = ?, revoked_by = ? WHERE grant_id = ? AND revoked_at IS NULL`,
			now, by, id); err != nil {
			return err
		}
		g, err := scanAgentGrant(tx.QueryRowContext(ctx, `SELECT `+agentGrantColumns+` FROM agent_grants WHERE grant_id = ?`, id))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrAgentGrantNotFound
		}
		stored = g
		return err
	})
	return stored, err
}

// ClaimAgentGrantSequence records sequence as the grant's last accepted one, used at now, when it is above the last,
// and answers the grant as it is in that transaction (so a revoke either came before and shows, or comes after the
// request was accepted); else ErrAgentSequenceReplayed (and ErrAgentGrantNotFound for an unknown grant). One
// statement, so two requests with the same sequence can't both pass.
func (d *DB) ClaimAgentGrantSequence(ctx context.Context, id string, sequence int64, now float64) (AgentGrantRecord, error) {
	var claimed AgentGrantRecord
	err := d.Update(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE agent_grants SET last_sequence = ?, last_used_at = ? WHERE grant_id = ? AND last_sequence < ?`,
			sequence, now, id, sequence)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n == 1 {
			claimed, err = scanAgentGrant(tx.QueryRowContext(ctx, `SELECT `+agentGrantColumns+` FROM agent_grants WHERE grant_id = ?`, id))
			return err
		}
		var exists int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM agent_grants WHERE grant_id = ?`, id).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			return ErrAgentGrantNotFound
		}
		return ErrAgentSequenceReplayed
	})
	return claimed, err
}

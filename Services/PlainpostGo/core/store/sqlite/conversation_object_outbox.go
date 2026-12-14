package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// The device's unsent conversation-object writes (core_conversation_object_outbox, schema 23) and the personal
// release rule (owner decision 2026-11-21, conversation-state design §5.1): a write is queued for the one Node its
// node_id names and goes out only to that Node. The sender asks for its own membership's Node's writes
// (ConversationObjectWritesFor), so a write never goes to another Node, a Direct-local write ('') never to any. A
// personal release keeps the released Node's writes queued (ReleaseUserRecordsOfNode), and this device joining the
// same Node again sends them; a team's release drops them, and so does the erase of that Node's records
// (DropConversationObjectWritesOfNode), since their base revisions name records that are gone.

// ConversationObjectWrite is one unsent object write.
type ConversationObjectWrite struct {
	ScopeID, ObjectID, NodeID string
	// BaseRevision is the revision the write is based on ('0' creates); Payload its conversation-object-write.v1
	// envelope; OperationID the ID its retries reuse.
	BaseRevision string
	Payload      []byte
	OperationID  string
	QueuedAt     time.Time
}

// ErrNoObjectWriteNode is ConversationObjectWritesFor without a Node: Direct-local writes are never sent.
var ErrNoObjectWriteNode = errors.New("sqlite: conversation-object writes are sent to a Node")

// ConversationObjectWritesFor are the unsent writes queued for nodeID (compared without case), oldest first, at most
// limit (none: every one): the only writes the sender of nodeID's membership sends. Another Node's writes, a released
// Node's included, and the Direct-local ones are never in it.
func (d *DB) ConversationObjectWritesFor(ctx context.Context, nodeID string, limit int) ([]ConversationObjectWrite, error) {
	node := strings.ToLower(strings.TrimSpace(nodeID))
	if node == "" {
		return nil, ErrNoObjectWriteNode
	}
	if limit <= 0 {
		limit = -1
	}
	rows, err := d.query(ctx, `SELECT scope_id, object_id, node_id, base_revision, payload, operation_id, queued_at
        FROM core_conversation_object_outbox WHERE node_id <> '' AND lower(node_id) = ?
        ORDER BY queued_at, operation_id LIMIT ?`, node, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ConversationObjectWrite
	for rows.Next() {
		var w ConversationObjectWrite
		var queued float64
		if err := rows.Scan(&w.ScopeID, &w.ObjectID, &w.NodeID, &w.BaseRevision, &w.Payload, &w.OperationID, &queued); err != nil {
			return nil, err
		}
		w.QueuedAt = secondsTime(queued)
		out = append(out, w)
	}
	return out, rows.Err()
}

// DropConversationObjectWritesOfNode drops the unsent writes queued for nodeID (compared without case): that Node's
// records were erased (ReleaseNodeAccounts.erasedNodeIDs). True when any went.
func (d *DB) DropConversationObjectWritesOfNode(ctx context.Context, nodeID string) (bool, error) {
	node := strings.ToLower(strings.TrimSpace(nodeID))
	if node == "" {
		return false, nil
	}
	dropped := false
	err := d.Update(ctx, func(tx *sql.Tx) error {
		var err error
		dropped, err = execChanged(ctx, tx, `DELETE FROM core_conversation_object_outbox WHERE node_id <> '' AND lower(node_id) = ?`, node)
		return err
	})
	return dropped, err
}

package calendarsqlite

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar/nodecache"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// The Node accounts' tables (phase 7 plan, P7-n1; decisions 5 and 6). A Node-backed account's calendar lives on the
// Node; the core keeps what its calls answer from (decision 5: calls read this file, never the network) and what the
// user started there (decision 12):
//
//   - Cache group: the Node's answers, fetched again on demand. calendar_node_state holds an account's capabilities
//     and connections, calendar_node_windows/calendar_node_events the windows it fetched (a window is its exact
//     start, end and zone; at most MaxNodeWindows an account, the least recently fetched dropped), calendar_node_events
//     also the events read alone (window_key ""), and calendar_node_invitations the invitations of each message read.
//     Bodies are node-calendar-v1's canonical bytes; core/calendar/nodeclient encodes and decodes them.
//   - Durable group (version 3): calendar_node_intents, the intent ledger. Every create, edit and response the core
//     sends to the Node, and every pending one an app hands over (CalendarFollowOperation), with its command, the last
//     receipt the Node answered and the follow schedule, so a receipt is followed across restarts and resets and
//     CalendarReceipts answers from here.
//
// Every table has account_id, so EraseAccount erases an account's rows and a carry-over skips an erased account's.

// MaxNodeWindows is how many windows an account's cache keeps: the agenda pages a year ahead by itself (13 windows
// of 30 days) besides the weeks around the one shown, so 12 dropped the agenda's own first page (P7-seed).
const MaxNodeWindows = 32

func init() {
	addCacheTables(`
CREATE TABLE calendar_node_state (
 account_id TEXT PRIMARY KEY NOT NULL,
 capabilities BLOB, capabilities_at INTEGER,
 connections BLOB, connections_at INTEGER
) WITHOUT ROWID;
CREATE TABLE calendar_node_windows (
 account_id TEXT NOT NULL, window_key TEXT NOT NULL CHECK(length(window_key) BETWEEN 1 AND 1024),
 fetched_at INTEGER NOT NULL, refreshed_at TEXT NOT NULL, coverage TEXT NOT NULL, failures BLOB NOT NULL,
 PRIMARY KEY(account_id,window_key)
) WITHOUT ROWID;
CREATE INDEX calendar_node_windows_fetched ON calendar_node_windows(account_id,fetched_at);
CREATE TABLE calendar_node_events (
 account_id TEXT NOT NULL, window_key TEXT NOT NULL, event_id TEXT NOT NULL CHECK(length(event_id) BETWEEN 1 AND 512),
 position INTEGER NOT NULL, fetched_at INTEGER NOT NULL, event BLOB NOT NULL,
 PRIMARY KEY(account_id,window_key,event_id)
);
CREATE INDEX calendar_node_events_order ON calendar_node_events(account_id,window_key,position);
CREATE INDEX calendar_node_events_id ON calendar_node_events(account_id,event_id,fetched_at);
CREATE TABLE calendar_node_invitations (
 account_id TEXT NOT NULL, message_id TEXT NOT NULL CHECK(length(message_id) BETWEEN 1 AND 512),
 fetched_at INTEGER NOT NULL, invitations BLOB NOT NULL,
 PRIMARY KEY(account_id,message_id)
) WITHOUT ROWID;
`)
	// 3: the Node accounts' intent ledger (P7-n1). States and kinds are checked in Go (core/calendar/nodeclient), as
	// the operation journal's are.
	addOpsMigration(3, `
CREATE TABLE IF NOT EXISTS calendar_node_intents (
 account_id TEXT NOT NULL, operation_id TEXT NOT NULL CHECK(length(operation_id) BETWEEN 1 AND 512),
 kind TEXT NOT NULL, command BLOB NOT NULL, state TEXT NOT NULL, receipt BLOB,
 created_at INTEGER NOT NULL, sent_at INTEGER NOT NULL DEFAULT 0, updated_at INTEGER NOT NULL,
 next_check INTEGER, checks INTEGER NOT NULL DEFAULT 0 CHECK(checks>=0),
 PRIMARY KEY(account_id,operation_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS calendar_node_intents_due ON calendar_node_intents(next_check) WHERE next_check IS NOT NULL;
CREATE INDEX IF NOT EXISTS calendar_node_intents_updated ON calendar_node_intents(updated_at);
`, "calendar_node_intents")
	// 5: an operation is read under any account (NodeIntents; P7-u1 review), so the ledger is indexed by operation.
	addOpsMigration(5, `
CREATE INDEX IF NOT EXISTS calendar_node_intents_operation ON calendar_node_intents(operation_id);
`)
	addOpsMigration(6, `CREATE TABLE IF NOT EXISTS calendar_node_intent_scopes (
 account_id TEXT NOT NULL, operation_id TEXT NOT NULL, node_id TEXT NOT NULL,
 PRIMARY KEY(account_id,operation_id),
 FOREIGN KEY(account_id,operation_id) REFERENCES calendar_node_intents(account_id,operation_id) ON UPDATE CASCADE ON DELETE CASCADE
) WITHOUT ROWID;`, "calendar_node_intent_scopes")
}

// The row types are core/calendar/nodecache's (the client's package must not depend on this store).
type (
	NodeState            = nodecache.State
	NodeWindow           = nodecache.Window
	NodeEvent            = nodecache.Event
	NodeInvitationsEntry = nodecache.Invitations
	NodeIntent           = nodecache.Intent
)

// NodeState reads an account's cached state.
func (d *DB) NodeState(ctx context.Context, account string) (NodeState, bool, error) {
	var s NodeState
	var capsAt, connsAt sql.NullInt64
	err := d.db.QueryRowContext(ctx, `SELECT capabilities,capabilities_at,connections,connections_at FROM calendar_node_state WHERE account_id=?`, account).
		Scan(&s.Capabilities, &capsAt, &s.Connections, &connsAt)
	if errors.Is(err, sql.ErrNoRows) {
		return NodeState{}, false, nil
	}
	if err != nil {
		return NodeState{}, false, err
	}
	if capsAt.Valid {
		s.CapabilitiesAt = fromNanos(capsAt.Int64)
	}
	if connsAt.Valid {
		s.ConnectionsAt = fromNanos(connsAt.Int64)
	}
	return s, true, nil
}

// PutNodeCapabilities caches an account's capabilities.
func (d *DB) PutNodeCapabilities(ctx context.Context, account string, body []byte, at time.Time) error {
	return d.update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO calendar_node_state(account_id,capabilities,capabilities_at) VALUES(?,?,?)
 ON CONFLICT(account_id) DO UPDATE SET capabilities=excluded.capabilities, capabilities_at=excluded.capabilities_at`, account, nonNilBytes(body), nanos(at))
		return err
	})
}

// PutNodeConnections caches an account's connections.
func (d *DB) PutNodeConnections(ctx context.Context, account string, body []byte, at time.Time) error {
	return d.update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO calendar_node_state(account_id,connections,connections_at) VALUES(?,?,?)
 ON CONFLICT(account_id) DO UPDATE SET connections=excluded.connections, connections_at=excluded.connections_at`, account, nonNilBytes(body), nanos(at))
		return err
	})
}

// PutNodeWindow replaces one window of an account and keeps the MaxNodeWindows most recently fetched.
func (d *DB) PutNodeWindow(ctx context.Context, account string, w NodeWindow) error {
	if w.Key == "" {
		return errors.New("calendar store: a Node window needs its key")
	}
	return d.update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM calendar_node_events WHERE account_id=? AND window_key=?`, account, w.Key); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO calendar_node_windows(account_id,window_key,fetched_at,refreshed_at,coverage,failures) VALUES(?,?,?,?,?,?)
 ON CONFLICT(account_id,window_key) DO UPDATE SET fetched_at=excluded.fetched_at, refreshed_at=excluded.refreshed_at, coverage=excluded.coverage, failures=excluded.failures`,
			account, w.Key, nanos(w.FetchedAt), w.RefreshedAt, w.Coverage, nonNilBytes(w.Failures)); err != nil {
			return err
		}
		insert, err := tx.PrepareContext(ctx, `INSERT INTO calendar_node_events(account_id,window_key,event_id,position,fetched_at,event) VALUES(?,?,?,?,?,?)`)
		if err != nil {
			return err
		}
		defer insert.Close()
		for i, event := range w.Events {
			if _, err := insert.ExecContext(ctx, account, w.Key, event.ID, i, nanos(w.FetchedAt), event.Body); err != nil {
				return err
			}
		}
		rows, err := tx.QueryContext(ctx, `SELECT window_key FROM calendar_node_windows WHERE account_id=? ORDER BY fetched_at DESC, window_key LIMIT -1 OFFSET ?`, account, MaxNodeWindows)
		if err != nil {
			return err
		}
		var old []string
		for rows.Next() {
			var key string
			if err := rows.Scan(&key); err != nil {
				rows.Close()
				return err
			}
			old = append(old, key)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, key := range old {
			if _, err := tx.ExecContext(ctx, `DELETE FROM calendar_node_events WHERE account_id=? AND window_key=?`, account, key); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM calendar_node_windows WHERE account_id=? AND window_key=?`, account, key); err != nil {
				return err
			}
		}
		return nil
	})
}

const nodeWindowQuery = `SELECT fetched_at,refreshed_at,coverage,failures FROM calendar_node_windows WHERE account_id=? AND window_key=?`

const nodeWindowEventsQuery = `SELECT event_id,event FROM calendar_node_events INDEXED BY calendar_node_events_order WHERE account_id=? AND window_key=? ORDER BY position`

// NodeWindow reads one cached window of an account.
func (d *DB) NodeWindow(ctx context.Context, account, key string) (NodeWindow, bool, error) {
	w := NodeWindow{Key: key}
	var fetched int64
	err := d.db.QueryRowContext(ctx, nodeWindowQuery, account, key).Scan(&fetched, &w.RefreshedAt, &w.Coverage, &w.Failures)
	if errors.Is(err, sql.ErrNoRows) {
		return NodeWindow{}, false, nil
	}
	if err != nil {
		return NodeWindow{}, false, err
	}
	w.FetchedAt = fromNanos(fetched)
	rows, err := d.db.QueryContext(ctx, nodeWindowEventsQuery, account, key)
	if err != nil {
		return NodeWindow{}, false, err
	}
	defer rows.Close()
	w.Events = []NodeEvent{}
	for rows.Next() {
		var e NodeEvent
		if err := rows.Scan(&e.ID, &e.Body); err != nil {
			return NodeWindow{}, false, err
		}
		w.Events = append(w.Events, e)
	}
	return w, true, rows.Err()
}

// NodeWindowKeys are an account's cached windows, most recently fetched first.
func (d *DB) NodeWindowKeys(ctx context.Context, account string) ([]string, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT window_key FROM calendar_node_windows WHERE account_id=? ORDER BY fetched_at DESC, window_key`, account)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

// PutNodeEvent caches one event read alone (window key "").
func (d *DB) PutNodeEvent(ctx context.Context, account string, event NodeEvent, at time.Time) error {
	return d.update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO calendar_node_events(account_id,window_key,event_id,position,fetched_at,event) VALUES(?,'',?,0,?,?)
 ON CONFLICT(account_id,window_key,event_id) DO UPDATE SET fetched_at=excluded.fetched_at, event=excluded.event`, account, event.ID, nanos(at), event.Body)
		return err
	})
}

const nodeEventQuery = `SELECT event,fetched_at FROM calendar_node_events INDEXED BY calendar_node_events_id WHERE account_id=? AND event_id=? ORDER BY fetched_at DESC LIMIT 1`

// NodeEvent is an account's most recently fetched copy of one event, from any window or read alone.
func (d *DB) NodeEvent(ctx context.Context, account, eventID string) ([]byte, time.Time, bool, error) {
	var body []byte
	var at int64
	err := d.db.QueryRowContext(ctx, nodeEventQuery, account, eventID).Scan(&body, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, time.Time{}, false, nil
	}
	if err != nil {
		return nil, time.Time{}, false, err
	}
	return body, fromNanos(at), true, nil
}

// PutNodeInvitations caches each message's invitations (an empty list is kept too: the message has none).
func (d *DB) PutNodeInvitations(ctx context.Context, account string, byMessage map[string][]byte, at time.Time) error {
	return d.update(ctx, func(tx *sql.Tx) error {
		for message, body := range byMessage {
			if _, err := tx.ExecContext(ctx, `INSERT INTO calendar_node_invitations(account_id,message_id,fetched_at,invitations) VALUES(?,?,?,?)
 ON CONFLICT(account_id,message_id) DO UPDATE SET fetched_at=excluded.fetched_at, invitations=excluded.invitations`, account, message, nanos(at), nonNilBytes(body)); err != nil {
				return err
			}
		}
		return nil
	})
}

func nodeInvitationsQuery(n int) string {
	return `SELECT message_id,invitations,fetched_at FROM calendar_node_invitations WHERE account_id=? AND message_id IN (` + placeholders(n) + `)`
}

// NodeInvitations reads the cached invitations of messages; a message never read is left out.
func (d *DB) NodeInvitations(ctx context.Context, account string, messages []string) (map[string]NodeInvitationsEntry, error) {
	out := map[string]NodeInvitationsEntry{}
	for _, batch := range chunks(messages, mailBatch) {
		args := append([]any{account}, stringArgs(batch)...)
		rows, err := d.db.QueryContext(ctx, nodeInvitationsQuery(len(batch)), args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var message string
			var entry NodeInvitationsEntry
			var at int64
			if err := rows.Scan(&message, &entry.Body, &at); err != nil {
				rows.Close()
				return nil, err
			}
			entry.FetchedAt = fromNanos(at)
			out[message] = entry
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ForgetNodeInvitations drops an account's cached invitations (after a response settles, so the next read asks the
// Node again).
func (d *DB) ForgetNodeInvitations(ctx context.Context, account string) error {
	return d.update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM calendar_node_invitations WHERE account_id=?`, account)
		return err
	})
}

const nodeIntentColumns = `account_id,operation_id,kind,command,state,receipt,created_at,sent_at,updated_at,next_check,checks`
const nodeIntentScopeSQL = `COALESCE((SELECT node_id FROM calendar_node_intent_scopes s WHERE s.account_id=calendar_node_intents.account_id AND s.operation_id=calendar_node_intents.operation_id),'')`
const nodeIntentReadColumns = nodeIntentColumns + `,` + nodeIntentScopeSQL

func scanNodeIntent(row interface{ Scan(...any) error }) (NodeIntent, error) {
	var i NodeIntent
	var created, sent, updated int64
	var next sql.NullInt64
	if err := row.Scan(&i.Account, &i.OperationID, &i.Kind, &i.Command, &i.State, &i.Receipt, &created, &sent, &updated, &next, &i.Checks, &i.NodeID); err != nil {
		return NodeIntent{}, err
	}
	i.CreatedAt, i.UpdatedAt = fromNanos(created), fromNanos(updated)
	if sent != 0 {
		i.SentAt = fromNanos(sent)
	}
	if next.Valid {
		i.NextCheck = fromNanos(next.Int64)
	}
	return i, nil
}

func nullableNanos(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return nanos(t)
}

func zeroableNanos(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return nanos(t)
}

// nodeIntentScope stamps legacy rows using only their own current source. Missing sources fail closed.
func (d *DB) nodeIntentScope(ctx context.Context, account string) (string, error) {
	if d.opts.NodeScope == nil {
		return "", nil
	}
	node, err := d.opts.NodeScope(ctx, account)
	if err == nil && node == "" {
		return d.NodeIntentNode(ctx, account)
	}
	if err != nil || d.role != store.Writer {
		return node, err
	}
	err = d.update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO calendar_node_intent_scopes(account_id,operation_id,node_id) SELECT account_id,operation_id,? FROM calendar_node_intents WHERE account_id=?`, node, account)
		return err
	})
	return node, err
}

// BindNodeIntentScope upgrades legacy rows only while their own mail source is known.
func (d *DB) BindNodeIntentScope(ctx context.Context, account, node string) error {
	if node == "" {
		return nil
	}
	return d.update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO calendar_node_intent_scopes(account_id,operation_id,node_id) SELECT account_id,operation_id,? FROM calendar_node_intents WHERE account_id=?`, node, account)
		return err
	})
}

// NodeIntentNode recovers ownership after the mail source has been erased. Ambiguous histories fail closed.
func (d *DB) NodeIntentNode(ctx context.Context, account string) (string, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT DISTINCT `+nodeIntentScopeSQL+` FROM calendar_node_intents WHERE account_id=?`, account)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	node := ""
	for rows.Next() {
		var next string
		if err := rows.Scan(&next); err != nil {
			return "", err
		}
		if next == "" || (node != "" && node != next) {
			return "", errors.New("calendar intent ownership is unknown or spans multiple Nodes")
		}
		node = next
	}
	return node, rows.Err()
}

// AddNodeIntent records an intent unless its operation is already in the ledger, under any account (an operation is
// the Node's: see NodeIntents); it answers the row the ledger holds and whether it was there before.
func (d *DB) AddNodeIntent(ctx context.Context, intent NodeIntent) (NodeIntent, bool, error) {
	node, err := d.nodeIntentScope(ctx, intent.Account)
	if err != nil {
		return NodeIntent{}, false, err
	}
	intent.NodeID = node
	var out NodeIntent
	var existed bool
	err = d.update(ctx, func(tx *sql.Tx) error {
		row, err := scanNodeIntent(tx.QueryRowContext(ctx, `SELECT `+nodeIntentReadColumns+` FROM calendar_node_intents WHERE operation_id=? AND ((`+nodeIntentScopeSQL+`<>'' AND `+nodeIntentScopeSQL+`=?) OR (`+nodeIntentScopeSQL+`='' AND account_id=?))
 ORDER BY account_id=? DESC, updated_at DESC LIMIT 1`, intent.OperationID, node, intent.Account, intent.Account))
		if err == nil {
			out, existed = row, true
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO calendar_node_intents(`+nodeIntentColumns+`) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
			intent.Account, intent.OperationID, intent.Kind, nonNilBytes(intent.Command), intent.State, intent.Receipt,
			nanos(intent.CreatedAt), zeroableNanos(intent.SentAt), nanos(intent.UpdatedAt), nullableNanos(intent.NextCheck), intent.Checks); err != nil {
			return err
		}
		if node != "" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO calendar_node_intent_scopes(account_id,operation_id,node_id) VALUES(?,?,?)`, intent.Account, intent.OperationID, node); err != nil {
				return err
			}
		}
		out = intent
		return nil
	})
	return out, existed, err
}

// UpdateNodeIntent writes an intent's state, receipt, send time and follow schedule.
func (d *DB) UpdateNodeIntent(ctx context.Context, intent NodeIntent) error {
	return d.update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE calendar_node_intents SET state=?, receipt=?, sent_at=?, updated_at=?, next_check=?, checks=? WHERE account_id=? AND operation_id=?`,
			intent.State, intent.Receipt, zeroableNanos(intent.SentAt), nanos(intent.UpdatedAt), nullableNanos(intent.NextCheck), intent.Checks, intent.Account, intent.OperationID)
		return err
	})
}

// MoveNodeIntents puts every intent of from under to (an operation to already has stays to's), in one transaction,
// and answers the operations moved: a removed account's pending Node operations stay followed by an account that
// remains (RemoveAccount{deleteSecrets}).
func (d *DB) MoveNodeIntents(ctx context.Context, from, to string) ([]string, error) {
	node, err := d.nodeIntentScope(ctx, to)
	if err != nil {
		return nil, err
	}
	if node == "" {
		return nil, nil
	}
	var moved []string
	err = d.update(ctx, func(tx *sql.Tx) (err error) { moved, err = moveNodeIntents(ctx, tx, from, to, node); return err })
	return moved, err
}

func moveNodeIntents(ctx context.Context, tx *sql.Tx, from, to, node string) ([]string, error) {
	// A same local ID inherited from another Node must never destroy the source operation.
	var conflicts int
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM calendar_node_intents f
 JOIN calendar_node_intents t ON t.operation_id=f.operation_id AND t.account_id=?
 JOIN calendar_node_intent_scopes fs ON fs.account_id=f.account_id AND fs.operation_id=f.operation_id
 LEFT JOIN calendar_node_intent_scopes ts ON ts.account_id=t.account_id AND ts.operation_id=t.operation_id
 WHERE f.account_id=? AND fs.node_id=? AND COALESCE(ts.node_id,'')<>?`, to, from, node, node).Scan(&conflicts)
	if err != nil {
		return nil, err
	}
	if conflicts != 0 {
		return nil, errors.New("calendar intent handover conflicts with another Node")
	}
	var moved []string

	rows, err := tx.QueryContext(ctx, `SELECT operation_id FROM calendar_node_intents WHERE account_id=? AND `+nodeIntentScopeSQL+`=? AND operation_id NOT IN
 (SELECT operation_id FROM calendar_node_intents WHERE account_id=?) ORDER BY operation_id`, from, node, to)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		moved = append(moved, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE OR IGNORE calendar_node_intents SET account_id=? WHERE account_id=? AND `+nodeIntentScopeSQL+`=?`, to, from, node); err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM calendar_node_intents WHERE account_id=? AND `+nodeIntentScopeSQL+`=?`, from, node)
	return moved, err
}

// DeleteNodeIntent removes an intent nothing of which reached the Node.
func (d *DB) DeleteNodeIntent(ctx context.Context, account, operation string) error {
	return d.update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM calendar_node_intents WHERE account_id=? AND operation_id=?`, account, operation)
		return err
	})
}

// nodeIntentsQuery reads the operations under any account.
func nodeIntentsQuery(n int) string {
	return `SELECT ` + nodeIntentReadColumns + ` FROM calendar_node_intents INDEXED BY calendar_node_intents_operation WHERE operation_id IN (` + placeholders(n) + `)`
}

// NodeIntents reads operations confined to the requesting account's Node. Rows retain their recorded account;
// the requested account's row wins on duplicates. Legacy rows without known ownership stay account-local.
func (d *DB) NodeIntents(ctx context.Context, account string, operations []string) (map[string]NodeIntent, error) {
	node, err := d.nodeIntentScope(ctx, account)
	if err != nil {
		return nil, err
	}
	out := map[string]NodeIntent{}
	for _, batch := range chunks(operations, mailBatch) {
		args := stringArgs(batch)
		rows, err := d.db.QueryContext(ctx, nodeIntentsQuery(len(batch)), args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			intent, err := scanNodeIntent(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			if (intent.NodeID == "" && intent.Account != account) || (intent.NodeID != "" && intent.NodeID != node) {
				continue
			}
			// The requested account's row wins, then the most recently updated.
			if held, ok := out[intent.OperationID]; ok && (held.Account == account || (intent.Account != account && !intent.UpdatedAt.After(held.UpdatedAt))) {
				continue
			}
			out[intent.OperationID] = intent
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

const dueNodeIntentsQuery = `SELECT ` + nodeIntentReadColumns + ` FROM calendar_node_intents INDEXED BY calendar_node_intents_due WHERE next_check IS NOT NULL AND next_check<=? ORDER BY next_check LIMIT ?`

// DueNodeIntents are the intents whose receipt is due to be read by now, soonest first.
func (d *DB) DueNodeIntents(ctx context.Context, now time.Time, limit int) ([]NodeIntent, error) {
	rows, err := d.db.QueryContext(ctx, dueNodeIntentsQuery, nanos(now), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NodeIntent
	for rows.Next() {
		intent, err := scanNodeIntent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, intent)
	}
	return out, rows.Err()
}

const nextNodeIntentQuery = `SELECT min(next_check) FROM calendar_node_intents INDEXED BY calendar_node_intents_due WHERE next_check IS NOT NULL`

// NextNodeIntentCheck is the soonest follow check; false when none is scheduled.
func (d *DB) NextNodeIntentCheck(ctx context.Context) (time.Time, bool, error) {
	var next sql.NullInt64
	if err := d.db.QueryRowContext(ctx, nextNodeIntentQuery).Scan(&next); err != nil {
		return time.Time{}, false, err
	}
	if !next.Valid {
		return time.Time{}, false, nil
	}
	return fromNanos(next.Int64), true, nil
}

// TrimNodeIntents drops intents no longer followed whose last change is before before.
func (d *DB) TrimNodeIntents(ctx context.Context, before time.Time) (int64, error) {
	var n int64
	err := d.update(ctx, func(tx *sql.Tx) error {
		// A give-up must never become "never admitted" after retention: keep a
		// metadata tombstone, but discard the frozen command's private fields.
		if _, err := tx.ExecContext(ctx, `UPDATE calendar_node_intents SET command=x'7b7d' WHERE state='abandoned' AND updated_at<?`, nanos(before)); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM calendar_node_intents WHERE next_check IS NULL AND state<>'abandoned' AND updated_at<?`, nanos(before))
		if err != nil {
			return err
		}
		n = rowsAffected(result)
		return nil
	})
	return n, err
}

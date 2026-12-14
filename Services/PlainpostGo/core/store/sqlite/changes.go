package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// The durable change log (decision 10): a writer appends one core_changes row in the transaction of each
// change; Swift replays ChangesSince(acknowledged seq) on launch and on every MailboxChanged event; the log is
// trimmed below the lowest acknowledged seq. AUTOINCREMENT keeps a trimmed seq from coming back.

// ErrReadOnly is a write through a store opened as a reader.
var ErrReadOnly = errors.New("core store: opened as a reader")

// Update runs fn in one write transaction (BEGIN IMMEDIATE): committed when fn returns nil, rolled back
// otherwise. Only the writer writes. A file found damaged takes no more writes (store.ErrCorrupt, durability.go).
func (d *DB) Update(ctx context.Context, fn func(tx *sql.Tx) error) error {
	if d.role != store.Writer {
		return ErrReadOnly
	}
	if err := d.writable(); err != nil {
		return err
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("core store: begin: %w", d.noteError(err))
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return d.noteError(err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("core store: commit: %w", d.noteError(err))
	}
	return nil
}

// AppendChange logs one change of kind over ids in tx, the transaction that makes the change, and returns its
// seq.
func AppendChange(ctx context.Context, tx sqlTx, kind string, ids []string) (int64, error) {
	return AppendChangeDetail(ctx, tx, kind, ids, nil)
}

// AppendChangeDetail is AppendChange with the change's detail (core_changes.detail; nil leaves it NULL).
//
// Client-runtime B1: the entry also records the accounts and threads the change touched, read in tx (changeTouches),
// so a view patches those rows; over store.ChangeIDsBound ids it logs none of them and overflow.
func AppendChangeDetail(ctx context.Context, tx sqlTx, kind string, ids []string, detail *store.ChangeDetail) (int64, error) {
	return appendChange(ctx, tx, kind, ids, detail, float64(time.Now().UnixNano())/1e9)
}

// appendChange is AppendChangeDetail committed at created (seconds since 1970; DebugSeedChanges fixes it).
func appendChange(ctx context.Context, tx sqlTx, kind string, ids []string, detail *store.ChangeDetail, created float64) (int64, error) {
	if kind == "" {
		return 0, errors.New("core store: change without a kind")
	}
	if ids == nil {
		ids = []string{}
	}
	overflow := len(ids) > store.ChangeIDsBound
	var accounts, threads []string
	if overflow {
		ids = []string{}
	} else {
		var err error
		if accounts, threads, err = changeTouches(ctx, tx, kind, ids, detail); err != nil {
			return 0, err
		}
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return 0, fmt.Errorf("core store: change ids: %w", err)
	}
	var detailJSON any
	if detail != nil {
		text, err := json.Marshal(detail)
		if err != nil {
			return 0, fmt.Errorf("core store: change detail: %w", err)
		}
		detailJSON = string(text)
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO core_changes (kind, ids, created, detail, account_ids, thread_ids, overflow)
        VALUES (?, ?, ?, ?, ?, ?, ?)`,
		kind, string(encoded), created, detailJSON, jsonList(accounts), jsonList(threads), overflow)
	if err != nil {
		return 0, fmt.Errorf("core store: append change: %w", err)
	}
	seq, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("core store: append change: %w", err)
	}
	return seq, nil
}

// ChangeIntentChanged is the core_changes kind of a mail intent journal row written (client-runtime B1): its ids are
// operation IDs, so "waiting to sync" markers and the undo ledger follow a change through pending, failed, settled
// and withdrawn. Logged beside the mailbox entry of the row's message.
const ChangeIntentChanged = "intentChanged"

// Change kinds by what their ids name (client-runtime B1). Kinds not listed name neither messages, drafts, labels,
// accounts nor operations.
var (
	messageChangeKinds = map[string]bool{
		store.ChangeMailboxChanged: true, store.ChangeRemoved: true, store.ChangeSoftDeleted: true,
		store.ChangeRethreaded: true, store.ChangeThreadsGainedMessage: true, store.ChangeNewMail: true,
		store.ChangeNewMailSuppressed: true, ChangeMirroredNewMail: true, ChangeMailbox: true,
	}
	draftChangeKinds     = map[string]bool{ChangeDraftSaved: true, ChangeDraftDeleted: true}
	operationChangeKinds = map[string]bool{ChangeIntentChanged: true, ChangeOperations: true}
)

// changeTouches are the accounts and threads a change of kind over ids touched, as tx sees them, sorted: a message
// kind's are its stored messages' (a rethread's also the thread its message left), accounts' its ids, a draft
// kind's the drafts' owners, an operation kind's the journal rows' accounts and their messages' threads. One
// statement over the ids' primary keys; nothing for the other kinds (sourceChanged writes its own, source_fence.go).
func changeTouches(ctx context.Context, tx sqlTx, kind string, ids []string, detail *store.ChangeDetail) (accounts, threads []string, err error) {
	if len(ids) == 0 {
		return nil, nil, nil
	}
	var statement string
	switch {
	case kind == ChangeAccounts:
		return uniqueSorted(ids), nil, nil
	case messageChangeKinds[kind]:
		statement = touchedByMessages
	case draftChangeKinds[kind]:
		statement = touchedByDrafts
	case operationChangeKinds[kind]:
		statement = touchedByOperations
	default:
		return nil, nil, nil
	}
	rows, err := tx.QueryContext(ctx, statement, jsonList(ids))
	if err != nil {
		return nil, nil, fmt.Errorf("core store: change %s touches: %w", kind, err)
	}
	defer rows.Close()
	for rows.Next() {
		var account, thread sql.NullString
		if err := rows.Scan(&account, &thread); err != nil {
			return nil, nil, fmt.Errorf("core store: change %s touches: %w", kind, err)
		}
		if account.Valid && account.String != "" {
			accounts = append(accounts, account.String)
		}
		if thread.Valid && thread.String != "" {
			threads = append(threads, thread.String)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("core store: change %s touches: %w", kind, err)
	}
	if kind == store.ChangeRethreaded && detail != nil {
		if detail.From != nil && *detail.From != "" {
			threads = append(threads, *detail.From)
		}
		if detail.To != "" {
			threads = append(threads, detail.To)
		}
	}
	return uniqueSorted(accounts), uniqueSorted(threads), nil
}

// changeTouches' statements, one per kind class: each walks its table's primary key once per id.
const (
	touchedByMessages = `SELECT DISTINCT m.account_id, m.thread_id FROM json_each(?) j JOIN messages m ON m.id = j.value`
	touchedByDrafts   = `SELECT DISTINCT d.owner_account_id, NULL FROM json_each(?) j JOIN drafts d ON d.id = j.value
        WHERE d.owner_account_id IS NOT NULL`
	touchedByOperations = `SELECT DISTINCT i.account_id, m.thread_id FROM json_each(?) j
        JOIN mail_intent_journal i ON i.operation_id = j.value LEFT JOIN messages m ON m.id = i.message_id`
)

// jsonList is ids as a JSON array (nil: []).
func jsonList(ids []string) string {
	if len(ids) == 0 {
		return "[]"
	}
	text, _ := json.Marshal(ids) // a []string always marshals
	return string(text)
}

// changeColumns are the core_changes columns scanChange reads, in its order.
const changeColumns = `seq, kind, ids, created, detail, account_ids, thread_ids, overflow`

// scanChange reads one core_changes row of changeColumns.
func scanChange(rows *sql.Rows) (store.Change, error) {
	var c store.Change
	var ids, accounts, threads string
	var detail sql.NullString
	if err := rows.Scan(&c.Seq, &c.Kind, &ids, &c.Created, &detail, &accounts, &threads, &c.Overflow); err != nil {
		return c, err
	}
	for _, list := range []struct {
		text string
		into *[]string
		name string
	}{{ids, &c.IDs, "ids"}, {accounts, &c.AccountIDs, "account ids"}, {threads, &c.ThreadIDs, "thread ids"}} {
		if err := json.Unmarshal([]byte(list.text), list.into); err != nil {
			return c, fmt.Errorf("core store: change %d %s: %w", c.Seq, list.name, err)
		}
	}
	if len(c.AccountIDs) == 0 {
		c.AccountIDs = nil
	}
	if len(c.ThreadIDs) == 0 {
		c.ThreadIDs = nil
	}
	if detail.Valid {
		if err := decodeChangeDetail(&c, detail.String); err != nil {
			return c, fmt.Errorf("core store: change %d detail: %w", c.Seq, err)
		}
	}
	return c, nil
}

// ChangesSince are the log's entries after seq, oldest first, at most limit (store.Reads). A limit below 1
// counts as 1.
func (d *DB) ChangesSince(ctx context.Context, seq int64, limit int) ([]store.Change, error) {
	rows, err := d.query(ctx, `SELECT `+changeColumns+` FROM core_changes
        WHERE seq > ? ORDER BY seq LIMIT ?`, seq, boundedLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("core store: changes: %w", err)
	}
	defer rows.Close()
	list := []store.Change{}
	for rows.Next() {
		c, err := scanChange(rows)
		if err != nil {
			return nil, fmt.Errorf("core store: changes: %w", err)
		}
		list = append(list, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: changes: %w", err)
	}
	return list, nil
}

// TrimChanges deletes the log's entries below belowSeq (the lowest seq every reader acknowledged, plus one)
// and returns how many it deleted. Only the writer trims.
func (d *DB) TrimChanges(ctx context.Context, belowSeq int64) (int64, error) {
	var deleted int64
	err := d.Update(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `DELETE FROM core_changes WHERE seq < ?`, belowSeq)
		if err != nil {
			return fmt.Errorf("core store: trim changes: %w", err)
		}
		deleted, err = result.RowsAffected()
		return err
	})
	return deleted, err
}

// ExecScript runs a SQL script in one write transaction. It is for fixtures: tests outside this package (which
// may not import database/sql) seed a store with it, as the Swift query fixture's seed does. A script that names
// body_text or body_html is taken to write messages as the app DB shapes them (ExecAppScript).
func (d *DB) ExecScript(ctx context.Context, script string) error {
	if strings.Contains(script, "body_text") || strings.Contains(script, "body_html") {
		return d.ExecAppScript(ctx, script)
	}
	return d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, script)
		return err
	})
}

// ExecAppScript is ExecScript for a script written for the Swift app DB's messages table, which keeps a message's
// bodies in its row: the seeds both stores load (testdata/query-fixture-*-seed.sql) insert body_text and body_html
// there. The two columns exist for the script, and what it put in them moves to message_bodies.
func (d *DB) ExecAppScript(ctx context.Context, script string) error {
	return d.Update(ctx, func(tx *sql.Tx) error { return execAppScript(ctx, tx, script) })
}

func execAppScript(ctx context.Context, tx *sql.Tx, script string, args ...any) error {
	// The columns carry what the store holds, so a script that reads or clears a body sees the app DB's row.
	for _, statement := range []string{
		`ALTER TABLE messages ADD COLUMN body_text TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE messages ADD COLUMN body_html TEXT`,
		`UPDATE messages SET (body_text, body_html) = (SELECT b.body_text, b.body_html FROM message_bodies b
            WHERE b.message_id = messages.id) WHERE id IN (SELECT message_id FROM message_bodies)`,
	} {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, script, args...); err != nil {
		return err
	}
	for _, statement := range []string{
		`DELETE FROM message_bodies WHERE message_id NOT IN (SELECT id FROM messages WHERE body_text <> '' OR body_html IS NOT NULL)`,
		`INSERT INTO message_bodies (message_id, body_text, body_html)
            SELECT id, body_text, body_html FROM messages WHERE body_text <> '' OR body_html IS NOT NULL
            ON CONFLICT(message_id) DO UPDATE SET body_text = excluded.body_text, body_html = excluded.body_html
            WHERE message_bodies.body_text IS NOT excluded.body_text OR message_bodies.body_html IS NOT excluded.body_html`,
		`ALTER TABLE messages DROP COLUMN body_html`,
		`ALTER TABLE messages DROP COLUMN body_text`,
	} {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

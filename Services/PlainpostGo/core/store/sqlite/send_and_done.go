package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

// Send & Done's obligations (docs/plans/2026-11-29-parity-core-design.md, decision 2): one core_store_meta row per
// ArmSendAndDone, "client.carried.send-and-done.<id>", its value the record's JSON. A carried key (carryover.go): a
// schema bump or a reset keeps a Done still waiting on its send. Not a table: a table, or a core_jobs kind, bumps the
// schema, which resyncs every device's mail, for rows that live seconds to minutes. The core's sendAndDone loop
// (core/ffi/send_and_done.go) reads them all on each pass; there are a handful at most.

const sendAndDonePrefix = carriedMetaPrefix + "send-and-done."

// SendAndDoneSend is one send an arm waits for: a device job (RouteDevice) or a Node scheduled_send (RouteNode).
type SendAndDoneSend struct {
	JobID string `json:"jobID"`
	Route string `json:"route"`
	// Sent: this send is known to have gone out, or to have been handed to a scheduler (the Done may be made).
	Sent bool `json:"sent,omitempty"`
	// DueAt is a Node send's due time once the Node listed it (seconds since 1970; zero: not listed yet).
	DueAt float64 `json:"dueAt,omitempty"`
}

// The send routes.
const (
	SendAndDoneRouteDevice = "device"
	SendAndDoneRouteNode   = "node"
)

// SendAndDoneRecord is an armed Send & Done, or one that ended (Outcome set).
type SendAndDoneRecord struct {
	ID        string `json:"id"`
	AccountID string `json:"accountID"`
	MessageID string `json:"messageID"`
	// MessageIDs are what the Done takes, read at the first arm with the shell's reach: the conversation's other
	// copies, then the message. Nil in a record from before they were kept: the message alone.
	MessageIDs   []string          `json:"messageIDs,omitempty"`
	Sends        []SendAndDoneSend `json:"sends"`
	UndoWindowMs int64             `json:"undoWindowMs,omitempty"`
	// ArmedAt and EndedAt are seconds since 1970 (EndedAt 0 while armed).
	ArmedAt float64 `json:"armedAt"`
	EndedAt float64 `json:"endedAt,omitempty"`
	// Making: every send went, and the Done is being made; a cancel no longer ends it (the send is gone).
	Making      bool   `json:"making,omitempty"`
	Outcome     string `json:"outcome,omitempty"`
	UndoEntryID string `json:"undoEntryID,omitempty"`
	Failure     string `json:"failure,omitempty"`
	// Version counts the record's writes: UpdateSendAndDone writes only over the version it read.
	Version int64 `json:"version"`
}

// Armed is whether the record still waits for its sends.
func (r SendAndDoneRecord) Armed() bool { return r.Outcome == "" }

// InsertSendAndDone writes a new record under its ID (version 1); false when one is there already.
func (d *DB) InsertSendAndDone(ctx context.Context, record SendAndDoneRecord) (bool, error) {
	if record.ID == "" {
		return false, errors.New("sqlite: a Send & Done record needs an ID")
	}
	record.Version = 1
	value, err := json.Marshal(record)
	if err != nil {
		return false, err
	}
	inserted := false
	err = d.Update(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `INSERT INTO core_store_meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO NOTHING`,
			sendAndDonePrefix+record.ID, string(value))
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		inserted = n == 1
		return err
	})
	return inserted, err
}

// UpdateSendAndDone writes record over the one stored only while that one is still at record.Version (compare and
// set: a write that raced it, a cancel or another pass, wins). It answers whether it wrote; the record written is at
// the next version.
func (d *DB) UpdateSendAndDone(ctx context.Context, record SendAndDoneRecord) (bool, error) {
	if record.ID == "" {
		return false, errors.New("sqlite: a Send & Done record needs an ID")
	}
	expected := record.Version
	record.Version++
	value, err := json.Marshal(record)
	if err != nil {
		return false, err
	}
	wrote := false
	err = d.Update(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE core_store_meta SET value = ? WHERE key = ?
			AND coalesce(json_extract(value, '$.version'), 0) = ?`, string(value), sendAndDonePrefix+record.ID, expected)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		wrote = n == 1
		return err
	})
	return wrote, err
}

// InboxMembers is which of ids have a copy in their account's Inbox.
func (d *DB) InboxMembers(ctx context.Context, ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	ids = sortedUnique(ids)
	for start := 0; start < len(ids); start += splitIDChunk {
		chunk := ids[start:min(start+splitIDChunk, len(ids))]
		rows, err := d.query(ctx, `SELECT DISTINCT mm.message_id FROM mailbox_messages mm
			WHERE mm.mailbox_path = 'INBOX' COLLATE NOCASE AND mm.message_id IN (`+placeholders(len(chunk))+`) AND `+visible("mm"),
			toArgs(chunk)...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			out[id] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// SendAndDone reads the record of id.
func (d *DB) SendAndDone(ctx context.Context, id string) (SendAndDoneRecord, bool, error) {
	var value string
	switch err := d.queryRow(ctx, `SELECT value FROM core_store_meta WHERE key = ?`, sendAndDonePrefix+id).Scan(&value); {
	case errors.Is(err, sql.ErrNoRows):
		return SendAndDoneRecord{}, false, nil
	case err != nil:
		return SendAndDoneRecord{}, false, err
	}
	var record SendAndDoneRecord
	if err := json.Unmarshal([]byte(value), &record); err != nil {
		return SendAndDoneRecord{}, false, err
	}
	return record, true, nil
}

// SendAndDones reads every record, in ID order. One that doesn't decode is skipped.
func (d *DB) SendAndDones(ctx context.Context) ([]SendAndDoneRecord, error) {
	rows, err := d.query(ctx, `SELECT key, value FROM core_store_meta WHERE key >= ? AND key < ? ORDER BY key`,
		sendAndDonePrefix, sendAndDonePrefix+"\xff")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SendAndDoneRecord
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		var record SendAndDoneRecord
		if json.Unmarshal([]byte(value), &record) != nil || record.ID != strings.TrimPrefix(key, sendAndDonePrefix) {
			continue
		}
		out = append(out, record)
	}
	return out, rows.Err()
}

// DeleteSendAndDone drops the record of id; one already gone is fine.
func (d *DB) DeleteSendAndDone(ctx context.Context, id string) error {
	return d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM core_store_meta WHERE key = ?`, sendAndDonePrefix+id)
		return err
	})
}

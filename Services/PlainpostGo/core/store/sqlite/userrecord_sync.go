package sqlite

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/allhappy-labs/plainpost/services/core/policy/triage"
)

// The user-record sync's store half (phase 6 plan, decision 14; P6-u1): the port of the app DB's user_record_outbox,
// user_record_remote and user_record_repull (SQLiteMailStore+UserRecordSync, +MailRuleSync) and of
// UserDefaultsNodeUserRecordSyncState, into the core's file. core/nodeclient/userrecords is the engine
// (NodeUserRecordSync) over it.
//
// Two kinds of kind:
//   - the core's kinds (CoreUserRecordKinds): their definitions are the core's tables (P6-u2). A local definition write
//     queues its change in the same transaction; a pulled record is applied to the tables (last write wins per
//     record, never over a change still waiting here); the first upload sends what the Node lacks.
//   - the host's kinds (snippets, writing style, signatures, calendar, labels …): registered by the host
//     (SetUserRecordKinds), kept by Swift. The core holds their outbox (PutHostUserRecordChange) and an inbox of what
//     Swift must hear, in order: pulled records, resets, first-upload requests and acknowledgements
//     (HostUserRecordEntries, read by UserRecordChanges; AckHostUserRecordEntries).

// ChangeUserRecordsChanged is the core_changes kind logged when a host kind's inbox gains entries; its ids are the
// kinds, sorted. The host then reads UserRecordChanges.
const ChangeUserRecordsChanged = "userRecordsChanged"

// Host inbox entry kinds.
const (
	UserRecordEntryRecord        = "record"
	UserRecordEntryReset         = "reset"
	UserRecordEntryInitialUpload = "initialUpload"
	UserRecordEntryAcknowledged  = "acknowledged"
)

// ErrUnregisteredUserRecordKind is a host change for a kind the host never registered, or a core kind sent as a host
// one.
var ErrUnregisteredUserRecordKind = errors.New("core store: not a registered host user-record kind")

// CoreUserRecordKinds are the kinds whose definitions the core keeps, in kind order.
// mail_rule_apply.v1 is one since #82: the core runs Apply to Existing and sends its Node request; it is pushed only
// (another device's request is its Node's business), never uploaded at first, and active exactly when mail_rule.v1 is.
// auto_done.v1 is one since Auto Done runs in the core: its rows are auto_done_log's, sent as they are written (never
// uploaded at first), and a tombstone removes nothing.
var CoreUserRecordKinds = []string{rules.RecordKind, rules.ApplyRecordKind, rules.StatusRecordKind, triage.ReminderReturnRecordKind,
	triage.ReminderSeenRecordKind, triage.SplitRecordKind, triage.OverrideRecordKind, triage.AutoDoneRecordKind}

// IsCoreUserRecordKind reports whether kind is one of CoreUserRecordKinds.
func IsCoreUserRecordKind(kind string) bool { return slices.Contains(CoreUserRecordKinds, kind) }

// UserRecordChange is a change waiting for the Node: Payload nil is a delete.
type UserRecordChange struct {
	RecordID, OperationID string
	Payload               []byte
}

// RemoteUserRecord is a record pulled from the Node.
type RemoteUserRecord struct {
	RecordID string
	Revision int64
	Payload  []byte
	Deleted  bool
}

// UserRecordKindSetting is a kind's registration: Host kinds are Swift's; Active false takes a kind out of the sync
// (a Node that doesn't offer it). A core kind without a setting is active.
type UserRecordKindSetting struct {
	Kind   string
	Active bool
	Host   bool
	// UploadRequested (read only): a host kind's initial upload was asked of the host and isn't answered yet.
	UploadRequested bool
	// Restart (write only, P6-u4): start the kind over at the next pass, as if it had been inactive for one (the
	// host's re-pull once an account comes back whose records of the kind were deleted). Recorded as a re-pull with no
	// accounts left (core_user_record_repull, '[]'), which the next pass takes while any account is there.
	Restart bool
}

// HostUserRecordEntry is one entry of a host kind's inbox. NodeID is the Node the entry is about: a record's, a
// reset's, a first-upload request's or an acknowledgement's ("" in an entry from before schema 31).
type HostUserRecordEntry struct {
	Seq          int64
	Kind, Entry  string
	RecordID     string
	Revision     int64
	Payload      []byte
	Deleted      bool
	OperationIDs []string
	NodeID       string
}

// userRecordNow is the clock a held change is released by (a test sets it).
var userRecordNow = nowSeconds

// newOperationID is a lowercase UUID v4 (UUID().uuidString.lowercased()).
func newOperationID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32], nil
}

// queueUserRecordChange makes payload (nil: a delete) the record's one waiting change, under operationID ("" makes
// a new one), for node: the Node of the record's membership (” : the personal membership's). Called inside the write
// that made the change (queueUserRecordChange).
func queueUserRecordChange(ctx context.Context, tx *sql.Tx, kind, recordID, operationID, node string, payload []byte) error {
	if operationID == "" {
		var err error
		if operationID, err = newOperationID(); err != nil {
			return err
		}
	}
	var next int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(queued_seq), 0) + 1 FROM core_user_record_outbox`).Scan(&next); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO core_user_record_outbox (kind, record_id, operation_id, payload, queued_seq, node_id)
        VALUES (?, ?, ?, ?, ?, ?)
        ON CONFLICT(kind, record_id) DO UPDATE SET operation_id = excluded.operation_id, payload = excluded.payload,
            queued_seq = excluded.queued_seq, node_id = excluded.node_id
        WHERE operation_id <> excluded.operation_id OR payload IS NOT excluded.payload OR node_id <> excluded.node_id`,
		kind, recordID, operationID, payload, next, strings.ToLower(node))
	return err
}

// queueDefinitionChange queues the user record a local definition op changed (P6-u1), in the op's transaction, for
// the Node of its membership (#76): a put's from the record as stored, a delete's (deleteNode) from the local copy
// before the op removed it (definitionDeleteNode). Ops whose records only the Node writes (rule statuses, returns)
// and local-only state (alerts, policies) queue nothing.
func queueDefinitionChange(ctx context.Context, tx *sql.Tx, op DefinitionOp, deleteNode string) error {
	stored := func(statement, id string) ([]byte, error) {
		var record string
		if err := tx.QueryRowContext(ctx, statement, id).Scan(&record); err != nil {
			return nil, err
		}
		return []byte(record), nil
	}
	put := func(kind, id string, record []byte) error {
		node, err := localRecordNode(ctx, tx, kind, id, record)
		if err != nil {
			return err
		}
		return queueUserRecordChange(ctx, tx, kind, id, "", node, record)
	}
	switch {
	case op.PutRule != nil:
		record, err := stored(`SELECT record_json FROM core_mail_rules WHERE id = ?`, op.PutRule.ID)
		if err != nil {
			return err
		}
		return put(rules.RecordKind, op.PutRule.ID, record)
	case op.DeleteRule != "":
		return queueUserRecordChange(ctx, tx, rules.RecordKind, op.DeleteRule, "", deleteNode, nil)
	case op.PutSplit != nil:
		record, err := stored(`SELECT record_json FROM core_inbox_splits WHERE id = ?`, op.PutSplit.Split.ID)
		if err != nil {
			return err
		}
		return put(triage.SplitRecordKind, op.PutSplit.Split.ID, record)
	case op.MoveSplit != nil:
		record, err := stored(`SELECT record_json FROM core_inbox_splits WHERE id = ?`, op.MoveSplit.SplitID)
		if err != nil {
			return err
		}
		return put(triage.SplitRecordKind, op.MoveSplit.SplitID, record)
	case op.DeleteSplit != "":
		// A split deleted here travels as a tombstone, so a default removed here isn't seeded back elsewhere.
		return queueUserRecordChange(ctx, tx, triage.SplitRecordKind, op.DeleteSplit, "", deleteNode, nil)
	case op.SetOverride != nil:
		address := triage.NormalizedAddress(op.SetOverride.Address)
		record, err := triage.EncodeOverrideRecord(address, op.SetOverride.Target, op.SetOverride.UpdatedAt)
		if err != nil {
			return err
		}
		return put(triage.OverrideRecordKind, triage.OverrideRecordID(address), record)
	case op.ClearOverride != "":
		return queueUserRecordChange(ctx, tx, triage.OverrideRecordKind,
			triage.OverrideRecordID(triage.NormalizedAddress(op.ClearOverride)), "", deleteNode, nil)
	case op.MarkSeen != nil:
		record, err := triage.EncodeReminderSeenRecord(op.MarkSeen.JobID, op.MarkSeen.SeenAt)
		if err != nil {
			return err
		}
		return put(triage.ReminderSeenRecordKind, op.MarkSeen.JobID, record)
	}
	return nil
}

// definitionDeleteNode is the Node of the membership of the record a delete op removes, read before it goes ("" for
// a put, or a record whose membership can't be told: the personal one's).
func definitionDeleteNode(ctx context.Context, tx *sql.Tx, op DefinitionOp) (string, error) {
	switch {
	case op.DeleteRule != "":
		return localRecordNode(ctx, tx, rules.RecordKind, op.DeleteRule, nil)
	case op.DeleteSplit != "":
		return localRecordNode(ctx, tx, triage.SplitRecordKind, op.DeleteSplit, nil)
	}
	return "", nil
}

// MARK: - Kinds and state

// UserRecordKinds are the stored kind settings, by kind.
func (d *DB) UserRecordKinds(ctx context.Context) ([]UserRecordKindSetting, error) {
	var out []UserRecordKindSetting
	err := eachRow(ctx, dbQueryer{d}, `SELECT kind, active, host, initial_marker IS NOT NULL FROM core_user_record_kinds
        ORDER BY kind`, nil, func(rows *sql.Rows) error {
		var s UserRecordKindSetting
		if err := rows.Scan(&s.Kind, &s.Active, &s.Host, &s.UploadRequested); err != nil {
			return err
		}
		out = append(out, s)
		return nil
	})
	return out, err
}

// SetUserRecordKinds registers host kinds and sets any kind's activity: a kind that isn't a core one becomes a host
// kind. One changed flag per setting. A restart is recorded for each of restartNodes (the Nodes whose clients run;
// none: the personal membership's).
func (d *DB) SetUserRecordKinds(ctx context.Context, settings []UserRecordKindSetting, restartNodes ...string) ([]bool, error) {
	if len(restartNodes) == 0 {
		restartNodes = []string{""}
	}
	changed := make([]bool, len(settings))
	err := d.Update(ctx, func(tx *sql.Tx) error {
		for i, s := range settings {
			host := !IsCoreUserRecordKind(s.Kind)
			did, err := execChanged(ctx, tx, `INSERT INTO core_user_record_kinds (kind, active, host) VALUES (?, ?, ?)
                ON CONFLICT(kind) DO UPDATE SET active = excluded.active WHERE active <> excluded.active`, s.Kind, s.Active, host)
			if err != nil {
				return err
			}
			if s.Restart {
				for _, node := range restartNodes {
					if _, err := tx.ExecContext(ctx, `INSERT INTO core_user_record_repull (kind, node_id, account_ids_json) VALUES (?, ?, '[]')
                        ON CONFLICT(kind, node_id) DO UPDATE SET account_ids_json = '[]'`, s.Kind, strings.ToLower(node)); err != nil {
						return err
					}
				}
				did = true
			}
			changed[i] = did
		}
		return nil
	})
	return changed, err
}

// LoadUserRecordSyncState is the engine's stored state (nil before the first pass).
func (d *DB) LoadUserRecordSyncState(ctx context.Context) ([]byte, error) {
	var state string
	switch err := d.queryRow(ctx, `SELECT state_json FROM core_user_record_sync_state WHERE id = 1`).Scan(&state); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, err
	}
	return []byte(state), nil
}

// SaveUserRecordSyncState stores the engine's state.
func (d *DB) SaveUserRecordSyncState(ctx context.Context, state []byte) error {
	if !json.Valid(state) {
		return fmt.Errorf("%w: a sync state that isn't JSON", ErrInvalidDefinition)
	}
	return d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO core_user_record_sync_state (id, state_json) VALUES (1, ?)
            ON CONFLICT(id) DO UPDATE SET state_json = excluded.state_json`, string(state))
		return err
	})
}

// MARK: - Local changes

// UserRecordPendingChanges are kind's changes the Node hasn't confirmed, oldest first. A host kind's change waits while
// its inbox holds a pulled copy of the same record the host hasn't handled (P6-u4): the host sees the Node's newer
// copy before its own change goes, as Swift's sync applied a pull before it pushed, so it can keep the other device's
// edit (a template's use merged into a pulled edit) and queue its change again over it.
//
// Only node's changes (#76): those queued for its Node, and the personal membership's (”) when it is the personal one.
func (d *DB) UserRecordPendingChanges(ctx context.Context, node UserRecordNode, kind string) ([]UserRecordChange, error) {
	if IsCoreUserRecordKind(kind) {
		return pendingUserRecordChanges(ctx, dbQueryer{d}, node, kind)
	}
	out := []UserRecordChange{}
	err := eachRow(ctx, dbQueryer{d}, `SELECT o.record_id, o.operation_id, o.payload FROM core_user_record_outbox o
        WHERE o.kind = ? AND (o.node_id = ? OR (o.node_id = '' AND ?)) AND NOT EXISTS (SELECT 1 FROM core_user_record_inbox i
            WHERE i.kind = o.kind AND i.entry = 'record' AND i.record_id = o.record_id)
        ORDER BY o.queued_seq, o.record_id`, []any{kind, node.ID, node.Personal}, func(rows *sql.Rows) error {
		var c UserRecordChange
		if err := rows.Scan(&c.RecordID, &c.OperationID, &c.Payload); err != nil {
			return err
		}
		out = append(out, c)
		return nil
	})
	return out, err
}

// A change held until later (available_at: a mail_rule_apply.v1 request in its Undo window, #82) waits.
func pendingUserRecordChanges(ctx context.Context, q queryer, node UserRecordNode, kind string) ([]UserRecordChange, error) {
	out := []UserRecordChange{}
	err := eachRow(ctx, q, `SELECT record_id, operation_id, payload FROM core_user_record_outbox
        WHERE kind = ? AND (node_id = ? OR (node_id = '' AND ?)) AND (available_at IS NULL OR available_at <= ?)
        ORDER BY queued_seq, record_id`, []any{kind, node.ID, node.Personal, userRecordNow()}, func(rows *sql.Rows) error {
		var c UserRecordChange
		if err := rows.Scan(&c.RecordID, &c.OperationID, &c.Payload); err != nil {
			return err
		}
		out = append(out, c)
		return nil
	})
	return out, err
}

// AcknowledgeUserRecordChanges: these operations are done with (node's Node took them, or refused them for good). A
// change queued after one of them stays. A host kind hears of them through its inbox, and its records stay node's
// (core_user_record_remote), so a later change without an account goes to the same Node.
func (d *DB) AcknowledgeUserRecordChanges(ctx context.Context, node UserRecordNode, kind string, operationIDs []string) error {
	if len(operationIDs) == 0 {
		return nil
	}
	return d.Update(ctx, func(tx *sql.Tx) error {
		host, err := isHostKind(ctx, tx, kind)
		if err != nil {
			return err
		}
		for _, id := range operationIDs {
			if host && node.ID != "" {
				if _, err := tx.ExecContext(ctx, `INSERT INTO core_user_record_remote (node_id, kind, record_id, revision, deleted)
                    SELECT ?, kind, record_id, 0, payload IS NULL FROM core_user_record_outbox WHERE kind = ? AND operation_id = ?
                    ON CONFLICT(node_id, kind, record_id) DO UPDATE SET deleted = excluded.deleted`, node.ID, kind, id); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM core_user_record_outbox WHERE kind = ? AND operation_id = ?`, kind, id); err != nil {
				return err
			}
		}
		if !host {
			return nil
		}
		ids, err := json.Marshal(operationIDs)
		if err != nil {
			return err
		}
		return appendHostEntries(ctx, tx, kind, []HostUserRecordEntry{{Entry: UserRecordEntryAcknowledged, OperationIDs: operationIDs,
			NodeID: node.ID}}, ids)
	})
}

// PutHostUserRecordChange queues a host kind's local change under the host's operation ID (Swift's outbox entry;
// payload nil is a delete). Sent again with the same ID it changes nothing. accountID ("" : none) is the account the
// record is about; the change goes to the Node of the record's membership (hostRecordNode).
func (d *DB) PutHostUserRecordChange(ctx context.Context, kind, recordID, operationID string, payload []byte, accountID string) error {
	return d.Update(ctx, func(tx *sql.Tx) error {
		host, err := isHostKind(ctx, tx, kind)
		if err != nil {
			return err
		}
		if !host {
			return ErrUnregisteredUserRecordKind
		}
		var other string
		switch err := tx.QueryRowContext(ctx, `SELECT kind || '/' || record_id FROM core_user_record_outbox WHERE operation_id = ?`,
			operationID).Scan(&other); {
		case err == nil && other != kind+"/"+recordID:
			return fmt.Errorf("%w: operation %s already names another record", ErrInvalidDefinition, operationID)
		case err != nil && !errors.Is(err, sql.ErrNoRows):
			return err
		}
		node, err := hostRecordNode(ctx, tx, kind, recordID, accountID)
		if err != nil {
			return err
		}
		return queueUserRecordChange(ctx, tx, kind, recordID, operationID, node, payload)
	})
}

// MARK: - Pulled records

// ApplyRemoteUserRecords applies kind's records pulled from node's Node in revision order: a core kind's to its
// definitions (applyRemoteUserRecords), a host kind's into its inbox. A record another membership owns is not applied
// (#76). True when local data changed (a host kind: entries added).
func (d *DB) ApplyRemoteUserRecords(ctx context.Context, node UserRecordNode, kind string, records []RemoteUserRecord) (bool, error) {
	sorted := slices.Clone(records)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Revision < sorted[j].Revision })
	var changed bool
	err := d.Update(ctx, func(tx *sql.Tx) error {
		changed = false
		if !IsCoreUserRecordKind(kind) {
			host, err := isHostKind(ctx, tx, kind)
			if err != nil || !host || len(sorted) == 0 {
				return err
			}
			// A revision the host hasn't read yet isn't queued twice (a pass pulls from 0 again while the kind's first
			// upload waits for the host). One it has read comes again, as for any consumer that is reset.
			// A record another membership's Node sent first, or one waiting for another Node, is that membership's: this
			// Node's copy never reaches the host (#76).
			var entries []HostUserRecordEntry
			for _, r := range sorted {
				elsewhere, err := hostRecordElsewhere(ctx, tx, node, kind, r.RecordID)
				if err != nil {
					return err
				}
				if elsewhere {
					continue
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO core_user_record_remote (node_id, kind, record_id, revision, deleted)
                    VALUES (?, ?, ?, ?, ?)
                    ON CONFLICT(node_id, kind, record_id) DO UPDATE SET revision = MAX(revision, excluded.revision),
                        deleted = CASE WHEN excluded.revision >= revision THEN excluded.deleted ELSE deleted END`,
					node.ID, kind, r.RecordID, r.Revision, r.Deleted); err != nil {
					return err
				}
				var queued bool
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM core_user_record_inbox
                    WHERE kind = ? AND entry = 'record' AND record_id = ? AND revision >= ? AND node_id IS ?)`,
					kind, r.RecordID, r.Revision, node.ID).Scan(&queued); err != nil {
					return err
				}
				if !queued {
					entries = append(entries, HostUserRecordEntry{Entry: UserRecordEntryRecord, RecordID: r.RecordID, Revision: r.Revision,
						Payload: r.Payload, Deleted: r.Deleted, NodeID: node.ID})
				}
			}
			if len(entries) == 0 {
				return nil
			}
			changed = true
			return appendHostEntries(ctx, tx, kind, entries, nil)
		}
		families := map[string]bool{}
		for _, r := range sorted {
			family, did, err := applyRemoteCoreRecord(ctx, tx, node, kind, r, true)
			if err != nil {
				return err
			}
			if did && family != "" {
				families[family] = true
			}
		}
		changed = len(families) > 0
		_, err := logDefinitions(ctx, tx, families)
		return err
	})
	return changed, err
}

// RetryParkedUserRecords applies the parked records node's Node sent of a core kind that this device can now use
// (their account was added, their return arrived). True when local data changed.
func (d *DB) RetryParkedUserRecords(ctx context.Context, node UserRecordNode, kind string) (bool, error) {
	if !IsCoreUserRecordKind(kind) {
		return false, nil
	}
	var changed bool
	err := d.Update(ctx, func(tx *sql.Tx) error {
		changed = false
		var parked []RemoteUserRecord
		if err := eachRow(ctx, tx, `SELECT r.record_id, r.revision, r.parked_payload FROM core_user_record_remote r
            WHERE r.node_id = ? AND r.kind = ? AND r.deleted = 0 AND r.parked_payload IS NOT NULL
              AND NOT EXISTS (SELECT 1 FROM core_user_record_outbox o WHERE o.kind = r.kind AND o.record_id = r.record_id)
            ORDER BY r.revision, r.record_id`, []any{node.ID, kind}, func(rows *sql.Rows) error {
			var r RemoteUserRecord
			if err := rows.Scan(&r.RecordID, &r.Revision, &r.Payload); err != nil {
				return err
			}
			parked = append(parked, r)
			return nil
		}); err != nil {
			return err
		}
		families := map[string]bool{}
		for _, r := range parked {
			family, did, err := applyRemoteCoreRecord(ctx, tx, node, kind, r, false)
			if err != nil {
				return err
			}
			if did && family != "" {
				families[family] = true
			}
		}
		changed = len(families) > 0
		_, err := logDefinitions(ctx, tx, families)
		return err
	})
	return changed, err
}

// applyRemoteCoreRecord is applyRemoteUserRecord for a core kind: the family written and whether it changed.
//   - a revision no newer than one already applied is skipped (skippingApplied);
//   - a record with a change still waiting here is never overwritten: that change goes next and, arriving last, wins;
//   - a tombstone deletes the local copy;
//   - a record this build can't read, or can't hold yet (a return for a mailbox no account here has, a seen record
//     before its return), is kept as it came (parked) and retried by RetryParkedUserRecords;
//   - nothing applied is queued, so a pull is never pushed back.
//
// Rule statuses are the Node's own: they keep their revision and Node in core_mail_rule_status, never wait here, and
// are never parked; a status of a rule another membership owns is not kept.
//
// Per membership (#76): a record whose membership (coreRecordNode) is another Node's is remembered as seen and never
// applied, its tombstone included.
func applyRemoteCoreRecord(ctx context.Context, tx *sql.Tx, node UserRecordNode, kind string, r RemoteUserRecord, skippingApplied bool) (string, bool, error) {
	if kind == rules.ApplyRecordKind {
		return "", false, nil // pushed only: another device's request is its Node's business
	}
	if kind == rules.StatusRecordKind {
		if owner, known, err := coreRecordNode(ctx, tx, kind, r.RecordID, nil); err != nil || (known && !node.owns(owner)) {
			return "", false, err
		}
		status := RuleStatus{RuleID: r.RecordID, Revision: r.Revision, NodeID: node.ID}
		if !r.Deleted {
			if !json.Valid(r.Payload) {
				return "", false, nil // an unreadable status says nothing; the next revision replaces it
			}
			text := string(r.Payload)
			status.PayloadJSON = &text
		}
		did, err := putRuleStatus(ctx, tx, status)
		return DefinitionMailRuleStatuses, did, err
	}
	if skippingApplied {
		var applied int64
		switch err := tx.QueryRowContext(ctx, `SELECT revision FROM core_user_record_remote WHERE node_id = ? AND kind = ? AND record_id = ?`,
			node.ID, kind, r.RecordID).Scan(&applied); {
		case err == nil && applied >= r.Revision:
			return "", false, nil
		case err != nil && !errors.Is(err, sql.ErrNoRows):
			return "", false, err
		}
	}
	remember := func(parked []byte) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO core_user_record_remote (node_id, kind, record_id, revision, deleted, parked_payload)
            VALUES (?, ?, ?, ?, ?, ?)
            ON CONFLICT(node_id, kind, record_id) DO UPDATE SET revision = excluded.revision, deleted = excluded.deleted,
                parked_payload = excluded.parked_payload`, node.ID, kind, r.RecordID, r.Revision, r.Deleted, parked)
		return err
	}
	var payload []byte
	if !r.Deleted {
		payload = r.Payload
	}
	owner, known, err := coreRecordNode(ctx, tx, kind, r.RecordID, payload)
	if err != nil {
		return "", false, err
	}
	if known && !node.owns(owner) {
		return "", false, remember(nil)
	}
	// A record whose membership can't be told yet (its account, label or return isn't here) is applied or parked as
	// the kind says, and belongs to this Node until it can be told (localRecordNode); a parked one is asked again on
	// retry.
	var waiting bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM core_user_record_outbox WHERE kind = ? AND record_id = ?)`,
		kind, r.RecordID).Scan(&waiting); err != nil {
		return "", false, err
	}
	if waiting {
		return "", false, remember(nil)
	}
	if r.Deleted {
		if err := remember(nil); err != nil {
			return "", false, err
		}
		return deleteLocalCoreRecord(ctx, tx, kind, r.RecordID)
	}
	family, did, parked, err := writeRemoteCoreRecord(ctx, tx, kind, r)
	if err != nil {
		return "", false, err
	}
	if parked {
		return family, false, remember(r.Payload)
	}
	return family, did, remember(nil)
}

// writeRemoteCoreRecord saves a pulled record of a core kind; parked when this build can't read or hold it yet.
func writeRemoteCoreRecord(ctx context.Context, tx *sql.Tx, kind string, r RemoteUserRecord) (family string, changed, parked bool, err error) {
	invalid := func(err error) bool {
		return errors.Is(err, ErrInvalidDefinition) || errors.Is(err, rules.ErrInvalidRecord) || errors.Is(err, triage.ErrInvalidRecord)
	}
	switch kind {
	case rules.RecordKind:
		rule, decodeErr := rules.DecodeRecord(r.Payload)
		if decodeErr != nil || rule.ID != r.RecordID {
			return DefinitionMailRules, false, true, nil
		}
		did, err := putRule(ctx, tx, rule)
		if invalid(err) {
			return DefinitionMailRules, false, true, nil
		}
		return DefinitionMailRules, did, false, err
	case triage.SplitRecordKind:
		split, updatedAt, decodeErr := triage.DecodeSplitRecord(r.Payload)
		if decodeErr != nil || split.ID != r.RecordID {
			return DefinitionInboxSplits, false, true, nil
		}
		did, err := putSplit(ctx, tx, StoredSplit{Split: split, UpdatedAt: updatedAt})
		if invalid(err) {
			return DefinitionInboxSplits, false, true, nil
		}
		return DefinitionInboxSplits, did, false, err
	case triage.OverrideRecordKind:
		// The address is normalized and the record ID recomputed, never taken from the payload.
		override, updatedAt, decodeErr := triage.DecodeOverrideRecord(r.Payload)
		if decodeErr != nil || triage.OverrideRecordID(override.Address) != r.RecordID || !triage.IsPlausibleAddress(override.Address) {
			return DefinitionSenderSplitOverrides, false, true, nil
		}
		did, err := setOverride(ctx, tx, StoredOverride{Address: override.Address, Target: override.Target, UpdatedAt: updatedAt})
		if invalid(err) {
			return DefinitionSenderSplitOverrides, false, true, nil
		}
		return DefinitionSenderSplitOverrides, did, false, err
	case triage.ReminderReturnRecordKind:
		// Parked until this device has the Node mailbox's account.
		value, decodeErr := triage.DecodeReminderReturnRecord(r.Payload)
		if decodeErr != nil || value.JobID != r.RecordID {
			return DefinitionReminderReturns, false, true, nil
		}
		var account string
		switch err := tx.QueryRowContext(ctx, `SELECT account_id FROM account_mail_sources WHERE logical_mailbox_id = ?
            ORDER BY account_id LIMIT 1`, value.MailboxID).Scan(&account); {
		case errors.Is(err, sql.ErrNoRows):
			// Unless the account was removed from this device: then it keeps no text (adding it back pulls the kind
			// again).
			var removed bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM core_reminder_removed_mailboxes WHERE logical_mailbox_id = ?)`,
				value.MailboxID).Scan(&removed); err != nil {
				return "", false, false, err
			}
			return DefinitionReminderReturns, false, !removed, nil
		case err != nil:
			return "", false, false, err
		}
		did, err := putReturn(ctx, tx, StoredReminderReturn{JobID: value.JobID, AccountID: account, RFCMessageIDs: value.RFCMessageIDs,
			Subject: value.Subject, Sender: value.Sender, ReturnedAt: value.ReturnedAt}, false)
		if invalid(err) {
			return DefinitionReminderReturns, false, true, nil
		}
		return DefinitionReminderReturns, did, false, err
	case triage.AutoDoneRecordKind:
		// Not a definition: no family. Parked until an account here mirrored its Node message.
		did, parked, err := writeRemoteAutoDoneRecord(ctx, tx, r)
		return "", did, parked, err
	case triage.ReminderSeenRecordKind:
		// Parked until its return arrives; the earlier seen time wins.
		job, seenAt, decodeErr := triage.DecodeReminderSeenRecord(r.Payload)
		if decodeErr != nil || job != r.RecordID {
			return DefinitionReminderReturns, false, true, nil
		}
		var seen sql.NullFloat64
		switch err := tx.QueryRowContext(ctx, `SELECT seen_at FROM core_reminder_returns WHERE job_id = ?`, job).Scan(&seen); {
		case errors.Is(err, sql.ErrNoRows):
			return DefinitionReminderReturns, false, true, nil
		case err != nil:
			return "", false, false, err
		case seen.Valid && seen.Float64 <= seenAt:
			return DefinitionReminderReturns, false, false, nil
		}
		_, err := tx.ExecContext(ctx, `UPDATE core_reminder_returns SET seen_at = ? WHERE job_id = ?`, seenAt, job)
		return DefinitionReminderReturns, err == nil, false, err
	}
	return "", false, true, nil
}

// deleteLocalCoreRecord removes the local copy for a pulled tombstone.
func deleteLocalCoreRecord(ctx context.Context, tx *sql.Tx, kind, recordID string) (string, bool, error) {
	switch kind {
	case rules.RecordKind:
		did, err := execChanged(ctx, tx, `DELETE FROM core_mail_rules WHERE id = ?`, recordID)
		return DefinitionMailRules, did, err
	case triage.SplitRecordKind:
		did, err := execChanged(ctx, tx, `DELETE FROM core_inbox_splits WHERE id = ?`, recordID)
		return DefinitionInboxSplits, did, err
	case triage.OverrideRecordKind:
		did, err := execChanged(ctx, tx, `DELETE FROM core_sender_split_overrides WHERE record_id = ?`, recordID)
		return DefinitionSenderSplitOverrides, did, err
	case triage.ReminderReturnRecordKind:
		if _, err := tx.ExecContext(ctx, `DELETE FROM core_reminder_return_messages WHERE job_id = ?`, recordID); err != nil {
			return "", false, err
		}
		did, err := execChanged(ctx, tx, `DELETE FROM core_reminder_returns WHERE job_id = ?`, recordID)
		return DefinitionReminderReturns, did, err
	}
	// reminder_seen.v1: the return's own tombstone removes the row. auto_done.v1: a row keeps its message for good, so
	// the Node's retention tombstone removes nothing.
	return "", false, nil
}

// MARK: - First upload and reset

// PrepareUserRecordInitialUpload is the one-time upload to a Node, run after the first pull.
//   - A core kind: the records the Node doesn't have, queued as changes and returned (ready). A record the pull
//     brought down, or its tombstone, is the Node's. A waiting delete stays queued. Returns and seen records are never
//     uploaded this way (returns are the Node's; a seen record goes through the outbox as it's made); nor are rule
//     statuses.
//   - A host kind: Swift decides what the Node lacks. The first call puts an initialUpload request in its inbox (not
//     ready); once the host has read past it (having queued its records with PutUserRecord), the next call is ready
//     with nothing more to send: the queued records go with the pending changes.
//
// Per membership (#76): a core kind sends only node's records; a host kind's request names node, and the host's answer
// goes to each record's own membership (PutHostUserRecordChange).
func (d *DB) PrepareUserRecordInitialUpload(ctx context.Context, node UserRecordNode, kind string) ([]UserRecordChange, bool, error) {
	var out []UserRecordChange
	ready := false
	err := d.Update(ctx, func(tx *sql.Tx) error {
		out, ready = nil, false
		if !IsCoreUserRecordKind(kind) {
			var delivered int64
			var marker sql.NullInt64
			switch err := tx.QueryRowContext(ctx, `SELECT delivered_through, initial_marker FROM core_user_record_kinds
                WHERE kind = ? AND host = 1`, kind).Scan(&delivered, &marker); {
			case errors.Is(err, sql.ErrNoRows):
				return ErrUnregisteredUserRecordKind
			case err != nil:
				return err
			case !marker.Valid:
				return appendHostEntries(ctx, tx, kind, []HostUserRecordEntry{{Entry: UserRecordEntryInitialUpload, NodeID: node.ID}}, nil)
			case delivered >= marker.Int64:
				ready = true
				out = []UserRecordChange{}
				_, err := tx.ExecContext(ctx, `UPDATE core_user_record_kinds SET initial_marker = NULL WHERE kind = ?`, kind)
				return err
			}
			return nil
		}
		ready = true
		local, err := localCoreRecords(ctx, tx, kind)
		if err != nil {
			return err
		}
		known := map[string]bool{}
		if err := eachRow(ctx, tx, `SELECT record_id FROM core_user_record_remote WHERE node_id = ? AND kind = ?`, []any{node.ID, kind}, func(rows *sql.Rows) error {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			known[id] = true
			return nil
		}); err != nil {
			return err
		}
		uploaded := map[string]bool{}
		for _, record := range local {
			if known[record.RecordID] {
				continue
			}
			owner, err := localRecordNode(ctx, tx, kind, record.RecordID, record.Payload)
			if err != nil {
				return err
			}
			if !node.owns(owner) {
				continue
			}
			if err := queueUserRecordChange(ctx, tx, kind, record.RecordID, "", owner, record.Payload); err != nil {
				return err
			}
			uploaded[record.RecordID] = true
		}
		pending, err := pendingUserRecordChanges(ctx, tx, node, kind)
		if err != nil {
			return err
		}
		out = []UserRecordChange{}
		for _, change := range pending {
			if uploaded[change.RecordID] {
				out = append(out, change)
			}
		}
		return nil
	})
	return out, ready, err
}

// localCoreRecords is every local record of a core kind, as it would be sent.
func localCoreRecords(ctx context.Context, tx *sql.Tx, kind string) ([]UserRecordChange, error) {
	var statement string
	switch kind {
	case rules.RecordKind:
		statement = `SELECT id, record_json FROM core_mail_rules ORDER BY id`
	case triage.SplitRecordKind:
		statement = `SELECT id, record_json FROM core_inbox_splits ORDER BY position, id`
	case triage.OverrideRecordKind:
		var out []UserRecordChange
		err := eachRow(ctx, tx, `SELECT address, target_split_id, updated_at FROM core_sender_split_overrides ORDER BY address`, nil,
			func(rows *sql.Rows) error {
				var address, target string
				var updated float64
				if err := rows.Scan(&address, &target, &updated); err != nil {
					return err
				}
				record, err := triage.EncodeOverrideRecord(address, target, updated)
				if err != nil {
					return err
				}
				out = append(out, UserRecordChange{RecordID: triage.OverrideRecordID(triage.NormalizedAddress(address)), Payload: record})
				return nil
			})
		return out, err
	default:
		return nil, nil
	}
	var out []UserRecordChange
	err := eachRow(ctx, tx, statement, nil, func(rows *sql.Rows) error {
		var id, record string
		if err := rows.Scan(&id, &record); err != nil {
			return err
		}
		out = append(out, UserRecordChange{RecordID: id, Payload: []byte(record)})
		return nil
	})
	return out, err
}

// ResetUserRecordRemoteState forgets node's side of kind (resetForNewNode): a core kind's revisions applied, which
// records it has and parked records (rule statuses: that Node's); a host kind hears a reset naming node through its
// inbox, its unread records from node go, and a first-upload request it hasn't answered is withdrawn. A host kind's
// remote rows stay: they name the membership of each record (hostRecordNode). Another Node's side, local records and
// their waiting changes stay.
func (d *DB) ResetUserRecordRemoteState(ctx context.Context, node UserRecordNode, kind string) error {
	return d.Update(ctx, func(tx *sql.Tx) error {
		if !IsCoreUserRecordKind(kind) {
			host, err := isHostKind(ctx, tx, kind)
			if err != nil || !host {
				return err
			}
			// Unread records and upload requests describe the old history. In particular an old upload request
			// must not queue local records before the replacement Node's first pull. Accepted operations still
			// need their acknowledgements delivered, so keep those entries before the reset.
			if _, err := tx.ExecContext(ctx, `DELETE FROM core_user_record_inbox WHERE kind = ? AND entry <> 'acknowledged'
                    AND (entry <> 'record' OR node_id IS NULL OR node_id = ?)`, kind, node.ID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE core_user_record_kinds SET initial_marker = NULL WHERE kind = ?`, kind); err != nil {
				return err
			}
			return appendHostEntries(ctx, tx, kind, []HostUserRecordEntry{{Entry: UserRecordEntryReset, NodeID: node.ID}}, nil)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM core_user_record_remote WHERE node_id = ? AND kind = ?`, node.ID, kind); err != nil {
			return err
		}
		if kind != rules.StatusRecordKind {
			return nil
		}
		did, err := execChanged(ctx, tx, `DELETE FROM core_mail_rule_status WHERE node_id = ?`, node.ID)
		if err != nil || !did {
			return err
		}
		_, err = logDefinitions(ctx, tx, map[string]bool{DefinitionMailRuleStatuses: true})
		return err
	})
}

// MARK: - Re-pull after an account comes back

// The core kinds an account's removal takes rows of (PurgeAccountMail): pulled again once an account is added.
var repullKindsAfterAccountRemoval = []string{rules.RecordKind, triage.ReminderReturnRecordKind, triage.ReminderSeenRecordKind,
	triage.AutoDoneRecordKind}

// forgetReminderReturnsOfAccount records the Node mailbox of an account being removed (forgetReminderReturns in the
// app DB): its parked returns go, as they hold subject and sender, and a later one is remembered without its text.
func forgetReminderReturnsOfAccount(o *OpTx, accountID string) error {
	var mailbox sql.NullString
	switch err := o.QueryRow(`SELECT logical_mailbox_id FROM account_mail_sources WHERE account_id = ?`, accountID).Scan(&mailbox); {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return err
	case !mailbox.Valid || mailbox.String == "":
		return nil
	}
	if _, err := o.Exec(`INSERT OR IGNORE INTO core_reminder_removed_mailboxes (logical_mailbox_id) VALUES (?)`, mailbox.String); err != nil {
		return err
	}
	_, err := o.Exec(`DELETE FROM core_user_record_remote WHERE kind = ? AND parked_payload IS NOT NULL
        AND CASE WHEN json_valid(CAST(parked_payload AS TEXT))
            THEN json_extract(CAST(parked_payload AS TEXT), '$.mailboxID') = ? ELSE 0 END`,
		triage.ReminderReturnRecordKind, mailbox.String)
	return err
}

// scheduleUserRecordRepull records, in the account-removal transaction, the accounts left (scheduleMailRuleRepull…,
// scheduleUserRecordRepullAfterAccountDeletion): once an account is added again, kinds are pulled again from the Node
// of the removed account's membership (#76; its Node-backed source's, else the personal membership's).
func scheduleUserRecordRepull(o *OpTx, removedAccount string, kinds []string) error {
	node, _, err := accountNode(o.Ctx, o.Tx, removedAccount)
	if err != nil {
		return err
	}
	rows, err := o.Query(`SELECT account_id FROM account_mail_sources WHERE account_id <> ? ORDER BY account_id`, removedAccount)
	if err != nil {
		return err
	}
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	for _, kind := range kinds {
		if _, err := o.Exec(`INSERT INTO core_user_record_repull (kind, node_id, account_ids_json) VALUES (?, ?, ?)
            ON CONFLICT(kind, node_id) DO UPDATE SET account_ids_json = excluded.account_ids_json`, kind, node, string(encoded)); err != nil {
			return err
		}
	}
	return nil
}

// TakeUserRecordRepullIfAccountAdded is true once per kind and Node when an account has been added since an
// account's records of it were removed: the kind then reads as inactive for one pass against node's Node, so the sync
// starts it over there and pulls it all again. node takes its own re-pulls, and the personal membership's (”) when
// it is the personal one.
func (d *DB) TakeUserRecordRepullIfAccountAdded(ctx context.Context, node UserRecordNode, kind string) (bool, error) {
	var recorded bool
	if err := d.queryRow(ctx, `SELECT EXISTS(SELECT 1 FROM core_user_record_repull WHERE kind = ? AND (node_id = ? OR (node_id = '' AND ?)))`,
		kind, node.ID, node.Personal).Scan(&recorded); err != nil || !recorded {
		return false, err
	}
	taken := false
	err := d.Update(ctx, func(tx *sql.Tx) error {
		taken = false
		var stored, rowNode string
		switch err := tx.QueryRowContext(ctx, `SELECT account_ids_json, node_id FROM core_user_record_repull
            WHERE kind = ? AND (node_id = ? OR (node_id = '' AND ?)) ORDER BY node_id = '' LIMIT 1`, kind, node.ID, node.Personal).Scan(&stored, &rowNode); {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return err
		}
		var before []string
		_ = json.Unmarshal([]byte(stored), &before)
		var now []string
		if err := eachRow(ctx, tx, `SELECT account_id FROM account_mail_sources ORDER BY account_id`, nil, func(rows *sql.Rows) error {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			now = append(now, id)
			return nil
		}); err != nil {
			return err
		}
		for _, id := range now {
			if !slices.Contains(before, id) {
				taken = true
				_, err := tx.ExecContext(ctx, `DELETE FROM core_user_record_repull WHERE kind = ? AND node_id = ?`, kind, rowNode)
				return err
			}
		}
		// Removing more accounts keeps the list current.
		if now == nil {
			now = []string{}
		}
		encoded, err := json.Marshal(now)
		if err != nil || string(encoded) == stored {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE core_user_record_repull SET account_ids_json = ? WHERE kind = ? AND node_id = ?`,
			string(encoded), kind, rowNode)
		return err
	})
	return taken, err
}

// MARK: - The host's inbox

// A core kind is never the host's, whatever an older build registered (mail_rule_apply.v1 was the host's before #82).
func isHostKind(ctx context.Context, tx *sql.Tx, kind string) (bool, error) {
	if IsCoreUserRecordKind(kind) {
		return false, nil
	}
	var host bool
	switch err := tx.QueryRowContext(ctx, `SELECT host FROM core_user_record_kinds WHERE kind = ?`, kind).Scan(&host); {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, err
	}
	return host, nil
}

// appendHostEntries adds entries to kind's inbox and logs userRecordsChanged; an initialUpload entry becomes the
// kind's pending request.
func appendHostEntries(ctx context.Context, tx *sql.Tx, kind string, entries []HostUserRecordEntry, operationIDsJSON []byte) error {
	for _, e := range entries {
		var ids any
		if e.Entry == UserRecordEntryAcknowledged {
			ids = string(operationIDsJSON)
		}
		var payload any
		if !e.Deleted && e.Payload != nil {
			payload = e.Payload
		}
		var recordID, revision, deleted any
		if e.Entry == UserRecordEntryRecord {
			recordID, revision, deleted = e.RecordID, e.Revision, e.Deleted
		}
		// The seq is past every one made and every one acknowledged: a schema bump carries delivered_through over but
		// starts sqlite_sequence again, and a seq at or below delivered_through would read as already answered.
		var node any
		if e.NodeID != "" {
			node = strings.ToLower(e.NodeID)
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO core_user_record_inbox (seq, kind, entry, record_id, revision, deleted, payload, operation_ids_json, node_id)
            VALUES (MAX(COALESCE((SELECT seq FROM sqlite_sequence WHERE name = 'core_user_record_inbox'), 0),
                        COALESCE((SELECT MAX(seq) FROM core_user_record_inbox), 0),
                        COALESCE((SELECT MAX(delivered_through) FROM core_user_record_kinds), 0)) + 1,
                    ?, ?, ?, ?, ?, ?, ?, ?)`, kind, e.Entry, recordID, revision, deleted, payload, ids, node)
		if err != nil {
			return err
		}
		if e.Entry == UserRecordEntryInitialUpload {
			seq, err := result.LastInsertId()
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE core_user_record_kinds SET initial_marker = ? WHERE kind = ?`, seq, kind); err != nil {
				return err
			}
		}
	}
	_, err := AppendChange(ctx, tx, ChangeUserRecordsChanged, []string{kind})
	return err
}

// HostUserRecordEntries are the host kinds' inbox entries not yet acknowledged, in order, at most limit (kinds empty:
// every host kind).
func (d *DB) HostUserRecordEntries(ctx context.Context, kinds []string, limit int) ([]HostUserRecordEntry, bool, error) {
	statement := `SELECT seq, kind, entry, record_id, revision, deleted, payload, operation_ids_json, node_id FROM core_user_record_inbox`
	var args []any
	if len(kinds) > 0 {
		b := &binder{}
		statement += ` WHERE kind IN (` + b.list(kinds) + `)`
		args = b.args
	}
	statement += ` ORDER BY seq LIMIT ?`
	args = append(args, limit+1)
	out := []HostUserRecordEntry{}
	err := eachRow(ctx, dbQueryer{d}, statement, args, func(rows *sql.Rows) error {
		var e HostUserRecordEntry
		var recordID, ids, node sql.NullString
		var revision sql.NullInt64
		var deleted sql.NullBool
		if err := rows.Scan(&e.Seq, &e.Kind, &e.Entry, &recordID, &revision, &deleted, &e.Payload, &ids, &node); err != nil {
			return err
		}
		e.RecordID, e.Revision, e.Deleted, e.NodeID = recordID.String, revision.Int64, deleted.Bool, node.String
		if ids.Valid {
			if err := json.Unmarshal([]byte(ids.String), &e.OperationIDs); err != nil {
				return err
			}
		}
		out = append(out, e)
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	more := len(out) > limit
	if more {
		out = out[:limit]
	}
	return out, more, nil
}

// AckHostUserRecordEntries: the host has handled kind's entries through seq. They are removed, and a first-upload
// request among them counts as answered. False when nothing was there to acknowledge.
func (d *DB) AckHostUserRecordEntries(ctx context.Context, kind string, through int64, retained ...[]string) (bool, error) {
	var did bool
	err := d.Update(ctx, func(tx *sql.Tx) error {
		host, err := isHostKind(ctx, tx, kind)
		if err != nil {
			return err
		}
		if !host {
			return ErrUnregisteredUserRecordKind
		}
		// Never past the last entry made: an acknowledgement can't answer a request that isn't there yet.
		var issued int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT seq FROM sqlite_sequence WHERE name = 'core_user_record_inbox'), 0)`).
			Scan(&issued); err != nil {
			return err
		}
		through = min(through, issued)
		// Reconcile before releasing the unread records, in the same transaction. An omitted snapshot keeps
		// the old API behaviour; an explicit empty snapshot drops every obsolete change of this kind. Replayed acks with no
		// unread entries do not reconcile again, so they cannot discard edits queued after the first ack.
		if len(retained) > 0 {
			args := []any{kind, kind, through}
			keep := ""
			if len(retained[0]) > 0 {
				keep = " AND operation_id NOT IN (" + strings.TrimRight(strings.Repeat("?,", len(retained[0])), ",") + ")"
				for _, id := range retained[0] {
					args = append(args, id)
				}
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM core_user_record_outbox WHERE kind = ? AND EXISTS
                (SELECT 1 FROM core_user_record_inbox WHERE kind = ? AND seq <= ?)`+keep, args...); err != nil {
				return err
			}
		}
		if did, err = execChanged(ctx, tx, `DELETE FROM core_user_record_inbox WHERE kind = ? AND seq <= ?`, kind, through); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE core_user_record_kinds SET delivered_through = ? WHERE kind = ? AND delivered_through < ?`,
			through, kind, through)
		return err
	})
	return did, err
}

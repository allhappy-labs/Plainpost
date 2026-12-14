package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
)

// The Node tables' reads the apps' UI, service and operation runtime make (P6-q; phase 6 plan decision 6): the
// Swift reads of SQLiteMailStore+NodeClientReads (P6-s moved them there), each answered as that Swift SQL answered.
// The router and mirror's own reads stay store-internal; these are the host-facing ones: the client's status, the
// mirror's message links, the intent journal's rows, the Node bulk jobs, the unresolved Node sends and the
// approved-send lookups.

// NodeAccountStatus is one Node-backed account's source and its journal counts (NodeClientStatus).
type NodeAccountStatus struct {
	AccountID                  string
	Mode                       string
	NodeID                     string
	Generation                 int64
	WaitingIntentCount         int64
	DeferredIntentCount        int64
	UnreportedSendOutcomeCount int64
}

// NodeMirrorPass is when an account's mirror last passed without a failure.
type NodeMirrorPass struct {
	AccountID       string
	LastSucceededAt float64
}

// NodeAccountStatuses is every Node-backed account, by account ID, with its journal counts: waiting (pending,
// dispatching, admitted or uncertain; the Swift supervisor's waitingIntentCount), deferred (pending, unrouted and
// deferred with a reason; pendingDirectDeferrals' rows, whatever the mode) and unreported send outcomes
// (unreportedSendOutcomes' rows, with no watermark). Credential pushes count in none.
func (d *DB) NodeAccountStatuses(ctx context.Context) ([]NodeAccountStatus, error) {
	rows, err := d.query(ctx, `SELECT s.account_id, s.mode, s.node_id, s.generation,
		(SELECT COUNT(*) FROM mail_intent_journal j WHERE j.account_id = s.account_id
			AND j.state IN ('pending', 'dispatching', 'admitted', 'uncertain') AND j.kind != 'credential_push'),
		(SELECT COUNT(*) FROM mail_intent_journal j WHERE j.account_id = s.account_id
			AND j.state = 'pending' AND j.route IS NULL AND j.kind != 'credential_push'
			AND j.deferral_count > 0 AND j.deferral_reason IS NOT NULL),
		(SELECT COUNT(*) FROM mail_intent_journal j WHERE j.account_id = s.account_id
			AND j.kind = 'send' AND j.reported = 0 AND j.state IN ('failed', 'unconfirmed', 'unconfirmed_after_removal'))
		FROM account_mail_sources s WHERE s.kind = 'node_backed' ORDER BY s.account_id`)
	if err != nil {
		return nil, fmt.Errorf("core store: node account status: %w", err)
	}
	defer rows.Close()
	out := []NodeAccountStatus{}
	for rows.Next() {
		var s NodeAccountStatus
		if err := rows.Scan(&s.AccountID, &s.Mode, &s.NodeID, &s.Generation, &s.WaitingIntentCount,
			&s.DeferredIntentCount, &s.UnreportedSendOutcomeCount); err != nil {
			return nil, fmt.Errorf("core store: node account status: %w", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: node account status: %w", err)
	}
	return out, nil
}

// NodeMirrorPasses is every account with a mirror bootstrap row whose Node passed, by account ID: Swift's
// nodeMirrorLastPassSucceededAt for each.
func (d *DB) NodeMirrorPasses(ctx context.Context) ([]NodeMirrorPass, error) {
	rows, err := d.query(ctx, `SELECT b.account_id, p.last_succeeded_at FROM node_mirror_account_bootstrap b
		JOIN node_mirror_pass_state p ON p.node_id = b.node_id ORDER BY b.account_id`)
	if err != nil {
		return nil, fmt.Errorf("core store: node mirror passes: %w", err)
	}
	defer rows.Close()
	out := []NodeMirrorPass{}
	for rows.Next() {
		var p NodeMirrorPass
		if err := rows.Scan(&p.AccountID, &p.LastSucceededAt); err != nil {
			return nil, fmt.Errorf("core store: node mirror passes: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: node mirror passes: %w", err)
	}
	return out, nil
}

// NodeMirrorPassOf is accountID's NodeMirrorPasses entry, if it has one (NodeClientStatus's mirrorPassOf).
func (d *DB) NodeMirrorPassOf(ctx context.Context, accountID string) ([]NodeMirrorPass, error) {
	var p NodeMirrorPass
	err := d.queryRow(ctx, `SELECT b.account_id, p.last_succeeded_at FROM node_mirror_account_bootstrap b
		JOIN node_mirror_pass_state p ON p.node_id = b.node_id WHERE b.account_id = ?`, accountID).Scan(&p.AccountID, &p.LastSucceededAt)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return []NodeMirrorPass{}, nil
	case err != nil:
		return nil, fmt.Errorf("core store: node mirror pass: %w", err)
	}
	return []NodeMirrorPass{p}, nil
}

// NodeMessageLink is one node_mirror_message_links row's keys.
type NodeMessageLink struct {
	AccountID     string
	NodeMessageID string
	MessageID     string
}

// NodeMessageLinksByNode is the links of those Node messages of accountID, by Node message ID (Swift's
// linkedMessageID, one key at a time).
func (d *DB) NodeMessageLinksByNode(ctx context.Context, accountID string, nodeMessageIDs []string) ([]NodeMessageLink, error) {
	ids := firstOccurrences(nodeMessageIDs)
	if len(ids) == 0 {
		return []NodeMessageLink{}, nil
	}
	b := &binder{}
	account := b.bind(accountID)
	return d.nodeMessageLinks(ctx, `SELECT account_id, node_message_id, message_id FROM node_mirror_message_links
		WHERE account_id = `+account+` AND node_message_id IN (`+b.list(ids)+`) ORDER BY node_message_id`, b.args...)
}

// NodeMessageLinksByMessage is, for each linked local message, its lowest Node message ID (Swift's
// nodeMessageID(for:) and nodeMessageIDs(for:)), with that link's account, by message ID.
func (d *DB) NodeMessageLinksByMessage(ctx context.Context, messageIDs []string) ([]NodeMessageLink, error) {
	ids := firstOccurrences(messageIDs)
	if len(ids) == 0 {
		return []NodeMessageLink{}, nil
	}
	b := &binder{}
	// SQLite's bare-column rule: with MIN(), account_id is the minimum row's.
	return d.nodeMessageLinks(ctx, `SELECT account_id, MIN(node_message_id), message_id FROM node_mirror_message_links
		WHERE message_id IN (`+b.list(ids)+`) GROUP BY message_id ORDER BY message_id`, b.args...)
}

// NodeMessageLinkPage is accountID's links with a Node message ID after after, bytewise, at most limit (Swift's
// mirroredNodeMessageIDs).
func (d *DB) NodeMessageLinkPage(ctx context.Context, accountID, after string, limit int) ([]NodeMessageLink, error) {
	if limit <= 0 {
		return []NodeMessageLink{}, nil
	}
	return d.nodeMessageLinks(ctx, `SELECT account_id, node_message_id, message_id FROM node_mirror_message_links
		WHERE account_id = ? AND node_message_id > ? ORDER BY node_message_id LIMIT ?`, accountID, after, limit)
}

func (d *DB) nodeMessageLinks(ctx context.Context, query string, args ...any) ([]NodeMessageLink, error) {
	rows, err := d.query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("core store: node message links: %w", err)
	}
	defer rows.Close()
	out := []NodeMessageLink{}
	for rows.Next() {
		var l NodeMessageLink
		if err := rows.Scan(&l.AccountID, &l.NodeMessageID, &l.MessageID); err != nil {
			return nil, fmt.Errorf("core store: node message links: %w", err)
		}
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: node message links: %w", err)
	}
	return out, nil
}

// MailIntentsByOperation is the journaled ones of operationIDs, by operation ID (Swift's mailIntent(operationID:)).
func (d *DB) MailIntentsByOperation(ctx context.Context, operationIDs []string) ([]MailIntentRecord, error) {
	ids := firstOccurrences(operationIDs)
	if len(ids) == 0 {
		return []MailIntentRecord{}, nil
	}
	b := &binder{}
	return d.mailIntents(ctx, `WHERE operation_id IN (`+b.list(ids)+`) ORDER BY operation_id`, b.args...)
}

// MailIntentsWaitingForNode is the Node-routed admitted or uncertain intents on messageIDs, by message then
// operation ID: the rows Swift's mailIntentsWaitingForNode reads the messages of.
func (d *DB) MailIntentsWaitingForNode(ctx context.Context, messageIDs []string) ([]MailIntentRecord, error) {
	ids := firstOccurrences(messageIDs)
	if len(ids) == 0 {
		return []MailIntentRecord{}, nil
	}
	b := &binder{}
	return d.mailIntents(ctx, `WHERE message_id IN (`+b.list(ids)+`) AND route = 'node'
		AND state IN ('admitted', 'uncertain') ORDER BY message_id, operation_id`, b.args...)
}

// UnreportedSendOutcomes is Swift's unreportedSendOutcomes: sends that ended failed, unconfirmed or
// unconfirmed_after_removal, not reported, after the watermark (after, afterOperationID), oldest first, at most
// limit. The row-value watermark is one range over mail_intent_journal_unreported_send_outcome (partial, on
// updated_at): the plan walks it from the watermark and sorts only the sends sharing an updated_at by operation ID
// (USE TEMP B-TREE FOR LAST TERM OF ORDER BY), so a page stops after limit rows. (The OR form it replaced was a
// MULTI-INDEX OR that sorted every unreported send.)
func (d *DB) UnreportedSendOutcomes(ctx context.Context, after float64, afterOperationID string, limit int) ([]MailIntentRecord, error) {
	if limit <= 0 {
		return []MailIntentRecord{}, nil
	}
	return d.mailIntents(ctx, `WHERE kind = 'send' AND reported = 0
		AND state IN ('failed', 'unconfirmed', 'unconfirmed_after_removal')
		AND (updated_at, operation_id) > (?, ?)
		ORDER BY updated_at, operation_id LIMIT ?`, after, afterOperationID, limit)
}

// LatestSendIntents is accountID's newest send per draft (by created_at, then operation ID), by draft ID: Swift's
// latestSendIntents, which keeps the last of each draft's sends in that order.
func (d *DB) LatestSendIntents(ctx context.Context, accountID string) ([]MailIntentRecord, error) {
	all, err := d.mailIntents(ctx, `WHERE kind = 'send' AND account_id = ? AND draft_id IS NOT NULL
		ORDER BY created_at, operation_id`, accountID)
	if err != nil {
		return nil, err
	}
	latest := map[string]int{}
	var drafts []string
	for i, r := range all {
		if _, seen := latest[*r.DraftID]; !seen {
			drafts = append(drafts, *r.DraftID)
		}
		latest[*r.DraftID] = i
	}
	sort.Strings(drafts) // bytewise, as SQLite BINARY orders
	out := make([]MailIntentRecord, len(drafts))
	for i, draft := range drafts {
		out[i] = all[latest[draft]]
	}
	return out, nil
}

// SendIntentsIn is Swift's sendIntents(states:updatedAfter:): sends in states written after updatedAfter, oldest
// first.
func (d *DB) SendIntentsIn(ctx context.Context, states []string, updatedAfter float64) ([]MailIntentRecord, error) {
	values := firstOccurrences(states)
	if len(values) == 0 {
		return []MailIntentRecord{}, nil
	}
	b := &binder{}
	list := b.list(values)
	return d.mailIntents(ctx, `WHERE kind = 'send' AND state IN (`+list+`) AND updated_at > `+b.bind(updatedAfter)+`
		ORDER BY updated_at, operation_id`, b.args...)
}

// DeferredInFallback is the rows Swift's pendingDirectDeferrals reads: the pending, unrouted intents deferred with
// a reason of Node-backed accounts in fallback, credential pushes aside, newest first. The host keeps each
// account's first and names it (accounts is the app DB's).
func (d *DB) DeferredInFallback(ctx context.Context) ([]MailIntentRecord, error) {
	return d.mailIntents(ctx, `WHERE state = 'pending' AND route IS NULL AND kind != 'credential_push'
		AND deferral_count > 0 AND deferral_reason IS NOT NULL
		AND account_id IN (SELECT account_id FROM account_mail_sources WHERE kind = 'node_backed' AND mode = 'fallback')
		ORDER BY updated_at DESC, operation_id DESC`)
}

func (d *DB) mailIntents(ctx context.Context, where string, args ...any) ([]MailIntentRecord, error) {
	rows, err := d.query(ctx, `SELECT `+mailIntentColumns+` FROM mail_intent_journal `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("core store: mail intents: %w", err)
	}
	defer rows.Close()
	out := []MailIntentRecord{}
	for rows.Next() {
		r, err := scanMailIntent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: mail intents: %w", err)
	}
	return out, nil
}

// NodeBulkJob is one node_bulk_jobs row with its node_bulk_hidden rows.
type NodeBulkJob struct {
	JobID       string
	AccountID   string
	MailboxPath string
	Payload     []byte
	DueAt       float64
	CreatedAt   float64
	Scheduled   bool
	Rows        []NodeBulkRow
}

// NodeBulkRow is one hidden row of a job.
type NodeBulkRow struct {
	MessageID       string
	ConversationKey string
}

// PendingNodeBulkJobs is Swift's pendingNodeBulkJobs: every job not settled, oldest first, each with its rows in
// the order they were hidden.
func (d *DB) PendingNodeBulkJobs(ctx context.Context) ([]NodeBulkJob, error) {
	jobs, err := d.nodeBulkJobs(ctx, `ORDER BY created_at, job_id`)
	if err != nil {
		return nil, err
	}
	if len(jobs) == 0 {
		return jobs, nil
	}
	rows, err := d.query(ctx, `SELECT job_id, message_id, conversation_key FROM node_bulk_hidden ORDER BY rowid`)
	if err != nil {
		return nil, fmt.Errorf("core store: node bulk jobs: %w", err)
	}
	defer rows.Close()
	byJob := make(map[string]int, len(jobs))
	for i, job := range jobs {
		byJob[job.JobID] = i
	}
	for rows.Next() {
		var jobID string
		var row NodeBulkRow
		if err := rows.Scan(&jobID, &row.MessageID, &row.ConversationKey); err != nil {
			return nil, fmt.Errorf("core store: node bulk jobs: %w", err)
		}
		if i, ok := byJob[jobID]; ok {
			jobs[i].Rows = append(jobs[i].Rows, row)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: node bulk jobs: %w", err)
	}
	return jobs, nil
}

// NodeBulkJobStillInMailbox is the job, if recorded, with only its rows still in its mailbox (Swift's
// rowsStillInMailbox): a live message with a membership in the job's path, or with none and that path as its own,
// compared case-insensitively; in the order they were hidden.
func (d *DB) NodeBulkJobStillInMailbox(ctx context.Context, jobID string) ([]NodeBulkJob, error) {
	jobs, err := d.nodeBulkJobs(ctx, `WHERE job_id = ?`, jobID)
	if err != nil || len(jobs) == 0 {
		return jobs, err
	}
	path := jobs[0].MailboxPath
	rows, err := d.query(ctx, `SELECT h.message_id, h.conversation_key FROM node_bulk_hidden h
		JOIN messages m ON m.id = h.message_id AND `+liveRow("m")+`
		WHERE h.job_id = ? AND (
			EXISTS (SELECT 1 FROM mailbox_messages mm WHERE mm.message_id = m.id AND mm.mailbox_path = ? COLLATE NOCASE)
			OR (NOT EXISTS (SELECT 1 FROM mailbox_messages mm WHERE mm.message_id = m.id)
				AND m.mailbox_path = ? COLLATE NOCASE)
		)
		ORDER BY h.rowid`, jobID, path, path)
	if err != nil {
		return nil, fmt.Errorf("core store: node bulk jobs: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var row NodeBulkRow
		if err := rows.Scan(&row.MessageID, &row.ConversationKey); err != nil {
			return nil, fmt.Errorf("core store: node bulk jobs: %w", err)
		}
		jobs[0].Rows = append(jobs[0].Rows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: node bulk jobs: %w", err)
	}
	return jobs, nil
}

func (d *DB) nodeBulkJobs(ctx context.Context, tail string, args ...any) ([]NodeBulkJob, error) {
	rows, err := d.query(ctx, `SELECT job_id, account_id, mailbox_path, payload, due_at, created_at, scheduled
		FROM node_bulk_jobs `+tail, args...)
	if err != nil {
		return nil, fmt.Errorf("core store: node bulk jobs: %w", err)
	}
	defer rows.Close()
	out := []NodeBulkJob{}
	for rows.Next() {
		var job NodeBulkJob
		if err := rows.Scan(&job.JobID, &job.AccountID, &job.MailboxPath, &job.Payload, &job.DueAt, &job.CreatedAt,
			&job.Scheduled); err != nil {
			return nil, fmt.Errorf("core store: node bulk jobs: %w", err)
		}
		job.Rows = []NodeBulkRow{}
		out = append(out, job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: node bulk jobs: %w", err)
	}
	return out, nil
}

// NodeSendIntentRow is one unresolved node_send_intents row as stored.
type NodeSendIntentRow struct {
	IdempotencyKey           string
	CanonicalOperation       []byte // nil: a legacy hash-only reservation
	CanonicalOperationSHA256 []byte
	State                    string
	SourceGeneration         int64
	CreatedAt                float64
}

// UnresolvedNodeSends is accountID's Node send intents in reserved, pending or uncertain, oldest first (Swift's
// unresolvedNodeSends reads; it checks each operation against its hash).
func (d *DB) UnresolvedNodeSends(ctx context.Context, accountID string) ([]NodeSendIntentRow, error) {
	rows, err := d.query(ctx, `SELECT idempotency_key, canonical_operation, canonical_operation_sha256, state,
		source_generation, created_at FROM node_send_intents
		WHERE account_id = ? AND state IN ('reserved', 'pending', 'uncertain')
		ORDER BY created_at, idempotency_key`, accountID)
	if err != nil {
		return nil, fmt.Errorf("core store: node send intents: %w", err)
	}
	defer rows.Close()
	out := []NodeSendIntentRow{}
	for rows.Next() {
		var r NodeSendIntentRow
		if err := rows.Scan(&r.IdempotencyKey, &r.CanonicalOperation, &r.CanonicalOperationSHA256, &r.State,
			&r.SourceGeneration, &r.CreatedAt); err != nil {
			return nil, fmt.Errorf("core store: node send intents: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: node send intents: %w", err)
	}
	return out, nil
}

// SendRequestIDsByDeliveryOperation is the send request routed under operationID, at most one (Swift's
// sendRequestID(deliveryOperationID:)).
func (d *DB) SendRequestIDsByDeliveryOperation(ctx context.Context, operationID string) ([]string, error) {
	return d.sendRequestIDs(ctx, `WHERE json_extract(payload_json, '$.deliveryOperationID') = ? LIMIT 1`, operationID)
}

// SendRequestIDsByStatus is the send requests in status, by ID (Swift's sendRequestIDs(status:)).
func (d *DB) SendRequestIDsByStatus(ctx context.Context, status string) ([]string, error) {
	return d.sendRequestIDs(ctx, `WHERE json_extract(payload_json, '$.status') = ? ORDER BY id`, status)
}

func (d *DB) sendRequestIDs(ctx context.Context, tail string, args ...any) ([]string, error) {
	rows, err := d.query(ctx, `SELECT id FROM send_requests `+tail, args...)
	if err != nil {
		return nil, fmt.Errorf("core store: send request ids: %w", err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("core store: send request ids: %w", err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: send request ids: %w", err)
	}
	return out, nil
}

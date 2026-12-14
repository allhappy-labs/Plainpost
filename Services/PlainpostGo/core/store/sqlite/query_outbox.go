package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"golang.org/x/text/unicode/norm"
)

// The outbox and ownership reads (P5-r4): drafts, send requests, Direct send intents, the facts audit, operation and
// artifact ownership and the change log's follow-ups decide by, and what account deletion's plan reads. Each is the
// port of the Swift store's query (Tests/PlainpostDBTests/CoreOutboxQueryFixtureTests.swift `requestCases` holds the
// SQL Swift ran); the Swift logic composes the facts. The row types mirror core-api-v1's (field for field, the same
// JSON names), so core/ffi converts them and query_outbox_test.go compares their JSON with the Swift capture.

// OutboxRow is a stored draft or send request: its payload as stored, in whichever encoding wrote it. A draft names
// its revision (drafts.revision, read in the payload's row, #77); a send request has none.
type OutboxRow struct {
	ID                 string   `json:"id"`
	PayloadJSON        string   `json:"payloadJSON"`
	OwnerAccountID     *string  `json:"ownerAccountID,omitempty"`
	OwnershipKind      string   `json:"ownershipKind"`
	AnsweredMessageIDs []string `json:"answeredMessageIDs,omitzero"`
	Revision           *int64   `json:"revision,omitempty"`
}

// DraftScope is Swift `drafts(requiredIDPrefix:requiredCreatorID:accountID:limit:)`'s arguments.
type DraftScope struct {
	IDPrefix  string
	CreatedBy string
	AccountID string
	Limit     int
}

// ReplyDraftThread is a saved reply draft and the thread it answers.
type ReplyDraftThread struct {
	DraftID  string `json:"draftID"`
	ThreadID string `json:"threadID"`
}

// DirectSendIntentRow is a stored Direct send intent.
type DirectSendIntentRow struct {
	DraftID          string  `json:"draftID"`
	ContentHash      string  `json:"contentHash"`
	AccountID        string  `json:"accountID"`
	SourceGeneration *int64  `json:"sourceGeneration,omitempty"`
	State            string  `json:"state"`
	UpdatedAt        float64 `json:"updatedAt"`
}

// MessageMembership is one copy of a message in an account's mailbox.
type MessageMembership struct {
	AccountID   string `json:"accountID"`
	MailboxPath string `json:"mailboxPath"`
	UIDValidity int64  `json:"uidValidity"`
	UID         int64  `json:"uid"`
}

// MessageOwner is what ownership decides a message by: its accounts (its own, its thread's, its copies').
type MessageOwner struct {
	ID              string              `json:"id"`
	AccountID       *string             `json:"accountID,omitempty"`
	ThreadID        *string             `json:"threadID,omitempty"`
	ThreadAccountID *string             `json:"threadAccountID,omitempty"`
	MailboxPath     string              `json:"mailboxPath"`
	Subject         string              `json:"subject"`
	RfcMessageID    *string             `json:"rfcMessageID,omitempty"`
	SentAt          *float64            `json:"sentAt,omitempty"`
	IsDeleted       bool                `json:"isDeleted"`
	Memberships     []MessageMembership `json:"memberships"`
}

// ThreadOwner is a stored thread's account.
type ThreadOwner struct {
	ID        string `json:"id"`
	AccountID string `json:"accountID"`
}

// LabelOwner is a stored label's scope.
type LabelOwner struct {
	ID             string  `json:"id"`
	ScopeAccountID *string `json:"scopeAccountID,omitempty"`
}

// ConversationQuery is a conversation key, and optionally the account asking about it.
type ConversationQuery struct {
	Key       string
	AccountID *string
}

// ConversationOwners answers a ConversationQuery.
type ConversationOwners struct {
	Key                 string   `json:"key"`
	AccountID           *string  `json:"accountID,omitempty"`
	Owners              []string `json:"owners"`
	Exists              bool     `json:"exists"`
	NewestLiveMessageID *string  `json:"newestLiveMessageID,omitempty"`
}

// MessageOwnersQuery is the MessageOwners request's lists.
type MessageOwnersQuery struct {
	MessageIDs    []string
	ThreadIDs     []string
	LabelIDs      []string
	Conversations []ConversationQuery
}

// MessageOwners answers a MessageOwnersQuery.
type MessageOwners struct {
	Messages      []MessageOwner       `json:"messages"`
	Threads       []ThreadOwner        `json:"threads"`
	Labels        []LabelOwner         `json:"labels"`
	Conversations []ConversationOwners `json:"conversations"`
}

// DescriptorIssue is whether a table holds an ambiguous or an invalid ownership descriptor.
type DescriptorIssue struct {
	Table     string `json:"table"`
	Ambiguous bool   `json:"ambiguous"`
	Invalid   bool   `json:"invalid"`
}

// MailboxPathRow is a mailbox's id and path.
type MailboxPathRow struct {
	ID   string `json:"id"`
	Path string `json:"path"`
}

// RetainedMailboxes are another account's mailboxes.
type RetainedMailboxes struct {
	AccountID string           `json:"accountID"`
	Mailboxes []MailboxPathRow `json:"mailboxes"`
}

// RuleRunItemRow is a stored rule run item.
type RuleRunItemRow struct {
	RunID          string  `json:"runID"`
	Ordinal        int64   `json:"ordinal"`
	MessageID      string  `json:"messageID"`
	AccountID      string  `json:"accountID"`
	ActionsJSON    string  `json:"actionsJSON"`
	JobIDsJSON     string  `json:"jobIDsJSON"`
	State          string  `json:"state"`
	ErrorMessage   *string `json:"errorMessage,omitempty"`
	OwnerAccountID *string `json:"ownerAccountID,omitempty"`
	OwnershipKind  string  `json:"ownershipKind"`
}

// AccountDeletionFacts is what LocalAccountDeletion.makePlan reads of the core.
type AccountDeletionFacts struct {
	DescriptorIssues  []DescriptorIssue   `json:"descriptorIssues"`
	MailboxIDs        []string            `json:"mailboxIDs"`
	ThreadIDs         []string            `json:"threadIDs"`
	LabelIDs          []string            `json:"labelIDs"`
	Drafts            []OutboxRow         `json:"drafts"`
	SendRequests      []OutboxRow         `json:"sendRequests"`
	OrphanMembership  bool                `json:"orphanMembership"`
	Messages          []MessageOwner      `json:"messages"`
	RetainedMailboxes []RetainedMailboxes `json:"retainedMailboxes"`
	RuleRunItems      []RuleRunItemRow    `json:"ruleRunItems"`
}

// outboxQuerier is a connection or a read transaction.
type outboxQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// tracedTx reports each statement of a read transaction to the store's test trace.
type tracedTx struct {
	tx    *sql.Tx
	trace func(query string, args []any)
}

func (q tracedTx) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if q.trace != nil {
		q.trace(query, args)
	}
	return q.tx.QueryContext(ctx, query, args...)
}

func (q tracedTx) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if q.trace != nil {
		q.trace(query, args)
	}
	return q.tx.QueryRowContext(ctx, query, args...)
}

// dbQuerier is the store's pool, traced.
type dbQuerier struct{ d *DB }

func (q dbQuerier) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return q.d.query(ctx, query, args...)
}

func (q dbQuerier) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return q.d.queryRow(ctx, query, args...)
}

// readTx runs fn in one read transaction, so its statements see one snapshot.
func (d *DB) readTx(ctx context.Context, fn func(q outboxQuerier) error) error {
	tx, err := d.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tracedTx{tx: tx, trace: d.trace}); err != nil {
		return err
	}
	return tx.Commit()
}

// collect runs statement and scans each row with scan.
func collect[T any](ctx context.Context, q outboxQuerier, statement string, args []any, scan func(*sql.Rows) (T, error)) ([]T, error) {
	rows, err := q.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func scanString(rows *sql.Rows) (string, error) {
	var s string
	err := rows.Scan(&s)
	return s, err
}

const outboxColumns = "id, payload_json, owner_account_id, ownership_kind"

// draftColumns is outboxColumns and the draft's revision (scanDraftRow).
const draftColumns = outboxColumns + ", revision"

func scanOutboxRow(rows *sql.Rows) (OutboxRow, error) {
	var r OutboxRow
	var owner sql.NullString
	err := rows.Scan(&r.ID, &r.PayloadJSON, &owner, &r.OwnershipKind)
	r.OwnerAccountID = nullString(owner)
	return r, err
}

func scanDraftRow(rows *sql.Rows) (OutboxRow, error) {
	var r OutboxRow
	var owner sql.NullString
	var revision int64
	err := rows.Scan(&r.ID, &r.PayloadJSON, &owner, &r.OwnershipKind, &revision)
	r.OwnerAccountID = nullString(owner)
	r.Revision = &revision
	return r, err
}

// outboxScan is a table's columns and row reader: a draft's carry its revision.
func outboxScan(table string) (string, func(*sql.Rows) (OutboxRow, error)) {
	if table == "drafts" {
		return draftColumns, scanDraftRow
	}
	return outboxColumns, scanOutboxRow
}

// outboxByIDs is table's rows of ids (each once), by id.
func outboxByIDs(ctx context.Context, q outboxQuerier, table string, ids []string) ([]OutboxRow, error) {
	out := []OutboxRow{}
	ids = firstOccurrences(ids)
	columns, scan := outboxScan(table)
	for start := 0; start < len(ids); start += splitIDChunk {
		b := &binder{}
		chunk := ids[start:min(start+splitIDChunk, len(ids))]
		rows, err := collect(ctx, q, `SELECT `+columns+` FROM `+table+` WHERE id IN (`+b.list(chunk)+`)`, b.args, scan)
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
	}
	slices.SortFunc(out, func(a, b OutboxRow) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

// outboxOwnedBy is table's rows an account owns, by id (LocalAccountDeletion's ownedDraftIDs, ownedSendRequestIDs).
func outboxOwnedBy(ctx context.Context, q outboxQuerier, table, account string) ([]OutboxRow, error) {
	columns, scan := outboxScan(table)
	return collect(ctx, q, `SELECT `+columns+` FROM `+table+`
            WHERE ownership_kind = 'account' AND owner_account_id = ?1 ORDER BY id`, []any{account}, scan)
}

// sourceThreadSQL is a payload's sourceThreadID in either encoding (a bare string, or {"rawValue": …}).
const sourceThreadSQL = "COALESCE(json_extract(%[1]s, '$.sourceThreadID.rawValue'), json_extract(%[1]s, '$.sourceThreadID'))"

// payloadAccountSQL is a payload's accountID in either encoding.
const payloadAccountSQL = "COALESCE(json_extract(%[1]s, '$.accountID.rawValue'), json_extract(%[1]s, '$.accountID'))"

// DraftsByID is Swift `readDraft` for each of ids: those stored, by id. With answers, each names the messages of its
// owner account it answers (clearAutoDraftsAnsweredBy's): those in its sourceThreadID's thread or whose Message-ID
// is its inReplyTo, by id; none for a background AI draft (drf_ai_) or one with no owner account.
func (d *DB) DraftsByID(ctx context.Context, ids []string, answers bool) ([]OutboxRow, error) {
	var out []OutboxRow
	err := d.readTx(ctx, func(q outboxQuerier) error {
		var err error
		if out, err = outboxByIDs(ctx, q, "drafts", ids); err != nil || !answers {
			return err
		}
		// Swift's OR of the two (thread, or Message-ID) read the owner account's every message for each draft (R5:
		// 13 s for 100 drafts over 100k); each arm of the UNION is an index lookup (messages_thread_id,
		// messages_account_rfc_message_id), and UNION keeps each message once, as the OR did.
		statement := `SELECT m.id FROM drafts d JOIN messages m ON m.thread_id = ` + fmt.Sprintf(sourceThreadSQL, "d.payload_json") + `
                AND m.account_id = d.owner_account_id
            WHERE d.id = ?1 AND substr(d.id, 1, 7) <> 'drf_ai_' AND ` + visible("m") + `
            UNION
            SELECT m.id FROM drafts d JOIN messages m ON m.account_id = d.owner_account_id
                AND m.rfc_message_id = json_extract(d.payload_json, '$.inReplyTo')
            WHERE d.id = ?1 AND substr(d.id, 1, 7) <> 'drf_ai_' AND ` + visible("m") + `
            ORDER BY 1`
		for i := range out {
			if out[i].AnsweredMessageIDs, err = collect(ctx, q, statement, []any{out[i].ID}, scanString); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("core store: drafts: %w", err)
	}
	return out, nil
}

// DraftsInScope is Swift `drafts(requiredIDPrefix:requiredCreatorID:accountID:limit:)`: the drafts whose id starts
// with the prefix (bytewise), whose payload's createdBy and accountID match, by id, at most limit.
func (d *DB) DraftsInScope(ctx context.Context, s DraftScope) ([]OutboxRow, error) {
	out, err := collect(ctx, dbQuerier{d}, `SELECT `+draftColumns+` FROM drafts
            WHERE substr(id, 1, ?1) = ?2
              AND json_extract(payload_json, '$.createdBy') = ?3
              AND `+fmt.Sprintf(payloadAccountSQL, "payload_json")+` = ?4
            ORDER BY id LIMIT ?5`,
		[]any{len(s.IDPrefix), s.IDPrefix, s.CreatedBy, s.AccountID, s.Limit}, scanDraftRow)
	if err != nil {
		return nil, fmt.Errorf("core store: drafts: %w", err)
	}
	return out, nil
}

// DraftsOwnedBy is the drafts an account owns, by id.
func (d *DB) DraftsOwnedBy(ctx context.Context, account string) ([]OutboxRow, error) {
	out, err := outboxOwnedBy(ctx, dbQuerier{d}, "drafts", account)
	if err != nil {
		return nil, fmt.Errorf("core store: drafts: %w", err)
	}
	return out, nil
}

// ReplyDraftThreads is Swift `replyDraftThreads(requiredIDPrefix:requiredCreatorID:)`, by draft id: the saved
// drafts of the prefix and creator not held for Send Later that answer a thread, with that thread: the payload's
// sourceThreadID, else the id of the message of its own account whose Message-ID is its inReplyTo.
func (d *DB) ReplyDraftThreads(ctx context.Context, idPrefix, createdBy string) ([]ReplyDraftThread, error) {
	out, err := collect(ctx, dbQuerier{d}, `SELECT id, COALESCE(
                json_extract(payload_json, '$.sourceThreadID.rawValue'),
                json_extract(payload_json, '$.sourceThreadID'),
                (SELECT m.id FROM messages m
                 WHERE m.rfc_message_id = json_extract(payload_json, '$.inReplyTo')
                   AND m.account_id = `+fmt.Sprintf(payloadAccountSQL, "payload_json")+` AND `+visible("m")+`
                 LIMIT 1)
            ) AS thread_id
            FROM drafts
            WHERE substr(id, 1, ?1) = ?2
              AND json_extract(payload_json, '$.createdBy') = ?3
              AND json_extract(payload_json, '$.scheduledSendAt') IS NULL
              AND thread_id IS NOT NULL
            ORDER BY id`, []any{len(idPrefix), idPrefix, createdBy},
		func(rows *sql.Rows) (ReplyDraftThread, error) {
			var r ReplyDraftThread
			err := rows.Scan(&r.DraftID, &r.ThreadID)
			return r, err
		})
	if err != nil {
		return nil, fmt.Errorf("core store: reply draft threads: %w", err)
	}
	return out, nil
}

// SendRequestsByID is Swift `readSendRequest` for each of ids: those stored, by id.
func (d *DB) SendRequestsByID(ctx context.Context, ids []string) ([]OutboxRow, error) {
	out, err := outboxByIDs(ctx, dbQuerier{d}, "send_requests", ids)
	if err != nil {
		return nil, fmt.Errorf("core store: send requests: %w", err)
	}
	return out, nil
}

// SendRequestsOwnedBy is the send requests an account owns, by id.
func (d *DB) SendRequestsOwnedBy(ctx context.Context, account string) ([]OutboxRow, error) {
	out, err := outboxOwnedBy(ctx, dbQuerier{d}, "send_requests", account)
	if err != nil {
		return nil, fmt.Errorf("core store: send requests: %w", err)
	}
	return out, nil
}

// AllSendRequests is every stored send request, by id (the approval queue's source).
func (d *DB) AllSendRequests(ctx context.Context) ([]OutboxRow, error) {
	out, err := collect(ctx, dbQuerier{d}, `SELECT `+outboxColumns+` FROM send_requests ORDER BY id`, nil, scanOutboxRow)
	if err != nil {
		return nil, fmt.Errorf("core store: send requests: %w", err)
	}
	return out, nil
}

const intentColumns = "draft_id, content_hash, account_id, source_generation, state, updated_at"

func scanIntent(rows *sql.Rows) (DirectSendIntentRow, error) {
	var r DirectSendIntentRow
	var generation sql.NullInt64
	err := rows.Scan(&r.DraftID, &r.ContentHash, &r.AccountID, &generation, &r.State, &r.UpdatedAt)
	if generation.Valid {
		r.SourceGeneration = &generation.Int64
	}
	return r, err
}

// DirectSendIntent is Swift `directSendIntent(draftID:contentHash:)`: that revision's intent, if stored (at most one).
func (d *DB) DirectSendIntent(ctx context.Context, draftID, contentHash string) ([]DirectSendIntentRow, error) {
	out, err := collect(ctx, dbQuerier{d}, `SELECT `+intentColumns+` FROM direct_send_intents
            WHERE draft_id = ?1 AND content_hash = ?2`, []any{draftID, contentHash}, scanIntent)
	if err != nil {
		return nil, fmt.Errorf("core store: direct send intents: %w", err)
	}
	return out, nil
}

// UnsettledDirectSendIntents is Swift `uncertainDirectSendIntents(accountID:)`: the account's intents still
// submitting or uncertain, by draft id and hash.
func (d *DB) UnsettledDirectSendIntents(ctx context.Context, account string) ([]DirectSendIntentRow, error) {
	out, err := collect(ctx, dbQuerier{d}, `SELECT `+intentColumns+` FROM direct_send_intents
            WHERE account_id = ?1 AND state IN ('submitting', 'uncertain') ORDER BY draft_id, content_hash`,
		[]any{account}, scanIntent)
	if err != nil {
		return nil, fmt.Errorf("core store: direct send intents: %w", err)
	}
	return out, nil
}

// messageOwnersWhere is the messages matching where (a condition on m, its arguments numbered by b), by id, each
// with its thread's account and its memberships (by account, path bytewise, UID validity, UID). memberWhere is the
// same set as a condition on mm.message_id.
func messageOwnersWhere(ctx context.Context, q outboxQuerier, b *binder, where, memberWhere string) ([]MessageOwner, error) {
	messages, err := collect(ctx, q, `SELECT m.id, m.account_id, m.thread_id,
                (SELECT t.account_id FROM threads t WHERE t.id = m.thread_id) AS thread_account_id,
                m.mailbox_path, m.subject, m.rfc_message_id, m.sent_at, m.is_deleted
            FROM messages m WHERE `+where+` AND `+visible("m")+` ORDER BY m.id`, b.args, func(rows *sql.Rows) (MessageOwner, error) {
		var m MessageOwner
		var account, thread, threadAccount, rfc sql.NullString
		var sent sql.NullFloat64
		err := rows.Scan(&m.ID, &account, &thread, &threadAccount, &m.MailboxPath, &m.Subject, &rfc, &sent, &m.IsDeleted)
		m.AccountID, m.ThreadID, m.ThreadAccountID, m.RfcMessageID = nullString(account), nullString(thread),
			nullString(threadAccount), nullString(rfc)
		m.SentAt = nullFloat(sent)
		m.Memberships = []MessageMembership{}
		return m, err
	})
	if err != nil || len(messages) == 0 {
		return messages, err
	}
	index := make(map[string]int, len(messages))
	for i, m := range messages {
		index[m.ID] = i
	}
	rows, err := q.QueryContext(ctx, `SELECT mm.message_id, mm.account_id, mm.mailbox_path, mm.uid_validity, mm.uid
            FROM mailbox_messages mm WHERE `+memberWhere+` AND `+visible("mm")+`
            ORDER BY mm.message_id, mm.account_id, mm.mailbox_path COLLATE BINARY, mm.uid_validity, mm.uid`, b.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var m MessageMembership
		if err := rows.Scan(&id, &m.AccountID, &m.MailboxPath, &m.UIDValidity, &m.UID); err != nil {
			return nil, err
		}
		if i, ok := index[id]; ok {
			messages[i].Memberships = append(messages[i].Memberships, m)
		}
	}
	return messages, rows.Err()
}

// MessageOwners answers the facts ownership decides by, in one read transaction:
//   - messages: each stored one of MessageIDs, in request order (first occurrence);
//   - threads and labels: each stored one, per request entry (read a chunk of IDs at a time);
//   - conversations: one answer per entry (see conversationOwners).
func (d *DB) MessageOwners(ctx context.Context, query MessageOwnersQuery) (MessageOwners, error) {
	out := MessageOwners{Messages: []MessageOwner{}, Threads: []ThreadOwner{}, Labels: []LabelOwner{},
		Conversations: []ConversationOwners{}}
	err := d.readTx(ctx, func(q outboxQuerier) error {
		ids := firstOccurrences(query.MessageIDs)
		found := make(map[string]MessageOwner, len(ids))
		for start := 0; start < len(ids); start += splitIDChunk {
			b := &binder{}
			list := b.list(ids[start:min(start+splitIDChunk, len(ids))])
			messages, err := messageOwnersWhere(ctx, q, b, "m.id IN ("+list+")", "mm.message_id IN ("+list+")")
			if err != nil {
				return err
			}
			for _, m := range messages {
				found[m.ID] = m
			}
		}
		for _, id := range ids {
			if m, ok := found[id]; ok {
				out.Messages = append(out.Messages, m)
			}
		}
		threads := map[string]string{}
		err := inChunks(firstOccurrences(query.ThreadIDs), func(b *binder, list string) error {
			rows, err := collect(ctx, q, `SELECT id, account_id FROM threads WHERE id IN (`+list+`) AND `+visible(""), b.args, scanPair)
			for _, r := range rows {
				threads[r[0]] = r[1]
			}
			return err
		})
		if err != nil {
			return err
		}
		for _, id := range query.ThreadIDs {
			if account, ok := threads[id]; ok {
				out.Threads = append(out.Threads, ThreadOwner{ID: id, AccountID: account})
			}
		}
		labels := map[string]*string{}
		err = inChunks(firstOccurrences(query.LabelIDs), func(b *binder, list string) error {
			rows, err := collect(ctx, q, `SELECT id, scope_account_id FROM mail_labels WHERE id IN (`+list+`)`, b.args,
				func(rows *sql.Rows) (LabelOwner, error) {
					var label LabelOwner
					var scope sql.NullString
					err := rows.Scan(&label.ID, &scope)
					label.ScopeAccountID = nullString(scope)
					return label, err
				})
			for _, label := range rows {
				labels[label.ID] = label.ScopeAccountID
			}
			return err
		})
		if err != nil {
			return err
		}
		for _, id := range query.LabelIDs {
			if scope, ok := labels[id]; ok {
				out.Labels = append(out.Labels, LabelOwner{ID: id, ScopeAccountID: scope})
			}
		}
		if out.Conversations, err = conversationOwners(ctx, q, query.Conversations); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return MessageOwners{}, fmt.Errorf("core store: message owners: %w", err)
	}
	return out, nil
}

// inChunks calls read with each chunk of values (splitIDChunk at a time, Swift's chunk) bound as an IN list.
func inChunks(values []string, read func(b *binder, list string) error) error {
	for start := 0; start < len(values); start += splitIDChunk {
		b := &binder{}
		if err := read(b, b.list(values[start:min(start+splitIDChunk, len(values))])); err != nil {
			return err
		}
	}
	return nil
}

// valuesInChunks calls read with each chunk of rows (each len(columns) values, splitIDChunk values at most) bound as
// a VALUES table `name(columns…)`.
func valuesInChunks(rows [][]string, name string, columns int, read func(b *binder, with string) error) error {
	per := max(1, splitIDChunk/columns)
	for start := 0; start < len(rows); start += per {
		b := &binder{}
		var tuples []string
		for _, row := range rows[start:min(start+per, len(rows))] {
			tuples = append(tuples, "("+b.list(row)+")")
		}
		if err := read(b, name+" AS (VALUES "+strings.Join(tuples, ", ")+")"); err != nil {
			return err
		}
	}
	return nil
}

func scanPair(rows *sql.Rows) ([2]string, error) {
	var pair [2]string
	err := rows.Scan(&pair[0], &pair[1])
	return pair, err
}

// conversationOwners answers each conversation key, in request order:
//   - owners (Swift requiredConversationOwnerAccountID's candidates), sorted: none for a message_ key; for a
//     legacy_subject_ key, the account (as Smart Inbox reads it, knowledgeAccountExpression) of every message whose
//     normalized subject is the key's (a scan of messages: the subject isn't indexed); for a thread key, its threads
//     row's account and those of the messages in it or with that id;
//   - exists (Swift conversationExists), with the account "" when none is given;
//   - newestLiveMessageID, with an account (followRethreads'): its newest live message in the thread the key names.
//
// Swift asked per key, and each legacy_subject_ key scanned the messages twice (R5: about 10 minutes for 1000 keys
// over 100k). Here each question is one statement for all the keys (a chunk at a time), and the legacy subjects
// take one scan each for owners and existence, whatever their number.
func conversationOwners(ctx context.Context, q outboxQuerier, conversations []ConversationQuery) ([]ConversationOwners, error) {
	out := make([]ConversationOwners, len(conversations))
	var lone, thread, subjects, subjectAccounts []string
	matchKeys := map[string]string{} // a legacy subject → what plainpost_subject_match_key compares it by
	var newest [][]string
	for i, c := range conversations {
		out[i] = ConversationOwners{Key: c.Key, AccountID: c.AccountID, Owners: []string{}}
		account := ""
		if c.AccountID != nil {
			account = *c.AccountID
			newest = append(newest, []string{c.Key, account})
		}
		switch {
		case strings.HasPrefix(c.Key, "message_"):
			lone = append(lone, strings.TrimPrefix(c.Key, "message_"))
		case strings.HasPrefix(c.Key, "legacy_subject_"):
			subject := strings.TrimPrefix(c.Key, "legacy_subject_")
			subjects = append(subjects, subject)
			subjectAccounts = append(subjectAccounts, account)
			matchKeys[subject] = norm.NFC.String(subject)
		default:
			thread = append(thread, c.Key)
		}
	}
	lone, thread, subjects, subjectAccounts = firstOccurrences(lone), firstOccurrences(thread), firstOccurrences(subjects),
		firstOccurrences(subjectAccounts)

	loneFound := map[string]bool{}
	err := inChunks(lone, func(b *binder, list string) error {
		ids, err := collect(ctx, q, `SELECT id FROM messages WHERE id IN (`+list+`) AND thread_id IS NULL AND `+visible(""), b.args, scanString)
		for _, id := range ids {
			loneFound[id] = true
		}
		return err
	})
	if err != nil {
		return nil, err
	}

	threadFound := map[string]bool{}
	owners := map[string][]string{}
	err = inChunks(thread, func(b *binder, list string) error {
		ids, err := collect(ctx, q, `SELECT id FROM threads WHERE id IN (`+list+`) AND `+visible(""), b.args, scanString)
		for _, id := range ids {
			threadFound[id] = true
		}
		return err
	})
	if err == nil {
		err = valuesInChunks(singles(thread), "keys(key)", 1, func(b *binder, with string) error {
			pairs, err := collect(ctx, q, `WITH `+with+`
                SELECT k.key, t.account_id FROM keys k CROSS JOIN threads t ON t.id = k.key WHERE `+visible("t")+`
                UNION
                SELECT k.key, `+knowledgeAccountExpression+` AS owner FROM keys k CROSS JOIN messages m ON m.thread_id = k.key
                WHERE owner IS NOT NULL AND `+visible("m")+`
                UNION
                SELECT k.key, `+knowledgeAccountExpression+` AS owner FROM keys k CROSS JOIN messages m ON m.id = k.key
                WHERE owner IS NOT NULL AND `+visible("m"), b.args, scanPair)
			for _, p := range pairs {
				owners[p[0]] = append(owners[p[0]], p[1])
			}
			return err
		})
	}
	if err != nil {
		return nil, err
	}

	subjectOwners := map[string][]string{} // by match key
	subjectExists := map[[2]string]bool{}  // account, subject
	if len(subjects) > 0 {
		var keys []string
		for _, subject := range subjects {
			keys = append(keys, matchKeys[subject])
		}
		keys = firstOccurrences(keys)
		// One scan of the messages for every subject: the IN list is one index, built once.
		b := &binder{}
		list := b.list(keys)
		pairs, err := collect(ctx, q, `SELECT DISTINCT plainpost_subject_match_key(m.subject) AS match_key,
                `+knowledgeAccountExpression+` AS owner
            FROM messages m WHERE match_key IN (`+list+`) AND owner IS NOT NULL AND `+visible("m"), b.args, scanPair)
		if err != nil {
			return nil, err
		}
		for _, p := range pairs {
			subjectOwners[p[0]] = append(subjectOwners[p[0]], p[1])
		}
		b = &binder{}
		subjectList, accountList := b.list(subjects), b.list(subjectAccounts)
		pairs, err = collect(ctx, q, `SELECT DISTINCT account_id, plainpost_normalized_subject(subject) AS subject_key
            FROM messages
            WHERE thread_id LIKE 'thr\_uid\_%' ESCAPE '\' AND account_id IN (`+accountList+`)
              AND subject_key IN (`+subjectList+`) AND `+visible(""), b.args, scanPair)
		if err != nil {
			return nil, err
		}
		for _, p := range pairs {
			subjectExists[p] = true
		}
	}

	newestID := map[[2]string]string{}
	err = valuesInChunks(newest, "wanted(key, account)", 2, func(b *binder, with string) error {
		rows, err := collect(ctx, q, `WITH `+with+`
            SELECT w.key, w.account, (
                SELECT id FROM messages
                WHERE thread_id = w.key AND account_id = w.account AND `+liveRow("")+`
                ORDER BY sent_at IS NULL, sent_at DESC, id DESC LIMIT 1
            ) AS newest
            FROM wanted w WHERE newest IS NOT NULL`, b.args, func(rows *sql.Rows) ([3]string, error) {
			var row [3]string
			err := rows.Scan(&row[0], &row[1], &row[2])
			return row, err
		})
		for _, row := range rows {
			newestID[[2]string{row[0], row[1]}] = row[2]
		}
		return err
	})
	if err != nil {
		return nil, err
	}

	for i, c := range conversations {
		answer := &out[i]
		account := ""
		if c.AccountID != nil {
			account = *c.AccountID
		}
		switch {
		case strings.HasPrefix(c.Key, "message_"):
			answer.Exists = loneFound[strings.TrimPrefix(c.Key, "message_")]
		case strings.HasPrefix(c.Key, "legacy_subject_"):
			subject := strings.TrimPrefix(c.Key, "legacy_subject_")
			answer.Owners = append(answer.Owners, subjectOwners[matchKeys[subject]]...)
			answer.Exists = subjectExists[[2]string{account, subject}]
		default:
			answer.Owners = append(answer.Owners, owners[c.Key]...)
			answer.Exists = threadFound[c.Key]
		}
		slices.Sort(answer.Owners)
		answer.Owners = slices.Compact(answer.Owners)
		if c.AccountID != nil {
			if id, ok := newestID[[2]string{c.Key, account}]; ok {
				answer.NewestLiveMessageID = &id
			}
		}
	}
	return out, nil
}

// singles is values as one-column rows.
func singles(values []string) [][]string {
	rows := make([][]string, len(values))
	for i, v := range values {
		rows[i] = []string{v}
	}
	return rows
}

// descriptorTables are the tables whose rows carry an ownership descriptor, in AccountDeletionFacts' order.
var descriptorTables = []string{"drafts", "send_requests", "mail_rule_run_items"}

// AccountDeletionFacts is what LocalAccountDeletion.makePlan and makeRuleRunSurgeries read of the core, in one read
// transaction (see the request's $comment in core-api.schema.json).
func (d *DB) AccountDeletionFacts(ctx context.Context, account string) (AccountDeletionFacts, error) {
	var out AccountDeletionFacts
	err := d.readTx(ctx, func(q outboxQuerier) error {
		out.DescriptorIssues = make([]DescriptorIssue, 0, len(descriptorTables))
		for _, table := range descriptorTables {
			issue := DescriptorIssue{Table: table}
			if err := q.QueryRowContext(ctx, `SELECT
                    EXISTS(SELECT 1 FROM `+table+` WHERE ownership_kind = 'ambiguous'),
                    EXISTS(SELECT 1 FROM `+table+` WHERE NOT (
                        (ownership_kind = 'account' AND owner_account_id IS NOT NULL)
                        OR (ownership_kind IN ('global', 'shared', 'ambiguous') AND owner_account_id IS NULL)))`).
				Scan(&issue.Ambiguous, &issue.Invalid); err != nil {
				return err
			}
			out.DescriptorIssues = append(out.DescriptorIssues, issue)
		}
		var err error
		args := []any{account}
		if out.MailboxIDs, err = collect(ctx, q, `SELECT id FROM mailboxes WHERE account_id = ?1 ORDER BY id`, args, scanString); err != nil {
			return err
		}
		// threads has no account_id index: this scans threads (as Swift's did), not messages.
		if out.ThreadIDs, err = collect(ctx, q, `SELECT id FROM threads WHERE account_id = ?1 ORDER BY id`, args, scanString); err != nil {
			return err
		}
		if out.LabelIDs, err = collect(ctx, q, `SELECT id FROM mail_labels WHERE scope_account_id = ?1 ORDER BY id`, args, scanString); err != nil {
			return err
		}
		if out.Drafts, err = outboxOwnedBy(ctx, q, "drafts", account); err != nil {
			return err
		}
		if out.SendRequests, err = outboxOwnedBy(ctx, q, "send_requests", account); err != nil {
			return err
		}
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM mailbox_messages memberships
                LEFT JOIN messages ON messages.id = memberships.message_id
                WHERE memberships.account_id = ?1 AND messages.id IS NULL)`, account).Scan(&out.OrphanMembership); err != nil {
			return err
		}
		// The candidates: Swift's OR of the three, as a UNION so each arm uses an index (messages by account, by
		// thread; memberships by account).
		b := &binder{}
		a := b.bind(account)
		candidates := `SELECT id FROM messages WHERE account_id = ` + a + `
                UNION SELECT id FROM messages WHERE thread_id IN (SELECT id FROM threads WHERE account_id = ` + a + `)
                UNION SELECT message_id FROM mailbox_messages WHERE account_id = ` + a
		if out.Messages, err = messageOwnersWhere(ctx, q, b, "m.id IN ("+candidates+")", "mm.message_id IN ("+candidates+")"); err != nil {
			return err
		}
		var retained []string
		for _, m := range out.Messages {
			if m.AccountID != nil && *m.AccountID != "" && *m.AccountID != account {
				retained = append(retained, *m.AccountID)
			}
		}
		slices.Sort(retained)
		out.RetainedMailboxes = []RetainedMailboxes{}
		for _, owner := range slices.Compact(retained) {
			mailboxes, err := collect(ctx, q, `SELECT id, path FROM mailboxes WHERE account_id = ?1 ORDER BY path COLLATE BINARY, id`,
				[]any{owner}, func(rows *sql.Rows) (MailboxPathRow, error) {
					var m MailboxPathRow
					err := rows.Scan(&m.ID, &m.Path)
					return m, err
				})
			if err != nil {
				return err
			}
			out.RetainedMailboxes = append(out.RetainedMailboxes, RetainedMailboxes{AccountID: owner, Mailboxes: mailboxes})
		}
		out.RuleRunItems, err = collect(ctx, q, `SELECT run_id, ordinal, message_id, account_id, actions_json, job_ids_json,
                state, error_message, owner_account_id, ownership_kind
            FROM mail_rule_run_items
            WHERE run_id IN (SELECT DISTINCT run_id FROM mail_rule_run_items WHERE owner_account_id = ?1)
            ORDER BY run_id, ordinal`, args, func(rows *sql.Rows) (RuleRunItemRow, error) {
			var r RuleRunItemRow
			var errorMessage, owner sql.NullString
			err := rows.Scan(&r.RunID, &r.Ordinal, &r.MessageID, &r.AccountID, &r.ActionsJSON, &r.JobIDsJSON, &r.State,
				&errorMessage, &owner, &r.OwnershipKind)
			r.ErrorMessage, r.OwnerAccountID = nullString(errorMessage), nullString(owner)
			return r, err
		})
		return err
	})
	if err != nil {
		return AccountDeletionFacts{}, fmt.Errorf("core store: account deletion facts: %w", err)
	}
	return out, nil
}

// OutboxQueryPlans are the query plans of MessageOwners' per-id message lookup and AccountDeletionFacts' candidate
// messages, for the index tests.
func (d *DB) OutboxQueryPlans(ctx context.Context) (messages, candidates string, err error) {
	explain := func(statement string, args ...any) (string, error) {
		rows, err := d.query(ctx, "EXPLAIN QUERY PLAN "+statement, args...)
		if err != nil {
			return "", err
		}
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var id, parent, notUsed int
			var detail string
			if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
				return "", err
			}
			lines = append(lines, detail)
		}
		return strings.Join(lines, "\n"), rows.Err()
	}
	owner := `SELECT m.id, (SELECT t.account_id FROM threads t WHERE t.id = m.thread_id) FROM messages m WHERE %s ORDER BY m.id`
	if messages, err = explain(fmt.Sprintf(owner, "m.id IN (?1, ?2)"), "a", "b"); err != nil {
		return "", "", err
	}
	candidates, err = explain(fmt.Sprintf(owner, `m.id IN (SELECT id FROM messages WHERE account_id = ?1
            UNION SELECT id FROM messages WHERE thread_id IN (SELECT id FROM threads WHERE account_id = ?1)
            UNION SELECT message_id FROM mailbox_messages WHERE account_id = ?1)`), "acc")
	return messages, candidates, err
}

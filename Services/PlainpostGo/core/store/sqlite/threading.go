package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/policy/threading"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// The thread rule's upkeep (Spec A phase 5, decision 10; P5-h1a the header rule, P5-h1b Gmail's threads).
//
// A message's thread ID is a pure function of its account's stored messages (threading.ThreadIDs): the header rule
// (the apps' formula applied to the top of the message's parent chain) and Gmail's own threads
// (raw X-GM-THRID, messages.provider_thread_id) on top of it, in Direct and Node-backed accounts alike
// (phase 6, decision 12). Namespaced Node gm2. IDs stay stored but do not group mail. A write keeps the IDs in its own
// transaction with a rethread step (rethreadStep):
//  1. header IDs: the written messages' (the header rule over the stored set they joined, by indexed lookups) and
//     those of their descendants whose header ID that changes (messages_account_parent_rfc). Every message the
//     threader writes keeps its header ID in messages.header_thread_id; for a message with a provider thread it is
//     the thread's candidate ID, which messages_account_provider_header indexes.
//  2. provider threads: the threads of the written messages and of those whose header IDs moved, and every provider
//     thread contending with them for a header ID involved (its earliest member there), get their IDs again
//     (threading.Resolve; members by messages_account_provider_thread).
//  3. moves: each of those provider threads' members takes its ID; a message without a provider thread (a written
//     one, one whose header ID moved, one below a provider thread that moved or below a written message) takes the
//     ID of the nearest message up its chain that has one, else its header ID.
//
// Each move is the ID-change transaction: messages.thread_id, the message's search document, the new threads row
// (participants merged, once per thread per transaction) and the old one deleted once no message names it, the reply
// drafts' sourceThreadID, and a rethreaded change whose detail is {message, from, to}, one per moved message per
// transaction (from its committed thread to its last one).
//
// Cost: a page runs one step for all its messages (sync_write.go, threadPage), and so does a run of Node mirror
// commits in one op list (node_mirror_incoming.go, flushMirrorThreads; any other op flushes first); the walks up a chain are memoised
// within a step and a long uncached climb reads the ancestry in one recursive query (parentChain), so a chain a page
// writes newest first costs time linear in its length. A transaction moves each stored descendant whose ID changes
// once; a history committed one message per transaction, newest first, still moves every stored descendant in each
// commit, since each commit's IDs are the rule's over the set it leaves.
//
// The other writers into an account's stored set keep the rule too: the local Sent copy (RecordSent,
// threadSentCopy), a purge's preserved messages (purgeAccountMail: the account they move to), a Direct account
// joining its Node (replaceMailSource: regroupInTx under the same raw Gmail rule).
//
// Rows the core didn't thread by this rule (ImportPending's copy of Swift's rows, legacy thr_uid_ threads) are
// threaded by ThreadStoredMail, one pass per account and rule version with a marker in core_store_meta (for an
// account in Node mode, the Node mirror runs it: threadNodeStoredMailInTx). A Direct Gmail account's
// cached rows get their X-GM-THRID from the device's backfill (SetProviderThreadIDs, batch by batch), and
// FinishThreadBackfill applies the rule to the whole account once they have it.

// threadPassKeyPrefix keys the existing-rows pass marker, whose value is the rule version (threadPassRule).
// The marker isn't keyed on the source generation: the rule is the same in Direct, Node and fallback (phase 6,
// decision 12) and every writer into the stored set keeps it, so a source change alone never makes the rows stale.
// The changes that do rewrite the set handle it themselves: a Direct account joining its Node regroups inside the
// flip (replaceMailSource), and leaving the Node only drops namespaced gm2. IDs, which the rule already ignores (the
// Direct X-GM-THRID backfill, keyed on the generation, then regroups). A legacy "header" marker is stale, so mail
// regroups once for decision 12; a P6-th "gmail-raw-v1:<generation>" marker was written after a pass under this same
// rule, so it counts as done (threadPassDone).
// threadBackfillKeyPrefix keys a Direct account's X-GM-THRID backfill marker: the source
// generation the backfill finished under, so an account that leaves Direct sync and comes back backfills again.
const (
	threadPassKeyPrefix     = "thread_pass:"
	threadPassRule          = "gmail-raw-v1"
	threadBackfillKeyPrefix = "thread_backfill:"
)

// threadPassBatch bounds the messages one transaction of the pass (and of the backfill's regroup) rethreads, so the
// writer isn't held for long (a variable for the batching test).
var threadPassBatch = 500

// threadRow is what the rule and a move read of a stored message.
type threadRow struct {
	id      string
	account string
	thread  sql.NullString
	// header is the stored header_thread_id (invalid when the threader hasn't written one).
	header sql.NullString
	// provider is the usable provider_thread_id ("" for none or gm2.); sent is COALESCE(sent_at, 0).
	provider string
	sent     float64

	rfc        string
	inReplyTo  string
	references []string
	subject    string
	sender     string
	// participants is the message's From, Reply-To, To and Cc (cacheThread's participants).
	participants []string
}

const threadRowColumns = `id, account_id, thread_id, header_thread_id, provider_thread_id, COALESCE(sent_at, 0),
        rfc_message_id, in_reply_to, references_json, subject, from_email, reply_to_email, to_emails, cc_emails`

func scanThreadRow(scan func(...any) error) (*threadRow, error) {
	var (
		row                threadRow
		account, provider  sql.NullString
		rfc, irt, replyTo  sql.NullString
		references, to, cc string
		subject, fromEmail sql.NullString
	)
	if err := scan(&row.id, &account, &row.thread, &row.header, &provider, &row.sent, &rfc, &irt, &references, &subject,
		&fromEmail, &replyTo, &to, &cc); err != nil {
		return nil, err
	}
	row.account, row.provider = account.String, threadingProviderID(provider.String)
	row.rfc, row.inReplyTo, row.subject, row.sender = rfc.String, irt.String, subject.String, fromEmail.String
	row.references = decodeReferences(references)
	row.participants = []string{row.sender}
	if replyTo.Valid && replyTo.String != "" {
		row.participants = append(row.participants, replyTo.String)
	}
	for _, list := range []string{to, cc} {
		for _, address := range strings.Split(list, "\n") {
			if address != "" {
				row.participants = append(row.participants, address)
			}
		}
	}
	return &row, nil
}

// decodeReferences reads references_json as the generated parent link does: a JSON array's strings; anything else
// names nothing.
func decodeReferences(value string) []string {
	var references []string
	if err := json.Unmarshal([]byte(value), &references); err != nil {
		return nil
	}
	return references
}

func (r *threadRow) link() string { return threading.ParentLink(r.inReplyTo, r.references) }

func (r *threadRow) formula(accountID string) string {
	return threading.ThreadID(accountID, r.rfc, r.inReplyTo, r.references, r.subject, r.sender)
}

// message is the row as the rule reads it, with provider as its provider thread ID.
func (r *threadRow) message(provider string) threading.Message {
	return threading.Message{Key: r.id, MessageID: r.rfc, InReplyTo: r.inReplyTo, References: r.references,
		Subject: r.subject, Sender: r.sender, ProviderThreadID: provider, Sent: r.sent}
}

func validString(value string) sql.NullString { return sql.NullString{String: value, Valid: true} }

// threadMove is one message's thread change in a transaction: from its committed thread to its latest one.
type threadMove struct {
	message string
	from    sql.NullString
	to      string
}

// threader keeps one account's thread IDs to the rule within a write transaction.
type threader struct {
	ctx       context.Context
	tx        sqlTx
	accountID string
	// hasProviderRows: some message has a raw Gmail thread ID, read once per transaction.
	rowsRead, hasProviderRows bool
	// parents caches the stored message each Message-ID resolves to (nil: none); a write drops its entry.
	parents map[string]*threadRow
	// memo keeps each message's walk while a rethread step runs (nil otherwise).
	memo map[string]walkEntry
	// merges are the moves' thread rows until settle, in mergeOrder.
	merges     map[string]*threadMerge
	mergeOrder []string
	// inserted are the messages new in this transaction: their first thread isn't a move.
	inserted map[string]bool
	moves    map[string]*threadMove
	order    []string
	// vacated are threads that lost a message; touched the Message-IDs whose reply drafts are reconciled.
	vacated, touched map[string]bool
	// drafts are the drafts whose sourceThreadID this transaction rewrote.
	drafts []string
}

func newThreader(ctx context.Context, tx sqlTx, accountID string) *threader {
	return &threader{ctx: ctx, tx: tx, accountID: accountID, parents: map[string]*threadRow{}, inserted: map[string]bool{},
		moves: map[string]*threadMove{}, vacated: map[string]bool{}, touched: map[string]bool{}}
}

// anyProviderRows reports whether a message has a raw Gmail thread ID (once per transaction, then
// kept up by the writes that give one).
func (t *threader) anyProviderRows() (bool, error) {
	if !t.rowsRead {
		err := t.tx.QueryRowContext(t.ctx, `SELECT EXISTS(SELECT 1 FROM messages WHERE account_id = ?
            AND provider_thread_id IS NOT NULL AND substr(provider_thread_id, 1, 4) != 'gm2.')`, t.accountID).Scan(&t.hasProviderRows)
		if err != nil {
			return false, fmt.Errorf("core store: provider threads: %w", err)
		}
		t.rowsRead = true
	}
	return t.hasProviderRows, nil
}

// parent is the stored message of the account whose Message-ID is rfc (the lowest row ID among several), or nil.
// chain: on a miss, read rfc's whole stored ancestry in one recursive query (parentChain) into the cache, for a walk
// that is climbing a long uncached chain (one statement, not one per ancestor); otherwise one lookup, for a walk that
// is likely to meet a cached or memoised message one step up (a step's walks down a chain it is rethreading).
func (t *threader) parent(rfc string, chain bool) (*threadRow, error) {
	if row, ok := t.parents[rfc]; ok {
		return row, nil
	}
	if chain {
		if err := t.parentChain(rfc); err != nil {
			return nil, err
		}
		return t.parents[rfc], nil
	}
	row, err := scanThreadRow(t.tx.QueryRowContext(t.ctx, `SELECT `+threadRowColumns+` FROM messages
        WHERE account_id = ? AND rfc_message_id = ? ORDER BY id LIMIT 1`, t.accountID, rfc).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		row, err = nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("core store: thread parent: %w", err)
	}
	t.parents[rfc] = row
	return row, nil
}

// parentChainLimit bounds the Message-IDs one ancestry query reads (a walk past it reads on from where it stopped).
const parentChainLimit = 10_000

// parentChain caches the stored message of rfc and of each Message-ID up its parent links (the generated
// parent_rfc_message_id, the same link as threadRow.link), nil for one no message of the account has. UNION keeps
// each Message-ID once, so a cycle ends the recursion; the LIMIT bounds it. A cached entry stays as it is.
func (t *threader) parentChain(rfc string) error {
	rows, err := t.tx.QueryContext(t.ctx, `WITH RECURSIVE chain(rfc) AS (
            SELECT ?
            UNION
            SELECT p.parent_rfc_message_id FROM chain
            JOIN messages p ON p.id = (SELECT id FROM messages WHERE account_id = ? AND rfc_message_id = chain.rfc
                ORDER BY id LIMIT 1)
            WHERE p.parent_rfc_message_id IS NOT NULL
            LIMIT `+strconv.Itoa(parentChainLimit)+`
        )
        SELECT chain.rfc, `+threadRowColumnsOf("m")+` FROM chain
        JOIN messages m ON m.id = (SELECT id FROM messages WHERE account_id = ? AND rfc_message_id = chain.rfc
            ORDER BY id LIMIT 1)`, rfc, t.accountID, t.accountID)
	if err != nil {
		return fmt.Errorf("core store: thread ancestry: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		row, err := scanThreadRow(func(dest ...any) error { return rows.Scan(append([]any{&key}, dest...)...) })
		if err != nil {
			return fmt.Errorf("core store: thread ancestry: %w", err)
		}
		if _, cached := t.parents[key]; !cached {
			t.parents[key] = row
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("core store: thread ancestry: %w", err)
	}
	// The chain's end (a Message-ID no message has) isn't in the join: rfc itself is cached here, a later one when
	// the walk reaches it.
	if _, ok := t.parents[rfc]; !ok {
		t.parents[rfc] = nil
	}
	return nil
}

// threadRowColumnsOf is threadRowColumns qualified by a table alias.
func threadRowColumnsOf(alias string) string {
	fields := strings.Split(threadRowColumns, ",")
	for i, field := range fields {
		field = strings.TrimSpace(field)
		switch {
		case strings.HasPrefix(field, "COALESCE("):
			fields[i] = "COALESCE(" + alias + "." + strings.TrimPrefix(field, "COALESCE(")
		case field == "0)":
			fields[i] = field
		default:
			fields[i] = alias + "." + field
		}
	}
	return strings.Join(fields, ", ")
}

// walkEntry is a message's memoised walk: the top of its chain and the first message above it with a provider
// thread ID (nil for none).
type walkEntry struct{ top, near *threadRow }

// walk follows start's parent chain over the stored set: top is its end (the message whose formula is start's header
// ID), or a cycle's member with the smallest Message-ID; near is the first message up the chain (not start) with a
// provider thread ID, when provider (nil otherwise, or when there is none). While a rethread step runs (t.memo set:
// the stored links and provider thread IDs don't change within it) each message's walk is kept, so the walks of a
// whole chain cost one pass up it.
func (t *threader) walk(start *threadRow, provider bool) (top, near *threadRow, err error) {
	pick := func(e walkEntry) (*threadRow, *threadRow, error) {
		if provider {
			return e.top, e.near, nil
		}
		return e.top, nil, nil
	}
	if e, ok := t.memo[start.id]; ok {
		return pick(e)
	}
	path := []*threadRow{start}
	onPath := map[string]int{start.id: 0}
	cycleAt := -1
	// tail is the near of the path's last message from beyond the path (a memoised walk it joined).
	var tail *threadRow
	current := start
	misses := 0
	for {
		link := current.link()
		if link == "" {
			top = current
			break
		}
		if _, cached := t.parents[link]; !cached {
			misses++
		}
		parent, err := t.parent(link, misses > 1)
		if err != nil {
			return nil, nil, err
		}
		if parent == nil {
			top = current
			break
		}
		if position, seen := onPath[parent.id]; seen {
			cycleAt = position
			top = threading.CycleTop(path[position:], func(r *threadRow) string { return r.rfc })
			break
		}
		if e, ok := t.memo[parent.id]; ok {
			top, tail = e.top, e.near
			if parent.provider != "" {
				tail = parent
			}
			break
		}
		onPath[parent.id] = len(path)
		path = append(path, parent)
		current = parent
	}
	// nears[i] is the first message after path[i] up the chain with a provider thread ID; in a cycle, its members'
	// walks wrap round it and stop where they started.
	nears := make([]*threadRow, len(path))
	next := tail
	for i := len(path) - 1; i >= 0; i-- {
		nears[i] = next
		if path[i].provider != "" {
			next = path[i]
		}
	}
	if cycleAt >= 0 {
		size := len(path) - cycleAt
		for i := cycleAt; i < len(path); i++ {
			nears[i] = nil
			for step := 1; step < size; step++ {
				if member := path[cycleAt+(i-cycleAt+step)%size]; member.provider != "" {
					nears[i] = member
					break
				}
			}
		}
	}
	if t.memo != nil {
		for i, row := range path {
			t.memo[row.id] = walkEntry{top: top, near: nears[i]}
		}
	}
	return pick(walkEntry{top: top, near: nears[0]})
}

// row reads one stored message of the account (nil when the account has no such message).
func (t *threader) row(id string) (*threadRow, error) {
	row, err := scanThreadRow(t.tx.QueryRowContext(t.ctx, `SELECT `+threadRowColumns+` FROM messages
        WHERE id = ? AND account_id = ?`, id, t.accountID).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("core store: thread row: %w", err)
	}
	return row, nil
}

// storedRow reads a stored message by ID, whatever its account (nil when there is none).
func (t *threader) storedRow(id string) (*threadRow, error) {
	row, err := scanThreadRow(t.tx.QueryRowContext(t.ctx, `SELECT `+threadRowColumns+` FROM messages WHERE id = ?`, id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("core store: message %s: %w", id, err)
	}
	return row, nil
}

// written notes that message id (Message-ID rfc) was written in this transaction: new when inserted.
func (t *threader) written(id, rfc string, inserted bool) {
	if inserted {
		t.inserted[id] = true
	}
	if rfc != "" {
		delete(t.parents, rfc)
		if inserted {
			t.touched[rfc] = true
		}
	}
}

func (t *threader) rows(query string, args ...any) ([]*threadRow, error) {
	rows, err := t.tx.QueryContext(t.ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("core store: thread rows: %w", err)
	}
	defer rows.Close()
	var out []*threadRow
	for rows.Next() {
		row, err := scanThreadRow(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// children are the account's messages whose parent link names rfc.
func (t *threader) children(rfc string) ([]*threadRow, error) {
	return t.rows(`SELECT `+threadRowColumns+` FROM messages
        WHERE account_id = ? AND parent_rfc_message_id = ? ORDER BY id`, t.accountID, rfc)
}

// members are a provider thread's messages, earliest first (threading.Earlier: sent time, then row ID).
func (t *threader) members(thread string) ([]*threadRow, error) {
	return t.rows(`SELECT `+threadRowColumns+` FROM messages
        WHERE account_id = ? AND provider_thread_id = ? ORDER BY COALESCE(sent_at, 0), id`, t.accountID, thread)
}

// contending are the provider threads with a member whose header ID is header, in order.
func (t *threader) contending(header string) ([]string, error) {
	return scanStringsQuery(t.ctx, t.tx, `SELECT DISTINCT provider_thread_id FROM messages
        WHERE account_id = ? AND header_thread_id = ? AND provider_thread_id IS NOT NULL AND substr(provider_thread_id, 1, 4) != 'gm2.' ORDER BY provider_thread_id`,
		t.accountID, header)
}

// setHeader stores the message's header ID.
func (t *threader) setHeader(row *threadRow, header string) error {
	if _, err := t.tx.ExecContext(t.ctx, `UPDATE messages SET header_thread_id = ? WHERE id = ?`, header, row.id); err != nil {
		return fmt.Errorf("core store: header thread: %w", err)
	}
	row.header = validString(header)
	return nil
}

// writtenRow is a message the transaction wrote, or whose provider thread ID it set: now as it is stored, before as
// it was (nil for a new row). self: the caller gives it its thread (the page writer caches the thread row with the
// message's subject), so the step only works the thread out.
type writtenRow struct {
	now, before *threadRow
	self        bool
}

// oldRFC is the Message-ID the row had in accountID before this write and no longer has ("" for none).
func (w writtenRow) oldRFC(accountID string) string {
	if w.before == nil || w.before.account != accountID || w.before.rfc == "" || w.before.rfc == w.now.rfc {
		return ""
	}
	return w.before.rfc
}

// rethread runs the step for rows the transaction just wrote (rethreadStep, the file comment's 1 to 3) and returns
// the threads of the self rows.
func (t *threader) rethread(written []writtenRow) (map[string]string, error) {
	for _, w := range written {
		if w.now.provider != "" {
			t.hasProviderRows, t.rowsRead = true, true
		}
	}
	provider, err := t.anyProviderRows()
	if err != nil {
		return nil, err
	}
	s := &rethreadStep{t: t, provider: provider, written: map[string]bool{}, self: map[string]bool{},
		results: map[string]string{}, finals: map[string]string{}, resolved: map[string]bool{},
		members: map[string][]*threadRow{}, done: map[string]bool{}, walked: map[string]bool{}}
	for _, w := range written {
		s.written[w.now.id] = true
		if w.self {
			s.self[w.now.id] = true
		}
		// A Message-ID the row gave up: the cache no longer resolves it to the row, its drafts follow, and its
		// children (now another message's, or no message's) are rethreaded (headers, relinkPlain).
		if old := w.oldRFC(t.accountID); old != "" {
			delete(t.parents, old)
			t.touched[old] = true
			s.oldRFCs = append(s.oldRFCs, old)
		}
	}
	t.memo = map[string]walkEntry{}
	defer func() { t.memo = nil }()
	if err := s.headers(written); err != nil {
		return nil, err
	}
	if s.provider {
		if err := s.resolveWritten(written); err != nil {
			return nil, err
		}
	}
	if err := s.moveAll(written); err != nil {
		return nil, err
	}
	return s.results, nil
}

// rethreadStep is one write's rethreading (the file comment's 1 to 3).
type rethreadStep struct {
	t *threader
	// provider: the provider rule is in play (the account's rule, and some message has a provider thread ID).
	provider bool
	written  map[string]bool
	self     map[string]bool
	results  map[string]string
	// changed are the messages whose header ID this step changed (written ones included), with their header ID
	// before (invalid: unknown).
	changed []headerChange
	// finals are the provider threads' IDs resolved in this step, applied in order (apply); resolved the header IDs
	// whose contenders this step resolved, pending those it still has to.
	finals   map[string]string
	apply    []string
	resolved map[string]bool
	pending  []string
	members  map[string][]*threadRow
	// done are the messages the moves have placed; walked the Message-IDs whose children they have visited.
	done, walked map[string]bool
	// oldRFCs are the Message-IDs written rows gave up: their children are rethreaded too.
	oldRFCs []string
}

type headerChange struct {
	row  *threadRow
	from sql.NullString
}

// headers is step 1: the written messages' header IDs, and their descendants' whose header IDs change.
func (s *rethreadStep) headers(written []writtenRow) error {
	t := s.t
	var queue []string
	for _, w := range written {
		top, _, err := t.walk(w.now, false)
		if err != nil {
			return err
		}
		header := top.formula(t.accountID)
		var from sql.NullString
		if w.before != nil && w.before.account == t.accountID {
			from = w.before.header
		}
		if !w.now.header.Valid || w.now.header.String != header {
			if err := t.setHeader(w.now, header); err != nil {
				return err
			}
		}
		changed := !from.Valid || from.String != header
		if changed {
			s.changed = append(s.changed, headerChange{row: w.now, from: from})
		}
		relinked := w.before == nil || w.before.account != t.accountID || w.before.link() != w.now.link()
		if w.now.rfc != "" && (changed || relinked) {
			queue = append(queue, w.now.rfc)
		}
	}
	queue = append(queue, s.oldRFCs...)
	visited := map[string]bool{}
	for len(queue) > 0 {
		rfc := queue[0]
		queue = queue[1:]
		if visited[rfc] {
			continue
		}
		visited[rfc] = true
		children, err := t.children(rfc)
		if err != nil {
			return err
		}
		for _, child := range children {
			if s.written[child.id] {
				continue // its header ID is already the step's, and its children queued if it changed
			}
			top, _, err := t.walk(child, false)
			if err != nil {
				return err
			}
			header := top.formula(t.accountID)
			if child.header.Valid && child.header.String == header {
				continue // its descendants' header IDs, which are its own, stay too
			}
			from := child.header
			if err := t.setHeader(child, header); err != nil {
				return err
			}
			s.changed = append(s.changed, headerChange{row: child, from: from})
			if child.rfc != "" {
				queue = append(queue, child.rfc)
			}
		}
	}
	return nil
}

// mark queues a header ID whose contenders the step resolves again.
func (s *rethreadStep) mark(header string) {
	if header == "" || s.resolved[header] || slices.Contains(s.pending, header) {
		return
	}
	s.pending = append(s.pending, header)
}

// resolveWritten is step 2 for the provider threads the write involves: the written messages' threads (before and
// after) and those of the messages whose header IDs moved, with every header ID they held or now hold.
func (s *rethreadStep) resolveWritten(written []writtenRow) error {
	threads := map[string]bool{}
	for _, w := range written {
		if w.before != nil && w.before.account == s.t.accountID {
			if w.before.provider != "" {
				threads[w.before.provider] = true
			}
			if w.before.thread.Valid {
				s.mark(w.before.thread.String) // the header ID its old thread may have held
			}
		}
		if w.now.provider != "" {
			threads[w.now.provider] = true
		}
		// Its header ID's contenders: a written message can be the top another thread's earliest member reaches
		// (the anchor), whether or not its own header ID moved.
		s.mark(w.now.header.String)
	}
	for _, c := range s.changed {
		if c.row.provider != "" {
			threads[c.row.provider] = true
		}
		if c.from.Valid {
			s.mark(c.from.String)
		}
		s.mark(c.row.header.String)
	}
	for _, thread := range sortedKeys(threads) {
		members, err := s.membersOf(thread)
		if err != nil {
			return err
		}
		if len(members) == 0 {
			continue // its last member left it
		}
		header, err := s.headerOf(members[0])
		if err != nil {
			return err
		}
		s.mark(header)
		for _, m := range members {
			if m.thread.Valid {
				s.mark(m.thread.String) // the header ID the thread held, which another one may now keep
			}
		}
	}
	return s.resolvePending()
}

func (s *rethreadStep) resolvePending() error {
	for len(s.pending) > 0 {
		header := s.pending[0]
		s.pending = s.pending[1:]
		if err := s.resolveGroup(header); err != nil {
			return err
		}
	}
	return nil
}

func (s *rethreadStep) membersOf(thread string) ([]*threadRow, error) {
	if members, ok := s.members[thread]; ok {
		return members, nil
	}
	members, err := s.t.members(thread)
	if err != nil {
		return nil, err
	}
	s.members[thread] = members
	return members, nil
}

// headerOf is a message's header ID: the stored one, else the rule's (a row the threader never wrote).
func (s *rethreadStep) headerOf(row *threadRow) (string, error) {
	if row.header.Valid {
		return row.header.String, nil
	}
	top, _, err := s.t.walk(row, false)
	if err != nil {
		return "", err
	}
	return top.formula(s.t.accountID), nil
}

// resolveGroup gives the provider threads contending for header (those whose earliest member has it) their IDs
// (threading.Resolve) and queues them for the moves.
func (s *rethreadStep) resolveGroup(header string) error {
	if s.resolved[header] {
		return nil
	}
	s.resolved[header] = true
	threads, err := s.t.contending(header)
	if err != nil {
		return err
	}
	var contenders []threading.Contender
	for _, thread := range threads {
		if _, done := s.finals[thread]; done {
			continue // its earliest member's header ID is another one, resolved already
		}
		members, err := s.membersOf(thread)
		if err != nil {
			return err
		}
		if len(members) == 0 {
			continue
		}
		earliest := members[0]
		own, err := s.headerOf(earliest)
		if err != nil {
			return err
		}
		if own != header {
			continue // a member is here, but the thread's ID is decided where its earliest member is
		}
		top, _, err := s.t.walk(earliest, true)
		if err != nil {
			return err
		}
		contenders = append(contenders, threading.Contender{Thread: thread, Earliest: earliest.message(thread),
			HoldsAnchor: top.provider == thread})
	}
	ids := threading.Resolve(s.t.accountID, header, contenders)
	for _, contender := range contenders {
		s.finals[contender.Thread] = ids[contender.Thread]
		s.apply = append(s.apply, contender.Thread)
	}
	return nil
}

// finalOf is a provider thread's ID, resolving its header ID's contenders when the step hasn't yet. A thread whose
// earliest member has no stored header ID (written outside the threader, until a regroup) keeps its stored ID.
func (s *rethreadStep) finalOf(thread string) (string, error) {
	if id, ok := s.finals[thread]; ok {
		return id, nil
	}
	members, err := s.membersOf(thread)
	if err != nil || len(members) == 0 {
		return "", err
	}
	header, err := s.headerOf(members[0])
	if err != nil {
		return "", err
	}
	if err := s.resolveGroup(header); err != nil {
		return "", err
	}
	if id, ok := s.finals[thread]; ok {
		return id, nil
	}
	if members[0].thread.Valid {
		return members[0].thread.String, nil
	}
	return header, nil
}

// plainID is the ID of a message without a provider thread: the thread of the nearest message up its chain that has
// one (while the provider rule is in play), else its header ID.
func (s *rethreadStep) plainID(row *threadRow) (string, error) {
	top, near, err := s.t.walk(row, s.provider)
	if err != nil {
		return "", err
	}
	if near != nil {
		if id, err := s.finalOf(near.provider); err != nil || id != "" {
			return id, err
		}
	}
	return top.formula(s.t.accountID), nil
}

// place gives a message its ID: a self row's is reported, any other's moved there. It reports a move.
func (s *rethreadStep) place(row *threadRow, id string) (bool, error) {
	s.done[row.id] = true
	if s.self[row.id] {
		s.results[row.id] = id
		return false, nil
	}
	if row.thread.Valid && row.thread.String == id {
		return false, nil
	}
	return true, s.t.move(row, id)
}

// moveAll is step 3.
func (s *rethreadStep) moveAll(written []writtenRow) error {
	var roots []*threadRow
	for _, w := range written {
		roots = append(roots, w.now)
	}
	for _, c := range s.changed {
		if !s.written[c.row.id] && (!s.provider || c.row.provider == "") {
			roots = append(roots, c.row)
		}
	}
	if !s.provider {
		// The header rule alone: every message's ID is its header ID, which step 1 gave each one that changed.
		for _, root := range roots {
			if _, err := s.place(root, root.header.String); err != nil {
				return err
			}
		}
		return nil
	}
	applied := 0
	for {
		progressed := false
		for ; applied < len(s.apply); applied++ {
			progressed = true
			thread := s.apply[applied]
			movedAny := false
			for _, member := range s.members[thread] {
				moved, err := s.place(member, s.finals[thread])
				if err != nil {
					return err
				}
				movedAny = movedAny || moved
			}
			if movedAny {
				roots = append(roots, s.members[thread]...) // the messages below them without a thread of their own
			}
		}
		for len(roots) > 0 {
			progressed = true
			root := roots[0]
			roots = roots[1:]
			if root.provider == "" && !s.done[root.id] {
				id, err := s.plainID(root)
				if err != nil {
					return err
				}
				if _, err := s.place(root, id); err != nil {
					return err
				}
			}
			if err := s.relinkPlain(root.rfc); err != nil {
				return err
			}
		}
		for _, rfc := range s.oldRFCs {
			if !s.walked[rfc] {
				progressed = true
				if err := s.relinkPlain(rfc); err != nil {
					return err
				}
			}
		}
		if !progressed {
			return nil
		}
	}
}

// relinkPlain moves the messages below rfc (a root's Message-ID) that have no provider thread to their IDs, as far
// down as one moves.
func (s *rethreadStep) relinkPlain(rfc string) error {
	queue := []string{rfc}
	for len(queue) > 0 {
		rfc := queue[0]
		queue = queue[1:]
		if rfc == "" || s.walked[rfc] {
			continue
		}
		s.walked[rfc] = true
		children, err := s.t.children(rfc)
		if err != nil {
			return err
		}
		for _, child := range children {
			if child.provider != "" || s.done[child.id] {
				continue
			}
			id, err := s.plainID(child)
			if err != nil {
				return err
			}
			moved, err := s.place(child, id)
			if err != nil {
				return err
			}
			if moved || s.self[child.id] {
				queue = append(queue, child.rfc)
			}
		}
	}
	return nil
}

// move is the ID-change transaction's per-message part for a stored message: its thread_id, its search document
// and the new thread's row; the old thread's row, the reply drafts and the change log follow in settle and log.
func (t *threader) move(row *threadRow, to string) error {
	if _, err := t.tx.ExecContext(t.ctx, `UPDATE messages SET thread_id = ? WHERE id = ?`, to, row.id); err != nil {
		return fmt.Errorf("core store: rethread: %w", err)
	}
	if err := refreshSearchIfIndexable(t.ctx, t.tx, row.id); err != nil {
		return err
	}
	t.mergeLater(to, threading.NormalizedSubject(row.subject), row.participants)
	t.moved(row.id, row.rfc, row.thread, to)
	row.thread = validString(to)
	return nil
}

// moved records that message id (Message-ID rfc) went from its committed thread to to: a message inserted in this
// transaction has no committed thread, so its move isn't logged.
func (t *threader) moved(id, rfc string, from sql.NullString, to string) {
	if from.Valid {
		t.vacated[from.String] = true
	}
	if rfc != "" {
		t.touched[rfc] = true
	}
	if t.inserted[id] {
		return
	}
	if move, ok := t.moves[id]; ok {
		move.to = to
		return
	}
	t.moves[id] = &threadMove{message: id, from: from, to: to}
	t.order = append(t.order, id)
}

// threadMerge is the thread row a transaction's moves give a thread, written once in settle: the first moved
// message's subject (for a new row) and every moved message's participants.
type threadMerge struct {
	subject      string
	participants []string
}

// mergeLater notes a moved message's part of its new thread's row (mergeThreadRow without replacing the subject),
// so a thread many messages move into is written once per transaction, not once per message.
func (t *threader) mergeLater(thread, subject string, participants []string) {
	if t.merges == nil {
		t.merges = map[string]*threadMerge{}
	}
	merge, ok := t.merges[thread]
	if !ok {
		merge = &threadMerge{subject: subject}
		t.merges[thread] = merge
		t.mergeOrder = append(t.mergeOrder, thread)
	}
	merge.participants = append(merge.participants, participants...)
}

// settle finishes the transaction's moves before its change log: the moved messages' thread rows (mergeLater), a
// thread no message names any more loses its row, and the drafts replying to a message this transaction wrote or
// moved follow its thread.
func (t *threader) settle() error {
	for _, thread := range t.mergeOrder {
		merge := t.merges[thread]
		if err := mergeThreadRow(t.ctx, t.tx, thread, t.accountID, merge.subject, merge.participants, false); err != nil {
			return err
		}
	}
	t.merges, t.mergeOrder = nil, nil
	for _, thread := range sortedKeys(t.vacated) {
		if _, err := t.tx.ExecContext(t.ctx, `DELETE FROM threads WHERE id = ?
            AND NOT EXISTS (SELECT 1 FROM messages WHERE thread_id = ?)`, thread, thread); err != nil {
			return fmt.Errorf("core store: vacated thread: %w", err)
		}
	}
	if len(t.touched) == 0 {
		return nil
	}
	drafts, err := reconcileReplyDrafts(t.ctx, t.tx, t.accountID, sortedKeys(t.touched))
	if err != nil {
		return err
	}
	t.drafts = append(t.drafts, drafts...)
	return nil
}

// log appends one rethreaded change per moved message, with its {message, from, to}, and a draftSaved per draft
// settle rewrote. last keeps the last seq.
func (t *threader) log(last *int64) error {
	for _, id := range t.order {
		move := t.moves[id]
		if move.from.Valid && move.from.String == move.to {
			continue // moved back within the transaction
		}
		detail := &store.ChangeDetail{Message: move.message, To: move.to}
		if move.from.Valid {
			from := move.from.String
			detail.From = &from
		}
		seq, err := AppendChangeDetail(t.ctx, t.tx, store.ChangeRethreaded, []string{id}, detail)
		if err != nil {
			return err
		}
		if last != nil {
			*last = seq
		}
	}
	for _, draft := range t.drafts {
		seq, err := AppendChange(t.ctx, t.tx, ChangeDraftSaved, []string{draft})
		if err != nil {
			return err
		}
		if last != nil {
			*last = seq
		}
	}
	return nil
}

// mergeThreadRow upserts thread id's row with participants added to its own, sorted case-insensitively (Swift's
// cacheThread). replaceSubject sets the subject as cacheThread does for a written message; a moved message keeps
// the row's subject, or gives it one when the row is new.
func mergeThreadRow(ctx context.Context, tx sqlTx, id, accountID, subject string, participants []string, replaceSubject bool) error {
	var (
		existing      sql.NullString
		storedSubject string
	)
	err := tx.QueryRowContext(ctx, `SELECT participant_emails, subject_normalized FROM threads WHERE id = ?`, id).Scan(&existing, &storedSubject)
	found := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("core store: thread: %w", err)
	}
	set := map[string]bool{}
	for _, p := range participants {
		set[p] = true
	}
	if existing.Valid && existing.String != "" {
		for _, p := range strings.Split(existing.String, "\n") {
			set[p] = true
		}
	}
	merged := sortedKeys(set)
	slices.SortStableFunc(merged, compareFold)
	if found && !replaceSubject {
		subject = storedSubject
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO threads (id, account_id, subject_normalized, participant_emails) VALUES (?, ?, ?, ?)`,
		id, accountID, subject, strings.Join(merged, "\n")); err != nil {
		return fmt.Errorf("core store: thread: %w", err)
	}
	return nil
}

// reconcileReplyDrafts points the drafts of accountID replying to a stored message (In-Reply-To one of rfcs, or any
// when rfcs is nil) at that message's thread: a reply draft follows the message it answers. Each payload keeps its
// encoding of sourceThreadID (a string, or Swift's older {"rawValue": …}); a draft without one is left alone.
//
// A rewrite changes the draft's content hash, so a draft whose send or approval may hold that hash is left as it
// is: one held for Send Later (its scheduled delivery can carry the hash where the core doesn't see it), or one with
// a direct send intent, a send request, or an intent-journal entry (any state). It returns the drafts it rewrote.
func reconcileReplyDrafts(ctx context.Context, tx sqlTx, accountID string, rfcs []string) ([]string, error) {
	query := `SELECT d.id, json_type(d.payload_json, '$.sourceThreadID'),
            CASE json_type(d.payload_json, '$.sourceThreadID')
                WHEN 'object' THEN json_extract(d.payload_json, '$.sourceThreadID.rawValue')
                WHEN 'text' THEN json_extract(d.payload_json, '$.sourceThreadID') END,
            (SELECT m.thread_id FROM messages m WHERE m.account_id = ?
                AND m.rfc_message_id = json_extract(d.payload_json, '$.inReplyTo') ORDER BY m.id LIMIT 1),
            EXISTS (SELECT 1 FROM direct_send_intents i WHERE i.draft_id = d.id)
                OR EXISTS (SELECT 1 FROM send_requests r WHERE CASE WHEN json_valid(r.payload_json) THEN
                    COALESCE(json_extract(r.payload_json, '$.draftID.rawValue'), json_extract(r.payload_json, '$.draftID'))
                    END = d.id)
                OR EXISTS (SELECT 1 FROM mail_intent_journal j WHERE j.draft_id = d.id)
                OR json_type(d.payload_json, '$.scheduledSendAt') IS NOT NULL
        FROM drafts d
        WHERE CASE WHEN json_valid(d.payload_json) THEN
            json_type(d.payload_json, '$.inReplyTo') = 'text'
            AND (d.owner_account_id = ? OR (d.owner_account_id IS NULL AND COALESCE(
                json_extract(d.payload_json, '$.accountID.rawValue'), json_extract(d.payload_json, '$.accountID')) = ?))`
	args := []any{accountID, accountID, accountID}
	if rfcs != nil {
		if len(rfcs) == 0 {
			return nil, nil
		}
		query += ` AND json_extract(d.payload_json, '$.inReplyTo') IN (` + placeholders(len(rfcs)) + `)`
		args = append(args, toArgs(rfcs)...)
	}
	// The CASE keeps the JSON functions off a payload that isn't JSON: the WHERE's terms may run in any order.
	rows, err := tx.QueryContext(ctx, query+` ELSE 0 END ORDER BY d.id`, args...)
	if err != nil {
		return nil, fmt.Errorf("core store: reply drafts: %w", err)
	}
	type rewrite struct{ id, path, thread string }
	var rewrites []rewrite
	for rows.Next() {
		var (
			id                    string
			kind, current, target sql.NullString
			held                  bool
		)
		if err := rows.Scan(&id, &kind, &current, &target, &held); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if !kind.Valid || !current.Valid || !target.Valid || current.String == target.String || held {
			continue
		}
		path := "$.sourceThreadID"
		if kind.String == "object" {
			path = "$.sourceThreadID.rawValue"
		}
		rewrites = append(rewrites, rewrite{id: id, path: path, thread: target.String})
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var rewritten []string
	for _, r := range rewrites {
		if _, err := tx.ExecContext(ctx, `UPDATE drafts SET payload_json = json_set(payload_json, ?, ?) WHERE id = ?`,
			r.path, r.thread, r.id); err != nil {
			return nil, fmt.Errorf("core store: reply draft thread: %w", err)
		}
		rewritten = append(rewritten, r.id)
	}
	return rewritten, nil
}

// threadSentCopy gives a local Sent copy just written (with its committed thread) the rule's thread over the stored
// set it joined, as the page writer does a synced message: the rethread step (moving any other message whose ID that
// changes), its thread row cached with its subject and participants, the moves settled and logged. before is the row
// as it was (nil for a new one). It returns the messages whose thread changed.
func (t *threader) threadSentCopy(id string, before *threadRow, committed string) ([]string, error) {
	now, err := t.row(id)
	if err != nil {
		return nil, err
	}
	if now == nil {
		return nil, fmt.Errorf("core store: sent copy %s not stored", id)
	}
	t.written(id, now.rfc, before == nil)
	results, err := t.rethread([]writtenRow{{now: now, before: before, self: true}})
	if err != nil {
		return nil, err
	}
	final, ok := results[id]
	if !ok {
		return nil, fmt.Errorf("core store: sent copy %s has no thread", id)
	}
	if final != committed {
		if _, err := t.tx.ExecContext(t.ctx, `UPDATE messages SET thread_id = ? WHERE id = ?`, final, id); err != nil {
			return nil, fmt.Errorf("core store: sent copy thread: %w", err)
		}
	}
	if err := mergeThreadRow(t.ctx, t.tx, final, t.accountID, threading.NormalizedSubject(now.subject), now.participants, true); err != nil {
		return nil, err
	}
	if before != nil && (!before.thread.Valid || before.thread.String != final) {
		t.moved(id, now.rfc, before.thread, final)
	}
	if err := t.settle(); err != nil {
		return nil, err
	}
	if err := t.log(nil); err != nil {
		return nil, err
	}
	return t.order, nil
}

// ThreadStoredMail applies the account's rule to its existing messages, including Node-mode accounts
// (phase 6, decision 12). The marker names the rule version, so legacy header grouping upgrades once and a source
// switch (Node ↔ fallback included) doesn't rerun it. Empty accounts get no marker.
// Each batch and the final marker are fenced against the source snapshot that started the pass: any source write
// (each bumps the generation, a mode flip too) stops it with ErrSourceChanged and no marker, so the next run (this
// one's or the Node mirror's) applies the rule over the set as it is then.
// It returns the last change seq it logged (0: none).
func (d *DB) ThreadStoredMail(ctx context.Context, accountID string) (int64, error) {
	source, err := accountDirectSource(ctx, d.db, accountID)
	if err != nil {
		return 0, err
	}
	fence := func(ctx context.Context, tx sqlTx, accountID string) (bool, error) {
		current, err := accountDirectSource(ctx, tx, accountID)
		if err != nil {
			return false, err
		}
		// Every source write bumps the generation, a Node ↔ fallback flip too, so this stops the pass at any switch,
		// even one that keeps the rule: the pass's batches and marker belong to the snapshot that planned them.
		if current.Present != source.Present || current.Kind != source.Kind || current.Generation != source.Generation {
			return false, ErrSourceChanged
		}
		return true, nil
	}
	var marker string
	err = d.db.QueryRowContext(ctx, `SELECT value FROM core_store_meta WHERE key = ?`, threadPassKeyPrefix+accountID).Scan(&marker)
	switch {
	case err == nil && threadPassDone(marker):
		return 0, nil
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return 0, fmt.Errorf("core store: thread pass marker: %w", err)
	}
	last, total, err := d.regroup(ctx, accountID, fence)
	if err != nil || total == 0 {
		return last, err
	}
	err = d.Update(ctx, func(tx *sql.Tx) error {
		if _, err := fence(ctx, tx, accountID); err != nil {
			return err
		}
		t := newThreader(ctx, tx, accountID)
		drafts, err := reconcileReplyDrafts(ctx, tx, accountID, nil)
		if err != nil {
			return err
		}
		t.drafts = drafts
		if err := t.log(&last); err != nil {
			return err
		}
		return writeThreadPassMarker(ctx, tx, accountID)
	})
	return last, err
}

// threadPassDone reports whether an existing-rows pass marker records a pass under the current rule: threadPassRule,
// or P6-th's "gmail-raw-v1:<source generation>" (the same rule; the generation suffix is no longer meaningful).
func threadPassDone(marker string) bool {
	return marker == threadPassRule || strings.HasPrefix(marker, threadPassRule+":")
}

func writeThreadPassMarker(ctx context.Context, tx sqlTx, accountID string) error {
	_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO core_store_meta (key, value) VALUES (?, ?)`,
		threadPassKeyPrefix+accountID, threadPassRule)
	return err
}

// threadNodeStoredMailInTx is ThreadStoredMail for a Node-backed account, inside a Node mirror op list's
// transaction: the device's sync engine never runs for an account in Node mode, so the mirror runs the pass
// before it writes the account's mail (its first commit in a list, and each successful mirror pass of its Node).
// It does nothing unless the account is Node-backed and its marker is stale; otherwise it regroups the whole
// account in this transaction (all or nothing, so a failure leaves the marker stale and the next list retries),
// logs the moves (rethreaded), and writes the marker. An empty account gets no marker. It returns the moved messages.
func threadNodeStoredMailInTx(ctx context.Context, tx sqlTx, accountID string) ([]string, error) {
	source, err := accountDirectSource(ctx, tx, accountID)
	if err != nil || !source.Present || source.Kind != sourceNodeBacked {
		return nil, err
	}
	var marker string
	err = tx.QueryRowContext(ctx, `SELECT value FROM core_store_meta WHERE key = ?`, threadPassKeyPrefix+accountID).Scan(&marker)
	switch {
	case err == nil && threadPassDone(marker):
		return nil, nil
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return nil, fmt.Errorf("core store: thread pass marker: %w", err)
	}
	moved, total, err := regroupInTx(ctx, tx, accountID)
	if err != nil || total == 0 {
		return nil, err
	}
	if err := writeThreadPassMarker(ctx, tx, accountID); err != nil {
		return nil, err
	}
	return moved, nil
}

// regroup applies the rule to the account's whole stored set (threading.Assign over it, read once): each message
// whose thread or header ID differs takes the rule's, through the ID-change transaction, in batches of
// threadPassBatch, oldest first (so a new thread's row takes its oldest member's subject). fence runs in each batch:
// it refuses an account that left the sync, and reports whether the provider rule applies, which must not change
// while the pass runs (ErrSourceChanged). It returns the last change seq it logged and how many messages the account
// has.
//
// The batches are separate transactions, and a writer outside the account's engine lock (a local Sent copy,
// RecordSent; a purge preserving a message into the account) can write between them. Every such write logs a
// change naming the message, so a batch that finds one naming a message of the account since the pass's last look
// plans again inside its own transaction before it moves anything: a plan never applies IDs computed over a set
// that has since changed.
func (d *DB) regroup(ctx context.Context, accountID string, fence func(context.Context, sqlTx, string) (bool, error)) (int64, int, error) {
	provider, err := fence(ctx, d.db, accountID)
	if err != nil {
		return 0, 0, err
	}
	seen, err := maxChangeSeq(ctx, d.db)
	if err != nil {
		return 0, 0, err
	}
	plan, err := planRegroup(ctx, d.db, accountID, provider)
	if err != nil {
		return 0, 0, err
	}
	var last int64
	remaining := plan.candidates
	for len(remaining) > 0 {
		if err := ctx.Err(); err != nil {
			return last, plan.total, err
		}
		err := d.Update(ctx, func(tx *sql.Tx) error {
			rule, err := fence(ctx, tx, accountID)
			if err != nil {
				return err
			}
			if rule != provider {
				return ErrSourceChanged
			}
			st := newStmtTx(ctx, tx)
			stale, err := accountChangedSince(st.ctx, st, accountID, seen)
			if err != nil {
				return err
			}
			if stale {
				// Another writer came between the batches: the plan is over a stale set.
				if plan, err = planRegroup(st.ctx, st, accountID, provider); err != nil {
					return err
				}
				remaining = plan.candidates
			}
			batch := remaining[:min(threadPassBatch, len(remaining))]
			t := newThreader(st.ctx, st, accountID)
			if err := plan.apply(t, batch); err != nil {
				return err
			}
			if err := t.settle(); err != nil {
				return err
			}
			if err := t.log(&last); err != nil {
				return err
			}
			remaining = remaining[len(batch):]
			seen, err = maxChangeSeq(st.ctx, st)
			return err
		})
		if err != nil {
			return last, plan.total, err
		}
		if regroupBatchDone != nil {
			regroupBatchDone()
		}
	}
	return last, plan.total, nil
}

// regroupBatchDone, when set (a test), runs after each committed batch of a regroup.
var regroupBatchDone func()

// accountChangedSince reports whether a change logged after seq names a message of the account (the writes that
// can change its stored set: a message written, moved or rethreaded).
func accountChangedSince(ctx context.Context, q sqlTx, accountID string, seq int64) (bool, error) {
	var changed bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM core_changes c, json_each(c.ids) j
            JOIN messages m ON m.id = j.value
        WHERE c.seq > ? AND m.account_id = ?)`, seq, accountID).Scan(&changed)
	if err != nil {
		return false, fmt.Errorf("core store: changes since: %w", err)
	}
	return changed, nil
}

// maxChangeSeq is the change log's last seq (0 for none).
func maxChangeSeq(ctx context.Context, q sqlTx) (int64, error) {
	var seq int64
	if err := q.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM core_changes`).Scan(&seq); err != nil {
		return 0, fmt.Errorf("core store: change seq: %w", err)
	}
	return seq, nil
}

// regroupPlan is the rule over an account's stored set: each message's thread and header ID (threading.Assign), the
// messages whose stored ones differ (candidates, oldest first) and how many messages the account has.
type regroupPlan struct {
	wantThreads, wantHeaders map[string]string
	candidates               []string
	total                    int
}

// planRegroup reads the account's stored set once and applies the rule to it (provider: Gmail's threads count).
func planRegroup(ctx context.Context, q sqlTx, accountID string, provider bool) (*regroupPlan, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, thread_id, header_thread_id, provider_thread_id, COALESCE(sent_at, 0),
            rfc_message_id, in_reply_to, references_json, subject, from_email
        FROM messages WHERE account_id = ? ORDER BY COALESCE(sent_at, 0), id`, accountID)
	if err != nil {
		return nil, fmt.Errorf("core store: thread pass: %w", err)
	}
	var (
		messages        []threading.Message
		threads, header []sql.NullString
	)
	for rows.Next() {
		var (
			m                         threading.Message
			thread, head, pid         sql.NullString
			rfc, irt, subject, sender sql.NullString
			references                string
		)
		if err := rows.Scan(&m.Key, &thread, &head, &pid, &m.Sent, &rfc, &irt, &references, &subject, &sender); err != nil {
			_ = rows.Close()
			return nil, err
		}
		m.MessageID, m.InReplyTo, m.Subject, m.Sender = rfc.String, irt.String, subject.String, sender.String
		m.References = decodeReferences(references)
		if provider {
			m.ProviderThreadID = threadingProviderID(pid.String)
		}
		messages = append(messages, m)
		threads = append(threads, thread)
		header = append(header, head)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	plan := &regroupPlan{total: len(messages)}
	plan.wantThreads, plan.wantHeaders = threading.Assign(accountID, messages)
	for index, m := range messages {
		if !threads[index].Valid || threads[index].String != plan.wantThreads[m.Key] ||
			!header[index].Valid || header[index].String != plan.wantHeaders[m.Key] {
			plan.candidates = append(plan.candidates, m.Key)
		}
	}
	return plan, nil
}

// apply gives ids (candidates of the plan) their header and thread IDs through t (the ID-change transaction); the
// caller settles and logs.
func (p *regroupPlan) apply(t *threader, ids []string) error {
	for _, id := range ids {
		row, err := t.row(id)
		if err != nil {
			return err
		}
		if row == nil {
			continue // gone since the pass read it
		}
		if want := p.wantHeaders[id]; !row.header.Valid || row.header.String != want {
			if err := t.setHeader(row, want); err != nil {
				return err
			}
		}
		if want := p.wantThreads[id]; !row.thread.Valid || row.thread.String != want {
			if err := t.move(row, want); err != nil {
				return err
			}
		}
	}
	return nil
}

// regroupInTx applies the account's current rule to its whole stored set inside the caller's transaction
// (a source change, or the Node mirror's pass), settles and logs moves, and returns the moved messages and how
// many messages the account has. Raw Gmail IDs use the same rule before and after a Direct/Node switch; unthreaded
// rows still get repaired atomically.
func regroupInTx(ctx context.Context, tx sqlTx, accountID string) ([]string, int, error) {
	t := newThreader(ctx, tx, accountID)
	plan, err := planRegroup(ctx, tx, accountID, true)
	if err != nil {
		return nil, 0, err
	}
	if len(plan.candidates) == 0 {
		return nil, plan.total, nil
	}
	if err := plan.apply(t, plan.candidates); err != nil {
		return nil, 0, err
	}
	if err := t.settle(); err != nil {
		return nil, 0, err
	}
	if err := t.log(nil); err != nil {
		return nil, 0, err
	}
	return t.order, plan.total, nil
}

// The X-GM-THRID backfill (decision 10): a Direct Gmail account's rows cached before the core read X-GM-THRID (an
// ImportPending copy, rows a Sync Node fallback or another rule left) get it from one UID FETCH per batch of a synced
// mailbox's cached UIDs (core/engine/device's thread backfill), each batch rethreaded in its transaction; when every
// synced mailbox has been read, FinishThreadBackfill applies the rule to the whole account and writes the marker. It
// resumes where a cancel left it: a batch's rows keep what they got, and the next run reads only the rows still
// without one. A Sync Node account never backfills (decision 11), in fallback included.

// ThreadBackfillMailbox is a synced mailbox generation the backfill reads.
type ThreadBackfillMailbox struct {
	Path        string
	UIDValidity uint32
}

// requireDirectBackfill refuses (ErrSourceChanged) an account whose source isn't Direct, and returns its source
// generation (0 for an implicit Direct account).
func requireDirectBackfill(ctx context.Context, tx sqlTx, accountID string) (int64, error) {
	source, err := accountDirectSource(ctx, tx, accountID)
	if err != nil {
		return 0, err
	}
	if source.Present && source.Kind != sourceDirect {
		return 0, ErrSourceChanged
	}
	return source.Generation, nil
}

// backfillRule is the backfill regroup's fence: the account is Direct, so its provider thread IDs count.
func backfillRule(ctx context.Context, tx sqlTx, accountID string) (bool, error) {
	_, err := requireDirectBackfill(ctx, tx, accountID)
	return err == nil, err
}

// ThreadBackfillPending reports whether the account still needs its rows' X-GM-THRID: its source is Direct and the
// marker doesn't name its source generation. It returns the synced mailboxes to read, INBOX first, then by path.
func (d *DB) ThreadBackfillPending(ctx context.Context, accountID string) (bool, []ThreadBackfillMailbox, error) {
	generation, err := requireDirectBackfill(ctx, d.db, accountID)
	if errors.Is(err, ErrSourceChanged) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	var marker string
	err = d.db.QueryRowContext(ctx, `SELECT value FROM core_store_meta WHERE key = ?`, threadBackfillKeyPrefix+accountID).Scan(&marker)
	switch {
	case err == nil && marker == strconv.FormatInt(generation, 10):
		return false, nil, nil
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return false, nil, fmt.Errorf("core store: thread backfill marker: %w", err)
	}
	rows, err := d.db.QueryContext(ctx, `SELECT mailbox_path, uid_validity FROM core_sync_cursors
        WHERE account_id = ? AND uid_validity > 0
        ORDER BY CASE WHEN mailbox_path = 'INBOX' COLLATE NOCASE THEN 0 ELSE 1 END, mailbox_path`, accountID)
	if err != nil {
		return false, nil, fmt.Errorf("core store: thread backfill mailboxes: %w", err)
	}
	defer rows.Close()
	var mailboxes []ThreadBackfillMailbox
	for rows.Next() {
		var (
			m        ThreadBackfillMailbox
			validity int64
		)
		if err := rows.Scan(&m.Path, &validity); err != nil {
			return false, nil, err
		}
		m.UIDValidity = uint32(validity)
		mailboxes = append(mailboxes, m)
	}
	return true, mailboxes, rows.Err()
}

// ThreadBackfillUIDs are up to limit UIDs above after, ascending, of the mailbox generation's memberships whose
// messages have no provider thread ID.
func (d *DB) ThreadBackfillUIDs(ctx context.Context, accountID string, mailbox ThreadBackfillMailbox, after uint32, limit int) ([]uint32, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT mm.uid FROM mailbox_messages mm JOIN messages m ON m.id = mm.message_id
        WHERE mm.account_id = ? AND mm.mailbox_path = ? AND mm.uid_validity = ? AND mm.uid > ?
          AND m.account_id = ? AND m.provider_thread_id IS NULL
        ORDER BY mm.uid LIMIT ?`, accountID, mailbox.Path, int64(mailbox.UIDValidity), int64(after), accountID, limit)
	if err != nil {
		return nil, fmt.Errorf("core store: thread backfill: %w", err)
	}
	defer rows.Close()
	var uids []uint32
	for rows.Next() {
		var uid int64
		if err := rows.Scan(&uid); err != nil {
			return nil, err
		}
		uids = append(uids, uint32(uid))
	}
	return uids, rows.Err()
}

// SetProviderThreadIDs is one backfill batch: the messages of the mailbox generation's UIDs that still have no
// provider thread ID take theirs (ids, by UID), and the account's threads follow (the rethread step), in one
// transaction. It refuses an account that isn't Direct (ErrSourceChanged) and returns the last change seq it logged.
func (d *DB) SetProviderThreadIDs(ctx context.Context, accountID string, mailbox ThreadBackfillMailbox, ids map[uint32]string) (int64, error) {
	var last int64
	err := d.Update(ctx, func(tx *sql.Tx) error {
		if _, err := requireDirectBackfill(ctx, tx, accountID); err != nil {
			return err
		}
		st := newStmtTx(ctx, tx)
		t := newThreader(st.ctx, st, accountID)
		uids := make([]uint32, 0, len(ids))
		for uid := range ids {
			uids = append(uids, uid)
		}
		slices.Sort(uids)
		var written []writtenRow
		for _, uid := range uids {
			thread := ids[uid]
			if thread == "" {
				continue
			}
			var messageID string
			err := st.QueryRowContext(st.ctx, `SELECT message_id FROM mailbox_messages
                WHERE account_id = ? AND mailbox_path = ? AND uid_validity = ? AND uid = ?`,
				accountID, mailbox.Path, int64(mailbox.UIDValidity), int64(uid)).Scan(&messageID)
			if errors.Is(err, sql.ErrNoRows) {
				continue // expunged since
			}
			if err != nil {
				return err
			}
			row, err := t.row(messageID)
			if err != nil {
				return err
			}
			if row == nil || row.provider != "" {
				continue
			}
			before := *row
			if _, err := st.ExecContext(st.ctx, `UPDATE messages SET provider_thread_id = ? WHERE id = ?`, thread, row.id); err != nil {
				return fmt.Errorf("core store: provider thread: %w", err)
			}
			row.provider = thread
			t.written(row.id, row.rfc, false)
			written = append(written, writtenRow{now: row, before: &before})
		}
		if len(written) == 0 {
			return nil
		}
		if _, err := t.rethread(written); err != nil {
			return err
		}
		if err := t.settle(); err != nil {
			return err
		}
		return t.log(&last)
	})
	return last, err
}

// FinishThreadBackfill ends the account's backfill: the rule over the whole account (regroup, now that the rows
// have their X-GM-THRID), then the marker naming the source generation. It refuses an account that isn't Direct
// (ErrSourceChanged) and returns the last change seq it logged.
func (d *DB) FinishThreadBackfill(ctx context.Context, accountID string) (int64, error) {
	last, _, err := d.regroup(ctx, accountID, backfillRule)
	if err != nil {
		return last, err
	}
	err = d.Update(ctx, func(tx *sql.Tx) error {
		generation, err := requireDirectBackfill(ctx, tx, accountID)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO core_store_meta (key, value) VALUES (?, ?)`,
			threadBackfillKeyPrefix+accountID, strconv.FormatInt(generation, 10))
		return err
	})
	return last, err
}

package router

import (
	"context"
	"sort"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/activity"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Archive batches (MailIntentRouter.swift "Archive batches"; P6-r2): Get Me To Zero and other large Done batches.
// One archive row per message, all journaled in one write before anything is sent; in Node mode a run of them goes
// as Node archives of up to ArchiveBatchChunk messages each (one signed operation, one key, the bytes stored once
// under that key, so a settle or a replay answers for every row), in fallback one by one through the Direct route.

// ArchiveBatchChunk is how many messages one Node archive carries (the Node takes up to 200).
const ArchiveBatchChunk = 100

// JournaledIntent is a message the archive batch journaled: its row's operation ID.
type JournaledIntent struct {
	MessageID   string
	OperationID string
}

// JournalArchiveBatch journals one archive row per message (duplicates once), all in one write, so quitting right
// after it loses none (a later drain sends whatever is still pending). Only Sync Node accounts' messages: a Direct
// account's is ErrNotNodeBacked; an unknown message is ErrMessageNotFound.
func (r *Router) JournalArchiveBatch(ctx context.Context, messageIDs []string, archiveMailbox string) ([]JournaledIntent, error) {
	folder := archiveMailbox
	if !validFolder(sqlite.MailIntentArchive, &folder) {
		return nil, ErrInvalidIntent
	}
	seen := map[string]bool{}
	var entries []sqlite.JournalMailIntentEntry
	sources := map[string]bool{}
	for _, messageID := range messageIDs {
		if seen[messageID] {
			continue
		}
		seen[messageID] = true
		account, err := r.cfg.Store.AccountOfMessage(ctx, messageID)
		if err != nil {
			return nil, err
		}
		if account == "" {
			return nil, ErrMessageNotFound
		}
		nodeBacked, known := sources[account]
		if !known {
			source, err := r.cfg.Store.AccountMailSourceOf(ctx, account)
			if err != nil {
				return nil, err
			}
			nodeBacked = source.IsNodeBacked()
			sources[account] = nodeBacked
		}
		if !nodeBacked {
			return nil, ErrNotNodeBacked
		}
		entries = append(entries, sqlite.JournalMailIntentEntry{OperationID: NewOperationID(), AccountID: account, MessageID: messageID})
	}
	journaled := make([]JournaledIntent, 0, len(entries))
	if len(entries) == 0 {
		return journaled, nil
	}
	op := journalOp("JournalMailIntents", sqlite.JournalMailIntentsOp{Entries: entries, Kind: sqlite.MailIntentArchive,
		ArchiveMailbox: &folder, Actor: ActorOf(ctx), Now: r.seconds()})
	if err := r.apply(ctx, sqlite.FamilyJournal, op, nil); err != nil {
		if isRefusal(err, sqlite.RefusalInvalidMailIntent) {
			return nil, ErrInvalidIntent
		}
		return nil, err
	}
	r.changed()
	for _, entry := range entries {
		if record, err := r.cfg.Store.MailIntent(ctx, entry.OperationID); err == nil && record != nil {
			r.showQueuedChange(ctx, *record)
		}
		journaled = append(journaled, JournaledIntent{MessageID: entry.MessageID, OperationID: entry.OperationID})
	}
	return journaled, nil
}

// DispatchArchiveBatch dispatches journaled archive rows: for an account in Node mode up to ArchiveBatchChunk of
// them as one Node archive, in fallback one by one through the Direct route. It returns each row's dispatch; a row
// that isn't a pending, unrouted archive is reported as it is; an unknown operation is left out.
func (r *Router) DispatchArchiveBatch(ctx context.Context, operationIDs []string) map[string]Dispatch {
	results := map[string]Dispatch{}
	byAccount := map[string][]sqlite.MailIntentRecord{}
	var order []string
	for _, operationID := range operationIDs {
		record, err := r.cfg.Store.MailIntent(ctx, operationID)
		if err != nil || record == nil {
			continue
		}
		if record.Kind != sqlite.MailIntentArchive || record.State != sqlite.MailIntentPending || record.Route != nil {
			results[operationID] = r.describe(*record)
			continue
		}
		if _, known := byAccount[record.AccountID]; !known {
			order = append(order, record.AccountID)
		}
		byAccount[record.AccountID] = append(byAccount[record.AccountID], *record)
	}
	for _, account := range order {
		for _, row := range r.dispatchArchiveGroup(ctx, byAccount[account]) {
			results[row.record.OperationID] = row.result.dispatch
			if terminal(row.result.dispatch.State) {
				r.markReported(ctx, row.record.OperationID)
			}
		}
	}
	return results
}

type rowResult struct {
	record sqlite.MailIntentRecord
	result dispatchResult
}

// dispatchArchiveGroup is one account's pending archive rows: in Node mode chunks of one Node archive each,
// otherwise each row as a single dispatch.
func (r *Router) dispatchArchiveGroup(ctx context.Context, records []sqlite.MailIntentRecord) []rowResult {
	if len(records) == 0 {
		return nil
	}
	transient := func() []rowResult {
		out := make([]rowResult, 0, len(records))
		for _, record := range records {
			out = append(out, rowResult{record, pendingResult(r.describe(record), pendingTransient)})
		}
		return out
	}
	if !r.ensureRecovered(ctx) {
		return transient()
	}
	source, err := r.cfg.Store.AccountMailSourceOf(ctx, records[0].AccountID)
	if err != nil {
		return transient()
	}
	if !source.IsNodeMode() {
		out := make([]rowResult, 0, len(records))
		for _, record := range records {
			if ctx.Err() != nil {
				break
			}
			out = append(out, rowResult{record, r.dispatchGuarded(ctx, record, nil)})
		}
		return out
	}
	return r.dispatchNodeArchiveGroup(ctx, records, source)
}

// linkedRow is an archive row and the Node messages it goes to (sqlite.NodeMessageIDsFor: every Node copy of the
// message the archive takes out of the Inbox, sorted).
type linkedRow struct {
	record         sqlite.MailIntentRecord
	nodeMessageIDs []string
	// actor is the row's journaled actor (journaledActor): a chunk signs one, so it holds rows of one actor.
	actor activity.OperationActor
}

func (r *Router) dispatchNodeArchiveGroup(ctx context.Context, records []sqlite.MailIntentRecord, source sqlite.AccountMailSource) []rowResult {
	var results []rowResult
	var claimed []sqlite.MailIntentRecord
	for _, record := range records {
		if r.claimRow(record.OperationID) {
			claimed = append(claimed, record)
		} else {
			results = append(results, rowResult{record, pendingResult(r.describeCurrent(ctx, record), pendingTargetBlocked)})
		}
	}
	defer func() {
		for _, record := range claimed {
			r.releaseTargets(record.OperationID)
			r.releaseRow(record.OperationID)
		}
	}()
	refused := r.cfg.Wording.refused()
	nodeID, logical, ok := sourceBinding(source)
	if !ok {
		for _, record := range claimed {
			results = append(results, rowResult{record, result(r.refuse(ctx, record, refused))})
		}
		return results
	}
	// Each message's Node copy, or why it waits (not linked yet) or is refused.
	var linked []linkedRow
	for _, record := range claimed {
		if record.MessageID == nil {
			results = append(results, rowResult{record, result(r.refuse(ctx, record, refused))})
			continue
		}
		nodeMessageIDs, err := r.cfg.Store.NodeMessageIDsFor(ctx, *record.MessageID, record.OperationID, record.Kind)
		if err != nil {
			results = append(results, rowResult{record, pendingResult(r.describe(record), pendingTransient)})
			continue
		}
		if len(nodeMessageIDs) > 0 {
			actor, err := journaledActor(record.Actor)
			if err != nil {
				results = append(results, rowResult{record, result(r.refuse(ctx, record, refused))})
				continue
			}
			linked = append(linked, linkedRow{record, nodeMessageIDs, actor})
			continue
		}
		may, err := r.mirrorMayStillLink(ctx, record, source)
		switch {
		case err != nil:
			results = append(results, rowResult{record, pendingResult(r.describe(record), pendingTransient)})
		case may:
			results = append(results, rowResult{record, pendingResult(r.waiting(record, r.cfg.Wording.waitingForMirror()), pendingAwaitingLink)})
		default:
			results = append(results, rowResult{record, result(r.refuse(ctx, record, r.cfg.Wording.unsynced()))})
		}
	}
	if len(linked) == 0 {
		return results
	}
	// Unreachable: as a single dispatch, the rows stay pending and the pass ends.
	client, ok := r.client(ctx, source.AccountID, nodeID)
	if !ok || !r.settleRetainedReceipt(ctx, client) {
		for _, row := range linked {
			results = append(results, rowResult{row.record, result(r.describe(row.record))})
		}
		return results
	}
	// Same-target ordering, as a single change: older Node changes to these messages land first, and a message
	// with an earlier change still pending waits.
	var ready []linkedRow
	for _, row := range linked {
		if err := r.replayOlderNodeChanges(ctx, row.record, source, client); err != nil {
			results = append(results, rowResult{row.record, pendingResult(r.describe(row.record), pendingTransient)})
			continue
		}
		waiting, err := r.waitsForEarlierChange(ctx, row.record, sqlite.MailIntentRouteNode, source)
		switch {
		case err != nil:
			results = append(results, rowResult{row.record, pendingResult(r.describe(row.record), pendingTransient)})
		case waiting != nil:
			results = append(results, rowResult{row.record, *waiting})
		default:
			ready = append(ready, row)
		}
	}
	// The Node wants each archive's IDs sorted and unique; a Node copy two rows share goes in the next chunk.
	sort.SliceStable(ready, func(i, j int) bool { return ready[i].nodeMessageIDs[0] < ready[j].nodeMessageIDs[0] })
	remaining := ready
	for len(remaining) > 0 {
		if ctx.Err() != nil {
			for _, row := range remaining {
				results = append(results, rowResult{row.record, result(r.describe(row.record))})
			}
			break
		}
		var chunk, deferred []linkedRow
		ids := map[string]bool{}
		for _, row := range remaining {
			shared := false
			for _, id := range row.nodeMessageIDs {
				shared = shared || ids[id]
			}
			// The chunk's bound is on the Node messages it names: a row can name several. The first row always fits;
			// a row journaled for another actor waits for a chunk of its own (one operation signs one actor).
			if !shared && (len(chunk) == 0 || len(ids)+len(row.nodeMessageIDs) <= ArchiveBatchChunk && row.actor == chunk[0].actor) {
				for _, id := range row.nodeMessageIDs {
					ids[id] = true
				}
				chunk = append(chunk, row)
			} else {
				deferred = append(deferred, row)
			}
		}
		remaining = deferred
		results = append(results, r.dispatchNodeArchiveChunk(ctx, chunk, client, logical)...)
	}
	return results
}

// ArchiveBatchKey is archiveBatchKey: one chunk's key, derived from its rows (the same if the same rows are ever
// signed together again).
func ArchiveBatchKey(operationIDs []string) string {
	sorted := append([]string(nil), operationIDs...)
	sort.Strings(sorted)
	return OperationIDDerivedFrom("plainpost.mail-intent.archive-batch\x00" + strings.Join(sorted, ","))
}

// dispatchNodeArchiveChunk is one Node archive for chunk: signed once under a key derived from its rows, every row
// begun with those bytes in one write, posted once, and each row resolved by the one answer.
func (r *Router) dispatchNodeArchiveChunk(ctx context.Context, chunk []linkedRow, client NodeClient, logical identity.LogicalMailboxID) []rowResult {
	operationIDs := make([]string, len(chunk))
	var nodeIDs []string
	for i, row := range chunk {
		operationIDs[i] = row.record.OperationID
		nodeIDs = append(nodeIDs, row.nodeMessageIDs...)
	}
	sort.Strings(nodeIDs)
	key := ArchiveBatchKey(operationIDs)
	intent := wire.Intent{Kind: wire.IntentArchive, MessageIDs: nodeIDs, Actor: chunk[0].actor}
	target := signTarget{intent: &intent}
	each := func(dispatch func(sqlite.MailIntentRecord) dispatchResult) []rowResult {
		out := make([]rowResult, 0, len(chunk))
		for _, row := range chunk {
			out = append(out, rowResult{row.record, dispatch(row.record)})
		}
		return out
	}
	encoded := r.encode(ctx, target, key, client, logical)
	switch {
	case encoded.unreachable:
		return each(func(record sqlite.MailIntentRecord) dispatchResult { return result(r.describe(record)) })
	case encoded.refused != "":
		return each(func(record sqlite.MailIntentRecord) dispatchResult {
			return result(r.refuse(ctx, record, encoded.refused))
		})
	}
	var begun sqlite.MailIntentsResult
	err := r.apply(ctx, sqlite.FamilyJournal, journalOp("BeginMailIntentDispatches", sqlite.BeginMailIntentDispatchesOp{
		OperationIDs: operationIDs, CanonicalOperation: encoded.bytes, IdempotencyKey: key, Now: r.seconds()}), &begun)
	if err != nil {
		return each(func(record sqlite.MailIntentRecord) dispatchResult {
			return pendingResult(r.describeCurrent(ctx, record), pendingTransient)
		})
	}
	r.changed()
	answer := r.post(ctx, encoded.bytes, key, client)
	if answer.conflict {
		answer = r.post(ctx, encoded.bytes, key, client)
	}
	rows := begun.Records
	// As a single change: a `conflicted` receipt because the authority epoch moved is signed again once, under a
	// new key, journaled before it leaves.
	if answer.state == "conflicted" && r.authorityEpochMoved(ctx, encoded.bytes, client, logical) {
		newKey := rekey(key)
		if fresh := r.encode(ctx, target, newKey, client, logical); fresh.bytes != nil {
			var moved sqlite.MailIntentsResult
			if err := r.apply(ctx, sqlite.FamilyJournal, journalOp("StoreMailIntentBatchOperation", sqlite.StoreMailIntentBatchOperationOp{
				Replacing: key, IdempotencyKey: newKey, CanonicalOperation: fresh.bytes, Now: r.seconds()}), &moved); err == nil && len(moved.Records) > 0 {
				r.changed()
				rows = moved.Records
				answer = r.post(ctx, fresh.bytes, newKey, client)
				if answer.conflict {
					answer = r.post(ctx, fresh.bytes, newKey, client)
				}
			}
		}
	}
	// The Node stops a multi-message operation at the first message it can't resolve (and earlier ones may already
	// be archived): a chunk it refused goes again as single archives, so only a message that truly can't be
	// archived fails.
	if len(rows) > 1 && (answer.state == "conflicted" || answer.state == "rejected") {
		return r.dispatchArchiveChunkSingly(ctx, rows, chunk, client, logical)
	}
	out := make([]rowResult, 0, len(rows))
	for _, row := range rows {
		out = append(out, rowResult{row, result(r.resolve(ctx, row, answer))})
	}
	return out
}

// dispatchArchiveChunkSingly sends each row of a refused chunk on its own: signed under a key derived from its
// operation ID, its own bytes stored on its row (the chunk's go once no row carries them), posted and resolved
// alone.
func (r *Router) dispatchArchiveChunkSingly(ctx context.Context, rows []sqlite.MailIntentRecord, chunk []linkedRow, client NodeClient,
	logical identity.LogicalMailboxID) []rowResult {
	nodeIDs := map[string][]string{}
	actors := map[string]activity.OperationActor{}
	for _, row := range chunk {
		if _, known := nodeIDs[row.record.OperationID]; !known {
			nodeIDs[row.record.OperationID] = row.nodeMessageIDs
			actors[row.record.OperationID] = row.actor
		}
	}
	conflicted := nodeAnswer{state: "conflicted"}
	var chunkKey string
	if len(rows) > 0 {
		chunkKey = rows[0].IdempotencyKey
	}
	out := make([]rowResult, 0, len(rows))
	for _, row := range rows {
		nodeMessageIDs, ok := nodeIDs[row.OperationID]
		if !ok {
			out = append(out, rowResult{row, result(r.resolve(ctx, row, conflicted))})
			continue
		}
		key := OperationIDDerivedFrom("plainpost.mail-intent.archive-single\x00" + row.OperationID)
		intent := wire.Intent{Kind: wire.IntentArchive, MessageIDs: nodeMessageIDs, Actor: actors[row.OperationID]}
		target := signTarget{intent: &intent}
		encoded := r.encode(ctx, target, key, client, logical)
		if encoded.bytes == nil {
			// Not signed again: the chunk's own answer stands for it.
			out = append(out, rowResult{row, result(r.resolve(ctx, row, conflicted))})
			continue
		}
		single, journaled := r.journalSigned(ctx, row, target, key, encoded.bytes)
		if !journaled {
			out = append(out, rowResult{row, result(r.resolve(ctx, row, conflicted))})
			continue
		}
		answer := r.post(ctx, encoded.bytes, key, client)
		if answer.conflict {
			answer = r.post(ctx, encoded.bytes, key, client)
		}
		// The refused chunk may already have archived this message, and a Node that moves it Archive→Archive can be
		// refused by its IMAP server: the mirror showing it archived (and out of the Inbox) makes it done.
		if answer.state == "conflicted" || answer.state == "rejected" {
			shown := true
			for _, nodeMessageID := range nodeMessageIDs {
				archived, err := r.cfg.Store.NodeMirrorShowsArchived(ctx, row.AccountID, nodeMessageID, row.ArchiveMailbox)
				shown = shown && err == nil && archived
			}
			if shown {
				answer = nodeAnswer{state: "applied"}
			}
		}
		out = append(out, rowResult{single, result(r.resolve(ctx, single, answer))})
	}
	if chunkKey != "" {
		_ = r.apply(ctx, sqlite.FamilyJournal, journalOp("PruneMailIntentBatchOperation", sqlite.PruneMailIntentBatchOperationOp{IdempotencyKey: chunkKey}), nil)
	}
	return out
}

// archiveRun takes, from candidates[start:], the run of archives that go with the first as one Node batch: the same
// destination, not blocked, not backing off, at most ArchiveBatchChunk.
func (r *Router) archiveRun(ctx context.Context, candidates []sqlite.MailIntentRecord, start int, blocked map[string]bool) []sqlite.MailIntentRecord {
	first := candidates[start]
	run := []sqlite.MailIntentRecord{first}
	for index := start + 1; index < len(candidates) && len(run) < ArchiveBatchChunk; index++ {
		next := candidates[index]
		if next.Kind != sqlite.MailIntentArchive || !sameFolder(next.ArchiveMailbox, first.ArchiveMailbox) || anyBlocked(blocked, targets(next)) ||
			r.isBackingOff(ctx, next) || r.notYetDue(next) {
			break
		}
		run = append(run, next)
	}
	return run
}

func sameFolder(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

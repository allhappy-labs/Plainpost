package router

import (
	"context"
	"slices"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Ordering (MailIntentRouter.swift "Same-target ordering" and dispatchPending): a newer change to a message or
// draft never starts while an older change to the same target
//   - is still `pending` (unrouted);
//   - has begun in this router with no recorded outcome (its request may be on the wire); or
//   - is an `admitted` or `uncertain` Node row with stored bytes signed for the account's Node whose arrival at the
//     Node this process hasn't seen. A Node dispatch first replays those bytes exactly (replayOlderNodeChanges):
//     an answer means they reached the Node, which orders by arrival, so the newer change may follow. A Direct
//     change also waits while such a row is still pending on the Node.
// Waiting never blocks: the row stays pending and a later drain sends it.

// DispatchPending drains the account's pending changes by its current mode. A row-specific refusal never blocks the
// queue. The pass stops at the first row that stays pending for a passing reason (the Node unreachable, a Direct
// deferral); a row waiting behind an earlier change to its target, or for the mirror to link its message, only
// skips its target. A head row stuck on transient errors stops holding back the others after HeadStallPassLimit
// passes or HeadStallWindow. In Node mode a run of archives goes as Node archive batches (archive_batch.go).
func (r *Router) DispatchPending(ctx context.Context, account string) {
	if !r.ensureRecovered(ctx) {
		return
	}
	r.retryStrandedFailures(ctx, account)
	// Rows shown early that ended elsewhere.
	_ = r.apply(ctx, sqlite.FamilyQueued, journalOp("ReconcileQueuedMailChanges", sqlite.ReconcileQueuedMailChangesOp{Now: r.seconds()}), nil)
	if source, err := r.cfg.Store.AccountMailSourceOf(ctx, account); err == nil && !source.IsNodeBacked() {
		// A pure Direct account's begun changes no router holds are read back first (§2.3, §2.4).
		r.verifyDirect(ctx, account)
	}
	// A bulk job goes first (bulk_intent.go): it begins, re-posts a lost answer or reads its outcomes; the rows it
	// holds before it leaves are its own, not single changes.
	r.drainBulkJobs(ctx, account)
	held, err := r.cfg.Store.BulkMailHeldOperations(ctx, account)
	if err != nil {
		return
	}
	records, err := r.cfg.Store.MailIntents(ctx, account, sqlite.MailIntentPending)
	if err != nil {
		return
	}
	blocked := map[string]bool{}
	var candidates []sqlite.MailIntentRecord
	for _, record := range records {
		if held[record.OperationID] {
			// Its target waits for the job, as for any older pending change.
			block(blocked, targets(record))
			continue
		}
		if record.Kind != sqlite.MailIntentCredentialPush && record.Route == nil {
			candidates = append(candidates, record)
		}
	}
	// In Node mode a run of archives (a large Done) goes as Node archives of up to ArchiveBatchChunk messages each,
	// not one operation per message.
	nodeMode := false
	if source, err := r.cfg.Store.AccountMailSourceOf(ctx, account); err == nil {
		nodeMode = source.IsNodeMode()
	}
	for index := 0; index < len(candidates); {
		record := candidates[index]
		if ctx.Err() != nil {
			return
		}
		rowTargets := targets(record)
		if anyBlocked(blocked, rowTargets) {
			block(blocked, rowTargets)
			index++
			continue
		}
		// Backing off after a transient deferral, or inside its undo window: skip it and later changes to its target.
		if r.isBackingOff(ctx, record) || r.notYetDue(record) {
			if r.notYetDue(record) {
				r.wake(account, *record.NotBefore)
			}
			block(blocked, rowTargets)
			index++
			continue
		}
		if nodeMode && record.Kind == sqlite.MailIntentArchive {
			run := r.archiveRun(ctx, candidates, index, blocked)
			index += len(run)
			// Each row's outcome is read as a single dispatch's: waiting rows block their target, a transient one
			// counts toward the head-stall bound, anything else (the Node unreachable) ends the pass.
			for _, row := range r.dispatchArchiveGroup(ctx, run) {
				r.ended(row.record.AccountID, row.result.dispatch)
				if row.result.dispatch.State != sqlite.MailIntentPending {
					r.clearStall(row.record.OperationID)
					continue
				}
				switch row.result.pending {
				case pendingTargetBlocked, pendingAwaitingLink:
					block(blocked, targets(row.record))
				case pendingTransient:
					if !r.stalled(row.record.OperationID) {
						return
					}
					block(blocked, targets(row.record))
				default:
					r.clearStall(row.record.OperationID)
					return
				}
			}
			continue
		}
		index++
		outcome := r.dispatchGuarded(ctx, record, nil)
		r.ended(record.AccountID, outcome.dispatch)
		if outcome.dispatch.State != sqlite.MailIntentPending {
			r.clearStall(record.OperationID)
			continue
		}
		switch outcome.pending {
		case pendingTargetBlocked, pendingAwaitingLink:
			block(blocked, rowTargets)
			continue
		case pendingTransient:
			if r.stalled(record.OperationID) {
				block(blocked, rowTargets)
				continue
			}
			return
		}
		r.clearStall(record.OperationID)
		return
	}
}

// stalled counts a transient pass of the head row; true once it has held the others back long enough.
func (r *Router) stalled(operationID string) bool {
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	stall, ok := r.headStalls[operationID]
	if !ok {
		stall = headStall{since: now}
	}
	stall.passes++
	r.headStalls[operationID] = stall
	return !(stall.passes < HeadStallPassLimit && now.Sub(stall.since) < HeadStallWindow)
}

func (r *Router) clearStall(operationID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.headStalls, operationID)
}

func anyBlocked(blocked map[string]bool, list []string) bool {
	return slices.ContainsFunc(list, func(t string) bool { return blocked[t] })
}

func block(blocked map[string]bool, list []string) {
	for _, t := range list {
		blocked[t] = true
	}
}

// waitsForEarlierChange runs right before a dispatch fixes its route. nil: the change may start, and it now holds
// its targets until its dispatch returns.
func (r *Router) waitsForEarlierChange(ctx context.Context, record sqlite.MailIntentRecord, route sqlite.MailIntentRoute,
	source sqlite.AccountMailSource) (*dispatchResult, error) {
	rowTargets := targets(record)
	r.mu.Lock()
	for _, t := range rowTargets {
		if holder, held := r.targetHolders[t]; held && holder != record.OperationID {
			r.mu.Unlock()
			waiting := pendingResult(r.waiting(record, waitingForEarlierChange), pendingTargetBlocked)
			return &waiting, nil
		}
	}
	r.mu.Unlock()
	older, err := r.cfg.Store.OlderPendingMailIntent(ctx, record.OperationID)
	if err != nil {
		return nil, err
	}
	if older != nil {
		// Its reason only while it is actually backing off.
		detail := waitingForEarlierChange
		if r.isBackingOff(ctx, *older) && older.DeferralReason != nil {
			detail = DeferralMessage(*older.DeferralReason) + " It will retry."
		}
		waiting := pendingResult(r.waiting(record, detail), pendingTargetBlocked)
		return &waiting, nil
	}
	// A bulk job's change to the message still runs on the Node (the job orders nothing there): wait for its outcome.
	if record.MessageID != nil {
		inFlight, err := r.cfg.Store.BulkMailChangeInFlight(ctx, *record.MessageID, record.OperationID)
		if err != nil {
			return nil, err
		}
		if inFlight {
			waiting := pendingResult(r.waiting(record, waitingForEarlierChange), pendingTargetBlocked)
			return &waiting, nil
		}
	}
	olders, err := r.olderNodeChanges(ctx, record, source)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, older := range olders {
		answered, known := r.nodeAnswers[older.record.OperationID]
		if !known || (answered && route == sqlite.MailIntentRouteDirect) {
			waiting := pendingResult(r.waiting(record, waitingForEarlierChange), pendingTargetBlocked)
			return &waiting, nil
		}
	}
	for _, t := range rowTargets {
		r.targetHolders[t] = record.OperationID
	}
	return nil, nil
}

type olderNodeChange struct {
	record sqlite.MailIntentRecord
	bytes  []byte
}

// olderNodeChanges are older `admitted` or `uncertain` Node changes to the record's targets with stored bytes
// signed for the account's Node and logical mailbox.
func (r *Router) olderNodeChanges(ctx context.Context, record sqlite.MailIntentRecord, source sqlite.AccountMailSource) ([]olderNodeChange, error) {
	nodeID, logical, ok := sourceBinding(source)
	if !ok {
		return nil, nil
	}
	rows, err := r.cfg.Store.MailIntents(ctx, record.AccountID, sqlite.MailIntentAdmitted, sqlite.MailIntentUncertain)
	if err != nil {
		return nil, err
	}
	rowTargets := targets(record)
	var out []olderNodeChange
	for _, row := range rows {
		if row.Route == nil || *row.Route != sqlite.MailIntentRouteNode || row.OperationID == record.OperationID || !drainsBefore(row, record) ||
			!slices.ContainsFunc(targets(row), func(t string) bool { return slices.Contains(rowTargets, t) }) {
			continue
		}
		stored, _, err := r.cfg.Store.MailIntentCanonicalOperation(ctx, row.OperationID)
		if err != nil {
			return nil, err
		}
		if stored == nil || !signedFor(stored, nodeID, logical) {
			continue
		}
		out = append(out, olderNodeChange{record: row, bytes: stored})
	}
	return out, nil
}

func drainsBefore(a, b sqlite.MailIntentRecord) bool {
	return a.CreatedAt < b.CreatedAt || (a.CreatedAt == b.CreatedAt && a.OperationID < b.OperationID)
}

// replayOlderNodeChanges replays, with their exact bytes, the older Node changes to the record's targets whose
// arrival this process hasn't seen, before the newer change: the first arrival fixes a change's order on the Node.
func (r *Router) replayOlderNodeChanges(ctx context.Context, record sqlite.MailIntentRecord, source sqlite.AccountMailSource, client NodeClient) error {
	olders, err := r.olderNodeChanges(ctx, record, source)
	if err != nil {
		return err
	}
	answers := map[string]nodeAnswer{}
	for _, older := range olders {
		r.mu.Lock()
		_, known := r.nodeAnswers[older.record.OperationID]
		r.mu.Unlock()
		if known || !r.claimRow(older.record.OperationID) {
			continue
		}
		func() {
			defer r.releaseRow(older.record.OperationID)
			current, err := r.cfg.Store.MailIntent(ctx, older.record.OperationID)
			if err != nil || current == nil || (current.State != sqlite.MailIntentAdmitted && current.State != sqlite.MailIntentUncertain) {
				return
			}
			answer, seen := answers[current.IdempotencyKey]
			if !seen {
				answer = r.post(ctx, older.bytes, current.IdempotencyKey, client)
				answers[current.IdempotencyKey] = answer
			}
			r.resolve(ctx, *current, answer)
		}()
	}
	return nil
}

func (r *Router) releaseTargets(operationID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for t, holder := range r.targetHolders {
		if holder == operationID {
			delete(r.targetHolders, t)
		}
	}
}

type timeDuration = time.Duration

// ended tells Config.Ended that a pass ended d's change (its state is final), outside the request that made it.
func (r *Router) ended(account string, d Dispatch) {
	if r.cfg.Ended != nil && terminal(d.State) {
		r.cfg.Ended(account, d)
	}
}

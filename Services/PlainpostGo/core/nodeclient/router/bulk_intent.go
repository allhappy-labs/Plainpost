package router

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	policy "github.com/allhappy-labs/plainpost/services/core/policy/schedule"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Bulk intents (#46; the store's #46 block, schema 33): a batch change of one kind (archive, delete, move, mark read,
// mark unread) over at least BulkIntentMinimum messages of one Node account in Node mode, whose Node lists
// bulk_mail_intents.v1, is one core intent that goes to the Node as ONE bulk_mail job, not one signed mutation per
// message. Each message keeps its journal row, so its presentation, its undo, its ordering and its outcome stay the
// row's; a pure Direct account (and a Node account in fallback) keeps the per-message route.
//
//   - Journal: the job and a `pending` row per message in one write, each shown at once; one undo entry covers every
//     row (IntentOptions.Undo). Inside the undo window each row is cancelled as any change is.
//   - Begin, once the window is over: the rows still pending whose message the mirror linked and that no earlier
//     change waits on are the job's (the others leave it and go on as single changes); the job is signed once, as a
//     schedule_job of kind bulk_mail due now, under a key derived from its ID, and stored with its rows `admitted` in
//     one write before it leaves. A lost answer replays those exact bytes, so the Node holds one job.
//   - Submitted: each pass reads POST /v1/bulk-mail-jobs/read and records every row whose messages ended: done →
//     confirmed, failed → failed (the Node's refusal), skipped (the Node's mailbox doesn't hold it) → failed as
//     unsynced. While some run, the pass asks to be woken again (bulkReadInterval).
//   - Undo after the window: the inverses of a bulk entry's rows go as bulk intents too (grouped by kind and folder),
//     and wait while the job still runs (BulkMailChangeInFlight).

// BulkIntentMinimum is the smallest batch that goes as a bulk job: below it the signed per-message path (and the
// archive batches) answer within the request; from it on a large selection, Get Me To Zero or an agent's batch is one
// Node request instead of one per message.
const BulkIntentMinimum = 50

// The outcome reads' pacing: every bulkReadInterval for the job's first bulkReadSlowAfter, then every
// bulkReadSlowInterval.
const (
	// BulkReadInterval is how soon a submitted job's outcomes are read again while it is young.
	BulkReadInterval     = 5 * time.Second
	bulkReadInterval     = BulkReadInterval
	bulkReadSlowAfter    = 2 * time.Minute
	bulkReadSlowInterval = 30 * time.Second
)

// ErrNotBulk: the batch doesn't go as a bulk job (too small, a kind or an account the bulk path doesn't take, a Node
// that doesn't list bulk_mail_intents.v1); the caller sends it per message.
var ErrNotBulk = errors.New("notBulk")

// BulkIntent is a batch change for PerformBulkIntent.
type BulkIntent struct {
	Account    string
	Kind       sqlite.MailIntentKind
	MessageIDs []string
	// Folder is a move's folder (required) or an archive's destination.
	Folder *string
	// JobID names the job ("": a fresh one); a caller that may retry the same batch passes a stable one.
	JobID string
	// OperationID is each message's row ID (nil, or a message it doesn't name: a fresh one).
	OperationID func(messageID string) string
	// Options: UndoWindow, Undo, UndoTitle, UndoEntryID and Actor, as for a single change (OperationID is unused).
	Options IntentOptions
}

// BulkDispatch is a bulk intent after it was journaled (and, with no window, begun): each message's row.
type BulkDispatch struct {
	JobID       string
	Dispatches  map[string]Dispatch
	UndoEntryID string
}

// BulkEligible says whether n messages of account changed by kind go as a bulk job now.
func (r *Router) BulkEligible(ctx context.Context, account string, kind sqlite.MailIntentKind, n int) bool {
	minimum := BulkIntentMinimum
	if r.cfg.BulkMinimum > 0 {
		minimum = r.cfg.BulkMinimum
	}
	if !sqlite.BulkIntentKind(kind) || n < minimum || n > policy.BulkMaxMessages {
		return false
	}
	source, err := r.cfg.Store.AccountMailSourceOf(ctx, account)
	if err != nil || !source.IsNodeMode() {
		return false
	}
	return r.nodeTakesBulk(ctx, source)
}

func (r *Router) nodeTakesBulk(ctx context.Context, source sqlite.AccountMailSource) bool {
	if source.NodeID == nil {
		return false
	}
	features, ok, err := r.cfg.Store.NodeFeatures(ctx, *source.NodeID)
	if err != nil || !ok {
		return false
	}
	for _, feature := range features {
		if feature == policy.BulkMailIntentsCapability {
			return true
		}
	}
	return false
}

// BulkJobKey is a bulk job's idempotency key, derived from its ID: the same on every retry.
func BulkJobKey(jobID string) string {
	return OperationIDDerivedFrom("plainpost.mail-intent.bulk-job\x00" + jobID)
}

// PerformBulkIntent journals in as one bulk intent and, when it has no undo window, begins it. Every message must be
// a stored message of in.Account (ErrMessageNotFound otherwise), each once; ErrNotBulk when the batch doesn't go as
// a bulk job (BulkEligible).
func (r *Router) PerformBulkIntent(ctx context.Context, in BulkIntent) (BulkDispatch, error) {
	folder := in.Folder
	if !validFolder(in.Kind, folder) {
		return BulkDispatch{}, ErrInvalidIntent
	}
	seen := map[string]bool{}
	var messages []string
	for _, id := range in.MessageIDs {
		if !seen[id] {
			seen[id] = true
			messages = append(messages, id)
		}
	}
	if !r.BulkEligible(ctx, in.Account, in.Kind, len(messages)) {
		return BulkDispatch{}, ErrNotBulk
	}
	if in.Options.Actor == nil {
		in.Options.Actor = ActorOf(ctx)
	}
	entries := make([]sqlite.JournalMailIntentEntry, 0, len(messages))
	for _, id := range messages {
		account, err := r.cfg.Store.AccountOfMessage(ctx, id)
		if err != nil {
			return BulkDispatch{}, err
		}
		if account != in.Account {
			return BulkDispatch{}, ErrMessageNotFound
		}
		operationID := ""
		if in.OperationID != nil {
			operationID = in.OperationID(id)
		}
		if operationID == "" {
			operationID = NewOperationID()
		}
		entries = append(entries, sqlite.JournalMailIntentEntry{OperationID: operationID, AccountID: in.Account, MessageID: id})
	}
	jobID := in.JobID
	if jobID == "" {
		jobID = "bk-" + NewOperationID()
	}
	var notBefore *float64
	if in.Options.UndoWindow > 0 {
		at := sqlite.TimeSeconds(r.now().Add(in.Options.UndoWindow))
		notBefore = &at
	}
	var journaled sqlite.BulkMailJobResult
	if err := r.apply(ctx, sqlite.FamilyBulk, journalOp("JournalBulkMailIntent", sqlite.JournalBulkMailIntentOp{JobID: jobID,
		IdempotencyKey: BulkJobKey(jobID), AccountID: in.Account, Kind: in.Kind, Folder: folder, Entries: entries, NotBefore: notBefore,
		Actor: in.Options.Actor, Now: r.seconds()}), &journaled); err != nil {
		if isRefusal(err, sqlite.RefusalInvalidMailIntent) {
			return BulkDispatch{}, ErrInvalidIntent
		}
		return BulkDispatch{}, err
	}
	r.changed()
	for _, record := range journaled.Records {
		r.showQueuedChange(ctx, record)
		r.showQueuedSeen(ctx, record)
	}
	if movesToInbox(in.Kind, folder) {
		r.keepFromAutoDone(ctx, messages...)
	}
	out := BulkDispatch{JobID: jobID, Dispatches: map[string]Dispatch{}, UndoEntryID: r.recordBulkUndo(ctx, in.Options, journaled.Records)}
	if journaled.Job.State == sqlite.BulkJobPending {
		if journaled.Job.NotBefore != nil && *journaled.Job.NotBefore > r.seconds() {
			r.wake(in.Account, *journaled.Job.NotBefore)
		} else {
			r.dispatchBulkJob(ctx, journaled.Job)
		}
	}
	for _, record := range journaled.Records {
		d := r.describeCurrent(ctx, record)
		d.UndoEntryID = out.UndoEntryID
		if record.MessageID != nil {
			out.Dispatches[*record.MessageID] = d
		}
	}
	return out, nil
}

// recordBulkUndo makes one undo entry for every row, in one write (IntentOptions.Undo).
func (r *Router) recordBulkUndo(ctx context.Context, options IntentOptions, records []sqlite.MailIntentRecord) string {
	undo := r.undoRequest(options, r.now())
	if undo == nil || len(records) == 0 {
		return ""
	}
	ops := make([]json.RawMessage, 0, len(records))
	for _, record := range records {
		if record.MessageID == nil {
			continue
		}
		raw, err := json.Marshal(journalOp("RecordUndoEntry", sqlite.RecordUndoEntryOp{Undo: *undo, OperationID: record.OperationID,
			AccountID: record.AccountID, Kind: record.Kind, MessageID: *record.MessageID, Actor: options.Actor, Now: r.seconds()}))
		if err != nil {
			return ""
		}
		ops = append(ops, raw)
	}
	if _, err := r.cfg.Store.ApplyOps(ctx, sqlite.FamilyDirect, ops, r.now); err != nil {
		return ""
	}
	return undo.EntryID
}

// drainBulkJobs runs the account's live jobs: a pending one once its window is over, a dispatching one's lost answer
// again, a submitted one's outcomes. It runs at the head of DispatchPending and SettleAdmitted.
func (r *Router) drainBulkJobs(ctx context.Context, account string) {
	jobs, err := r.cfg.Store.BulkMailJobs(ctx, account, sqlite.BulkJobPending, sqlite.BulkJobDispatching, sqlite.BulkJobSubmitted)
	if err != nil {
		return
	}
	// The jobs that left first: an outcome read may end the change a pending job's message waits on.
	// An account that left its Node (released to Direct): a job that left is no longer read, and its rows were marked
	// unconfirmed with the release; it ends failed. A pending one dissolves when it is begun.
	if source, err := r.cfg.Store.AccountMailSourceOf(ctx, account); err == nil && !source.IsNodeBacked() {
		for _, job := range jobs {
			if job.State == sqlite.BulkJobDispatching || job.State == sqlite.BulkJobSubmitted {
				if r.claimJob(job.JobID) {
					r.endBulkRows(ctx, job, func(sqlite.BulkMailMember) (sqlite.MailIntentState, string) { return sqlite.MailIntentUncertain, "" })
					_ = r.apply(ctx, sqlite.FamilyBulk, journalOp("SetBulkMailJobState", sqlite.SetBulkMailJobStateOp{JobID: job.JobID,
						From: job.State, State: sqlite.BulkJobFailed, Now: r.seconds()}), nil)
					r.releaseJob(job.JobID)
				}
			}
		}
	}
	for _, job := range jobs {
		if ctx.Err() != nil {
			return
		}
		switch job.State {
		case sqlite.BulkJobDispatching:
			r.sendBulkJob(ctx, job)
		case sqlite.BulkJobSubmitted:
			if job.NextReadAt != nil && *job.NextReadAt > r.seconds() {
				r.wake(account, *job.NextReadAt)
				continue
			}
			r.readBulkJob(ctx, job)
		}
	}
	for _, job := range jobs {
		if ctx.Err() != nil || job.State != sqlite.BulkJobPending {
			continue
		}
		if job.NotBefore != nil && *job.NotBefore > r.seconds() {
			r.wake(account, *job.NotBefore)
			continue
		}
		r.dispatchBulkJob(ctx, job)
	}
}

// claimJob is single flight per job.
func (r *Router) claimJob(jobID string) bool { return r.claimRow("bulk:" + jobID) }
func (r *Router) releaseJob(jobID string)    { r.releaseRow("bulk:" + jobID) }

// bulkAction is the bulk_mail payload's action and destination for a job of kind with folder.
func bulkAction(kind sqlite.MailIntentKind, folder *string) (action, destination string) {
	switch kind {
	case sqlite.MailIntentArchive:
		if folder != nil {
			// An archive to a chosen folder is a move there (the Node's archive takes its Archive role).
			return policy.BulkActionMove, *folder
		}
		return policy.BulkActionArchive, ""
	case sqlite.MailIntentDelete:
		return policy.BulkActionDelete, ""
	case sqlite.MailIntentMove:
		return policy.BulkActionMove, *folder
	case sqlite.MailIntentMarkRead:
		return policy.BulkActionMarkRead, ""
	}
	return policy.BulkActionMarkUnread, ""
}

// dispatchBulkJob begins a pending job whose window is over (or dissolves it, so its rows go on as single changes).
func (r *Router) dispatchBulkJob(ctx context.Context, job sqlite.BulkMailJobRecord) {
	if !r.claimJob(job.JobID) {
		return
	}
	defer r.releaseJob(job.JobID)
	if !r.ensureRecovered(ctx) {
		return
	}
	end := func(state sqlite.BulkMailJobState) {
		if r.apply(ctx, sqlite.FamilyBulk, journalOp("SetBulkMailJobState", sqlite.SetBulkMailJobStateOp{JobID: job.JobID,
			From: sqlite.BulkJobPending, State: state, Now: r.seconds()}), nil) == nil {
			r.changed()
		}
	}
	source, err := r.cfg.Store.AccountMailSourceOf(ctx, job.AccountID)
	if err != nil {
		return
	}
	// In fallback, or a Node that no longer takes bulk intents: the rows go as single changes, Direct or Node.
	if !source.IsNodeMode() || !r.nodeTakesBulk(ctx, source) {
		end(sqlite.BulkJobDissolved)
		return
	}
	nodeID, logical, ok := sourceBinding(source)
	if !ok {
		end(sqlite.BulkJobDissolved)
		return
	}
	members, err := r.cfg.Store.BulkMailJobMembers(ctx, job.JobID)
	if err != nil {
		return
	}
	// The rows still pending are the job's when their message is linked and nothing earlier waits on it.
	var carried []sqlite.BulkMailMember
	live := 0
	for _, member := range members {
		record, err := r.cfg.Store.MailIntent(ctx, member.OperationID)
		if err != nil {
			return
		}
		if record == nil || record.State != sqlite.MailIntentPending || record.Route != nil || record.MessageID == nil {
			continue
		}
		live++
		inFlight, err := r.cfg.Store.BulkMailChangeInFlight(ctx, *record.MessageID, record.OperationID)
		if err != nil {
			return
		}
		if inFlight {
			// An earlier bulk change to the message still runs on the Node: the whole job waits for it.
			r.wake(job.AccountID, r.seconds()+bulkReadInterval.Seconds())
			return
		}
		if older, err := r.cfg.Store.OlderPendingMailIntent(ctx, record.OperationID); err != nil || older != nil {
			continue
		}
		if r.targetHeld(targets(*record), record.OperationID) {
			continue
		}
		nodeIDs, err := r.cfg.Store.NodeMessageIDsFor(ctx, *record.MessageID, record.OperationID, record.Kind)
		if err != nil || len(nodeIDs) == 0 {
			continue
		}
		carried = append(carried, sqlite.BulkMailMember{OperationID: record.OperationID, NodeMessageIDs: nodeIDs})
	}
	if len(carried) == 0 {
		if live == 0 {
			end(sqlite.BulkJobCancelled)
		} else {
			end(sqlite.BulkJobDissolved)
		}
		return
	}
	action, destination := bulkAction(job.Kind, job.Folder)
	payload, carried := bulkPayload(action, destination, carried)
	if payload == nil {
		end(sqlite.BulkJobDissolved)
		return
	}
	client, ok := r.client(ctx, job.AccountID, nodeID)
	if !ok || !r.settleRetainedReceipt(ctx, client) {
		return
	}
	signed, refused, unreachable := r.signBulkJob(ctx, job.JobID, job.IdempotencyKey, payload, client, logical)
	switch {
	case unreachable:
		return
	case refused != "":
		end(sqlite.BulkJobDissolved)
		return
	}
	var begun sqlite.BulkMailJobResult
	if err := r.apply(ctx, sqlite.FamilyBulk, journalOp("BeginBulkMailJob", sqlite.BeginBulkMailJobOp{JobID: job.JobID, Carried: carried,
		CanonicalOperation: signed, IdempotencyKey: job.IdempotencyKey, Now: r.seconds()}), &begun); err != nil {
		return
	}
	r.changed()
	r.postBulkJob(ctx, begun.Job, client, logical)
}

// targetHeld: another change to one of the targets began in this router with no recorded outcome.
func (r *Router) targetHeld(list []string, operationID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, t := range list {
		if holder, held := r.targetHolders[t]; held && holder != operationID {
			return true
		}
	}
	return false
}

// bulkPayload is the job's payload over carried's Node messages (sorted, each once), and the members it carries: a
// selection over the payload's bounds keeps the members that fit, in order (the rest go on as single changes).
func bulkPayload(action, destination string, carried []sqlite.BulkMailMember) ([]byte, []sqlite.BulkMailMember) {
	for len(carried) > 0 {
		set := map[string]bool{}
		for _, member := range carried {
			for _, id := range member.NodeMessageIDs {
				set[id] = true
			}
		}
		ids := make([]string, 0, len(set))
		for id := range set {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		if len(ids) <= policy.BulkMaxMessages {
			if payload, err := policy.EncodeBulkMessagesPayload(action, destination, ids); err == nil {
				return payload, carried
			}
		}
		carried = carried[:len(carried)*9/10]
	}
	return nil, nil
}

// signBulkJob signs the job's schedule_job, due now. refused is a refusal's copy (nothing was sent); unreachable: try
// again later.
func (r *Router) signBulkJob(ctx context.Context, jobID, key string, payload []byte, client NodeClient,
	logical identity.LogicalMailboxID) (signed []byte, refused string, unreachable bool) {
	variant, err := wire.ScheduleJobVariant(jobID, wire.BulkMailJobKind, r.now(), payload)
	if err != nil {
		return nil, r.cfg.Wording.refused(), false
	}
	operation, err := wire.NewScheduledJobOperation(key, logical, wire.ScheduleJob, variant)
	if err != nil {
		return nil, r.cfg.Wording.refused(), false
	}
	encoder := wire.NewEncoder(client)
	encoder.SetWording(wire.Wording{Hosted: r.cfg.Wording.Hosted})
	signed, err = encoder.ScheduledJobOperation(ctx, operation)
	if err == nil {
		return signed, "", false
	}
	encoded := r.classifyEncodeFailure(err)
	if encoded.refused != "" {
		return nil, encoded.refused, false
	}
	return nil, "", true
}

// sendBulkJob posts a dispatching job's stored bytes again (its answer was lost).
func (r *Router) sendBulkJob(ctx context.Context, job sqlite.BulkMailJobRecord) {
	if !r.claimJob(job.JobID) {
		return
	}
	defer r.releaseJob(job.JobID)
	client, logical, ok := r.bulkClient(ctx, job)
	if !ok || !r.settleRetainedReceipt(ctx, client) {
		return
	}
	current, err := r.cfg.Store.BulkMailJob(ctx, job.JobID)
	if err != nil || current == nil || current.State != sqlite.BulkJobDispatching {
		return
	}
	r.postBulkJob(ctx, *current, client, logical)
}

// bulkClient is the reachable client of the job's Node, while the account still follows the Node it was signed for.
func (r *Router) bulkClient(ctx context.Context, job sqlite.BulkMailJobRecord) (NodeClient, identity.LogicalMailboxID, bool) {
	source, err := r.cfg.Store.AccountMailSourceOf(ctx, job.AccountID)
	if err != nil || !source.IsNodeBacked() {
		return nil, identity.LogicalMailboxID{}, false
	}
	nodeID, logical, ok := sourceBinding(source)
	if !ok || (job.CanonicalOperation != nil && !signedFor(job.CanonicalOperation, nodeID, logical)) {
		return nil, identity.LogicalMailboxID{}, false
	}
	client, ok := r.client(ctx, job.AccountID, nodeID)
	return client, logical, ok
}

// postBulkJob posts a dispatching job's bytes and records the Node's answer. A 409 is replayed once with the exact
// bytes; a `conflicted` answer because the authority epoch moved is signed again once, under a new key, stored before
// it leaves.
func (r *Router) postBulkJob(ctx context.Context, job sqlite.BulkMailJobRecord, client NodeClient, logical identity.LogicalMailboxID) {
	answer := r.post(ctx, job.CanonicalOperation, job.IdempotencyKey, client)
	if answer.conflict {
		answer = r.post(ctx, job.CanonicalOperation, job.IdempotencyKey, client)
	}
	if answer.state == "conflicted" && r.authorityEpochMoved(ctx, job.CanonicalOperation, client, logical) {
		if payload, ok := bulkJobPayload(job.CanonicalOperation); ok {
			newKey := rekey(job.IdempotencyKey)
			if signed, _, _ := r.signBulkJob(ctx, job.JobID, newKey, payload, client, logical); signed != nil {
				var moved sqlite.BulkMailJobResult
				if err := r.apply(ctx, sqlite.FamilyBulk, journalOp("SetBulkMailJobState", sqlite.SetBulkMailJobStateOp{JobID: job.JobID,
					From: sqlite.BulkJobDispatching, State: sqlite.BulkJobDispatching, CanonicalOperation: signed, IdempotencyKey: newKey,
					Now: r.seconds()}), &moved); err == nil {
					job = moved.Job
					answer = r.post(ctx, job.CanonicalOperation, job.IdempotencyKey, client)
					if answer.conflict {
						answer = r.post(ctx, job.CanonicalOperation, job.IdempotencyKey, client)
					}
				}
			}
		}
	}
	r.recordBulkAnswer(ctx, job, answer)
}

// bulkJobPayload is the payload a signed schedule_job carries.
func bulkJobPayload(signed []byte) ([]byte, bool) {
	operation, err := wire.DecodeOperation(signed)
	if err != nil {
		return nil, false
	}
	var variant struct {
		Payload string `json:"payload"`
	}
	if json.Unmarshal(operation.Variant, &variant) != nil {
		return nil, false
	}
	payload, err := base64.RawURLEncoding.Strict().DecodeString(variant.Payload)
	return payload, err == nil
}

// recordBulkAnswer records the Node's answer to a dispatching job: applied (or a replay's) → submitted, its outcomes
// read from now on; rejected, conflicted or a refusal → failed with each row; anything else (a lost answer) leaves it
// dispatching, to be posted again.
func (r *Router) recordBulkAnswer(ctx context.Context, job sqlite.BulkMailJobRecord, answer nodeAnswer) {
	now := r.seconds()
	switch {
	case answer.state == "applied":
		next := now + bulkReadInterval.Seconds()
		if r.apply(ctx, sqlite.FamilyBulk, journalOp("SetBulkMailJobState", sqlite.SetBulkMailJobStateOp{JobID: job.JobID,
			From: sqlite.BulkJobDispatching, State: sqlite.BulkJobSubmitted, NextReadAt: &next, Now: now}), nil) == nil {
			r.changed()
			r.wake(job.AccountID, next)
		}
	case answer.state == "rejected" || answer.state == "conflicted" || answer.refused != "":
		failure := answer.refused
		if failure == "" {
			failure = r.cfg.Wording.refused()
		}
		if r.apply(ctx, sqlite.FamilyBulk, journalOp("SetBulkMailJobState", sqlite.SetBulkMailJobStateOp{JobID: job.JobID,
			From: sqlite.BulkJobDispatching, State: sqlite.BulkJobFailed, Now: now}), nil) != nil {
			return
		}
		r.changed()
		r.endBulkRows(ctx, job, func(sqlite.BulkMailMember) (sqlite.MailIntentState, string) { return sqlite.MailIntentFailed, failure })
	default:
		r.wake(job.AccountID, now+bulkReadInterval.Seconds())
	}
}

// readBulkJob reads a submitted job's outcomes and records each row whose messages ended.
func (r *Router) readBulkJob(ctx context.Context, job sqlite.BulkMailJobRecord) {
	if !r.claimJob(job.JobID) {
		return
	}
	defer r.releaseJob(job.JobID)
	client, logical, ok := r.bulkClient(ctx, job)
	if !ok {
		return
	}
	body, err := wire.EncodeBulkMailJobRead(logical, job.JobID)
	if err != nil {
		return
	}
	now := r.seconds()
	again := func() {
		interval := bulkReadInterval
		if now-job.UpdatedAt > bulkReadSlowAfter.Seconds() && now-job.CreatedAt > bulkReadSlowAfter.Seconds() {
			interval = bulkReadSlowInterval
		}
		next := now + interval.Seconds()
		_ = r.apply(ctx, sqlite.FamilyBulk, journalOp("SetBulkMailJobState", sqlite.SetBulkMailJobStateOp{JobID: job.JobID,
			From: sqlite.BulkJobSubmitted, State: sqlite.BulkJobSubmitted, NextReadAt: &next, Now: job.UpdatedAt}), nil)
		r.wake(job.AccountID, next)
	}
	response, err := client.Send(ctx, nodeclient.Request{Method: http.MethodPost, Path: wire.BulkMailJobReadPath, Body: body})
	if err != nil {
		again()
		return
	}
	if response.Status == http.StatusNotFound {
		// The Node no longer holds the job (restored from a backup taken before it): what it did is unknown.
		r.finishBulkJob(ctx, job, sqlite.BulkJobFailed, func(sqlite.BulkMailMember) (sqlite.MailIntentState, string) {
			return sqlite.MailIntentUncertain, ""
		})
		return
	}
	read, err := wire.DecodeBulkMailJob(response.Body)
	if response.Status != http.StatusOK || err != nil || read.JobID != job.JobID {
		again()
		return
	}
	terminalJob := read.State == "done" || read.State == "failed" || read.State == "cancelled"
	unsynced := r.cfg.Wording.unsynced()
	refused := r.cfg.Wording.refused()
	outcome := func(member sqlite.BulkMailMember) (sqlite.MailIntentState, string) {
		done, failed, skipped, queued := 0, 0, 0, 0
		for _, id := range member.NodeMessageIDs {
			switch read.Outcomes[id] {
			case wire.BulkMessageDone:
				done++
			case wire.BulkMessageFailed:
				failed++
			case wire.BulkMessageSkipped:
				skipped++
			default:
				queued++
			}
		}
		switch {
		case queued > 0 && !terminalJob:
			return "", ""
		case failed > 0:
			return sqlite.MailIntentFailed, refused
		case done > 0:
			return sqlite.MailIntentConfirmed, ""
		case skipped > 0:
			return sqlite.MailIntentFailed, unsynced
		}
		// The job ended without this message's outcome (cancelled on the Node, or failed before its first run).
		return sqlite.MailIntentFailed, refused
	}
	if open := r.endBulkRows(ctx, job, outcome); open > 0 {
		again()
		return
	}
	state := sqlite.BulkJobDone
	if read.State != "done" {
		state = sqlite.BulkJobFailed
	}
	r.finishBulkJob(ctx, job, state, nil)
}

// finishBulkJob ends a submitted job, after ending its rows still admitted with outcome (nil: none is left).
func (r *Router) finishBulkJob(ctx context.Context, job sqlite.BulkMailJobRecord, state sqlite.BulkMailJobState,
	outcome func(sqlite.BulkMailMember) (sqlite.MailIntentState, string)) {
	if outcome != nil {
		r.endBulkRows(ctx, job, outcome)
	}
	if r.apply(ctx, sqlite.FamilyBulk, journalOp("SetBulkMailJobState", sqlite.SetBulkMailJobStateOp{JobID: job.JobID,
		From: sqlite.BulkJobSubmitted, State: state, Now: r.seconds()}), nil) == nil {
		r.changed()
	}
}

// endBulkRows records outcome for each of the job's rows still admitted ("" leaves it running) and returns how many
// still run.
func (r *Router) endBulkRows(ctx context.Context, job sqlite.BulkMailJobRecord, outcome func(sqlite.BulkMailMember) (sqlite.MailIntentState, string)) int {
	members, err := r.cfg.Store.BulkMailJobMembers(ctx, job.JobID)
	if err != nil {
		return 1
	}
	open := 0
	for _, member := range members {
		record, err := r.cfg.Store.MailIntent(ctx, member.OperationID)
		if err != nil || record == nil || record.State != sqlite.MailIntentAdmitted {
			continue
		}
		state, failure := outcome(member)
		if state == "" {
			open++
			continue
		}
		if !r.claimRow(record.OperationID) {
			open++
			continue
		}
		result := OutcomeConfirmed
		switch state {
		case sqlite.MailIntentFailed:
			result = OutcomeFailed
		case sqlite.MailIntentUncertain:
			result = OutcomeUncertain
		}
		d := r.recordOutcome(ctx, *record, state, result, failure, nil)
		r.releaseRow(record.OperationID)
		r.ended(record.AccountID, d)
		if terminal(d.State) {
			r.markReported(ctx, record.OperationID)
		}
	}
	return open
}

// attachBulkReceipt settles a retained receipt that answers a dispatching job; false when key names no job.
func (r *Router) attachBulkReceipt(ctx context.Context, receipt wire.MutationResult) bool {
	job, err := r.cfg.Store.BulkMailJobByKey(ctx, receipt.IdempotencyKey)
	if err != nil || job == nil {
		return false
	}
	if job.State == sqlite.BulkJobDispatching && r.claimJob(job.JobID) {
		defer r.releaseJob(job.JobID)
		r.recordBulkAnswer(ctx, *job, nodeAnswer{state: receipt.State})
	}
	return true
}

// ResumeBulk asks for a pass over every account with a live bulk job, when it is due (a restart).
func (r *Router) ResumeBulk(ctx context.Context) {
	if r.cfg.Wake == nil {
		return
	}
	accounts, err := r.cfg.Store.AccountsWithBulkWork(ctx)
	if err != nil {
		return
	}
	for account, due := range accounts {
		r.wake(account, max(due, r.seconds()))
	}
}

package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/allhappy-labs/plainpost/services/core/policy/triage"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// Account deletion's mail purge (ST-10, owner decision 2026-11-21: hide at once, then delete in batches).
//
// One transaction for the whole purge held the writer for seconds (20k messages: 8.2 s on the audit's Mac). The
// purge now runs in three kinds of transaction, each short:
//
//  1. Hide (the PurgeAccountMail op itself, in its op list's transaction): the source fence, then the account's row
//     in core_account_purges and its recorded deletion (core_account_deletions, CR-5) if none is, then everything of the account that isn't mail: its source and the store_split
//     cascade, drafts, send requests, labels, rules, preferences, jobs, snoozes, mailboxes and search state. From
//     this commit on every read leaves the account's mail out (account_hide.go), so it is never seen half removed.
//  2. Batches (purgeAccountBatch), each at most purgeBatchSize messages (and at most purgeMovesPerBatch of them
//     moved), then purgeBatchSize threads and Node mirror links: a message no other account keeps goes with its
//     search row, memberships and mirror links; one another account holds or owns moves to that account, as before.
//     An account whose own purge is pending keeps nothing. Each batch logs `removed` for its messages, so a host
//     clears its own rows of them from the change feed whichever run removed them, and adds them to
//     core_account_purge_messages.
//  3. Finish (purgeAccountFinish): once nothing of the account's mail is left, the carried orphans go and the
//     account's row with them, in one transaction that checks again that nothing came back meanwhile.
//
// The purge is resumable because it runs under the account's recorded deletion: a crash, a quit or a failed batch
// leaves both rows, and the writer's next open (core/ffi resumeAccountDeletions) or the next DeleteAccount finishes
// the deletion, whose first step is this op again: the fence is skipped while the purge is pending, the remaining
// batches run, and the result reports what every run removed. That is the one resume path; a write that adds the
// account again (finishPurgesBeforeSourceWrites) only drains a purge still pending first, so the new account never
// mixes with the old one's rows. Both tables are durable, so a schema bump or reset meanwhile keeps them, and the
// resumed purge sweeps the carried rows of the account's messages.
//
// A batch that fails is not retried as it was: the next one is half its size, down to one message, so the message it
// fails on is found; a batch of one that fails again drops its message (removed as if no other account held it: the
// mail tables are a cache, and another account's sync fetches its copy again). So a purge always ends, and neither
// the deletion's resume nor adding the account again waits on one message forever.
//
// The log (core_account_purge_messages) is what the Swift part of a deletion needs (LocalAccountDeletion: a removed
// message's Swift rows and embeddings go, a moved one loses its Auto Drafts): the PurgeAccountMail op reports every
// message the log holds, whichever run removed it, and empties it; adding the account again clears it.
//
// Adding the account again while its purge is pending: a write that gives the account a source (CacheAccountSetup,
// CreateNodeBackedAccount, ReplaceMailSource, ReleaseNodeBackedAccountToDirect) first finishes the purge, so the new
// account starts empty and never shares a row with the old one; AdoptImplicitDirectSources leaves a purging account
// alone. Mail written for the account meanwhile (a sync still running) is hidden and goes with the next batches.

// purgeBatchSize is how many messages (then threads) one batch transaction removes: about 50 ms of writer time on
// a Linux worker with real-size rows (TestPurgeAccountMailTiming).
const purgeBatchSize = 500

// A batch's `removed` entry names each of its messages (a change over store.ChangeIDsBound names none), so a host
// clears its own rows of them: the batch stays within the bound.
var _ = [store.ChangeIDsBound - purgeBatchSize]struct{}{}

// purgeMovesPerBatch bounds a batch's moved messages (a message another account holds): each is rethreaded and
// re-indexed under its new account, about 1 ms apiece, where a removed one costs a tenth of that. A batch plans its
// messages in order and stops at the bound, so the rest wait for the next batch unplanned.
const purgeMovesPerBatch = 25

// Test hooks: purgeBatchHook hears each batch transaction's duration; purgeBatchGate runs before each batch (n from
// 0), and its error stops the purge there, as a crash or a quit would; purgeSurgeryFault, when it returns an error
// for a message, fails the batch that plans it, as a message no batch can move would.
var (
	purgeBatchHook    func(stage string, held time.Duration)
	purgeBatchGate    func(accountID string, n int) error
	purgeSurgeryFault func(messageID string) error
)

// SetPurgeBatchGateForTest sets purgeBatchGate for another package's test (core/ffi's resume of a deletion whose
// purge stopped between batches) and returns what restores it. Never called outside tests.
func SetPurgeBatchGateForTest(gate func(accountID string, batch int) error) (restore func()) {
	previous := purgeBatchGate
	purgeBatchGate = gate
	return func() { purgeBatchGate = previous }
}

// purgeAccountMail is the PurgeAccountMail op: the purge's hide step (above). Its result names the drafts and labels
// it deleted; ApplyOps then runs the batches and adds the messages the log holds (completePurges).
func purgeAccountMail(o *OpTx, in PurgeAccountMailOp) (any, error) {
	accountID := in.AccountID
	if accountID == "" {
		return nil, &InvalidOpError{Message: "PurgeAccountMail needs an accountID"}
	}
	pending, err := accountPurgePending(o.Ctx, o.Tx, accountID)
	if err != nil {
		return nil, err
	}
	// The source fence. A pending purge passed it when it began; its source is gone since. A missing source passes
	// it too: an earlier run purged it and its deletion's later steps didn't finish.
	var source *int64
	if !pending {
		var kind string
		var generation int64
		err := o.QueryRow(`SELECT kind, generation FROM account_mail_sources WHERE account_id = ?`, accountID).Scan(&kind, &generation)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return nil, err
		case in.ExpectedDirectGeneration != nil && (kind != sourceDirect || generation != *in.ExpectedDirectGeneration),
			in.ExpectedNodeGeneration != nil && (kind != sourceNodeBacked || generation != *in.ExpectedNodeGeneration):
			return nil, Refuse(RefusalGenerationConflict, "the account's mail source changed")
		default:
			source = &generation
		}
	}
	if _, err := o.Exec(`INSERT INTO core_account_purges (account_id, started_at) VALUES (?, ?)
		ON CONFLICT(account_id) DO NOTHING`, accountID, o.Seconds()); err != nil {
		return nil, err
	}
	// Every purge runs under a recorded deletion (CR-5), which resumes it: DeleteAccount recorded one first; a host's
	// PurgeAccountMail before its DeleteAccount records it here, so a quit before the DeleteAccount is finished too.
	if err := recordPurgeDeletion(o, accountID, source); err != nil {
		return nil, err
	}
	result := PurgeAccountMailResult{Kind: "PurgeAccountMailResult", RemovedMessageIDs: []string{},
		PreservedMessageIDs: []string{}, DraftIDs: []string{}, LabelIDs: []string{}}
	if err := purgeAccountState(o, accountID, &result); err != nil {
		return nil, err
	}
	if len(result.DraftIDs) > 0 {
		o.Changed(ChangeDraftDeleted, result.DraftIDs...)
	}
	// The views reload: the account's mail is hidden from now on.
	o.Changed(ChangeAccounts, accountID)
	o.Changed(ChangeMailbox)
	return result, nil
}

// purgeAccountState removes what the account has besides its mail (the hide step's part): what deleteAccountData
// removed of the moved tables apart from messages, memberships and threads.
func purgeAccountState(o *OpTx, accountID string, result *PurgeAccountMailResult) error {
	if err := purgeAccountRuleRuns(o, accountID); err != nil {
		return err
	}
	var err error
	if result.DraftIDs, err = purgeStrings(o, `SELECT id FROM drafts WHERE ownership_kind = 'account' AND owner_account_id = ? ORDER BY id`, accountID); err != nil {
		return err
	}
	if result.LabelIDs, err = purgeStrings(o, `SELECT id FROM mail_labels WHERE scope_account_id = ? ORDER BY id`, accountID); err != nil {
		return err
	}
	// The sync state of the account's definitions (P6-u3, as the app DB's deletion did): the waiting changes and
	// the Node's side of its rules and its labels' splits, and every waiting or parked record naming the account. The
	// Node keeps its own copies; they come back with the re-pull below once an account is added again.
	if err := forgetAccountDefinitionSync(o, accountID, result.LabelIDs); err != nil {
		return err
	}
	for _, statement := range []string{
		`DELETE FROM mail_rule_message_actions WHERE account_id = ?`,
		`DELETE FROM send_requests WHERE ownership_kind = 'account' AND owner_account_id = ?`,
		`DELETE FROM drafts WHERE ownership_kind = 'account' AND owner_account_id = ?`,
		`DELETE FROM mailbox_sync_preferences WHERE account_id = ?`,
		`DELETE FROM mailbox_sync_state WHERE account_id = ?`,
		`DELETE FROM sync_preferences WHERE account_id = ?`,
		`DELETE FROM mail_labels WHERE scope_account_id = ?`,
		`DELETE FROM auto_done_log WHERE account_id = ?`,
		// Its activity log entries (TF-14, activity.go): the log goes with what it describes.
		`DELETE FROM core_activity WHERE account_id = ?`,
		// The definitions the app DB cascaded from accounts(id) (P6-u2).
		`DELETE FROM core_mail_rules WHERE scope_account_id = ?`,
		`DELETE FROM core_reminder_return_messages WHERE account_id = ?`,
		`DELETE FROM core_reminder_returns WHERE account_id = ?`,
		`DELETE FROM core_inbox_notification_policies WHERE account_id = ?`,
		// The account's local jobs (P6-j), and the retries of its Sent copies, which hold the sent bytes.
		`DELETE FROM core_jobs WHERE account_id = ?`,
		`DELETE FROM core_mutations WHERE account_id = ? AND kind = 'sentCopyAppend'`,
		// Its snoozes on this device (P6-d1g).
		`DELETE FROM core_direct_snoozed_messages WHERE job_id IN (SELECT job_id FROM core_direct_snoozes WHERE account_id = ?)`,
		`DELETE FROM core_direct_snoozes WHERE account_id = ?`,
		// Its sync health and activity (sync_health.go).
		`DELETE FROM core_store_meta WHERE key = '` + syncStatusMetaPrefix + `' || ?`,
		// Its time-based Keep on this device window (device_accounts.go).
		`DELETE FROM core_store_meta WHERE key = '` + syncKeepDaysMetaPrefix + `' || ?`,
		`DELETE FROM core_store_meta WHERE key = '` + legacySyncKeepDaysMetaPrefix + `' || ?`,
		// Its Direct mailboxes' older-mail paging and server counts (direct_older_mail.go).
		`DELETE FROM core_store_meta WHERE key = '` + directPagingKeyPrefix + `' || ?`,
		// Its Sync Node Inbox conversations (server_unread.go).
		`DELETE FROM core_store_meta WHERE key = '` + nodeMirrorInboxConversationsKeyPrefix + `' || ?`,
		// Its folders and search state: the messages that stay move to another account's folder.
		`DELETE FROM mailboxes WHERE account_id = ?`,
		`DELETE FROM mail_search_state WHERE account_id = ?`,
	} {
		if _, err := o.Exec(statement, accountID); err != nil {
			return err
		}
	}
	if err := forgetReminderReturnsOfAccount(o, accountID); err != nil {
		return err
	}
	// Once an account is added again, the kinds whose rows went are pulled from the Node again (P6-u1); a label's
	// splits too, as the app DB does for an account with labels.
	repull := slices.Clone(repullKindsAfterAccountRemoval)
	if len(result.LabelIDs) > 0 {
		repull = append(repull, triage.SplitRecordKind)
	}
	if err := scheduleUserRecordRepull(o, accountID, repull); err != nil {
		return err
	}
	for _, table := range accountCascadeTables {
		if table == "node_mirror_message_links" {
			continue // one per message of a Node-backed account (and its copies' links): the batches remove them
		}
		if _, err := o.Exec(`DELETE FROM `+table+` WHERE account_id = ?`, accountID); err != nil {
			return err
		}
	}
	// The mirror's backfill position is beside its bootstrap row (node_mirror_backfill.go).
	if err := deleteNodeMirrorBackfill(o, accountID); err != nil {
		return err
	}
	// The account's calendar goes after the purge, in core-calendar.sqlite (P7-u3): the obligation commits with the
	// hide, so a calendar that can't erase now (or a process exit first) is erased at the next writer start. The
	// account has no source and no mailbox from this commit on, so the sweep doesn't read it as added again.
	return recordCalendarErasure(o, accountID)
}

// purgeAccountRuleRuns is the rule-run surgery for the core's runs (#82; the app DB's mail_rule_runs was the Swift
// half's): the account's items go, a run loses them from its counts, and a run left with none goes. A run of only the
// account's items that still holds a request for its Node goes with it (the request is about that account's mail).
func purgeAccountRuleRuns(o *OpTx, accountID string) error {
	affected, err := purgeStrings(o, `SELECT DISTINCT run_id FROM mail_rule_run_items WHERE owner_account_id = ? ORDER BY run_id`, accountID)
	if err != nil {
		return err
	}
	if _, err := o.Exec(`DELETE FROM mail_rule_run_items WHERE owner_account_id = ?`, accountID); err != nil {
		return err
	}
	for _, runID := range affected {
		var left, enqueued int64
		if err := o.QueryRow(`SELECT count(*), count(*) FILTER (WHERE state IN ('enqueued', 'completed')) FROM mail_rule_run_items
            WHERE run_id = ?`, runID).Scan(&left, &enqueued); err != nil {
			return err
		}
		if left > 0 {
			if _, err := o.Exec(`UPDATE core_mail_rule_runs SET total_items = ?, enqueued_items = MIN(enqueued_items, ?) WHERE id = ?`,
				left, enqueued, runID); err != nil {
				return err
			}
			continue
		}
		if _, err := o.Exec(`DELETE FROM core_mail_rule_runs WHERE id = ?`, runID); err != nil {
			return err
		}
		if _, err := o.Exec(`DELETE FROM core_user_record_outbox WHERE kind = ? AND record_id = ?`, rules.ApplyRecordKind, runID); err != nil {
			return err
		}
	}
	return nil
}

type purgeSurgery struct {
	messageID   string
	preserve    bool
	retainedID  string
	mailboxPath string
	// alsoPurging: the message's owner, when that account's own purge is pending (it can't keep the message, so
	// this purge removes it, and logs it for that account's deletion too).
	alsoPurging string
}

// purgeBatchResult is what one batch did.
type purgeBatchResult struct {
	removed, preserved []string
	threads            int
	candidates         []string
}

// purgeAccountBatch removes or moves at most limit of the account's messages (LocalAccountDeletion's message
// surgery: every message the account owns, is in a thread of, or has a membership of) and, once none is left, at
// most limit of its threads. Done: nothing of either was left.
func purgeAccountBatch(o *OpTx, accountID string, limit int) (purgeBatchResult, bool, error) {
	var batch purgeBatchResult
	candidates, err := purgeCandidates(o, accountID, limit)
	if err != nil {
		return batch, false, err
	}
	batch.candidates = candidates
	if len(candidates) == 0 {
		// The Node mirror's links of messages that left (moved ones; a removed one's went with it), then the threads.
		left := 0
		for _, statement := range []string{
			`DELETE FROM node_mirror_message_links WHERE rowid IN (SELECT rowid FROM node_mirror_message_links WHERE account_id = ? LIMIT ?)`,
			`DELETE FROM threads WHERE id IN (SELECT id FROM threads WHERE account_id = ? LIMIT ?)`,
		} {
			result, err := o.Exec(statement, accountID, limit)
			if err != nil {
				return batch, false, err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return batch, false, err
			}
			left += int(n)
		}
		batch.threads = left
		return batch, left == 0, nil
	}
	// The batch handles the candidates up to its purgeMovesPerBatch-th move; the rest wait for the next batch.
	surgeries, handledIDs, err := planPurgeSurgeries(o, accountID, candidates, purgeMovesPerBatch)
	if err != nil {
		return batch, false, err
	}
	ids, err := json.Marshal(handledIDs)
	if err != nil {
		return batch, false, err
	}
	// The account's memberships of the batch, also those of a message whose row is gone (so every candidate leaves),
	// and the Node mirror's links of them (with their copies' links).
	for _, statement := range []string{
		`DELETE FROM mailbox_messages WHERE account_id = ? AND message_id IN (SELECT value FROM json_each(?))`,
		`DELETE FROM node_mirror_message_links WHERE account_id = ? AND message_id IN (SELECT value FROM json_each(?))`,
	} {
		if _, err := o.Exec(statement, accountID, string(ids)); err != nil {
			return batch, false, err
		}
	}
	var removed []string
	alsoLogged := map[string][]string{}
	threaders := map[string]*threader{}
	preserved := map[string][]writtenRow{}
	var retained []string
	for _, s := range surgeries {
		if !s.preserve {
			removed = append(removed, s.messageID)
			if s.alsoPurging != "" {
				alsoLogged[s.alsoPurging] = append(alsoLogged[s.alsoPurging], s.messageID)
			}
			continue
		}
		// The message takes its new account's thread rule (below): thread and header IDs are account-scoped hashes,
		// and the deleted account's provider thread ID (its own Gmail's) means nothing in another account, so a
		// message changing accounts drops both.
		t := threaders[s.retainedID]
		if t == nil {
			t = newThreader(o.Ctx, o.Tx, s.retainedID)
			threaders[s.retainedID] = t
			retained = append(retained, s.retainedID)
		}
		before, err := t.storedRow(s.messageID)
		if err != nil {
			return batch, false, err
		}
		if _, err := o.Exec(`UPDATE messages
			SET provider_thread_id = CASE WHEN account_id IS ? THEN provider_thread_id END,
				header_thread_id = CASE WHEN account_id IS ? THEN header_thread_id END,
				account_id = ?,
				mailbox_path = ?
			WHERE id = ?`, s.retainedID, s.retainedID, s.retainedID, s.mailboxPath, s.messageID); err != nil {
			return batch, false, err
		}
		if err := refreshSearchIfIndexable(o.Ctx, o.Tx, s.messageID); err != nil {
			return batch, false, err
		}
		now, err := t.row(s.messageID)
		if err != nil {
			return batch, false, err
		}
		if before != nil && now != nil {
			t.written(now.id, now.rfc, false)
			preserved[s.retainedID] = append(preserved[s.retainedID], writtenRow{now: now, before: before})
		}
		batch.preserved = append(batch.preserved, s.messageID)
		o.Changed(ChangeMailbox, s.messageID)
	}
	if len(removed) > 0 {
		if err := removePurgedMessages(o, removed); err != nil {
			return batch, false, err
		}
		batch.removed = removed
	}
	// Each preserved message, out of the deleted account's threads, takes the rule of the account it is now in,
	// with every message of that account whose thread that changes, through the ID-change transaction (rethreaded
	// with {message, from, to}).
	sort.Strings(retained)
	for _, account := range retained {
		t := threaders[account]
		if len(preserved[account]) == 0 {
			continue
		}
		if _, err := t.rethread(preserved[account]); err != nil {
			return batch, false, err
		}
		if err := t.settle(); err != nil {
			return batch, false, err
		}
		if err := t.log(nil); err != nil {
			return batch, false, err
		}
		if len(t.order) > 0 {
			o.Changed(ChangeMailbox, t.order...)
		}
	}
	if err := logPurgedMessages(o, accountID, batch.removed, false); err != nil {
		return batch, false, err
	}
	if err := logPurgedMessages(o, accountID, batch.preserved, true); err != nil {
		return batch, false, err
	}
	for owner, ids := range alsoLogged {
		if err := logPurgedMessages(o, owner, ids, false); err != nil {
			return batch, false, err
		}
	}
	return batch, false, nil
}

// removePurgedMessages deletes messages (set-wise): their search rows (the index's deletes), every membership (no
// other account keeps them), then the rows, whose bodies, attachments, labels, seen intent and queued changes
// cascade. Logged as `removed`.
func removePurgedMessages(o *OpTx, ids []string) error {
	list, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	for _, statement := range []string{
		`DELETE FROM mail_search_documents WHERE message_id IN (SELECT value FROM json_each(?))`,
		`DELETE FROM mailbox_messages WHERE message_id IN (SELECT value FROM json_each(?))`,
		`DELETE FROM messages WHERE id IN (SELECT value FROM json_each(?))`,
	} {
		if _, err := o.Exec(statement, string(list)); err != nil {
			return err
		}
	}
	o.Changed(store.ChangeRemoved, ids...)
	return nil
}

// logPurgedMessages adds ids to the account's purge log, as removed or moved (preserved).
func logPurgedMessages(o *OpTx, accountID string, ids []string, preserved bool) error {
	if len(ids) == 0 {
		return nil
	}
	list, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	_, err = o.Exec(`INSERT OR REPLACE INTO core_account_purge_messages (account_id, message_id, preserved)
		SELECT ?, value, ? FROM json_each(?)`, accountID, preserved, string(list))
	return err
}

// purgeCandidates is the next at most limit messages of the account's surgery, by its memberships, then the
// messages it owns, then those in its threads: each an index walk that stops at limit, so a batch costs the same
// at the purge's start and end. A message a batch handled leaves all three (its row or its membership goes, or it
// moves to another account and its thread).
func purgeCandidates(o *OpTx, accountID string, limit int) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, query := range []string{
		`SELECT DISTINCT message_id FROM mailbox_messages WHERE account_id = ? LIMIT ?`,
		`SELECT id FROM messages WHERE account_id = ? LIMIT ?`,
		`SELECT m.id FROM threads t JOIN messages m ON m.thread_id = t.id WHERE t.account_id = ? LIMIT ?`,
	} {
		if len(out) >= limit {
			break
		}
		ids, err := purgeStrings(o, query, accountID, limit)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			if len(out) < limit && !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

// planPurgeSurgeries is LocalAccountDeletion.makePlan's message surgery for the batch's messages (ids, sorted), in
// order, up to the maxMoves-th one that moves: a message another account holds (the lowest of them) or owns stays,
// moved to that account; any other goes. An account whose purge is pending keeps nothing. handled are the IDs
// planned, with those whose message row is gone (a membership left behind); the rest wait.
func planPurgeSurgeries(o *OpTx, accountID string, ids []string, maxMoves int) (surgeries []purgeSurgery, handled []string, err error) {
	type candidate struct {
		path            string
		owner, threadID sql.NullString
	}
	list, err := json.Marshal(ids)
	if err != nil {
		return nil, nil, err
	}
	rows, err := o.Query(`SELECT id, account_id, thread_id, mailbox_path FROM messages
		WHERE id IN (SELECT value FROM json_each(?))`, string(list))
	if err != nil {
		return nil, nil, err
	}
	candidates := map[string]candidate{}
	for rows.Next() {
		var id string
		var c candidate
		if err := rows.Scan(&id, &c.owner, &c.threadID, &c.path); err != nil {
			rows.Close()
			return nil, nil, err
		}
		candidates[id] = c
	}
	if err := rows.Close(); err != nil {
		return nil, nil, err
	}
	purging, err := purgeStrings(o, purgingAccountsSQL)
	if err != nil {
		return nil, nil, err
	}
	moves := 0
	for _, id := range ids {
		if moves == maxMoves {
			break
		}
		handled = append(handled, id)
		c, ok := candidates[id]
		if !ok {
			continue
		}
		if purgeSurgeryFault != nil {
			if err := purgeSurgeryFault(id); err != nil {
				return nil, nil, err
			}
		}
		retainedOwner, retainedPath, err := firstRetainedMembership(o, id, accountID)
		if err != nil {
			return nil, nil, err
		}
		s := purgeSurgery{messageID: id}
		owner := c.owner.String
		switch {
		case retainedOwner != "":
			s.preserve, s.retainedID, s.mailboxPath = true, retainedOwner, retainedPath
		case owner != "" && owner != accountID && !slices.Contains(purging, owner):
			path, err := retainedCanonicalMailboxPath(o, c.path, owner)
			if err != nil {
				return nil, nil, err
			}
			s.preserve, s.retainedID, s.mailboxPath = true, owner, path
		case owner != "" && owner != accountID:
			s.alsoPurging = owner
		}
		if s.preserve && c.threadID.Valid {
			if _, err := retainedThreadDetachment(o, c.threadID.String, s.retainedID, accountID); err != nil {
				return nil, nil, err
			}
		}
		if s.preserve {
			moves++
		}
		surgeries = append(surgeries, s)
	}
	return surgeries, handled, nil
}

// purgeAccountFinish ends a purge whose batches left nothing: the carried rows of the account's messages, and its
// row. False: something of the account's mail is there again (a sync wrote it meanwhile), so more batches run.
func purgeAccountFinish(o *OpTx, accountID string) (bool, error) {
	var left bool
	if err := o.QueryRow(`SELECT EXISTS(SELECT 1 FROM mailbox_messages WHERE account_id = ?1)
		OR EXISTS(SELECT 1 FROM messages WHERE account_id = ?1)
		OR EXISTS(SELECT 1 FROM threads WHERE account_id = ?1)
		OR EXISTS(SELECT 1 FROM node_mirror_message_links WHERE account_id = ?1)`, accountID).Scan(&left); err != nil || left {
		return false, err
	}
	// Carried child rows whose message never came back (STO-6): this account's copies count as gone, so the rows of
	// messages it alone held go; a message another account still may hold keeps them (orphans.go).
	if _, err := sweepCarriedOrphans(o.Ctx, o.Tx, o.Now(), accountID); err != nil {
		return false, err
	}
	// The hide deleted the account's search state, but each batch's search-document delete wrote it again
	// (mail_search_documents_after_delete): it goes for good here.
	if _, err := o.Exec(`DELETE FROM mail_search_state WHERE account_id = ?`, accountID); err != nil {
		return false, err
	}
	if _, err := o.Exec(`DELETE FROM core_account_purges WHERE account_id = ?`, accountID); err != nil {
		return false, err
	}
	// The index holds the batches' deletes as many small segments: the maintenance passes merge them, a step at a time.
	if err := markSearchMergePending(o.Ctx, o.Tx); err != nil {
		return false, err
	}
	o.Changed(ChangeAccounts, accountID)
	return true, nil
}

// purgeDrain is what draining a purge did.
type purgeDrain struct {
	// batches: the transactions that committed; dropped: messages a batch of one failed on every time, removed
	// instead of moved.
	batches int
	dropped []string
}

// drainAccountPurge runs a pending purge's batches and its finish, each in its own transaction. Nothing pending:
// nothing to do. A failed batch is followed by one of half its size, down to one message, which is dropped if it
// fails again (above); an error returns only when the context ends, a test gate stops it, or a drop itself fails.
func (d *DB) drainAccountPurge(ctx context.Context, accountID string, now func() time.Time) (purgeDrain, error) {
	var drain purgeDrain
	if now == nil {
		now = time.Now
	}
	limit := purgeBatchSize
	var last []string
	for n := 0; ; n++ {
		if err := ctx.Err(); err != nil {
			return drain, err
		}
		if purgeBatchGate != nil {
			if err := purgeBatchGate(accountID, n); err != nil {
				return drain, err
			}
		}
		var batch purgeBatchResult
		var done, finished, pending bool
		start := time.Now()
		err := d.Update(ctx, func(tx *sql.Tx) error {
			o := &OpTx{Ctx: ctx, Tx: tx, Now: now}
			var err error
			if pending, err = accountPurgePending(ctx, tx, accountID); err != nil || !pending {
				return err
			}
			if batch, done, err = purgeAccountBatch(o, accountID, limit); err != nil {
				return err
			}
			if done {
				if finished, err = purgeAccountFinish(o, accountID); err != nil {
					return err
				}
			}
			return o.flush()
		})
		// A batch whose messages are all still candidates afterwards made no progress: as a failure.
		if err == nil && len(batch.candidates) > 0 && slices.Equal(batch.candidates, last) {
			err = errors.New("a batch left its messages in place")
		}
		if err != nil {
			if ctx.Err() != nil {
				return drain, ctx.Err()
			}
			if limit > 1 {
				limit /= 2
				last = nil
				continue
			}
			dropped, dropErr := d.dropPurgeCandidate(ctx, accountID, now)
			if dropErr != nil || dropped == "" {
				return drain, fmt.Errorf("core store: purge account %s: %w", accountID, errors.Join(err, dropErr))
			}
			drain.dropped = append(drain.dropped, dropped)
			last = nil
			continue
		}
		drain.batches++
		if purgeBatchHook != nil && pending {
			stage := "batch"
			if done {
				stage = "finish"
			}
			purgeBatchHook(stage, time.Since(start))
		}
		if !pending || finished {
			return drain, nil
		}
		last = batch.candidates
		limit = min(limit*2, purgeBatchSize)
	}
}

// dropPurgeCandidate removes the purge's next message as if no other account held it (a batch of one failed on it
// twice): its row, search row and every membership. It returns the message's ID ("": none was left).
func (d *DB) dropPurgeCandidate(ctx context.Context, accountID string, now func() time.Time) (string, error) {
	var dropped string
	err := d.Update(ctx, func(tx *sql.Tx) error {
		o := &OpTx{Ctx: ctx, Tx: tx, Now: now}
		candidates, err := purgeCandidates(o, accountID, 1)
		if err != nil || len(candidates) == 0 {
			return err
		}
		dropped = candidates[0]
		if err := removePurgedMessages(o, candidates); err != nil {
			return err
		}
		if err := logPurgedMessages(o, accountID, candidates, false); err != nil {
			return err
		}
		return o.flush()
	})
	return dropped, err
}

// recordPurgeDeletion records the account's deletion (core_account_deletions) unless one is: source is the
// generation the fence read (nil: none, or an earlier run took it), and the deletion deletes every mail secret.
func recordPurgeDeletion(o *OpTx, accountID string, source *int64) error {
	kinds := make([]string, 0, len(MailSecretKinds))
	for _, kind := range MailSecretKinds {
		kinds = append(kinds, string(kind))
	}
	encoded, err := json.Marshal(kinds)
	if err != nil {
		return err
	}
	var generation any
	if source != nil {
		generation = *source
	}
	_, err = o.Exec(`INSERT INTO core_account_deletions (account_id, source_generation, secret_kinds_json, purge_json, created_at)
		VALUES (?, ?, ?, NULL, ?) ON CONFLICT(account_id) DO NOTHING`, accountID, generation, string(encoded), o.Seconds())
	return err
}

// accountPurgePending reports a pending purge of the account.
func accountPurgePending(ctx context.Context, q interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}, accountID string) (bool, error) {
	var pending bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM core_account_purges WHERE account_id = ?)`, accountID).Scan(&pending)
	return pending, err
}

// PendingAccountPurges lists the accounts whose purge is pending, in ID order.
func (d *DB) PendingAccountPurges(ctx context.Context) ([]string, error) {
	rows, err := d.db.QueryContext(ctx, purgingAccountsSQL+` ORDER BY account_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// sourceWriteAccounts are the accounts an op list gives a source to (adds again, or changes the source of).
func sourceWriteAccounts(family OpFamily, steps []opStep) []string {
	if family != FamilyJournal {
		return nil
	}
	var out []string
	for _, s := range steps {
		switch s.kind {
		case "CacheAccountSetup", "CreateNodeBackedAccount", "ReplaceMailSource", "ReleaseNodeBackedAccountToDirect":
		default:
			continue
		}
		var named struct {
			AccountID string `json:"accountID"`
			Source    struct {
				AccountID string `json:"accountID"`
			} `json:"source"`
		}
		if json.Unmarshal(s.raw, &named) != nil {
			continue // the op itself refuses it
		}
		for _, id := range []string{named.AccountID, named.Source.AccountID} {
			if id != "" && !slices.Contains(out, id) {
				out = append(out, id)
			}
		}
	}
	return out
}

// finishPurgesBeforeSourceWrites finishes the pending purge of each account the op list gives a source to, before
// the list runs, and clears its purge log: an account added again starts empty and never mixes with the old one's
// rows, and its own purge later reports only its own messages.
func (d *DB) finishPurgesBeforeSourceWrites(ctx context.Context, family OpFamily, steps []opStep, now func() time.Time) error {
	accounts := sourceWriteAccounts(family, steps)
	if len(accounts) == 0 {
		return nil
	}
	pending, err := d.PendingAccountPurges(ctx)
	if err != nil {
		return err
	}
	for _, accountID := range accounts {
		if slices.Contains(pending, accountID) {
			if _, err := d.drainAccountPurge(ctx, accountID, now); err != nil {
				return err
			}
		}
	}
	return d.Update(ctx, func(tx *sql.Tx) error {
		list, err := json.Marshal(accounts)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM core_account_purge_messages WHERE account_id IN (SELECT value FROM json_each(?))`, string(list))
		return err
	})
}

// completePurges runs the batches of each PurgeAccountMail of a committed op list, then adds to that op's result
// every message the account's purge log holds (this run's and any earlier run's) and empties the log.
//
// The hide committed with the list before this runs: when a batch fails here (the context ended, or the disk did),
// ApplyOps returns the error though the list's ops committed, and the purge stays pending, hidden from every read,
// under its recorded deletion. The deletion's retry (the next DeleteAccount, or the writer's next open) sends
// PurgeAccountMail alone again: its fence is skipped while the purge is pending, it runs the remaining batches, and
// its result reports what every run removed and moved.
func (d *DB) completePurges(ctx context.Context, steps []opStep, results []json.RawMessage, now func() time.Time) error {
	for index, s := range steps {
		if s.kind != "PurgeAccountMail" || index >= len(results) {
			continue
		}
		var in PurgeAccountMailOp
		if err := json.Unmarshal(s.raw, &in); err != nil {
			return err
		}
		var result PurgeAccountMailResult
		if err := json.Unmarshal(results[index], &result); err != nil {
			return err
		}
		if _, err := d.drainAccountPurge(ctx, in.AccountID, now); err != nil {
			return err
		}
		removed, preserved, err := d.takePurgeLog(ctx, in.AccountID)
		if err != nil {
			return err
		}
		result.RemovedMessageIDs = append(result.RemovedMessageIDs, removed...)
		result.PreservedMessageIDs = append(result.PreservedMessageIDs, preserved...)
		sort.Strings(result.RemovedMessageIDs)
		sort.Strings(result.PreservedMessageIDs)
		raw, err := json.Marshal(result)
		if err != nil {
			return err
		}
		results[index] = raw
	}
	return nil
}

// takePurgeLog reads and empties the account's purge log, in one transaction.
func (d *DB) takePurgeLog(ctx context.Context, accountID string) (removed, preserved []string, err error) {
	err = d.Update(ctx, func(tx *sql.Tx) error {
		removed, preserved = nil, nil
		rows, err := tx.QueryContext(ctx, `SELECT message_id, preserved FROM core_account_purge_messages
			WHERE account_id = ? ORDER BY message_id`, accountID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			var kept bool
			if err := rows.Scan(&id, &kept); err != nil {
				rows.Close()
				return err
			}
			if kept {
				preserved = append(preserved, id)
			} else {
				removed = append(removed, id)
			}
		}
		if err := rows.Close(); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM core_account_purge_messages WHERE account_id = ?`, accountID)
		return err
	})
	return removed, preserved, err
}

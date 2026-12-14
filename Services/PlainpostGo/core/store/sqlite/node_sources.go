package sqlite

import (
	"database/sql"
	"fmt"
	"math"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// The mail-source writes (P4-e2, family journal): the ports of createNodeBackedAccount, replaceMailSource and
// releaseNodeBackedAccountToDirect in SQLiteMailStore+NodeMailMode.swift. Each Swift method also reads or writes
// tables that stay in the app DB (`accounts`, `durable_jobs`, `account_deletion_intents`); the core can't see
// them, so each op takes those facts as inputs the Swift wrapper reads first and returns what the wrapper must
// then write there (plan decision 10: core part first, then the Swift part). The splits are in each op's comment.

// RefusalInvalidMailSource is Swift's AccountMailSourceError.invalidSource: a source that fails
// AccountMailSource.validate() or isn't the shape the op needs.
const RefusalInvalidMailSource Refusal = "invalidMailSource"

func init() {
	RegisterOp(FamilyJournal, "CreateNodeBackedAccount", Op(createNodeBackedAccount))
	RegisterOp(FamilyJournal, "ReplaceMailSource", Op(replaceMailSource))
	RegisterOp(FamilyJournal, "ReleaseNodeBackedAccountToDirect", Op(releaseNodeBackedAccountToDirect))
}

// AccountMailSource is Swift's AccountMailSource in its Codable shape: kind `direct` or `node_backed`, mode
// `node` or `fallback` (absent exactly for direct).
type AccountMailSource struct {
	AccountID        string  `json:"accountID"`
	Kind             string  `json:"kind"`
	Mode             *string `json:"mode,omitempty"`
	NodeID           *string `json:"nodeID,omitempty"`
	LogicalMailboxID *string `json:"logicalMailboxID,omitempty"`
	ProviderIdentity *string `json:"providerIdentity,omitempty"`
	Generation       int64   `json:"generation"`
	// Recorded: the account has an account_mail_sources row (AccountMailSourceOf answers Direct at generation 0 for
	// one that has none, which a source fence would refuse).
	Recorded bool `json:"-"`
}

const (
	sourceDirect     = "direct"
	sourceNodeBacked = "node_backed"
	modeNode         = "node"
	modeFallback     = "fallback"
)

// runsDirectSync is Swift's AccountMailSource.runsDirectSync.
func (s AccountMailSource) runsDirectSync() bool {
	return s.Kind == sourceDirect || (s.Mode != nil && *s.Mode == modeFallback)
}

// validate is Swift's AccountMailSource.validate() (its decoding init lower-cases nodeID first; Swift sends the
// value it built, already lower-case, and validate requires it).
func (s AccountMailSource) validate() error {
	if s.Generation < 0 || s.AccountID == "" {
		return Refuse(RefusalInvalidMailSource)
	}
	switch s.Kind {
	case sourceDirect:
		if s.Mode != nil || s.NodeID != nil || s.LogicalMailboxID != nil || s.ProviderIdentity != nil {
			return Refuse(RefusalInvalidMailSource)
		}
	case sourceNodeBacked:
		if s.Mode == nil || (*s.Mode != modeNode && *s.Mode != modeFallback) ||
			s.NodeID == nil || !isUUIDLower(*s.NodeID) ||
			s.LogicalMailboxID == nil || !isLogicalMailboxID(*s.LogicalMailboxID) ||
			s.ProviderIdentity == nil || *s.ProviderIdentity == "" {
			return Refuse(RefusalInvalidMailSource)
		}
	default:
		return &InvalidOpError{Message: fmt.Sprintf("unknown source kind %q", s.Kind)}
	}
	return nil
}

// isUUIDLower is `UUID(uuidString: v) != nil && v == v.lowercased()`.
func isUUIDLower(v string) bool { return canonicalUUID.MatchString(v) }

const logicalMailboxAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"

// isLogicalMailboxID is Swift's AccountMailSource.isLogicalMailboxID: canonical unpadded base64url of exactly 32
// bytes (43 characters, the last one's 2 low bits zero).
func isLogicalMailboxID(v string) bool {
	if len(v) != 43 {
		return false
	}
	last := -1
	for i := 0; i < len(v); i++ {
		index := -1
		for j := 0; j < len(logicalMailboxAlphabet); j++ {
			if logicalMailboxAlphabet[j] == v[i] {
				index = j
				break
			}
		}
		if index < 0 {
			return false
		}
		last = index
	}
	return last&0b11 == 0
}

func sourceSQLString(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

// CreateNodeBackedAccountOp is createNodeBackedAccount's arguments. AccountExists is the app DB's
// `SELECT EXISTS(SELECT 1 FROM accounts WHERE id = ? OR lower(email) = lower(?))` for the new account's id and
// email, read by the Swift wrapper just before the op.
type CreateNodeBackedAccountOp struct {
	AccountID     string            `json:"accountID"`
	Source        AccountMailSource `json:"source"`
	AccountExists bool              `json:"accountExists"`
}

// CreateNodeBackedAccountResult is the account the Node mailbox is bound to, and whether this op created it.
type CreateNodeBackedAccountResult struct {
	Kind      string `json:"kind"`
	AccountID string `json:"accountID"`
	Created   bool   `json:"created"`
}

// createNodeBackedAccount ports createNodeBackedAccount(_:source:): adds an account that lives on a Sync Node:
// its inbox and its Node-backed source. A Node mailbox already bound to an account returns that account
// unchanged (created false), so running it again on every launch is safe. Another account with the same id or
// address is refused (accountExists).
//
// Split: Swift writes the `accounts` row in the same transaction; it stays in the app DB. The wrapper reads
// AccountExists first, runs this op, and only when Created is true inserts the `accounts` row
// (id, display_name, email, username, sent_mailbox, imap/smtp host and port) and posts `.accounts`. A crash
// between the two leaves a bound source without an `accounts` row: the next launch's run returns created false,
// so the wrapper should insert the `accounts` row when it's missing for the returned ID (INSERT OR IGNORE).
// Swift's argument guards (validate, the account/source ID match, node_backed, mode node, generation 1) are here.
func createNodeBackedAccount(o *OpTx, in CreateNodeBackedAccountOp) (any, error) {
	source := in.Source
	if err := source.validate(); err != nil {
		return nil, err
	}
	if source.AccountID != in.AccountID || source.Kind != sourceNodeBacked || source.Mode == nil ||
		*source.Mode != modeNode || source.Generation != 1 || source.NodeID == nil || source.LogicalMailboxID == nil {
		return nil, Refuse(RefusalInvalidMailSource)
	}
	const kind = "CreateNodeBackedAccountResult"
	var bound string
	err := o.QueryRow(`SELECT account_id FROM account_mail_sources
		WHERE kind = 'node_backed' AND node_id = ? AND logical_mailbox_id = ?`,
		*source.NodeID, *source.LogicalMailboxID).Scan(&bound)
	if err == nil {
		return CreateNodeBackedAccountResult{Kind: kind, AccountID: bound, Created: false}, nil
	}
	if err != sql.ErrNoRows {
		return nil, err
	}
	if in.AccountExists {
		return nil, Refuse(RefusalAccountExists)
	}
	if _, err := o.Exec(`INSERT INTO mailboxes (id, account_id, name, path, special_use) VALUES (?, ?, ?, ?, ?)`,
		"mbx_"+in.AccountID+"_inbox", in.AccountID, "INBOX", "INBOX", `\Inbox`); err != nil {
		return nil, err
	}
	if _, err := o.Exec(`INSERT INTO account_mail_sources (
			account_id, kind, mode, node_id, logical_mailbox_id,
			provider_identity, generation, mode_changed_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		in.AccountID, source.Kind, sourceSQLString(source.Mode), *source.NodeID, *source.LogicalMailboxID,
		sourceSQLString(source.ProviderIdentity), source.Generation, o.Seconds()); err != nil {
		return nil, err
	}
	o.Changed(ChangeAccounts, in.AccountID)
	o.SourceChanged(store.SourceChange{Account: in.AccountID, To: sourceRoute(source.Kind, source.Mode), Generation: source.Generation})
	return CreateNodeBackedAccountResult{Kind: kind, AccountID: in.AccountID, Created: true}, nil
}

// ReplaceMailSourceOp is replaceMailSource's arguments plus the app-DB facts the Swift wrapper reads just before
// the op (in one read):
//
//   - DeliveryJobsUnresolved: `EXISTS(durable_jobs WHERE state IN ('queued','running','paused','delivery-uncertain')
//     AND ((ownership_kind = 'account' AND owner_account_id = source.accountID) OR ownership_kind != 'account')
//     AND kind IN ('approved-delivery','deny-send','mailbox-flag','mailbox-archive'))`
//   - JobsUnresolved: the same without the kind filter.
//   - DeletionPending: `EXISTS(account_deletion_intents WHERE account_id = source.accountID)`.
//
// Swift picks DeliveryJobsUnresolved when the move only changes the mode or joins a Node from Direct, else
// JobsUnresolved; the op makes that choice from the stored source. Swift's join also waited for (and cancelled) a
// Direct sync of the account writing right now; the core's sync instead checks the source inside every write's
// transaction (requireDirectSync), so a pass running across the switch stops at its next page.
type ReplaceMailSourceOp struct {
	Source                 AccountMailSource `json:"source"`
	ExpectedGeneration     int64             `json:"expectedGeneration"`
	DeliveryJobsUnresolved bool              `json:"deliveryJobsUnresolved"`
	JobsUnresolved         bool              `json:"jobsUnresolved"`
	DeletionPending        bool              `json:"deletionPending"`
}

// ReplaceMailSourceResult says what the Swift wrapper does next: the source is stored; when EndDirectWork is true
// the wrapper runs endDirectWork(of:) in the app DB (posting `.operations` if it ended any), then posts `.accounts`
// and returns the source. The same flag rides the op's sourceChanged change (P6-e), which the Swift replay acts on
// too, so the cleanup survives a crash between this op and the wrapper's.
type ReplaceMailSourceResult struct {
	Kind          string `json:"kind"`
	EndDirectWork bool   `json:"endDirectWork"`
}

// replaceMailSource ports replaceMailSource(_:expectedGeneration:): compare-and-swap. The source must be derived
// from the stored source at ExpectedGeneration (its generation exactly one ahead); a stale writer gets
// generationConflict. Unresolved direct or Node sends refuse it (directSendUnresolved, nodeSendUnresolved),
// unresolved jobs too (operationUnresolved), and a pending account deletion (generationConflict). Joining a Node
// from Direct while a sync of this account is writing asks those syncs to stop instead (Written false).
//
// Split: the durable_jobs and account_deletion_intents reads come in as inputs (ReplaceMailSourceOp); the job
// cancels and endDirectWork come back as outputs (ReplaceMailSourceResult). The core's own approval decisions
// (core_jobs approvedDelivery and denySend, CR-4) are read in the transaction and count as both facts. Unlike Swift these app-DB reads are
// not in the source write's transaction: a job enqueued between the wrapper's read and the op is not seen.
// Direct sync and Smart Inbox jobs are fenced by the source generation when they run, so only a delivery job
// enqueued in that gap matters; the wrapper should read the facts immediately before the op.
func replaceMailSource(o *OpTx, in ReplaceMailSourceOp) (any, error) {
	source := in.Source
	if err := source.validate(); err != nil {
		return nil, err
	}
	if in.ExpectedGeneration < 0 || in.ExpectedGeneration == math.MaxInt64 || source.Generation != in.ExpectedGeneration+1 {
		return nil, Refuse(RefusalGenerationConflict)
	}
	var (
		storedGeneration                                      int64
		storedKind                                            string
		storedMode, storedNode, storedLogical, storedProvider sql.NullString
		hasStored                                             = true
	)
	err := o.QueryRow(`SELECT generation, kind, mode, node_id, logical_mailbox_id, provider_identity
		FROM account_mail_sources WHERE account_id = ?`, source.AccountID).
		Scan(&storedGeneration, &storedKind, &storedMode, &storedNode, &storedLogical, &storedProvider)
	if err == sql.ErrNoRows {
		hasStored, storedGeneration, storedKind = false, 0, sourceDirect
	} else if err != nil {
		return nil, err
	}
	if storedGeneration != in.ExpectedGeneration {
		return nil, Refuse(RefusalGenerationConflict)
	}
	var unresolved bool
	if err := o.QueryRow(`SELECT EXISTS(SELECT 1 FROM direct_send_intents WHERE account_id = ? AND state IN ('submitting', 'uncertain'))`,
		source.AccountID).Scan(&unresolved); err != nil {
		return nil, err
	}
	if unresolved {
		return nil, Refuse(RefusalDirectSendUnresolved)
	}
	if err := o.QueryRow(`SELECT EXISTS(SELECT 1 FROM node_send_intents WHERE account_id = ? AND state IN ('reserved', 'pending', 'uncertain'))`,
		source.AccountID).Scan(&unresolved); err != nil {
		return nil, err
	}
	if unresolved {
		return nil, Refuse(RefusalNodeSendUnresolved)
	}
	// A Sync Node account moving between its Node and fallback, or a Direct account joining its Node, waits only
	// for changes on their way to its provider (Swift's comment: Direct sync jobs and Smart Inbox work are fenced
	// by the source generation when they run).
	modeOnly := hasStored && source.Kind == sourceNodeBacked && storedKind == sourceNodeBacked &&
		sourceNullEquals(storedNode, source.NodeID) && sourceNullEquals(storedLogical, source.LogicalMailboxID) &&
		sourceNullEquals(storedProvider, source.ProviderIdentity)
	joinsNode := source.Kind == sourceNodeBacked && storedKind == sourceDirect
	storedRunsDirectSync := storedKind == sourceDirect || (storedMode.Valid && storedMode.String == modeFallback)
	leavesDirectSync := storedRunsDirectSync && !source.runsDirectSync()
	// CR-4: the account's own approval decisions (core_jobs approvedDelivery, denySend) are read here, in the
	// switch's transaction, and so is its deletion (CR-5, core_account_deletions); the op's inputs still add Swift's
	// durable jobs and deletion intents while Swift's own wrapper calls it (until CR-6).
	coreDelivery, err := deliveryJobsUnresolved(o.Ctx, o.Tx, source.AccountID)
	if err != nil {
		return nil, err
	}
	jobsUnresolved := in.JobsUnresolved || coreDelivery
	if modeOnly || joinsNode {
		jobsUnresolved = in.DeliveryJobsUnresolved || coreDelivery
	}
	if jobsUnresolved {
		return nil, Refuse(RefusalOperationUnresolved)
	}
	if pending, err := accountDeletionPending(o.Ctx, o.Tx, source.AccountID); err != nil {
		return nil, err
	} else if in.DeletionPending || pending {
		return nil, Refuse(RefusalGenerationConflict, "account deletion pending")
	}
	if joinsNode {
		if err := carryDirectWorkToNode(o, source.AccountID); err != nil {
			return nil, err
		}
	}
	if err := forgetDraftBases(o, source.AccountID); err != nil {
		return nil, err
	}
	if _, err := o.Exec(`INSERT INTO account_mail_sources (
			account_id, kind, mode, node_id, logical_mailbox_id,
			provider_identity, generation, mode_changed_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(account_id) DO UPDATE SET
			kind = excluded.kind,
			mode = excluded.mode,
			node_id = excluded.node_id,
			logical_mailbox_id = excluded.logical_mailbox_id,
			provider_identity = excluded.provider_identity,
			generation = excluded.generation,
			mode_changed_at = excluded.mode_changed_at`,
		source.AccountID, source.Kind, sourceSQLString(source.Mode), sourceSQLString(source.NodeID),
		sourceSQLString(source.LogicalMailboxID), sourceSQLString(source.ProviderIdentity), source.Generation, o.Seconds()); err != nil {
		return nil, err
	}
	if source.Kind == sourceDirect && hasStored && storedKind == sourceNodeBacked {
		// Back to Direct sync: the Node's namespaced Gmail thread IDs go (P5-h2).
		if err := dropNodeProviderThreads(o, source.AccountID); err != nil {
			return nil, err
		}
	}
	if joinsNode {
		// Joining a Node applies the current rule to all existing rows, a done marker or not (raw Gmail thread
		// IDs keep the same rule in both modes; phase 6, decision 12): rows a writer outside the rule left are
		// repaired. The flip used to do that itself, in its own transaction: 16 to 30 seconds of the writer for
		// an account of 40k messages, during which the app could write nothing (SW-P1). It now only makes the
		// pass due, by dropping the account's marker. The pass runs right after, in batches: the mirror runs it
		// before its first commit (ThreadStoredMail, Mirror.pass), and a fallback sync at the start of its pass.
		if _, err := o.Exec(`DELETE FROM core_store_meta WHERE key = ?`, threadPassKeyPrefix+source.AccountID); err != nil {
			return nil, err
		}
	}
	o.Changed(ChangeAccounts, source.AccountID)
	from := sourceDirect
	if hasStored {
		from = sourceRoute(storedKind, nullStringPointer(storedMode))
	}
	o.SourceChanged(store.SourceChange{Account: source.AccountID, From: &from, To: sourceRoute(source.Kind, source.Mode),
		Generation: source.Generation, EndDirectWork: leavesDirectSync})
	return ReplaceMailSourceResult{Kind: "ReplaceMailSourceResult", EndDirectWork: leavesDirectSync}, nil
}

// directInFlightWindow is how recently a Direct change must have begun leaving for a join to wait for it.
const directInFlightWindow = 2 * time.Minute

// carryDirectWorkToNode settles, in the join's transaction, the Direct work the account still has under way. Once
// the account is Node-backed nothing of the Direct path runs for it, so what was left in flight stayed as it was
// for good (SW-2):
//   - A change that began leaving for the mail server moments ago is still being answered: the join waits
//     (operationUnresolved; the switcher tries again). One left dispatching longer than that lost its answer. It
//     ends failed and its shown change is withdrawn; the mirror then shows what the server has. It used to report
//     "may not have been applied" for ever, since only a Direct account's rows are read back.
//   - A read or unread change whose push to the server has not happened yet goes to the Node instead: it is
//     journaled as a change of the account, which the router sends once the mirror has linked the message, and its
//     device job is cancelled. The job used to fail with "source changed" and the device kept showing its own read
//     state against the server's and every other device's.
func carryDirectWorkToNode(o *OpTx, accountID string) error {
	now := o.Seconds()
	rows, err := o.Query(`SELECT operation_id, updated_at FROM mail_intent_journal
		WHERE account_id = ? AND route = 'direct' AND state = 'dispatching' ORDER BY created_at, operation_id`, accountID)
	if err != nil {
		return err
	}
	var lost []string
	inFlight := false
	for rows.Next() {
		var id string
		var updatedAt float64
		if err := rows.Scan(&id, &updatedAt); err != nil {
			rows.Close()
			return err
		}
		if now-updatedAt < directInFlightWindow.Seconds() {
			inFlight = true
		}
		lost = append(lost, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if inFlight {
		return Refuse(RefusalOperationUnresolved, "a change is on its way to the mail server")
	}
	for _, id := range lost {
		if _, err := recordMailIntentOutcome(o, RecordMailIntentOutcomeOp{OperationID: id, State: MailIntentFailed, Now: now}); err != nil {
			return err
		}
		if _, err := withdrawQueuedMailChange(o, id, now); err != nil {
			return err
		}
	}
	type seenIntent struct {
		messageID string
		desired   bool
	}
	seenRows, err := o.Query(`SELECT i.message_id, i.desired_seen FROM message_seen_intents i
		JOIN messages m ON m.id = i.message_id
		WHERE m.account_id = ?
		  AND EXISTS (SELECT 1 FROM core_mutations c WHERE c.kind = 'seen' AND c.message_id = i.message_id
		      AND c.state IN ('queued', 'running', 'failed'))
		  AND NOT EXISTS (SELECT 1 FROM mail_intent_journal j WHERE j.message_id = i.message_id
		      AND j.kind IN ('mark_read', 'mark_unread') AND j.state IN ('pending', 'dispatching', 'admitted', 'uncertain'))
		ORDER BY i.updated_at, i.message_id`, accountID)
	if err != nil {
		return err
	}
	var intents []seenIntent
	for seenRows.Next() {
		var intent seenIntent
		if err := seenRows.Scan(&intent.messageID, &intent.desired); err != nil {
			seenRows.Close()
			return err
		}
		intents = append(intents, intent)
	}
	seenRows.Close()
	if err := seenRows.Err(); err != nil {
		return err
	}
	for _, intent := range intents {
		kind := MailIntentMarkUnread
		if intent.desired {
			kind = MailIntentMarkRead
		}
		messageID := intent.messageID
		if _, err := journalMailIntent(o, JournalMailIntentOp{OperationID: newLowerUUID(), AccountID: accountID, Kind: kind,
			MessageID: &messageID, Now: now}); err != nil {
			return err
		}
	}
	_, err = o.Exec(`UPDATE core_mutations SET state = 'cancelled', last_error = 'moved to the Sync Node', updated_at = ?
		WHERE kind = 'seen' AND account_id = ? AND state IN ('queued', 'running', 'failed')`, now, accountID)
	return err
}

// nullStringPointer is a stored optional as *string (nil when NULL).
func nullStringPointer(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	return &v.String
}

// sourceNullEquals is Swift's `stored as String? == value` for optionals.
func sourceNullEquals(stored sql.NullString, value *string) bool {
	if !stored.Valid || value == nil {
		return !stored.Valid && value == nil
	}
	return stored.String == *value
}

// endNodeRouteIntents ends, in the release's transaction, the account's changes that were on their way to the Node
// (dispatching, admitted, uncertain): nothing can settle them once the account syncs directly, since the router
// settles Node rows of Node-backed accounts only. They become unconfirmed_after_removal, which the apps report as
// "may not have been applied", and a change shown early is withdrawn, so its message is back in the mailbox the
// Direct sync reads instead of being held out of it for good (SW-1).
func endNodeRouteIntents(o *OpTx, accountID string) error {
	rows, err := o.Query(`SELECT operation_id FROM mail_intent_journal
		WHERE account_id = ? AND route = 'node' AND state IN ('dispatching', 'admitted', 'uncertain')`, accountID)
	if err != nil {
		return err
	}
	var operations []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		operations = append(operations, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(operations) == 0 {
		return err
	}
	now := o.Seconds()
	if _, err := markNodeIntentsUnconfirmed(o, MailIntentAccountOp{AccountID: accountID, Now: now}); err != nil {
		return err
	}
	for _, id := range operations {
		if _, err := withdrawQueuedMailChange(o, id, now); err != nil {
			return err
		}
	}
	return nil
}

// ReleaseNodeBackedAccountToDirectOp is releaseNodeBackedAccountToDirect's arguments. DeletionPending is the app
// DB's `EXISTS(account_deletion_intents WHERE account_id = source.accountID)`, read by the wrapper just before.
type ReleaseNodeBackedAccountToDirectOp struct {
	Source          AccountMailSource `json:"source"`
	DeletionPending bool              `json:"deletionPending"`
}

// releaseNodeBackedAccountToDirect ports releaseNodeBackedAccountToDirect(_:): the account's Sync Node is gone and
// this device added the account: it syncs directly again, one generation ahead. Unlike replaceMailSource, work
// waiting on the Node doesn't hold this back: its journaled changes that never left stay unsent, and the ones on
// their way to the Node end unconfirmed (endNodeRouteIntents). The stored source must be the
// Node-backed one at source's generation, and no account deletion may be pending (generationConflict).
//
// Split: only the account_deletion_intents read (DeletionPending input); the wrapper posts `.accounts` after. The
// core's own deletion (core_account_deletions, CR-5) is read in the transaction.
func releaseNodeBackedAccountToDirect(o *OpTx, in ReleaseNodeBackedAccountToDirectOp) (any, error) {
	source := in.Source
	if source.Kind != sourceNodeBacked {
		return nil, Refuse(RefusalGenerationConflict)
	}
	direct := AccountMailSource{AccountID: source.AccountID, Kind: sourceDirect, Generation: source.Generation + 1}
	if err := direct.validate(); err != nil {
		return nil, err
	}
	var (
		storedKind       string
		storedMode       sql.NullString
		storedGeneration int64
	)
	err := o.QueryRow(`SELECT kind, mode, generation FROM account_mail_sources WHERE account_id = ?`, source.AccountID).
		Scan(&storedKind, &storedMode, &storedGeneration)
	if err == sql.ErrNoRows || (err == nil && (storedKind != sourceNodeBacked || storedGeneration != source.Generation)) {
		return nil, Refuse(RefusalGenerationConflict)
	}
	if err != nil {
		return nil, err
	}
	if pending, err := accountDeletionPending(o.Ctx, o.Tx, source.AccountID); err != nil {
		return nil, err
	} else if in.DeletionPending || pending {
		return nil, Refuse(RefusalGenerationConflict, "account deletion pending")
	}
	if err := endNodeRouteIntents(o, source.AccountID); err != nil {
		return nil, err
	}
	if err := forgetDraftBases(o, source.AccountID); err != nil {
		return nil, err
	}
	if _, err := o.Exec(`UPDATE account_mail_sources
		SET kind = 'direct', mode = NULL, node_id = NULL, logical_mailbox_id = NULL,
			provider_identity = NULL, generation = ?, mode_changed_at = ?
		WHERE account_id = ?`, direct.Generation, o.Seconds(), source.AccountID); err != nil {
		return nil, err
	}
	if err := dropNodeProviderThreads(o, source.AccountID); err != nil {
		return nil, err
	}
	o.Changed(ChangeAccounts, source.AccountID)
	// From the Node (or its fallback) back to Direct: it never leaves direct sync.
	from := sourceRoute(storedKind, nullStringPointer(storedMode))
	o.SourceChanged(store.SourceChange{Account: source.AccountID, From: &from, To: sourceDirect, Generation: direct.Generation})
	return JournalVoidResult{Kind: "ReleaseNodeBackedAccountToDirectResult"}, nil
}

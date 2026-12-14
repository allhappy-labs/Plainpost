package sqlite

import "database/sql"

// The mail intent journal's ops (family journal). Each ports one write method of
// SQLiteMailStore+NodeMailMode.swift's "Mail intent journal" section with the same SQL; see node_journal.go for
// the shared rules (no schema probes, busy timeout instead of retryingOnceWhenBusy, change log).

func init() {
	RegisterOp(FamilyJournal, "JournalMailIntent", Op(journalMailIntent))
	RegisterOp(FamilyJournal, "JournalMailIntents", Op(journalMailIntents))
	RegisterOp(FamilyJournal, "BeginMailIntentDispatches", Op(beginMailIntentDispatches))
	RegisterOp(FamilyJournal, "StoreMailIntentBatchOperation", Op(storeMailIntentBatchOperation))
	RegisterOp(FamilyJournal, "PruneMailIntentBatchOperation", Op(pruneMailIntentBatchOperation))
	RegisterOp(FamilyJournal, "BeginMailIntentDispatch", Op(beginMailIntentDispatch))
	RegisterOp(FamilyJournal, "RecordMailIntentOutcome", Op(recordMailIntentOutcome))
	RegisterOp(FamilyJournal, "StoreMailIntentOperation", Op(storeMailIntentOperation))
	RegisterOp(FamilyJournal, "StoreMailIntentSaveKey", Op(storeMailIntentSaveKey))
	RegisterOp(FamilyJournal, "FailMailIntentSaveStage", Op(failMailIntentSaveStage))
	RegisterOp(FamilyJournal, "RefuseUnroutedMailIntent", Op(refuseUnroutedMailIntent))
	RegisterOp(FamilyJournal, "DeferDirectMailIntent", Op(deferDirectMailIntent))
	RegisterOp(FamilyJournal, "FailDeferredDirectMailIntent", Op(failDeferredDirectMailIntent))
	RegisterOp(FamilyJournal, "MarkMailIntentReported", Op(markMailIntentReported))
	RegisterOp(FamilyJournal, "MarkNodeIntentsUnconfirmed", Op(markNodeIntentsUnconfirmed))
	RegisterOp(FamilyJournal, "SupersedePendingCredentialPushes", Op(supersedePendingCredentialPushes))
	RegisterOp(FamilyJournal, "RecoverInterruptedMailIntentDispatches", Op(recoverInterruptedMailIntentDispatches))
}

func mailIntentResult(kind string, o *OpTx, operationID string) (any, error) {
	record, err := requireMailIntent(o, operationID)
	if err != nil {
		return nil, err
	}
	changedIntents(o, record)
	return MailIntentResult{Kind: kind, Record: record}, nil
}

// JournalMailIntentOp is journalMailIntent's arguments.
type JournalMailIntentOp struct {
	OperationID              string         `json:"operationID"`
	AccountID                string         `json:"accountID"`
	Kind                     MailIntentKind `json:"intentKind"`
	MessageID                *string        `json:"messageID,omitempty"`
	DraftID                  *string        `json:"draftID,omitempty"`
	ContentHash              *string        `json:"contentHash,omitempty"`
	ArchiveMailbox           *string        `json:"archiveMailbox,omitempty"`
	SendLaterBaseRevision    *string        `json:"sendLaterBaseRevision,omitempty"`
	SendLaterCarriesMarkdown bool           `json:"sendLaterCarriesMarkdown,omitempty"`
	// NotBefore is when the change may leave (its undo window, O2); nil leaves at once. Actor is who made it (#24).
	NotBefore *float64 `json:"notBefore,omitempty"`
	Actor     *string  `json:"actor,omitempty"`
	Now       float64  `json:"now"`
}

// journalMailIntent ports journalMailIntent(operationID:accountID:kind:messageID:draftID:contentHash:
// archiveMailbox:sendLaterBaseRevision:sendLaterCarriesMarkdown:now:): journals a new intent as `pending` with
// no route. Re-journaling the same intent returns the stored row; a different intent under the same ID is a
// generationConflict.
func journalMailIntent(o *OpTx, in JournalMailIntentOp) (any, error) {
	if !in.Kind.valid() {
		return nil, journalInvalidEnum("intentKind", in.Kind)
	}
	isSendLater := in.SendLaterBaseRevision != nil || in.SendLaterCarriesMarkdown
	if !isValidOperationID(in.OperationID) || !hasValidTarget(in.Kind, in.MessageID, in.DraftID) ||
		(in.ContentHash != nil && in.Kind != MailIntentSend) || !hasValidFolder(in.Kind, in.ArchiveMailbox) ||
		(isSendLater && in.Kind != MailIntentSaveDraft) ||
		(in.SendLaterBaseRevision != nil && !journalIsUInt64(*in.SendLaterBaseRevision)) {
		return nil, Refuse(RefusalInvalidMailIntent)
	}
	const kind = "JournalMailIntentResult"
	existing, err := fetchMailIntent(o, in.OperationID)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		if existing.AccountID != in.AccountID || existing.Kind != in.Kind ||
			!journalEqualOptional(existing.MessageID, in.MessageID) || !journalEqualOptional(existing.DraftID, in.DraftID) ||
			!journalEqualOptional(existing.ContentHash, in.ContentHash) ||
			!journalEqualOptional(existing.ArchiveMailbox, in.ArchiveMailbox) ||
			!journalEqualOptional(existing.SendLaterBaseRevision, in.SendLaterBaseRevision) ||
			existing.SendLaterCarriesMarkdown != in.SendLaterCarriesMarkdown {
			return nil, Refuse(RefusalGenerationConflict)
		}
		return MailIntentResult{Kind: kind, Record: *existing}, nil
	}
	if isSendLater {
		markdown := 0
		if in.SendLaterCarriesMarkdown {
			markdown = 1
		}
		_, err = o.Exec(`INSERT INTO mail_intent_journal (
				operation_id, account_id, kind, route, state, message_id, draft_id,
				created_at, updated_at, content_hash, archive_mailbox,
				send_later_base_revision, send_later_carries_markdown
			) VALUES (?, ?, ?, NULL, 'pending', ?, ?, ?, ?, ?, ?, ?, ?)`,
			in.OperationID, in.AccountID, string(in.Kind), in.MessageID, in.DraftID, in.Now, in.Now,
			in.ContentHash, in.ArchiveMailbox, in.SendLaterBaseRevision, markdown)
	} else {
		_, err = o.Exec(`INSERT INTO mail_intent_journal (
				operation_id, account_id, kind, route, state, message_id, draft_id,
				created_at, updated_at, content_hash, archive_mailbox
			) VALUES (?, ?, ?, NULL, 'pending', ?, ?, ?, ?, ?, ?)`,
			in.OperationID, in.AccountID, string(in.Kind), in.MessageID, in.DraftID, in.Now, in.Now,
			in.ContentHash, in.ArchiveMailbox)
	}
	if err != nil {
		return nil, err
	}
	if in.NotBefore != nil || in.Actor != nil {
		if _, err := o.Exec(`UPDATE mail_intent_journal SET not_before = ?, actor = ? WHERE operation_id = ?`,
			in.NotBefore, in.Actor, in.OperationID); err != nil {
			return nil, err
		}
	}
	return mailIntentResult(kind, o, in.OperationID)
}

// JournalMailIntentEntry is one row of JournalMailIntents.
type JournalMailIntentEntry struct {
	OperationID string `json:"operationID"`
	AccountID   string `json:"accountID"`
	MessageID   string `json:"messageID"`
}

// JournalMailIntentsOp is journalMailIntents' arguments.
type JournalMailIntentsOp struct {
	Entries        []JournalMailIntentEntry `json:"entries"`
	Kind           MailIntentKind           `json:"intentKind"`
	ArchiveMailbox *string                  `json:"archiveMailbox,omitempty"`
	// Actor is who made every row's change (core-api ActionActor as JSON, #24); nil: the person.
	Actor *string `json:"actor,omitempty"`
	Now   float64 `json:"now"`
}

// journalMailIntents ports journalMailIntents(_:kind:archiveMailbox:now:): journals many message intents of one
// kind (an archive batch) as `pending`, all in one write: either every row exists afterwards or none does (a
// duplicate operation ID fails the whole op).
func journalMailIntents(o *OpTx, in JournalMailIntentsOp) (any, error) {
	if !in.Kind.valid() {
		return nil, journalInvalidEnum("intentKind", in.Kind)
	}
	if !in.Kind.targetsMessage() || !hasValidFolder(in.Kind, in.ArchiveMailbox) {
		return nil, Refuse(RefusalInvalidMailIntent)
	}
	for _, entry := range in.Entries {
		if !isValidOperationID(entry.OperationID) {
			return nil, Refuse(RefusalInvalidMailIntent)
		}
	}
	ids, operations := make([]string, 0, len(in.Entries)), make([]string, 0, len(in.Entries))
	for _, entry := range in.Entries {
		if _, err := o.Exec(`INSERT INTO mail_intent_journal (
				operation_id, account_id, kind, route, state, message_id, draft_id,
				created_at, updated_at, content_hash, archive_mailbox, actor
			) VALUES (?, ?, ?, NULL, 'pending', ?, NULL, ?, ?, NULL, ?, ?)`,
			entry.OperationID, entry.AccountID, string(in.Kind), entry.MessageID, in.Now, in.Now, in.ArchiveMailbox, in.Actor); err != nil {
			return nil, err
		}
		ids = append(ids, entry.MessageID)
		operations = append(operations, entry.OperationID)
	}
	if len(ids) > 0 {
		o.Changed(ChangeMailbox, ids...)
		o.Changed(ChangeIntentChanged, operations...)
	}
	return JournalVoidResult{Kind: "JournalMailIntentsResult"}, nil
}

// BeginMailIntentDispatchesOp is beginMailIntentDispatches' arguments.
type BeginMailIntentDispatchesOp struct {
	OperationIDs       []string `json:"operationIDs"`
	CanonicalOperation []byte   `json:"canonicalOperation"`
	IdempotencyKey     string   `json:"idempotencyKey"`
	Now                float64  `json:"now"`
}

// beginMailIntentDispatches ports beginMailIntentDispatches(operationIDs:canonicalOperation:idempotencyKey:now:):
// `pending → dispatching(node)` for the rows of one Node operation that carries them all (an archive batch),
// in one write: the signed bytes are stored once, under the key each row now carries
// (`mail_intent_batch_operations`). A row that is no longer `pending` and unrouted (or of another account than
// the first) fails the whole write (generationConflict).
func beginMailIntentDispatches(o *OpTx, in BeginMailIntentDispatchesOp) (any, error) {
	if !isValidOperationID(in.IdempotencyKey) || len(in.OperationIDs) == 0 {
		return nil, Refuse(RefusalInvalidMailIntent)
	}
	first, err := requireMailIntent(o, in.OperationIDs[0])
	if err != nil {
		return nil, err
	}
	if _, err := o.Exec(`INSERT INTO mail_intent_batch_operations (idempotency_key, account_id, canonical_operation, created_at)
		VALUES (?, ?, ?, ?)`, in.IdempotencyKey, first.AccountID, in.CanonicalOperation, in.Now); err != nil {
		return nil, err
	}
	begun := make([]MailIntentRecord, 0, len(in.OperationIDs))
	for _, operationID := range in.OperationIDs {
		if err := journalExecOne(o, `UPDATE mail_intent_journal
			SET state = 'dispatching', route = 'node', updated_at = ?,
				canonical_operation = NULL, idempotency_key = ?, send_revision = NULL,
				next_attempt_at = NULL
			WHERE operation_id = ? AND state = 'pending' AND route IS NULL AND account_id = ?`,
			in.Now, in.IdempotencyKey, operationID, first.AccountID); err != nil {
			return nil, err
		}
		if err := clearDirectDeferrals(o, operationID); err != nil {
			return nil, err
		}
		record, err := requireMailIntent(o, operationID)
		if err != nil {
			return nil, err
		}
		begun = append(begun, record)
	}
	changedIntents(o, begun...)
	return MailIntentsResult{Kind: "BeginMailIntentDispatchesResult", Records: begun}, nil
}

// StoreMailIntentBatchOperationOp is storeMailIntentBatchOperation's arguments; Replacing is the old key.
type StoreMailIntentBatchOperationOp struct {
	Replacing          string  `json:"replacing"`
	IdempotencyKey     string  `json:"idempotencyKey"`
	CanonicalOperation []byte  `json:"canonicalOperation"`
	Now                float64 `json:"now"`
}

// storeMailIntentBatchOperation ports storeMailIntentBatchOperation(replacing:idempotencyKey:canonicalOperation:
// now:): an archive batch signed again under the new key (a stale authority epoch): its bytes are stored under
// the new key, every row of it still `dispatching` moves to that key, and the old bytes go once no row carries
// them. Returns the rows under the new key, by operation ID.
func storeMailIntentBatchOperation(o *OpTx, in StoreMailIntentBatchOperationOp) (any, error) {
	if !isValidOperationID(in.IdempotencyKey) || len(in.CanonicalOperation) == 0 {
		return nil, Refuse(RefusalInvalidMailIntent)
	}
	var accountID string
	if err := o.QueryRow(`SELECT account_id FROM mail_intent_batch_operations WHERE idempotency_key = ?`,
		in.Replacing).Scan(&accountID); err != nil {
		if err == sql.ErrNoRows {
			return nil, Refuse(RefusalMailIntentNotFound, in.Replacing)
		}
		return nil, err
	}
	if _, err := o.Exec(`INSERT INTO mail_intent_batch_operations (idempotency_key, account_id, canonical_operation, created_at)
		VALUES (?, ?, ?, ?)`, in.IdempotencyKey, accountID, in.CanonicalOperation, in.Now); err != nil {
		return nil, err
	}
	result, err := o.Exec(`UPDATE mail_intent_journal SET idempotency_key = ?, updated_at = ?
		WHERE idempotency_key = ? AND route = 'node' AND state = 'dispatching' AND canonical_operation IS NULL`,
		in.IdempotencyKey, in.Now, in.Replacing)
	if err != nil {
		return nil, err
	}
	if n, err := result.RowsAffected(); err != nil {
		return nil, err
	} else if n == 0 {
		return nil, Refuse(RefusalGenerationConflict)
	}
	if err := pruneBatchOperation(o, in.Replacing); err != nil {
		return nil, err
	}
	records, err := queryMailIntents(o, `WHERE idempotency_key = ? ORDER BY operation_id`, in.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	changedIntents(o, records...)
	return MailIntentsResult{Kind: "StoreMailIntentBatchOperationResult", Records: records}, nil
}

func pruneBatchOperation(o *OpTx, key string) error {
	_, err := o.Exec(`DELETE FROM mail_intent_batch_operations WHERE idempotency_key = ?
		AND NOT EXISTS (SELECT 1 FROM mail_intent_journal WHERE idempotency_key = ?)`, key, key)
	return err
}

// PruneMailIntentBatchOperationOp is pruneMailIntentBatchOperation's arguments.
type PruneMailIntentBatchOperationOp struct {
	IdempotencyKey string `json:"idempotencyKey"`
}

// pruneMailIntentBatchOperation ports pruneMailIntentBatchOperation(idempotencyKey:): drops an archive batch's
// stored bytes once no row carries its key (its rows were signed again one by one). Bookkeeping: logs nothing.
func pruneMailIntentBatchOperation(o *OpTx, in PruneMailIntentBatchOperationOp) (any, error) {
	if err := pruneBatchOperation(o, in.IdempotencyKey); err != nil {
		return nil, err
	}
	return JournalVoidResult{Kind: "PruneMailIntentBatchOperationResult"}, nil
}

// BeginMailIntentDispatchOp is beginMailIntentDispatch's arguments.
type BeginMailIntentDispatchOp struct {
	OperationID        string          `json:"operationID"`
	Route              MailIntentRoute `json:"route"`
	CanonicalOperation []byte          `json:"canonicalOperation,omitempty"`
	IdempotencyKey     *string         `json:"idempotencyKey,omitempty"`
	SendRevision       *string         `json:"sendRevision,omitempty"`
	Now                float64         `json:"now"`
}

// beginMailIntentDispatch ports beginMailIntentDispatch(operationID:route:canonicalOperation:idempotencyKey:
// sendRevision:now:): compare-and-swap `pending → dispatching` that fixes the route. Direct dispatch needs
// mayDispatchDirect and never overtakes an older still-unrouted change to the same message or draft; a second
// caller, or any intent that already started, gets generationConflict. A Node dispatch ends any run of direct
// deferrals. The key defaults to the operation ID when bytes are stored.
func beginMailIntentDispatch(o *OpTx, in BeginMailIntentDispatchOp) (any, error) {
	if !in.Route.valid() {
		return nil, journalInvalidEnum("route", in.Route)
	}
	if !((in.CanonicalOperation == nil && in.IdempotencyKey == nil && in.SendRevision == nil) || in.Route == MailIntentRouteNode) ||
		(in.IdempotencyKey != nil && !isValidOperationID(*in.IdempotencyKey)) ||
		(in.SendRevision != nil && !journalIsUInt64(*in.SendRevision)) {
		return nil, Refuse(RefusalInvalidMailIntent)
	}
	current, err := requireMailIntent(o, in.OperationID)
	if err != nil {
		return nil, err
	}
	allowed := mayDispatchDirect(current)
	if in.Route == MailIntentRouteNode {
		allowed = current.State == MailIntentPending && current.Route == nil
	}
	if !allowed {
		return nil, Refuse(RefusalGenerationConflict)
	}
	if in.Route == MailIntentRouteNode && current.Kind != MailIntentCredentialPush {
		// The router read the account's source, then signed over the network, before this write. A release that
		// landed in between must not send the row to a Node the account has left: nothing would settle it (SW-1).
		// It stays pending and the next pass routes it by the account's mode. A credential push goes to the Node
		// before the account joins it, and an account without a source row is not one the router sends to a Node.
		var kind string
		err := o.QueryRow(`SELECT kind FROM account_mail_sources WHERE account_id = ?`, current.AccountID).Scan(&kind)
		if err != nil && err != sql.ErrNoRows {
			return nil, err
		}
		if err == nil && kind != sourceNodeBacked {
			return nil, Refuse(RefusalGenerationConflict, "the account left its Node")
		}
	}
	if in.Route == MailIntentRouteDirect {
		older, err := fetchOlderPendingIntent(o, current)
		if err != nil {
			return nil, err
		}
		if older != nil {
			return nil, Refuse(RefusalGenerationConflict, "older pending ", older.OperationID)
		}
	}
	key := in.IdempotencyKey
	if key == nil && in.CanonicalOperation != nil {
		key = &in.OperationID
	}
	if err := journalExecOne(o, `UPDATE mail_intent_journal
		SET state = 'dispatching', route = ?, updated_at = ?,
			canonical_operation = ?, idempotency_key = ?, send_revision = ?,
			next_attempt_at = NULL
		WHERE operation_id = ? AND state = 'pending' AND route IS NULL`,
		string(in.Route), in.Now, in.CanonicalOperation, key, in.SendRevision, in.OperationID); err != nil {
		return nil, err
	}
	if in.Route == MailIntentRouteNode {
		if err := clearDirectDeferrals(o, in.OperationID); err != nil {
			return nil, err
		}
	}
	return mailIntentResult("BeginMailIntentDispatchResult", o, in.OperationID)
}

// RecordMailIntentOutcomeOp is recordMailIntentOutcome's arguments.
type RecordMailIntentOutcomeOp struct {
	OperationID string          `json:"operationID"`
	State       MailIntentState `json:"state"`
	Now         float64         `json:"now"`
}

// recordMailIntentOutcome ports recordMailIntentOutcome(operationID:state:now:): records a dispatch outcome.
// Only the moves in MailIntentTransition are allowed; anything else is a generationConflict. An outcome ends the
// run of deferrals.
func recordMailIntentOutcome(o *OpTx, in RecordMailIntentOutcomeOp) (any, error) {
	if !in.State.valid() {
		return nil, journalInvalidEnum("state", in.State)
	}
	current, err := requireMailIntent(o, in.OperationID)
	if err != nil {
		return nil, err
	}
	if !mayRecordOutcome(current.State, in.State, current.Route) {
		return nil, Refuse(RefusalGenerationConflict)
	}
	if err := journalExecOne(o, `UPDATE mail_intent_journal SET state = ?, updated_at = ?
		WHERE operation_id = ? AND state = ? AND route = ?`,
		string(in.State), in.Now, in.OperationID, string(current.State), string(*current.Route)); err != nil {
		return nil, err
	}
	if err := clearDirectDeferrals(o, in.OperationID); err != nil {
		return nil, err
	}
	return mailIntentResult("RecordMailIntentOutcomeResult", o, in.OperationID)
}

// StoreMailIntentOperationOp is storeMailIntentOperation's arguments.
type StoreMailIntentOperationOp struct {
	OperationID        string  `json:"operationID"`
	IdempotencyKey     string  `json:"idempotencyKey"`
	CanonicalOperation []byte  `json:"canonicalOperation"`
	Now                float64 `json:"now"`
}

// storeMailIntentOperation ports storeMailIntentOperation(operationID:idempotencyKey:canonicalOperation:now:):
// stores the exact signed operation a Node intent is about to send. Only a `dispatching` intent may replace its
// operation (a re-signing after a stale authority epoch); an `uncertain` one may only gain the first one (a send
// whose draft save landed). Admitted work is never re-signed.
func storeMailIntentOperation(o *OpTx, in StoreMailIntentOperationOp) (any, error) {
	if !isValidOperationID(in.IdempotencyKey) || len(in.CanonicalOperation) == 0 {
		return nil, Refuse(RefusalInvalidMailIntent)
	}
	if _, err := requireMailIntent(o, in.OperationID); err != nil {
		return nil, err
	}
	if err := journalExecOne(o, `UPDATE mail_intent_journal
		SET canonical_operation = ?, idempotency_key = ?, updated_at = ?
		WHERE operation_id = ? AND route = 'node' AND kind NOT IN ('save_draft', 'credential_push')
		  AND (state = 'dispatching' OR (state = 'uncertain' AND canonical_operation IS NULL))`,
		in.CanonicalOperation, in.IdempotencyKey, in.Now, in.OperationID); err != nil {
		return nil, err
	}
	return mailIntentResult("StoreMailIntentOperationResult", o, in.OperationID)
}

// StoreMailIntentSaveKeyOp is storeMailIntentSaveKey's arguments.
type StoreMailIntentSaveKeyOp struct {
	OperationID    string  `json:"operationID"`
	IdempotencyKey string  `json:"idempotencyKey"`
	SendRevision   *string `json:"sendRevision,omitempty"`
	Now            float64 `json:"now"`
}

// storeMailIntentSaveKey ports storeMailIntentSaveKey(operationID:idempotencyKey:sendRevision:now:): journals
// the key a draft save is (re)signed under, and for a send the Node draft revision its send will be signed at,
// before the save leaves. Only a Node save stage may change it: a `save_draft` intent, or a send whose own
// operation was never stored.
func storeMailIntentSaveKey(o *OpTx, in StoreMailIntentSaveKeyOp) (any, error) {
	if !isValidOperationID(in.IdempotencyKey) || (in.SendRevision != nil && !journalIsUInt64(*in.SendRevision)) {
		return nil, Refuse(RefusalInvalidMailIntent)
	}
	current, err := requireMailIntent(o, in.OperationID)
	if err != nil {
		return nil, err
	}
	if in.SendRevision != nil && current.Kind != MailIntentSend {
		return nil, Refuse(RefusalInvalidMailIntent)
	}
	if err := journalExecOne(o, `UPDATE mail_intent_journal SET idempotency_key = ?, send_revision = ?, updated_at = ?
		WHERE operation_id = ? AND route = 'node' AND kind IN ('send', 'save_draft')
		  AND canonical_operation IS NULL AND state IN ('dispatching', 'admitted', 'uncertain')`,
		in.IdempotencyKey, in.SendRevision, in.Now, in.OperationID); err != nil {
		return nil, err
	}
	return mailIntentResult("StoreMailIntentSaveKeyResult", o, in.OperationID)
}

// MailIntentOperationOp is the arguments of the ops that name one intent at a time.
type MailIntentOperationOp struct {
	OperationID string  `json:"operationID"`
	Now         float64 `json:"now"`
}

// failMailIntentSaveStage ports failMailIntentSaveStage(operationID:now:): fails a Node draft-save stage: a
// `save_draft` intent, or a send whose own operation was never stored and therefore never left
// (`canonical_operation IS NULL`, so a send whose bytes were stored is never failed through here).
func failMailIntentSaveStage(o *OpTx, in MailIntentOperationOp) (any, error) {
	if _, err := requireMailIntent(o, in.OperationID); err != nil {
		return nil, err
	}
	if err := journalExecOne(o, `UPDATE mail_intent_journal SET state = 'failed', updated_at = ?
		WHERE operation_id = ? AND route = 'node' AND kind IN ('send', 'save_draft')
		  AND canonical_operation IS NULL AND state IN ('dispatching', 'admitted', 'uncertain')`,
		in.Now, in.OperationID); err != nil {
		return nil, err
	}
	return mailIntentResult("FailMailIntentSaveStageResult", o, in.OperationID)
}

// refuseUnroutedMailIntent ports refuseUnroutedMailIntent(operationID:now:): a row-specific refusal before any
// dispatch (its draft or message is gone, or the draft changed since the user approved the send): `pending`
// with no route → `failed` with no route, its deferrals cleared. Only an explicit user action resends it.
func refuseUnroutedMailIntent(o *OpTx, in MailIntentOperationOp) (any, error) {
	if _, err := requireMailIntent(o, in.OperationID); err != nil {
		return nil, err
	}
	if err := journalExecOne(o, `UPDATE mail_intent_journal SET state = 'failed', updated_at = ?,
			deferral_count = 0, deferral_reason = NULL, first_deferred_at = NULL,
			deferral_due_at = NULL, next_attempt_at = NULL
		WHERE operation_id = ? AND state = 'pending' AND route IS NULL AND kind != 'credential_push'`,
		in.Now, in.OperationID); err != nil {
		return nil, err
	}
	return mailIntentResult("RefuseUnroutedMailIntentResult", o, in.OperationID)
}

// TransientDirectDeferral is Swift's TransientDirectDeferral.
type TransientDirectDeferral struct {
	Reason        DirectDeferralReason `json:"reason"`
	Attempts      int64                `json:"attempts"`
	StartedAt     float64              `json:"startedAt"`
	NextAttemptAt float64              `json:"nextAttemptAt"`
}

// DeferDirectMailIntentOp is deferDirectMailIntent's arguments.
type DeferDirectMailIntentOp struct {
	OperationID string                   `json:"operationID"`
	Now         float64                  `json:"now"`
	Transient   *TransientDirectDeferral `json:"transient,omitempty"`
}

// deferDirectMailIntent ports deferDirectMailIntent(operationID:now:transient:): a direct dispatch that provably
// never reached the provider: `dispatching(direct)` → `pending` with no route, so a later pass dispatches it by
// the account's mode then. A transient deferral stores its reason and run and holds the row until its next
// attempt; a passing one leaves the run and the reason as they are. Swift retries it once on a busy database;
// the core's busy timeout covers that (node_journal.go).
func deferDirectMailIntent(o *OpTx, in DeferDirectMailIntentOp) (any, error) {
	if in.Transient != nil {
		if !in.Transient.Reason.valid() {
			return nil, journalInvalidEnum("deferral reason", in.Transient.Reason)
		}
		if in.Transient.Attempts < 1 {
			return nil, Refuse(RefusalInvalidMailIntent)
		}
	}
	if _, err := requireMailIntent(o, in.OperationID); err != nil {
		return nil, err
	}
	var err error
	if t := in.Transient; t != nil {
		err = journalExecOne(o, `UPDATE mail_intent_journal SET state = 'pending', route = NULL, updated_at = ?,
				deferral_reason = ?, deferral_count = ?, first_deferred_at = ?,
				deferral_due_at = ?, next_attempt_at = ?
			WHERE operation_id = ? AND state = 'dispatching' AND route = 'direct'`,
			in.Now, string(t.Reason), t.Attempts, t.StartedAt, t.NextAttemptAt, t.NextAttemptAt, in.OperationID)
	} else {
		err = journalExecOne(o, `UPDATE mail_intent_journal SET state = 'pending', route = NULL, updated_at = ?
			WHERE operation_id = ? AND state = 'dispatching' AND route = 'direct'`, in.Now, in.OperationID)
	}
	if err != nil {
		return nil, err
	}
	return mailIntentResult("DeferDirectMailIntentResult", o, in.OperationID)
}

// FailDeferredDirectMailIntentOp is failDeferredDirectMailIntent's arguments.
type FailDeferredDirectMailIntentOp struct {
	OperationID string               `json:"operationID"`
	Reason      DirectDeferralReason `json:"reason"`
	Now         float64              `json:"now"`
}

// failDeferredDirectMailIntent ports failDeferredDirectMailIntent(operationID:reason:now:): a direct dispatch
// deferred too often or too long for a transient reason: `dispatching(direct)` → `failed` (nothing was sent),
// keeping the reason for the notice. (Swift's busy retry: see deferDirectMailIntent.)
func failDeferredDirectMailIntent(o *OpTx, in FailDeferredDirectMailIntentOp) (any, error) {
	if !in.Reason.valid() {
		return nil, journalInvalidEnum("deferral reason", in.Reason)
	}
	if _, err := requireMailIntent(o, in.OperationID); err != nil {
		return nil, err
	}
	if err := journalExecOne(o, `UPDATE mail_intent_journal SET state = 'failed', updated_at = ?,
			deferral_reason = ?, next_attempt_at = NULL
		WHERE operation_id = ? AND state = 'dispatching' AND route = 'direct'`,
		in.Now, string(in.Reason), in.OperationID); err != nil {
		return nil, err
	}
	return mailIntentResult("FailDeferredDirectMailIntentResult", o, in.OperationID)
}

// MarkMailIntentReportedOp is markMailIntentReported's arguments.
type MarkMailIntentReportedOp struct {
	OperationID string `json:"operationID"`
}

// markMailIntentReported ports markMailIntentReported(operationID:): the user's own request reported this
// intent's outcome, so no later notice repeats it. An unknown operation ID changes nothing (as Swift).
// Bookkeeping: logs nothing.
func markMailIntentReported(o *OpTx, in MarkMailIntentReportedOp) (any, error) {
	if _, err := o.Exec(`UPDATE mail_intent_journal SET reported = 1 WHERE operation_id = ?`, in.OperationID); err != nil {
		return nil, err
	}
	return JournalVoidResult{Kind: "MarkMailIntentReportedResult"}, nil
}

// MailIntentAccountOp is the arguments of the account-level ops.
type MailIntentAccountOp struct {
	AccountID string  `json:"accountID"`
	Now       float64 `json:"now"`
}

func countUpdate(o *OpTx, kind, where, set string, setArgs []any, whereArgs []any) (any, error) {
	if _, err := changedIntentRows(o, where, whereArgs...); err != nil {
		return nil, err
	}
	result, err := o.Exec(`UPDATE mail_intent_journal SET `+set+` `+where, append(setArgs, whereArgs...)...)
	if err != nil {
		return nil, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	return MailIntentCountResult{Kind: kind, Count: n}, nil
}

// markNodeIntentsUnconfirmed ports markNodeIntentsUnconfirmed(accountID:now:): Node removal: the account's
// admitted, uncertain and dispatching(node) intents become unconfirmed_after_removal. Returns how many.
func markNodeIntentsUnconfirmed(o *OpTx, in MailIntentAccountOp) (any, error) {
	return countUpdate(o, "MarkNodeIntentsUnconfirmedResult",
		`WHERE account_id = ? AND route = 'node' AND state IN ('dispatching', 'admitted', 'uncertain')`,
		`state = 'unconfirmed_after_removal', updated_at = ?`, []any{in.Now}, []any{in.AccountID})
}

// SupersedePendingCredentialPushesOp is supersedePendingCredentialPushes' arguments; Keeping is the operation ID
// that stays.
type SupersedePendingCredentialPushesOp struct {
	AccountID string  `json:"accountID"`
	Keeping   string  `json:"keeping"`
	Now       float64 `json:"now"`
}

// supersedePendingCredentialPushes ports supersedePendingCredentialPushes(accountID:keeping:now:): every
// `pending` unrouted credential_push row of the account except `keeping` moves `pending → failed` (superseded).
// Returns how many.
func supersedePendingCredentialPushes(o *OpTx, in SupersedePendingCredentialPushesOp) (any, error) {
	return countUpdate(o, "SupersedePendingCredentialPushesResult",
		`WHERE account_id = ? AND kind = 'credential_push' AND state = 'pending' AND route IS NULL AND operation_id != ?`,
		`state = 'failed', updated_at = ?`, []any{in.Now}, []any{in.AccountID, in.Keeping})
}

// RecoverInterruptedMailIntentDispatchesOp is recoverInterruptedMailIntentDispatches' arguments.
type RecoverInterruptedMailIntentDispatchesOp struct {
	DispatchedBefore float64 `json:"dispatchedBefore"`
	Now              float64 `json:"now"`
}

// recoverInterruptedMailIntentDispatches ports recoverInterruptedMailIntentDispatches(dispatchedBefore:now:):
// service start: a `dispatching(node)` intent last written before this process started was interrupted after
// its request may have left, so it becomes `uncertain` and is never replayed directly. An interrupted
// `dispatching(direct)` intent is left as it is. Returns how many.
func recoverInterruptedMailIntentDispatches(o *OpTx, in RecoverInterruptedMailIntentDispatchesOp) (any, error) {
	return countUpdate(o, "RecoverInterruptedMailIntentDispatchesResult",
		`WHERE route = 'node' AND state = 'dispatching' AND updated_at < ?`,
		`state = 'uncertain', updated_at = ?`, []any{in.Now}, []any{in.DispatchedBefore})
}

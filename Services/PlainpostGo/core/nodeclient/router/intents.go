package router

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The router's public API: a user's change is journaled and dispatched at once; the account-level passes drain,
// settle and list what is left (MailIntentRouter.swift "User changes", "Account-level passes").

// PerformIntent journals and dispatches a message change (mark_read, mark_unread, archive, delete, flag, unflag,
// move). folder is a move's folder (required) or an archive's destination. operationID "" is a fresh one; a
// caller that may retry the same change (a durable job) passes a stable one and gets the stored row again.
func (r *Router) PerformIntent(ctx context.Context, kind sqlite.MailIntentKind, messageID string, folder *string, operationID string) (Dispatch, error) {
	return r.PerformIntentWith(ctx, kind, messageID, folder, IntentOptions{OperationID: operationID})
}

// SendLaterSave is how a Send Later draft save is signed (journaled with the row).
type SendLaterSave struct {
	BaseRevision    *string
	CarriesMarkdown bool
}

// SaveDraftIntent journals and dispatches a draft save: to the Node in Node mode, else appended to the provider's
// drafts mailbox over IMAP (decision 4, owner decision 8, both apps). draft is the content to save; nil reads the
// stored draft draftID.
func (r *Router) SaveDraftIntent(ctx context.Context, draftID string, draft *sqlite.DraftRecord, operationID string, sendLater *SendLaterSave) (Dispatch, error) {
	if draft == nil {
		stored, found, err := r.cfg.Store.LoadDraft(ctx, draftID)
		if err != nil {
			return Dispatch{}, err
		}
		if !found {
			return Dispatch{}, sqlite.ErrDraftNotFound
		}
		draft = &stored
	}
	entry := journalEntry{account: draft.AccountID, kind: sqlite.MailIntentSaveDraft, draftID: &draft.ID, draft: draft, operationID: operationID}
	if sendLater != nil {
		entry.sendLaterBase, entry.sendLaterMarkdown = sendLater.BaseRevision, sendLater.CarriesMarkdown
	}
	return r.journalAndDispatch(ctx, entry)
}

type journalEntry struct {
	account           string
	kind              sqlite.MailIntentKind
	messageID         *string
	draftID           *string
	draft             *sqlite.DraftRecord
	contentHash       *string
	folder            *string
	operationID       string
	sendLaterBase     *string
	sendLaterMarkdown bool
	options           IntentOptions
}

// journalAndDispatch is Swift's journalAndDispatch: source first, the row journaled, shown early, then dispatched
// once as the user's own change, once its undo window is over. A pure Direct account's message change goes the
// Direct account route (direct_account.go); its drafts and sends never reach the router.
func (r *Router) journalAndDispatch(ctx context.Context, entry journalEntry) (Dispatch, error) {
	d, err := r.journalAndDispatchEntry(ctx, entry)
	if err == nil && entry.messageID != nil && movesToInbox(entry.kind, entry.folder) {
		r.keepFromAutoDone(ctx, *entry.messageID)
	}
	return d, err
}

// movesToInbox is a change that puts a message back in the Inbox: a move there (an Undo of an archive journals one).
func movesToInbox(kind sqlite.MailIntentKind, folder *string) bool {
	return kind == sqlite.MailIntentMove && folder != nil && strings.EqualFold(*folder, "INBOX")
}

// keepFromAutoDone records that the person moved messageIDs back to the Inbox on this device (Auto Done in the core,
// decision 5's kept): Auto Done never takes them again. A write that fails is only a missed guard: the move stands.
func (r *Router) keepFromAutoDone(ctx context.Context, messageIDs ...string) {
	_, _ = r.cfg.Store.MarkAutoDoneKept(context.WithoutCancel(ctx), messageIDs)
}

// journalAndDispatchEntry is journalAndDispatch before Auto Done's guard.
func (r *Router) journalAndDispatchEntry(ctx context.Context, entry journalEntry) (Dispatch, error) {
	if entry.options.Actor == nil {
		entry.options.Actor = ActorOf(ctx)
	}
	source, err := r.cfg.Store.AccountMailSourceOf(ctx, entry.account)
	if err != nil {
		return Dispatch{}, err
	}
	if !source.IsNodeBacked() {
		return r.journalDirectAccount(ctx, entry)
	}
	operationID := entry.operationID
	if operationID == "" {
		operationID = NewOperationID()
	}
	record, err := r.journalRow(ctx, entry, operationID)
	if err != nil {
		if isRefusal(err, sqlite.RefusalInvalidMailIntent) {
			return Dispatch{}, ErrInvalidIntent
		}
		return Dispatch{}, err
	}
	r.changed()
	r.showQueuedChange(ctx, record)
	r.showQueuedSeen(ctx, record)
	undoEntryID := r.recordNodeUndo(ctx, entry, record)
	if record.State == sqlite.MailIntentPending && record.Route == nil && r.notYetDue(record) {
		r.wake(record.AccountID, *record.NotBefore)
		d := r.describe(record)
		d.UndoEntryID = undoEntryID
		return d, nil
	}
	// A retried caller reusing the ID of a row that is backing off doesn't spend an attempt early.
	if record.State == sqlite.MailIntentPending && record.Route == nil && r.isBackingOff(ctx, record) {
		detail := ""
		if record.DeferralReason != nil {
			detail = DeferralMessage(*record.DeferralReason) + " It will retry."
		}
		return r.waiting(record, detail), nil
	}
	result := r.dispatchGuarded(ctx, record, entry.draft).dispatch
	if terminal(result.State) {
		r.markReported(ctx, record.OperationID)
	}
	result.UndoEntryID = undoEntryID
	return result, nil
}

// recordNodeUndo makes a Node-backed account's undo entry (IntentOptions.Undo), from what its presentation recorded.
func (r *Router) recordNodeUndo(ctx context.Context, entry journalEntry, record sqlite.MailIntentRecord) string {
	undo := r.undoRequest(entry.options, r.now())
	if undo == nil || record.MessageID == nil {
		return ""
	}
	if err := r.apply(ctx, sqlite.FamilyDirect, journalOp("RecordUndoEntry", sqlite.RecordUndoEntryOp{Undo: *undo,
		OperationID: record.OperationID, AccountID: record.AccountID, Kind: record.Kind, MessageID: *record.MessageID,
		Actor: entry.options.Actor, Now: r.seconds()}), nil); err != nil {
		return ""
	}
	return undo.EntryID
}

// journalRow journals entry under operationID. For a send, the draft's lock check and the journal write are one
// step (Swift's actor): two sends of one draft submitted at once must not both find it unlocked and journal two rows,
// which would send it twice.
func (r *Router) journalRow(ctx context.Context, entry journalEntry, operationID string) (sqlite.MailIntentRecord, error) {
	if entry.kind == sqlite.MailIntentSend && entry.draftID != nil {
		r.sendJournal.Lock()
		defer r.sendJournal.Unlock()
		locked, err := r.sendLocked(ctx, operationID, *entry.draftID)
		if err != nil {
			return sqlite.MailIntentRecord{}, err
		}
		if locked {
			return sqlite.MailIntentRecord{}, ErrSendInProgress
		}
	}
	var notBefore *float64
	if entry.options.UndoWindow > 0 && entry.messageID != nil {
		at := sqlite.TimeSeconds(r.now().Add(entry.options.UndoWindow))
		notBefore = &at
	}
	return r.applyRecord(ctx, "JournalMailIntent", sqlite.JournalMailIntentOp{
		OperationID: operationID, AccountID: entry.account, Kind: entry.kind, MessageID: entry.messageID, DraftID: entry.draftID,
		ContentHash: entry.contentHash, ArchiveMailbox: entry.folder, SendLaterBaseRevision: entry.sendLaterBase,
		SendLaterCarriesMarkdown: entry.sendLaterMarkdown, NotBefore: notBefore, Actor: entry.options.Actor, Now: r.seconds()})
}

// sendLocked: another send of draftID (not the row operationID itself, which a retrying caller journals again) is
// queued, in flight or done.
func (r *Router) sendLocked(ctx context.Context, operationID, draftID string) (bool, error) {
	existing, err := r.cfg.Store.MailIntent(ctx, operationID)
	if err != nil || existing != nil {
		return false, err
	}
	return r.cfg.Store.MailIntentSendInFlight(ctx, draftID)
}

// RerouteUnstarted is rerouteUnstartedDirectIntents: on the Node's return, how many unstarted rows the next
// drain sends through the Node (their route is fixed only when that dispatch begins, so nothing is written).
func (r *Router) RerouteUnstarted(ctx context.Context, account string) (int, error) {
	rows, err := r.cfg.Store.UnstartedMailIntents(ctx, account)
	return len(rows), err
}

// NewOperationID is a fresh lower-case UUIDv4.
func NewOperationID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// OperationIDDerivedFrom is MailIntentRecord.operationID(derivedFrom:): a stable lower-case UUID from seed
// (SHA-256, version 5 bits as Swift sets them).
func OperationIDDerivedFrom(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	b := sum[:16]
	b[6] = b[6]&0x0f | 0x50
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// rekey is a fresh key derived from the current one (a stale-epoch re-sign, or a redone draft save).
func rekey(key string) string { return OperationIDDerivedFrom("plainpost.mail-intent.rekey\x00" + key) }

func targetsMessage(kind sqlite.MailIntentKind) bool {
	switch kind {
	case sqlite.MailIntentMarkRead, sqlite.MailIntentMarkUnread, sqlite.MailIntentArchive, sqlite.MailIntentDelete,
		sqlite.MailIntentFlag, sqlite.MailIntentUnflag, sqlite.MailIntentMove:
		return true
	}
	return false
}

// validFolder is MailIntentRecord.hasValidFolder: a move needs one, an archive may have one, others none.
func validFolder(kind sqlite.MailIntentKind, folder *string) bool {
	switch kind {
	case sqlite.MailIntentMove:
		return folder != nil && *folder != ""
	case sqlite.MailIntentArchive:
		return true
	}
	return folder == nil
}

// targets are the record's targets ("message:…", "draft:…").
func targets(record sqlite.MailIntentRecord) []string {
	var out []string
	if record.MessageID != nil {
		out = append(out, "message:"+*record.MessageID)
	}
	if record.DraftID != nil {
		out = append(out, "draft:"+*record.DraftID)
	}
	return out
}

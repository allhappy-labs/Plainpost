package device

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/failure"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Direct mailbox actions (phase 4, P4-d2): Swift's DirectMailboxActionService and the iPhone's
// IOSDirectInboxActionHandler / the Mac's PlainpostServiceOperations.mailAction, one implementation for both apps.
//
// Semantics, as Swift's:
//   - Read and unread are local first and durable: is_seen and the seen intent are written at once, and a seen job
//     in the journal stores \Seen on the server (Swift's mailbox-flag job), retried with backoff.
//   - Flag, move, archive, delete and delete permanently are provider first: the IMAP command runs, then the store
//     writes what the server confirmed (applyConfirmedMailboxAction). The UI's optimistic overlay is the optimistic
//     state, as today. While the command runs the action is a running journal row, so a crash in between hands it
//     back on the next open and it is carried out again (a copy the server already moved is a no-op the next
//     sync reconciles).
//   - Mark as Spam and Not Spam are moves (to the Junk folder, and to the Inbox).
//   - Every copy moves or is deleted with the message (Purelymail's duplicate UIDs, P4-0).
//   - Gmail archives by dropping only \Inbox (decision 14): from INBOX a move to All Mail, elsewhere a label removal;
//     the message stays under its other labels.

// Action is one inbox action.
type Action string

const (
	ActionMarkRead          Action = "markRead"
	ActionMarkUnread        Action = "markUnread"
	ActionFlag              Action = "flag"
	ActionUnflag            Action = "unflag"
	ActionMove              Action = "move"
	ActionArchive           Action = "archive"
	ActionDelete            Action = "delete"
	ActionDeletePermanently Action = "deletePermanently"
	ActionMarkAsJunk        Action = "markAsJunk"
	ActionMarkNotJunk       Action = "markNotJunk"
)

// DeleteOutcome raw values (TrashDelete.swift).
const (
	DeleteMovedToTrash       = "moved_to_trash"
	DeleteAlreadyInTrash     = "already_in_trash"
	DeleteDeletedPermanently = "deleted_permanently"
)

// ActionRequest is one action on one message.
type ActionRequest struct {
	// AccountID is the account the UI shows the message under; the message must be its.
	AccountID string `json:"accountID"`
	MessageID string `json:"messageID"`
	Action    Action `json:"action"`
	// Destination: move's folder (required); markAsJunk's Junk and markNotJunk's Inbox (absent: resolved from the
	// account's folders); archive's requested folder (absent or "Archive": the account's Archive).
	Destination string `json:"destination,omitempty"`
	// ShownIn and ShownUID name the copy the user acted on (actionMembership(shownIn:uid:)).
	ShownIn  string `json:"shownIn,omitempty"`
	ShownUID *int64 `json:"shownUID,omitempty"`
	// ExpectedSourceGeneration pins the account's Direct source generation (absent: any eligible source).
	ExpectedSourceGeneration *int64 `json:"expectedSourceGeneration,omitempty"`
	// At is a store-first change's copy (client-runtime design §2.2, slice A2): the router took it out of the list
	// when it journaled the change, so the action acts on it instead of looking the copy up, writes nothing to the
	// store (the router settles the change and its presentation in one write) and journals no row of its own (the
	// router's journal is the durable record; recovery never runs both). AtDuplicates are its duplicate UIDs there.
	At           *sqlite.Membership `json:"-"`
	AtDuplicates []int64            `json:"-"`
}

// ActionResult is DirectMailboxActionResult as the hosts read it.
type ActionResult struct {
	MessageID string
	// MailboxPath is where the message is now, for archive, moves and a delete that left it (else "").
	MailboxPath     string
	Seen            *bool
	Deleted         bool
	DeleteOutcome   string
	AlreadyArchived bool
	// DestinationKey is the moved copy's (UIDVALIDITY, UID) when the server named it (COPYUID); nil otherwise.
	DestinationKey *[2]int64
}

// ErrMessageGone: a store-first change's copy isn't on the server any more (no such UID).
var ErrMessageGone = errors.New("device: the message's copy is gone")

// FolderMissingError: a store-first move's destination folder isn't the account's.
type FolderMissingError struct{ Folder string }

func (e *FolderMissingError) Error() string { return "device: no folder " + e.Folder }

// ErrWrongAccount is permissionDenied: the message isn't the selected account's.
var ErrWrongAccount = errors.New("device: the message belongs to another account")

// refused is a user-facing refusal (PlainpostError.validationFailed).
func refused(message string) error { return sqlite.Refused(message) }

// PerformAction runs one action and returns its result. Read and unread return once their local write
// committed; the rest once the server confirmed and the store recorded it.
func (e *Engine) PerformAction(ctx context.Context, request ActionRequest) (ActionResult, error) {
	run, done, err := e.beginCommit(ctx)
	if err != nil {
		return ActionResult{}, err
	}
	defer done()
	return e.performAction(run, request, "")
}

func (e *Engine) performAction(ctx context.Context, request ActionRequest, journalID string) (ActionResult, error) {
	// fromRunner: the journal re-runs a row (after a crash); runOneJob then decides retry or failure, so a
	// transient error here must not end the row (R4 go-core 5).
	fromRunner := journalID != ""
	owner, _, deleted, found, err := e.cfg.Store.MessageOwner(ctx, request.MessageID)
	if err != nil {
		return ActionResult{}, err
	}
	storeFirst := request.At != nil
	if !found || (deleted && !storeFirst) {
		return ActionResult{}, refused("Message was not found.")
	}
	if request.AccountID != "" && owner != "" && owner != request.AccountID {
		return ActionResult{}, ErrWrongAccount
	}
	accountID := owner
	if accountID == "" {
		accountID = request.AccountID
	}
	source, err := e.cfg.Store.AccountDirectSource(ctx, accountID)
	if err != nil {
		return ActionResult{}, err
	}
	if !source.Eligible(true) || (request.ExpectedSourceGeneration != nil && (!source.Present || source.Generation != *request.ExpectedSourceGeneration)) {
		return ActionResult{}, sqlite.ErrSourceChanged
	}
	switch request.Action {
	case ActionMarkRead, ActionMarkUnread:
		seen := request.Action == ActionMarkRead
		seq, err := e.cfg.Store.PersistDesiredSeen(ctx, request.MessageID, seen, request.ExpectedSourceGeneration)
		if err != nil {
			return ActionResult{}, err
		}
		e.changed(accountID, seq)
		if err := e.enqueueSeen(ctx); err != nil {
			e.log("seen job: " + err.Error())
		}
		e.KickJournal()
		return ActionResult{MessageID: request.MessageID, Seen: &seen}, nil
	case ActionFlag, ActionUnflag, ActionMove, ActionMarkAsJunk, ActionMarkNotJunk, ActionArchive, ActionDelete, ActionDeletePermanently:
	default:
		return ActionResult{}, refused("Unknown mail action.")
	}
	var membership sqlite.Membership
	if storeFirst {
		membership = *request.At
		membership.MessageID = request.MessageID
	} else if membership, err = e.cfg.Store.ActionMembership(ctx, request.MessageID, request.ShownIn, request.ShownUID); err != nil {
		return ActionResult{}, err
	}
	if membership.AccountID != accountID {
		return ActionResult{}, ErrWrongAccount
	}
	cachedRows, err := e.cfg.Store.CachedMailboxes(ctx, accountID)
	if err != nil {
		return ActionResult{}, err
	}
	cached := mailboxList(cachedRows)
	result := ActionResult{MessageID: request.MessageID}
	// Prechecks that need no server.
	switch request.Action {
	case ActionDelete:
		if isInTrash(membership.MailboxPath, cached) {
			result.DeleteOutcome = DeleteAlreadyInTrash
			result.MailboxPath = membership.MailboxPath
			return result, e.finishJournal(ctx, journalID)
		}
	case ActionArchive:
		if dest := archiveDestination(request.Destination, cached); dest != "" && strings.EqualFold(dest, membership.MailboxPath) {
			result.AlreadyArchived = true
			result.MailboxPath = membership.MailboxPath
			return result, e.finishJournal(ctx, journalID)
		}
	case ActionMove, ActionMarkAsJunk, ActionMarkNotJunk:
		destination := request.Destination
		switch {
		case destination == "" && request.Action == ActionMarkAsJunk:
			if destination = junkPath(cached); destination == "" {
				return ActionResult{}, refused(noJunkMessage)
			}
		case destination == "" && request.Action == ActionMarkNotJunk:
			destination = inboxRolePath(cached)
		case destination == "" && storeFirst:
			return ActionResult{}, &FolderMissingError{}
		case destination == "":
			return ActionResult{}, refused(folderNotInAccountMessage)
		}
		if _, ok := cached.find(destination); !ok {
			if storeFirst {
				return ActionResult{}, &FolderMissingError{Folder: destination}
			}
			return ActionResult{}, refused(folderNotInAccountMessage)
		}
		if destination == membership.MailboxPath {
			result.MailboxPath = destination
			return result, e.finishJournal(ctx, journalID)
		}
		request.Destination = destination
	}
	if membership.UIDValidity <= 0 || membership.UID <= 0 {
		return ActionResult{}, refused(mailboxStateChangedMessage)
	}
	duplicates := request.AtDuplicates
	if !storeFirst {
		if duplicates, err = e.cfg.Store.DuplicateUIDs(ctx, membership); err != nil {
			return ActionResult{}, err
		}
	}
	if journalID == "" && !storeFirst {
		payload, _ := json.Marshal(request)
		row, _, err := e.cfg.Store.EnqueueMutation(ctx, sqlite.Mutation{Kind: sqlite.MutationAction, AccountID: accountID, MessageID: request.MessageID,
			IdempotencyKey: "action:" + newID(), PayloadJSON: string(payload), State: sqlite.MutationRunning, MaxAttempts: 2}, false)
		if err != nil {
			return ActionResult{}, err
		}
		journalID = row.ID
	}
	confirmed := sqlite.ConfirmedAction{Membership: membership, ExpectedSource: request.ExpectedSourceGeneration, JournalID: journalID}
	err = e.withSession(ctx, accountID, func(session provider.ProviderSession) error {
		source := mailboxRef(accountID, membership.MailboxPath, uint32(membership.UIDValidity))
		ref := provider.ProviderMessageRef{Mailbox: source, RawID: strconv.FormatInt(membership.UID, 10)}
		dupIDs := rawIDs(duplicates)
		switch request.Action {
		case ActionFlag, ActionUnflag:
			// A store-first star must reach a message: on a copy another client moved meanwhile the store changes
			// nothing, and the answer is the copy gone, not a star that then holds against the server (DS-3).
			op := provider.SetFlagsOperation{Ref: ref, RequireExisting: storeFirst}
			if request.Action == ActionFlag {
				op.Add = []provider.MessageFlag{provider.FlagFlagged}
			} else {
				op.Remove = []provider.MessageFlag{provider.FlagFlagged}
			}
			confirmed.Kind, confirmed.Flagged = sqlite.ConfirmedFlag, request.Action == ActionFlag
			operationID := journalID
			if operationID == "" {
				operationID = "flag-" + newID()
			}
			outcome, err := session.Apply(ctx, provider.Operation{ID: operationID, Kind: provider.OperationSetFlags, SetFlags: &op})
			if storeFirst {
				if gone := storeFirstError(outcome, err); gone != nil {
					return gone
				}
			}
			return mapRefusalOutcome(outcome, err, "update")
		case ActionMove, ActionMarkAsJunk, ActionMarkNotJunk:
			key, err := e.move(ctx, session, accountID, ref, request.Destination, dupIDs, false, storeFirst)
			if err != nil {
				return err
			}
			confirmed.Kind, confirmed.Destination, confirmed.DestinationKey, confirmed.DuplicateUIDs = sqlite.ConfirmedMove, request.Destination, key, duplicates
			result.MailboxPath = request.Destination
			return nil
		case ActionArchive:
			destination, err := e.resolveArchive(ctx, session, accountID, request.Destination, cached)
			if err != nil {
				return err
			}
			if strings.EqualFold(destination, membership.MailboxPath) {
				result.AlreadyArchived = true
				result.MailboxPath = membership.MailboxPath
				confirmed.Kind = -1
				return nil
			}
			gmail := session.Capabilities().Provider == provider.ProviderGmail
			key, err := e.move(ctx, session, accountID, ref, destination, dupIDs, gmail, storeFirst)
			if err != nil {
				return err
			}
			confirmed.Kind, confirmed.Destination, confirmed.DestinationKey, confirmed.DuplicateUIDs = sqlite.ConfirmedMove, destination, key, duplicates
			if gmail {
				confirmed.Kind = sqlite.ConfirmedGmailArchive
			}
			result.MailboxPath = destination
			return nil
		case ActionDelete, ActionDeletePermanently:
			permanent := request.Action == ActionDeletePermanently
			list := cached
			trash := trashPath(list)
			if trash == "" {
				fresh, err := e.discover(ctx, session, accountID)
				if err != nil {
					return err
				}
				list, trash = fresh, trashPath(fresh)
			}
			inTrash := membership.MailboxPath == trash || isInTrash(membership.MailboxPath, list)
			switch {
			case permanent && !inTrash:
				return refused(permanentOutsideTrashText)
			case permanent && storeFirst:
				// Permanent delete never goes store-first (D8): it stays provider first.
				return refused("Permanent delete waits for the server.")
			case permanent:
				ops, ok := session.(provider.DeviceMailboxOps)
				if !ok {
					return provider.NewError(provider.TagUnsupported, provider.RetryNever, 0, nil)
				}
				if err := mapRefusal(ops.EraseMessages(ctx, ref, dupIDs), "delete"); err != nil {
					return err
				}
				confirmed.Kind, confirmed.DuplicateUIDs = sqlite.ConfirmedErase, duplicates
				result.DeleteOutcome = DeleteDeletedPermanently
				return nil
			case inTrash:
				result.DeleteOutcome = DeleteAlreadyInTrash
				result.MailboxPath = membership.MailboxPath
				confirmed.Kind = -1
				return nil
			case trash == "":
				return refused(noTrashMessage)
			}
			key, err := e.move(ctx, session, accountID, ref, trash, dupIDs, false, storeFirst)
			if err != nil {
				return err
			}
			confirmed.Kind, confirmed.Destination, confirmed.DestinationKey, confirmed.DuplicateUIDs = sqlite.ConfirmedTrash, trash, key, duplicates
			result.DeleteOutcome = DeleteMovedToTrash
			result.MailboxPath = trash
			return nil
		}
		return nil
	})
	if err != nil {
		if !fromRunner && journalID != "" {
			_ = e.cfg.Store.FinishMutation(context.WithoutCancel(ctx), journalID, sqlite.MutationFailed, err.Error())
		}
		return ActionResult{}, err
	}
	if confirmed.Kind < 0 {
		return result, e.finishJournal(ctx, journalID)
	}
	if storeFirst {
		// The router settles it (SettleDirectMailIntent): the provider's copy, when named, replaces the placeholder.
		result.DestinationKey = confirmed.DestinationKey
		if request.Action == ActionFlag || request.Action == ActionUnflag {
			result.MailboxPath = ""
		}
		return result, nil
	}
	mailboxPath, deletedNow, seq, err := e.cfg.Store.ApplyConfirmedAction(context.WithoutCancel(ctx), confirmed)
	if err != nil {
		if !fromRunner {
			_ = e.cfg.Store.FinishMutation(context.WithoutCancel(ctx), journalID, sqlite.MutationFailed, err.Error())
		}
		return ActionResult{}, err
	}
	e.changed(accountID, seq)
	if deletedNow {
		e.messagesErased(context.WithoutCancel(ctx), accountID, []string{confirmed.Membership.MessageID})
	}
	result.Deleted = deletedNow
	if request.Action == ActionFlag || request.Action == ActionUnflag {
		result.MailboxPath = ""
	} else if !deletedNow && result.MailboxPath == "" {
		result.MailboxPath = mailboxPath
	}
	return result, nil
}

func (e *Engine) finishJournal(ctx context.Context, id string) error {
	if id == "" {
		return nil
	}
	return e.cfg.Store.FinishMutation(context.WithoutCancel(ctx), id, sqlite.MutationCompleted, "")
}

// move moves ref and its copies to destination (archive: Gmail drops \Inbox), after binding the destination's
// UIDVALIDITY. It returns ref's copy in destination (UIDVALIDITY, UID) when the server named it (COPYUID), so the
// stored copy is the server's and the next action on it needs no sync first; nil leaves a local key until then.
func (e *Engine) move(ctx context.Context, session provider.ProviderSession, accountID string, ref provider.ProviderMessageRef, destination string, duplicates []string, archive, storeFirst bool) (*[2]int64, error) {
	validity, err := e.uidValidity(ctx, session, destination)
	if err != nil {
		// The cached folder list can outlive a folder deleted or renamed on the server. A store-first move answers
		// that as a missing folder, so the change fails and the message is put back; otherwise it was retried, or
		// read back, against the missing folder for good (DS-2).
		if storeFirst && isMailboxMissing(err) {
			return nil, &FolderMissingError{Folder: destination}
		}
		return nil, err
	}
	verb := "move"
	if archive {
		verb = "archive"
	}
	op := provider.MoveOperation{Ref: ref, Destination: mailboxRef(accountID, destination, validity), Archive: archive, Duplicates: duplicates}
	outcome, err := session.Apply(ctx, provider.Operation{ID: "move-" + newID(), Kind: provider.OperationMove, Move: &op})
	if storeFirst {
		if gone := storeFirstError(outcome, err); gone != nil {
			return nil, gone
		}
	}
	if err := mapRefusalOutcome(outcome, err, verb); err != nil {
		return nil, err
	}
	if uid, err := strconv.ParseInt(outcome.DestinationRawID, 10, 64); err == nil && uid > 0 && validity > 0 {
		return &[2]int64{int64(validity), uid}, nil
	}
	return nil, nil
}

// isMailboxMissing: the server answered that the folder does not exist.
func isMailboxMissing(err error) bool {
	var providerErr *provider.ProviderError
	return errors.As(err, &providerErr) && providerErr.Tag == provider.TagNotFound
}

func (e *Engine) uidValidity(ctx context.Context, session provider.ProviderSession, mailboxPath string) (uint32, error) {
	ops, ok := session.(provider.DeviceMailboxOps)
	if !ok {
		return 0, provider.NewError(provider.TagUnsupported, provider.RetryNever, 0, nil)
	}
	return ops.MailboxUIDValidity(ctx, mailboxPath)
}

// discover lists the account's folders and caches them (the cached list may predate a folder).
func (e *Engine) discover(ctx context.Context, session provider.ProviderSession, accountID string) (mailboxList, error) {
	catalog, err := session.DiscoverMailboxes(ctx)
	if err != nil {
		return nil, err
	}
	rows := mailboxRows(accountID, catalog)
	if changed, err := e.cfg.Store.CacheMailboxes(ctx, rows); err != nil {
		return nil, err
	} else if changed && e.cfg.Events.MailboxChanged != nil {
		e.cfg.Events.MailboxChanged(accountID, "", 0)
	}
	return e.cachedList(ctx, accountID)
}

func (e *Engine) cachedList(ctx context.Context, accountID string) (mailboxList, error) {
	rows, err := e.cfg.Store.CachedMailboxes(ctx, accountID)
	return mailboxList(rows), err
}

// resolveArchive is ArchiveMailbox.resolve: the cached list, else the server's, else (not on Gmail) CREATE
// "Archive" once and list again; no Archive refuses before any UID command.
func (e *Engine) resolveArchive(ctx context.Context, session provider.ProviderSession, accountID, requested string, cached mailboxList) (string, error) {
	if destination := archiveDestination(requested, cached); destination != "" {
		return destination, nil
	}
	listed, err := e.discover(ctx, session, accountID)
	if err != nil {
		return "", err
	}
	if destination := archiveDestination(requested, listed); destination != "" {
		return destination, nil
	}
	if isGmailList(listed) || isGmailList(cached) || session.Capabilities().Provider == provider.ProviderGmail {
		return "", refused(noArchiveMessage)
	}
	if creator, ok := session.(provider.MailboxCreator); ok {
		_, _ = creator.CreateMailbox(ctx, []string{archiveDefaultName})
	}
	relisted, err := e.discover(ctx, session, accountID)
	if err != nil {
		return "", err
	}
	if destination := archiveDestination(requested, relisted); destination != "" {
		return destination, nil
	}
	return "", refused(noArchiveMessage)
}

// withSession runs fn on a provider session signed in with the account's IMAP credential (one token refresh on a
// refused login, as sync).
func (e *Engine) withSession(ctx context.Context, accountID string, fn func(provider.ProviderSession) error) error {
	account, ok := e.cfg.Accounts.Account(accountID)
	if !ok {
		return refused(credentialsUnavailableText)
	}
	// The account's parked session, when a recent action left one (session_reuse.go, DS-P1).
	if session := e.takeParked(accountID); session != nil {
		err := fn(session)
		if reusable(err) {
			e.park(accountID, session)
		} else {
			_ = session.Close()
		}
		return err
	}
	var inner error
	err := e.cfg.Accounts.WithIMAPCredential(ctx, accountID, func(secret string, xoauth2 bool) *failure.ProviderFailure {
		session, err := e.cfg.OpenSession(ctx, account, secret, xoauth2)
		if err != nil {
			inner = err
			return failureOf(err)
		}
		inner = fn(session)
		if reusable(inner) {
			e.park(accountID, session)
		} else {
			_ = session.Close()
		}
		return failureOf(authOnly(inner))
	})
	if inner != nil {
		return inner
	}
	return err
}

// authOnly keeps a refused login (retried once with a fresh token) and hides every other error from the
// credential retry.
func authOnly(err error) error {
	var providerErr *provider.ProviderError
	if errors.As(err, &providerErr) && providerErr.Tag == provider.TagAuthentication {
		return err
	}
	return nil
}

func mailboxRef(accountID, path string, validity uint32) provider.MailboxRef {
	return provider.MailboxRef{Logical: logicalMailbox(accountID), Provider: mail.ProviderMailbox{ID: path, Epoch: 1}, ExpectedUIDValidity: validity}
}

func rawIDs(uids []int64) []string {
	out := make([]string, 0, len(uids))
	for _, uid := range uids {
		if len(out) == provider.MaxDuplicateCopies {
			break
		}
		out = append(out, strconv.FormatInt(uid, 10))
	}
	return out
}

// storeFirstError is a store-first change's typed answer: the copy gone (no such UID), its folder's UIDVALIDITY
// changed (the fence), or nil for anything else (mapRefusalOutcome then maps it).
func storeFirstError(outcome provider.OperationOutcome, err error) error {
	var providerErr *provider.ProviderError
	if errors.As(err, &providerErr) {
		switch providerErr.Tag {
		case provider.TagNotFound:
			return ErrMessageGone
		case provider.TagConflict:
			return sqlite.ErrMembershipChanged
		}
		return nil
	}
	if err == nil && outcome.State == provider.OutcomeConflicted {
		return sqlite.ErrMembershipChanged
	}
	return nil
}

// LocateRequest names the message a verification read looks for, and where.
type LocateRequest struct {
	AccountID string
	MessageID string
	Action    Action
	// Destination is a move's folder or an archive's requested one ("": the account's Archive, or Trash for a
	// delete); Source is the folder the change took the copy out of.
	Destination string
	Source      string
}

// Where LocateMessage found the message.
const (
	LocatedDestination = "destination"
	LocatedSource      = "source"
	LocatedNone        = "none"
)

// LocateMessage is the router's verification read (client-runtime design §2.3): by the message's Message-ID, its copy
// in the change's source folder (with that copy's current UIDVALIDITY and UID), else in its destination, else none.
// A message without a Message-ID can't be found: it answers source at its old copy, so the change is sent again
// (a move by UID of a copy that already left is a no-op).
func (e *Engine) LocateMessage(ctx context.Context, request LocateRequest) (where string, key *[2]int64, err error) {
	run, done, err := e.beginCommit(ctx)
	if err != nil {
		return "", nil, err
	}
	defer done()
	rfc, err := e.cfg.Store.MessageRFCMessageID(run, request.MessageID)
	if err != nil {
		return "", nil, err
	}
	if rfc == "" {
		return LocatedSource, nil, nil
	}
	cached, err := e.cachedList(run, request.AccountID)
	if err != nil {
		return "", nil, err
	}
	destination := request.Destination
	switch {
	case request.Action == ActionDelete:
		destination = trashPath(cached)
	case request.Action == ActionArchive:
		destination = archiveDestination(request.Destination, cached)
	}
	err = e.withSession(run, request.AccountID, func(session provider.ProviderSession) error {
		finder, ok := session.(provider.MessageFinder)
		if !ok {
			return provider.NewError(provider.TagUnsupported, provider.RetryNever, 0, nil)
		}
		// The source decides. A change that moves the message out of its source did not take effect while a copy
		// is still there, whatever the destination holds: Gmail's All Mail has every Inbox message, a label the
		// message already carries has it too, and so does any folder with an earlier copy. Asking the destination
		// first answered "applied" for those, and the settled change then held the Inbox copy out for good (DS-1).
		// A folder the server no longer has holds no copy: that is an answer, not a failed read (DS-2).
		validity, uids, err := finder.FindMessage(run, request.Source, rfc)
		if err != nil && !isMailboxMissing(err) {
			return err
		}
		if len(uids) == 0 {
			where = LocatedNone
			if destination != "" && !strings.EqualFold(destination, request.Source) {
				_, moved, err := finder.FindMessage(run, destination, rfc)
				if err != nil && !isMailboxMissing(err) {
					return err
				}
				if len(moved) > 0 {
					where = LocatedDestination
				}
			}
			return nil
		}
		uid, err := strconv.ParseInt(uids[0], 10, 64)
		if err != nil {
			return provider.NewError(provider.TagProtocol, provider.RetryNever, 0, err)
		}
		where, key = LocatedSource, &[2]int64{int64(validity), uid}
		return nil
	})
	return where, key, err
}

func mapRefusalOutcome(outcome provider.OperationOutcome, err error, verb string) error {
	if err != nil {
		return mapRefusal(err, verb)
	}
	switch outcome.State {
	case provider.OutcomeApplied:
		return nil
	case provider.OutcomeConflicted:
		return refused(mailboxStateChangedMessage)
	default:
		return refused("The mail server refused to " + verb + " this message.")
	}
}

// mapRefusal is MailActionServerRefusal.mapping plus the UIDVALIDITY fence.
func mapRefusal(err error, verb string) error {
	var providerErr *provider.ProviderError
	if errors.As(err, &providerErr) {
		switch providerErr.Tag {
		case provider.TagConflict:
			return refused(mailboxStateChangedMessage)
		case provider.TagPermission, provider.TagNotFound, provider.TagUnsupported:
			return refused("The mail server refused to " + verb + " this message.")
		}
	}
	return err
}

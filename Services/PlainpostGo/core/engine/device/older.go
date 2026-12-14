package device

import (
	"context"
	"errors"

	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	coreidentity "github.com/allhappy-labs/plainpost/services/core/mail/identity"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/failure"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Older mail (scroll past the window, docs/plans/2026-12-02-scroll-past-window-design.md, decision 3). A device keeps
// each mailbox's newest messages; the rest wait below the mailbox's floor (the cursor's, a UID). When a list reaches
// the end of a windowed mailbox's rows, PageOlder reads one page below the floor (provider.SyncOlder: the page size's
// highest UIDs there, newest first), commits it as synced mail and lowers the floor below it. The floor keeps its
// meaning: the device holds the mailbox whole above it, so a later pass reads any message it lacks there, removes
// what the server expunged there, and its first-sync window (the recent limit) plays no part again. A floor that
// reaches 0 completes the mailbox's history. Paged mail raises no alert, runs no rule (it is old mail the user went
// to, not new mail) and so never gets the labels Auto Done acts on.
//
// A view (Starred, Muted, a list's Unread only; the design's "Device views page too") pages a windowed mailbox with
// PageOlderView: the view's search below the view's own floor (the lower of the mailbox's floor and where the view's
// last page stopped). It commits like an older page but keeps the mailbox's cursor and floor (the folder isn't whole
// below them) and records the view's new floor instead (0: the view is whole in that mailbox).

// ErrOlderMailboxReset: the mailbox's UIDVALIDITY changed on the server since its last pass; the next pass syncs it
// again from its newest messages, and paging resumes after it.
var ErrOlderMailboxReset = errors.New("device sync: the mailbox changed on the server; it syncs again first")

// OlderPageResult is what one PageOlder step did.
type OlderPageResult struct {
	// Loaded is how many messages the page brought that the device held nowhere.
	Loaded int
	// Exhausted: the mailbox has nothing older on the server (now, or the folder wasn't windowed to begin with).
	Exhausted bool
}

// PageOlder reads one page of accountID's mailbox path below its floor and commits it, in the account's lane at the
// user's priority (a background pass yields to it at its next page). A mailbox the device holds whole, or doesn't keep
// a window of, reads nothing and is Exhausted. A failure is recorded on the folder (its lists answer failed until a
// later step reads a page) and returned.
func (e *Engine) PageOlder(ctx context.Context, accountID, path string) (OlderPageResult, error) {
	run, done, err := e.begin(ctx)
	if err != nil {
		return OlderPageResult{}, err
	}
	defer done()
	result, err := e.pageOlder(run, accountID, path)
	if errors.Is(err, sqlite.ErrSourceChanged) {
		return OlderPageResult{Exhausted: true}, nil // the account left Direct sync: its Node pages it now
	}
	if err != nil && run.Err() == nil {
		folder := sqlite.AccountFolder{AccountID: accountID, Path: path}
		if recordErr := e.cfg.Store.RecordOlderMailFailure(context.WithoutCancel(run), folder, unixSeconds(e.cfg.Now())); recordErr != nil {
			return result, recordErr
		}
	}
	return result, err
}

func (e *Engine) pageOlder(ctx context.Context, accountID, path string) (OlderPageResult, error) {
	account, ok := e.cfg.Accounts.Account(accountID)
	if !ok {
		return OlderPageResult{}, accounts.ErrUnknownAccount
	}
	release, err := e.accountLane(accountID).acquire(ctx, priorityUser)
	if err != nil {
		return OlderPageResult{}, err
	}
	defer release()
	// Read under the lane: no pass moves the cursor meanwhile.
	folder, err := e.cfg.Store.DirectOlderMailFolder(ctx, accountID, path)
	if err != nil {
		return OlderPageResult{}, err
	}
	if folder == nil {
		return OlderPageResult{Exhausted: true}, nil
	}
	var result OlderPageResult
	var stepErr error
	err = e.cfg.Accounts.WithIMAPCredential(ctx, accountID, func(secret string, xoauth2 bool) *failure.ProviderFailure {
		session, err := e.cfg.OpenSession(ctx, account, secret, xoauth2)
		if err != nil {
			stepErr = err
			return failureOf(err)
		}
		defer session.Close()
		result, stepErr = e.readOlderPage(ctx, session, account, *folder, olderView{})
		return failureOf(stepErr)
	})
	if stepErr == nil {
		stepErr = err
	}
	return result, stepErr
}

// PageOlderView reads one page of view (sqlite.AccountFolder.View) in accountID's mailbox path below the view's floor
// with search, and commits it, as PageOlder does; the mailbox's cursor and floor stay, the view's floor moves. A
// mailbox the device holds whole or doesn't keep a window of, or a view already whole there, reads nothing and is
// Exhausted. A failure is recorded on the view.
func (e *Engine) PageOlderView(ctx context.Context, accountID, path, view string, search provider.OlderSearch) (OlderPageResult, error) {
	run, done, err := e.begin(ctx)
	if err != nil {
		return OlderPageResult{}, err
	}
	defer done()
	result, err := e.pageOlderView(run, accountID, path, view, search)
	if errors.Is(err, sqlite.ErrSourceChanged) {
		return OlderPageResult{Exhausted: true}, nil // the account left Direct sync: its Node pages it now
	}
	if err != nil && run.Err() == nil {
		failed := sqlite.AccountFolder{AccountID: accountID, Path: path, View: view}
		if recordErr := e.cfg.Store.RecordOlderMailFailure(context.WithoutCancel(run), failed, unixSeconds(e.cfg.Now())); recordErr != nil {
			return result, recordErr
		}
	}
	return result, err
}

func (e *Engine) pageOlderView(ctx context.Context, accountID, path, view string, search provider.OlderSearch) (OlderPageResult, error) {
	account, ok := e.cfg.Accounts.Account(accountID)
	if !ok {
		return OlderPageResult{}, accounts.ErrUnknownAccount
	}
	release, err := e.accountLane(accountID).acquire(ctx, priorityUser)
	if err != nil {
		return OlderPageResult{}, err
	}
	defer release()
	state, err := e.cfg.Store.DirectOlderMailView(ctx, accountID, path, view)
	if err != nil {
		return OlderPageResult{}, err
	}
	if state == nil {
		return OlderPageResult{Exhausted: true}, nil
	}
	var result OlderPageResult
	var stepErr error
	err = e.cfg.Accounts.WithIMAPCredential(ctx, accountID, func(secret string, xoauth2 bool) *failure.ProviderFailure {
		session, err := e.cfg.OpenSession(ctx, account, secret, xoauth2)
		if err != nil {
			stepErr = err
			return failureOf(err)
		}
		defer session.Close()
		result, stepErr = e.readOlderPage(ctx, session, account, state.DirectOlderFolder, olderView{name: view, floor: state.Floor, search: &search})
		return failureOf(stepErr)
	})
	if stepErr == nil {
		stepErr = err
	}
	return result, stepErr
}

// olderView is the view an older page reads (zero: the mailbox's own page): its name, the floor it reads below and its
// search.
type olderView struct {
	name   string
	floor  uint32
	search *provider.OlderSearch
}

// readOlderPage is PageOlder's (or, with view, PageOlderView's) page on an open session.
func (e *Engine) readOlderPage(ctx context.Context, session provider.ProviderSession, account accounts.Account, folder sqlite.DirectOlderFolder,
	view olderView) (OlderPageResult, error) {
	cursor := folder.Cursor
	floor := cursor.Floor
	if view.name != "" {
		floor = view.floor
	}
	ref := provider.MailboxRef{Logical: logicalMailbox(account.ID), Provider: mail.ProviderMailbox{ID: folder.Path, Epoch: 1}}
	request := provider.SyncRequest{Mailbox: ref, Mode: provider.SyncOlder, Cursor: provider.ProviderCursor(cursor.Cursor),
		Floor: floor, PageSize: e.cfg.PageSize, OlderSearch: view.search, Membership: func(ctx context.Context) ([]string, error) {
			return e.cfg.Store.MembershipUIDs(ctx, account.ID, folder.Path, cursor.UIDValidity)
		}}
	var page provider.SyncPage
	err := e.guard("device sync: older page", func() (err error) {
		page, err = session.Synchronize(ctx, request)
		return err
	})
	if err != nil {
		return OlderPageResult{}, err
	}
	if page.EpochReset || page.ObservedUIDValidity != cursor.UIDValidity {
		return OlderPageResult{}, ErrOlderMailboxReset
	}
	cached, err := e.cfg.Store.CachedMailboxes(ctx, account.ID)
	if err != nil {
		return OlderPageResult{}, err
	}
	listed := make([]string, 0, len(cached))
	for _, mailbox := range cached {
		listed = append(listed, mailbox.Path)
	}
	commit, calendarMessages, err := e.pageCommit(ctx, session, account, folder.Path, coreidentity.MailboxComponent(folder.Path, listed), page)
	if err != nil {
		return OlderPageResult{}, err
	}
	commit.Cursor = store.MailboxSyncCursor{UIDValidity: cursor.UIDValidity, Cursor: cursor.Cursor, Floor: page.Floor,
		HistoryComplete: page.Floor == 0}
	commit.Older = &store.OlderPage{WindowFloor: cursor.Floor}
	if view.name != "" {
		// The mailbox isn't whole below its floor: its cursor stays, and the view's floor moves.
		commit.Cursor = cursor
		commit.Older.View, commit.Older.ViewFloor = view.name, page.Floor
	}
	commit.Notification = store.NotifyNever
	commit.AlertWindow = e.cfg.AlertWindow.Seconds()
	commit.Now = unixSeconds(e.cfg.Now())
	result, err := e.cfg.Store.CommitSyncPage(ctx, commit, nil)
	if err != nil {
		return OlderPageResult{}, err
	}
	e.messagesErased(ctx, account.ID, result.SoftDeleted)
	if e.cfg.CalendarParts != nil && len(calendarMessages) > 0 {
		e.cfg.CalendarParts(ctx, account.ID, calendarMessages)
	}
	if result.LastSeq > 0 && e.cfg.Events.MailboxChanged != nil {
		e.cfg.Events.MailboxChanged(account.ID, folder.Path, result.LastSeq)
	}
	return OlderPageResult{Loaded: len(result.InsertedMessages), Exhausted: page.Floor == 0}, nil
}

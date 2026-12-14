package mirror

import (
	"context"
	"math"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire/mailmode"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Paging older mail (scroll past the window, docs/plans/2026-12-02-scroll-past-window-design.md, phase 2). A windowed
// account's snapshot stops at the device's window; the mirror records where (the window's floor, in the account's
// paging record, sqlite.NodeMirrorPaging), so a list reaching the end of the device's rows can load a folder's older
// mail from the Node a page at a time (POST /v1/mail/mailbox-page, below the folder's edge or after its cursor).
// PageOlder is that step. It commits a page as search hits are committed (never notifying, marked listed so a pending
// sweep keeps them), outside the window: the window's own bookkeeping counts only mail at or above its floor
// (NodeMirrorListedCount, NodeMirrorWindow), so paged mail neither fills the window nor lowers its floor. A message the
// device already holds only moves the edge.

// PageOlderResult is what one PageOlder step did.
type PageOlderResult struct {
	// Loaded is how many messages the page brought that the device didn't hold.
	Loaded int
	// Exhausted: the Node has nothing older in the folder; the folder is whole now.
	Exhausted bool
	// Unsupported: the Node doesn't page mailboxes (no mail_mailbox_pages.v1); nothing was read.
	Unsupported bool
	// Closed: nothing to page (the account isn't a windowed account of this Node with older mail, or the folder is
	// whole already); nothing was read.
	Closed bool
}

// PageOlder reads one page of accountID's folder path below its edge, in the pass lane, and commits it. A Node failure
// is recorded on the folder (its lists answer failed until a later step reads a page) and returned.
func (m *Mirror) PageOlder(ctx context.Context, accountID, path string) (PageOlderResult, error) {
	return m.recordingOlderFailure(ctx, sqlite.AccountFolder{AccountID: accountID, Path: path}, func() (PageOlderResult, error) {
		return m.pageOlder(ctx, accountID, path)
	})
}

// recordingOlderFailure runs step in the pass lane and records a Node failure on folder (a view's on the view).
func (m *Mirror) recordingOlderFailure(ctx context.Context, folder sqlite.AccountFolder, step func() (PageOlderResult, error)) (PageOlderResult, error) {
	m.lock()
	defer m.mu.Unlock()
	result, err := step()
	if err != nil && ctx.Err() == nil {
		if _, isRefusal := sqlite.AsRefusal(err); !isRefusal {
			if recordErr := m.store.RecordOlderMailFailure(context.WithoutCancel(ctx), folder, seconds(m.clock.Now())); recordErr != nil {
				return result, recordErr
			}
		}
	}
	return result, err
}

// olderScope is accountID's mirror scope and paging record when it is a windowed account of this Node with older mail
// (NodeMirrorPagingWindow); nil otherwise.
func (m *Mirror) olderScope(ctx context.Context, accountID string) (*sqlite.NodeMirrorScope, *sqlite.NodeMirrorPaging, error) {
	if err := m.store.RequireNodeMirrorSchema(ctx); err != nil {
		return nil, nil, err
	}
	accounts, err := m.nodeAccounts(ctx)
	if err != nil {
		return nil, nil, err
	}
	var scope *sqlite.NodeMirrorScope
	for _, candidate := range accounts {
		if candidate.AccountID == accountID {
			value := candidate
			scope = &value
		}
	}
	if scope == nil {
		return nil, nil, nil
	}
	paging, _, err := m.store.NodeMirrorPagingWindow(ctx, accountID)
	if err != nil || paging == nil {
		return nil, nil, err
	}
	return scope, paging, nil
}

func (m *Mirror) pageOlder(ctx context.Context, accountID, path string) (PageOlderResult, error) {
	scope, paging, err := m.olderScope(ctx, accountID)
	if err != nil {
		return PageOlderResult{}, err
	}
	if paging == nil {
		return PageOlderResult{Closed: true}, nil
	}
	edge, folder, open := paging.Edge(path)
	if !open {
		return PageOlderResult{Closed: true, Exhausted: folder.Exhausted}, nil
	}
	supported, err := m.client.pagesMailboxes(ctx)
	if err != nil {
		return PageOlderResult{}, err
	}
	if !supported {
		return PageOlderResult{Unsupported: true}, nil
	}
	logical, err := mailmode.DecodeLogicalMailboxIDV1(scope.LogicalMailboxID)
	if err != nil {
		return PageOlderResult{}, err
	}
	// The Node names the folder as the provider spells it: an Inbox the lists call INBOX may be the provider's Inbox.
	provider, err := m.store.NodeMirrorProviderPath(ctx, accountID, path)
	if err != nil {
		return PageOlderResult{}, err
	}
	request := mailmode.MailboxPageRequest{Limit: uint16(m.pageSize), LogicalMailboxID: logical, MailboxPath: provider}
	if folder.Cursor != "" {
		request.After = folder.Cursor
	} else {
		request.Before = &mailmode.MailboxPageBoundary{ReceivedAt: edge.ReceivedAt, MessageID: edge.MessageID}
	}
	page, err := m.client.MailboxPage(ctx, request)
	if IsProblem(err, ProblemStaleCursor) && request.After != "" {
		// The folder's epoch moved on the Node (a UIDVALIDITY change, a restore): read below the edge again; what
		// the device holds of it is only marked listed.
		request.After = ""
		request.Before = &mailmode.MailboxPageBoundary{ReceivedAt: edge.ReceivedAt, MessageID: edge.MessageID}
		page, err = m.client.MailboxPage(ctx, request)
	}
	if err != nil {
		return PageOlderResult{}, err
	}
	loaded, err := m.commitOlderPage(ctx, *scope, page)
	if err != nil {
		return PageOlderResult{}, err
	}
	result := PageOlderResult{Loaded: loaded, Exhausted: page.NextCursor == ""}
	next := folder
	next.FailedAt = nil
	next.Cursor = page.NextCursor
	next.Exhausted = result.Exhausted
	if count := len(page.Messages); count > 0 {
		last := page.Messages[count-1]
		next.Horizon = &sqlite.NodeMirrorEdge{ReceivedAt: last.ReceivedAt, MessageID: last.ID}
	} else if next.Horizon == nil {
		next.Horizon = &edge
	}
	err = m.store.UpdateNodeMirrorPaging(ctx, accountID, func(current *sqlite.NodeMirrorPaging, _ sqlite.NodeMirrorAccountBootstrap) *sqlite.NodeMirrorPaging {
		if current == nil {
			return nil // re-seeded meanwhile: the new generation starts at its own floor
		}
		if current.Folders == nil {
			current.Folders = map[string]sqlite.NodeMirrorFolderPaging{}
		}
		current.Folders[sqlite.NodeMirrorFolderKey(path)] = next
		return current
	})
	return result, err
}

// commitOlderPage commits an older page of scope's account as search hits are committed and answers how many of its
// messages the device didn't hold: never notifying (old mail the user scrolled to, not an arrival), each marked listed
// (a pending sweep keeps it), a message already linked only listed. The page's unread mail was in the Node's counts
// already: the stored counts' baselines take it in the page's own transaction, so the folders' counts don't move (the
// scroll-past-window design, decision 5) and a pass refreshing the counts meanwhile sees the page wholly before or
// after it.
func (m *Mirror) commitOlderPage(ctx context.Context, scope sqlite.NodeMirrorScope, page mailmode.SnapshotPage) (int, error) {
	var fresh []mailmode.Message
	listed := make([]string, 0, len(page.Messages))
	for _, message := range page.Messages {
		listed = append(listed, message.ID)
		linked, err := m.store.NodeMirrorLinkedMessage(ctx, scope.AccountID, message.ID)
		if err != nil {
			return 0, err
		}
		if linked == "" {
			fresh = append(fresh, message)
		}
	}
	var t tally
	ineligible := func(mailmode.Message) sqlite.IncomingNotificationDisposition {
		return sqlite.IncomingNotificationDisposition{Kind: "ineligible"}
	}
	options := sqlite.MirrorPageOptions{RebaseUnreadCountsOf: scope.AccountID}
	if err := m.commitPageWith(ctx, options, scope, &t, listed, nil, commitGroup{messages: fresh, notification: ineligible}); err != nil {
		return 0, err
	}
	return t.committed, nil
}

// PageOlderView reads one page of view's older mail (a view of view.AccountID's mail, sqlite.AccountFolder.View) below
// its edge with filter (POST /v1/mail/view-page; an unseen view's mailbox path is filled in as the Node names the
// folder), in the pass lane, and commits it as PageOlder does. The view's horizon and cursor move; its folders' don't.
// A Node failure is recorded on the view and returned.
func (m *Mirror) PageOlderView(ctx context.Context, view sqlite.AccountFolder, filter mailmode.ViewFilter) (PageOlderResult, error) {
	return m.recordingOlderFailure(ctx, view, func() (PageOlderResult, error) {
		return m.pageOlderView(ctx, view, filter)
	})
}

func (m *Mirror) pageOlderView(ctx context.Context, view sqlite.AccountFolder, filter mailmode.ViewFilter) (PageOlderResult, error) {
	scope, paging, err := m.olderScope(ctx, view.AccountID)
	if err != nil {
		return PageOlderResult{}, err
	}
	if paging == nil {
		return PageOlderResult{Closed: true}, nil
	}
	edge, state, open := paging.ViewEdge(view)
	if !open {
		return PageOlderResult{Closed: true, Exhausted: state.Exhausted}, nil
	}
	for _, supported := range []func(context.Context) (bool, error){m.client.pagesMailboxes, m.client.pagesViews} {
		ok, err := supported(ctx)
		if err != nil {
			return PageOlderResult{}, err
		}
		if !ok {
			return PageOlderResult{Unsupported: true}, nil
		}
	}
	logical, err := mailmode.DecodeLogicalMailboxIDV1(scope.LogicalMailboxID)
	if err != nil {
		return PageOlderResult{}, err
	}
	if filter.Kind == mailmode.ViewFilterUnseen {
		if filter.MailboxPath, err = m.store.NodeMirrorProviderPath(ctx, view.AccountID, view.Path); err != nil {
			return PageOlderResult{}, err
		}
	}
	request := mailmode.ViewPageRequest{Filter: filter, Limit: uint16(m.pageSize), LogicalMailboxID: logical}
	before := &mailmode.MailboxPageBoundary{ReceivedAt: edge.ReceivedAt, MessageID: edge.MessageID}
	if state.Cursor != "" {
		request.After = state.Cursor
	} else {
		request.Before = before
	}
	page, err := m.client.ViewPage(ctx, request)
	if IsProblem(err, ProblemStaleCursor) && request.After != "" {
		// The account's scope moved on the Node (a mailbox added, removed or reset): read below the edge again.
		request.After, request.Before = "", before
		page, err = m.client.ViewPage(ctx, request)
	}
	if err != nil {
		return PageOlderResult{}, err
	}
	loaded, err := m.commitOlderPage(ctx, *scope, page)
	if err != nil {
		return PageOlderResult{}, err
	}
	result := PageOlderResult{Loaded: loaded, Exhausted: page.NextCursor == ""}
	next := sqlite.NodeMirrorFolderPaging{Horizon: state.Horizon, Cursor: page.NextCursor, Exhausted: result.Exhausted}
	if count := len(page.Messages); count > 0 {
		last := page.Messages[count-1]
		next.Horizon = &sqlite.NodeMirrorEdge{ReceivedAt: last.ReceivedAt, MessageID: last.ID}
	} else if next.Horizon == nil {
		next.Horizon = &edge
	}
	err = m.store.UpdateNodeMirrorPaging(ctx, view.AccountID, func(current *sqlite.NodeMirrorPaging, _ sqlite.NodeMirrorAccountBootstrap) *sqlite.NodeMirrorPaging {
		if current == nil {
			return nil // re-seeded meanwhile: the new generation starts at its own floor
		}
		if current.Views == nil {
			current.Views = map[string]sqlite.NodeMirrorFolderPaging{}
		}
		current.Views[sqlite.NodeMirrorViewKey(view)] = next
		return current
	})
	return result, err
}

// WindowFloorSentSlack is how long before its arrival a window message may have been sent and still set the window's
// floor send date: a slow delivery or a sender's clock can put a Date days before the arrival; one further back (a
// Date of 1970, a broken clock) says nothing about where the window ends, and would let every paged message into the
// window's bookkeeping and the AI classification.
const WindowFloorSentSlack = 30 * 24 * time.Hour

// extendWindowFloor records that window, messages of a windowed snapshot or backfill page in the snapshot's order,
// are part of accountID's window: the floor moves to the last of them, and the floor's send date to the oldest of
// theirs sent at most WindowFloorSentSlack before it arrived. A page that took none of its messages into the window
// changes nothing.
func (m *Mirror) extendWindowFloor(ctx context.Context, accountID string, window []mailmode.Message) error {
	if !m.windowed || len(window) == 0 {
		return nil
	}
	last := window[len(window)-1]
	oldest := math.Inf(1)
	for _, message := range window {
		at, ok := sentOrArrived(message) // as the store dates it (mapContent)
		if !ok {
			continue
		}
		if arrived, err := time.Parse(time.RFC3339, message.ReceivedAt); err == nil && at.Before(arrived.Add(-WindowFloorSentSlack)) {
			continue // a Date far before the arrival: not the window's
		}
		oldest = min(oldest, seconds(at))
	}
	return m.store.UpdateNodeMirrorPaging(ctx, accountID, func(current *sqlite.NodeMirrorPaging, _ sqlite.NodeMirrorAccountBootstrap) *sqlite.NodeMirrorPaging {
		if current == nil {
			current = &sqlite.NodeMirrorPaging{}
		}
		current.Floor = &sqlite.NodeMirrorEdge{ReceivedAt: last.ReceivedAt, MessageID: last.ID}
		if !math.IsInf(oldest, 1) && (current.FloorSentAt == nil || oldest < *current.FloorSentAt) {
			current.FloorSentAt = &oldest
		}
		return current
	})
}

// dropPaging forgets accountID's paging record: a snapshot starting again from the newest message records its window
// afresh.
func (m *Mirror) dropPaging(ctx context.Context, accountID string) error {
	if !m.windowed {
		return nil
	}
	return m.store.UpdateNodeMirrorPaging(ctx, accountID, func(*sqlite.NodeMirrorPaging, sqlite.NodeMirrorAccountBootstrap) *sqlite.NodeMirrorPaging {
		return nil
	})
}

// estimateWindowFloor gives a finished windowed bootstrap an earlier build took (no floor recorded) a floor: the send
// date of its window's oldest message by send date (the window's size-th newest link), a day later (HeldMailDateSlack),
// as the edge's received time. Paging may then start a little above the true floor (what it meets there is held and
// only moves the edge), never below it, unless a window message was sent more than a day before it arrived. A window
// that isn't full, a whole account or one with a floor is left alone.
func (m *Mirror) estimateWindowFloor(ctx context.Context, row sqlite.NodeMirrorAccountBootstrap) error {
	limit, ok := m.window(row.AccountID)
	if !m.windowed || !ok || !row.Complete {
		return nil
	}
	paging, err := m.store.NodeMirrorPaging(ctx, row.AccountID)
	if err != nil || paging != nil && paging.Floor != nil {
		return err
	}
	position, err := m.backfillPosition(ctx, row)
	if err != nil || position != nil && position.Exhausted {
		return err
	}
	sent, err := m.store.NodeMirrorNewestSentAt(ctx, row.AccountID, limit)
	if err != nil || sent == nil {
		return err
	}
	// A position, not a message: "~" sorts after the Node's message IDs, so the page starts at the second before it.
	edge := sqlite.NodeMirrorEdge{ReceivedAt: time.Unix(int64(*sent), 0).Add(HeldMailDateSlack).UTC().Format(time.RFC3339), MessageID: "~"}
	return m.store.UpdateNodeMirrorPaging(ctx, row.AccountID, func(current *sqlite.NodeMirrorPaging, _ sqlite.NodeMirrorAccountBootstrap) *sqlite.NodeMirrorPaging {
		if current == nil {
			current = &sqlite.NodeMirrorPaging{}
		}
		if current.Floor == nil {
			current.Floor, current.FloorSentAt = &edge, sent
		}
		return current
	})
}

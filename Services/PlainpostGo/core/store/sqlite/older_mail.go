package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire/mailmode"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// Older mail (scroll past the window, docs/plans/2026-12-02-scroll-past-window-design.md, phase 2). A device that
// keeps only a window of an account's mail holds each folder whole down to an edge; below it the folder's older mail
// is still on the server. A folder-backed list (decision 7: the Inbox, All Inboxes, split tabs, an account's folders,
// Sent, Done) leaves out its rows older than the highest edge among its account-folders, so a row never appears above
// where the user already scrolled (decision 8), and answers whether more can be loaded (core-api-v1
// MailboxRows.older). LoadOlderMail moves an edge down a page at a time.
//
// The edges are mode-neutral: each source of windowed mail answers its accounts' edges (olderMailSources). A Sync
// Node account's come from the Node mirror's paging record (node_mirror_paging.go), a Direct account's from its
// mailboxes' sync cursors (direct_older_mail.go, decision 3); the lists and the call don't tell them apart.
//
// Device views page too (the design's addendum): Starred, Muted and a list's Unread only wait at edges of their own,
// views of an account's mail (AccountFolder.View) that the account's server pages: a Sync Node's view pages
// (mail_view_pages.v1), a Direct mailbox's UID SEARCH. To the cut, older, BlockingEdge, the flights and the failure
// backoff a view is one more account-folder.

// AccountFolder names one account's folder by its mailbox path, or a view of the account's mail (View).
type AccountFolder struct {
	AccountID string
	Path      string
	// View is "" for the folder itself, else the view a list shows: ViewFlagged (the account's starred mail, Path ""),
	// ViewUnseen (Path's unread mail) or a muted view (MutedView: the mail of the account's muted threads, Path ""). A
	// Direct account view's edges name each windowed mailbox it pages in Path.
	View string
}

// The views of an account's mail that page (AccountFolder.View).
const (
	ViewFlagged     = "flagged"
	ViewUnseen      = "unseen"
	mutedViewPrefix = "muted:"
)

// MutedView is the view of the muted threads roots name (each as mailmode.ViewFilterRoots writes them): "muted:" and
// the first 8 bytes of the SHA-256 of the roots joined by newlines, in hex. Muting another thread names another view,
// whose paging starts again at the window.
func MutedView(roots []string) string {
	sum := sha256.Sum256([]byte(strings.Join(roots, "\n")))
	return mutedViewPrefix + hex.EncodeToString(sum[:8])
}

// IsMutedView reports whether view is a muted view (MutedView).
func IsMutedView(view string) bool { return strings.HasPrefix(view, mutedViewPrefix) }

// MutedViewRoots are accountID's muted threads' roots in a Muted list's query as a thread filter names them
// (mailmode.ViewFilterRoots): its AccountRoots entries for the account when q.Accounts covers it, else, without
// AccountRoots, its Roots for any account the list covers. Empty when the account has none.
func MutedViewRoots(q store.MailboxQuery, accountID string) []string {
	if !q.Accounts.Covers(accountID) {
		return nil
	}
	if q.AccountRoots == nil {
		return mailmode.ViewFilterRoots(q.Roots)
	}
	var roots []string
	for _, entry := range q.AccountRoots {
		if entry.AccountID == accountID {
			roots = append(roots, entry.Roots...)
		}
	}
	return mailmode.ViewFilterRoots(roots)
}

// OlderMailEdge is one account-folder with older mail still to load: the device holds the folder whole down to Cut
// (seconds since 1970, compared with a row's date: a row sent before it waits), and FailedAt is when the last attempt
// to load more failed (nil when the last one read a page, or none was made).
type OlderMailEdge struct {
	AccountFolder
	Cut      float64
	FailedAt *float64
}

// olderMailSource answers the edges of the folders whose accounts it serves; it leaves the others out.
type olderMailSource func(ctx context.Context, d *DB, folders []AccountFolder) ([]OlderMailEdge, error)

// olderMailSources are the sources of windowed mail: Sync Node accounts and Direct accounts.
var olderMailSources = []olderMailSource{nodeOlderMailEdges, directOlderMailEdges}

// OlderMailEdges are the edges of folders that have older mail to load, in folders' order (a Direct account view's
// edges, one per windowed mailbox, at the view's place); a folder the device holds whole has none.
func (d *DB) OlderMailEdges(ctx context.Context, folders []AccountFolder) ([]OlderMailEdge, error) {
	if len(folders) == 0 {
		return nil, nil
	}
	var edges []OlderMailEdge
	for _, source := range olderMailSources {
		found, err := source(ctx, d, folders)
		if err != nil {
			return nil, err
		}
		edges = append(edges, found...)
	}
	order := map[AccountFolder]int{}
	for i, folder := range folders {
		if _, ok := order[folder]; !ok {
			order[folder] = i
		}
	}
	place := func(edge OlderMailEdge) int {
		if index, ok := order[edge.AccountFolder]; ok {
			return index
		}
		return order[AccountFolder{AccountID: edge.AccountID, View: edge.View}]
	}
	slices.SortStableFunc(edges, func(a, b OlderMailEdge) int { return place(a) - place(b) })
	return edges, nil
}

// ListOlderMailEdges are the edges of q's list (ListFolders, OlderMailEdges), without a Starred list's Direct mailboxes
// it leaves out (ExcludedPaths: its Trash and Junk, whose starred mail it never shows).
func (d *DB) ListOlderMailEdges(ctx context.Context, q RowsQuery) ([]OlderMailEdge, error) {
	folders, err := d.ListFolders(ctx, q)
	if err != nil {
		return nil, err
	}
	edges, err := d.OlderMailEdges(ctx, folders)
	if err != nil || q.Split != nil || q.List.Kind != store.ListFlagged {
		return edges, err
	}
	return slices.DeleteFunc(edges, func(edge OlderMailEdge) bool {
		if edge.Path == "" {
			return false
		}
		for _, excluded := range q.List.ExcludedPaths {
			if excluded.AccountID == edge.AccountID && slices.ContainsFunc(excluded.Paths, func(path string) bool { return strings.EqualFold(path, edge.Path) }) {
				return true
			}
		}
		return false
	}), nil
}

// BlockingEdge is the edge a list waits on: the highest cut among edges (the first of equal ones); false without any.
func BlockingEdge(edges []OlderMailEdge) (OlderMailEdge, bool) {
	if len(edges) == 0 {
		return OlderMailEdge{}, false
	}
	best := edges[0]
	for _, edge := range edges[1:] {
		if edge.Cut > best.Cut {
			best = edge
		}
	}
	return best, true
}

// ListFolders are the account-folders a list reads (decision 7, and the addendum's views), nil for a list whose mail
// is whole on the device (labels: device-local; Contact: never pages). An Inbox split tab reads its accounts' Inbox;
// Done its accounts' archive folder; with UnreadOnly a folder-backed list reads each folder's unread view instead.
// Starred reads each account's flagged view, Muted each account's muted view (the accounts with roots, at most
// mailmode.MaxViewFilterRoots of them: one with more keeps its muted mail a device view). A list of every account names
// each account the store has a mail source for.
func (d *DB) ListFolders(ctx context.Context, q RowsQuery) ([]AccountFolder, error) {
	if q.Split != nil {
		accounts, err := d.filterAccounts(ctx, q.Split.Accounts)
		if err != nil {
			return nil, err
		}
		return unreadViews(foldersAt(accounts, "INBOX"), q.Split.UnreadOnly), nil
	}
	list := q.List
	var folders []AccountFolder
	switch list.Kind {
	case store.ListMailbox:
		accounts, err := d.filterAccounts(ctx, list.Accounts)
		if err != nil {
			return nil, err
		}
		folders = foldersAt(accounts, list.Path)
	case store.ListFolder:
		folders = []AccountFolder{{AccountID: list.AccountID, Path: list.Path}}
	case store.ListSent:
		for _, sent := range list.SentMailboxes {
			if list.Accounts.All || slices.Contains(list.Accounts.IDs, sent.AccountID) {
				folders = append(folders, AccountFolder{AccountID: sent.AccountID, Path: sent.Path})
			}
		}
	case store.ListDone:
		for _, done := range list.Done {
			folders = append(folders, AccountFolder{AccountID: done.AccountID, Path: done.Archive})
		}
	case store.ListFlagged:
		accounts, err := d.filterAccounts(ctx, list.Accounts)
		if err != nil {
			return nil, err
		}
		for _, account := range accounts {
			folders = append(folders, AccountFolder{AccountID: account, View: ViewFlagged})
		}
		return folders, nil
	case store.ListMuted:
		return d.mutedViews(ctx, list)
	default:
		return nil, nil
	}
	return unreadViews(folders, list.UnreadOnly), nil
}

// unreadViews are folders' unread views when unreadOnly, else folders.
func unreadViews(folders []AccountFolder, unreadOnly bool) []AccountFolder {
	if unreadOnly {
		for index := range folders {
			folders[index].View = ViewUnseen
		}
	}
	return folders
}

// mutedViews are a Muted list's account views: one per account with roots, sorted (ListFolders).
func (d *DB) mutedViews(ctx context.Context, list store.MailboxQuery) ([]AccountFolder, error) {
	var accounts []string
	if list.AccountRoots != nil {
		for _, entry := range list.AccountRoots {
			if entry.AccountID != "" && list.Accounts.Covers(entry.AccountID) {
				accounts = append(accounts, entry.AccountID)
			}
		}
		slices.Sort(accounts)
		accounts = slices.Compact(accounts)
	} else if len(list.Roots) > 0 {
		var err error
		if accounts, err = d.filterAccounts(ctx, list.Accounts); err != nil {
			return nil, err
		}
	}
	var folders []AccountFolder
	for _, account := range accounts {
		roots := MutedViewRoots(list, account)
		if len(roots) == 0 || len(roots) > mailmode.MaxViewFilterRoots {
			continue
		}
		folders = append(folders, AccountFolder{AccountID: account, View: MutedView(roots)})
	}
	return folders, nil
}

func foldersAt(accounts []string, path string) []AccountFolder {
	folders := make([]AccountFolder, 0, len(accounts))
	for _, account := range accounts {
		folders = append(folders, AccountFolder{AccountID: account, Path: path})
	}
	return folders
}

// filterAccounts are the accounts filter names: its IDs, or with All every account with a mail source or a synced
// mailbox (a device account the Direct sync keeps), sorted.
func (d *DB) filterAccounts(ctx context.Context, filter store.AccountFilter) ([]string, error) {
	if !filter.All {
		ids := append([]string(nil), filter.IDs...)
		slices.Sort(ids)
		return slices.Compact(ids), nil
	}
	rows, err := d.query(ctx, `SELECT account_id FROM account_mail_sources
        UNION SELECT account_id FROM core_sync_cursors ORDER BY account_id`)
	if err != nil {
		return nil, fmt.Errorf("core store: older mail accounts: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("core store: older mail accounts: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// NodeMailboxPagesFeature is the Node capability of POST /v1/mail/mailbox-page (mailmode.MailMailboxPagesCapability),
// which a Node account's edges need: a Node without it has no older mail to load, so its lists end as before.
const NodeMailboxPagesFeature = "mail_mailbox_pages.v1"

// NodeViewPagesFeature is the Node capability of POST /v1/mail/view-page (mailmode.MailViewPagesCapability), which a
// Node account's view edges need besides NodeMailboxPagesFeature: under a Node without it Starred, Muted and Unread
// only end at the device's mail, as before.
const NodeViewPagesFeature = mailmode.MailViewPagesCapability

// NodeMirrorPagingWindow is a windowed Sync Node account's paging record while it has older mail on the Node: the
// account is in node mode, its bootstrap finished, the snapshot stopped at the window before the account's oldest
// message (the backfill position, when there is one for this snapshot, isn't exhausted), and the paging record names
// the window's floor. Nil otherwise (the
// Mac's whole accounts, an account the device holds whole, a bootstrap still running).
func (d *DB) NodeMirrorPagingWindow(ctx context.Context, accountID string) (paging *NodeMirrorPaging, nodeID string, err error) {
	err = d.queryRow(ctx, `SELECT node_id FROM account_mail_sources
        WHERE account_id = ? AND kind = 'node_backed' AND mode = 'node' AND node_id IS NOT NULL`, accountID).Scan(&nodeID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("core store: older mail source: %w", err)
	}
	row, err := d.NodeMirrorBootstrap(ctx, accountID)
	if err != nil || row == nil || !row.Complete || row.NodeID != nodeID {
		return nil, "", err
	}
	if paging, err = d.NodeMirrorPaging(ctx, accountID); err != nil || paging == nil || paging.Floor == nil {
		return nil, "", err
	}
	// No position for this snapshot: an earlier build finished it (the mirror estimated its floor); else the snapshot
	// reaching the account's oldest message holds it whole.
	backfill, err := d.NodeMirrorBackfill(ctx, accountID)
	if err != nil || backfill != nil && backfill.Belongs(*row) && backfill.Exhausted {
		return nil, "", err
	}
	return paging, nodeID, nil
}

// NodeOlderMailWindow is NodeMirrorPagingWindow for a Node the core last read as paging mailboxes (its stored
// features list mail_mailbox_pages.v1): a Node without the route has no older mail to load, so its lists end as
// before.
func (d *DB) NodeOlderMailWindow(ctx context.Context, accountID string) (*NodeMirrorPaging, error) {
	paging, _, err := d.nodeOlderMailWindow(ctx, accountID)
	return paging, err
}

// nodeOlderMailWindow is NodeOlderMailWindow and whether the Node also pages views (its stored features list
// mail_view_pages.v1).
func (d *DB) nodeOlderMailWindow(ctx context.Context, accountID string) (paging *NodeMirrorPaging, views bool, err error) {
	paging, nodeID, err := d.NodeMirrorPagingWindow(ctx, accountID)
	if err != nil || paging == nil {
		return nil, false, err
	}
	features, ok, err := d.NodeFeatures(ctx, nodeID)
	if err != nil || !ok || !slices.Contains(features, NodeMailboxPagesFeature) {
		return nil, false, err
	}
	return paging, slices.Contains(features, NodeViewPagesFeature), nil
}

// RecordOlderMailFailure records that loading folder's older mail (or its view's) failed at at (seconds): its lists
// answer failed until a step reads a page, and a scroll asks again only after OlderMailRetryDelay. A folder without
// older mail to load records nothing.
func (d *DB) RecordOlderMailFailure(ctx context.Context, folder AccountFolder, at float64) error {
	if recorded, err := d.recordDirectOlderMailFailure(ctx, folder, at); err != nil || recorded {
		return err
	}
	err := d.UpdateNodeMirrorPaging(ctx, folder.AccountID, func(current *NodeMirrorPaging, _ NodeMirrorAccountBootstrap) *NodeMirrorPaging {
		if current == nil {
			return nil
		}
		states, key := &current.Folders, NodeMirrorFolderKey(folder.Path)
		if folder.View != "" {
			states, key = &current.Views, NodeMirrorViewKey(folder)
		}
		if *states == nil {
			*states = map[string]NodeMirrorFolderPaging{}
		}
		state := (*states)[key]
		state.FailedAt = &at
		(*states)[key] = state
		return current
	})
	if reason, ok := AsRefusal(err); ok && reason == RefusalMirrorScopeChanged {
		return nil // no longer a Node account of that binding: nothing to record
	}
	return err
}

// nodeOlderMailEdges is the Sync Node source: each folder of a windowed Node account (NodeOlderMailWindow) whose
// paging edge is open, and each view whose edge is open under a Node that pages views, cut at the edge's received
// time. Mail is received after it is sent, so mail still on the Node (received before the edge) sorts below the cut.
func nodeOlderMailEdges(ctx context.Context, d *DB, folders []AccountFolder) ([]OlderMailEdge, error) {
	type window struct {
		paging *NodeMirrorPaging
		views  bool
	}
	windows := map[string]window{}
	var edges []OlderMailEdge
	for _, folder := range folders {
		w, read := windows[folder.AccountID]
		if !read {
			var err error
			if w.paging, w.views, err = d.nodeOlderMailWindow(ctx, folder.AccountID); err != nil {
				return nil, err
			}
			windows[folder.AccountID] = w
		}
		if w.paging == nil {
			continue
		}
		if folder.View == ViewUnseen && !w.views {
			// A Node that pages no views: Unread only waits at the folder's own edge and pages the whole folder.
			folder.View = ""
		}
		if folder.View != "" && !w.views {
			continue
		}
		edge, state, open := w.paging.Edge(folder.Path)
		if folder.View != "" {
			edge, state, open = w.paging.ViewEdge(folder)
		}
		if !open {
			continue
		}
		cut, ok := edge.Seconds()
		if !ok {
			continue
		}
		edges = append(edges, OlderMailEdge{AccountFolder: folder, Cut: cut, FailedAt: state.FailedAt})
	}
	return edges, nil
}

// OlderMailSeed is a windowed Sync Node account for SeedOlderMail: its window's floor (Cut, seconds) and the folders
// paged since. With Direct it is a Direct account keeping a window of each of Folders instead (Cut plays no part).
type OlderMailSeed struct {
	AccountID string
	Direct    bool
	Cut       float64
	Folders   []OlderMailFolderSeed
	// NoViewPages seeds the Node without NodeViewPagesFeature (an older Node). Every Sync Node seed shares the one
	// seeded Node: any seed's NoViewPages leaves the feature out.
	NoViewPages bool
}

// OlderMailFolderSeed is one folder of an OlderMailSeed: paged down to Cut (nil: at the floor), Exhausted, and
// FailedAt. With View it is that view's state instead (ViewFlagged, ViewUnseen of Path, or "muted" for the muted view
// of Roots): a Sync Node account's view paged down to Cut; a Direct account's view in mailbox Path (Cut plays no
// part).
type OlderMailFolderSeed struct {
	Path      string
	View      string
	Roots     []string
	Cut       *float64
	Exhausted bool
	FailedAt  *float64
}

// seedView is folder's view (AccountFolder.View): "muted" names the muted view of its roots.
func (folder OlderMailFolderSeed) seedView() string {
	if folder.View == "muted" {
		return MutedView(mailmode.ViewFilterRoots(folder.Roots))
	}
	return folder.View
}

// seedOlderMailNode is the Node SeedOlderMail binds its accounts to.
const seedOlderMailNode = "00000000-0000-4000-8000-0000000000aa"

// SeedOlderMail (DebugSeedMailbox.olderMail, the vectors of MailboxRows.older and the cut) makes each seed's account a
// windowed Sync Node account with older mail on a Node that pages mailboxes: a Node-backed source in node mode, a
// finished bootstrap, a backfill position short of the account's oldest message, the paging record (the floor at the
// seed's cut, each folder's edge at its own) and the Node's features. Edges at a cut name no real message.
func (d *DB) SeedOlderMail(ctx context.Context, seeds []OlderMailSeed) error {
	if len(seeds) == 0 {
		return nil
	}
	edgeAt := func(cut float64) *NodeMirrorEdge {
		return &NodeMirrorEdge{ReceivedAt: time.Unix(int64(cut), 0).UTC().Format(time.RFC3339), MessageID: "seed"}
	}
	err := d.Update(ctx, func(tx *sql.Tx) error {
		o := &OpTx{Ctx: ctx, Tx: tx, Now: time.Now}
		for index, seed := range seeds {
			if seed.Direct {
				if err := seedDirectOlderMail(ctx, tx, seed); err != nil {
					return err
				}
				continue
			}
			logical := strings.Repeat("A", 42) + string(rune('A'+index%26))
			if _, err := o.Exec(`INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id,
                provider_identity, generation, mode_changed_at) VALUES (?, 'node_backed', 'node', ?, ?, 'seed', 0, 0)
                ON CONFLICT(account_id) DO UPDATE SET kind = excluded.kind, mode = excluded.mode, node_id = excluded.node_id,
                    logical_mailbox_id = excluded.logical_mailbox_id, provider_identity = excluded.provider_identity`,
				seed.AccountID, seedOlderMailNode, logical); err != nil {
				return err
			}
			row := freshMirrorBootstrap(NodeMirrorScope{AccountID: seed.AccountID, NodeID: seedOlderMailNode, LogicalMailboxID: logical})
			row.Complete, row.EverComplete = true, true
			if err := upsertMirrorBootstrap(o, row); err != nil {
				return err
			}
			backfill, err := json.Marshal(NodeMirrorBackfill{NodeID: row.NodeID, LogicalMailboxID: row.LogicalMailboxID})
			if err != nil {
				return err
			}
			paging := NodeMirrorPaging{NodeID: row.NodeID, LogicalMailboxID: row.LogicalMailboxID, Floor: edgeAt(seed.Cut),
				Folders: map[string]NodeMirrorFolderPaging{}}
			for _, folder := range seed.Folders {
				state := NodeMirrorFolderPaging{Exhausted: folder.Exhausted, FailedAt: folder.FailedAt}
				if folder.Cut != nil {
					state.Horizon = edgeAt(*folder.Cut)
				}
				if view := folder.seedView(); view != "" {
					if paging.Views == nil {
						paging.Views = map[string]NodeMirrorFolderPaging{}
					}
					paging.Views[NodeMirrorViewKey(AccountFolder{AccountID: seed.AccountID, Path: folder.Path, View: view})] = state
					continue
				}
				paging.Folders[NodeMirrorFolderKey(folder.Path)] = state
			}
			encoded, err := json.Marshal(paging)
			if err != nil {
				return err
			}
			for key, value := range map[string]string{nodeMirrorBackfillKeyPrefix + seed.AccountID: string(backfill),
				nodeMirrorPagingKeyPrefix + seed.AccountID: string(encoded)} {
				if _, err := o.Exec(`INSERT INTO core_store_meta (key, value) VALUES (?, ?)
                    ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("core store: seed older mail: %w", err)
	}
	features := []string{NodeMailboxPagesFeature, NodeViewPagesFeature}
	if slices.ContainsFunc(seeds, func(seed OlderMailSeed) bool { return seed.NoViewPages }) {
		features = features[:1]
	}
	_, err = d.SetNodeFeatures(ctx, seedOlderMailNode, features)
	return err
}

// seedDirectOlderMailFloor is the floor a seeded windowed Direct folder keeps (its seeded copies say nothing about it).
const seedDirectOlderMailFloor = 1

// seedDirectOlderMail makes seed's account a Direct account (no source row: a device account) whose device sync keeps
// a window of each of its folders: a finished first sync at a floor, in the generation the seeded messages' copies
// have (UIDVALIDITY 1, SeedMailbox's), or the whole history for an exhausted folder, and its failed step. A view's
// seed keeps a window of its mailbox (unless a folder seed says otherwise) and records the view's exhausted or failed
// state there.
func seedDirectOlderMail(ctx context.Context, tx *sql.Tx, seed OlderMailSeed) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM account_mail_sources WHERE account_id = ?`, seed.AccountID); err != nil {
		return err
	}
	for _, folder := range seed.Folders {
		if view := folder.seedView(); view != "" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO core_sync_cursors (account_id, mailbox_path, uid_validity, cursor, floor,
                    history_complete, baseline) VALUES (?, ?, 1, 'seed', ?, 0, 0) ON CONFLICT(account_id, mailbox_path) DO NOTHING`,
				seed.AccountID, folder.Path, seedDirectOlderMailFloor); err != nil {
				return err
			}
			if err := updateDirectPaging(ctx, tx, seed.AccountID, folder.Path, 1, func(state directFolderPaging) directFolderPaging {
				if state.Views == nil {
					state.Views = map[string]directViewPaging{}
				}
				state.Views[view] = directViewPaging{Exhausted: folder.Exhausted, FailedAt: folder.FailedAt}
				return state
			}); err != nil {
				return err
			}
			continue
		}
		floor, complete := int64(seedDirectOlderMailFloor), 0
		if folder.Exhausted {
			floor, complete = 0, 1
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO core_sync_cursors (account_id, mailbox_path, uid_validity, cursor, floor,
                history_complete, baseline) VALUES (?, ?, 1, 'seed', ?, ?, 0)
            ON CONFLICT(account_id, mailbox_path) DO UPDATE SET uid_validity = 1, cursor = 'seed', floor = excluded.floor,
                history_complete = excluded.history_complete, baseline = 0`,
			seed.AccountID, folder.Path, floor, complete); err != nil {
			return err
		}
		if folder.FailedAt != nil {
			at := *folder.FailedAt
			if err := updateDirectPaging(ctx, tx, seed.AccountID, folder.Path, 1, func(state directFolderPaging) directFolderPaging {
				state.FailedAt = &at
				return state
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

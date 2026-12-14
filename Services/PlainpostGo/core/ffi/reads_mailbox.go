package ffi

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The mailbox lists and counts (P4-e1): MailboxPage, MailboxCount, UnreadCounts, FolderUnreadCounts and Mailboxes.

func init() {
	registerRead(readSpec{
		Kind:        api.MailboxPageKind,
		Uncancelled: mailboxPageUncancelled,
		Has:         func(r api.Request) bool { return r.MailboxPage != nil },
		Validate:    func(r api.Request) error { return checkMailboxQuery(r.MailboxPage.Query) },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			rows, handled, err := mailboxPageWithTriage(ctx, db, r.MailboxPage.Query)
			if !handled {
				var query store.MailboxQuery
				if query, err = mailboxQuery(r.MailboxPage.Query); err == nil {
					rows, err = db.MailboxPage(ctx, query)
				}
			}
			if err != nil {
				return api.Result{}, err
			}
			messages := make([]api.MailboxListMessage, len(rows))
			for i, row := range rows {
				messages[i] = api.MailboxListMessage(row)
				messages[i].Labels = nonNil(messages[i].Labels)
			}
			return api.Result{MailboxPageResult: &api.MailboxPageResult{Messages: messages}}, nil
		},
	})
	registerRead(readSpec{
		Kind:     api.MailboxCountKind,
		Has:      func(r api.Request) bool { return r.MailboxCount != nil },
		Validate: func(r api.Request) error { return checkMailboxQuery(r.MailboxCount.Query) },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			if r.MailboxCount.Query.List == api.MailboxQueryListSplit {
				split, err := splitQuery(r.MailboxCount.Query)
				if err != nil {
					return api.Result{}, err
				}
				count, err := db.SplitMessageCount(ctx, split)
				if err != nil {
					return api.Result{}, err
				}
				return api.Result{MailboxCountResult: &api.MailboxCountResult{Count: int64(count)}}, nil
			}
			query, err := mailboxQuery(r.MailboxCount.Query)
			if err != nil {
				return api.Result{}, err
			}
			if query.Kind != store.ListMailbox && query.Kind != store.ListSent && query.Kind != store.ListFlagged {
				return api.Result{}, invalidRead("MailboxCount counts a mailbox, sent, flagged or split list")
			}
			count, err := db.MailboxCount(ctx, query)
			if err != nil {
				return api.Result{}, err
			}
			return api.Result{MailboxCountResult: &api.MailboxCountResult{Count: int64(count)}}, nil
		},
	})
	registerRead(readSpec{
		Kind: api.UnreadCountsKind,
		Has:  func(r api.Request) bool { return r.UnreadCounts != nil },
		Validate: func(r api.Request) error {
			return errors.Join(checkReadFilter("accounts", r.UnreadCounts.Accounts),
				checkReadLength("query", deref(r.UnreadCounts.Query), api.UnreadCountsQueryMaxLength))
		},
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			u := r.UnreadCounts
			count, err := db.UnreadConversationCount(ctx, u.Path, accountFilter(u.Accounts), deref(u.Query))
			if err != nil {
				return api.Result{}, err
			}
			result := &api.UnreadCountsResult{Conversations: int64(count)}
			// The push badge's parts (decision 6): only the Inbox without a query is a Node's count.
			if u.ByNode != nil && *u.ByNode && deref(u.Query) == "" && strings.EqualFold(u.Path, "INBOX") {
				parts, err := db.InboxNodeParts(ctx, accountFilter(u.Accounts))
				if err != nil {
					return api.Result{}, err
				}
				result.Nodes = make([]api.UnreadNodePart, 0, len(parts))
				for _, part := range parts {
					result.Nodes = append(result.Nodes, api.UnreadNodePart{NodeID: part.NodeID, Conversations: int64(part.Conversations)})
				}
			}
			return api.Result{UnreadCountsResult: result}, nil
		},
	})
	registerRead(readSpec{
		Kind: api.FolderUnreadCountsKind,
		Has:  func(r api.Request) bool { return r.FolderUnreadCounts != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			if r.FolderUnreadCounts.PathsOnly != nil && *r.FolderUnreadCounts.PathsOnly {
				paths, err := db.FolderPaths(ctx, r.FolderUnreadCounts.AccountID)
				if err != nil {
					return api.Result{}, err
				}
				folders := make([]api.FolderUnread, 0, len(paths))
				for _, path := range paths {
					folders = append(folders, api.FolderUnread{Path: path})
				}
				return api.Result{FolderUnreadCountsResult: &api.FolderUnreadCountsResult{Folders: folders}}, nil
			}
			counts, err := db.FolderUnreadCounts(ctx, r.FolderUnreadCounts.AccountID)
			if err != nil {
				return api.Result{}, err
			}
			folders := make([]api.FolderUnread, 0, len(counts))
			for path, unread := range counts {
				folders = append(folders, api.FolderUnread{Path: path, Unread: int64(unread)})
			}
			sort.Slice(folders, func(i, j int) bool { return folders[i].Path < folders[j].Path })
			return api.Result{FolderUnreadCountsResult: &api.FolderUnreadCountsResult{Folders: folders}}, nil
		},
	})
	registerRead(readSpec{
		Kind:        api.MailboxesKind,
		Uncancelled: always,
		Has:         func(r api.Request) bool { return r.Mailboxes != nil },
		Validate: func(r api.Request) error {
			if v := r.Mailboxes.Limit; v < api.MailboxesLimitMinimum || v > api.MailboxesLimitMaximum {
				return fmt.Errorf("limit %d is outside %d…%d", v, api.MailboxesLimitMinimum, api.MailboxesLimitMaximum)
			}
			return checkReadFilter("accounts", r.Mailboxes.Accounts)
		},
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			rows, err := db.Mailboxes(ctx, accountFilter(r.Mailboxes.Accounts), int(r.Mailboxes.Limit))
			if err != nil {
				return api.Result{}, err
			}
			mailboxes := make([]api.MailboxRow, len(rows))
			for i, row := range rows {
				mailboxes[i] = api.MailboxRow(row)
			}
			return api.Result{MailboxesResult: &api.MailboxesResult{Mailboxes: mailboxes}}, nil
		},
	})
}

// checkMailboxQuery enforces a MailboxQuery's bounds.
func checkMailboxQuery(q api.MailboxQuery) error {
	if q.Limit < api.MailboxQueryLimitMinimum || q.Limit > api.MailboxQueryLimitMaximum {
		return fmt.Errorf("limit %d is outside %d…%d", q.Limit, api.MailboxQueryLimitMinimum, api.MailboxQueryLimitMaximum)
	}
	if len(q.SentMailboxes) > api.MailboxQuerySentMailboxesMaxItems || len(q.Done) > api.MailboxQueryDoneMaxItems {
		return errors.New("too many sentMailboxes or done entries")
	}
	return errors.Join(checkReadFilter("accounts", q.Accounts),
		checkReadLength("path", deref(q.Path), api.MailboxQueryPathMaxLength),
		checkReadLength("accountID", deref(q.AccountID), api.MailboxQueryAccountIDMaxLength),
		checkReadLength("query", deref(q.Query), api.MailboxQueryQueryMaxLength),
		checkMailboxTriage(q), checkMailboxLists(q))
}

func mailboxQuery(q api.MailboxQuery) (store.MailboxQuery, error) {
	out := store.MailboxQuery{Path: deref(q.Path), AccountID: deref(q.AccountID), Accounts: accountFilter(q.Accounts),
		Query: deref(q.Query), Limit: int(q.Limit), UnreadOnly: q.UnreadOnly != nil && *q.UnreadOnly}
	switch q.List {
	case api.MailboxQueryListMailbox:
		out.Kind = store.ListMailbox
	case api.MailboxQueryListFolder:
		out.Kind = store.ListFolder
	case api.MailboxQueryListFlagged:
		out.Kind = store.ListFlagged
	case api.MailboxQueryListSent:
		out.Kind = store.ListSent
	case api.MailboxQueryListDone:
		out.Kind = store.ListDone
	case api.MailboxQueryListLabel:
		out.Kind, out.LabelID = store.ListLabel, deref(q.LabelID)
	case api.MailboxQueryListMuted:
		out.Kind, out.Roots = store.ListMuted, q.Roots
		for _, entry := range q.AccountRoots {
			out.AccountRoots = append(out.AccountRoots, store.AccountRoots{AccountID: entry.AccountID, Roots: nonNil(entry.Roots)})
		}
		if q.AccountRoots != nil && out.AccountRoots == nil {
			out.AccountRoots = []store.AccountRoots{} // named but empty: no roots, no rows
		}
	case api.MailboxQueryListContact:
		out.Kind, out.Address, out.OwnAddresses = store.ListContact, deref(q.Address), q.OwnAddresses
	case api.MailboxQueryListSmartInbox:
		out.Kind = store.ListSmartInbox
	default:
		return store.MailboxQuery{}, invalidRead(fmt.Sprintf("unknown list %q", q.List))
	}
	for _, sent := range q.SentMailboxes {
		out.SentMailboxes = append(out.SentMailboxes, store.SentMailbox(sent))
	}
	for _, done := range q.Done {
		out.Done = append(out.Done, store.DonePaths{AccountID: done.AccountID, Archive: done.Archive,
			Excluded: nonNil(done.Excluded), Sent: done.Sent})
	}
	for _, entry := range q.ExcludedPaths {
		out.ExcludedPaths = append(out.ExcludedPaths, store.AccountPaths{AccountID: entry.AccountID, Paths: nonNil(entry.Paths)})
	}
	return out, nil
}

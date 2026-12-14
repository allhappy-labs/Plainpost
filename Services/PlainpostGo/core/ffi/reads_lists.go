package ffi

import (
	"context"
	"errors"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The Lists requests (phase 5 plan, P5-r2): MailboxMessageIDs, InboxOlderThan, Correspondents, ConversationSiblings
// and UnsubscribeCandidates; MailboxPage's label, muted, contact and smartInbox lists; MessagesQuery's
// attachmentsFrom filter. Local reads, call or submit, on a reader or a writer.

func init() {
	registerRead(readSpec{
		Kind: api.MailboxMessageIDsKind,
		Has:  func(r api.Request) bool { return r.MailboxMessageIDs != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			m := r.MailboxMessageIDs
			ids, err := db.MailboxMessageIDs(ctx, m.Path, m.AccountID)
			if err != nil {
				return api.Result{}, err
			}
			return api.Result{MailboxMessageIDsResult: &api.MailboxMessageIDsResult{MessageIDs: ids}}, nil
		},
	})
	registerRead(readSpec{
		Kind:     api.InboxOlderThanKind,
		Has:      func(r api.Request) bool { return r.InboxOlderThan != nil },
		Validate: func(r api.Request) error { return checkReadFilter("accounts", r.InboxOlderThan.Accounts) },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			o := r.InboxOlderThan
			found, err := db.InboxOlderThan(ctx, o.Cutoff, o.KeepUnread, o.KeepStarred, accountFilter(o.Accounts))
			if err != nil {
				return api.Result{}, err
			}
			messages := make([]api.ConversationMessage, len(found))
			for i, m := range found {
				messages[i] = api.ConversationMessage{ID: m.ID, ConversationKey: m.ConversationKey}
			}
			return api.Result{InboxOlderThanResult: &api.InboxOlderThanResult{Messages: messages}}, nil
		},
	})
	registerRead(readSpec{
		Kind: api.CorrespondentsKind,
		Has:  func(r api.Request) bool { return r.Correspondents != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			c := r.Correspondents
			found, err := db.Correspondents(ctx, c.AccountID, int(c.ScanLimit))
			if err != nil {
				return api.Result{}, err
			}
			messages := make([]api.CorrespondentMessage, len(found))
			for i, m := range found {
				messages[i] = api.CorrespondentMessage{From: m.From, FromDisplayName: m.FromDisplayName, To: m.To, Cc: m.Cc,
					SentAt: m.SentAt, MailboxPath: m.MailboxPath}
			}
			return api.Result{CorrespondentsResult: &api.CorrespondentsResult{Messages: messages}}, nil
		},
	})
	registerRead(readSpec{
		Kind:     api.ConversationSiblingsKind,
		Has:      func(r api.Request) bool { return r.ConversationSiblings != nil },
		Validate: func(r api.Request) error { _, err := siblingCopies(r.ConversationSiblings.Copies); return err },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			s := r.ConversationSiblings
			copies, _ := siblingCopies(s.Copies)
			leftOut := sqlite.SiblingsLeftOut{Folders: map[string][]string{}}
			if s.LeftOut != nil {
				for _, f := range s.LeftOut.Folders {
					leftOut.Folders[f.AccountID] = append(leftOut.Folders[f.AccountID], f.Paths...)
				}
				leftOut.OwnAddresses = s.LeftOut.OwnAddresses
			}
			found, err := db.ConversationSiblings(ctx, s.MessageIDs, copies, leftOut)
			if err != nil {
				return api.Result{}, err
			}
			conversations := []api.MessageSiblings{}
			seen := map[string]bool{}
			for _, id := range s.MessageIDs {
				siblings, ok := found[id]
				if !ok || seen[id] {
					continue
				}
				seen[id] = true
				out := make([]api.ConversationSibling, len(siblings))
				for i, sibling := range siblings {
					out[i] = api.ConversationSibling{ID: sibling.ID, MailboxPath: sibling.MailboxPath}
				}
				conversations = append(conversations, api.MessageSiblings{MessageID: id, Siblings: out})
			}
			return api.Result{ConversationSiblingsResult: &api.ConversationSiblingsResult{Conversations: conversations}}, nil
		},
	})
	registerRead(readSpec{
		Kind: api.UnsubscribeCandidatesKind,
		Has:  func(r api.Request) bool { return r.UnsubscribeCandidates != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			u := r.UnsubscribeCandidates
			found, err := db.UnsubscribeCandidates(ctx, u.Address, u.AccountIDs)
			if err != nil {
				return api.Result{}, err
			}
			messages := make([]api.UnsubscribeCandidate, len(found))
			for i, c := range found {
				messages[i] = api.UnsubscribeCandidate{MessageID: c.MessageID, AccountID: c.AccountID}
			}
			return api.Result{UnsubscribeCandidatesResult: &api.UnsubscribeCandidatesResult{Messages: messages}}, nil
		},
	})
}

// siblingCopies checks a ConversationSiblings' copies against its kind and maps it.
func siblingCopies(c api.ConversationCopies) (sqlite.SiblingCopies, error) {
	n := needs{kind: "copies " + string(c.Kind)}
	out := sqlite.SiblingCopies{Kind: string(c.Kind), Path: deref(c.Path)}
	switch c.Kind {
	case api.ConversationCopiesKindMailbox:
		n.member("path", c.Path != nil, true)
		n.member("requireMember", c.RequireMember != nil, true)
		n.member("done", c.Done != nil, false)
		n.member("includingSent", c.IncludingSent != nil, false)
		out.RequireMember = c.RequireMember != nil && *c.RequireMember
	case api.ConversationCopiesKindOwnMailbox:
		n.member("path", c.Path != nil, false)
		n.member("requireMember", c.RequireMember != nil, false)
		n.member("done", c.Done != nil, false)
		n.member("includingSent", c.IncludingSent != nil, false)
	case api.ConversationCopiesKindDone:
		n.member("path", c.Path != nil, false)
		n.member("requireMember", c.RequireMember != nil, false)
		n.member("done", c.Done != nil, true)
		n.member("includingSent", c.IncludingSent != nil, true)
		out.IncludingSent = c.IncludingSent != nil && *c.IncludingSent
		for _, d := range c.Done {
			out.Done = append(out.Done, store.DonePaths{AccountID: d.AccountID, Archive: d.Archive,
				Excluded: nonNil(d.Excluded), Sent: d.Sent})
		}
	default:
		return sqlite.SiblingCopies{}, invalidRead("copies kind " + string(c.Kind) + " is unknown")
	}
	return out, n.err()
}

// listsMessagesFilter is messagesFilter's part for attachmentsFrom (sender, accountIDs).
func listsMessagesFilter(f api.MessagesFilter) (sqlite.MessagesFilter, error) {
	n := needs{kind: "filter " + string(f.Kind)}
	n.member("accountID", f.AccountID != nil, false)
	n.member("threadID", f.ThreadID != nil, false)
	n.member("path", f.Path != nil, false)
	n.member("rfcMessageID", f.RfcMessageID != nil, false)
	n.member("conversationKey", f.ConversationKey != nil, false)
	n.member("knowledge", f.Knowledge != nil, false)
	n.member("sender", f.Sender != nil, true)
	n.member("accountIDs", f.AccountIDs != nil, true)
	return sqlite.MessagesFilter{Kind: sqlite.FilterAttachmentsFrom, Sender: deref(f.Sender), AccountIDs: f.AccountIDs},
		n.err()
}

// checkMailboxLists is checkMailboxQuery's part for P5-r2's lists: each reads its own members and needs them, and
// the others refuse them.
// maxExcludedPaths is the most excludedPaths paths one query names, all entries together (the schema's comment).
const maxExcludedPaths = 10000

func checkMailboxLists(q api.MailboxQuery) error {
	n := needs{kind: "list " + string(q.List)}
	label := q.List == api.MailboxQueryListLabel
	muted := q.List == api.MailboxQueryListMuted
	contact := q.List == api.MailboxQueryListContact
	n.member("labelID", q.LabelID != nil, label)
	if muted && q.Roots != nil && q.AccountRoots != nil {
		n.member("both roots and accountRoots", true, false)
	} else {
		n.member("roots or accountRoots", q.Roots != nil || q.AccountRoots != nil, muted)
	}
	n.member("address", q.Address != nil, contact)
	if q.OwnAddresses != nil && !contact {
		n.member("ownAddresses", true, false)
	}
	if q.ExcludedPaths != nil && q.List != api.MailboxQueryListFlagged {
		n.member("excludedPaths", true, false)
	}
	var errs []error
	if q.List == api.MailboxQueryListSmartInbox && !q.Accounts.All {
		errs = append(errs, errors.New("list smartInbox reads every account"))
	}
	b := &bounds{}
	b.optionalText("labelID", q.LabelID, 0, api.MailboxQueryLabelIDMaxLength)
	stringsBounds(b, "roots", q.Roots, api.MailboxQueryRootsMaxItems, api.MailboxQueryRootsItemMaxLength)
	b.items("accountRoots", len(q.AccountRoots), 0, api.MailboxQueryAccountRootsMaxItems)
	total := 0
	for _, entry := range q.AccountRoots {
		b.text("accountRoots[].accountID", entry.AccountID, api.AccountRootsAccountIDMinLength, api.AccountRootsAccountIDMaxLength)
		stringsBounds(b, "accountRoots[].roots", entry.Roots, api.AccountRootsRootsMaxItems, api.AccountRootsRootsItemMaxLength)
		total += len(entry.Roots)
	}
	b.items("accountRoots[].roots (all entries)", total, 0, api.MailboxQueryRootsMaxItems)
	b.items("excludedPaths", len(q.ExcludedPaths), 0, api.MailboxQueryExcludedPathsMaxItems)
	paths := 0
	for _, entry := range q.ExcludedPaths {
		b.text("excludedPaths[].accountID", entry.AccountID, api.AccountPathsAccountIDMinLength, api.AccountPathsAccountIDMaxLength)
		b.items("excludedPaths[].paths", len(entry.Paths), 0, api.AccountPathsPathsMaxItems)
		for _, path := range entry.Paths {
			b.text("excludedPaths[].paths[]", path, api.AccountPathsPathsItemMinLength, api.AccountPathsPathsItemMaxLength)
		}
		paths += len(entry.Paths)
	}
	b.items("excludedPaths[].paths (all entries)", paths, 0, maxExcludedPaths)
	b.optionalText("address", q.Address, 0, api.MailboxQueryAddressMaxLength)
	stringsBounds(b, "ownAddresses", q.OwnAddresses, api.MailboxQueryOwnAddressesMaxItems,
		api.MailboxQueryOwnAddressesItemMaxLength)
	if err := n.err(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(append(errs, b.problems...)...)
}

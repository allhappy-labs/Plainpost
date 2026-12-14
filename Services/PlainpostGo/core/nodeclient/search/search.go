// Package search is a search's Node phase in the core (Spec A phase 6, P6-n; phase 6 plan, decision 11): the port
// of the iPhone's DeviceNodeProviderSearch, run by both apps after the local index. One search v2 chain on the Sync
// Node over the scope's accounts in node mode; each hit becomes a row for this device's copy of the message, mirrored
// on demand first when the device doesn't hold it.
//
// The rules, as Swift's:
//   - Accounts: the Node-backed accounts in node mode with a logical mailbox, limited to the scope's accounts when it
//     names any. A scope naming mailboxes has none (the Node searches whole accounts). No account: a last page and no
//     request.
//   - One chain: the query trimmed (blank: "*"), the scope's logical mailboxes sorted by their bytes, the request's
//     limit. A stale_cursor answer to a later page starts the chain again, once (startsChain).
//   - Any other failure of the Node, the session or the codec is a last page: no hits, no cursor, bodySearched false.
//     Cancellation fails a page, and so does the store failing to read the accounts or the hits' messages (issue
//     #14: not an empty page that says it searched everything); the apps show either as a page that couldn't
//     search inside messages.
//   - Each hit names its own account (the page's owners); it is looked up in that account's mirror only. The ones the
//     device doesn't hold are mirrored first, one call per account in page order; one still not held is left out.
//     bodySearched is the page's AND "nothing was dropped for another reason than its own account answering without
//     it" (a mirror call failed, or an owner that wasn't searched).
//   - Rows are built from the device's copies (NodeSearchHitMapping): the preview as the snippet, no highlights.
package search

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/mirror"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire/mailmode"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Node is the Node's half: search v2 on the lane's session (mirror.Client.SearchV2).
type Node interface {
	SearchV2(ctx context.Context, request wire.SearchRequest) (wire.SearchPage, error)
}

// Mirror mirrors the hits the device doesn't hold (mirror.Mirror.MirrorSearchHits): the local message of each Node
// message it holds afterwards.
type Mirror interface {
	MirrorSearchHits(ctx context.Context, nodeMessageIDs []string, accountID string) (map[string]string, error)
}

// Store is what the phase reads: the account sources, the mirror's links and the rows' messages.
type Store interface {
	MailSources(ctx context.Context) ([]store.MailSource, error)
	NodeMirrorLinkedMessage(ctx context.Context, accountID, nodeMessageID string) (string, error)
	MessageSummaries(ctx context.Context, ids []string) ([]store.MessageSummary, error)
}

var _ Store = (*sqlite.DB)(nil)

// Request is one page's request (MailSearchRequest's fields the phase reads).
type Request struct {
	Query string
	Scope sqlite.SearchScope
	Mode  sqlite.SearchMode
	// Limit is the page size, 1…100.
	Limit int
	// Cursor is a previous page's NextCursor; nil for the first page.
	Cursor *string
}

// BodySearch is MailSearchBodySearch.
type BodySearch struct {
	BodySearched             bool
	StartsChain              bool
	AccountIDs               []string
	AtProvider               bool
	PartialHistoryAccountIDs []string
	TruncatedAccountIDs      []string
	DirectSearchedAccountIDs []string
}

// Page is one Node page (MailSearchResponse's hits, cursor, revision and body search).
type Page struct {
	Hits       []sqlite.SearchHit
	NextCursor *string
	Revision   string
	BodySearch BodySearch
}

// Account is one searched account: its local ID, its Node and its logical mailbox.
type Account struct {
	ID      string
	NodeID  string
	Logical identity.LogicalMailboxID
}

// Accounts is providerAccounts: the accounts a search over scope's Node phase covers, in account order, of every
// Node.
func Accounts(ctx context.Context, db Store, scope sqlite.SearchScope) ([]Account, error) {
	if len(scope.MailboxIDs) > 0 {
		return nil, nil
	}
	sources, err := db.MailSources(ctx)
	if err != nil {
		return nil, err
	}
	var out []Account
	for _, source := range sources {
		if source.Kind != "node_backed" || source.Mode == nil || *source.Mode != "node" || source.LogicalMailboxID == nil || source.NodeID == nil {
			continue
		}
		if len(scope.AccountIDs) > 0 && !slices.Contains(scope.AccountIDs, source.AccountID) {
			continue
		}
		logical, err := mailmode.DecodeLogicalMailboxIDV1(*source.LogicalMailboxID)
		if err != nil {
			continue
		}
		out = append(out, Account{ID: source.AccountID, NodeID: *source.NodeID, Logical: logical})
	}
	return out, nil
}

// OnNode is the accounts of nodeID (compared without case, as the mirror keeps Node IDs lower case).
func OnNode(accounts []Account, nodeID string) []Account {
	var out []Account
	for _, account := range accounts {
		if strings.EqualFold(account.NodeID, nodeID) {
			out = append(out, account)
		}
	}
	return out
}

// IDs is the accounts' local IDs.
func IDs(accounts []Account) []string {
	ids := make([]string, len(accounts))
	for i, account := range accounts {
		ids[i] = account.ID
	}
	return ids
}

// LastPage is a page that ends the phase: no hits and no cursor. Without the Node (no account, or it failed)
// bodySearched is false.
func LastPage(accountIDs []string, bodySearched, startsChain, atProvider bool) Page {
	return Page{Hits: []sqlite.SearchHit{}, Revision: "0", BodySearch: BodySearch{BodySearched: bodySearched,
		StartsChain: startsChain, AccountIDs: nonNil(accountIDs), AtProvider: atProvider}}
}

// Search runs pages over one Node's accounts.
type Search struct {
	Store  Store
	Node   Node
	Mirror Mirror
	// AtProvider is whether the Node lists hosted.v1 (the text inside messages is searched at the provider); asked
	// once per page, after the accounts are known. Nil is false.
	AtProvider func(ctx context.Context) bool
}

// Page is one page over accounts (the lane's Node's accounts in scope; Accounts then OnNode). ctx's end fails it, and
// so does a failed read of the hits' messages (a *store.ReplyTooLargeError among them, kept as itself).
func (s Search) Page(ctx context.Context, accounts []Account, request Request) (Page, error) {
	accountIDs := IDs(accounts)
	startsChain := request.Cursor == nil
	if len(accounts) == 0 {
		return LastPage(accountIDs, false, startsChain, false), nil
	}
	atProvider := s.AtProvider != nil && s.AtProvider(ctx)
	if err := ctx.Err(); err != nil {
		return Page{}, err
	}
	logical := make([]identity.LogicalMailboxID, len(accounts))
	for i, account := range accounts {
		logical[i] = account.Logical
	}
	query := request.Query
	if strings.TrimFunc(query, unicode.IsSpace) == "" {
		query = "*"
	}
	v2 := func(after string) (wire.SearchPage, error) {
		return s.Node.SearchV2(ctx, wire.SearchRequest{After: after, Limit: uint16(min(max(request.Limit, 1), 100)),
			LogicalMailboxIDs: wire.SortLogicalMailboxIDs(logical), Query: query})
	}
	after := ""
	if request.Cursor != nil {
		after = *request.Cursor
	}
	page, err := v2(after)
	if err != nil && request.Cursor != nil && ctx.Err() == nil && mirror.IsProblem(err, mirror.ProblemStaleCursor) {
		// A provider answered differently on a later page: start the chain again, once.
		startsChain = true
		page, err = v2("")
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return Page{}, ctxErr
		}
		return LastPage(accountIDs, false, startsChain, atProvider), nil
	}
	hits, incomplete, err := s.rows(ctx, page, accounts, request)
	if err != nil {
		return Page{}, err
	}
	result := Page{Hits: hits, Revision: page.Revision, BodySearch: BodySearch{BodySearched: page.BodySearched && !incomplete,
		StartsChain: startsChain, AccountIDs: accountIDs, AtProvider: atProvider}}
	if page.NextCursor != "" {
		next := page.NextCursor
		result.NextCursor = &next
	}
	return result, nil
}

type mapped struct{ accountID, messageID string }

// rows is the page's messages, in its order, as rows for this device's copies. incomplete: a hit was dropped for
// another reason than its own account answering without it.
func (s Search) rows(ctx context.Context, page wire.SearchPage, accounts []Account, request Request) ([]sqlite.SearchHit, bool, error) {
	byLogical := map[identity.LogicalMailboxID]string{}
	for _, account := range accounts {
		if _, ok := byLogical[account.Logical]; !ok {
			byLogical[account.Logical] = account.ID
		}
	}
	type ownedMessage struct{ accountID, nodeMessageID string }
	found := map[ownedMessage]mapped{}
	// Per account, in page order: the hits the device doesn't hold yet.
	type pending struct {
		accountID string
		ids       []string
	}
	var missing []*pending
	foreignOwner := false
	for index, message := range page.Messages {
		accountID, ok := byLogical[page.Owners[index]]
		if !ok {
			foreignOwner = true
			continue
		}
		key := ownedMessage{accountID, message.ID}
		if _, ok := found[key]; ok {
			continue
		}
		local, err := s.Store.NodeMirrorLinkedMessage(ctx, accountID, message.ID)
		if err != nil && ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		if err == nil && local != "" {
			found[key] = mapped{accountID, local}
			continue
		}
		at := slices.IndexFunc(missing, func(p *pending) bool { return p.accountID == accountID })
		if at < 0 {
			missing = append(missing, &pending{accountID: accountID, ids: []string{message.ID}})
		} else if !slices.Contains(missing[at].ids, message.ID) {
			missing[at].ids = append(missing[at].ids, message.ID)
		}
	}
	mirrorFailed := false
	for _, p := range missing {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		mirrored, err := s.Mirror.MirrorSearchHits(ctx, p.ids, p.accountID)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, false, ctxErr
			}
			mirrorFailed = true
			continue
		}
		for _, id := range p.ids {
			if local := mirrored[id]; local != "" {
				found[ownedMessage{p.accountID, id}] = mapped{p.accountID, local}
			}
		}
	}
	locals := make([]string, 0, len(found))
	for _, m := range found {
		locals = append(locals, m.messageID)
	}
	slices.Sort(locals)
	summaries := map[string]store.MessageSummary{}
	if len(locals) > 0 {
		list, err := s.Store.MessageSummaries(ctx, slices.Compact(locals))
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, false, ctxErr
			}
			// One read for the whole page: its failure fails the page rather than answering it empty and searched
			// (issue #14). A ReplyTooLargeError stays itself, so the core answers reply_too_large.
			return nil, false, fmt.Errorf("node search: message summaries: %w", err)
		}
		for _, summary := range list {
			summaries[summary.ID] = summary
		}
	}
	hits := []sqlite.SearchHit{}
	for index, message := range page.Messages {
		m, ok := found[ownedMessage{byLogical[page.Owners[index]], message.ID}]
		if !ok {
			continue
		}
		summary, ok := summaries[m.messageID]
		if !ok {
			continue
		}
		hits = append(hits, Hit(summary, m.accountID, request.Mode, request.Scope.MailboxIDs, len(message.Attachments) > 0))
	}
	return hits, mirrorFailed || foreignOwner, nil
}

// Hit is NodeSearchHitMapping.hit: a device message as a search row, the preview as its snippet. A message carries
// FLAGGED when its stored flag says so or its labels list it (Swift read the labels only).
func Hit(summary store.MessageSummary, accountID string, mode sqlite.SearchMode, mailboxIDs []string, hasAttachments bool) sqlite.SearchHit {
	snippet := sqlite.Snippet{Text: summary.Preview, Highlights: nil}
	threadID := summary.ID
	if summary.ThreadID != nil {
		threadID = *summary.ThreadID
	}
	flagged := summary.IsFlagged || slices.Contains(summary.Labels, "FLAGGED")
	if mode == sqlite.SearchMessages {
		return sqlite.SearchHit{Message: &sqlite.MessageSearchHit{
			StableID:          sqlite.StableMessageIdentity(accountID, summary.ID),
			MessageID:         summary.ID,
			ThreadID:          threadID,
			AccountID:         accountID,
			Sender:            summary.From,
			SenderDisplayName: summary.FromDisplayName,
			Recipients:        nonNil(summary.To),
			Subject:           summary.Subject,
			SentAt:            summary.SentAt,
			Snippet:           snippet,
			IsUnread:          !summary.IsSeen,
			IsFlagged:         flagged,
			MailboxIDs:        nonNil(mailboxIDs),
			HasAttachments:    hasAttachments,
		}}
	}
	unread := 0
	if !summary.IsSeen {
		unread = 1
	}
	sender := summary.From
	return sqlite.SearchHit{Conversation: &sqlite.ConversationSearchHit{
		StableID:                   sqlite.StableThreadIdentity(accountID, threadID),
		ThreadID:                   threadID,
		AccountID:                  accountID,
		BestMatchingMessageID:      summary.ID,
		Subject:                    summary.Subject,
		Participants:               append(slices.Clone(nonNil(summary.To)), summary.From),
		LatestActivity:             summary.SentAt,
		Snippet:                    snippet,
		MatchingMessageCount:       1,
		TotalMessageCount:          1,
		ReceivedMessageCount:       1,
		UnreadMessageCount:         unread,
		HasAttachments:             hasAttachments,
		BestMatchSender:            &sender,
		BestMatchSenderDisplayName: summary.FromDisplayName,
	}}
}

func nonNil(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

package search

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// ProviderSearcher searches message text at the provider of one mail account
// (logical mailbox). The search fills request.Query and request.Limit; the
// searcher fills request.Mailboxes from the mail account's active provider
// mailboxes and runs the search on the account's session. Any error means
// the provider did not answer.
type ProviderSearcher func(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, request provider.TextSearch) (provider.TextSearchResult, error)

// RequestV2 is a search v2 request: the same fields as Request, and the
// tenant node's provider-load gate. A nil Gate asks every off mail account's
// provider on every page, ungated.
type RequestV2 struct {
	Request
	Gate *ProviderGate
}

// PageV2 is a search v2 page. BodySearched is whether the text inside every
// in-scope mail account's messages was searched on this page and on every
// earlier page of its cursor chain (the cursor carries a sticky bit).
type PageV2 struct {
	Page
	BodySearched bool
}

const (
	// providerSearchTimeout bounds one mail account's provider search,
	// including its wait for the account's command lane.
	providerSearchTimeout = 8 * time.Second
	// providerSearchLimit is the most refs one mail account's provider
	// search answers (the newest UIDs).
	providerSearchLimit = provider.MaxTextSearchLimit

	// cursorVersionV2 is a v2 cursor: a v1 request refuses it, and a v2
	// request refuses a v1 cursor.
	cursorVersionV2 byte = 7 // 7: the rank score with the exact tier (5: its best rank and newest time; 3 before)

	// A v2 cursor's phase: still in the server index's hits (after a
	// keyset), at the start of the provider hits, or after a provider hit.
	cursorPhaseIndex         byte = 1
	cursorPhaseProviderStart byte = 2
	cursorPhaseProviderAfter byte = 3

	// cursorFlagUnanswered marks a chain in which some mail account's
	// provider didn't answer: bodySearched stays false to its end.
	cursorFlagUnanswered byte = 1
)

// SearchV2 is Search, merged with the provider's text search for every
// in-scope mail account whose server index holds no bodies.
//
// A page first takes the server index's hits exactly as v1 orders them
// (rank, received date, ID). Once those run out it fills the rest from the
// provider's hits that the index doesn't match, newest first and then by
// ID. The cursor records the phase and its boundary, so no message appears
// twice in a result, and a projection change between pages makes it stale.
// A provider-phase cursor also carries a digest of the provider hits it
// pages through: a later page whose provider answer differs is
// ErrStaleCursor, never a page that skipped hits.
//
// A mail account is "on" when its body index is on and its rebuild has
// finished; every other one is "off" and asked at its provider on every
// page, except that an "on" one whose applied marker doesn't record the full
// scope (never reconciled, or a rebuild skipped rows) isn't asked and leaves
// BodySearched false. The off ones are asked all at once, each bounded by providerSearchTimeout. A provider that
// fails, times out, can't search text or answers a full providerSearchLimit
// (it may have left hits out, and its per-mailbox cut can starve later
// mailboxes) leaves BodySearched false; it never fails the page. A query
// with no words asks no provider. A provider hit surfaces only as a
// projected message (postgres MessagesForProviderRefs).
func (service *Search) SearchV2(ctx context.Context, request RequestV2, providers ProviderSearcher) (PageV2, error) {
	if service == nil || ctx == nil || ctx.Err() != nil {
		if ctx != nil && ctx.Err() != nil {
			return PageV2{}, ctx.Err()
		}
		return PageV2{}, ErrInvalidRequest
	}
	scope, decoded, issuedAt, err := service.prepare(request.Request, cursorVersionV2)
	if err != nil {
		return PageV2{}, err
	}
	phase := cursorPhaseIndex
	var boundary *mail.SearchBoundary
	if decoded != nil {
		phase = decoded.phase
		if phase == cursorPhaseIndex {
			boundary = &mail.SearchBoundary{Rank: decoded.rank, ReceivedAt: decoded.receivedAt, MessageID: decoded.messageID,
				BestRank: decoded.bestRank, NewestAt: decoded.newestAt}
		}
	}
	// In the provider phase the index query only reads the scope revisions.
	indexLimit := request.Limit + 1
	if phase != cursorPhaseIndex {
		indexLimit = 1
	}
	result, settings, err := service.indexPage(ctx, scope, request.Query, boundary, indexLimit)
	if err != nil {
		return PageV2{}, err
	}
	contextValues := service.cursorContext(scope, request.Query, result.ScopeRevisions)
	if decoded != nil && !hmac.Equal(decoded.revisionHash[:], contextValues.revisionHash[:]) {
		return PageV2{}, ErrStaleCursor
	}
	page := PageV2{Page: Page{Revision: contextValues.revisionHash}}
	for _, revision := range result.ScopeRevisions {
		page.MaxScopeRevision = max(page.MaxScopeRevision, revision.Revision)
	}
	// Every page of one cursor chain shares issuedAt, so the gate answers
	// them all from one provider answer.
	chain := service.digest("provider-chain", appendInt64(append([]byte(nil), contextValues.queryHash[:]...), issuedAt.Unix()))
	answers, indexGap, err := service.askProviders(ctx, result.ScopeRevisions, settings, request.Query, providers, request.Gate, chain)
	if err != nil {
		return PageV2{}, err
	}
	// Sticky across the chain: once a page was not fully searched, no later
	// page claims it was.
	unanswered := decoded != nil && decoded.unanswered || indexGap
	for _, answer := range answers {
		if !answer.complete {
			unanswered = true
		}
	}
	page.BodySearched = !unanswered
	next := cursor{version: cursorVersionV2, issuedAt: issuedAt, accountHash: contextValues.accountHash, scopeHash: contextValues.scopeHash, queryHash: contextValues.queryHash, revisionHash: contextValues.revisionHash, limit: uint16(request.Limit), unanswered: unanswered}
	remaining := request.Limit
	if phase == cursorPhaseIndex {
		indexed := result.Results
		if len(indexed) > request.Limit {
			page.Results = append([]mail.SearchResult(nil), indexed[:request.Limit]...)
			last := page.Results[len(page.Results)-1]
			next.phase, next.rank, next.receivedAt, next.messageID = cursorPhaseIndex, last.Rank, last.ReceivedAt.UTC(), last.MessageID
			next.bestRank, next.newestAt = last.BestRank, last.NewestAt.UTC()
			return service.finishV2(page, next)
		}
		page.Results = append([]mail.SearchResult(nil), indexed...)
		remaining -= len(indexed)
	}
	hits, err := service.providerHits(ctx, answers, request.Query)
	if err != nil {
		return PageV2{}, err
	}
	// The provider phase pages through one provider answer: a later page
	// whose answer differs (an account that answers now, or stops
	// answering, or a provider index that caught up) would skip or repeat
	// hits, so its cursor is stale.
	digest := service.providerHitsDigest(hits)
	if phase != cursorPhaseIndex && !hmac.Equal(digest[:], decoded.providerDigest[:]) {
		return PageV2{}, ErrStaleCursor
	}
	next.providerDigest = digest
	if phase == cursorPhaseProviderAfter {
		after := mail.SearchResult{ReceivedAt: decoded.receivedAt, MessageID: decoded.messageID}
		cut := sort.Search(len(hits), func(index int) bool { return providerHitAfter(hits[index], after) })
		hits = hits[cut:]
	}
	// A page that holds both phases never shows a message twice, even if a
	// commit between its index read and the index match changed the
	// message's document.
	if len(page.Results) != 0 {
		indexed := make(map[mail.MessageID]bool, len(page.Results))
		for _, result := range page.Results {
			indexed[result.MessageID] = true
		}
		hits = slices.DeleteFunc(slices.Clone(hits), func(hit mail.SearchResult) bool { return indexed[hit.MessageID] })
	}
	if len(hits) <= remaining {
		page.Results = append(page.Results, hits...)
		return page, nil
	}
	taken := hits[:remaining]
	page.Results = append(page.Results, taken...)
	if len(taken) == 0 {
		next.phase = cursorPhaseProviderStart
	} else {
		last := taken[len(taken)-1]
		next.phase, next.receivedAt, next.messageID = cursorPhaseProviderAfter, last.ReceivedAt.UTC(), last.MessageID
	}
	return service.finishV2(page, next)
}

// providerHitsDigest authenticates a provider answer's ordered hits.
func (service *Search) providerHitsDigest(hits []mail.SearchResult) [sha256.Size]byte {
	payload := make([]byte, 0, len(hits)*48)
	for _, hit := range hits {
		payload = appendLength(payload, []byte(hit.MessageID))
		payload = appendInt64(payload, hit.ReceivedAt.UnixNano())
	}
	return service.digest("provider-hits", payload)
}

func (service *Search) finishV2(page PageV2, next cursor) (PageV2, error) {
	encoded, err := service.encodeCursor(next)
	if err != nil {
		return PageV2{}, ErrInvalidRequest
	}
	page.NextCursor = encoded
	return page, nil
}

// prepare validates request and reads its cursor of version.
func (service *Search) prepare(request Request, version byte) (Scope, *cursor, time.Time, error) {
	scope, err := validateScope(request.Scope)
	if err != nil || !validQuery(request.Query) || request.Limit < 1 || request.Limit > maximumPageSize || len(request.Cursor) > maximumCursorBytes {
		return Scope{}, nil, time.Time{}, ErrInvalidRequest
	}
	issuedAt := service.now().UTC()
	if request.Cursor == "" {
		return scope, nil, issuedAt, nil
	}
	value, err := service.decodeCursorVersion(request.Cursor, version)
	if err != nil {
		return Scope{}, nil, time.Time{}, ErrInvalidCursor
	}
	base := service.baseCursorContext(scope, request.Query)
	if !hmac.Equal(value.accountHash[:], base.accountHash[:]) || !hmac.Equal(value.scopeHash[:], base.scopeHash[:]) || !hmac.Equal(value.queryHash[:], base.queryHash[:]) || value.limit != uint16(request.Limit) {
		return Scope{}, nil, time.Time{}, ErrInvalidCursor
	}
	return scope, &value, value.issuedAt, nil
}

// indexPage is the server index's page, as v1 reads it, with the mail
// accounts' search settings from the same snapshot.
func (service *Search) indexPage(ctx context.Context, scope Scope, query string, boundary *mail.SearchBoundary, limit int) (mail.SearchPage, postgres.SearchSettings, error) {
	result, settings, err := service.store.SearchPageAndSettings(ctx, service.account, scope.Kind == ScopeAllCurrent, scope.Mailboxes, query, boundary, limit)
	if scope.Kind == ScopePrimary && errors.Is(err, mail.ErrNotFound) {
		// A primary account without an active provider mailbox is the empty
		// all-current set, not a missing selection.
		return mail.SearchPage{}, postgres.SearchSettings{}, nil
	}
	if err != nil {
		return mail.SearchPage{}, postgres.SearchSettings{}, mapStoreError(err)
	}
	return result, settings, nil
}

// providerAnswer is one off mail account's provider search: complete is
// whether it answered in full.
type providerAnswer struct {
	logical  identity.LogicalMailboxID
	refs     []provider.ProviderMessageRef
	complete bool
}

// askProviders searches every in-scope mail account whose bodies the index
// doesn't hold, all at once. It asks none when every one is on or the query
// has no words.
//
// An account's index is trusted only when its setting is on, no rebuild is
// queued and its applied marker records the full scope. One that is on and
// not rebuilding but has no such marker (not yet reconciled after a default
// change, or a rebuild that skipped rows) is not asked; indexGap says the
// page can't claim its bodies were searched.
func (service *Search) askProviders(ctx context.Context, scope []mail.SearchScopeRevision, settings postgres.SearchSettings, query string, providers ProviderSearcher, gate *ProviderGate, chain [sha256.Size]byte) (answers []providerAnswer, indexGap bool, err error) {
	if len(scope) == 0 {
		return nil, false, nil
	}
	state := make(map[identity.LogicalMailboxID]postgres.SearchAccountSetting, len(settings.Accounts))
	for _, account := range settings.Accounts {
		state[account.Logical] = account
	}
	var off []identity.LogicalMailboxID
	for _, revision := range scope {
		account, listed := state[revision.LogicalMailbox]
		switch {
		case !listed || !account.Effective || account.Rebuilding:
			off = append(off, revision.LogicalMailbox)
		case !account.BodiesIndexed:
			indexGap = true
		}
	}
	if len(off) == 0 && !indexGap {
		return nil, false, nil
	}
	words, err := service.store.HasSearchWords(ctx, query)
	if err != nil {
		return nil, false, mapStoreError(err)
	}
	if !words {
		return nil, false, nil
	}
	answers = make([]providerAnswer, len(off))
	for index, logical := range off {
		answers[index].logical = logical
	}
	// A query the provider layer refuses is never sent: every off account is
	// unanswered, and none of their sessions is disturbed.
	if provider.ValidateSearchText(query) != nil {
		return answers, indexGap, nil
	}
	done := make(chan int, len(off))
	for index, logical := range off {
		go func() {
			answers[index].refs, answers[index].complete = service.askProvider(ctx, logical, query, providers, gate, chain)
			done <- index
		}()
	}
	for range off {
		<-done
	}
	return answers, indexGap, nil
}

// askProvider is one mail account's provider search under
// providerSearchTimeout. It returns when the deadline passes even if the
// searcher doesn't. With a gate, the search runs under it (one call per
// mail account, back-off, the chain's cached answer); without one, a late
// answer is dropped.
func (service *Search) askProvider(ctx context.Context, logical identity.LogicalMailboxID, query string, providers ProviderSearcher, gate *ProviderGate, chain [sha256.Size]byte) ([]provider.ProviderMessageRef, bool) {
	if providers == nil {
		return nil, false
	}
	if gate != nil {
		return gate.Ask(ctx, logical, chain, providerSearchTimeout, func(bounded context.Context) (provider.TextSearchResult, error) {
			return providers(bounded, service.account, logical, provider.TextSearch{Query: query, Limit: providerSearchLimit})
		})
	}
	bounded, cancel := context.WithTimeout(ctx, providerSearchTimeout)
	defer cancel()
	type outcome struct {
		result provider.TextSearchResult
		err    error
	}
	answered := make(chan outcome, 1)
	go func() {
		result, err := providers(bounded, service.account, logical, provider.TextSearch{Query: query, Limit: providerSearchLimit})
		answered <- outcome{result: result, err: err}
	}()
	select {
	case answer := <-answered:
		if answer.err != nil {
			return nil, false
		}
		return providerAnswerRefs(answer.result)
	case <-bounded.Done():
		return nil, false
	}
}

// providerHits maps the answers onto projected messages the index doesn't
// match, distinct, newest first and then by ID.
func (service *Search) providerHits(ctx context.Context, answers []providerAnswer, query string) ([]mail.SearchResult, error) {
	seen := map[mail.MessageID]time.Time{}
	for _, answer := range answers {
		for start := 0; start < len(answer.refs); start += providerRefBatch {
			batch := answer.refs[start:min(start+providerRefBatch, len(answer.refs))]
			hits, err := service.store.MessagesForProviderRefs(ctx, service.account, answer.logical, batch)
			if err != nil {
				return nil, mapStoreError(err)
			}
			for _, hit := range hits {
				seen[hit.MessageID] = hit.ReceivedAt
			}
		}
	}
	ids := make([]mail.MessageID, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(left, right int) bool { return ids[left] < ids[right] })
	for start := 0; start < len(ids); start += providerRefBatch {
		matched, err := service.store.SearchIndexMatches(ctx, service.account, ids[start:min(start+providerRefBatch, len(ids))], query)
		if err != nil {
			return nil, mapStoreError(err)
		}
		for _, id := range matched {
			delete(seen, id)
		}
	}
	results := make([]mail.SearchResult, 0, len(seen))
	for id, receivedAt := range seen {
		results = append(results, mail.SearchResult{MessageID: id, ReceivedAt: receivedAt.UTC()})
	}
	sort.Slice(results, func(left, right int) bool { return providerHitAfter(results[right], results[left]) })
	return results, nil
}

// providerRefBatch bounds one projection lookup.
const providerRefBatch = 1000

// providerHitAfter is whether hit sorts after boundary: older, or as old
// with a greater ID.
func providerHitAfter(hit, boundary mail.SearchResult) bool {
	if !hit.ReceivedAt.Equal(boundary.ReceivedAt) {
		return hit.ReceivedAt.Before(boundary.ReceivedAt)
	}
	return strings.Compare(string(hit.MessageID), string(boundary.MessageID)) > 0
}

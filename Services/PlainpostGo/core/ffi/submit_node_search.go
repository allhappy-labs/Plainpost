package ffi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/mirror"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/search"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/session"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// A search's Node phase (P6-n; phase 6 plan, decision 11): NodeSearchAccounts answers which accounts it covers (a
// local read, the view model's providerAccounts); NodeSearch runs one page of search v2 on the writer core's lane for
// that Node and mirrors the hits the device doesn't hold (core/nodeclient/search). Both apps send them after the local
// index (P6-n2): the iPhone in process, the Mac over XPC to its service's writer core.
//
// NodeSearch holds the store as a submitted read does (holdStoreForRead): ResetStore and CancelSubmit cancel it, and a
// cancelled page answers at once (the lane gives the reservation back or keeps it for reconcile; the mirror's own
// transaction rolls back). A failure of the Node or the session is a last page, never an error, as Swift's provider
// phase answered; a store failure is the read's (readFailure: reply_too_large over the reply budget, internal
// otherwise), which the apps' CoreNodeSearchPhase shows as a page that couldn't search inside messages (issue #14).
//
// On-demand mirroring uses a mirror.Mirror per Node and store, made here on first use; the Node client's mirror loop
// (P6-h0, submit_node_client.go) makes its mirrors here too (LoopConfig.MakeMirror), so a search's mirroring and a
// pass share one Mirror and so one pass lane. The Node's hosted.v1 listing (atProvider) is read once per Node and kept
// for nodeSearchFeatureTTL on the lane's clock, as Swift's runtime kept the last known feature list.

// nodeSearchFeatureTTL is how long a Node's capability listing (hosted.v1) is kept.
const nodeSearchFeatureTTL = 10 * time.Minute

type nodeSearchHosted struct {
	hosted bool
	at     time.Time
}

// nodeSearchState is a core's search mirrors (by Node, for one store) and its capability cache (by Node).
type nodeSearchState struct {
	mu      sync.Mutex
	db      *sqlite.DB
	mirrors map[string]*mirror.Mirror
	hosted  map[string]nodeSearchHosted
	// window is the Node client's mirror window for db (P6-h0: the iPhone's recent-mail limit; nil: whole histories).
	window     func(accountID string) (int, bool)
	windowDays func(accountID string) (int, bool)
}

// setWindow is the Node client's window for db's mirrors from now on; a mirror made before keeps its own.
func (s *nodeSearchState) setWindow(db *sqlite.DB, window func(string) (int, bool), windowDays func(string) (int, bool)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db != db {
		s.db, s.mirrors = db, map[string]*mirror.Mirror{}
	}
	if (s.window == nil) != (window == nil) || (s.windowDays == nil) != (windowDays == nil) {
		s.mirrors = map[string]*mirror.Mirror{} // made under the other window: the next use makes them again
	}
	s.window, s.windowDays = window, windowDays
}

var coreNodeSearch sync.Map // *core → *nodeSearchState

func (c *core) nodeSearchState() *nodeSearchState {
	value, _ := coreNodeSearch.LoadOrStore(c, &nodeSearchState{})
	return value.(*nodeSearchState)
}

// mirrorFor is db's search mirror for nodeID, reading through client from now on.
func (s *nodeSearchState) mirrorFor(db *sqlite.DB, nodeID string, client *mirror.Client, clock nodeclient.Clock) *mirror.Mirror {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db != db {
		s.db, s.mirrors = db, map[string]*mirror.Mirror{}
	}
	key := strings.ToLower(nodeID)
	m := s.mirrors[key]
	if m == nil {
		m = mirror.New(mirror.Config{Store: db, NodeID: key, Client: client, Clock: clock, Window: s.window, WindowDays: s.windowDays})
		s.mirrors[key] = m
		return m
	}
	m.Use(client)
	return m
}

// atProvider is whether nodeID lists hosted.v1, from the cache while it is fresh; a failed read is false and not kept.
func (s *nodeSearchState) atProvider(ctx context.Context, nodeID string, client *mirror.Client, clock nodeclient.Clock) bool {
	key := strings.ToLower(nodeID)
	now := clock.Now()
	s.mu.Lock()
	if cached, ok := s.hosted[key]; ok && now.Sub(cached.at) < nodeSearchFeatureTTL && !now.Before(cached.at) {
		s.mu.Unlock()
		return cached.hosted
	}
	s.mu.Unlock()
	hosted, err := client.HasFeature(ctx, wire.FeatureHosted)
	if err != nil {
		return false
	}
	s.mu.Lock()
	if s.hosted == nil {
		s.hosted = map[string]nodeSearchHosted{}
	}
	s.hosted[key] = nodeSearchHosted{hosted: hosted, at: now}
	s.mu.Unlock()
	return hosted
}

func closeNodeSearch(c *core) { coreNodeSearch.Delete(c) }

func nodeSearchRequest(r api.NodeSearch) search.Request {
	return search.Request{Query: r.Query, Scope: sqliteNormalizedScope(r.Scope), Mode: sqlite.SearchMode(r.Mode),
		Limit: int(r.Limit), Cursor: r.Cursor}
}

// sqliteNormalizedScope is the request's scope with each list deduplicated and sorted (MailSearchSelectionScope).
func sqliteNormalizedScope(s api.SearchScope) sqlite.SearchScope {
	return sqlite.SearchScope{AccountIDs: sortedUniqueStrings(s.AccountIDs), MailboxIDs: sortedUniqueStrings(s.MailboxIDs)}
}

func sortedUniqueStrings(values []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, value := range values {
		if !seen[value] {
			seen[value] = true
			out = append(out, value)
		}
	}
	sort.Strings(out)
	return out
}

func nodeSearchResult(page search.Page) *api.NodeSearchResult {
	hits := searchResult(sqlite.SearchPage{Hits: page.Hits}).Hits
	body := api.NodeSearchBodySearch{
		BodySearched: page.BodySearch.BodySearched,
		StartsChain:  page.BodySearch.StartsChain,
		AccountIDs:   nonNil(page.BodySearch.AccountIDs),
		AtProvider:   page.BodySearch.AtProvider,
	}
	if len(page.BodySearch.PartialHistoryAccountIDs) > 0 {
		body.PartialHistoryAccountIDs = page.BodySearch.PartialHistoryAccountIDs
	}
	if len(page.BodySearch.TruncatedAccountIDs) > 0 {
		body.TruncatedAccountIDs = page.BodySearch.TruncatedAccountIDs
	}
	if len(page.BodySearch.DirectSearchedAccountIDs) > 0 {
		body.DirectSearchedAccountIDs = page.BodySearch.DirectSearchedAccountIDs
	}
	return &api.NodeSearchResult{Hits: hits, NextCursor: page.NextCursor, IndexRevision: page.Revision, BodySearch: body}
}

func (c *core) nodeSearch(ctx context.Context, r api.NodeSearch) api.ResponseEnvelope {
	held, release, err := c.holdStoreForRead(ctx, true)
	if err != nil {
		return readFailure(ctx, err)
	}
	defer release()
	db := c.sync.store
	if db == nil {
		return errorResponse(api.CoreErrorCodeStoreUnavailable, "the core has no store open")
	}
	request := nodeSearchRequest(r)
	startsChain := request.Cursor == nil
	all, err := search.Accounts(held, db, request.Scope)
	if err != nil {
		return readFailure(held, err)
	}
	if r.NodeAccountID == nil {
		directAccounts, err := db.DirectWindowedSearchAccounts(held, request.Scope)
		if err != nil {
			return readFailure(held, err)
		}
		if len(all) == 0 && len(directAccounts) == 0 {
			return okResponse(api.Result{NodeSearchResult: nodeSearchResult(search.LastPage(nil, false, startsChain, false))})
		}
		page, err := c.mergedProviderSearch(held, db, all, directAccounts, request)
		if err != nil {
			return readFailure(held, err)
		}
		return okResponse(api.Result{NodeSearchResult: nodeSearchResult(page)})
	}
	if len(all) == 0 {
		return okResponse(api.Result{NodeSearchResult: nodeSearchResult(search.LastPage(nil, false, startsChain, false))})
	}
	sess, err := c.nodeSession(held, *r.NodeAccountID)
	if err != nil {
		if held.Err() != nil {
			return readFailure(held, held.Err())
		}
		// No session (not admitted, custody refused, the core closing): the Node phase ends without the Node.
		return okResponse(api.Result{NodeSearchResult: nodeSearchResult(search.LastPage(search.IDs(all), false, startsChain, false))})
	}
	page, err := c.nodeSearchSearch(db, sess).Page(held, search.OnNode(all, sess.NodeID().String()), request)
	if err != nil {
		return readFailure(held, err)
	}
	return okResponse(api.Result{NodeSearchResult: nodeSearchResult(page)})
}

// mergedProviderSearch runs Sync Node search (per Node leg) and windowed Direct IMAP search in parallel on the
// first page of a search chain, k-way merges their hits strictly newest-first up to request.Limit, and carries
// unconsumed Node and Direct hits across pages in mergedNodeSearchCursor so later pages stay ordered and bounded.
func (c *core) mergedProviderSearch(ctx context.Context, db *sqlite.DB, nodeAccounts []search.Account,
	directAccounts []sqlite.DirectWindowedAccount, request search.Request) (search.Page, error) {
	if len(directAccounts) == 0 {
		return c.mergedNodeSearch(ctx, db, nodeAccounts, request)
	}
	legs, unsearched := c.nodeSearchLegs(nodeAccounts)
	startsChain := request.Cursor == nil
	var pendingDirect []mergedDirectHit
	if !startsChain {
		cursor, ok := decodeMergedNodeSearchCursor(*request.Cursor)
		if !ok {
			startsChain = true
		} else {
			places := map[string]mergedNodeSearchPlace{}
			for _, place := range cursor.Nodes {
				places[strings.ToLower(place.NodeID)] = place
			}
			for _, leg := range legs {
				place, named := places[leg.nodeID]
				if !named {
					place.Done = true
				}
				place.NodeID = leg.nodeID
				leg.place = place
			}
			pendingDirect = cursor.Direct
		}
	}
	if startsChain {
		for _, leg := range legs {
			leg.place = mergedNodeSearchPlace{NodeID: leg.nodeID}
		}
	}

	var (
		directRows   []directHitRow
		searchedIDs  []string
		truncatedIDs []string
		partialIDs   []string
		nodeErr      error
		directErr    error
	)
	runRound := func(first bool) error {
		nodeErr, directErr = nil, nil
		var wg sync.WaitGroup
		if len(legs) > 0 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				nodeErr = c.askNodeSearchLegs(ctx, db, legs, request, first)
			}()
		}
		if first {
			wg.Add(1)
			go func() {
				defer wg.Done()
				directRows, searchedIDs, truncatedIDs, partialIDs, directErr = c.directSearchAccounts(ctx, db, directAccounts, request)
			}()
		} else if len(pendingDirect) > 0 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				directRows, directErr = directHitsFromOwners(ctx, db, pendingDirect, request)
			}()
		}
		wg.Wait()
		if nodeErr != nil {
			return nodeErr
		}
		return directErr
	}

	if err := runRound(startsChain); err != nil {
		return search.Page{}, err
	}
	if !startsChain {
		for _, leg := range legs {
			if leg.asked && leg.page.BodySearch.StartsChain {
				startsChain = true
				for _, l := range legs {
					l.place = mergedNodeSearchPlace{NodeID: l.nodeID}
				}
				pendingDirect = nil
				if err := runRound(true); err != nil {
					return search.Page{}, err
				}
				break
			}
		}
	}

	// K-way merge across every Node leg and any Direct hits, newest first, deduplicating by StableID up to limit.
	limit := min(max(request.Limit, 1), 100)
	heads := make([]int, len(legs))
	for i, leg := range legs {
		heads[i] = min(leg.place.Skip, len(leg.page.Hits))
		if !leg.asked {
			heads[i] = len(leg.page.Hits)
		}
	}
	directHead := 0
	hits := []sqlite.SearchHit{}
	seen := make(map[string]bool, limit)
	for len(hits) < limit {
		bestLeg := -1
		var bestKey float64
		for i, leg := range legs {
			if heads[i] >= len(leg.page.Hits) {
				continue
			}
			key := nodeSearchSortKey(leg.page.Hits[heads[i]])
			if bestLeg < 0 || key > bestKey {
				bestLeg = i
				bestKey = key
			}
		}
		takeDirect := false
		if directHead < len(directRows) {
			dKey := nodeSearchSortKey(directRows[directHead].hit)
			if bestLeg < 0 || dKey > bestKey {
				takeDirect = true
			}
		}
		if bestLeg < 0 && !takeDirect {
			break
		}
		var chosen sqlite.SearchHit
		if takeDirect {
			chosen = directRows[directHead].hit
			directHead++
		} else {
			chosen = legs[bestLeg].page.Hits[heads[bestLeg]]
			heads[bestLeg]++
		}
		id := searchHitStableID(chosen)
		if id != "" && seen[id] {
			continue
		}
		if id != "" {
			seen[id] = true
		}
		hits = append(hits, chosen)
	}

	next := mergedNodeSearchCursor{Nodes: []mergedNodeSearchPlace{}}
	open := false
	bodySearched, atProvider, asked := !unsearched, true, 0
	var revisions []string
	for i, leg := range legs {
		place := leg.place
		if leg.asked {
			asked++
			bodySearched = bodySearched && leg.page.BodySearch.BodySearched
			atProvider = atProvider && leg.page.BodySearch.AtProvider
			revisions = append(revisions, leg.nodeID+"="+leg.page.Revision)
			if heads[i] >= len(leg.page.Hits) {
				if leg.page.NextCursor == nil {
					place = mergedNodeSearchPlace{NodeID: leg.nodeID, Done: true}
				} else {
					place = mergedNodeSearchPlace{NodeID: leg.nodeID, After: *leg.page.NextCursor}
				}
			} else {
				place.Skip = heads[i]
			}
		}
		open = open || !place.Done
		next.Nodes = append(next.Nodes, place)
	}
	if directHead < len(directRows) {
		remaining := make([]mergedDirectHit, 0, len(directRows)-directHead)
		for _, row := range directRows[directHead:] {
			remaining = append(remaining, row.owner)
		}
		next.Direct = remaining
		open = true
	}

	accountIDs := search.IDs(nodeAccounts)
	for _, a := range directAccounts {
		if !slices.Contains(accountIDs, a.AccountID) {
			accountIDs = append(accountIDs, a.AccountID)
		}
	}
	sort.Strings(accountIDs)

	body := search.BodySearch{
		StartsChain:              startsChain,
		AccountIDs:               accountIDs,
		PartialHistoryAccountIDs: partialIDs,
		TruncatedAccountIDs:      truncatedIDs,
		DirectSearchedAccountIDs: searchedIDs,
	}
	if len(nodeAccounts) == 0 {
		body.BodySearched = len(partialIDs) == 0 && len(truncatedIDs) == 0 && len(searchedIDs) > 0
		body.AtProvider = true
	} else {
		body.BodySearched = bodySearched && asked > 0
		body.AtProvider = atProvider && asked > 0
	}

	page := search.Page{Hits: hits, Revision: "0", BodySearch: body}
	switch len(revisions) {
	case 0:
	case 1:
		page.Revision = legs[slices.IndexFunc(legs, func(l *nodeSearchLeg) bool { return l.asked })].page.Revision
	default:
		page.Revision = strings.Join(revisions, ",")
	}
	if open {
		encoded := encodeMergedNodeSearchCursor(next)
		page.NextCursor = &encoded
	}
	return page, nil
}

type directHitRow struct {
	owner mergedDirectHit
	hit   sqlite.SearchHit
}

func searchHitStableID(h sqlite.SearchHit) string {
	if h.Message != nil {
		return h.Message.StableID
	}
	if h.Conversation != nil {
		return h.Conversation.StableID
	}
	return ""
}

func (c *core) directSearchAccounts(ctx context.Context, db *sqlite.DB, accounts []sqlite.DirectWindowedAccount,
	request search.Request) (rows []directHitRow, searchedIDs []string, truncatedIDs []string, partialIDs []string, err error) {
	allIDs := make([]string, len(accounts))
	for i, a := range accounts {
		allIDs[i] = a.AccountID
	}
	sort.Strings(allIDs)
	engine := c.sync.engine
	if engine == nil {
		return nil, nil, nil, allIDs, nil
	}
	now := c.nodeLaneOptions().Clock.Now()
	parsed, parseErr := sqlite.ParseSearchRequest(request.Query, request.Scope, now, time.Local)
	if parseErr != nil {
		return nil, nil, nil, allIDs, nil
	}
	type result struct {
		accountID  string
		messageIDs []string
		complete   bool
		truncated  bool
		partial    bool
		err        error
	}
	results := make([]result, len(accounts))
	scopedMailboxes := len(request.Scope.MailboxIDs) > 0
	var wg sync.WaitGroup
	for i, acc := range accounts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			outcome, callErr := engine.SearchDirect(ctx, acc.AccountID, acc.Folders, parsed, scopedMailboxes, request.Limit)
			results[i] = result{
				accountID:  acc.AccountID,
				messageIDs: outcome.MessageIDs,
				complete:   outcome.Complete,
				truncated:  outcome.Truncated,
				partial:    outcome.Partial,
				err:        callErr,
			}
		}()
	}
	wg.Wait()
	var ordered []mergedDirectHit
	var allMessageIDs []string
	for _, r := range results {
		if r.err != nil {
			if ctx.Err() != nil {
				return nil, nil, nil, nil, ctx.Err()
			}
			partialIDs = append(partialIDs, r.accountID)
			continue
		}
		switch {
		case r.partial:
			partialIDs = append(partialIDs, r.accountID)
		case r.truncated:
			truncatedIDs = append(truncatedIDs, r.accountID)
		case r.complete:
			searchedIDs = append(searchedIDs, r.accountID)
		default:
			partialIDs = append(partialIDs, r.accountID)
		}
		for _, id := range r.messageIDs {
			ordered = append(ordered, mergedDirectHit{AccountID: r.accountID, MessageID: id})
			allMessageIDs = append(allMessageIDs, id)
		}
	}
	sort.Strings(searchedIDs)
	sort.Strings(truncatedIDs)
	sort.Strings(partialIDs)
	if len(allMessageIDs) == 0 {
		return nil, searchedIDs, truncatedIDs, partialIDs, nil
	}
	// Re-verify downloaded hits against the local parsed query (exact timezone date bounds, FTS, Trash exclusion)
	// so server-side approximations never leak non-matching results.
	uniqueIDs := slices.Clone(allMessageIDs)
	slices.Sort(uniqueIDs)
	uniqueIDs = slices.Compact(uniqueIDs)
	matchedSet, filterErr := db.FilterSearchMessageIDs(ctx, parsed, request.Scope, uniqueIDs)
	if filterErr != nil {
		if ctx.Err() != nil {
			return nil, nil, nil, nil, ctx.Err()
		}
		return nil, nil, nil, nil, filterErr
	}
	var verified []mergedDirectHit
	for _, item := range ordered {
		if matchedSet[item.MessageID] {
			verified = append(verified, item)
		}
	}
	rows, err = directHitsFromOwners(ctx, db, verified, request)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	return rows, searchedIDs, truncatedIDs, partialIDs, nil
}

func directHitsFromOwners(ctx context.Context, db *sqlite.DB, owners []mergedDirectHit, request search.Request) ([]directHitRow, error) {
	if len(owners) == 0 {
		return nil, nil
	}
	ids := make([]string, len(owners))
	for i, item := range owners {
		ids[i] = item.MessageID
	}
	slices.Sort(ids)
	summariesList, err := db.MessageSummaries(ctx, slices.Compact(ids))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	summaries := make(map[string]store.MessageSummary, len(summariesList))
	for _, s := range summariesList {
		summaries[s.ID] = s
	}
	seenStable := map[string]bool{}
	rows := make([]directHitRow, 0, len(owners))
	for _, item := range owners {
		summary, ok := summaries[item.MessageID]
		if !ok {
			continue
		}
		hit := search.Hit(summary, item.AccountID, request.Mode, request.Scope.MailboxIDs, false)
		stableID := searchHitStableID(hit)
		if stableID != "" && seenStable[stableID] {
			continue
		}
		if stableID != "" {
			seenStable[stableID] = true
		}
		rows = append(rows, directHitRow{owner: item, hit: hit})
	}
	sort.SliceStable(rows, func(i, j int) bool {
		return nodeSearchSortKey(rows[i].hit) > nodeSearchSortKey(rows[j].hit)
	})
	return rows, nil
}

// nodeSearchSearch is a search over sess's Node: its client, its mirror for db and its hosted.v1 cache.
func (c *core) nodeSearchSearch(db *sqlite.DB, sess *session.Session) search.Search {
	clock := c.nodeLaneOptions().Clock
	client := mirror.NewClient(sess)
	state := c.nodeSearchState()
	nodeID := sess.NodeID().String()
	c.keepNodeFeatures(db, nodeID, client) // submit_schedule_mail.go
	return search.Search{Store: db, Node: client, Mirror: state.mirrorFor(db, nodeID, client, clock),
		AtProvider: func(ctx context.Context) bool { return state.atProvider(ctx, nodeID, client, clock) }}
}

// A search's Node phase over every Node (#76; NodeSearch without nodeAccountID): one search v2 chain per Node whose
// accounts are in scope, on the lane of the running client whose config names it, merged into one page. The schema's
// NodeSearch comment is the contract; mergedNodeSearchCursor is what nextCursor carries.

// mergedNodeSearchCursorPrefix starts every merged cursor (version 1).
const mergedNodeSearchCursorPrefix = "m1."

// mergedNodeSearchCursor is each Node's place in the merged chain: the Node cursor of the page it is on (After, ""
// for its first), how many of that page's rows were already shown (Skip), and whether its chain ended (Done). A Node
// the cursor doesn't name joined after the chain started: it is done until the next search.
type mergedNodeSearchCursor struct {
	Nodes  []mergedNodeSearchPlace `json:"n"`
	Direct []mergedDirectHit       `json:"di,omitempty"`
}

type mergedDirectHit struct {
	AccountID string `json:"a"`
	MessageID string `json:"m"`
}

type mergedNodeSearchPlace struct {
	NodeID string `json:"id"`
	After  string `json:"a,omitempty"`
	Skip   int    `json:"s,omitempty"`
	Done   bool   `json:"d,omitempty"`
}

func encodeMergedNodeSearchCursor(cursor mergedNodeSearchCursor) string {
	raw, _ := json.Marshal(cursor)
	return mergedNodeSearchCursorPrefix + base64.RawURLEncoding.EncodeToString(raw)
}

// decodeMergedNodeSearchCursor reads a merged cursor; false when text isn't one (the chain then starts again).
func decodeMergedNodeSearchCursor(text string) (mergedNodeSearchCursor, bool) {
	encoded, ok := strings.CutPrefix(text, mergedNodeSearchCursorPrefix)
	if !ok {
		return mergedNodeSearchCursor{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return mergedNodeSearchCursor{}, false
	}
	var cursor mergedNodeSearchCursor
	if err := json.Unmarshal(raw, &cursor); err != nil {
		return mergedNodeSearchCursor{}, false
	}
	for _, place := range cursor.Nodes {
		if place.NodeID == "" || place.Skip < 0 {
			return mergedNodeSearchCursor{}, false
		}
	}
	for _, hit := range cursor.Direct {
		if hit.AccountID == "" || hit.MessageID == "" {
			return mergedNodeSearchCursor{}, false
		}
	}
	return cursor, true
}

// nodeSearchLeg is one Node's part of a merged search: its accounts in scope and the client's Node account.
type nodeSearchLeg struct {
	nodeID, nodeAccount string
	accounts            []search.Account
	place               mergedNodeSearchPlace
	page                search.Page
	asked               bool
}

// nodeSearchLegs groups accounts by the running clients' Nodes, in the clients' order (NodeClientStart's configs).
// unsearched: an account in scope whose Node no client here serves.
func (c *core) nodeSearchLegs(accounts []search.Account) (legs []*nodeSearchLeg, unsearched bool) {
	seen := map[string]bool{}
	if n := c.existingNodeClients(); n != nil {
		for _, st := range n.list() {
			config, ok := st.client.Config()
			nodeID := strings.ToLower(config.NodeID)
			if !ok || nodeID == "" || config.NodeAccountID == "" || seen[nodeID] {
				continue
			}
			seen[nodeID] = true
			if on := search.OnNode(accounts, nodeID); len(on) > 0 {
				legs = append(legs, &nodeSearchLeg{nodeID: nodeID, nodeAccount: config.NodeAccountID, accounts: on})
			}
		}
	}
	for _, account := range accounts {
		if !seen[strings.ToLower(account.NodeID)] {
			unsearched = true
		}
	}
	return legs, unsearched
}

// nodeSearchSortKey is a row's merge key: its message's sent time or its conversation's latest activity (none: the
// oldest).
func nodeSearchSortKey(hit sqlite.SearchHit) float64 {
	var at *float64
	switch {
	case hit.Message != nil:
		at = hit.Message.SentAt
	case hit.Conversation != nil:
		at = hit.Conversation.LatestActivity
	}
	if at == nil {
		return math.Inf(-1)
	}
	return *at
}

func (c *core) mergedNodeSearch(ctx context.Context, db *sqlite.DB, all []search.Account, request search.Request) (search.Page, error) {
	legs, unsearched := c.nodeSearchLegs(all)
	accountIDs := search.IDs(all)
	startsChain := request.Cursor == nil
	if !startsChain {
		cursor, ok := decodeMergedNodeSearchCursor(*request.Cursor)
		if !ok {
			startsChain = true // not a merged cursor: the chain starts again
		} else {
			places := map[string]mergedNodeSearchPlace{}
			for _, place := range cursor.Nodes {
				places[strings.ToLower(place.NodeID)] = place
			}
			for _, leg := range legs {
				place, named := places[leg.nodeID]
				if !named {
					place.Done = true // joined after the chain started
				}
				place.NodeID = leg.nodeID
				leg.place = place
			}
		}
	}
	if startsChain {
		for _, leg := range legs {
			leg.place = mergedNodeSearchPlace{NodeID: leg.nodeID}
		}
	}
	if err := c.askNodeSearchLegs(ctx, db, legs, request, startsChain); err != nil {
		return search.Page{}, err
	}
	if !startsChain {
		for _, leg := range legs {
			if leg.asked && leg.page.BodySearch.StartsChain {
				// A Node restarted its chain (stale_cursor): every Node's starts again, once.
				startsChain = true
				for _, leg := range legs {
					leg.place = mergedNodeSearchPlace{NodeID: leg.nodeID}
				}
				if err := c.askNodeSearchLegs(ctx, db, legs, request, true); err != nil {
					return search.Page{}, err
				}
				break
			}
		}
	}

	// The k-way merge: each Node's rows in its own order, the newest head first (a tie: the earlier Node).
	limit := min(max(request.Limit, 1), 100)
	heads := make([]int, len(legs))
	for i, leg := range legs {
		heads[i] = min(leg.place.Skip, len(leg.page.Hits))
		if !leg.asked {
			heads[i] = len(leg.page.Hits)
		}
	}
	hits := []sqlite.SearchHit{}
	for len(hits) < limit {
		best := -1
		for i, leg := range legs {
			if heads[i] >= len(leg.page.Hits) {
				continue
			}
			if best < 0 || nodeSearchSortKey(leg.page.Hits[heads[i]]) > nodeSearchSortKey(legs[best].page.Hits[heads[best]]) {
				best = i
			}
		}
		if best < 0 {
			break
		}
		hits = append(hits, legs[best].page.Hits[heads[best]])
		heads[best]++
	}

	next := mergedNodeSearchCursor{Nodes: []mergedNodeSearchPlace{}}
	open := false
	bodySearched, atProvider, asked := !unsearched, true, 0
	var revisions []string
	for i, leg := range legs {
		place := leg.place
		if leg.asked {
			asked++
			bodySearched = bodySearched && leg.page.BodySearch.BodySearched
			atProvider = atProvider && leg.page.BodySearch.AtProvider
			revisions = append(revisions, leg.nodeID+"="+leg.page.Revision)
			if heads[i] >= len(leg.page.Hits) {
				// Its page is shown: on to its next one, or its chain ended.
				if leg.page.NextCursor == nil {
					place = mergedNodeSearchPlace{NodeID: leg.nodeID, Done: true}
				} else {
					place = mergedNodeSearchPlace{NodeID: leg.nodeID, After: *leg.page.NextCursor}
				}
			} else {
				place.Skip = heads[i]
			}
		}
		open = open || !place.Done
		next.Nodes = append(next.Nodes, place)
	}
	page := search.Page{Hits: hits, Revision: "0", BodySearch: search.BodySearch{BodySearched: bodySearched && asked > 0,
		StartsChain: startsChain, AccountIDs: accountIDs, AtProvider: atProvider && asked > 0}}
	switch len(revisions) {
	case 0:
	case 1:
		page.Revision = legs[slices.IndexFunc(legs, func(l *nodeSearchLeg) bool { return l.asked })].page.Revision
	default:
		page.Revision = strings.Join(revisions, ",")
	}
	if open {
		cursor := encodeMergedNodeSearchCursor(next)
		page.NextCursor = &cursor
	}
	return page, nil
}

// askNodeSearchLegs asks every leg whose chain is open for its page, in parallel. A Node or session failure is that
// Node's last page (search.LastPage, its chain done); only cancellation and the store fail the merged page.
func (c *core) askNodeSearchLegs(ctx context.Context, db *sqlite.DB, legs []*nodeSearchLeg, request search.Request, first bool) error {
	var wg sync.WaitGroup
	errs := make([]error, len(legs))
	for i, leg := range legs {
		leg.asked, leg.page = false, search.Page{}
		if leg.place.Done {
			continue
		}
		leg.asked = true
		legRequest := request
		if first && leg.place.After == "" {
			legRequest.Cursor = nil
		} else {
			// Later pages always carry a cursor ("" is the Node's first page again), so StartsChain is a restart only.
			after := leg.place.After
			legRequest.Cursor = &after
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			sess, err := c.nodeSession(ctx, leg.nodeAccount)
			if err != nil {
				if ctx.Err() != nil {
					errs[i] = ctx.Err()
					return
				}
				leg.page = search.LastPage(search.IDs(leg.accounts), false, legRequest.Cursor == nil, false)
				return
			}
			leg.page, errs[i] = c.nodeSearchSearch(db, sess).Page(ctx, leg.accounts, legRequest)
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

func init() {
	registerRead(readSpec{
		Kind:        api.NodeSearchAccountsKind,
		Uncancelled: always,
		Has:         func(r api.Request) bool { return r.NodeSearchAccounts != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			scope := sqliteNormalizedScope(r.NodeSearchAccounts.Scope)
			accounts, err := search.Accounts(ctx, db, scope)
			if err != nil {
				return api.Result{}, err
			}
			ids := search.IDs(accounts)
			direct, err := db.DirectWindowedSearchAccounts(ctx, scope)
			if err != nil {
				return api.Result{}, err
			}
			var directIDs []string
			for _, acc := range direct {
				directIDs = append(directIDs, acc.AccountID)
				if !slices.Contains(ids, acc.AccountID) {
					ids = append(ids, acc.AccountID)
				}
			}
			sort.Strings(directIDs)
			res := &api.NodeSearchAccountsResult{AccountIDs: nonNil(ids)}
			if len(directIDs) > 0 {
				res.DirectWindowedAccountIDs = directIDs
			}
			return api.Result{NodeSearchAccountsResult: res}, nil
		},
	})
	registerSubmit(submitSpec{Kind: api.NodeSearchKind, Has: func(r api.Request) bool { return r.NodeSearch != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			if refused := c.nodeLaneGate(submitted); refused != nil {
				return *refused
			}
			return c.nodeSearch(ctx, *request.NodeSearch)
		},
	})
	registerBounds("nodeSearch", func(r api.Request, b *bounds) {
		if s := r.NodeSearch; s != nil {
			b.optionalText("nodeAccountID", s.NodeAccountID, api.NodeSearchNodeAccountIDMinLength, api.NodeSearchNodeAccountIDMaxLength)
			b.atMost("query", s.Query, api.NodeSearchQueryMaxLength)
			searchScopeBounds(b, "scope", s.Scope)
			b.number("limit", s.Limit, api.NodeSearchLimitMinimum, api.NodeSearchLimitMaximum)
			b.optionalText("cursor", s.Cursor, 0, api.NodeSearchCursorMaxLength)
		}
	})
	registerBounds("nodeSearchAccounts", func(r api.Request, b *bounds) {
		if s := r.NodeSearchAccounts; s != nil {
			searchScopeBounds(b, "scope", s.Scope)
		}
	})
}

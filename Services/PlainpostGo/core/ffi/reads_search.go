package ffi

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/policy/reminderdate"
	"github.com/allhappy-labs/plainpost/services/core/policy/searchquery"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The search requests (Spec A phase 5, plan decisions 1–3 and 9; P5-S1): Search, SearchSuggestions,
// SearchIndexState and KnowledgeSearch read the store (on a reader or a writer, call or submit; a submit stops when the
// host cancels it, and a writer's ResetStore cancels it first, P5-r0a); ParseSearchQuery and ParseReminderDate are
// pure; RepairSearch runs the writer's repair pass. A search the engine refuses answers search_failed with its
// searchError (MailSearchError's wire shape).

func init() {
	registerRead(readSpec{
		Kind:        api.SearchKind,
		Uncancelled: always,
		Has:         func(r api.Request) bool { return r.Search != nil },
		Validate:    func(r api.Request) error { return checkSearchZone(r.Search.TimeZone, r.Search.Now) },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			s := r.Search
			page, err := db.Search(ctx, sqlite.SearchRequest{
				Query: s.Query, Scope: engineScope(s.Scope), Mode: sqlite.SearchMode(s.Mode), Limit: int(s.Limit),
				Cursor: s.Cursor, Now: s.Now, Location: searchLocation(s.TimeZone),
				SelectedAccountID: s.SelectedAccountID, SnippetMarkerNonce: deref(s.SnippetMarkerNonce),
			})
			if err != nil {
				return api.Result{}, searchRefusalOf(err)
			}
			return api.Result{SearchResult: searchResult(page)}, nil
		},
	})
	registerRead(readSpec{
		Kind:        api.SearchSuggestionsKind,
		Uncancelled: always,
		Has:         func(r api.Request) bool { return r.SearchSuggestions != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			s := r.SearchSuggestions
			request := sqlite.SuggestionRequest{Query: s.Query, Scope: engineScope(s.Scope),
				RecentQueries: s.RecentQueries, SelectedAccountID: s.SelectedAccountID}
			if a := s.ActiveRange; a != nil {
				request.ActiveRange = &searchquery.TextRange{Location: int(a.Location), Length: int(a.Length)}
			}
			sections, err := db.SearchSuggestions(ctx, request)
			if err != nil {
				return api.Result{}, searchRefusalOf(err)
			}
			out := make([]api.SearchSuggestionSection, len(sections))
			for i, section := range sections {
				items := make([]api.SearchSuggestionItem, len(section.Items))
				for j, item := range section.Items {
					items[j] = api.SearchSuggestionItem{ID: item.ID, Title: item.Title, Detail: item.Detail,
						Insertion: item.Insertion, ReplacementRange: apiRangePointer(item.ReplacementRange)}
				}
				out[i] = api.SearchSuggestionSection{Kind: api.SearchSuggestionSectionKind(section.Kind), Items: items}
			}
			return api.Result{SearchSuggestionsResult: &api.SearchSuggestionsResult{Sections: out}}, nil
		},
	})
	registerRead(readSpec{
		Kind:        api.SearchIndexStateKind,
		Uncancelled: always,
		Has:         func(r api.Request) bool { return r.SearchIndexState != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			state, err := db.SearchIndexStateOf(ctx, r.SearchIndexState.SelectedAccountID)
			if err != nil {
				return api.Result{}, err
			}
			return api.Result{SearchIndexStateResult: &api.SearchIndexStateResult{
				State: api.SearchIndexStateResultState(state)}}, nil
		},
	})
	registerRead(readSpec{
		Kind:        api.KnowledgeSearchKind,
		Uncancelled: always,
		Has:         func(r api.Request) bool { return r.KnowledgeSearch != nil },
		Validate: func(r api.Request) error {
			if (r.KnowledgeSearch.Ranked == nil) == (r.KnowledgeSearch.Phrase == nil) {
				return errors.New("KnowledgeSearch takes exactly one of ranked and phrase")
			}
			return nil
		},
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			if p := r.KnowledgeSearch.Phrase; p != nil {
				ids, err := db.PhraseSearch(ctx, p.Text, int(p.Limit))
				if err != nil {
					return api.Result{}, searchRefusalOf(err)
				}
				return api.Result{KnowledgeSearchResult: &api.KnowledgeSearchResult{MessageIDs: nonNil(ids)}}, nil
			}
			k := r.KnowledgeSearch.Ranked
			query := sqlite.KnowledgeQuery{
				Text: k.Text, Scope: string(k.Scope), ActiveConversationKey: k.ActiveConversationKey,
				AccountID: k.AccountID, Limit: int(k.Limit),
				Filter: sqlite.KnowledgeFilter{UnreadOnly: k.Filter.UnreadOnly, Mailbox: string(k.Filter.Mailbox),
					SenderContains: k.Filter.SenderContains, SentAfter: k.Filter.SentAfter,
					SentBefore: k.Filter.SentBefore, Categories: k.Filter.Categories},
			}
			// Issue 91: excerpts of the bodies, and a byte budget whose rest the caller reads by ID.
			if k.BodyExcerptBytes != nil {
				query.BodyExcerptBytes = int(*k.BodyExcerptBytes)
			}
			if k.MaxBytes != nil {
				query.Budget = sqlite.PageBudget{MaxBytes: *k.MaxBytes}
			}
			candidates, more, err := db.KnowledgeSearchPage(ctx, query)
			if err != nil {
				return api.Result{}, searchRefusalOf(err)
			}
			out := make([]api.KnowledgeCandidate, len(candidates))
			for i, c := range candidates {
				out[i] = api.KnowledgeCandidate{MessageID: c.MessageID, LexicalRank: int64(c.LexicalRank),
					LexicalScore: c.LexicalScore, Snippet: c.Snippet, Message: messageSummary(c.Message)}
				if query.BodyExcerptBytes > 0 && c.BodyTruncated {
					truncated := true
					out[i].BodyTruncated = &truncated
				}
			}
			return api.Result{KnowledgeSearchResult: &api.KnowledgeSearchResult{Candidates: out, MoreMessageIDs: more}}, nil
		},
	})
	registerRead(readSpec{
		Kind: api.ParseSearchQueryKind,
		Has:  func(r api.Request) bool { return r.ParseSearchQuery != nil },
		Validate: func(r api.Request) error {
			return checkSearchZone(r.ParseSearchQuery.TimeZone, r.ParseSearchQuery.Now)
		},
		Direct: func(_ *core, _ context.Context, r api.Request, _ bool) api.ResponseEnvelope {
			return okResponse(api.Result{ParseSearchQueryResult: parseSearchQuery(*r.ParseSearchQuery)})
		},
	})
	registerRead(readSpec{
		Kind: api.SearchRefinementsKind,
		Has:  func(r api.Request) bool { return r.SearchRefinements != nil },
		Validate: func(r api.Request) error {
			return checkSearchZone(r.SearchRefinements.TimeZone, r.SearchRefinements.Now)
		},
		Direct: func(_ *core, _ context.Context, r api.Request, _ bool) api.ResponseEnvelope {
			return okResponse(api.Result{SearchRefinementsResult: searchRefinements(*r.SearchRefinements)})
		},
	})
	registerRead(readSpec{
		Kind: api.ParseReminderDateKind,
		Has:  func(r api.Request) bool { return r.ParseReminderDate != nil },
		Validate: func(r api.Request) error {
			return checkSearchZone(r.ParseReminderDate.TimeZone, r.ParseReminderDate.Now)
		},
		Direct: func(_ *core, _ context.Context, r api.Request, _ bool) api.ResponseEnvelope {
			p := r.ParseReminderDate
			loc := searchLocation(p.TimeZone)
			parsed := reminderdate.Parse(p.Text, timeFromSeconds(p.Now).In(loc), reminderdate.Options{
				Location: loc, MonthFirst: p.MonthFirst, TwentyFourHourClock: p.TwentyFourHourClock})
			result := &api.ParseReminderDateResult{Outcome: api.ParseReminderDateResultOutcome(parsed.Kind)}
			if parsed.Kind == reminderdate.Date {
				seconds := float64(parsed.Date.Unix()) + float64(parsed.Date.Nanosecond())/1e9
				result.Date = &seconds
			}
			return okResponse(api.Result{ParseReminderDateResult: result})
		},
	})
	registerRead(readSpec{
		Kind:   api.RepairSearchKind,
		Has:    func(r api.Request) bool { return r.RepairSearch != nil },
		Direct: (*core).repairSearch,
	})
}

// searchLocations caches the zones the requests name (a lookup reads the zone database).
var searchLocations sync.Map // string → *time.Location

// loadSearchLocation is the IANA zone name names, from the cache when it was read before. The process's "Local"
// isn't one: the core never reads its own zone for grammar.
func loadSearchLocation(name string) (*time.Location, error) {
	if loc, ok := searchLocations.Load(name); ok {
		return loc.(*time.Location), nil
	}
	if name == "Local" {
		return nil, errors.New("timeZone must name an IANA zone")
	}
	loc, err := loadZone(name)
	if err != nil {
		return nil, fmt.Errorf("timeZone %q is not a known zone", name)
	}
	searchLocations.Store(name, loc)
	return loc, nil
}

// searchLocation is a zone checkSearchZone accepted.
func searchLocation(name string) *time.Location {
	loc, err := loadSearchLocation(name)
	if err != nil {
		return time.UTC // unreachable after checkSearchZone
	}
	return loc
}

// checkSearchZone refuses a zone that isn't an IANA name and a now that isn't a finite instant.
func checkSearchZone(name string, now float64) error {
	if _, err := loadSearchLocation(name); err != nil {
		return err
	}
	if math.IsNaN(now) || math.IsInf(now, 0) || math.Abs(now) > 1e14 {
		return fmt.Errorf("now %v is not a time", now)
	}
	return nil
}

func timeFromSeconds(seconds float64) time.Time {
	whole := math.Floor(seconds)
	return time.Unix(int64(whole), int64(math.Round((seconds-whole)*1e9))).UTC()
}

func secondsOf(t time.Time) float64 { return float64(t.Unix()) + float64(t.Nanosecond())/1e9 }

func engineScope(s api.SearchScope) sqlite.SearchScope {
	return sqlite.SearchScope{AccountIDs: s.AccountIDs, MailboxIDs: s.MailboxIDs}
}

func apiScope(s sqlite.SearchScope) api.SearchScope {
	return api.SearchScope{AccountIDs: nonNil(s.AccountIDs), MailboxIDs: nonNil(s.MailboxIDs)}
}

func apiRange(r searchquery.TextRange) api.SearchTextRange {
	return api.SearchTextRange{Location: int64(r.Location), Length: int64(r.Length)}
}

func apiRangePointer(r *searchquery.TextRange) *api.SearchTextRange {
	if r == nil {
		return nil
	}
	out := apiRange(*r)
	return &out
}

// searchRefusal is a search error the core answers as search_failed (readErrorResponse finds it).
type searchRefusal struct{ err *searchquery.Error }

func (r searchRefusal) Error() string {
	if r.err.Code == searchquery.CodeUnavailable && r.err.Reason != "" {
		return string(r.err.Code) + ": " + r.err.Reason
	}
	return r.err.Error()
}

func (r searchRefusal) response() api.ResponseEnvelope {
	response := errorResponse(api.CoreErrorCodeSearchFailed, r.Error())
	response.Error.SearchError = apiSearchError(r.err)
	return response
}

// searchRefusalOf wraps the engine's search errors; anything else (a cancelled context, the store) passes through.
func searchRefusalOf(err error) error {
	var searchErr *searchquery.Error
	if errors.As(err, &searchErr) {
		return searchRefusal{err: searchErr}
	}
	return err
}

// apiSearchError is MailSearchError's wire shape: each code with its own members.
func apiSearchError(e *searchquery.Error) *api.SearchError {
	out := &api.SearchError{Code: api.SearchErrorCode(e.Code)}
	switch e.Code {
	case searchquery.CodeInvalidQuery:
		reason := e.Reason
		out.Reason = &reason
		out.Range = apiRangePointer(e.Range)
	case searchquery.CodeUnsupportedField:
		name := e.Name
		out.Name = &name
		out.Range = apiRangePointer(e.Range)
	case searchquery.CodeUnsupportedValue:
		field := e.Field
		out.Field = &field
		out.Range = apiRangePointer(e.Range)
	case searchquery.CodeRequestTooLarge:
		maximum := int64(e.Maximum)
		out.Maximum = &maximum
	}
	return out
}

func apiParsedQuery(p searchquery.ParsedQuery) api.ParsedSearchQuery {
	tokens := make([]api.SearchToken, len(p.Tokens))
	for i, t := range p.Tokens {
		tokens[i] = api.SearchToken{Kind: api.SearchTokenKind(t.Kind), Text: t.Text, Range: apiRange(t.Range)}
	}
	return api.ParsedSearchQuery{Expression: apiExpression(p.Expression), Tokens: tokens, CanonicalQuery: p.CanonicalQuery}
}

// apiExpression is the expression tree on the wire (searchExpression).
func apiExpression(e searchquery.Expression) api.SearchExpression {
	text := func(value string) *string { return &value }
	switch e.Kind {
	case searchquery.KindTerm:
		prefix := e.Prefix
		return api.SearchExpression{Type: api.SearchExpressionTypeTerm, Text: text(e.Text), Prefix: &prefix}
	case searchquery.KindPhrase:
		return api.SearchExpression{Type: api.SearchExpressionTypePhrase, Text: text(e.Text)}
	case searchquery.KindField:
		field := api.SearchExpressionField(e.Field)
		return api.SearchExpression{Type: api.SearchExpressionTypeField, Field: &field,
			Children: []api.SearchExpression{apiExpression(e.Children[0])}}
	case searchquery.KindContent:
		content := api.SearchExpressionContent(e.Content)
		return api.SearchExpression{Type: api.SearchExpressionTypeContent, Content: &content}
	case searchquery.KindState:
		state := api.SearchExpressionState(e.State)
		return api.SearchExpression{Type: api.SearchExpressionTypeState, State: &state}
	case searchquery.KindLocation:
		location := api.SearchExpressionLocation(e.Location)
		return api.SearchExpression{Type: api.SearchExpressionTypeLocation, Location: &location}
	case searchquery.KindDate:
		out := api.SearchExpression{Type: api.SearchExpressionTypeDate}
		if lower := e.Interval.Lower; lower != nil {
			seconds := secondsOf(*lower)
			out.LowerBound = &seconds
		}
		if upper := e.Interval.Upper; upper != nil {
			seconds := secondsOf(*upper)
			out.UpperBound = &seconds
		}
		return out
	case searchquery.KindAll, searchquery.KindAny, searchquery.KindNot:
		kind := map[searchquery.Kind]api.SearchExpressionType{searchquery.KindAll: api.SearchExpressionTypeAll,
			searchquery.KindAny: api.SearchExpressionTypeAny, searchquery.KindNot: api.SearchExpressionTypeNot}[e.Kind]
		children := make([]api.SearchExpression, len(e.Children))
		for i, child := range e.Children {
			children[i] = apiExpression(child)
		}
		return api.SearchExpression{Type: kind, Children: children}
	}
	return api.SearchExpression{Type: api.SearchExpressionTypeMatchAll}
}

func apiSnippet(s sqlite.Snippet) api.SearchSnippet {
	highlights := make([]api.SearchTextRange, len(s.Highlights))
	for i, h := range s.Highlights {
		highlights[i] = apiRange(h)
	}
	return api.SearchSnippet{Text: s.Text, Highlights: highlights}
}

func apiSnippetPointer(s *sqlite.Snippet) *api.SearchSnippet {
	if s == nil {
		return nil
	}
	out := apiSnippet(*s)
	return &out
}

func searchResult(page sqlite.SearchPage) *api.SearchResult {
	hits := make([]api.SearchHit, len(page.Hits))
	for i, hit := range page.Hits {
		if m := hit.Message; m != nil {
			hits[i] = api.SearchHit{MessageSearchHit: &api.MessageSearchHit{
				StableID: m.StableID, MessageID: m.MessageID, ThreadID: m.ThreadID, AccountID: m.AccountID,
				Sender: m.Sender, SenderDisplayName: m.SenderDisplayName, Recipients: nonNil(m.Recipients),
				Subject: m.Subject, SentAt: m.SentAt, Snippet: apiSnippet(m.Snippet),
				SubjectSnippet: apiSnippetPointer(m.SubjectSnippet), IsUnread: m.IsUnread, IsFlagged: m.IsFlagged,
				IsDelegated: m.IsDelegated, MailboxIDs: nonNil(m.MailboxIDs), HasAttachments: m.HasAttachments,
				HasDocuments: m.HasDocuments,
			}}
			continue
		}
		c := hit.Conversation
		hits[i] = api.SearchHit{ConversationSearchHit: &api.ConversationSearchHit{
			StableID: c.StableID, ThreadID: c.ThreadID, AccountID: c.AccountID,
			BestMatchingMessageID: c.BestMatchingMessageID, Subject: c.Subject, Participants: nonNil(c.Participants),
			LatestActivity: c.LatestActivity, Snippet: apiSnippet(c.Snippet),
			SubjectSnippet: apiSnippetPointer(c.SubjectSnippet), MatchingMessageCount: int64(c.MatchingMessageCount),
			TotalMessageCount: int64(c.TotalMessageCount), ReceivedMessageCount: int64(c.ReceivedMessageCount),
			UnreadMessageCount: int64(c.UnreadMessageCount), HasAttachments: c.HasAttachments,
			HasDocuments: c.HasDocuments, BestMatchSender: c.BestMatchSender,
			BestMatchSenderDisplayName: c.BestMatchSenderDisplayName,
		}}
	}
	return &api.SearchResult{ParsedQuery: apiParsedQuery(page.Parsed), Mode: api.SearchMode(page.Mode),
		Scope: apiScope(page.Scope), Hits: hits, NextCursor: page.NextCursor, IndexRevision: page.IndexRevision}
}

// parseSearchQuery is ParseSearchQuery: the parse (request-level with a scope), and the suggestion context for a
// selection.
func parseSearchQuery(p api.ParseSearchQuery) *api.ParseSearchQueryResult {
	loc := searchLocation(p.TimeZone)
	now := timeFromSeconds(p.Now).In(loc)
	var parsed searchquery.ParsedQuery
	var err error
	if p.Scope != nil {
		parsed, err = sqlite.ParseSearchRequest(p.Query, engineScope(*p.Scope), now, loc)
	} else {
		parsed, err = searchquery.Parse(p.Query, now, loc)
	}
	result := &api.ParseSearchQueryResult{}
	var searchErr *searchquery.Error
	switch {
	case err == nil:
		out := apiParsedQuery(parsed)
		result.Parsed = &out
	case errors.As(err, &searchErr):
		result.Error = apiSearchError(searchErr)
	default:
		result.Error = &api.SearchError{Code: api.SearchErrorCodeSEARCHUNAVAILABLE}
	}
	if s := p.Selection; s != nil {
		context, ok := searchquery.SuggestionContextFor(p.Query, searchquery.TextRange{Location: int(s.Location),
			Length: int(s.Length)})
		if ok {
			out := &api.SearchSuggestionContext{ReplacementRange: apiRange(context.ReplacementRange)}
			if context.CanonicalField != "" {
				field := context.CanonicalField
				out.CanonicalField = &field
			}
			result.SuggestionContext = out
		}
	}
	return result
}

// searchRefinements is SearchRefinements: the chips above a result list, each with the search it leads to
// (core/policy/searchquery refinements.go).
func searchRefinements(r api.SearchRefinements) *api.SearchRefinementsResult {
	loc := searchLocation(r.TimeZone)
	in := searchquery.RefinementInput{Query: r.Query, HasResults: r.HasResults, Now: timeFromSeconds(r.Now).In(loc), Loc: loc,
		Scope: searchquery.RefinementScope{AccountIDs: r.Scope.AccountIDs, MailboxIDs: r.Scope.MailboxIDs}}
	for _, a := range r.Accounts {
		in.Accounts = append(in.Accounts, searchquery.RefinementAccount{ID: a.AccountID, DisplayName: a.DisplayName})
	}
	for _, s := range r.Senders {
		in.Senders = append(in.Senders, searchquery.RefinementSender{Name: s.Name, Address: s.Address})
	}
	target := func(t searchquery.RefinementTarget) api.SearchRefinementTarget {
		return api.SearchRefinementTarget{Query: t.Query, Scope: api.SearchScope{AccountIDs: nonNil(t.Scope.AccountIDs),
			MailboxIDs: nonNil(t.Scope.MailboxIDs)}}
	}
	out := &api.SearchRefinementsResult{Refinements: []api.SearchRefinement{}}
	for _, refinement := range searchquery.Refinements(in) {
		chip := api.SearchRefinement{RefinementKind: api.SearchRefinementRefinementKind(refinement.Kind), Title: refinement.Title,
			Options: []api.SearchRefinementOption{}}
		if refinement.Target != nil {
			t := target(*refinement.Target)
			chip.Target = &t
		}
		for _, option := range refinement.Options {
			chip.Options = append(chip.Options, api.SearchRefinementOption{Title: option.Title, Target: target(option.Target)})
		}
		out.Refinements = append(out.Refinements, chip)
	}
	return out
}

// The repair pass on a writer (plan decision 9). A pass runs on its own goroutine, one at a time per core, holding
// the store a batch at a time (useStore), so a ResetStore waits for at most one batch; it stops when the core closes
// or the store it started on is swapped out (the new file has its marker). RepairSearch waits for it.

// searchRepairs are the running passes, by core.
var searchRepairs sync.Map // *core → *searchRepairRun

type searchRepairRun struct {
	done     chan struct{}
	progress sqlite.SearchRepairProgress
	err      error
}

// startSearchRepair starts the pass on the writer's store db when its marker is absent, and returns the running
// pass (nil when there is nothing to repair). The caller holds the store (swap), and is Open or a request that
// entered the core, so the pass's inflight count can't start at zero under a Close.
func (c *core) startSearchRepair(db *sqlite.DB) *searchRepairRun {
	if existing, ok := searchRepairs.Load(c); ok {
		return existing.(*searchRepairRun)
	}
	pending, err := db.SearchRepairPending(c.ctx)
	if err != nil {
		c.log(api.LogEventLevelWarning, "search repair: "+err.Error(), "")
		return nil
	}
	if !pending {
		return nil
	}
	run := &searchRepairRun{done: make(chan struct{})}
	if existing, loaded := searchRepairs.LoadOrStore(c, run); loaded {
		return existing.(*searchRepairRun)
	}
	c.inflight.Add(1)
	go func() {
		defer c.inflight.Done()
		defer close(run.done)
		defer searchRepairs.CompareAndDelete(c, run)
		defer func() {
			if r := recover(); r != nil {
				c.fault("search repair", r, "")
				run.err = fmt.Errorf("panic: %v", r)
			}
		}()
		for c.ctx.Err() == nil {
			release := c.useStore()
			if c.sync.store != db {
				release()
				return
			}
			batch, err := db.RepairSearchBatch(c.ctx, sqlite.SearchRepairBatch)
			release()
			if err != nil {
				if c.ctx.Err() == nil {
					run.err = err
					c.log(api.LogEventLevelWarning, "search repair: "+err.Error(), "")
				}
				return
			}
			run.progress.Checked += batch.Checked
			run.progress.Rewritten += batch.Rewritten
			run.progress.Skipped += batch.Skipped
			for _, skipped := range batch.SkippedErrors {
				// A row the projection can't decode keeps its document; the pass goes on past it.
				c.log(api.LogEventLevelWarning, "search repair: skipped: "+skipped, "")
			}
			if batch.Done {
				run.progress.Done = true
				c.log(api.LogEventLevelInfo, fmt.Sprintf("search repair: checked %d, rewrote %d, skipped %d",
					run.progress.Checked, run.progress.Rewritten, run.progress.Skipped), "")
				return
			}
		}
	}()
	return run
}

// repairSearch is RepairSearch: submit only, on the writer; it answers once the pass ended (at once when the file
// needs none).
func (c *core) repairSearch(ctx context.Context, _ api.Request, submitted bool) api.ResponseEnvelope {
	if c.config.Role != api.CoreRoleWriter {
		return errorResponse(api.CoreErrorCodeForbidden, "RepairSearch needs the writer core")
	}
	if !submitted {
		return errorResponse(api.CoreErrorCodeUnsupportedRequest, "RepairSearch runs a pass: submit only")
	}
	release := c.useStore()
	db := c.sync.store
	var run *searchRepairRun
	if db != nil {
		run = c.startSearchRepair(db)
	}
	release()
	if db == nil {
		return errorResponse(api.CoreErrorCodeStoreUnavailable, "the core has no store open")
	}
	if run == nil {
		return okResponse(api.Result{RepairSearchResult: &api.RepairSearchResult{Done: true}})
	}
	select {
	case <-run.done:
	case <-ctx.Done():
		return errorResponse(api.CoreErrorCodeClosed, "the core closed or the host cancelled the wait")
	}
	if run.err != nil {
		return errorResponse(api.CoreErrorCodeInternal, run.err.Error())
	}
	return okResponse(api.Result{RepairSearchResult: &api.RepairSearchResult{Done: run.progress.Done,
		Checked: int64(run.progress.Checked), Rewritten: int64(run.progress.Rewritten)}})
}

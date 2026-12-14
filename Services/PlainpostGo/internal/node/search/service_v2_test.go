package search

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

var v2Now = time.Date(2026, 10, 28, 9, 0, 0, 0, time.UTC)

// v2Store is a memoryStore whose scope is mailboxes, each with the given
// body index state.
func v2Store(mailboxes []identity.LogicalMailboxID, states []postgres.SearchAccountSetting, results []mail.SearchResult, hits map[string]postgres.ProviderHit) *memoryStore {
	scope := make([]mail.SearchScopeRevision, len(mailboxes))
	for index, mailbox := range mailboxes {
		scope[index] = mail.SearchScopeRevision{LogicalMailbox: mailbox, Revision: uint64(index + 1)}
	}
	return &memoryStore{snapshot: snapshot{scope: scope}, results: results, settings: postgres.SearchSettings{Accounts: states}, providerHits: hits}
}

func v2Service(t *testing.T, store *memoryStore, fill byte) *Search {
	t.Helper()
	service, err := newService(store, searchAccount(t, fmt.Sprintf("20000000-0000-4000-8000-0000000000%02x", fill)), [32]byte{fill}, func() time.Time { return v2Now })
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func offMailbox(mailbox identity.LogicalMailboxID) postgres.SearchAccountSetting {
	return postgres.SearchAccountSetting{Logical: mailbox, Override: postgres.SearchOverrideInherit}
}

func onMailbox(mailbox identity.LogicalMailboxID) postgres.SearchAccountSetting {
	return postgres.SearchAccountSetting{Logical: mailbox, Override: postgres.SearchOverrideInherit, Effective: true, BodiesIndexed: true}
}

// unappliedMailbox is on with no applied marker for the full scope: not yet
// reconciled after a default change, or a turn-on rebuild that skipped rows.
func unappliedMailbox(mailbox identity.LogicalMailboxID) postgres.SearchAccountSetting {
	return postgres.SearchAccountSetting{Logical: mailbox, Override: postgres.SearchOverrideInherit, Effective: true}
}

// providerRefs is a provider answer naming rawIDs in mailbox.
func providerRefs(mailbox identity.LogicalMailboxID, rawIDs ...string) provider.TextSearchResult {
	result := provider.TextSearchResult{}
	for _, raw := range rawIDs {
		result.Refs = append(result.Refs, provider.ProviderMessageRef{Mailbox: provider.MailboxRef{Logical: mailbox, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: 7}, RawID: raw})
	}
	return result
}

// recordingProviders answers each mailbox from answers and counts calls.
type recordingProviders struct {
	mu       sync.Mutex
	answers  map[identity.LogicalMailboxID]provider.TextSearchResult
	failures map[identity.LogicalMailboxID]error
	block    map[identity.LogicalMailboxID]time.Duration
	calls    []identity.LogicalMailboxID
	requests []provider.TextSearch
}

func (providers *recordingProviders) search(ctx context.Context, _ identity.AccountID, logical identity.LogicalMailboxID, request provider.TextSearch) (provider.TextSearchResult, error) {
	providers.mu.Lock()
	providers.calls = append(providers.calls, logical)
	providers.requests = append(providers.requests, request)
	block, failure, answer := providers.block[logical], providers.failures[logical], providers.answers[logical]
	providers.mu.Unlock()
	if block > 0 {
		// Ignores ctx on purpose: the page must not wait for a provider
		// that never honours its deadline.
		time.Sleep(block)
	}
	if failure != nil {
		return provider.TextSearchResult{}, failure
	}
	return answer, nil
}

func (providers *recordingProviders) callCount() int {
	providers.mu.Lock()
	defer providers.mu.Unlock()
	return len(providers.calls)
}

func v2Request(query string, limit int, cursor string) RequestV2 {
	return RequestV2{Request: Request{Scope: Scope{Kind: ScopeAllCurrent}, Query: query, Limit: limit, Cursor: cursor}}
}

func TestSearchV2MergesProviderBodyHits(t *testing.T) {
	m1 := searchMailbox(t, 0x51)
	// Y matches "zebra" in a header (the index); X only in its body (the
	// provider, which also finds Y).
	y := mail.SearchResult{MessageID: "y", Rank: 0.5, ReceivedAt: v2Now.Add(-2 * time.Hour)}
	store := v2Store([]identity.LogicalMailboxID{m1}, []postgres.SearchAccountSetting{offMailbox(m1)}, []mail.SearchResult{y}, map[string]postgres.ProviderHit{
		"2": {MessageID: "x", ReceivedAt: v2Now.Add(-time.Hour)},
		"1": {MessageID: "y", ReceivedAt: y.ReceivedAt},
	})
	providers := &recordingProviders{answers: map[identity.LogicalMailboxID]provider.TextSearchResult{m1: providerRefs(m1, "2", "1")}}
	page, err := v2Service(t, store, 0x51).SearchV2(context.Background(), v2Request("zebra", 10, ""), providers.search)
	if err != nil {
		t.Fatalf("SearchV2() = %v", err)
	}
	if got := resultIDs(page.Results); len(got) != 2 || got[0] != "y" || got[1] != "x" || page.NextCursor != "" || !page.BodySearched {
		t.Fatalf("page = %v cursor %q bodySearched %t; want [y x], no cursor, bodySearched", got, page.NextCursor, page.BodySearched)
	}
	if len(providers.requests) != 1 || providers.requests[0].Query != "zebra" || providers.requests[0].Limit != providerSearchLimit || len(providers.requests[0].Mailboxes) != 0 {
		t.Fatalf("provider requests = %+v; want the query at providerSearchLimit (the searcher fills the mailboxes)", providers.requests)
	}
	if page.MaxScopeRevision != 1 {
		t.Fatalf("max scope revision = %d", page.MaxScopeRevision)
	}
}

func TestSearchV2NeverRepeatsAMessageAcrossPages(t *testing.T) {
	m1 := searchMailbox(t, 0x52)
	var results []mail.SearchResult
	for index := range 7 {
		results = append(results, mail.SearchResult{MessageID: mail.MessageID(fmt.Sprintf("index-%d", index)), Rank: 1 - float64(index)/10, ReceivedAt: v2Now.Add(-time.Duration(index) * time.Minute)})
	}
	hits := map[string]postgres.ProviderHit{}
	var raws []string
	// Three provider hits are also index hits; four are body-only.
	for index := range 7 {
		raw := fmt.Sprintf("%d", 100-index)
		raws = append(raws, raw)
		id := mail.MessageID(fmt.Sprintf("body-%d", index))
		if index < 3 {
			id = results[index].MessageID
		}
		// Two body hits share a received date: ID breaks the tie.
		hits[raw] = postgres.ProviderHit{MessageID: id, ReceivedAt: v2Now.Add(-time.Duration(index/2) * time.Hour)}
	}
	store := v2Store([]identity.LogicalMailboxID{m1}, []postgres.SearchAccountSetting{offMailbox(m1)}, results, hits)
	providers := &recordingProviders{answers: map[identity.LogicalMailboxID]provider.TextSearchResult{m1: providerRefs(m1, raws...)}}
	service := v2Service(t, store, 0x52)
	seen := map[mail.MessageID]bool{}
	var order []mail.MessageID
	cursor := ""
	for pageNumber := 0; ; pageNumber++ {
		if pageNumber > 5 {
			t.Fatal("pagination never ended")
		}
		page, err := service.SearchV2(context.Background(), v2Request("zebra", 4, cursor), providers.search)
		if err != nil {
			t.Fatalf("page %d: %v", pageNumber, err)
		}
		if !page.BodySearched || len(page.Results) > 4 || page.NextCursor != "" && len(page.Results) != 4 {
			t.Fatalf("page %d = %+v", pageNumber, page)
		}
		for _, result := range page.Results {
			if seen[result.MessageID] {
				t.Fatalf("page %d repeats %s (so far %v)", pageNumber, result.MessageID, order)
			}
			seen[result.MessageID] = true
			order = append(order, result.MessageID)
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	want := []mail.MessageID{"index-0", "index-1", "index-2", "index-3", "index-4", "index-5", "index-6", "body-3", "body-4", "body-5", "body-6"}
	if fmt.Sprint(order) != fmt.Sprint(want) {
		t.Fatalf("results = %v; want %v (index first, then provider hits newest first, ID ascending)", order, want)
	}
	// A v2 cursor is not a v1 cursor.
	page, err := service.SearchV2(context.Background(), v2Request("zebra", 4, ""), providers.search)
	if err != nil || page.NextCursor == "" {
		t.Fatalf("first page = %+v, %v", page, err)
	}
	if _, err := service.Search(context.Background(), Request{Scope: Scope{Kind: ScopeAllCurrent}, Query: "zebra", Limit: 4, Cursor: page.NextCursor}); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("v1 with a v2 cursor = %v; want ErrInvalidCursor", err)
	}
	v1, err := service.Search(context.Background(), Request{Scope: Scope{Kind: ScopeAllCurrent}, Query: "zebra", Limit: 4})
	if err != nil || v1.NextCursor == "" {
		t.Fatalf("v1 page = %+v, %v", v1, err)
	}
	if _, err := service.SearchV2(context.Background(), v2Request("zebra", 4, v1.NextCursor), providers.search); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("v2 with a v1 cursor = %v; want ErrInvalidCursor", err)
	}
	// A projection change between pages makes the cursor stale, in either
	// phase.
	store.snapshot.scope[0].Revision++
	if _, err := service.SearchV2(context.Background(), v2Request("zebra", 4, page.NextCursor), providers.search); !errors.Is(err, ErrStaleCursor) {
		t.Fatalf("v2 cursor after a revision change = %v; want ErrStaleCursor", err)
	}
}

// A phase-2 cursor carries the provider boundary, and a page that ends
// exactly where the index runs out still continues into the provider hits.
func TestSearchV2ContinuesIntoProviderHitsWhenTheIndexFillsThePage(t *testing.T) {
	m1 := searchMailbox(t, 0x53)
	results := []mail.SearchResult{
		{MessageID: "index-0", Rank: 1, ReceivedAt: v2Now},
		{MessageID: "index-1", Rank: 0.5, ReceivedAt: v2Now},
	}
	store := v2Store([]identity.LogicalMailboxID{m1}, []postgres.SearchAccountSetting{offMailbox(m1)}, results, map[string]postgres.ProviderHit{
		"9": {MessageID: "body-0", ReceivedAt: v2Now.Add(-time.Hour)},
		"8": {MessageID: "body-1", ReceivedAt: v2Now.Add(-2 * time.Hour)},
		"7": {MessageID: "body-2", ReceivedAt: v2Now.Add(-3 * time.Hour)},
	})
	providers := &recordingProviders{answers: map[identity.LogicalMailboxID]provider.TextSearchResult{m1: providerRefs(m1, "9", "8", "7")}}
	service := v2Service(t, store, 0x53)
	var order []mail.MessageID
	cursor := ""
	for range 4 {
		page, err := service.SearchV2(context.Background(), v2Request("zebra", 2, cursor), providers.search)
		if err != nil {
			t.Fatal(err)
		}
		order = append(order, resultIDs(page.Results)...)
		if cursor = page.NextCursor; cursor == "" {
			break
		}
	}
	if fmt.Sprint(order) != "[index-0 index-1 body-0 body-1 body-2]" {
		t.Fatalf("results = %v", order)
	}
}

func TestSearchV2SlowProviderGivesHeaderHitsAndBodySearchedFalse(t *testing.T) {
	m1, m2, m3 := searchMailbox(t, 0x61), searchMailbox(t, 0x62), searchMailbox(t, 0x63)
	results := []mail.SearchResult{
		{MessageID: "header-1", Rank: 0.9, ReceivedAt: v2Now},
		{MessageID: "header-2", Rank: 0.8, ReceivedAt: v2Now},
		{MessageID: "header-3", Rank: 0.7, ReceivedAt: v2Now},
	}
	store := v2Store([]identity.LogicalMailboxID{m1, m2, m3}, []postgres.SearchAccountSetting{offMailbox(m1), offMailbox(m2), offMailbox(m3)}, results, map[string]postgres.ProviderHit{
		"1": {MessageID: "body-1", ReceivedAt: v2Now.Add(-time.Hour)},
	})
	providers := &recordingProviders{
		answers: map[identity.LogicalMailboxID]provider.TextSearchResult{m1: providerRefs(m1, "1")},
		block:   map[identity.LogicalMailboxID]time.Duration{m3: 30 * time.Second},
	}
	started := time.Now()
	page, err := v2Service(t, store, 0x61).SearchV2(context.Background(), v2Request("zebra", 10, ""), providers.search)
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("SearchV2() = %v", err)
	}
	if elapsed > providerSearchTimeout+time.Second {
		t.Fatalf("page took %s; want within %s", elapsed, providerSearchTimeout+time.Second)
	}
	if got := fmt.Sprint(resultIDs(page.Results)); got != "[header-1 header-2 header-3 body-1]" || page.BodySearched {
		t.Fatalf("page = %s bodySearched %t; want every header hit, the answered body hit, bodySearched false", got, page.BodySearched)
	}
	if providers.callCount() != 3 {
		t.Fatalf("provider calls = %d; want one per off mailbox", providers.callCount())
	}
}

func TestSearchV2AllOnNeverAsksTheProvider(t *testing.T) {
	m1, m2 := searchMailbox(t, 0x71), searchMailbox(t, 0x72)
	store := v2Store([]identity.LogicalMailboxID{m1, m2}, []postgres.SearchAccountSetting{onMailbox(m1), onMailbox(m2)}, []mail.SearchResult{{MessageID: "full", Rank: 1, ReceivedAt: v2Now}}, nil)
	providers := &recordingProviders{}
	page, err := v2Service(t, store, 0x71).SearchV2(context.Background(), v2Request("zebra", 10, ""), providers.search)
	if err != nil || !page.BodySearched || fmt.Sprint(resultIDs(page.Results)) != "[full]" {
		t.Fatalf("page = %+v, %v; want the index hit and bodySearched", page, err)
	}
	if providers.callCount() != 0 || store.refLookups != 0 {
		t.Fatalf("provider calls %d, ref lookups %d; want none", providers.callCount(), store.refLookups)
	}
}

func TestSearchV2QueryWithoutWordsAsksNoProvider(t *testing.T) {
	m1 := searchMailbox(t, 0x73)
	store := v2Store([]identity.LogicalMailboxID{m1}, []postgres.SearchAccountSetting{offMailbox(m1)}, nil, nil)
	providers := &recordingProviders{}
	page, err := v2Service(t, store, 0x73).SearchV2(context.Background(), v2Request("*", 10, ""), providers.search)
	if err != nil || !page.BodySearched || len(page.Results) != 0 || page.NextCursor != "" {
		t.Fatalf("page = %+v, %v; want empty, bodySearched", page, err)
	}
	if providers.callCount() != 0 || store.wordChecks != 1 {
		t.Fatalf("provider calls %d, word checks %d; want none and one", providers.callCount(), store.wordChecks)
	}
}

func TestSearchV2OnMailboxWithoutTheFullMarkerIsNotBodySearched(t *testing.T) {
	m1, m2 := searchMailbox(t, 0x7a), searchMailbox(t, 0x7b)
	store := v2Store([]identity.LogicalMailboxID{m1, m2}, []postgres.SearchAccountSetting{unappliedMailbox(m1), onMailbox(m2)}, []mail.SearchResult{{MessageID: "head", Rank: 1, ReceivedAt: v2Now}}, nil)
	providers := &recordingProviders{}
	service := v2Service(t, store, 0x7a)
	page, err := service.SearchV2(context.Background(), v2Request("zebra", 1, ""), providers.search)
	if err != nil || page.BodySearched || fmt.Sprint(resultIDs(page.Results)) != "[head]" {
		t.Fatalf("page = %+v, %v; want the index hit and bodySearched false", page, err)
	}
	if providers.callCount() != 0 {
		t.Fatalf("provider calls = %d; an on mailbox is never asked", providers.callCount())
	}
	// The claim is sticky down the chain, and a query without words (nothing
	// to search) still claims it.
	store.results = append(store.results, mail.SearchResult{MessageID: "head2", Rank: 0.5, ReceivedAt: v2Now})
	if next := page.NextCursor; next != "" {
		if page, err = service.SearchV2(context.Background(), v2Request("zebra", 1, next), providers.search); err != nil || page.BodySearched {
			t.Fatalf("next page = %+v, %v; want bodySearched false", page, err)
		}
	}
	if page, err = service.SearchV2(context.Background(), v2Request("*", 10, ""), providers.search); err != nil || !page.BodySearched {
		t.Fatalf("no-words page = %+v, %v", page, err)
	}
	// Once the marker records the full scope, the page claims it.
	store.settings.Accounts = []postgres.SearchAccountSetting{onMailbox(m1), onMailbox(m2)}
	if page, err = service.SearchV2(context.Background(), v2Request("zebra", 10, ""), providers.search); err != nil || !page.BodySearched {
		t.Fatalf("applied page = %+v, %v; want bodySearched", page, err)
	}
}

func TestSearchV2RebuildingMailboxCountsAsOff(t *testing.T) {
	m1, m2 := searchMailbox(t, 0x74), searchMailbox(t, 0x75)
	rebuilding := onMailbox(m1)
	rebuilding.Rebuilding = true // turning on: bodies are not all indexed yet
	store := v2Store([]identity.LogicalMailboxID{m1, m2}, []postgres.SearchAccountSetting{rebuilding, onMailbox(m2)}, nil, map[string]postgres.ProviderHit{
		"5": {MessageID: "body", ReceivedAt: v2Now},
	})
	providers := &recordingProviders{answers: map[identity.LogicalMailboxID]provider.TextSearchResult{m1: providerRefs(m1, "5")}}
	service := v2Service(t, store, 0x74)
	page, err := service.SearchV2(context.Background(), v2Request("zebra", 10, ""), providers.search)
	if err != nil || !page.BodySearched || fmt.Sprint(resultIDs(page.Results)) != "[body]" {
		t.Fatalf("answered page = %+v, %v; want the provider hit and bodySearched", page, err)
	}
	if len(providers.calls) != 1 || providers.calls[0] != m1 {
		t.Fatalf("provider calls = %v; want only the rebuilding mailbox", providers.calls)
	}
	providers.failures = map[identity.LogicalMailboxID]error{m1: errors.New("provider down")}
	page, err = service.SearchV2(context.Background(), v2Request("zebra", 10, ""), providers.search)
	if err != nil || page.BodySearched || len(page.Results) != 0 {
		t.Fatalf("unanswered page = %+v, %v; want bodySearched false", page, err)
	}
	// A mailbox the settings don't list counts as off.
	store.settings.Accounts = []postgres.SearchAccountSetting{onMailbox(m2)}
	providers.failures = nil
	providers.calls = nil
	if page, err = service.SearchV2(context.Background(), v2Request("zebra", 10, ""), providers.search); err != nil || len(providers.calls) != 1 || providers.calls[0] != m1 {
		t.Fatalf("unlisted mailbox: page %+v, %v, calls %v; want it asked", page, err, providers.calls)
	}
}

func TestSearchV2SessionWithoutTextSearcherIsUnanswered(t *testing.T) {
	m1 := searchMailbox(t, 0x76)
	store := v2Store([]identity.LogicalMailboxID{m1}, []postgres.SearchAccountSetting{offMailbox(m1)}, []mail.SearchResult{{MessageID: "header", Rank: 1, ReceivedAt: v2Now}}, nil)
	for name, providers := range map[string]ProviderSearcher{
		"unsupported":  (&recordingProviders{failures: map[identity.LogicalMailboxID]error{m1: provider.ErrSearchUnsupported}}).search,
		"invalid text": (&recordingProviders{failures: map[identity.LogicalMailboxID]error{m1: provider.ErrInvalidSearchText}}).search,
		"no searcher":  nil,
	} {
		t.Run(name, func(t *testing.T) {
			page, err := v2Service(t, store, 0x76).SearchV2(context.Background(), v2Request("zebra", 10, ""), providers)
			if err != nil || page.BodySearched || fmt.Sprint(resultIDs(page.Results)) != "[header]" {
				t.Fatalf("page = %+v, %v; want the header hit and bodySearched false", page, err)
			}
		})
	}
}

// The provider answers at most providerSearchLimit refs per mail account,
// cut per provider mailbox in request order, so a full answer may have left
// out hits (an early mailbox can starve later ones): the page never claims
// the bodies were searched.
func TestSearchV2TruncatedProviderAnswerIsNotBodySearched(t *testing.T) {
	m1 := searchMailbox(t, 0x77)
	hits := map[string]postgres.ProviderHit{}
	var raws []string
	for index := range providerSearchLimit {
		raw := fmt.Sprintf("%d", 1000-index)
		raws = append(raws, raw)
		hits[raw] = postgres.ProviderHit{MessageID: mail.MessageID(fmt.Sprintf("body-%03d", index)), ReceivedAt: v2Now.Add(-time.Duration(index) * time.Minute)}
	}
	store := v2Store([]identity.LogicalMailboxID{m1}, []postgres.SearchAccountSetting{offMailbox(m1)}, nil, hits)
	providers := &recordingProviders{answers: map[identity.LogicalMailboxID]provider.TextSearchResult{m1: providerRefs(m1, raws...)}}
	page, err := v2Service(t, store, 0x77).SearchV2(context.Background(), v2Request("the", 50, ""), providers.search)
	if err != nil || page.BodySearched || len(page.Results) != 50 || page.NextCursor == "" {
		t.Fatalf("page = %d results, cursor %t, bodySearched %t, %v; want a full page, a cursor and bodySearched false", len(page.Results), page.NextCursor != "", page.BodySearched, err)
	}
	providers.answers[m1] = providerRefs(m1, raws[:providerSearchLimit-1]...)
	if page, err = v2Service(t, store, 0x77).SearchV2(context.Background(), v2Request("the", 50, ""), providers.search); err != nil || !page.BodySearched {
		t.Fatalf("page under the cap: bodySearched %t, %v; want true", page.BodySearched, err)
	}
}

func TestSearchV2ControlCharacterAsksNoProvider(t *testing.T) {
	m1 := searchMailbox(t, 0x78)
	store := v2Store([]identity.LogicalMailboxID{m1}, []postgres.SearchAccountSetting{offMailbox(m1)}, nil, nil)
	providers := &recordingProviders{}
	if _, err := v2Service(t, store, 0x78).SearchV2(context.Background(), v2Request("a\nb", 10, ""), providers.search); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("SearchV2(a\\nb) = %v; want ErrInvalidRequest", err)
	}
	if providers.callCount() != 0 || store.calls != 0 {
		t.Fatalf("provider calls %d, store calls %d; want none", providers.callCount(), store.calls)
	}
}

// A settings read that fails fails the page; the projection's sealed bodies
// are opened later, by the caller, as for v1.
func TestSearchV2SettingsFailureFailsThePage(t *testing.T) {
	m1 := searchMailbox(t, 0x79)
	store := v2Store([]identity.LogicalMailboxID{m1}, nil, nil, nil)
	store.settingsErr = errors.New("database down")
	if _, err := v2Service(t, store, 0x79).SearchV2(context.Background(), v2Request("zebra", 10, ""), (&recordingProviders{}).search); err == nil {
		t.Fatal("SearchV2 with unreadable settings succeeded")
	}
}

// Search v2 over PostgreSQL: a mail account whose index was turned off
// finds its header hits in the index and its body hits through the
// provider, mapped back by UIDVALIDITY; a ref from another UIDVALIDITY or
// an unknown UID surfaces nothing.
func TestLiveSearchV2MergesProviderHitsOverTheRepository(t *testing.T) {
	live := newLiveRebuild(t)
	ctx := context.Background()
	delta := mail.ProviderDelta{
		LogicalMailbox: live.logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1},
		Revision: 1, Cursor: liveRebuildCursor(1), ObservedUIDValidity: 7,
	}
	for index, subject := range []string{"zebra crossing", "Quarterly", "Quarterly"} {
		id := mail.MessageID(fmt.Sprintf("live-v2-%d", index))
		delta.Messages = append(delta.Messages, mail.Message{
			ID: id, ThreadID: mail.ThreadID("thread-" + string(id)), From: []mail.Address{{Mailbox: "ada@example.test"}}, Subject: subject,
			Body: "zebra stripes", TextBody: mail.BodyValue{State: mail.BodyComplete, Value: "zebra stripes"}, HTMLBody: mail.BodyValue{State: mail.BodyAbsent},
			ReceivedAt: time.Date(2026, 10, 1, 12, index, 0, 0, time.UTC),
		})
		delta.Memberships = append(delta.Memberships, mail.Membership{LogicalMailbox: live.logical, Provider: delta.Provider, RawID: fmt.Sprintf("%d", 10+index), MessageID: id})
	}
	live.put(t, false)
	if _, err := live.repository.CommitProjectionDelta(ctx, liveRebuildAccount, delta); err != nil {
		t.Fatal(err)
	}
	live.revision = 1
	if got := live.found(t, "zebra"); got != 1 {
		t.Fatalf("headers-only index found %d for zebra; want the subject hit only", got)
	}
	service, err := newService(repositoryStore{repository: live.repository}, liveRebuildAccount, [32]byte{9}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	ref := func(raw string, validity uint32) provider.ProviderMessageRef {
		return provider.ProviderMessageRef{Mailbox: provider.MailboxRef{Logical: live.logical, Provider: delta.Provider, ExpectedUIDValidity: validity}, RawID: raw}
	}
	providers := &recordingProviders{answers: map[identity.LogicalMailboxID]provider.TextSearchResult{live.logical: {Refs: []provider.ProviderMessageRef{
		ref("12", 7), ref("11", 7), ref("10", 7), ref("99", 7), ref("11", 8),
	}}}}
	page, err := service.SearchV2(ctx, v2Request("zebra", 10, ""), providers.search)
	if err != nil {
		t.Fatalf("SearchV2 = %v", err)
	}
	if got := fmt.Sprint(resultIDs(page.Results)); got != "[live-v2-0 live-v2-2 live-v2-1]" || !page.BodySearched || page.NextCursor != "" || page.MaxScopeRevision == 0 {
		t.Fatalf("page = %s %+v; want the header hit, then the body hits newest first, bodySearched", got, page)
	}
	// Pages of one: no repeats, same order.
	var order []mail.MessageID
	cursor := ""
	for range 4 {
		page, err := service.SearchV2(ctx, v2Request("zebra", 1, cursor), providers.search)
		if err != nil {
			t.Fatal(err)
		}
		order = append(order, resultIDs(page.Results)...)
		if cursor = page.NextCursor; cursor == "" {
			break
		}
	}
	if fmt.Sprint(order) != "[live-v2-0 live-v2-2 live-v2-1]" {
		t.Fatalf("paged results = %v", order)
	}
	// Turned back on and rebuilt: the provider is never asked.
	live.put(t, true)
	runUntilIdle(t, &Rebuilder{Repository: live.repository, Account: liveRebuildAccount}, nil)
	providers.calls = nil
	page, err = service.SearchV2(ctx, v2Request("zebra", 10, ""), providers.search)
	if err != nil || len(page.Results) != 3 || !page.BodySearched || providers.callCount() != 0 {
		t.Fatalf("index on: page %+v, %v, provider calls %d", page, err, providers.callCount())
	}
}

func v2Hit(id string, minutes int) postgres.ProviderHit {
	return postgres.ProviderHit{MessageID: mail.MessageID(id), ReceivedAt: v2Now.Add(-time.Duration(minutes) * time.Minute)}
}

// I1/M6: the provider phase pages through one provider answer. Mail account
// B times out on page 1 and answers on page 2 with a hit that sorts before
// the page-1 boundary: page 2 is stale instead of skipping it and claiming
// bodies were searched.
func TestSearchV2ProviderAnswerThatChangesBetweenPagesIsStale(t *testing.T) {
	a, b := searchMailbox(t, 0x81), searchMailbox(t, 0x82)
	store := v2Store([]identity.LogicalMailboxID{a, b}, []postgres.SearchAccountSetting{offMailbox(a), offMailbox(b)}, nil, map[string]postgres.ProviderHit{
		"a1": v2Hit("a1", 10), "a2": v2Hit("a2", 30), "a3": v2Hit("a3", 50), "b1": v2Hit("b1", 20),
	})
	providers := &recordingProviders{
		answers: map[identity.LogicalMailboxID]provider.TextSearchResult{a: providerRefs(a, "a1", "a2", "a3"), b: providerRefs(b, "b1")},
		block:   map[identity.LogicalMailboxID]time.Duration{b: 30 * time.Second},
	}
	service := v2Service(t, store, 0x81)
	first, err := service.SearchV2(context.Background(), v2Request("zebra", 2, ""), providers.search)
	if err != nil || fmt.Sprint(resultIDs(first.Results)) != "[a1 a2]" || first.BodySearched || first.NextCursor == "" {
		t.Fatalf("page 1 = %v bodySearched %t cursor %t, %v; want [a1 a2], false, a cursor", resultIDs(first.Results), first.BodySearched, first.NextCursor != "", err)
	}
	// B answers now: b1 would land before the boundary.
	providers.mu.Lock()
	providers.block = nil
	providers.mu.Unlock()
	if _, err := service.SearchV2(context.Background(), v2Request("zebra", 2, first.NextCursor), providers.search); !errors.Is(err, ErrStaleCursor) {
		t.Fatalf("page 2 after B answered = %v; want ErrStaleCursor", err)
	}
	// The same answer as page 1 (B still unanswered) continues: page 2 is
	// [a3], and bodySearched stays false.
	providers.mu.Lock()
	providers.failures = map[identity.LogicalMailboxID]error{b: errors.New("still down")}
	providers.mu.Unlock()
	second, err := service.SearchV2(context.Background(), v2Request("zebra", 2, first.NextCursor), providers.search)
	if err != nil || fmt.Sprint(resultIDs(second.Results)) != "[a3]" || second.BodySearched || second.NextCursor != "" {
		t.Fatalf("page 2 with the same answer = %v bodySearched %t, %v; want [a3], false", resultIDs(second.Results), second.BodySearched, err)
	}
	// A provider index that catches up between pages (A answers more) is
	// stale too.
	providers.mu.Lock()
	providers.failures = nil
	providers.answers[a] = providerRefs(a, "a1", "a2")
	providers.answers[b] = providerRefs(b)
	providers.mu.Unlock()
	both, err := service.SearchV2(context.Background(), v2Request("zebra", 1, ""), providers.search)
	if err != nil || both.NextCursor == "" || !both.BodySearched {
		t.Fatalf("page 1 = %+v, %v", both, err)
	}
	providers.mu.Lock()
	providers.answers[a] = providerRefs(a, "a1", "a2", "a3")
	providers.mu.Unlock()
	if _, err := service.SearchV2(context.Background(), v2Request("zebra", 1, both.NextCursor), providers.search); !errors.Is(err, ErrStaleCursor) {
		t.Fatalf("page 2 after A's answer grew = %v; want ErrStaleCursor", err)
	}
}

// I1: once a page of a chain was not fully searched, no later page claims it
// was, even in the index phase, where provider answers don't move the
// cursor.
func TestSearchV2UnansweredIsStickyAcrossTheChain(t *testing.T) {
	a := searchMailbox(t, 0x83)
	results := []mail.SearchResult{
		{MessageID: "index-0", Rank: 1, ReceivedAt: v2Now},
		{MessageID: "index-1", Rank: 0.9, ReceivedAt: v2Now},
		{MessageID: "index-2", Rank: 0.8, ReceivedAt: v2Now},
	}
	store := v2Store([]identity.LogicalMailboxID{a}, []postgres.SearchAccountSetting{offMailbox(a)}, results, nil)
	providers := &recordingProviders{failures: map[identity.LogicalMailboxID]error{a: errors.New("down")}}
	service := v2Service(t, store, 0x83)
	first, err := service.SearchV2(context.Background(), v2Request("zebra", 1, ""), providers.search)
	if err != nil || first.BodySearched || first.NextCursor == "" {
		t.Fatalf("page 1 = %+v, %v", first, err)
	}
	providers.failures = nil
	cursor := first.NextCursor
	for pageNumber := 2; cursor != ""; pageNumber++ {
		page, err := service.SearchV2(context.Background(), v2Request("zebra", 1, cursor), providers.search)
		if err != nil || page.BodySearched {
			t.Fatalf("page %d = %+v, %v; want bodySearched false for the rest of the chain", pageNumber, page, err)
		}
		cursor = page.NextCursor
	}
	if fresh, err := service.SearchV2(context.Background(), v2Request("zebra", 1, ""), providers.search); err != nil || !fresh.BodySearched {
		t.Fatalf("a new chain = %+v, %v; want bodySearched", fresh, err)
	}
}

// M3: a query the provider layer refuses (U+2028, which the search admits)
// never reaches a searcher, so no account's session is disturbed.
func TestSearchV2QueryTheProviderRefusesAsksNoProvider(t *testing.T) {
	a := searchMailbox(t, 0x84)
	store := v2Store([]identity.LogicalMailboxID{a}, []postgres.SearchAccountSetting{offMailbox(a)}, []mail.SearchResult{{MessageID: "header", Rank: 1, ReceivedAt: v2Now}}, nil)
	providers := &recordingProviders{}
	page, err := v2Service(t, store, 0x84).SearchV2(context.Background(), v2Request("zebra ", 10, ""), providers.search)
	if err != nil || page.BodySearched || fmt.Sprint(resultIDs(page.Results)) != "[header]" {
		t.Fatalf("page = %+v, %v; want the header hit, bodySearched false", page, err)
	}
	if providers.callCount() != 0 {
		t.Fatalf("provider calls = %d; want none", providers.callCount())
	}
}

// M1: a page holding both phases never repeats a message, even when the
// index match runs after a commit changed the message's document.
func TestSearchV2PageNeverRepeatsAnIndexHitAsAProviderHit(t *testing.T) {
	a := searchMailbox(t, 0x85)
	store := v2Store([]identity.LogicalMailboxID{a}, []postgres.SearchAccountSetting{offMailbox(a)}, []mail.SearchResult{{MessageID: "both", Rank: 1, ReceivedAt: v2Now}}, map[string]postgres.ProviderHit{
		"1": v2Hit("both", 0), "2": v2Hit("body", 5),
	})
	store.staleIndexMatches = true
	providers := &recordingProviders{answers: map[identity.LogicalMailboxID]provider.TextSearchResult{a: providerRefs(a, "1", "2")}}
	page, err := v2Service(t, store, 0x85).SearchV2(context.Background(), v2Request("zebra", 10, ""), providers.search)
	if err != nil || fmt.Sprint(resultIDs(page.Results)) != "[both body]" {
		t.Fatalf("page = %v, %v; want [both body]", resultIDs(page.Results), err)
	}
}

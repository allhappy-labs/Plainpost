package search

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	nodesync "github.com/allhappy-labs/plainpost/services/internal/node/sync"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// This locks the search boundary before any SQL implementation: page two is
// keyset-stable, authenticated to exactly the account/query/scope/limit and
// cannot be replayed after a relevant projection revision changes.
func TestSearchCursorAuthenticatesStablePaginationAndRevision(t *testing.T) {
	account := searchAccount(t, "20000000-0000-4000-8000-000000000001")
	mailbox := searchMailbox(t, 1)
	store := &memoryStore{
		snapshot: snapshot{scope: []mail.SearchScopeRevision{{LogicalMailbox: mailbox, Revision: 7}}},
		results: []mail.SearchResult{
			{MessageID: "first", Rank: 0.9, ReceivedAt: time.Date(2026, 8, 12, 10, 3, 0, 0, time.UTC)},
			{MessageID: "second", Rank: 0.9, ReceivedAt: time.Date(2026, 8, 12, 10, 2, 0, 0, time.UTC)},
			{MessageID: "third", Rank: 0.7, ReceivedAt: time.Date(2026, 8, 12, 10, 1, 0, 0, time.UTC)},
		},
	}
	key := [32]byte{1}
	now := time.Date(2026, 8, 12, 10, 0, 0, 0, time.UTC)
	service, err := newService(store, account, key, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	request := Request{Scope: Scope{Kind: ScopeAllCurrent}, Query: "invoice", Limit: 2}
	first, err := service.Search(context.Background(), request)
	if err != nil {
		t.Fatalf("first Search() = %v", err)
	}
	if got := resultIDs(first.Results); len(got) != 2 || got[0] != "first" || got[1] != "second" || first.NextCursor == "" {
		t.Fatalf("first page = %#v, want two ordered results and next cursor", first)
	}
	second, err := service.Search(context.Background(), Request{Scope: request.Scope, Query: request.Query, Limit: request.Limit, Cursor: first.NextCursor})
	if err != nil {
		t.Fatalf("second Search() = %v", err)
	}
	if got := resultIDs(second.Results); len(got) != 1 || got[0] != "third" || second.NextCursor != "" {
		t.Fatalf("second page = %#v, want only the nonoverlapping tail", second)
	}
	if _, err := service.Search(context.Background(), Request{Scope: request.Scope, Query: "receipt", Limit: request.Limit, Cursor: first.NextCursor}); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("query-swapped cursor = %v, want ErrInvalidCursor", err)
	}
	store.snapshot.scope[0].Revision++
	if _, err := service.Search(context.Background(), Request{Scope: request.Scope, Query: request.Query, Limit: request.Limit, Cursor: first.NextCursor}); !errors.Is(err, ErrStaleCursor) {
		t.Fatalf("revision-changed cursor = %v, want ErrStaleCursor", err)
	}
}

// All-current is a snapshot of the active projection set, not merely a
// wildcard. Adding a mailbox (or replacing its epoch) changes the sorted
// revision digest, so a page-two cursor cannot silently continue across a
// different repeatable-read search scope.
func TestSearchCursorStalesWhenAllCurrentSnapshotMembershipChanges(t *testing.T) {
	account := searchAccount(t, "20000000-0000-4000-8000-000000000005")
	firstMailbox := searchMailbox(t, 5)
	secondMailbox := searchMailbox(t, 6)
	store := &memoryStore{
		snapshot: snapshot{scope: []mail.SearchScopeRevision{{LogicalMailbox: firstMailbox, Revision: 4}}},
		results: []mail.SearchResult{
			{MessageID: "first", Rank: 1, ReceivedAt: time.Date(2026, 8, 12, 10, 2, 0, 0, time.UTC)},
			{MessageID: "second", Rank: 1, ReceivedAt: time.Date(2026, 8, 12, 10, 1, 0, 0, time.UTC)},
		},
	}
	service, err := newService(store, account, [32]byte{5}, func() time.Time { return time.Date(2026, 8, 12, 10, 0, 0, 0, time.UTC) })
	if err != nil {
		t.Fatal(err)
	}
	request := Request{Scope: Scope{Kind: ScopeAllCurrent}, Query: "invoice", Limit: 1}
	first, err := service.Search(context.Background(), request)
	if err != nil || first.NextCursor == "" {
		t.Fatalf("first Search() = %#v, %v; want signed cursor", first, err)
	}
	store.snapshot.scope = append(store.snapshot.scope, mail.SearchScopeRevision{LogicalMailbox: secondMailbox, Revision: 0})
	if _, err := service.Search(context.Background(), Request{Scope: request.Scope, Query: request.Query, Limit: request.Limit, Cursor: first.NextCursor}); !errors.Is(err, ErrStaleCursor) {
		t.Fatalf("cursor after active-scope membership change = %v, want ErrStaleCursor", err)
	}
}

// Client API exposes a single positive maximum revision, but cursor fencing
// remains bound to the complete canonical scope-revision vector. Reordering
// that vector is harmless; changing a non-maximum member is still stale.
func TestSearchExposesMaximumScopeRevisionAndFencesFullRevisionVector(t *testing.T) {
	account := searchAccount(t, "20000000-0000-4000-8000-000000000008")
	low := searchMailbox(t, 8)
	high := searchMailbox(t, 9)
	store := &memoryStore{
		snapshot: snapshot{scope: []mail.SearchScopeRevision{{LogicalMailbox: high, Revision: 9}, {LogicalMailbox: low, Revision: 4}}},
		results: []mail.SearchResult{
			{MessageID: "first", Rank: 1, ReceivedAt: time.Date(2026, 8, 12, 10, 2, 0, 0, time.UTC)},
			{MessageID: "second", Rank: 1, ReceivedAt: time.Date(2026, 8, 12, 10, 1, 0, 0, time.UTC)},
		},
	}
	service, err := newService(store, account, [32]byte{8}, func() time.Time { return time.Date(2026, 8, 12, 10, 0, 0, 0, time.UTC) })
	if err != nil {
		t.Fatal(err)
	}
	request := Request{Scope: Scope{Kind: ScopeAllCurrent}, Query: "invoice", Limit: 1}
	first, err := service.Search(context.Background(), request)
	if err != nil || first.MaxScopeRevision != 9 || first.NextCursor == "" {
		t.Fatalf("first Search() = %#v, %v; want max revision 9 and cursor", first, err)
	}
	store.snapshot.scope = []mail.SearchScopeRevision{{LogicalMailbox: low, Revision: 4}, {LogicalMailbox: high, Revision: 9}}
	second, err := service.Search(context.Background(), Request{Scope: request.Scope, Query: request.Query, Limit: request.Limit, Cursor: first.NextCursor})
	if err != nil || second.MaxScopeRevision != 9 || len(second.Results) != 1 || second.Results[0].MessageID != "second" {
		t.Fatalf("reordered-vector continuation = %#v, %v; want stable full-vector cursor and max 9", second, err)
	}
	store.snapshot.scope[0].Revision = 5 // Maximum remains 9.
	if _, err := service.Search(context.Background(), Request{Scope: request.Scope, Query: request.Query, Limit: request.Limit, Cursor: first.NextCursor}); !errors.Is(err, ErrStaleCursor) {
		t.Fatalf("non-maximum scope revision change = %v, want ErrStaleCursor", err)
	}
}

func TestSearchRejectsTamperedExpiredAndContextSwappedCursorsBeforeQuerying(t *testing.T) {
	account := searchAccount(t, "20000000-0000-4000-8000-000000000002")
	mailbox := searchMailbox(t, 2)
	store := &memoryStore{
		snapshot: snapshot{scope: []mail.SearchScopeRevision{{LogicalMailbox: mailbox, Revision: 7}}},
		results: []mail.SearchResult{
			{MessageID: "first", Rank: 0.9, ReceivedAt: time.Date(2026, 8, 12, 10, 3, 0, 0, time.UTC)},
			{MessageID: "second", Rank: 0.8, ReceivedAt: time.Date(2026, 8, 12, 10, 2, 0, 0, time.UTC)},
		},
	}
	key := [32]byte{2}
	now := time.Date(2026, 8, 12, 10, 0, 0, 0, time.UTC)
	service, err := newService(store, account, key, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	request := Request{Scope: Scope{Kind: ScopeAllCurrent}, Query: "invoice", Limit: 1}
	page, err := service.Search(context.Background(), request)
	if err != nil || page.NextCursor == "" {
		t.Fatalf("Search() = %#v, %v; want first cursor", page, err)
	}

	before := store.calls
	tampered := page.NextCursor[:len(page.NextCursor)-1] + "A"
	if tampered == page.NextCursor {
		tampered = page.NextCursor[:len(page.NextCursor)-1] + "B"
	}
	if _, err := service.Search(context.Background(), Request{Scope: request.Scope, Query: request.Query, Limit: request.Limit, Cursor: tampered}); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("tampered cursor = %v, want ErrInvalidCursor", err)
	}
	if store.calls != before {
		t.Fatalf("tampered cursor searched %d times, want no database call", store.calls-before)
	}
	if _, err := service.Search(context.Background(), Request{Scope: request.Scope, Query: "receipt", Limit: request.Limit, Cursor: page.NextCursor}); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("swapped query = %v, want ErrInvalidCursor", err)
	}
	if store.calls != before {
		t.Fatalf("swapped query searched %d times, want no database call", store.calls-before)
	}
	if _, err := service.Search(context.Background(), Request{Scope: request.Scope, Query: request.Query, Limit: 2, Cursor: page.NextCursor}); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("swapped limit = %v, want ErrInvalidCursor", err)
	}
	if store.calls != before {
		t.Fatalf("swapped limit searched %d times, want no database call", store.calls-before)
	}

	now = now.Add(cursorExpiry)
	if _, err := service.Search(context.Background(), Request{Scope: request.Scope, Query: request.Query, Limit: request.Limit, Cursor: page.NextCursor}); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("expired cursor = %v, want ErrInvalidCursor", err)
	}
	if store.calls != before {
		t.Fatalf("expired cursor searched %d times, want no database call", store.calls-before)
	}
}

// A pagination chain has one absolute issued-at deadline. Page two must carry
// the original anchor rather than moving the 24-hour window forward on every
// response.
func TestSearchCursorKeepsOriginalAbsoluteExpiryAcrossPages(t *testing.T) {
	account := searchAccount(t, "20000000-0000-4000-8000-000000000006")
	mailbox := searchMailbox(t, 7)
	store := &memoryStore{snapshot: snapshot{scope: []mail.SearchScopeRevision{{LogicalMailbox: mailbox, Revision: 1}}}, results: []mail.SearchResult{
		{MessageID: "first", Rank: 1, ReceivedAt: time.Date(2026, 8, 12, 10, 3, 0, 0, time.UTC)},
		{MessageID: "second", Rank: 1, ReceivedAt: time.Date(2026, 8, 12, 10, 2, 0, 0, time.UTC)},
		{MessageID: "third", Rank: 1, ReceivedAt: time.Date(2026, 8, 12, 10, 1, 0, 0, time.UTC)},
	}}
	now := time.Date(2026, 8, 12, 10, 0, 0, 0, time.UTC)
	service, err := newService(store, account, [32]byte{6}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	request := Request{Scope: Scope{Kind: ScopeAllCurrent}, Query: "invoice", Limit: 1}
	first, err := service.Search(context.Background(), request)
	if err != nil || first.NextCursor == "" {
		t.Fatalf("first Search() = %#v, %v", first, err)
	}
	now = now.Add(23 * time.Hour)
	second, err := service.Search(context.Background(), Request{Scope: request.Scope, Query: request.Query, Limit: request.Limit, Cursor: first.NextCursor})
	if err != nil || second.NextCursor == "" {
		t.Fatalf("second Search() = %#v, %v", second, err)
	}
	now = now.Add(2 * time.Hour)
	if _, err := service.Search(context.Background(), Request{Scope: request.Scope, Query: request.Query, Limit: request.Limit, Cursor: second.NextCursor}); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("third Search() after original expiry = %v, want ErrInvalidCursor", err)
	}
}

// A regression here would narrow the frozen node-sync-v1 limit from 200, fail
// to request exactly one look-ahead record, or issue a cursor the next request
// cannot authenticate and continue.
func TestSearchAllowsFrozenMaximumPageWithOneRecordLookAheadAndContinuation(t *testing.T) {
	account := searchAccount(t, "20000000-0000-4000-8000-000000000003")
	mailbox := searchMailbox(t, 3)
	store := &memoryStore{snapshot: snapshot{scope: []mail.SearchScopeRevision{{LogicalMailbox: mailbox, Revision: 1}}}}
	for index := 0; index < 201; index++ {
		store.results = append(store.results, mail.SearchResult{MessageID: mail.MessageID(fmt.Sprintf("message-%03d", index)), Rank: 1, ReceivedAt: time.Date(2026, 8, 12, 10, 0, 0, 0, time.UTC)})
	}
	service, err := newService(store, account, [32]byte{3}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	request := Request{Scope: Scope{Kind: ScopeAllCurrent}, Query: "invoice", Limit: 200}
	page, err := service.Search(context.Background(), request)
	if err != nil {
		t.Fatalf("Search() = %v", err)
	}
	if len(page.Results) != 200 || page.NextCursor == "" || store.lastLimit != 201 {
		t.Fatalf("maximum page = %d records, cursor=%t, store limit=%d; want 200, true, 201", len(page.Results), page.NextCursor != "", store.lastLimit)
	}
	continuation, err := service.Search(context.Background(), Request{Scope: request.Scope, Query: request.Query, Limit: request.Limit, Cursor: page.NextCursor})
	if err != nil {
		t.Fatalf("Search(continuation) = %v", err)
	}
	if len(continuation.Results) != 1 || continuation.Results[0].MessageID != "message-200" || continuation.NextCursor != "" {
		t.Fatalf("continuation = %#v, want remaining message-200 and no cursor", continuation)
	}
}

// A regression here would let the cursor codec disagree with the frozen wire
// maximum and make a valid 200-result continuation stale or invalid.
func TestSearchCursorDecodingMatchesFrozenPageMaximum(t *testing.T) {
	account := searchAccount(t, "20000000-0000-4000-8000-000000000009")
	now := time.Date(2026, 8, 21, 12, 0, 0, 0, time.UTC)
	service, err := newService(&memoryStore{}, account, [32]byte{9}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	base := cursor{issuedAt: now, accountHash: [32]byte{1}, scopeHash: [32]byte{2}, queryHash: [32]byte{3}, revisionHash: [32]byte{4}, rank: 1, receivedAt: now, bestRank: 1, newestAt: now, messageID: "message-001"}
	for _, fixture := range []struct {
		limit uint16
		valid bool
	}{
		{limit: 200, valid: true},
		{limit: 201, valid: false},
	} {
		t.Run(fmt.Sprintf("limit-%d", fixture.limit), func(t *testing.T) {
			value := base
			value.limit = fixture.limit
			encoded, err := service.encodeCursor(value)
			if err != nil {
				t.Fatalf("encodeCursor() = %v", err)
			}
			_, err = service.decodeCursor(encoded)
			if fixture.valid && err != nil {
				t.Fatalf("decodeCursor(%d) = %v, want accepted frozen maximum", fixture.limit, err)
			}
			if !fixture.valid && !errors.Is(err, ErrInvalidCursor) {
				t.Fatalf("decodeCursor(%d) = %v, want ErrInvalidCursor", fixture.limit, err)
			}
		})
	}
}

func TestNewLoadsTheAccountScopedCursorKeyOnlyThroughSecretStore(t *testing.T) {
	account := searchAccount(t, "20000000-0000-4000-8000-000000000007")
	key := make([]byte, 32)
	key[0] = 7
	store := &recordingSecretStore{value: key}
	loaded, err := loadCursorKey(context.Background(), account, store)
	if err != nil || loaded[0] != 7 || store.getCalls != 1 {
		t.Fatalf("loadCursorKey() = %x, %v after %d reads", loaded, err, store.getCalls)
	}
	if store.lastRef != mustSearchCursorRef(t, account) {
		t.Fatalf("cursor key ref = %#v, want accepted account-scoped cursor key", store.lastRef)
	}
	short := &recordingSecretStore{value: []byte{1}}
	if _, err := loadCursorKey(context.Background(), account, short); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("short cursor key = %v, want ErrInvalidRequest", err)
	}
}

func mustSearchCursorRef(t *testing.T, account identity.AccountID) secrets.SecretRef {
	t.Helper()
	ref, err := secrets.NewAccountSecretRef(account, secrets.SecretKindSearchCursorAuthenticationKey)
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

// Search owns only committed PostgreSQL reads. A live provider mutation holds
// the shared SessionOwner lane, not a search lock, so it cannot stall search
// pagination for the same logical mailbox.
func TestSearchRemainsConcurrentWithSharedMailboxMutation(t *testing.T) {
	account := searchAccount(t, "20000000-0000-4000-8000-000000000004")
	logical := searchMailbox(t, 4)
	mailbox := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	store := &memoryStore{
		snapshot: snapshot{scope: []mail.SearchScopeRevision{{LogicalMailbox: logical, Revision: 1}}},
		results:  []mail.SearchResult{{MessageID: "while-mutating", Rank: 1, ReceivedAt: time.Date(2026, 8, 12, 10, 0, 0, 0, time.UTC)}},
	}
	service, err := newService(store, account, [32]byte{4}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	providerSession := newBlockedMutationSession()
	owner, err := nodesync.NewSessionOwner(logical, providerSession)
	if err != nil {
		t.Fatal(err)
	}
	mutationDone := make(chan error, 1)
	go func() {
		mutationDone <- owner.WithMutation(context.Background(), func(session provider.ProviderSession) error {
			_, err := session.Apply(context.Background(), provider.Operation{ID: "search-concurrent", Kind: provider.OperationSetFlags, SetFlags: &provider.SetFlagsOperation{
				Ref: provider.ProviderMessageRef{Mailbox: mailbox, RawID: "42"}, Add: []provider.MessageFlag{provider.FlagSeen},
			}})
			return err
		})
	}()
	<-providerSession.started
	page, err := service.Search(context.Background(), Request{Scope: Scope{Kind: ScopeAllCurrent}, Query: "invoice", Limit: 1})
	if err != nil || len(page.Results) != 1 || page.Results[0].MessageID != "while-mutating" {
		t.Fatalf("Search during mutation = %#v, %v; want committed result", page, err)
	}
	providerSession.release <- struct{}{}
	if err := <-mutationDone; err != nil {
		t.Fatalf("shared mutation = %v", err)
	}
}

func searchAccount(t *testing.T, value string) identity.AccountID {
	t.Helper()
	account, err := identity.ParseAccountID(value)
	if err != nil {
		t.Fatal(err)
	}
	return account
}

func searchMailbox(t *testing.T, fill byte) identity.LogicalMailboxID {
	t.Helper()
	raw := make([]byte, 32)
	for index := range raw {
		raw[index] = fill
	}
	mailbox, err := identity.NewLogicalMailboxID(raw)
	if err != nil {
		t.Fatal(err)
	}
	return mailbox
}

func resultIDs(results []mail.SearchResult) []mail.MessageID {
	ids := make([]mail.MessageID, 0, len(results))
	for _, result := range results {
		ids = append(ids, result.MessageID)
	}
	return ids
}

type snapshot struct{ scope []mail.SearchScopeRevision }

type memoryStore struct {
	snapshot       snapshot
	results        []mail.SearchResult
	calls          int
	lastLimit      int
	lastAllCurrent bool
	lastSelected   []identity.LogicalMailboxID
	err            error

	// Search v2: the mail accounts' body index settings, the projection's
	// answer for provider refs (by RawID), and the queries asked about.
	settings     postgres.SearchSettings
	settingsErr  error
	providerHits map[string]postgres.ProviderHit
	refLookups   int
	wordChecks   int
	// staleIndexMatches makes SearchIndexMatches miss every ID, as a commit
	// between the index read and the match could.
	staleIndexMatches bool
}

func (store *memoryStore) SearchPageAndSettings(ctx context.Context, account identity.AccountID, allCurrent bool, selected []identity.LogicalMailboxID, query string, after *mail.SearchBoundary, limit int) (mail.SearchPage, postgres.SearchSettings, error) {
	page, err := store.SearchPage(ctx, account, allCurrent, selected, query, after, limit)
	if err != nil {
		return mail.SearchPage{}, postgres.SearchSettings{}, err
	}
	if store.settingsErr != nil {
		return mail.SearchPage{}, postgres.SearchSettings{}, store.settingsErr
	}
	return page, store.settings, nil
}

func (store *memoryStore) MessagesForProviderRefs(_ context.Context, _ identity.AccountID, logical identity.LogicalMailboxID, refs []provider.ProviderMessageRef) ([]postgres.ProviderHit, error) {
	store.refLookups++
	var hits []postgres.ProviderHit
	for _, ref := range refs {
		if hit, ok := store.providerHits[ref.RawID]; ok && ref.Mailbox.Logical == logical {
			hits = append(hits, hit)
		}
	}
	return hits, nil
}

// HasSearchWords stands in for the repository's (a word ts_debug finds): a
// letter or digit makes a lexeme.
func (store *memoryStore) HasSearchWords(_ context.Context, query string) (bool, error) {
	store.wordChecks++
	return strings.IndexFunc(query, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) >= 0, nil
}

// SearchIndexMatches is every ID the index matches: the fake's results.
func (store *memoryStore) SearchIndexMatches(_ context.Context, _ identity.AccountID, ids []mail.MessageID, _ string) ([]mail.MessageID, error) {
	var matched []mail.MessageID
	if store.staleIndexMatches {
		return nil, nil
	}
	for _, id := range ids {
		for _, result := range store.results {
			if result.MessageID == id {
				matched = append(matched, id)
			}
		}
	}
	return matched, nil
}

type recordingSecretStore struct {
	value    []byte
	getCalls int
	lastRef  secrets.SecretRef
}

func (store *recordingSecretStore) Get(_ context.Context, ref secrets.SecretRef) ([]byte, error) {
	store.getCalls++
	store.lastRef = ref
	return append([]byte(nil), store.value...), nil
}
func (*recordingSecretStore) Put(context.Context, secrets.SecretRef, []byte) error {
	return errors.New("not used")
}
func (*recordingSecretStore) Delete(context.Context, secrets.SecretRef) error {
	return errors.New("not used")
}
func (*recordingSecretStore) Rotate(context.Context, secrets.KeyVersion) error {
	return errors.New("not used")
}

func (store *memoryStore) SearchPage(_ context.Context, _ identity.AccountID, allCurrent bool, selected []identity.LogicalMailboxID, _ string, after *mail.SearchBoundary, limit int) (mail.SearchPage, error) {
	store.calls++
	store.lastLimit = limit
	store.lastAllCurrent, store.lastSelected = allCurrent, append([]identity.LogicalMailboxID(nil), selected...)
	if store.err != nil {
		return mail.SearchPage{}, store.err
	}
	results := append([]mail.SearchResult(nil), store.results...)
	// As the database does, every result carries what the page ranked against.
	for index := range results {
		if results[index].NewestAt.IsZero() {
			results[index].BestRank, results[index].NewestAt = 1, results[index].ReceivedAt
		}
	}
	if after != nil {
		filtered := results[:0]
		for _, result := range results {
			if afterSearchBoundary(result, *after) {
				filtered = append(filtered, result)
			}
		}
		results = filtered
	}
	if len(results) > limit {
		results = results[:limit]
	}
	return mail.SearchPage{
		Results:        results,
		ScopeRevisions: append([]mail.SearchScopeRevision(nil), store.snapshot.scope...),
	}, nil
}

func (store *memoryStore) ReadMessage(_ context.Context, _ identity.AccountID, id mail.MessageID) (mail.Message, error) {
	for _, result := range store.results {
		if result.MessageID == id {
			return mail.Message{ID: id}, nil
		}
	}
	return mail.Message{}, mail.ErrNotFound
}

func afterSearchBoundary(result mail.SearchResult, boundary mail.SearchBoundary) bool {
	if result.Rank != boundary.Rank {
		return result.Rank < boundary.Rank
	}
	if !result.ReceivedAt.Equal(boundary.ReceivedAt) {
		return result.ReceivedAt.Before(boundary.ReceivedAt)
	}
	return result.MessageID > boundary.MessageID
}

type blockedMutationSession struct {
	started chan struct{}
	release chan struct{}
}

func newBlockedMutationSession() *blockedMutationSession {
	return &blockedMutationSession{started: make(chan struct{}, 1), release: make(chan struct{}, 1)}
}

func (session *blockedMutationSession) Apply(ctx context.Context, _ provider.Operation) (provider.OperationOutcome, error) {
	session.started <- struct{}{}
	select {
	case <-session.release:
		return provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}, nil
	case <-ctx.Done():
		return provider.OperationOutcome{}, ctx.Err()
	}
}
func (session *blockedMutationSession) DiscoverMailboxes(context.Context) (provider.MailboxCatalog, error) {
	return provider.MailboxCatalog{}, errors.New("not used")
}
func (session *blockedMutationSession) Synchronize(context.Context, provider.SyncRequest) (provider.SyncPage, error) {
	return provider.SyncPage{}, errors.New("not used")
}
func (session *blockedMutationSession) FetchPart(context.Context, provider.PartRequest) (provider.FetchedPart, error) {
	return nil, errors.New("not used")
}
func (session *blockedMutationSession) WaitForChange(context.Context, provider.ChangeRequest) (provider.ChangeSignal, error) {
	return provider.ChangeSignal{}, errors.New("not used")
}
func (session *blockedMutationSession) Capabilities() provider.ProviderCapabilities {
	return provider.ProviderCapabilities{
		Provider: provider.ProviderGmail, Authentication: provider.AuthenticationOAuthBearer,
		IMAPTransport: provider.TransportImplicitTLS, SMTPTransport: provider.TransportImplicitTLS,
		ChangeMode: provider.ChangeIdle, MoveMode: provider.MoveNative, DeleteMode: provider.DeleteGmailTrash,
		LabelMode: provider.LabelGmailLabels, AppendMode: provider.AppendWithUID, SentPolicy: provider.SentProviderManaged,
	}
}
func (session *blockedMutationSession) Close() error { return nil }

var _ provider.ProviderSession = (*blockedMutationSession)(nil)

// Legacy /v1/search with an empty filter projects the primary account. It
// reads only the primary logical mailbox, yet a page-two cursor issued before
// mail mode (all-current over the then single account) still continues; a
// changed primary changes the revision vector and makes it stale.
func TestSearchPrimaryScopeSelectsPrimaryAndContinuesLegacyCursors(t *testing.T) {
	account := searchAccount(t, "20000000-0000-4000-8000-000000000041")
	primary, other := searchMailbox(t, 41), searchMailbox(t, 42)
	store := &memoryStore{
		snapshot: snapshot{scope: []mail.SearchScopeRevision{{LogicalMailbox: primary, Revision: 3}}},
		results: []mail.SearchResult{
			{MessageID: "first", Rank: 1, ReceivedAt: time.Date(2026, 9, 14, 10, 2, 0, 0, time.UTC)},
			{MessageID: "second", Rank: 1, ReceivedAt: time.Date(2026, 9, 14, 10, 1, 0, 0, time.UTC)},
		},
	}
	service, err := newService(store, account, [32]byte{41}, func() time.Time { return time.Date(2026, 9, 14, 10, 0, 0, 0, time.UTC) })
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := service.Search(context.Background(), Request{Scope: Scope{Kind: ScopeAllCurrent}, Query: "invoice", Limit: 1})
	if err != nil || legacy.NextCursor == "" {
		t.Fatalf("pre-mail-mode page = %#v, %v", legacy, err)
	}
	scope := Scope{Kind: ScopePrimary, Mailboxes: []identity.LogicalMailboxID{primary}}
	second, err := service.Search(context.Background(), Request{Scope: scope, Query: "invoice", Limit: 1, Cursor: legacy.NextCursor})
	if err != nil || len(second.Results) != 1 || second.Results[0].MessageID != "second" {
		t.Fatalf("legacy cursor under primary scope = %#v, %v", second, err)
	}
	if store.lastAllCurrent || len(store.lastSelected) != 1 || store.lastSelected[0] != primary {
		t.Fatalf("primary scope query = all=%t selected=%v, want primary only", store.lastAllCurrent, store.lastSelected)
	}
	store.snapshot.scope = []mail.SearchScopeRevision{{LogicalMailbox: other, Revision: 3}}
	if _, err := service.Search(context.Background(), Request{Scope: Scope{Kind: ScopePrimary, Mailboxes: []identity.LogicalMailboxID{other}}, Query: "invoice", Limit: 1, Cursor: legacy.NextCursor}); !errors.Is(err, ErrStaleCursor) {
		t.Fatalf("cursor after primary change = %v, want ErrStaleCursor", err)
	}
	store.err = mail.ErrNotFound
	empty, err := service.Search(context.Background(), Request{Scope: scope, Query: "invoice", Limit: 1})
	if err != nil || len(empty.Results) != 0 || empty.MaxScopeRevision != 0 {
		t.Fatalf("primary without active mailboxes = %#v, %v; want the empty all-current page", empty, err)
	}
	for _, invalid := range []Scope{{Kind: ScopePrimary}, {Kind: ScopePrimary, Mailboxes: []identity.LogicalMailboxID{primary, other}}, {Kind: ScopePrimary, Mailboxes: []identity.LogicalMailboxID{{}}}} {
		if _, err := service.Search(context.Background(), Request{Scope: invalid, Query: "invoice", Limit: 1}); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("invalid primary scope %#v = %v", invalid, err)
		}
	}
}

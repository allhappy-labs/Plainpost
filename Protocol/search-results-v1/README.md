# search-results-v1

What search answers over stored mail, captured from today's Swift (`SQLiteMailSearchService`, `rankedMailSearch`,
`searchMessages`) as the acceptance test for the core's search engine (Spec A phase 5, P5-S1). Both sides use the
platform's SQLite and the same FTS5 table, so the same searches must match the same mail in the same order with the
same snippets.

- `fixtures/search-v1.json`: messages and conversations; exact tiers, field weights, the rank score (relevance in
  bands against the best match, recency at the first page's now, proximity of the query's words) and the keyset order;
  plural stems of unquoted words;
  fielded, phrase, prefix, negated and date queries (in the case's time zone); account and mailbox scopes, Trash and
  the selected-account binding; the Inbox chip over mail a rule holds or a Direct snooze holds out of the Inbox
  (`holdFromInbox` steps); snippets, highlights and subject snippets in UTF-16 units, the 320-unit bound and
  marker collisions; conversation aggregates; paging through the cursor, and its stale, expired and invalid refusals;
  suggestions; index states and errors.
- `fixtures/knowledge-v1.json`: Ask Mail's lexical retrieval. `ranked` is `rankedMailSearch` (the natural-language
  FTS query: stop words, one-letter tokens, prefixes, the twelve-token cap; filters, account and active conversation;
  order by the same rank score without proximity, recency at the newest match; 1-based rank and evidence snippet). `searchMessages` is the whole-text phrase search.

A case is self-contained: the accounts, mailboxes and messages it stores (each message exactly as the store keeps it,
with its memberships and their IMAP flags, and the sync's search metadata), then its steps. The Swift reader commits each
message once per membership through `SQLiteMailStore.commitIncomingMessage`, so the Swift projection writer writes every
search document; the Go reader stores the same rows and lets the core's projection writer (`search_projection.go`)
write them. Steps run in order with a clock that starts at `now`; a later page follows the previous search step's
`nextCursor`.

Not pinned: raw bm25 scores, the rank score and `lexicalScore`, the index revision, cursor bytes (a cursor is opaque and keyed per
store), and the snippet marker nonce, except in the cases that plant the request's own markers in mail and name it.

Cases live in `Scripts/contract-vectors/search_results.py`; `Scripts/generate-swift-captured-vectors.py` writes the
fixtures (`docs/testing.md`, "Contract vectors"). Readers: `Tests/PlainpostDBTests/CoreSearchResultsVectorTests.swift`
(the apps' `CoreMailSearchService` and `KnowledgeSearch` through the bridge, macOS and iOS; the Swift capture reader
went with the Swift service in P5-S2b, so a new case's `expect` is written by hand) and `Services/PlainpostGo/core/store/sqlite/search_vector_test.go`
(`TestVectorSearchResults`, the core's search engine, P5-S1), which stores each case's corpus as Swift's
`commitIncomingMessage` did and runs its steps through `Search`, `SearchSuggestions`, `SearchIndexStateOf`,
`KnowledgeSearch` and `PhraseSearch` on a reader of the file.

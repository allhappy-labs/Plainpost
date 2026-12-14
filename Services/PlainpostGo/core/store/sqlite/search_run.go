package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/allhappy-labs/plainpost/services/core/policy/searchquery"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// The search engine (Spec A phase 5, plan decisions 1–3; P5-S1): the port of SQLiteMailSearchService over the index
// the core already writes (search_projection.go). The same FTS5 table and tokenizer, the same statement
// (search_compile.go), the same snippets (search_snippet.go) and the same keyset cursors (search_cursor.go), so the
// same searches match the same mail in the same order (Protocol/search-results-v1 pins it). Every search reads one
// snapshot on one read connection.
//
// Cancellation. A cancelled context interrupts SQLite (mattn calls sqlite3_interrupt), but SQLite clears an
// interrupt when a statement starts on a connection with no other statement running, so a cancel that lands as a
// statement starts would be lost and the query would run to its end (P5-r0a as built). Each search therefore keeps a
// guard statement running on its connection for its whole read: with another statement active, SQLite never clears
// the interrupt, and a cancel that arrives before a statement's first step aborts that step. Contexts are also checked
// between the statements.

// SearchMode is MailSearchMode.
type SearchMode string

const (
	SearchConversations SearchMode = "conversations"
	SearchMessages      SearchMode = "messages"
)

// SearchScope is MailSearchSelectionScope: the accounts and mailboxes a search covers (empty: all).
type SearchScope struct {
	AccountIDs []string
	MailboxIDs []string
}

// The scope contract (MailSearchScopeContract).
const (
	searchMaxAccounts           = 64
	searchMaxMailboxes          = 256
	searchMaxIdentifierUTF8Size = 256
)

// SearchRequest is MailSearchRequest plus what the Swift service took from its environment: the time (Now, seconds
// since 1970) and zone (Location) dates are read in, the selected account of a device runtime, and the snippet nonce
// (tests only; empty is a fresh random one).
type SearchRequest struct {
	Query              string
	Scope              SearchScope
	Mode               SearchMode
	Limit              int
	Cursor             *string
	Now                float64
	Location           *time.Location
	SelectedAccountID  *string
	SnippetMarkerNonce string
}

// SearchPage is MailSearchResponse.
type SearchPage struct {
	Parsed        searchquery.ParsedQuery
	Mode          SearchMode
	Scope         SearchScope
	Hits          []SearchHit
	NextCursor    *string
	IndexRevision string
}

// SearchHit is one hit: a message (messages mode) or a conversation.
type SearchHit struct {
	Message      *MessageSearchHit
	Conversation *ConversationSearchHit
}

// MessageSearchHit is MailMessageSearchHit. SentAt is seconds since 1970.
type MessageSearchHit struct {
	StableID          string
	MessageID         string
	ThreadID          string
	AccountID         string
	Sender            string
	SenderDisplayName *string
	Recipients        []string
	Subject           string
	SentAt            *float64
	Snippet           Snippet
	SubjectSnippet    *Snippet
	IsUnread          bool
	IsFlagged         bool
	IsDelegated       bool
	MailboxIDs        []string
	HasAttachments    bool
	HasDocuments      bool
}

// ConversationSearchHit is MailConversationSearchHit. LatestActivity is seconds since 1970.
type ConversationSearchHit struct {
	StableID                   string
	ThreadID                   string
	AccountID                  string
	BestMatchingMessageID      string
	Subject                    string
	Participants               []string
	LatestActivity             *float64
	Snippet                    Snippet
	SubjectSnippet             *Snippet
	MatchingMessageCount       int
	TotalMessageCount          int
	ReceivedMessageCount       int
	UnreadMessageCount         int
	HasAttachments             bool
	HasDocuments               bool
	BestMatchSender            *string
	BestMatchSenderDisplayName *string
}

// SearchIndexState is MailSearchIndexState.
type SearchIndexState string

const (
	SearchIndexReady       SearchIndexState = "ready"
	SearchIndexPreparing   SearchIndexState = "preparing"
	SearchIndexRebuilding  SearchIndexState = "rebuilding"
	SearchIndexUnavailable SearchIndexState = "unavailable"
)

func searchError(code searchquery.ErrorCode) *searchquery.Error {
	return &searchquery.Error{Code: code}
}

func invalidSearch(reason string) *searchquery.Error {
	return &searchquery.Error{Code: searchquery.CodeInvalidQuery, Reason: reason}
}

func tooLargeSearch(maximum int) *searchquery.Error {
	return &searchquery.Error{Code: searchquery.CodeRequestTooLarge, Maximum: maximum}
}

// unavailableSearch is SEARCH_UNAVAILABLE for a store failure; the cause stays in the error's text for logs (the
// wire shape has no reason for this code).
func unavailableSearch(cause error) *searchquery.Error {
	return &searchquery.Error{Code: searchquery.CodeUnavailable, Reason: cause.Error()}
}

// normalizedScope is MailSearchSelectionScope's init: each list deduplicated and sorted.
func normalizedScope(scope SearchScope) SearchScope {
	return SearchScope{AccountIDs: nonNilList(sortedUnique(scope.AccountIDs)),
		MailboxIDs: nonNilList(sortedUnique(scope.MailboxIDs))}
}

func nonNilList(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

// validateSearchScope is MailSearchScopeContract.validate.
func validateSearchScope(scope SearchScope) error {
	if len(scope.AccountIDs) > searchMaxAccounts {
		return tooLargeSearch(searchMaxAccounts)
	}
	if len(scope.MailboxIDs) > searchMaxMailboxes {
		return tooLargeSearch(searchMaxMailboxes)
	}
	for _, list := range [][]string{scope.AccountIDs, scope.MailboxIDs} {
		for _, id := range list {
			if !validSearchIdentifier(id) {
				return tooLargeSearch(searchMaxIdentifierUTF8Size)
			}
		}
	}
	return nil
}

// validSearchIdentifier is MailSearchScopeContract.isValidIdentifier: not empty, not padded with whitespace, at most
// 256 UTF-8 bytes, no control character.
func validSearchIdentifier(value string) bool {
	if value == "" || strings.TrimFunc(value, unicode.IsSpace) != value || len(value) > searchMaxIdentifierUTF8Size {
		return false
	}
	return !strings.ContainsFunc(value, unicode.IsControl)
}

// bindSelectedAccount is the selected-account service's boundScope: a device runtime searches its own account only.
func bindSelectedAccount(scope SearchScope, selected *string) (SearchScope, error) {
	if selected == nil {
		return scope, nil
	}
	if len(scope.AccountIDs) > 0 && !(len(scope.AccountIDs) == 1 && scope.AccountIDs[0] == *selected) {
		return SearchScope{}, invalidSearch("Account search scope does not match the selected account.")
	}
	return normalizedScope(SearchScope{AccountIDs: []string{*selected}, MailboxIDs: scope.MailboxIDs}), nil
}

// clampSearchLimit is MailSearchRequest's page size: 1…100.
func clampSearchLimit(limit int) int { return min(searchMaxLimit, max(1, limit)) }

// isBlank is trimmingCharacters(in: .whitespacesAndNewlines).isEmpty.
func isBlank(value string) bool { return strings.TrimFunc(value, unicode.IsSpace) == "" }

// validateSearchRequest is MailSearchRequest.validate.
func validateSearchRequest(query string, scope SearchScope) error {
	if err := validateSearchScope(scope); err != nil {
		return err
	}
	if isBlank(query) && len(scope.AccountIDs) == 0 && len(scope.MailboxIDs) == 0 {
		return invalidSearch("Query is empty unless an account or mailbox scope is selected.")
	}
	return nil
}

// ParseSearchRequest is MailSearchQueryParser.parse(_ request:): the request's checks, then a blank query (allowed
// only with a scope) matches everything, else the query parses at now in loc.
func ParseSearchRequest(query string, scope SearchScope, now time.Time, loc *time.Location) (searchquery.ParsedQuery, error) {
	scope = normalizedScope(scope)
	if err := validateSearchRequest(query, scope); err != nil {
		return searchquery.ParsedQuery{}, err
	}
	if isBlank(query) {
		all := searchquery.MatchAll()
		return searchquery.ParsedQuery{Expression: all, Tokens: []searchquery.Token{}, CanonicalQuery: all.Canonical()}, nil
	}
	return searchquery.Parse(query, now, loc)
}

// searchQuerier is the connection a search reads through.
type searchQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// tracedQuerier reports each statement to the store's test trace.
type tracedQuerier struct {
	conn  *sql.Conn
	trace func(query string, args []any)
}

func (q tracedQuerier) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if q.trace != nil {
		q.trace(query, args)
	}
	return q.conn.QueryContext(ctx, query, args...)
}

func (q tracedQuerier) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if q.trace != nil {
		q.trace(query, args)
	}
	return q.conn.QueryRowContext(ctx, query, args...)
}

// searchSnapshot runs fn on one connection, in one read transaction, with the guard statement running (see the
// package comment above): a cancel of ctx interrupts whichever statement fn is running, and never goes unseen.
func (d *DB) searchSnapshot(ctx context.Context, fn func(q searchQuerier) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	conn, err := d.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	quiet := context.WithoutCancel(ctx)
	if _, err := conn.ExecContext(quiet, "BEGIN"); err != nil {
		return fmt.Errorf("core store: search begin: %w", err)
	}
	defer func() {
		if _, err := conn.ExecContext(quiet, "ROLLBACK"); err != nil {
			// Never hand a connection still inside a transaction back to the pool.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	guard, err := conn.QueryContext(quiet, "SELECT 1 UNION ALL SELECT 2")
	if err != nil {
		return fmt.Errorf("core store: search guard: %w", err)
	}
	defer guard.Close()
	if !guard.Next() {
		return fmt.Errorf("core store: search guard: %w", errors.Join(guard.Err(), errors.New("no row")))
	}
	return fn(tracedQuerier{conn: conn, trace: d.trace})
}

// searchFailure maps a store error: a cancelled or ended context stays the context's error (the host hears closed),
// anything else is SEARCH_UNAVAILABLE.
func searchFailure(ctx context.Context, err error) error {
	var searchErr *searchquery.Error
	var tooLarge *store.ReplyTooLargeError
	switch {
	case errors.As(err, &searchErr):
		return err
	case errors.As(err, &tooLarge): // rows past the reply bound: the core answers reply_too_large, not search_failed
		return err
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	}
	return unavailableSearch(err)
}

// searchCursorKey is the file's cursor key (core_store_meta.search_cursor_key, 32 bytes as hex).
func searchCursorKey(ctx context.Context, q searchQuerier) ([]byte, error) {
	var value string
	if err := q.QueryRowContext(ctx, `SELECT value FROM core_store_meta WHERE key = 'search_cursor_key'`).Scan(&value); err != nil {
		return nil, fmt.Errorf("core store: search cursor key: %w", err)
	}
	key, err := hex.DecodeString(value)
	if err != nil || len(key) < 16 {
		return nil, fmt.Errorf("core store: search cursor key is malformed")
	}
	return key, nil
}

// Search is SQLiteMailSearchService.search: one page of hits for the request, with the cursor of the next.
func (d *DB) Search(ctx context.Context, request SearchRequest) (SearchPage, error) {
	if err := ctx.Err(); err != nil {
		return SearchPage{}, err
	}
	loc := request.Location
	if loc == nil {
		loc = time.UTC
	}
	scope, err := bindSelectedAccount(normalizedScope(request.Scope), request.SelectedAccountID)
	if err != nil {
		return SearchPage{}, err
	}
	mode, limit := request.Mode, clampSearchLimit(request.Limit)
	if mode != SearchMessages && mode != SearchConversations {
		return SearchPage{}, invalidSearch("Unknown search mode.")
	}
	if err := validateSearchRequest(request.Query, scope); err != nil {
		return SearchPage{}, err
	}
	nonce := request.SnippetMarkerNonce
	if nonce == "" {
		nonce = randomSnippetNonce()
	}
	markers := newSnippetMarkers(nonce)

	var page SearchPage
	err = d.searchSnapshot(ctx, func(q searchQuerier) error {
		key, err := searchCursorKey(ctx, q)
		if err != nil {
			return err
		}
		codec := cursorCodec{key: key}
		var cursor *authenticatedCursor
		if request.Cursor != nil {
			if cursor, err = codec.authenticate(*request.Cursor, request.Now); err != nil {
				return err
			}
		}
		anchor := request.Now
		if cursor != nil {
			anchor = cursor.resolutionAnchor
		}
		parsed, err := ParseSearchRequest(request.Query, scope, timeFromSeconds(anchor).In(loc), loc)
		if err != nil {
			return err
		}
		fingerprint := sha256Hex(searchFingerprintInput(parsed, mode, scope, limit))
		revision, err := searchRevision(ctx, q, scope)
		if err != nil {
			return err
		}
		var boundary *cursorBoundary
		if cursor != nil {
			b, err := codec.validate(cursor, fingerprint, mode, scope, limit, revision)
			if err != nil {
				return err
			}
			boundary = &b
		}
		inboxIDs, err := scopeInboxIDs(ctx, q, scope)
		if err != nil {
			return err
		}
		compiled := compileSearch(parsed, scope, inboxIDs, mode, limit, boundary, markers, anchor)
		rows, err := querySearchRows(ctx, q, compiled, mode)
		if err != nil {
			return err
		}
		hasMore := len(rows) > limit
		if hasMore {
			rows = rows[:limit]
		}
		var aggregates map[string]conversationAggregate
		if mode == SearchConversations {
			if err := ctx.Err(); err != nil {
				return err
			}
			if aggregates, err = conversationAggregates(ctx, q, rows); err != nil {
				return err
			}
		}
		hitMarkers := markers
		if !compiled.hasFTS {
			hitMarkers = nil
		}
		hits := make([]SearchHit, 0, len(rows))
		for _, row := range rows {
			if mode == SearchMessages {
				hits = append(hits, SearchHit{Message: row.messageHit(hitMarkers)})
				continue
			}
			aggregate, ok := aggregates[row.conversationID]
			if !ok {
				return searchError(searchquery.CodeUnavailable)
			}
			hits = append(hits, SearchHit{Conversation: row.conversationHit(aggregate, hitMarkers)})
		}
		var next *string
		if hasMore && len(rows) > 0 {
			last := rows[len(rows)-1]
			boundary := cursorBoundary{exactTier: last.exactTier, rankScore: last.rankScore, bestLexical: last.bestLexical,
				sortDate: last.sortDate, stableID: last.messageID, activityDate: last.sortDate,
				conversationID: last.messageID}
			if mode == SearchConversations {
				boundary.stableID, boundary.activityDate, boundary.conversationID =
					last.stableID, last.conversationActivity, last.conversationID
			}
			encoded, err := codec.encode(boundary, anchor, fingerprint, mode, scope, limit, revision)
			if err != nil {
				return err
			}
			next = &encoded
		}
		page = SearchPage{Parsed: parsed, Mode: mode, Scope: scope, Hits: hits, NextCursor: next,
			IndexRevision: revision}
		return nil
	})
	if err != nil {
		return SearchPage{}, searchFailure(ctx, err)
	}
	if err := ctx.Err(); err != nil {
		return SearchPage{}, err
	}
	return page, nil
}

// searchRevision is the digest of the searched accounts' index revisions and states, in account order: a search
// refuses while any of them isn't ready (rebuilding for preparing or rebuilding, unavailable otherwise, the first
// such account deciding), and a cursor is stale once any revision moved.
func searchRevision(ctx context.Context, q searchQuerier, scope SearchScope) (string, error) {
	query := "SELECT account_id, revision, state FROM mail_search_state"
	var predicates []string
	var args []any
	if len(scope.AccountIDs) > 0 {
		predicates = append(predicates, "(account_id IN ("+placeholders(len(scope.AccountIDs))+"))")
		for _, id := range scope.AccountIDs {
			args = append(args, id)
		}
	}
	if len(scope.MailboxIDs) > 0 {
		memberships := make([]string, len(scope.MailboxIDs))
		for i := range scope.MailboxIDs {
			memberships[i] = "instr(' ' || d.mailbox_ids || ' ', ' ' || ? || ' ') > 0"
		}
		predicates = append(predicates, `(account_id IN (
                    SELECT account_id FROM mailboxes WHERE id IN (`+placeholders(len(scope.MailboxIDs))+`)
                    UNION
                    SELECT DISTINCT d.account_id
                    FROM mail_search_documents d
                    WHERE `+strings.Join(memberships, " OR ")+`
                ))`)
		for _, id := range scope.MailboxIDs {
			args = append(args, id)
		}
		for _, id := range scope.MailboxIDs {
			args = append(args, id)
		}
	}
	if len(predicates) > 0 {
		query += " WHERE " + strings.Join(predicates, " AND ")
	}
	query += " ORDER BY account_id"
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var entries []string
	for rows.Next() {
		var account, state string
		var revision int64
		if err := rows.Scan(&account, &revision, &state); err != nil {
			return "", err
		}
		switch SearchIndexState(state) {
		case SearchIndexReady:
		case SearchIndexPreparing, SearchIndexRebuilding:
			return "", searchError(searchquery.CodeRebuilding)
		default:
			return "", searchError(searchquery.CodeUnavailable)
		}
		entries = append(entries, fmt.Sprintf("%d:%s|%d|%s", len(account), account, revision, state))
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return revisionDigest(entries), nil
}

// searchRow is one row of a search statement (the Swift service's SearchRow).
type searchRow struct {
	messageID                    string
	threadID                     *string
	accountID                    string
	sentAt                       *float64
	sortDate                     float64
	senderEmail                  string
	senderDisplayName            *string
	toValue, ccValue, bccValue   string
	subject                      string
	mailboxIDs                   string
	isSeen, isFlagged            bool
	isDelegated                  bool
	hasAttachments, hasDocuments bool
	exactTier                    int
	rankScore                    float64
	bestLexical                  float64
	markedSnippet                string
	markedSubject                *string
	sourceContainsMarkers        bool
	conversationID               string
	conversationActivity         float64
	matchingMessageCount         int
	stableID                     string
}

func querySearchRows(ctx context.Context, q searchQuerier, compiled compiledSearch, mode SearchMode) ([]searchRow, error) {
	rows, err := q.QueryContext(ctx, compiled.sql, compiled.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	index := map[string]int{}
	for i, name := range columns {
		index[name] = i
	}
	values := make([]any, len(columns))
	pointers := make([]any, len(columns))
	for i := range values {
		pointers[i] = &values[i]
	}
	column := func(name string) any { return values[index[name]] }
	var out []searchRow
	for rows.Next() {
		if err := rows.Scan(pointers...); err != nil {
			return nil, err
		}
		r := searchRow{
			messageID:             sqlString(column("message_id")),
			threadID:              sqlOptionalString(column("thread_id")),
			accountID:             sqlString(column("account_id")),
			sentAt:                sqlOptionalFloat(column("sent_at")),
			sortDate:              sqlFloat(column("sort_date")),
			senderEmail:           sqlString(column("sender_email")),
			senderDisplayName:     sqlOptionalString(column("sender_display_name")),
			toValue:               sqlString(column("to_value")),
			ccValue:               sqlString(column("cc_value")),
			bccValue:              sqlString(column("bcc_value")),
			subject:               sqlString(column("subject")),
			mailboxIDs:            sqlString(column("mailbox_ids")),
			isSeen:                sqlInt(column("is_seen")) != 0,
			isFlagged:             sqlInt(column("is_flagged")) != 0,
			isDelegated:           sqlInt(column("is_delegated")) != 0,
			hasAttachments:        sqlInt(column("has_attachments")) != 0,
			hasDocuments:          sqlInt(column("has_documents")) != 0,
			exactTier:             int(sqlInt(column("exact_tier"))),
			rankScore:             sqlFloat(column("rank_score")),
			bestLexical:           sqlFloat(column("best_raw_lexical_score")),
			markedSnippet:         sqlString(column("marked_snippet")),
			markedSubject:         sqlOptionalString(column("marked_subject")),
			sourceContainsMarkers: sqlInt(column("source_contains_snippet_markers")) != 0,
		}
		if mode == SearchConversations {
			r.stableID = sqlString(column("stable_id"))
			r.conversationID = sqlString(column("conversation_id"))
			r.conversationActivity = sqlFloat(column("conversation_activity"))
			r.matchingMessageCount = int(sqlInt(column("matching_message_count")))
		} else {
			r.stableID = stableMessageIdentity(r.accountID, r.messageID)
			r.conversationID = r.messageID
			r.conversationActivity = r.sortDate
			r.matchingMessageCount = 1
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (r searchRow) messageHit(markers *snippetMarkers) *MessageSearchHit {
	threadID := r.stableID
	if r.threadID != nil && *r.threadID != "" {
		threadID = *r.threadID
	}
	mailboxIDs := splitWhitespaceCharacters(r.mailboxIDs)
	return &MessageSearchHit{
		StableID:          r.stableID,
		MessageID:         r.messageID,
		ThreadID:          threadID,
		AccountID:         r.accountID,
		Sender:            trimmedAddress(r.senderEmail),
		SenderDisplayName: r.senderDisplayName,
		Recipients:        uniqueAddresses(r.toValue, r.ccValue, r.bccValue),
		Subject:           r.subject,
		SentAt:            r.sentAt,
		Snippet:           safeSnippet(r.markedSnippet, markers, !r.sourceContainsMarkers),
		SubjectSnippet:    r.subjectSnippet(markers),
		IsUnread:          !r.isSeen,
		IsFlagged:         r.isFlagged,
		IsDelegated:       r.isDelegated,
		MailboxIDs:        mailboxIDs,
		HasAttachments:    r.hasAttachments,
		HasDocuments:      r.hasDocuments,
	}
}

func (r searchRow) conversationHit(a conversationAggregate, markers *snippetMarkers) *ConversationSearchHit {
	threadID := r.conversationID
	if r.threadID != nil && *r.threadID != "" {
		threadID = *r.threadID
	}
	hit := &ConversationSearchHit{
		StableID:              r.conversationID,
		ThreadID:              threadID,
		AccountID:             r.accountID,
		BestMatchingMessageID: r.messageID,
		Subject:               r.subject,
		Participants:          a.participants,
		Snippet:               safeSnippet(r.markedSnippet, markers, !r.sourceContainsMarkers),
		SubjectSnippet:        r.subjectSnippet(markers),
		MatchingMessageCount:  r.matchingMessageCount,
		TotalMessageCount:     a.totalMessageCount,
		ReceivedMessageCount:  a.receivedMessageCount,
		UnreadMessageCount:    a.unreadMessageCount,
		HasAttachments:        a.hasAttachments,
		HasDocuments:          a.hasDocuments,
	}
	if a.latestActivity > 0 {
		latest := a.latestActivity
		hit.LatestActivity = &latest
	}
	if r.senderEmail != "" {
		sender := trimmedAddress(r.senderEmail)
		hit.BestMatchSender = &sender
	}
	if r.senderDisplayName != nil && *r.senderDisplayName != "" {
		name := *r.senderDisplayName
		hit.BestMatchSenderDisplayName = &name
	}
	return hit
}

// subjectSnippet is the subject with its matches marked, only when it has marks (markedSubject in Swift).
func (r searchRow) subjectSnippet(markers *snippetMarkers) *Snippet {
	if r.markedSubject == nil || markers == nil || r.sourceContainsMarkers {
		return nil
	}
	subject := safeSnippet(*r.markedSubject, markers, true)
	if len(subject.Highlights) == 0 {
		return nil
	}
	return &subject
}

// trimmedAddress is EmailAddress(_:): the value trimmed of whitespace.
func trimmedAddress(value string) string { return strings.TrimFunc(value, unicode.IsSpace) }

// splitWhitespaceCharacters is split(whereSeparator: \.isWhitespace) over Swift Characters: the pieces between
// characters whose first scalar is White_Space, empty pieces dropped.
func splitWhitespaceCharacters(value string) []string {
	out := []string{}
	var piece strings.Builder
	for _, c := range graphemes(value) {
		if r := []rune(c)[0]; unicode.Is(unicode.White_Space, r) {
			if piece.Len() > 0 {
				out = append(out, piece.String())
				piece.Reset()
			}
			continue
		}
		piece.WriteString(c)
	}
	if piece.Len() > 0 {
		out = append(out, piece.String())
	}
	return out
}

// uniqueAddresses is the service's uniqueAddresses: every address of the lists, the first of each case-insensitive
// spelling.
func uniqueAddresses(values ...string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, value := range values {
		for _, address := range splitWhitespaceCharacters(value) {
			folded := lowercased(address)
			if seen[folded] {
				continue
			}
			seen[folded] = true
			out = append(out, trimmedAddress(address))
		}
	}
	return out
}

// conversationAggregate is one winning conversation's totals (the Swift service's ConversationAggregateRow).
type conversationAggregate struct {
	latestActivity                                              float64
	totalMessageCount, receivedMessageCount, unreadMessageCount int
	hasAttachments, hasDocuments                                bool
	participants                                                []string
}

// conversationAggregates reads the totals of the page's conversations: every live message of a winning thread (Trash
// copies counted), or the winning message alone when it has no thread.
func conversationAggregates(ctx context.Context, q searchQuerier, winners []searchRow) (map[string]conversationAggregate, error) {
	result := map[string]conversationAggregate{}
	if len(winners) == 0 {
		return result, nil
	}
	threaded := map[string]map[string]bool{}
	threadless := map[string]map[string]bool{}
	for _, w := range winners {
		if w.threadID != nil && *w.threadID != "" {
			if threaded[w.accountID] == nil {
				threaded[w.accountID] = map[string]bool{}
			}
			threaded[w.accountID][*w.threadID] = true
		} else {
			if threadless[w.accountID] == nil {
				threadless[w.accountID] = map[string]bool{}
			}
			threadless[w.accountID][w.messageID] = true
		}
	}
	var predicates []string
	var args []any
	for _, account := range sortedMapKeys(threaded) {
		ids := sortedKeys(threaded[account])
		predicates = append(predicates, "(d.account_id = ? AND d.thread_id IN ("+placeholders(len(ids))+"))")
		args = append(args, account)
		for _, id := range ids {
			args = append(args, id)
		}
	}
	for _, account := range sortedMapKeys(threadless) {
		ids := sortedKeys(threadless[account])
		predicates = append(predicates,
			"(d.account_id = ? AND NULLIF(d.thread_id, '') IS NULL AND d.message_id IN ("+placeholders(len(ids))+"))")
		args = append(args, account)
		for _, id := range ids {
			args = append(args, id)
		}
	}
	rows, err := q.QueryContext(ctx, `SELECT
                    d.account_id,
                    `+conversationIdentitySQL("d")+` AS conversation_id,
                    MAX(d.sort_date) AS latest_activity,
                    COUNT(*) AS total_message_count,
                    SUM(CASE WHEN d.is_sent = 0 THEN 1 ELSE 0 END) AS received_message_count,
                    SUM(CASE WHEN d.is_seen = 0 THEN 1 ELSE 0 END) AS unread_message_count,
                    MAX(d.has_attachments) AS has_attachments,
                    MAX(d.has_documents) AS has_documents,
                    json_group_array(DISTINCT NULLIF(d.sender_display_name, '')) AS sender_names,
                    json_group_array(DISTINCT NULLIF(d.sender_email, '')) AS sender_emails,
                    json_group_array(DISTINCT NULLIF(d.to_value, '')) AS to_values,
                    json_group_array(DISTINCT NULLIF(d.cc_value, '')) AS cc_values,
                    json_group_array(DISTINCT NULLIF(d.bcc_value, '')) AS bcc_values
                FROM mail_search_documents d
                WHERE `+liveRow("d")+`
                  AND (`+strings.Join(predicates, " OR ")+`)
                GROUP BY d.account_id, conversation_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	order := localizedCaseInsensitiveOrder()
	for rows.Next() {
		var account, conversation string
		var latest float64
		var total, received, unread, attachments, documents int64
		var names, emails, tos, ccs, bccs string
		if err := rows.Scan(&account, &conversation, &latest, &total, &received, &unread, &attachments, &documents,
			&names, &emails, &tos, &ccs, &bccs); err != nil {
			return nil, err
		}
		values := jsonStrings(names)
		values = append(values, jsonStrings(emails)...)
		for _, list := range []string{tos, ccs, bccs} {
			for _, value := range jsonStrings(list) {
				values = append(values, splitWhitespaceCharacters(value)...)
			}
		}
		seen := map[string]bool{}
		participants := []string{}
		for _, value := range values {
			trimmed := strings.TrimFunc(value, unicode.IsSpace)
			if trimmed == "" || seen[lowercased(trimmed)] {
				continue
			}
			seen[lowercased(trimmed)] = true
			participants = append(participants, trimmed)
		}
		slices.SortStableFunc(participants, order)
		result[conversation] = conversationAggregate{latestActivity: latest, totalMessageCount: int(total),
			receivedMessageCount: int(received), unreadMessageCount: int(unread), hasAttachments: attachments != 0,
			hasDocuments: documents != 0, participants: participants}
	}
	return result, rows.Err()
}

func sortedMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// jsonStrings reads json_group_array's array, nulls dropped.
func jsonStrings(value string) []string {
	var list []*string
	if err := json.Unmarshal([]byte(value), &list); err != nil {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, v := range list {
		if v != nil {
			out = append(out, *v)
		}
	}
	return out
}

// SearchIndexStateOf is SQLiteMailSearchService.indexState: the selected account's state (unavailable when it has
// none), or every account's collapsed by severity (unavailable, rebuilding, preparing, then ready; no account is
// ready). A failure reads as unavailable.
func (d *DB) SearchIndexStateOf(ctx context.Context, selectedAccountID *string) (SearchIndexState, error) {
	var rows *sql.Rows
	var err error
	if selectedAccountID != nil {
		rows, err = d.query(ctx, `SELECT state FROM mail_search_state WHERE account_id = ?`, *selectedAccountID)
	} else {
		rows, err = d.query(ctx, `SELECT state FROM mail_search_state ORDER BY account_id`)
	}
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return SearchIndexUnavailable, nil
	}
	states, err := scanStrings(rows)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return SearchIndexUnavailable, nil
	}
	if selectedAccountID != nil && len(states) == 0 {
		return SearchIndexUnavailable, nil
	}
	for _, severe := range []SearchIndexState{SearchIndexUnavailable, SearchIndexRebuilding, SearchIndexPreparing} {
		if slices.Contains(states, string(severe)) {
			return severe, nil
		}
	}
	for _, state := range states {
		if state != string(SearchIndexReady) {
			return SearchIndexUnavailable, nil
		}
	}
	return SearchIndexReady, nil
}

// SQL values as database/sql hands them back through *any.

func sqlString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []byte:
		return string(x)
	case int64:
		return fmt.Sprint(x)
	case float64:
		return fmt.Sprint(x)
	}
	return ""
}

func sqlOptionalString(v any) *string {
	if v == nil {
		return nil
	}
	s := sqlString(v)
	return &s
}

func sqlFloat(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int64:
		return float64(x)
	case bool:
		if x {
			return 1
		}
	}
	return 0
}

func sqlOptionalFloat(v any) *float64 {
	if v == nil {
		return nil
	}
	f := sqlFloat(v)
	return &f
}

func sqlInt(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case float64:
		return int64(x)
	case bool:
		if x {
			return 1
		}
	}
	return 0
}

// FilterSearchMessageIDs returns the set of messageIDs that satisfy parsed and scope in the local search index
// (exact timezone date bounds, FTS text/field predicates, and Trash exclusion unless in:trash or mailbox-scoped).
// Used after Direct IMAP server search downloads missing hits so server approximations never leak false positives.
func (d *DB) FilterSearchMessageIDs(ctx context.Context, parsed searchquery.ParsedQuery, scope SearchScope, messageIDs []string) (map[string]bool, error) {
	matched := make(map[string]bool, len(messageIDs))
	if len(messageIDs) == 0 {
		return matched, nil
	}
	pc := &predicateCompiler{}
	exprSQL := pc.compile(parsed.Expression, "")
	var clauses []string
	var args []any
	clauses = append(clauses, "d.message_id IN ("+placeholders(len(messageIDs))+")")
	for _, id := range messageIDs {
		args = append(args, id)
	}
	clauses = append(clauses, "("+exprSQL+")")
	args = append(args, pc.args...)
	if len(scope.MailboxIDs) == 0 && !containsPositiveTrashLocation(parsed.Expression, false) {
		clauses = append(clauses, "d.is_trash = 0")
	}
	query := "SELECT d.message_id FROM mail_search_documents d WHERE " + visible("d") + " AND " + strings.Join(clauses, " AND ")
	rows, err := d.query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("core store: filter search message ids: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("core store: filter search message ids: %w", err)
		}
		matched[id] = true
	}
	return matched, rows.Err()
}

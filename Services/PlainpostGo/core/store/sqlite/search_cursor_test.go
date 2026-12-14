//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/searchquery"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// The cursor, page-size and revision tests ported from Swift (SQLiteMailSearchServiceTests and
// SQLiteMailConversationSearchTests, P5-S1's gate): stable keyset pages, ties, the canonical-query fingerprint, the
// staleness and tampering refusals, the expiry and resolution anchor, the 100-row bound, the scope fingerprint, and
// what a cursor must not carry. The fixture writes search documents directly, as Swift's SearchFixture did.

type searchDoc struct {
	id, threadID, accountID, mailboxIDs, mailboxNames string
	sender, senderEmail, senderDisplayName, to        string
	subject, preview, body, filenames, labels         string
	sortDate                                          float64
	isSeen, isTrash                                   bool
}

func doc(id string) searchDoc {
	return searchDoc{id: id, accountID: "a1", mailboxIDs: "mb-inbox", mailboxNames: "Inbox",
		sender: "Sender sender@example.com", senderEmail: "sender@example.com", senderDisplayName: "Sender",
		to: "recipient@example.com", sortDate: 1}
}

func (d searchDoc) with(edit func(*searchDoc)) searchDoc {
	edit(&d)
	return d
}

type searchFixture struct {
	t      *testing.T
	writer *DB
	reader *DB
	now    float64
}

func newSearchFixture(t *testing.T) *searchFixture {
	t.Helper()
	requireSQLite(t)
	dir := t.TempDir()
	ctx := context.Background()
	writer, err := Open(ctx, dir, store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	reader, err := Open(ctx, dir, store.Reader)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	return &searchFixture{t: t, writer: writer, reader: reader, now: 1_768_608_000}
}

func (f *searchFixture) insert(docs ...searchDoc) {
	f.t.Helper()
	err := f.writer.Update(context.Background(), func(tx *sql.Tx) error {
		for _, d := range docs {
			var thread any
			if d.threadID != "" {
				thread = d.threadID
			}
			_, err := tx.Exec(`INSERT INTO mail_search_documents (message_id, thread_id, account_id, sent_at, sort_date,
                sender, sender_email, sender_display_name, to_value, subject, preview, body_text, filenames, labels,
                mailbox_ids, mailbox_names, is_seen, is_flagged, is_delegated, is_deleted, is_trash, is_inbox, is_sent,
                has_attachments, has_documents)
                VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0, 0, ?, 1, 0, ?, 0)`,
				d.id, thread, d.accountID, d.sortDate, d.sortDate, d.sender, d.senderEmail, d.senderDisplayName, d.to,
				d.subject, d.preview, d.body, d.filenames, d.labels, d.mailboxIDs, d.mailboxNames, boolInt(d.isSeen),
				boolInt(d.isTrash), boolInt(d.filenames != ""))
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *searchFixture) request(query string, limit int, cursor *string) SearchRequest {
	return SearchRequest{Query: query, Mode: SearchMessages, Limit: limit, Cursor: cursor, Now: f.now,
		Location: time.UTC}
}

func (f *searchFixture) search(request SearchRequest) SearchPage {
	f.t.Helper()
	page, err := f.reader.Search(context.Background(), request)
	if err != nil {
		f.t.Fatalf("search %q: %v", request.Query, err)
	}
	return page
}

func (f *searchFixture) refusal(request SearchRequest) searchquery.ErrorCode {
	f.t.Helper()
	_, err := f.reader.Search(context.Background(), request)
	var searchErr *searchquery.Error
	if !errors.As(err, &searchErr) {
		f.t.Fatalf("search %q = %v, want a search error", request.Query, err)
	}
	return searchErr.Code
}

func messageIDs(page SearchPage) []string {
	var ids []string
	for _, hit := range page.Hits {
		if hit.Message != nil {
			ids = append(ids, hit.Message.MessageID)
		} else {
			ids = append(ids, hit.Conversation.StableID)
		}
	}
	return ids
}

// cursorObject decodes a cursor's payload, checking it is the canonical encoding.
func cursorObject(t *testing.T, cursor string) map[string]any {
	t.Helper()
	data, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		t.Fatal(err)
	}
	var object map[string]any
	if err := json.Unmarshal(data, &object); err != nil {
		t.Fatal(err)
	}
	if canonical, _ := json.Marshal(object); string(canonical) != string(data) {
		t.Fatalf("the cursor isn't canonical sorted-key JSON: %s", data)
	}
	return object
}

func mutatedCursor(t *testing.T, cursor, field string, value any) string {
	t.Helper()
	object := cursorObject(t, cursor)
	if _, ok := object[field]; !ok {
		t.Fatalf("the cursor has no %s", field)
	}
	object[field] = value
	data, _ := json.Marshal(object)
	return base64.RawURLEncoding.EncodeToString(data)
}

func TestSearchCursorPagesWithoutOverlapAndALimitPlusOneSentinel(t *testing.T) {
	f := newSearchFixture(t)
	for i := range 5 {
		f.insert(doc(fmt.Sprintf("m-%d", i)).with(func(d *searchDoc) {
			d.subject, d.sortDate = fmt.Sprintf("Project %d", i), float64(100-i)
		}))
	}
	first := f.search(f.request("project", 2, nil))
	second := f.search(f.request("project", 2, first.NextCursor))
	third := f.search(f.request("project", 2, second.NextCursor))
	if len(first.Hits) != 2 || len(second.Hits) != 2 || len(third.Hits) != 1 {
		t.Fatalf("pages of %d, %d, %d hits", len(first.Hits), len(second.Hits), len(third.Hits))
	}
	if first.NextCursor == nil || second.NextCursor == nil || third.NextCursor != nil {
		t.Fatal("a page has more exactly when a next page has hits")
	}
	all := append(append(messageIDs(first), messageIDs(second)...), messageIDs(third)...)
	slices.Sort(all)
	if len(slices.Compact(all)) != 5 {
		t.Fatalf("the pages overlap or miss: %v", all)
	}
}

func TestSearchCursorUsesTheMessageIDAtACompleteTie(t *testing.T) {
	f := newSearchFixture(t)
	for _, id := range []string{"m-b", "m-c", "m-a"} {
		f.insert(doc(id).with(func(d *searchDoc) { d.subject, d.sortDate = "Project note", 100 }))
	}
	first := f.search(f.request("project", 1, nil))
	second := f.search(f.request("project", 1, first.NextCursor))
	third := f.search(f.request("project", 1, second.NextCursor))
	if got := [][]string{messageIDs(first), messageIDs(second), messageIDs(third)}; !slices.EqualFunc(got,
		[][]string{{"m-a"}, {"m-b"}, {"m-c"}}, slices.Equal) || third.NextCursor != nil {
		t.Fatalf("pages = %v", got)
	}
}

func TestSearchCursorFingerprintUsesTheCanonicalQueryAndPageSize(t *testing.T) {
	f := newSearchFixture(t)
	f.insert(doc("m-1").with(func(d *searchDoc) { d.filenames, d.sortDate = "report-one.pdf", 2 }),
		doc("m-2").with(func(d *searchDoc) { d.filenames, d.sortDate = "report-two.pdf", 1 }))
	first := f.search(f.request("attachment:report", 1, nil))
	equivalent := f.search(f.request("  filename : report  ", 1, first.NextCursor))
	if !slices.Equal(messageIDs(first), []string{"m-1"}) || !slices.Equal(messageIDs(equivalent), []string{"m-2"}) {
		t.Fatalf("pages %v then %v", messageIDs(first), messageIDs(equivalent))
	}
	restarted := f.search(f.request("attachment:report", 1, nil))
	if code := f.refusal(f.request("filename:report", 2, restarted.NextCursor)); code != searchquery.CodeStaleCursor {
		t.Fatalf("another page size = %s, want STALE_CURSOR", code)
	}
}

func TestSearchCursorRejectsQueryModeScopeRevisionAndTampering(t *testing.T) {
	f := newSearchFixture(t)
	f.insert(doc("m-1").with(func(d *searchDoc) { d.subject, d.sortDate = "Project one", 2 }),
		doc("m-2").with(func(d *searchDoc) { d.subject, d.sortDate = "Project two", 1 }))
	cursor := f.search(f.request("project", 1, nil)).NextCursor
	if cursor == nil {
		t.Fatal("no cursor")
	}
	stale := []SearchRequest{f.request("other", 1, cursor), f.request("project", 1, cursor),
		f.request("project", 1, cursor)}
	stale[1].Mode = SearchConversations
	stale[2].Scope = SearchScope{AccountIDs: []string{"different"}}
	for i, request := range stale {
		if code := f.refusal(request); code != searchquery.CodeStaleCursor {
			t.Errorf("stale case %d = %s", i, code)
		}
	}
	f.insert(doc("m-3").with(func(d *searchDoc) { d.subject, d.sortDate = "Project three", 3 }))
	if code := f.refusal(f.request("project", 1, cursor)); code != searchquery.CodeStaleCursor {
		t.Errorf("after the index moved = %s, want STALE_CURSOR", code)
	}
	last := "A"
	if strings.HasSuffix(*cursor, "A") {
		last = "B"
	}
	tampered := (*cursor)[:len(*cursor)-1] + last
	for i, raw := range []string{tampered, strings.Repeat("A", 4097), "", "not base64!", "e30"} {
		if code := f.refusal(f.request("project", 1, &raw)); code != searchquery.CodeInvalidCursor {
			t.Errorf("invalid case %d = %s, want INVALID_CURSOR", i, code)
		}
	}
}

// Every signed member's mutation is invalid. Two differences from Swift's codec, both deliberate: the key ID is the
// core's (a cursor naming another key is stale), and so is a cursor signed by another file's key, which is what a
// store reset leaves (plan decision 2), where Swift's test of a service's other key wanted invalid.
func TestSearchCursorRejectsEveryPayloadMutationAndAnotherFilesKey(t *testing.T) {
	f := newSearchFixture(t)
	f.insert(doc("m-1").with(func(d *searchDoc) { d.subject, d.sortDate = "Project one", 2 }),
		doc("m-2").with(func(d *searchDoc) { d.subject, d.sortDate = "Project two", 1 }))
	cursor := *f.search(f.request("project", 1, nil)).NextCursor
	mutations := map[string]any{
		"version": 3, "mode": "conversations", "scopeFingerprint": strings.Repeat("0", 64), "limit": 2,
		"exactTier": 1, "rankBits": "0000000000000000", "bestLexicalBits": "3ff0000000000000", "sortDate": 123.0, "stableID": "forged-message-id",
		"activityDate": -123.0, "conversationID": "forged-conversation-id",
		"resolutionAnchorBits": "0000000000000000", "expiresAtBits": "0000000000000000",
		"fingerprint": strings.Repeat("0", 64), "revision": strings.Repeat("0", 64), "authTag": strings.Repeat("0", 64),
	}
	for field, value := range mutations {
		tampered := mutatedCursor(t, cursor, field, value)
		if code := f.refusal(f.request("project", 1, &tampered)); code != searchquery.CodeInvalidCursor {
			t.Errorf("%s mutated = %s, want INVALID_CURSOR", field, code)
		}
	}
	for _, value := range []any{"0123456789abcdef", "not hex"} {
		tampered := mutatedCursor(t, cursor, "keyID", value)
		want := searchquery.CodeStaleCursor
		if value == "not hex" {
			want = searchquery.CodeInvalidCursor
		}
		if code := f.refusal(f.request("project", 1, &tampered)); code != want {
			t.Errorf("keyID %v = %s, want %s", value, code, want)
		}
	}
	// A store reset makes a new file with a new key: the old cursor is stale there.
	other := newSearchFixture(t)
	other.insert(doc("m-1").with(func(d *searchDoc) { d.subject, d.sortDate = "Project one", 2 }),
		doc("m-2").with(func(d *searchDoc) { d.subject, d.sortDate = "Project two", 1 }))
	if code := other.refusal(other.request("project", 1, &cursor)); code != searchquery.CodeStaleCursor {
		t.Fatalf("another file's cursor = %s, want STALE_CURSOR", code)
	}
}

func TestSearchCursorExpiresADayAfterItsFirstPage(t *testing.T) {
	f := newSearchFixture(t)
	f.insert(doc("m-newer").with(func(d *searchDoc) { d.subject, d.sortDate = "Project", 2 }),
		doc("m-older").with(func(d *searchDoc) { d.subject, d.sortDate = "Project", 1 }))
	cursor := f.search(f.request("project", 1, nil)).NextCursor
	f.now += 25 * 60 * 60
	if code := f.refusal(f.request("project", 1, cursor)); code != searchquery.CodeInvalidCursor {
		t.Fatalf("an expired cursor = %s, want INVALID_CURSOR", code)
	}
}

func TestSearchCursorReusesTheResolutionAnchorAcrossPages(t *testing.T) {
	f := newSearchFixture(t)
	boundary := f.now - 7*24*60*60
	f.insert(doc("m-newer").with(func(d *searchDoc) { d.sortDate = f.now - 6*24*60*60 }),
		doc("m-boundary").with(func(d *searchDoc) { d.sortDate = boundary }),
		doc("m-outside").with(func(d *searchDoc) { d.sortDate = boundary - 1 }))
	first := f.search(f.request("since:7d", 1, nil))
	f.now += 24 * 60 * 60
	second := f.search(f.request("since:7d", 1, first.NextCursor))
	if !slices.Equal(messageIDs(first), []string{"m-newer"}) || !slices.Equal(messageIDs(second), []string{"m-boundary"}) ||
		second.NextCursor != nil {
		t.Fatalf("pages %v then %v", messageIDs(first), messageIDs(second))
	}
}

func TestSearchCursorKeepsTheRawMessageBoundaryWhileTheHitIDIsCanonical(t *testing.T) {
	f := newSearchFixture(t)
	f.insert(doc("m-a").with(func(d *searchDoc) { d.accountID, d.subject, d.sortDate = "account:a", "Project", 100 }),
		doc("m-b").with(func(d *searchDoc) { d.accountID, d.subject, d.sortDate = "account:a", "Project", 100 }))
	page := f.search(f.request("project", 1, nil))
	hit := page.Hits[0].Message
	payload := cursorObject(t, *page.NextCursor)
	if hit.StableID != stableMessageIdentity(hit.AccountID, hit.MessageID) || hit.StableID == hit.MessageID {
		t.Fatalf("hit stable ID %q", hit.StableID)
	}
	if payload["stableID"] != hit.MessageID || payload["conversationID"] != hit.MessageID {
		t.Fatalf("payload boundary %v / %v, want the raw message ID", payload["stableID"], payload["conversationID"])
	}
}

func TestSearchMailboxCursorRevisionIgnoresAnotherAccountsChanges(t *testing.T) {
	f := newSearchFixture(t)
	f.insert(doc("m-a1-1").with(func(d *searchDoc) { d.mailboxIDs, d.subject, d.sortDate = "mb-one", "Project", 2 }),
		doc("m-a1-2").with(func(d *searchDoc) { d.mailboxIDs, d.subject, d.sortDate = "mb-one", "Project", 1 }),
		doc("m-a2-1").with(func(d *searchDoc) { d.accountID, d.mailboxIDs, d.subject = "a2", "mb-two", "Project" }))
	request := f.request("project", 1, nil)
	request.Scope = SearchScope{MailboxIDs: []string{"mb-one"}}
	first := f.search(request)
	f.insert(doc("m-a2-2").with(func(d *searchDoc) { d.accountID, d.mailboxIDs, d.subject = "a2", "mb-two", "Project" }))
	request.Cursor = first.NextCursor
	second := f.search(request)
	if !slices.Equal(messageIDs(first), []string{"m-a1-1"}) || !slices.Equal(messageIDs(second), []string{"m-a1-2"}) {
		t.Fatalf("pages %v then %v", messageIDs(first), messageIDs(second))
	}
}

func TestSearchHonorsTheHundredRowPageBound(t *testing.T) {
	f := newSearchFixture(t)
	for i := 0; i <= 100; i++ {
		f.insert(doc(fmt.Sprintf("m-%d", i)).with(func(d *searchDoc) { d.subject, d.sortDate = "Project", float64(i) }))
	}
	page := f.search(f.request("project", clampSearchLimit(500), nil))
	if len(page.Hits) != 100 || page.NextCursor == nil {
		t.Fatalf("%d hits, cursor %v", len(page.Hits), page.NextCursor)
	}
	// The engine clamps too (MailSearchRequest's 1…100): a caller passing 500 gets the same page.
	if raw := f.search(f.request("project", 500, nil)); len(raw.Hits) != 100 {
		t.Fatalf("an unclamped 500 = %d hits", len(raw.Hits))
	}
}

func TestSearchMaximumScopePagesWithAFingerprintOnlyCursor(t *testing.T) {
	f := newSearchFixture(t)
	f.insert(doc("m-newer").with(func(d *searchDoc) { d.subject, d.sortDate = "Project", 2 }),
		doc("m-older").with(func(d *searchDoc) { d.subject, d.sortDate = "Project", 1 }))
	scope := SearchScope{AccountIDs: []string{"a1"}, MailboxIDs: []string{"mb-inbox"}}
	for i := 1; i < searchMaxAccounts; i++ {
		scope.AccountIDs = append(scope.AccountIDs, fmt.Sprintf("account-%d", i))
	}
	for i := 1; i < searchMaxMailboxes; i++ {
		scope.MailboxIDs = append(scope.MailboxIDs, fmt.Sprintf("mailbox-%d", i))
	}
	request := f.request("project", 1, nil)
	request.Scope = scope
	first := f.search(request)
	payload := cursorObject(t, *first.NextCursor)
	request.Cursor = first.NextCursor
	second := f.search(request)
	if !slices.Equal(messageIDs(first), []string{"m-newer"}) || !slices.Equal(messageIDs(second), []string{"m-older"}) {
		t.Fatalf("pages %v then %v", messageIDs(first), messageIDs(second))
	}
	if _, ok := payload["accounts"]; ok || len(payload["scopeFingerprint"].(string)) != 64 || len(*first.NextCursor) >= 2048 {
		t.Fatalf("the cursor carries the scope, not its fingerprint (%d bytes)", len(*first.NextCursor))
	}
	request.Scope.AccountIDs = append(request.Scope.AccountIDs, "one-too-many")
	request.Cursor = nil
	if code := f.refusal(request); code != searchquery.CodeRequestTooLarge {
		t.Fatalf("65 accounts = %s, want REQUEST_TOO_LARGE", code)
	}
}

func TestSearchCursorCarriesNoPrivateQueryOrResultText(t *testing.T) {
	f := newSearchFixture(t)
	f.insert(doc("m-1").with(func(d *searchDoc) {
		d.accountID, d.mailboxIDs = "private-account-scope-id", "private-mailbox-scope-id"
		d.sender, d.subject = "Private Person private@example.com", "Private project"
	}), doc("m-2").with(func(d *searchDoc) {
		d.accountID, d.mailboxIDs = "private-account-scope-id", "private-mailbox-scope-id"
		d.subject, d.sortDate = "Private project two", -1
	}))
	request := f.request("private", 1, nil)
	request.Scope = SearchScope{AccountIDs: []string{"private-account-scope-id"},
		MailboxIDs: []string{"private-mailbox-scope-id"}}
	page := f.search(request)
	data, _ := base64.RawURLEncoding.DecodeString(*page.NextCursor)
	payload := string(data)
	if !strings.Contains(payload, `"version":4`) || !strings.Contains(payload, `"scopeFingerprint":`) {
		t.Fatalf("payload %s", payload)
	}
	for _, private := range []string{"private", "Private", "example.com", "private-account-scope-id"} {
		if strings.Contains(payload, private) {
			t.Errorf("the cursor carries %q: %s", private, payload)
		}
	}
}

func TestSearchConversationCursorPagesByTheWholeTuple(t *testing.T) {
	f := newSearchFixture(t)
	for i := range 5 {
		f.insert(doc(fmt.Sprintf("best-%d", i)).with(func(d *searchDoc) {
			d.threadID, d.subject, d.sortDate = fmt.Sprintf("thread-%d", i), fmt.Sprintf("Project %d", i), 100
		}), doc(fmt.Sprintf("latest-%d", i)).with(func(d *searchDoc) {
			d.threadID, d.subject, d.sortDate = fmt.Sprintf("thread-%d", i), "Other", float64(200-i)
		}))
	}
	conversations := func(cursor *string) SearchPage {
		request := f.request("project", 2, cursor)
		request.Mode = SearchConversations
		return f.search(request)
	}
	first := conversations(nil)
	second := conversations(first.NextCursor)
	third := conversations(second.NextCursor)
	all := append(append(messageIDs(first), messageIDs(second)...), messageIDs(third)...)
	slices.Sort(all)
	if len(first.Hits) != 2 || len(second.Hits) != 2 || len(third.Hits) != 1 || len(slices.Compact(all)) != 5 ||
		third.NextCursor != nil {
		t.Fatalf("conversation pages %v", all)
	}
	if code := f.refusal(f.request("project", 2, first.NextCursor)); code != searchquery.CodeStaleCursor {
		t.Fatalf("a conversation cursor in messages mode = %s, want STALE_CURSOR", code)
	}
	for field, value := range map[string]any{"activityDate": 0, "conversationID": "forged"} {
		tampered := mutatedCursor(t, *first.NextCursor, field, value)
		request := f.request("project", 2, &tampered)
		request.Mode = SearchConversations
		if code := f.refusal(request); code != searchquery.CodeInvalidCursor {
			t.Errorf("%s mutated = %s, want INVALID_CURSOR", field, code)
		}
	}
}

func TestSearchIndexStateRefusalsAreTyped(t *testing.T) {
	f := newSearchFixture(t)
	f.insert(doc("m-1").with(func(d *searchDoc) { d.subject = "Project" }))
	for state, want := range map[string]searchquery.ErrorCode{"rebuilding": searchquery.CodeRebuilding,
		"preparing": searchquery.CodeRebuilding, "unavailable": searchquery.CodeUnavailable} {
		if err := f.writer.ExecScript(context.Background(),
			"UPDATE mail_search_state SET state = '"+state+"'"); err != nil {
			t.Fatal(err)
		}
		if code := f.refusal(f.request("project", 50, nil)); code != want {
			t.Errorf("%s = %s, want %s", state, code, want)
		}
	}
}

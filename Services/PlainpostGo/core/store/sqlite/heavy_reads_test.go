//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// R5's rewrites of the heavy reads answer what Swift's statements (the core's before R5, kept here as references)
// answered, on the synthetic store plus rows made to sit on each rewrite's edges.

// heavyEdgeRows are messages whose identifiers and subjects sit on the rewrites' edges: Message-IDs with spaces,
// two bracket pairs, upper case, non-ASCII, JSON-escaped References, legacy threads, accountless messages.
const heavyEdgeRows = `
INSERT INTO messages (id, account_id, thread_id, subject, rfc_message_id, in_reply_to, references_json, sent_at, is_deleted,
                      from_email, mailbox_path, preview, smart_category) SELECT *, '', 'personal' FROM (VALUES
    ('edge-01', 'account-0', 'thread-edge', 'Re: Edge Root', '<Edge-Root@Example.com>', NULL, '[]', 1, 0, 'a@x', 'INBOX'),
    ('edge-02', 'account-0', 'thread-edge', 'Edge root', '  <edge-child@example.com> ', ' <EDGE-ROOT@example.com>', '[]', 2, 0, 'a@x', 'INBOX'),
    ('edge-03', 'account-1', 'thread-e3', 'Ünïcode subject', '<<double@example.com>>', NULL, '["<Edge-Root@Example.com>"]', 3, 0, 'a@x', 'INBOX'),
    ('edge-04', 'account-1', 'thread-e4', 'ÜNÏCODE SUBJECT', '<Émoji-ID@example.com>', NULL, '[" <slash\/id@example.com>"]', 4, 0, 'a@x', 'INBOX'),
    ('edge-05', NULL, 'thread-e5', 'Fwd: Edge root', '<plain@example.com>', '<double@example.com>', '[]', 5, 0, 'a@x', 'INBOX'),
    ('edge-06', NULL, NULL, 'lone', '<lone@example.com>', NULL, '["<a>","<b>","<émoji-id@example.com>"]', 6, 0, 'a@x', 'INBOX'),
    ('edge-07', 'account-0', 'thr_uid_7', 'Re: Edge root', '<legacy7@example.com>', NULL, '[]', 7, 0, 'a@x', 'INBOX'),
    ('edge-08', 'account-1', 'thr_uid_8', 'Ünïcode subject', '<legacy8@example.com>', NULL, '[]', 8, 0, 'a@x', 'INBOX'),
    ('edge-09', 'account-0', 'thrXuidX9', 'Edge root', '<tab	id@example.com>', NULL, 'not json', 9, 0, 'a@x', 'INBOX'),
    ('edge-10', 'account-1', 'thread-edge', 'Edge root', '<deleted@example.com>', '<edge-root@example.com>', '[]', 10, 1, 'a@x', 'INBOX'));
INSERT INTO threads (id, account_id, subject_normalized, participant_emails) VALUES
    ('thread-edge', 'account-0', 'edge root', ''), ('thr_uid_7', 'account-0', 'edge root', '');
INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES
    ('account-1', 'INBOX', 9, 1, 'edge-05'), ('account-0', 'INBOX', 9, 2, 'edge-06'), ('account-1', 'INBOX', 9, 3, 'edge-06');`

func seedHeavyEdges(t *testing.T) (writer, reader *DB) {
	t.Helper()
	writer, reader = seedHeavyReadStore(t, 3000)
	if err := writer.ExecScript(context.Background(), heavyEdgeRows); err != nil {
		t.Fatalf("seed: %v", err)
	}
	return writer, reader
}

// swiftMutedList is mutedListMessages before R5 (Swift's statement).
func swiftMutedList(t *testing.T, d *DB, roots []string, accounts store.AccountFilter) []store.MailboxListMessage {
	t.Helper()
	roots = sortedUnique(slices.DeleteFunc(slices.Clone(roots), func(r string) bool { return r == "" }))
	clause, accountArgs := accountClause(accounts, "m.account_id")
	normalized := func(expression string) string { return "plainpost_normalized_message_id(" + expression + ")" }
	sqlText := `WITH roots(root) AS (VALUES ` + strings.TrimSuffix(strings.Repeat("(?), ", len(roots)), ", ") + `),
            candidates AS (
                SELECT m.*, ` + conversationRank("m.", listWalk{}) + `
                FROM messages m
                WHERE m.is_deleted = 0 ` + clause + `
                  AND EXISTS (
                      SELECT 1 FROM roots r
                      WHERE instr(lower(COALESCE(m.rfc_message_id, '') || ' ' || COALESCE(m.in_reply_to, '') || ' '
                                        || replace(COALESCE(m.references_json, '[]'), '\/', '/')), r.root) > 0
                  )
                  AND (
                      ` + normalized("m.rfc_message_id") + ` IN (SELECT root FROM roots)
                      OR ` + normalized("m.in_reply_to") + ` IN (SELECT root FROM roots)
                      OR EXISTS (
                          SELECT 1 FROM json_each(CASE WHEN json_valid(m.references_json) THEN m.references_json ELSE '[]' END) ref
                          WHERE ` + normalized("ref.value") + ` IN (SELECT root FROM roots)
                      )
                  )
            )
            `
	ranked, rankedArgs := rankedConversationRows(listWalk{}, 500)
	rows, err := d.queryList(context.Background(), sqlText+ranked, append(append(toArgs(roots), accountArgs...), rankedArgs...)...)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestMutedListMatchesSwiftsStatement(t *testing.T) {
	_, reader := seedHeavyEdges(t)
	ctx := context.Background()
	rfcs, err := reader.queryStrings(ctx, `SELECT DISTINCT lower(trim(rfc_message_id, ' <>')) FROM messages
        WHERE rfc_message_id IS NOT NULL ORDER BY 1 LIMIT 400`)
	if err != nil {
		t.Fatal(err)
	}
	rootSets := [][]string{
		{"edge-root@example.com"},
		{"double@example.com", "émoji-id@example.com", "slash/id@example.com", "lone@example.com"},
		{"edge-child@example.com", "tab\tid@example.com", "a", "b", "Edge-Root@Example.com"},
		rfcs[:1], rfcs[:40], rfcs,
	}
	defer func(kept int) { mutedInstrRoots = kept }(mutedInstrRoots)
	for _, instrRoots := range []int{0, 1 << 30} { // mutedMayMatch's pass, then Swift's statement alone
		mutedInstrRoots = instrRoots
		for i, roots := range rootSets {
			for _, accounts := range []store.AccountFilter{store.AllAccounts(), store.OnlyAccounts("account-1")} {
				want := swiftMutedList(t, reader, roots, accounts)
				got, err := reader.MailboxPage(ctx, store.MailboxQuery{Kind: store.ListMuted, Roots: roots, Accounts: accounts, Limit: 500})
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("instr up to %d roots; roots %d, %+v: %d rows, Swift's %d", instrRoots, i, accounts, len(got), len(want))
				}
				if i < 2 && len(want) == 0 {
					t.Errorf("roots %d match nothing: the case shows nothing", i)
				}
			}
		}
	}
}

// swiftNotificationPage is NotificationMessageIDs before R5: each account's own page, merged.
func swiftNotificationPage(t *testing.T, d *DB, accounts []string, after *string, limit int) []string {
	t.Helper()
	seen := map[string]bool{}
	merged := []string{}
	for _, account := range sortedUnique(accounts) {
		predicates := []string{`m.is_deleted = 0`, accountOwnership}
		args := ownershipArgs(account)
		if after != nil {
			predicates = append(predicates, `m.id > ?`)
			args = append(args, *after)
		}
		ids, err := d.queryStrings(context.Background(), `SELECT m.id FROM messages m LEFT JOIN threads t ON t.id = m.thread_id
            WHERE `+strings.Join(predicates, " AND ")+` ORDER BY m.id LIMIT ?`, append(args, limit)...)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range ids {
			if !seen[id] {
				seen[id] = true
				merged = append(merged, id)
			}
		}
	}
	slices.Sort(merged)
	return merged[:min(len(merged), limit)]
}

func TestNotificationPageMatchesEachAccountsPageMerged(t *testing.T) {
	_, reader := seedHeavyEdges(t)
	ctx := context.Background()
	after := "message-00001500"
	for _, accounts := range [][]string{{"account-0"}, {"account-1"}, {"account-0", "account-1"}, {"account-1", "missing"},
		{"missing"}, {"account-1", "account-1"}} {
		for _, a := range []*string{nil, &after} {
			for _, limit := range []int{1, 7, 256} {
				want := swiftNotificationPage(t, reader, accounts, a, limit)
				got, err := reader.NotificationMessageIDs(ctx, store.OnlyAccounts(accounts...), a, limit)
				if err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(got, want) {
					t.Errorf("%v after %v limit %d: %v, want %v", accounts, a != nil, limit, got, want)
				}
			}
		}
	}
	// The accountless edge messages: edge-05 by its only account's copy, edge-06 (copies in two accounts) by none.
	got, err := reader.NotificationMessageIDs(ctx, store.OnlyAccounts("account-1"), nil, 256)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(got, "edge-05") || slices.Contains(got, "edge-06") {
		t.Errorf("account-1's page %v: edge-05 belongs, edge-06 doesn't", got)
	}
}

// swiftConversationOwners is conversationOwners before R5: per key.
func swiftConversationOwners(t *testing.T, d *DB, c ConversationQuery) ConversationOwners {
	t.Helper()
	ctx := context.Background()
	q := dbQuerier{d}
	out := ConversationOwners{Key: c.Key, AccountID: c.AccountID, Owners: []string{}}
	account := ""
	if c.AccountID != nil {
		account = *c.AccountID
	}
	var err error
	switch {
	case strings.HasPrefix(c.Key, "message_"):
		err = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages WHERE id = ?1 AND thread_id IS NULL)`,
			strings.TrimPrefix(c.Key, "message_")).Scan(&out.Exists)
	case strings.HasPrefix(c.Key, "legacy_subject_"):
		out.Owners, err = collect(ctx, q, `SELECT DISTINCT `+knowledgeAccountExpression+` AS owner
                FROM messages m WHERE plainpost_subject_matches(m.subject, ?1) AND owner IS NOT NULL`,
			[]any{strings.TrimPrefix(c.Key, "legacy_subject_")}, scanString)
		if err == nil {
			err = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages WHERE account_id = ?1
                    AND thread_id LIKE 'thr\_uid\_%' ESCAPE '\'
                    AND 'legacy_subject_' || plainpost_normalized_subject(subject) = ?2)`, account, c.Key).Scan(&out.Exists)
		}
	default:
		out.Owners, err = collect(ctx, q, `SELECT account_id FROM threads WHERE id = ?1 AND account_id IS NOT NULL
                UNION
                SELECT `+knowledgeAccountExpression+` FROM messages m
                WHERE (m.thread_id = ?1 OR m.id = ?1) AND `+knowledgeAccountExpression+` IS NOT NULL`,
			[]any{c.Key}, scanString)
		if err == nil {
			err = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM threads WHERE id = ?1)`, c.Key).Scan(&out.Exists)
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(out.Owners)
	out.Owners = slices.Compact(out.Owners)
	if c.AccountID != nil {
		var newest string
		switch err := q.QueryRowContext(ctx, `SELECT id FROM messages
                WHERE thread_id = ?1 AND account_id = ?2 AND is_deleted = 0
                ORDER BY sent_at IS NULL, sent_at DESC, id DESC LIMIT 1`, c.Key, account).Scan(&newest); err {
		case nil:
			out.NewestLiveMessageID = &newest
		case sql.ErrNoRows:
		default:
			t.Fatal(err)
		}
	}
	return out
}

func TestMessageOwnersMatchesAskingPerKey(t *testing.T) {
	_, reader := seedHeavyEdges(t)
	a0, a1, none := "account-0", "account-1", ""
	var conversations []ConversationQuery
	for _, key := range []string{"thread-edge", "thread-00000001", "thr_uid_7", "edge-06", "missing", "message_edge-06",
		"message_edge-01", "message_missing", "legacy_subject_edge root", "legacy_subject_ünïcode subject",
		"legacy_subject_ünïcode subject", "legacy_subject_team schedule discussion", "legacy_subject_nothing",
		"legacy_subject_"} {
		for _, account := range []*string{nil, &a0, &a1, &none} {
			conversations = append(conversations, ConversationQuery{Key: key, AccountID: account})
		}
	}
	for i := range 600 { // past a chunk
		conversations = append(conversations, ConversationQuery{Key: fmt.Sprintf("thread-%08d", i*3), AccountID: &a1})
	}
	threads := []string{"thread-edge", "missing", "thread-edge", "thr_uid_7"}
	for i := range 600 {
		threads = append(threads, fmt.Sprintf("thread-%08d", i))
	}
	labels := []string{"label-001", "missing", "label-001", "label-249"}
	got, err := reader.MessageOwners(context.Background(), MessageOwnersQuery{ThreadIDs: threads, LabelIDs: labels,
		Conversations: conversations})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Conversations) != len(conversations) {
		t.Fatalf("%d answers for %d keys", len(got.Conversations), len(conversations))
	}
	owned, existing := 0, 0
	for i, c := range conversations {
		want := swiftConversationOwners(t, reader, c)
		if !reflect.DeepEqual(got.Conversations[i], want) {
			t.Errorf("%q (%v): %+v, want %+v", c.Key, c.AccountID, got.Conversations[i], want)
		}
		owned += len(want.Owners)
		if want.Exists {
			existing++
		}
	}
	if owned == 0 || existing == 0 {
		t.Errorf("the keys show no owners (%d) or none exists (%d)", owned, existing)
	}
	if len(got.Threads) != 3+600 || got.Threads[0].ID != "thread-edge" || got.Threads[1].ID != "thread-edge" {
		t.Errorf("threads per entry: %d, first %+v", len(got.Threads), got.Threads[:2])
	}
	if len(got.Labels) != 3 || got.Labels[0].ID != "label-001" || got.Labels[2].ID != "label-249" {
		t.Errorf("labels per entry: %+v", got.Labels)
	}
}

func TestDraftAnswersMatchTheOrOfThreadAndMessageID(t *testing.T) {
	writer, reader := seedHeavyEdges(t)
	if err := writer.ExecScript(context.Background(), `
INSERT INTO drafts (id, payload_json, owner_account_id, ownership_kind) VALUES
    ('drf_only_thread', '{"sourceThreadID":{"rawValue":"thread-00000002"}}', 'account-0', 'account'),
    ('drf_only_reply', '{"inReplyTo":"<Edge-Root@Example.com>"}', 'account-0', 'account'),
    ('drf_both_same', '{"sourceThreadID":"thread-edge","inReplyTo":"<Edge-Root@Example.com>"}', 'account-0', 'account'),
    ('drf_ai_x', '{"sourceThreadID":"thread-edge"}', 'account-0', 'account'),
    ('drf_global', '{"sourceThreadID":"thread-edge"}', NULL, 'global');`); err != nil {
		t.Fatal(err)
	}
	ids, err := reader.queryStrings(context.Background(), `SELECT id FROM drafts ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := reader.DraftsByID(context.Background(), ids, true)
	if err != nil {
		t.Fatal(err)
	}
	answered := 0
	for _, draft := range got {
		want, err := reader.queryStrings(context.Background(), `SELECT m.id FROM drafts d JOIN messages m ON m.account_id = d.owner_account_id
            WHERE d.id = ?1 AND substr(d.id, 1, 7) <> 'drf_ai_'
              AND (m.thread_id = `+fmt.Sprintf(sourceThreadSQL, "d.payload_json")+`
                   OR m.rfc_message_id = json_extract(d.payload_json, '$.inReplyTo'))
            ORDER BY m.id`, draft.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(nonNilStrings(draft.AnsweredMessageIDs), want) {
			t.Errorf("%s answers %v, want %v", draft.ID, draft.AnsweredMessageIDs, want)
		}
		answered += len(want)
	}
	if answered == 0 {
		t.Error("no draft answers anything: the case shows nothing")
	}
}

func TestMessageCountsReadOneSnapshot(t *testing.T) {
	_, reader := seedHeavyEdges(t)
	ctx := context.Background()
	accounts := []string{"account-0", "account-1", "missing", "account-0"}
	active, perAccount, err := reader.MessageCounts(ctx, accounts)
	if err != nil {
		t.Fatal(err)
	}
	wantActive, err := reader.ActiveMessageCount(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if active != wantActive {
		t.Errorf("active %d, want %d", active, wantActive)
	}
	for i, account := range accounts {
		want, err := reader.AccountActiveMessageCount(ctx, account)
		if err != nil {
			t.Fatal(err)
		}
		if perAccount[i] != want {
			t.Errorf("%s: %d, want %d", account, perAccount[i], want)
		}
	}
	var traced []string
	reader.trace = func(query string, _ []any) { traced = append(traced, query) }
	defer func() { reader.trace = nil }()
	if _, _, err := reader.MessageCounts(ctx, accounts); err != nil {
		t.Fatal(err)
	}
	if len(traced) != 2+len(accounts) {
		t.Errorf("%d statements in the transaction, want the guard, the total and one per account", len(traced))
	}
}

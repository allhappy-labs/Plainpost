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

	"github.com/allhappy-labs/plainpost/services/core/policy/threading"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// The header rule's upkeep (Spec A phase 5, decision 10; P5-h1a): a joined broken chain moves its messages through
// the ID-change transaction (thread rows, search documents, reply drafts, the change log with each move), a cycle
// tops at its smallest Message-ID, and the existing-rows pass threads an ImportPending copy (legacy thr_uid_ threads
// included) once per account. Every arrival order of the threading-v1 cases is core/engine/device's
// TestThreadingVectorsInEveryArrivalOrder; Gmail's threads (P5-h1b) are threading_provider_test.go's.

const threadAccount = "acc-thread"

func thr(rfc string) string { return threading.ThreadID(threadAccount, rfc, "", nil, "", "") }

// threadMessage is a page's message with the headers the rule reads.
func threadMessage(uid uint32, rfc, inReplyTo string, references []string, from string) store.IncomingMessage {
	m := store.IncomingMessage{UID: uid, ID: "msg_" + strings.Trim(rfc, "<>@.") + "_" + fmt.Sprint(uid), FromEmail: from,
		Subject: "Re: Plans", Preview: "p", BodyText: "body " + rfc, SmartCategory: "personal", References: references,
		To: []string{"me@example.com"}, ThreadSubject: "plans", Participants: []string{from, "me@example.com"},
		SearchIdentifiers: []string{rfc}}
	if rfc != "" {
		m.RFCMessageID = &rfc
	}
	if inReplyTo != "" {
		m.InReplyTo = &inReplyTo
	}
	return m
}

func commitThreadPage(t *testing.T, db *DB, messages ...store.IncomingMessage) store.SyncPageResult {
	t.Helper()
	result, err := db.CommitSyncPage(context.Background(), store.SyncPageCommit{AccountID: threadAccount, MailboxPath: "INBOX",
		UIDValidity: 1, Messages: messages, Cursor: store.MailboxSyncCursor{UIDValidity: 1}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func threadOfMessage(t *testing.T, db *DB, id string) string {
	t.Helper()
	var thread sql.NullString
	if err := db.db.QueryRow(`SELECT thread_id FROM messages WHERE id = ?`, id).Scan(&thread); err != nil {
		t.Fatalf("%s: %v", id, err)
	}
	return thread.String
}

func queryStrings(t *testing.T, db *DB, query string, args ...any) []string {
	t.Helper()
	rows, err := db.db.Query(query, args...)
	if err != nil {
		t.Fatal(err)
	}
	out, err := scanStrings(rows)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func draftPayload(t *testing.T, db *DB, id string) string {
	t.Helper()
	var payload string
	if err := db.db.QueryRow(`SELECT payload_json FROM drafts WHERE id = ?`, id).Scan(&payload); err != nil {
		t.Fatalf("draft %s: %v", id, err)
	}
	return payload
}

func rethreads(t *testing.T, db *DB, after int64) []store.Change {
	t.Helper()
	changes, err := db.ChangesSince(context.Background(), after, 10_000)
	if err != nil {
		t.Fatal(err)
	}
	var out []store.Change
	for _, c := range changes {
		if c.Kind == store.ChangeRethreaded {
			out = append(out, c)
		}
	}
	return out
}

func lastSeq(t *testing.T, db *DB) int64 {
	t.Helper()
	var seq int64
	if err := db.db.QueryRow(`SELECT COALESCE(MAX(seq), 0) FROM core_changes`).Scan(&seq); err != nil {
		t.Fatal(err)
	}
	return seq
}

func TestAJoinedBrokenChainMovesItsMessagesInOneTransaction(t *testing.T) {
	db := openStore(t, t.TempDir(), store.Writer)
	// c and d name only their direct parents, and b isn't stored yet: the formula keeps them in thr(<b>).
	c := threadMessage(3, "<c@x>", "<b@x>", nil, "carol@example.com")
	d := threadMessage(4, "<d@x>", "<c@x>", nil, "dan@example.com")
	commitThreadPage(t, db, c, d)
	if threadOfMessage(t, db, c.ID) != thr("<b@x>") || threadOfMessage(t, db, d.ID) != thr("<b@x>") {
		t.Fatal("the chain under b isn't in thr(<b>)")
	}
	old := thr("<b@x>")
	held := []string{
		// A send intent, a send request and an intent-journal entry each hold the draft's content hash (and a Send
		// Later delivery may, where the core doesn't see it).
		`INSERT INTO direct_send_intents (draft_id, content_hash, account_id, state, created_at, updated_at) VALUES ('drf_sending', 'h', '` + threadAccount + `', 'submitting', 0, 0)`,
		`INSERT INTO send_requests (id, payload_json, owner_account_id, ownership_kind) VALUES ('req_1', '{"draftID":"drf_requested","status":"pending"}', '` + threadAccount + `', 'account')`,
		`INSERT INTO mail_intent_journal (operation_id, account_id, kind, state, draft_id, created_at, updated_at) VALUES ('` + strings.Repeat("a", 36) + `', '` + threadAccount + `', 'save_draft', 'pending', 'drf_journaled', 0, 0)`,
	}
	for _, statement := range append(held,
		draftSQL("drf_plain", threadAccount, `"sourceThreadID":"`+old+`","inReplyTo":"<c@x>"`),
		draftSQL("drf_raw", threadAccount, `"sourceThreadID":{"rawValue":"`+old+`"},"inReplyTo":"<d@x>"`),
		draftSQL("drf_sending", threadAccount, `"sourceThreadID":"`+old+`","inReplyTo":"<c@x>"`),
		draftSQL("drf_requested", threadAccount, `"sourceThreadID":"`+old+`","inReplyTo":"<c@x>"`),
		draftSQL("drf_journaled", threadAccount, `"sourceThreadID":"`+old+`","inReplyTo":"<c@x>"`),
		draftSQL("drf_later", threadAccount, `"sourceThreadID":"`+old+`","inReplyTo":"<c@x>","scheduledSendAt":805000000`),
		draftSQL("drf_new", threadAccount, `"inReplyTo":"<c@x>"`),
		draftSQL("drf_other", "acc-other", `"sourceThreadID":"`+old+`","inReplyTo":"<c@x>"`),
	) {
		mustExec(t, db.db, statement)
	}
	before := lastSeq(t, db)

	// b arrives, naming a (not stored): c and d now top at b, whose formula is a's.
	b := threadMessage(2, "<b@x>", "<a@x>", []string{"<a@x>"}, "bob@example.com")
	result := commitThreadPage(t, db, b)
	want := thr("<a@x>")
	for _, id := range []string{b.ID, c.ID, d.ID} {
		if got := threadOfMessage(t, db, id); got != want {
			t.Errorf("%s: %s, want %s", id, got, want)
		}
	}
	if !slices.Contains(result.Changed, c.ID) || !slices.Contains(result.Changed, d.ID) {
		t.Errorf("the page's changed messages %v leave out the moved ones", result.Changed)
	}

	// Thread rows: the old one went with its last message, the new one has every member's participants.
	if got := queryStrings(t, db, `SELECT id FROM threads WHERE account_id = ? ORDER BY id`, threadAccount); !reflect.DeepEqual(got, []string{want}) {
		t.Errorf("thread rows %v, want only %s", got, want)
	}
	participants := queryStrings(t, db, `SELECT participant_emails FROM threads WHERE id = ?`, want)
	for _, p := range []string{"bob@example.com", "carol@example.com", "dan@example.com", "me@example.com"} {
		if len(participants) != 1 || !strings.Contains(participants[0], p) {
			t.Errorf("thread participants %v miss %s", participants, p)
		}
	}
	if stale := queryStrings(t, db, `SELECT d.message_id FROM mail_search_documents d JOIN messages m ON m.id = d.message_id
        WHERE d.thread_id IS NOT m.thread_id`); len(stale) > 0 {
		t.Errorf("search documents off their messages' threads: %v", stale)
	}

	// The log: one rethreaded entry per moved message with its move (b is new: not a move), then the drafts.
	changes, err := db.ChangesSince(context.Background(), before, 100)
	if err != nil {
		t.Fatal(err)
	}
	var moves []store.ChangeDetail
	var drafts []string
	for _, change := range changes {
		switch change.Kind {
		case store.ChangeRethreaded:
			if change.Detail == nil || !reflect.DeepEqual(change.IDs, []string{change.Detail.Message}) {
				t.Fatalf("rethreaded %v without its move", change)
			}
			moves = append(moves, *change.Detail)
		case ChangeDraftSaved:
			drafts = append(drafts, change.IDs...)
		}
	}
	wantMoves := []store.ChangeDetail{{Message: c.ID, From: &old, To: want}, {Message: d.ID, From: &old, To: want}}
	if !reflect.DeepEqual(moves, wantMoves) {
		t.Errorf("moves %+v, want %+v", moves, wantMoves)
	}
	if !reflect.DeepEqual(drafts, []string{"drf_plain", "drf_raw"}) {
		t.Errorf("drafts saved %v, want drf_plain and drf_raw", drafts)
	}

	// The reply drafts follow, each in its own encoding; a held draft, one without a thread and another account's
	// stay as they were.
	if got := draftPayload(t, db, "drf_plain"); !strings.Contains(got, `"sourceThreadID":"`+want+`"`) || !strings.Contains(got, `"inReplyTo":"<c@x>"`) {
		t.Errorf("drf_plain: %s", got)
	}
	if got := draftPayload(t, db, "drf_raw"); !strings.Contains(got, `"sourceThreadID":{"rawValue":"`+want+`"}`) {
		t.Errorf("drf_raw: %s", got)
	}
	for _, id := range []string{"drf_sending", "drf_requested", "drf_journaled", "drf_later", "drf_other"} {
		if got := draftPayload(t, db, id); !strings.Contains(got, old) {
			t.Errorf("%s was rewritten: %s", id, got)
		}
	}
	if got := draftPayload(t, db, "drf_new"); strings.Contains(got, "sourceThreadID") {
		t.Errorf("drf_new got a thread: %s", got)
	}

	// The root arrives: its thread is the one its descendants already have, so nothing moves.
	before = lastSeq(t, db)
	a := threadMessage(1, "<a@x>", "", nil, "ann@example.com")
	commitThreadPage(t, db, a)
	if got := threadOfMessage(t, db, a.ID); got != want {
		t.Errorf("a: %s, want %s", got, want)
	}
	if moved := rethreads(t, db, before); len(moved) > 0 {
		t.Errorf("the root moved %v", moved)
	}
	assertStoredIDsArePure(t, db, threadAccount)
}

func draftSQL(id, account, members string) string {
	return `INSERT INTO drafts (id, payload_json, owner_account_id, ownership_kind) VALUES ('` + id + `', '{"id":"` + id +
		`","accountID":"` + account + `",` + members + `}', '` + account + `', 'account')`
}

// assertStoredIDsArePure: every stored message of the account has the rule's thread ID and header ID over the
// account's set (a Direct account: its provider thread IDs count).
func assertStoredIDsArePure(t *testing.T, db *DB, account string) {
	t.Helper()
	if err := providerRuleIsPure(db, account); err != nil {
		t.Fatal(err)
	}
}

func TestACycleIsThreadedByItsSmallestMessageID(t *testing.T) {
	db := openStore(t, t.TempDir(), store.Writer)
	// <m2> names <m1> and <m1> names <m3>, which names <m2>: whichever arrives last closes the cycle.
	commitThreadPage(t, db, threadMessage(1, "<m2@x>", "<m1@x>", nil, "a@example.com"))
	commitThreadPage(t, db, threadMessage(2, "<m3@x>", "<m2@x>", nil, "b@example.com"))
	commitThreadPage(t, db, threadMessage(3, "<tail@x>", "<m3@x>", nil, "c@example.com"))
	commitThreadPage(t, db, threadMessage(4, "<m1@x>", "<m3@x>", nil, "d@example.com"))
	assertStoredIDsArePure(t, db, threadAccount)
	// The top is <m1>, whose formula names its In-Reply-To.
	want := threading.ThreadID(threadAccount, "<m1@x>", "<m3@x>", nil, "Re: Plans", "d@example.com")
	if got := queryStrings(t, db, `SELECT DISTINCT thread_id FROM messages`); !reflect.DeepEqual(got, []string{want}) {
		t.Fatalf("threads %v, want all in %s", got, want)
	}
}

// importPendingCopy seeds rows as ImportPending copies Swift's (the app DB's columns only, the formula's IDs, legacy
// per-UID threads, a row without a thread), with their thread rows and search documents, and a reply draft.
func importPendingCopy(t *testing.T, db *DB, account string) {
	t.Helper()
	message := func(id, thread, rfc, irt, references, from, subject string, sent int) string {
		value := func(v string) string {
			if v == "" {
				return "NULL"
			}
			return "'" + v + "'"
		}
		if references == "" {
			references = "[]"
		}
		return fmt.Sprintf(`INSERT INTO messages (id, account_id, thread_id, from_email, subject, preview, smart_category,
            sent_at, rfc_message_id, in_reply_to, references_json, to_emails) VALUES ('%s', '%s', %s, '%s', '%s', 'p',
            'personal', %d, %s, %s, '%s', 'me@example.com')`, id, account, value(thread), from, subject, sent, value(rfc),
			value(irt), references)
	}
	formula := func(rfc, irt string, references []string, subject, from string) string {
		return threading.ThreadID(account, rfc, irt, references, subject, from)
	}
	statements := []string{
		// Legacy per-UID threads (no reply headers): two from Ann about the invoice, one from Bob.
		message(account+"_l1", "thr_uid_1", "", "", "", "ann@example.com", "Invoice", 10),
		message(account+"_l2", "thr_uid_2", "", "", "", "ann@example.com", "RE: invoice", 20),
		message(account+"_l3", "thr_uid_3", "", "", "", "bob@example.com", "Lunch", 30),
		// A chain the formula broke: c names only b.
		message(account+"_a", formula("<a@x>", "", nil, "Plans", "ann@example.com"), "<a@x>", "", "", "ann@example.com", "Plans", 40),
		message(account+"_b", formula("<b@x>", "<a@x>", []string{"<a@x>"}, "Re: Plans", "bob@example.com"), "<b@x>", "<a@x>",
			`["<a@x>"]`, "bob@example.com", "Re: Plans", 50),
		message(account+"_c", formula("<c@x>", "<b@x>", nil, "Re: Plans", "carol@example.com"), "<c@x>", "<b@x>", "",
			"carol@example.com", "Re: Plans", 60),
		// No thread at all.
		message(account+"_n", "", "<n@x>", "", "", "nina@example.com", "Hello", 70),
		draftSQL(account+"_drf", account, `"sourceThreadID":{"rawValue":"`+formula("<c@x>", "<b@x>", nil, "Re: Plans", "carol@example.com")+`"},"inReplyTo":"<c@x>"`),
	}
	for _, statement := range statements {
		mustExec(t, db.db, statement)
	}
	err := db.Update(context.Background(), func(tx *sql.Tx) error {
		ids, err := scanStringsQuery(context.Background(), tx, `SELECT id FROM messages WHERE account_id = ? ORDER BY id`, account)
		if err != nil {
			return err
		}
		for _, id := range ids {
			var thread sql.NullString
			var from, subject string
			if err := tx.QueryRow(`SELECT thread_id, from_email, subject FROM messages WHERE id = ?`, id).Scan(&thread, &from, &subject); err != nil {
				return err
			}
			if thread.Valid {
				if err := mergeThreadRow(context.Background(), tx, thread.String, account, threading.NormalizedSubject(subject),
					[]string{from, "me@example.com"}, true); err != nil {
					return err
				}
			}
			if err := refreshSearchIfIndexable(context.Background(), tx, id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestTheExistingRowsPassThreadsAnImportPendingCopy(t *testing.T) {
	for _, batch := range []int{500, 2} {
		t.Run(fmt.Sprintf("batch %d", batch), func(t *testing.T) {
			defer func(previous int) { threadPassBatch = previous }(threadPassBatch)
			threadPassBatch = batch
			db := openStore(t, t.TempDir(), store.Writer)
			ctx := context.Background()
			importPendingCopy(t, db, threadAccount)
			importPendingCopy(t, db, "acc-untouched")
			untouched := queryStrings(t, db, `SELECT id || ' ' || COALESCE(thread_id, '') FROM messages WHERE account_id = 'acc-untouched' ORDER BY id`)
			before := lastSeq(t, db)

			seq, err := db.ThreadStoredMail(ctx, threadAccount)
			if err != nil {
				t.Fatal(err)
			}
			if seq == 0 || seq != lastSeq(t, db) {
				t.Errorf("the pass returned seq %d, the log ends at %d", seq, lastSeq(t, db))
			}
			assertStoredIDsArePure(t, db, threadAccount)
			fallback := threading.ThreadID(threadAccount, "", "", nil, "Invoice", "ann@example.com")
			if threadOfMessage(t, db, threadAccount+"_l1") != fallback || threadOfMessage(t, db, threadAccount+"_l2") != fallback {
				t.Errorf("Ann's legacy invoice messages aren't one thread %s", fallback)
			}
			root := threading.ThreadID(threadAccount, "<a@x>", "", nil, "Plans", "ann@example.com")
			if threadOfMessage(t, db, threadAccount+"_c") != root {
				t.Errorf("c isn't in its chain's thread %s", root)
			}

			// The legacy thread rows and the broken chain's are gone; every remaining row names messages.
			if got := queryStrings(t, db, `SELECT id FROM threads WHERE account_id = ? AND id NOT IN (SELECT thread_id FROM messages WHERE thread_id IS NOT NULL)`, threadAccount); len(got) > 0 {
				t.Errorf("thread rows without messages: %v", got)
			}
			if got := queryStrings(t, db, `SELECT DISTINCT m.thread_id FROM messages m WHERE m.account_id = ? AND NOT EXISTS (SELECT 1 FROM threads t WHERE t.id = m.thread_id)`, threadAccount); len(got) > 0 {
				t.Errorf("threads without a row: %v", got)
			}
			if stale := queryStrings(t, db, `SELECT d.message_id FROM mail_search_documents d JOIN messages m ON m.id = d.message_id
                WHERE d.thread_id IS NOT m.thread_id`); len(stale) > 0 {
				t.Errorf("search documents off their messages' threads: %v", stale)
			}

			// Each move is logged with its from (none for the threadless row) and to.
			moves := map[string]store.ChangeDetail{}
			for _, change := range rethreads(t, db, before) {
				moves[change.Detail.Message] = *change.Detail
			}
			legacy := "thr_uid_1"
			if got := moves[threadAccount+"_l1"]; got.From == nil || *got.From != legacy || got.To != fallback {
				t.Errorf("l1's move %+v", got)
			}
			if got, ok := moves[threadAccount+"_n"]; !ok || got.From != nil {
				t.Errorf("the threadless row's move %+v", got)
			}
			if _, ok := moves[threadAccount+"_a"]; ok {
				t.Error("a, already on the rule's thread, moved")
			}
			if len(moves) != 5 { // l1, l2, l3, c, n
				t.Errorf("moves %v, want l1, l2, l3, c and n", moves)
			}
			if got := draftPayload(t, db, threadAccount+"_drf"); !strings.Contains(got, `{"rawValue":"`+root+`"}`) {
				t.Errorf("the reply draft didn't follow c: %s", got)
			}

			// Once per account: a second run finds the marker and logs nothing; the other account is as it was.
			after := lastSeq(t, db)
			if seq, err := db.ThreadStoredMail(ctx, threadAccount); err != nil || seq != 0 || lastSeq(t, db) != after {
				t.Errorf("a second pass: seq %d, err %v, log %d → %d", seq, err, after, lastSeq(t, db))
			}
			if got := queryStrings(t, db, `SELECT id || ' ' || COALESCE(thread_id, '') FROM messages WHERE account_id = 'acc-untouched' ORDER BY id`); !reflect.DeepEqual(got, untouched) {
				t.Errorf("the other account's rows changed: %v", got)
			}
		})
	}
}

func TestThePassWaitsForAnAccountWithMail(t *testing.T) {
	db := openStore(t, t.TempDir(), store.Writer)
	ctx := context.Background()
	if seq, err := db.ThreadStoredMail(ctx, threadAccount); err != nil || seq != 0 {
		t.Fatalf("an empty account: seq %d, err %v", seq, err)
	}
	if got := queryStrings(t, db, `SELECT key FROM core_store_meta WHERE key LIKE 'thread_pass:%'`); len(got) > 0 {
		t.Fatalf("an empty account got a marker %v: rows copied in later would never be threaded", got)
	}
	importPendingCopy(t, db, threadAccount)
	if seq, err := db.ThreadStoredMail(ctx, threadAccount); err != nil || seq == 0 {
		t.Fatalf("the copied rows: seq %d, err %v", seq, err)
	}
	assertStoredIDsArePure(t, db, threadAccount)
}

func TestThePassThreadsANodeBackedAccountsExistingRows(t *testing.T) {
	db := openStore(t, t.TempDir(), store.Writer)
	importPendingCopy(t, db, threadAccount)
	mmNodeBacked(t, db, threadAccount, mmNode, threadNodeLogical, "node")
	if seq, err := db.ThreadStoredMail(context.Background(), threadAccount); err != nil || seq == 0 {
		t.Fatalf("seq %d, err %v", seq, err)
	}
	assertStoredIDsArePure(t, db, threadAccount)
}

func TestTheParentLinkIsDerivedFromTheStoredHeaders(t *testing.T) {
	db := openStore(t, t.TempDir(), store.Writer)
	for _, statement := range []string{
		`INSERT INTO messages (id, from_email, subject, preview, smart_category, in_reply_to, references_json) VALUES
            ('irt', 'a', 's', 'p', 'c', '<p@x>', '["<r@x>","<q@x>"]'),
            ('refs', 'a', 's', 'p', 'c', NULL, '["<r@x>","<q\/x@x>"]'),
            ('empty', 'a', 's', 'p', 'c', '', '[]'),
            ('garbage', 'a', 's', 'p', 'c', NULL, 'not json'),
            ('object', 'a', 's', 'p', 'c', NULL, '{"a":1}')`,
	} {
		mustExec(t, db.db, statement)
	}
	got := queryStrings(t, db, `SELECT id || '=' || COALESCE(parent_rfc_message_id, '-') FROM messages ORDER BY id`)
	want := []string{"empty=-", "garbage=-", "irt=<p@x>", "object=-", "refs=<q/x@x>"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parent links %v, want %v", got, want)
	}
	for _, c := range []struct {
		irt  string
		refs []string
	}{{"<p@x>", []string{"<r@x>", "<q@x>"}}, {"", []string{"<r@x>", "<q/x@x>"}}} {
		if link := threading.ParentLink(c.irt, c.refs); !slices.Contains(want, "irt="+link) && !slices.Contains(want, "refs="+link) {
			t.Errorf("threading.ParentLink(%q, %v) = %q disagrees with the column", c.irt, c.refs, link)
		}
	}
}

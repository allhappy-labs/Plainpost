//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/triage"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// fixtureContext is core-api-v1's triageContext as the fixture spells it (the store doesn't depend on core/api).
type fixtureContext struct {
	Splits    []triage.Split `json:"splits"`
	Overrides []struct {
		Address   string  `json:"address"`
		Target    string  `json:"target"`
		UpdatedAt float64 `json:"updatedAt"`
	} `json:"overrides"`
	SmartInboxEnabled bool `json:"smartInboxEnabled"`
	Accounts          []struct {
		AccountID string `json:"accountID"`
		Address   string `json:"address"`
	} `json:"accounts"`
	Returns []struct {
		AccountID     string   `json:"accountID"`
		RFCMessageIDs []string `json:"rfcMessageIDs"`
		ReturnedAt    float64  `json:"returnedAt"`
	} `json:"returns"`
	Now      float64 `json:"now"`
	TimeZone string  `json:"timeZone"`
}

func (f fixtureContext) triage(t testing.TB) TriageContext {
	t.Helper()
	loc, err := time.LoadLocation(f.TimeZone)
	if err != nil {
		t.Fatal(err)
	}
	out := TriageContext{Splits: f.Splits, SmartInboxEnabled: f.SmartInboxEnabled, Now: time.Unix(int64(f.Now), 0).In(loc),
		Location: loc}
	for _, o := range f.Overrides {
		out.Overrides = append(out.Overrides, triage.Override{Address: o.Address, Target: o.Target,
			UpdatedAt: time.Unix(int64(o.UpdatedAt), 0).UTC()})
	}
	for _, a := range f.Accounts {
		out.Accounts = append(out.Accounts, TriageAccount{AccountID: a.AccountID, Address: a.Address})
	}
	for _, r := range f.Returns {
		for _, id := range r.RFCMessageIDs {
			out.Returns = append(out.Returns, ReminderReturn{AccountID: r.AccountID, RFCMessageID: id, ReturnedAt: r.ReturnedAt})
		}
	}
	return out
}

// splitFixture is testdata/query-fixture-split-expected.json: the triage context the Swift builder read and what
// today's Swift store answers (Tests/PlainpostDBTests/CoreSplitQueryFixtureTests.swift writes it).
type splitFixture struct {
	Context fixtureContext `json:"context"`
	Cases   []struct {
		Name       string              `json:"name"`
		Op         string              `json:"op"`
		Legacy     bool                `json:"legacy"`
		SplitID    string              `json:"splitID"`
		Accounts   store.AccountFilter `json:"accounts"`
		Query      string              `json:"query"`
		Limit      int                 `json:"limit"`
		Path       string              `json:"path"`
		MessageIDs []string            `json:"messageIDs"`
		AccountIDs *[]string           `json:"accountIDs"`
		Overlay    struct {
			Hidden []string `json:"hidden"`
			Seen   []struct {
				MessageID string `json:"messageID"`
				Seen      bool   `json:"seen"`
			} `json:"seen"`
		} `json:"overlay"`
		Result json.RawMessage `json:"result"`
		Error  string          `json:"error"`
	} `json:"cases"`
}

func loadSplitFixture(t testing.TB) splitFixture {
	t.Helper()
	text, err := os.ReadFile("testdata/query-fixture-split-expected.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture splitFixture
	if err := json.Unmarshal(text, &fixture); err != nil {
		t.Fatal(err)
	}
	return fixture
}

// splitSeededStore is a writer with testdata/query-fixture-split-seed.sql.
func splitSeededStore(t *testing.T) *DB {
	t.Helper()
	db := openStore(t, t.TempDir(), store.Writer)
	seed, err := os.ReadFile("testdata/query-fixture-split-seed.sql")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Update(context.Background(), func(tx *sql.Tx) error {
		return execAppScript(context.Background(), tx, string(seed))
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	return db
}

// TestSplitQueriesMatchSwiftStore runs every case of the Swift dump through the Go triage queries, given the context
// Swift's builder read, over the same rows, and compares the answers as JSON values. The legacy cases run after the
// memberships are deleted, as Swift's did.
func TestSplitQueriesMatchSwiftStore(t *testing.T) {
	requireSQLite(t)
	fixture := loadSplitFixture(t)
	if len(fixture.Cases) < 60 || len(fixture.Context.Splits) != 9 || len(fixture.Context.Returns) == 0 {
		t.Fatalf("the fixture has %d cases and %d splits", len(fixture.Cases), len(fixture.Context.Splits))
	}
	db := splitSeededStore(t)
	checkSplitFixture(t, fixture, db, fixture.Context.triage(t))
}

// TestSplitQueriesAnswerTheSameFromStoredDefinitions (P6-u2): with the fixture's splits, overrides and returns
// written as the core's own definitions (DefinitionWrite's ops), a context that leaves them out answers every case as
// Swift's inline context did.
func TestSplitQueriesAnswerTheSameFromStoredDefinitions(t *testing.T) {
	requireSQLite(t)
	fixture := loadSplitFixture(t)
	db := splitSeededStore(t)
	inline := fixture.Context.triage(t)
	var ops []DefinitionOp
	for i, s := range fixture.Context.Splits {
		ops = append(ops, DefinitionOp{PutSplit: &StoredSplit{Split: s, UpdatedAt: 1_700_000_000 + float64(i)}})
	}
	for _, o := range fixture.Context.Overrides {
		ops = append(ops, DefinitionOp{SetOverride: &StoredOverride{Address: o.Address, Target: o.Target, UpdatedAt: o.UpdatedAt}})
	}
	for i, r := range fixture.Context.Returns {
		ops = append(ops, DefinitionOp{PutReturn: &StoredReminderReturn{JobID: fmt.Sprintf("job-%02d", i), AccountID: r.AccountID,
			RFCMessageIDs: r.RFCMessageIDs, Subject: "S", Sender: "s@x", ReturnedAt: r.ReturnedAt}})
	}
	// A seen return is no return: the triage reads only unseen ones.
	ops = append(ops,
		DefinitionOp{PutReturn: &StoredReminderReturn{JobID: "job-seen", AccountID: "acc-a", RFCMessageIDs: []string{"<a01@x>"},
			Subject: "S", Sender: "s@x", ReturnedAt: 1_700_009_999}},
		DefinitionOp{MarkSeen: &ReturnSeen{JobID: "job-seen", SeenAt: 1_700_010_000}})
	if _, _, err := db.ApplyDefinitionOps(context.Background(), ops); err != nil {
		t.Fatal(err)
	}
	stored := TriageContext{Stored: TriageParts{Splits: true, Overrides: true, Returns: true},
		SmartInboxEnabled: inline.SmartInboxEnabled, Accounts: inline.Accounts, Now: inline.Now, Location: inline.Location}
	checkSplitFixture(t, fixture, db, stored)
}

// checkSplitFixture runs every case of the Swift dump through the Go triage queries with tc, over db's rows.
func checkSplitFixture(t *testing.T, fixture splitFixture, db *DB, tc TriageContext) {
	ctx := context.Background()
	ops := map[string]bool{}
	legacy := false
	for _, c := range fixture.Cases {
		if c.Legacy && !legacy {
			legacy = true
			if _, err := db.db.ExecContext(ctx, `DELETE FROM mailbox_messages`); err != nil {
				t.Fatal(err)
			}
		} else if !c.Legacy && legacy {
			t.Fatalf("%s: a membership case after the legacy ones", c.Name)
		}
		ops[c.Op] = true
		t.Run(c.Name, func(t *testing.T) {
			var got any
			var err error
			switch c.Op {
			case "splitPage":
				got, err = db.SplitPage(ctx, SplitQuery{Triage: tc, Accounts: c.Accounts, Query: c.Query, SplitID: c.SplitID, Limit: c.Limit})
			case "splitCount":
				got, err = db.SplitMessageCount(ctx, SplitQuery{Triage: tc, Accounts: c.Accounts, Query: c.Query, SplitID: c.SplitID})
			case "splitCounts":
				overlay := SplitCountOverlay{Hidden: c.Overlay.Hidden, Seen: map[string]bool{}}
				for _, s := range c.Overlay.Seen {
					overlay.Seen[s.MessageID] = s.Seen
				}
				var counts []SplitTabCount
				counts, err = db.SplitCounts(ctx, tc, c.Accounts, c.Query, overlay)
				var tabs []SplitTabCount
				var all int
				if err == nil {
					tabs, all = splitTabsAndAll(t, counts)
				}
				// All is the plain Inbox's unread conversations (the Swift dump predates it).
				if err == nil && len(overlay.Hidden) == 0 && len(overlay.Seen) == 0 {
					inbox, inboxErr := db.UnreadConversationCount(ctx, "INBOX", c.Accounts, c.Query)
					if inboxErr != nil {
						t.Fatal(inboxErr)
					}
					if all != inbox {
						t.Errorf("All counts %d, the Inbox %d", all, inbox)
					}
				}
				list := []map[string]any{}
				for _, count := range tabs {
					list = append(list, map[string]any{"splitID": count.SplitID, "unread": count.Unread})
				}
				got = list
			case "splitAssignments":
				var assignments []SplitAssignment
				assignments, err = db.SplitAssignments(ctx, tc, c.MessageIDs)
				list := []map[string]any{}
				for _, a := range assignments {
					list = append(list, map[string]any{"messageID": a.MessageID, "splitID": a.SplitID, "shownInImportant": a.ShownInImportant})
				}
				got = list
			case "unknownCategoryMessages":
				got, err = db.UnknownCategoryMessages(ctx, tc, c.MessageIDs)
			case "autoDoneCandidates":
				var accounts []string
				if c.AccountIDs != nil {
					accounts = append([]string{}, *c.AccountIDs...)
				}
				var candidates []AutoDoneCandidate
				candidates, err = db.AutoDoneCandidates(ctx, tc, c.Limit, accounts)
				list := []map[string]any{}
				for _, a := range candidates {
					list = append(list, map[string]any{"messageID": a.MessageID, "accountID": a.AccountID, "labelID": a.LabelID})
				}
				got = list
			case "mailboxPageChips":
				var rows []store.MailboxListMessage
				rows, err = db.MailboxPage(ctx, store.MailboxQuery{Kind: store.ListMailbox, Path: c.Path, Accounts: c.Accounts, Limit: c.Limit})
				if err == nil {
					err = db.ReminderChips(ctx, tc, rows)
				}
				got = rows
			default:
				t.Fatalf("unknown op %q", c.Op)
			}
			if c.Error != "" {
				if err == nil {
					t.Fatalf("Swift failed (%s); Go answered %s", c.Error, mustJSON(t, got))
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !sameJSON(t, c.Result, mustJSON(t, got)) {
				t.Errorf("differs from Swift:\nswift: %s\ngo:    %s", c.Result, mustJSON(t, got))
			}
		})
	}
	for _, op := range []string{"splitPage", "splitCount", "splitCounts", "splitAssignments", "unknownCategoryMessages",
		"autoDoneCandidates", "mailboxPageChips"} {
		if !ops[op] {
			t.Errorf("the fixture has no %s case", op)
		}
	}
	if !legacy {
		t.Error("the fixture has no legacy case")
	}
}

// splitAssignmentVectors is smart-inbox-rules-v1's split-assignment-v1.
type splitAssignmentVectors struct {
	Cases []struct {
		ID    string `json:"id"`
		Input struct {
			Splits    []triage.Split `json:"splits"`
			Overrides []struct {
				Address string `json:"address"`
				Target  string `json:"target"`
			} `json:"overrides"`
			Message struct {
				Sender           string   `json:"sender"`
				To               []string `json:"to"`
				Cc               []string `json:"cc"`
				Subject          string   `json:"subject"`
				Category         string   `json:"category"`
				LabelIDs         []string `json:"labelIDs"`
				WrittenIn        bool     `json:"writtenIn"`
				ReturnedReminder bool     `json:"returnedReminder"`
			} `json:"message"`
		} `json:"input"`
		Expect struct {
			Assignment       string   `json:"assignment"`
			ShownInImportant bool     `json:"shownInImportant"`
			Tabs             []string `json:"tabs"`
		} `json:"expect"`
	} `json:"cases"`
}

// TestSplitSQLAgreesWithSplitAssignmentVectors puts each split-assignment-v1 case's message in a store (its thread
// written in by the account's own address, or come back as a reminder, as the case says) and holds the split SQL to
// the case: the assignment, whether Important shows it, and the tabs SplitCounts answers.
func TestSplitSQLAgreesWithSplitAssignmentVectors(t *testing.T) {
	requireSQLite(t)
	text, err := os.ReadFile("../../../../../Protocol/smart-inbox-rules-v1/fixtures/split-assignment-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors splitAssignmentVectors
	if err := json.Unmarshal(text, &vectors); err != nil {
		t.Fatal(err)
	}
	if len(vectors.Cases) < 30 {
		t.Fatalf("%d cases", len(vectors.Cases))
	}
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	for i, c := range vectors.Cases {
		t.Run(c.ID, func(t *testing.T) {
			m := c.Input.Message
			id, thread, rfc := fmt.Sprintf("m%d", i), fmt.Sprintf("thr_v%d", i), fmt.Sprintf("<m%d@x>", i)
			err := db.Update(ctx, func(tx *sql.Tx) error {
				for _, statement := range []string{`DELETE FROM message_label_assignments`, `DELETE FROM mail_labels`,
					`DELETE FROM mailbox_messages`, `DELETE FROM messages`} {
					if _, err := tx.Exec(statement); err != nil {
						return err
					}
				}
				insert := `INSERT INTO messages (id, thread_id, account_id, from_email, subject, preview, smart_category,
                    is_seen, mailbox_path, sent_at, rfc_message_id, to_emails, cc_emails)
                    VALUES (?, ?, 'acc', ?, ?, '', ?, 0, ?, ?, ?, ?, ?)`
				if _, err := tx.Exec(insert, id, thread, m.Sender, m.Subject, m.Category, "INBOX", 2, rfc,
					strings.Join(m.To, "\n"), strings.Join(m.Cc, "\n")); err != nil {
					return err
				}
				if m.WrittenIn {
					if _, err := tx.Exec(insert, "own", thread, "Me@Example.Test", "Re", "personal", "Sent", 1, "<own@x>",
						m.Sender, ""); err != nil {
						return err
					}
				}
				if _, err := tx.Exec(`INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id)
                    SELECT 'acc', mailbox_path, 1, rowid, id FROM messages`); err != nil {
					return err
				}
				for _, label := range m.LabelIDs {
					if _, err := tx.Exec(`INSERT OR IGNORE INTO mail_labels (id, title, normalized_title, created_at, updated_at)
                        VALUES (?, ?, ?, 0, 0)`, label, label, label); err != nil {
						return err
					}
					if _, err := tx.Exec(`INSERT INTO message_label_assignments (message_id, label_id, source_kind, created_at)
                        VALUES (?, ?, 'smartInbox', 0)`, id, label); err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			tc := TriageContext{Splits: c.Input.Splits, Accounts: []TriageAccount{{AccountID: "acc", Address: "me@example.test"}},
				Now: time.Unix(1_800_000_000, 0).UTC(), Location: time.UTC}
			for _, o := range c.Input.Overrides {
				tc.Overrides = append(tc.Overrides, triage.Override{Address: triage.NormalizedAddress(o.Address), Target: o.Target})
			}
			if m.ReturnedReminder {
				tc.Returns = []ReminderReturn{{AccountID: "acc", RFCMessageID: rfc, ReturnedAt: 3}}
			}
			assignments, err := db.SplitAssignments(ctx, tc, []string{id})
			if err != nil {
				t.Fatal(err)
			}
			if len(assignments) != 1 || assignments[0].SplitID != c.Expect.Assignment ||
				assignments[0].ShownInImportant != c.Expect.ShownInImportant {
				t.Fatalf("SQL answered %+v, want %s (shown in Important %v)", assignments, c.Expect.Assignment, c.Expect.ShownInImportant)
			}
			counts, err := db.SplitCounts(ctx, tc, store.AllAccounts(), "", SplitCountOverlay{})
			if err != nil {
				t.Fatal(err)
			}
			var tabs []string
			unread := map[string]int{}
			counts, _ = splitTabsAndAll(t, counts)
			for _, count := range counts {
				tabs = append(tabs, count.SplitID)
				unread[count.SplitID] = count.Unread
			}
			if !slices.Equal(tabs, c.Expect.Tabs) {
				t.Errorf("tabs %v, want %v", tabs, c.Expect.Tabs)
			}
			// The one unread Inbox message counts under its split, and under Important when shown there.
			if c.Expect.Assignment != triage.ImportantID && unread[c.Expect.Assignment] != 1 {
				t.Errorf("counts %v", counts)
			}
			if want := map[bool]int{true: 1, false: 0}[c.Expect.ShownInImportant]; unread[triage.ImportantID] != want {
				t.Errorf("Important counts %d, want %d", unread[triage.ImportantID], want)
			}
			page, err := db.SplitPage(ctx, SplitQuery{Triage: tc, Accounts: store.AllAccounts(), SplitID: c.Expect.Assignment, Limit: 10})
			if err != nil {
				t.Fatal(err)
			}
			if len(page) == 0 || page[0].ID != id {
				t.Errorf("the %s tab lists %v", c.Expect.Assignment, ids(page))
			}
		})
	}
}

// splitScaleInbox is Swift's testSplitCountsStayFastOnALargeInbox fixture at 10k: an Inbox of 10,000 messages over
// three accounts, in conversations of three, every 50th from the account itself, 400 senders over 40 domains, the 13
// categories in turn, a quarter read, every 11th labelled; the default splits plus a label split, a query split and
// 20 senders pinned to Important; and two unseen reminder returns.
func splitScaleInbox(tb *testing.T) (*DB, TriageContext) {
	tb.Helper()
	return splitScaleInboxOf(tb, 10_000)
}

// splitScaleInboxOf is splitScaleInbox with an Inbox of n messages (n at least 10,000, as the returns name its
// messages).
func splitScaleInboxOf(tb *testing.T, n int) (*DB, TriageContext) {
	tb.Helper()
	db := openStore(tb, tb.TempDir(), store.Writer)
	categories, _ := json.Marshal(triage.Categories)
	err := db.Update(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`
            INSERT INTO mail_labels (id, title, normalized_title, created_at, updated_at) VALUES ('trips', 'Trips', 'trips', 0, 0);
            WITH RECURSIVE fixture(n) AS (SELECT 0 UNION ALL SELECT n + 1 FROM fixture WHERE n < ?2 - 1)
            INSERT INTO messages(id, account_id, thread_id, from_email, subject, preview, smart_category,
                is_seen, sent_at, to_emails, cc_emails, rfc_message_id)
            SELECT printf('big%05d', n), char(97 + n % 3), printf('bt%05d', n / 3),
                CASE WHEN n % 50 = 0 THEN 'me@' || char(97 + n % 3) || '.test'
                     ELSE printf('sender%d@d%d.test', n % 400, n % 40) END,
                printf('Subject %d', n), '', json_extract(?1, '$[' || (n % 13) || ']'),
                n % 4 = 0, n, 'me@x.test', '', printf('<big%05d@x>', n)
            FROM fixture;
            INSERT INTO mailbox_messages(account_id, mailbox_path, uid_validity, uid, message_id)
            SELECT account_id, 'INBOX', 1, CAST(substr(id, 4) AS INTEGER), id FROM messages;
            INSERT INTO message_label_assignments(message_id, label_id, source_kind, created_at)
            SELECT id, 'trips', 'smartInbox', 0 FROM messages WHERE CAST(substr(id, 4) AS INTEGER) % 11 = 0;
            INSERT INTO mail_rule_message_actions (message_id, account_id, action, source_rule_ids_json, created_at)
            SELECT id, account_id, 'skipInbox', '[]', 0 FROM messages WHERE CAST(substr(id, 4) AS INTEGER) % 97 = 0;
            INSERT INTO mail_search_documents (message_id, thread_id, account_id, sent_at, sort_date, sender, sender_email,
                subject, is_seen, is_flagged, is_delegated, is_deleted, is_trash, is_inbox, is_sent, has_attachments, has_documents)
            SELECT id, thread_id, account_id, sent_at, sent_at, from_email, from_email, subject, is_seen, 0, 0, 0, 0, 1, 0, 0, 0
            FROM messages;`, string(categories), n)
		return err
	})
	if err != nil {
		tb.Fatal(err)
	}
	splits := []triage.Split{
		{ID: "q", Title: "Query", Source: triage.Source{Kind: triage.SourceFilter,
			Criteria: []triage.Criterion{{Field: triage.FieldQuery, Value: "from:sender77"}}}, Position: 0.1},
		{ID: "notifications", Title: "Notifications", Source: triage.Source{Kind: triage.SourceCategory,
			Categories: []string{"notification", "security", "system"}}, Position: 1},
		{ID: "newsletters", Title: "Newsletters", Source: triage.Source{Kind: triage.SourceCategory,
			Categories: []string{"newsletter"}}, Position: 2},
		{ID: "updates", Title: "Updates", Source: triage.Source{Kind: triage.SourceCategory,
			Categories: []string{"receipt", "finance", "travel", "support", "social", "unknown"}}, Position: 3},
		{ID: "label.trips", Title: "Trips", Source: triage.Source{Kind: triage.SourceLabel, LabelID: "trips"}, Position: 4},
	}
	tc := TriageContext{Splits: splits, SmartInboxEnabled: true, Now: time.Unix(1_800_000_000, 0).UTC(), Location: time.UTC,
		Accounts: []TriageAccount{{"a", "me@a.test"}, {"b", "Me@B.test"}, {"c", "me@c.test"}},
		Returns:  []ReminderReturn{{"a", "<big00300@x>", 5}, {"b", "<big09001@x>", 6}}}
	for i := range 20 {
		tc.Overrides = append(tc.Overrides, triage.Override{Address: fmt.Sprintf("sender%d@d%d.test", i, i%40), Target: triage.ImportantID})
	}
	return db, tc
}

// TestSplitCountsStayFastOnALargeInbox is the gate's 10k Inbox: the tab counts within 0.5 s (best of three, so
// another process's load doesn't fail it), and every per-message lookup through an index.
func TestSplitCountsStayFastOnALargeInbox(t *testing.T) {
	requireSQLite(t)
	if testing.Short() {
		t.Skip("seeds 10k messages")
	}
	db, tc := splitScaleInbox(t)
	ctx := context.Background()
	var counts []SplitTabCount
	fastest, fastestWithPages := time.Duration(1<<62), time.Duration(1<<62)
	for range 3 {
		start := time.Now()
		var err error
		if counts, err = db.SplitCounts(ctx, tc, store.AllAccounts(), "", SplitCountOverlay{}); err != nil {
			t.Fatal(err)
		}
		counts, _ = splitTabsAndAll(t, counts)
		fastest = min(fastest, time.Since(start))
		for _, tab := range counts {
			if _, err := db.SplitPage(ctx, SplitQuery{Triage: tc, Accounts: store.AllAccounts(), SplitID: tab.SplitID, Limit: 200}); err != nil {
				t.Fatal(err)
			}
		}
		fastestWithPages = min(fastestWithPages, time.Since(start))
	}
	t.Logf("10k Inbox: counts %v, counts and every tab's first page %v (race %v)", fastest, fastestWithPages, raceEnabled)
	byTab := map[string]int{}
	for _, c := range counts {
		byTab[c.SplitID] = c.Unread
	}
	if len(counts) != 6 || byTab["q"] == 0 || byTab["label.trips"] == 0 || byTab[triage.ImportantID] == 0 {
		t.Fatalf("counts %v", counts)
	}
	if budget := 500 * time.Millisecond; !raceEnabled && fastest > budget {
		t.Errorf("split counts took %v, over %v", fastest, budget)
	}
	for _, split := range []string{"newsletters", triage.ImportantID} {
		countsPlan, listPlan, err := db.SplitQueryPlans(ctx, tc, split)
		if err != nil {
			t.Fatal(err)
		}
		for _, detail := range []string{countsPlan, listPlan} {
			lines := strings.Split(detail, "\n")
			for _, expected := range []string{
				"USING COVERING INDEX mailbox_messages_message_path (message_id=? AND mailbox_path=?)",
				"SEARCH ra USING INDEX sqlite_autoindex_mail_rule_message_actions_1",
				"SEARCH t USING INDEX messages_account_rfc_message_id",
				"SEARCH w USING INDEX messages_thread_id",
				"SEARCH la USING COVERING INDEX message_label_assignments_label_idx",
				"SEARCH d USING INDEX sqlite_autoindex_mail_search_documents_1",
			} {
				if !strings.Contains(detail, expected) {
					t.Errorf("%s missing from:\n%s", expected, detail)
				}
			}
			for _, scan := range []string{"SCAN mm", "SCAN ra", "SCAN w", "SCAN la", "SCAN t ", "SCAN d", "SCAN mailbox_messages"} {
				if slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(strings.TrimSpace(l)+" ", scan) }) {
					t.Errorf("%q in:\n%s", scan, detail)
				}
			}
		}
	}
}

// splitTabsAndAll splits SplitCounts' answer into the tabs' counts and the All count that follows them, and checks
// All counts each unread conversation once: the tabs' sum, without Important's share of the splits shown there.
func splitTabsAndAll(t *testing.T, counts []SplitTabCount) ([]SplitTabCount, int) {
	t.Helper()
	if len(counts) < 2 || counts[len(counts)-1].SplitID != triage.AllID {
		t.Fatalf("counts %v: All isn't last", counts)
	}
	tabs, all := counts[:len(counts)-1], counts[len(counts)-1].Unread
	sum := 0
	for _, tab := range tabs {
		sum += tab.Unread
	}
	if all > sum || all < tabs[0].Unread {
		t.Errorf("All counts %d, outside the tabs' %v", all, tabs)
	}
	return tabs, all
}

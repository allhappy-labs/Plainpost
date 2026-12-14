//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"slices"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// queryFixture is testdata/query-fixture-expected.json: what today's Swift store answers for the fixture
// (Tests/PlainpostUITests/CoreStoreQueryFixtureTests.swift writes it; regenerate with the one-liner there).
type queryFixture struct {
	SentMailboxes []store.SentMailbox `json:"sentMailboxes"`
	Cases         []struct {
		Name      string              `json:"name"`
		Op        string              `json:"op"`
		Query     store.MailboxQuery  `json:"query"`
		AccountID string              `json:"accountID"`
		Accounts  store.AccountFilter `json:"accounts"`
		Limit     int                 `json:"limit"`
		MessageID string              `json:"messageID"`
		Scope     store.AccountFilter `json:"scope"`
		IDs       []string            `json:"ids"`
		ThreadID  string              `json:"threadID"`
		Subject   string              `json:"subject"`
		Result    json.RawMessage     `json:"result"`
		Error     string              `json:"error"`
	} `json:"cases"`
}

// TestQueriesMatchSwiftStore runs every case of the Swift dump through the Go queries over the same rows and
// compares the answers as JSON values.
func TestQueriesMatchSwiftStore(t *testing.T) {
	requireSQLite(t)
	text, err := os.ReadFile("testdata/query-fixture-expected.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture queryFixture
	if err := json.Unmarshal(text, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Cases) < 50 || len(fixture.SentMailboxes) != 3 {
		t.Fatalf("the fixture has %d cases and %d accounts", len(fixture.Cases), len(fixture.SentMailboxes))
	}
	db := seededStore(t)
	ctx := context.Background()
	ops := map[string]bool{}
	for _, c := range fixture.Cases {
		ops[c.Op] = true
		// A list with two plans runs each: the fixture is small, so on its own every list would read sparse.
		strategies := []listStrategy{strategyAuto}
		if c.Op == "mailboxPage" {
			strategies = append(strategies, strategySparse, strategyDense)
		}
		for _, strategy := range strategies {
			name := c.Name
			if strategy != strategyAuto {
				name += []string{"", "/sparse", "/dense"}[strategy]
			}
			t.Run(name, func(t *testing.T) {
				db.strategy = strategy
				defer func() { db.strategy = strategyAuto }()
				var got any
				var err error
				switch c.Op {
				case "mailboxPage":
					q := c.Query
					q.SentMailboxes = fixture.SentMailboxes
					got, err = db.MailboxPage(ctx, q)
				case "mailboxCount":
					q := c.Query
					q.SentMailboxes = fixture.SentMailboxes
					got, err = db.MailboxCount(ctx, q)
				case "unreadConversationCount":
					got, err = db.UnreadConversationCount(ctx, c.Query.Path, c.Query.Accounts, c.Query.Query)
				case "folderUnreadCounts":
					got, err = db.FolderUnreadCounts(ctx, c.AccountID)
				case "mailboxes":
					got, err = db.Mailboxes(ctx, c.Accounts, c.Limit)
				case "threadDetail":
					got, err = db.ThreadDetail(ctx, c.MessageID, c.Scope)
				case "messageSummary":
					got, err = db.MessageSummary(ctx, c.MessageID)
				case "messageSummaries":
					got, err = db.MessageSummaries(ctx, c.IDs)
				case "threadMessages":
					got, err = db.ThreadMessages(ctx, c.ThreadID, c.AccountID)
				case "legacyInboxIDs":
					var list []string
					list, err = db.LegacyInboxConversationMessageIDs(ctx, c.AccountID, c.Subject)
					slices.Sort(list) // Swift's query has no ORDER BY; the dump is sorted
					got = list
				case "messageAccountID":
					account, found, e := db.MessageAccountID(ctx, c.MessageID)
					got, err = any(nil), e
					if found {
						got = account
					}
				case "thread":
					got, err = db.Thread(ctx, c.ThreadID)
				case "attachments":
					got, err = db.MessageAttachments(ctx, c.MessageID)
				default:
					t.Fatalf("unknown op %q", c.Op)
				}
				if c.Error != "" {
					if err == nil {
						t.Fatalf("Swift failed (%s); Go answered %s", c.Error, mustJSON(t, got))
					}
					if c.Op == "attachments" && !errors.Is(err, store.ErrInvalidAttachments) {
						t.Errorf("Swift: %s; Go: %v", c.Error, err)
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
	}
	for _, op := range []string{"mailboxPage", "mailboxCount", "unreadConversationCount", "folderUnreadCounts",
		"mailboxes", "threadDetail", "messageSummary", "messageSummaries", "threadMessages", "legacyInboxIDs",
		"messageAccountID", "thread", "attachments"} {
		if !ops[op] {
			t.Errorf("the fixture has no %s case", op)
		}
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// sameJSON compares two JSON texts as values (key order and number spelling aside).
func sameJSON(t *testing.T, a, b []byte) bool {
	t.Helper()
	var x, y any
	if err := json.Unmarshal(a, &x); err != nil {
		t.Fatalf("%s: %v", a, err)
	}
	if err := json.Unmarshal(b, &y); err != nil {
		t.Fatalf("%s: %v", b, err)
	}
	return reflect.DeepEqual(x, y)
}

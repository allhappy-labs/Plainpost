//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// outboxCase is one of query-fixture-outbox-expected.json's requests: a core-api-v1 request and the result Swift's
// SQL gave it over query-fixture-outbox-seed.sql.
type outboxCase struct {
	Name    string          `json:"name"`
	Request json.RawMessage `json:"request"`
	Result  json.RawMessage `json:"result"`
}

func loadOutboxCases(t *testing.T) []outboxCase {
	t.Helper()
	text, err := os.ReadFile("testdata/query-fixture-outbox-expected.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Requests []outboxCase `json:"requests"`
	}
	if err := json.Unmarshal(text, &fixture); err != nil {
		t.Fatal(err)
	}
	return fixture.Requests
}

func outboxSeededStore(t *testing.T) *DB {
	t.Helper()
	db := openStore(t, t.TempDir(), store.Writer)
	seed, err := os.ReadFile("testdata/query-fixture-outbox-seed.sql")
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

// outboxRequest is the members of every outbox request (core-api-v1's, decoded here without core/api).
type outboxRequest struct {
	Kind  string    `json:"kind"`
	Ids   *[]string `json:"ids"`
	Scope *struct {
		IDPrefix  string `json:"idPrefix"`
		CreatedBy string `json:"createdBy"`
		AccountID string `json:"accountID"`
		Limit     int    `json:"limit"`
	} `json:"scope"`
	OwnedBy            *string  `json:"ownedBy"`
	Answers            bool     `json:"answers"`
	All                bool     `json:"all"`
	IDPrefix           string   `json:"idPrefix"`
	CreatedBy          string   `json:"createdBy"`
	DraftID            *string  `json:"draftID"`
	ContentHash        *string  `json:"contentHash"`
	UnsettledAccountID *string  `json:"unsettledAccountID"`
	MessageIDs         []string `json:"messageIDs"`
	ThreadIDs          []string `json:"threadIDs"`
	LabelIDs           []string `json:"labelIDs"`
	Conversations      []struct {
		Key       string  `json:"key"`
		AccountID *string `json:"accountID"`
	} `json:"conversations"`
	AccountID string `json:"accountID"`
}

// answerOutbox answers r through the store's queries, as core/ffi's reads_outbox.go does, as the result's JSON.
func answerOutbox(ctx context.Context, db *DB, r outboxRequest) (map[string]any, error) {
	var value any
	var err error
	var member string
	switch r.Kind {
	case "Drafts":
		member = "drafts"
		switch {
		case r.Ids != nil:
			value, err = db.DraftsByID(ctx, *r.Ids, r.Answers)
		case r.Scope != nil:
			value, err = db.DraftsInScope(ctx, DraftScope{IDPrefix: r.Scope.IDPrefix, CreatedBy: r.Scope.CreatedBy,
				AccountID: r.Scope.AccountID, Limit: r.Scope.Limit})
		default:
			value, err = db.DraftsOwnedBy(ctx, *r.OwnedBy)
		}
	case "ReplyDraftThreads":
		member = "threads"
		value, err = db.ReplyDraftThreads(ctx, r.IDPrefix, r.CreatedBy)
	case "SendRequests":
		member = "sendRequests"
		switch {
		case r.Ids != nil:
			value, err = db.SendRequestsByID(ctx, *r.Ids)
		case r.OwnedBy != nil:
			value, err = db.SendRequestsOwnedBy(ctx, *r.OwnedBy)
		default:
			value, err = db.AllSendRequests(ctx)
		}
	case "DirectSendIntents":
		member = "intents"
		if r.UnsettledAccountID != nil {
			value, err = db.UnsettledDirectSendIntents(ctx, *r.UnsettledAccountID)
		} else {
			value, err = db.DirectSendIntent(ctx, *r.DraftID, *r.ContentHash)
		}
	case "MessageOwners":
		query := MessageOwnersQuery{MessageIDs: r.MessageIDs, ThreadIDs: r.ThreadIDs, LabelIDs: r.LabelIDs}
		for _, c := range r.Conversations {
			query.Conversations = append(query.Conversations, ConversationQuery{Key: c.Key, AccountID: c.AccountID})
		}
		value, err = db.MessageOwners(ctx, query)
	case "AccountDeletionFacts":
		value, err = db.AccountDeletionFacts(ctx, r.AccountID)
	default:
		return nil, fmt.Errorf("unknown kind %q", r.Kind)
	}
	if err != nil {
		return nil, err
	}
	if member != "" {
		value = map[string]any{member: value}
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	out["kind"] = r.Kind + "Result"
	return out, nil
}

// TestOutboxQueriesMatchSwiftStore runs every request of the Swift capture through the outbox queries over the same
// rows and compares the answers as JSON values.
func TestOutboxQueriesMatchSwiftStore(t *testing.T) {
	requireSQLite(t)
	cases := loadOutboxCases(t)
	if len(cases) < 30 {
		t.Fatalf("the fixture has %d requests", len(cases))
	}
	db := outboxSeededStore(t)
	ctx := context.Background()
	kinds := map[string]bool{}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			var request outboxRequest
			if err := json.Unmarshal(c.Request, &request); err != nil {
				t.Fatal(err)
			}
			kinds[request.Kind] = true
			got, err := answerOutbox(ctx, db, request)
			if err != nil {
				t.Fatal(err)
			}
			var want any
			if err := json.Unmarshal(c.Result, &want); err != nil {
				t.Fatal(err)
			}
			if !jsonValuesEqual(got, want) {
				gotText, _ := json.Marshal(got)
				t.Errorf("differs from Swift:\nswift: %s\ncore:  %s", c.Result, gotText)
			}
		})
	}
	if len(kinds) != 6 {
		t.Errorf("the fixture covers %d kinds: %v", len(kinds), kinds)
	}
}

func jsonValuesEqual(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// seedOwnershipLoad adds accounts messages to a store: a thread of ten per account, two memberships each.
func seedOwnershipLoad(t *testing.T, db *DB, accounts, perAccount int) {
	t.Helper()
	err := db.Update(context.Background(), func(tx *sql.Tx) error {
		thread, err := tx.Prepare(`INSERT INTO threads (id, account_id, subject_normalized, participant_emails) VALUES (?, ?, 's', '[]')`)
		if err != nil {
			return err
		}
		message, err := tx.Prepare(`INSERT INTO messages (id, thread_id, account_id, from_email, subject, preview,
                smart_category, mailbox_path, sent_at, rfc_message_id) VALUES (?, ?, ?, 'f@x', 'Subject', 'p', 'personal', 'INBOX', ?, ?)`)
		if err != nil {
			return err
		}
		member, err := tx.Prepare(`INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES (?, ?, 1, ?, ?)`)
		if err != nil {
			return err
		}
		for a := range accounts {
			account := fmt.Sprintf("load-%d", a)
			for i := range perAccount {
				threadID := fmt.Sprintf("thr_load_%d_%d", a, i/10)
				if i%10 == 0 {
					if _, err := thread.Exec(threadID, account); err != nil {
						return err
					}
				}
				id := fmt.Sprintf("load_%d_%d", a, i)
				if _, err := message.Exec(id, threadID, account, float64(i), "<"+id+"@x>"); err != nil {
					return err
				}
				for _, path := range []string{"INBOX", "Archive"} {
					if _, err := member.Exec(account, path, i, id); err != nil {
						return err
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestOwnershipReadsStayFast: MessageOwners over a thousand ids and an account's deletion facts over a store of
// 20k messages stay well under 100 ms, and their message lookups use indexes, not a scan of messages. (The
// legacy_subject_ owners are a scan by nature: the normalized subject isn't stored; the account's threads are a scan
// of threads, which has no account index, as Swift's were.) Under -race the times mean nothing: only the plans count.
func TestOwnershipReadsStayFast(t *testing.T) {
	requireSQLite(t)
	if testing.Short() {
		t.Skip("seeds 20k messages")
	}
	db := outboxSeededStore(t)
	seedOwnershipLoad(t, db, 10, 2000)
	ctx := context.Background()
	ids := make([]string, 1000)
	for i := range ids {
		ids[i] = fmt.Sprintf("load_3_%d", i)
	}
	conversations := make([]ConversationQuery, 100)
	account := "load-3"
	for i := range conversations {
		conversations[i] = ConversationQuery{Key: fmt.Sprintf("thr_load_3_%d", i), AccountID: &account}
	}
	best := func(fn func() error) time.Duration {
		fastest := time.Hour
		for range 3 {
			start := time.Now()
			if err := fn(); err != nil {
				t.Fatal(err)
			}
			fastest = min(fastest, time.Since(start))
		}
		return fastest
	}
	owners := best(func() error {
		out, err := db.MessageOwners(ctx, MessageOwnersQuery{MessageIDs: ids, Conversations: conversations})
		if err == nil && (len(out.Messages) != 1000 || len(out.Messages[0].Memberships) != 2 ||
			out.Conversations[0].NewestLiveMessageID == nil || *out.Conversations[0].NewestLiveMessageID != "load_3_9") {
			err = fmt.Errorf("answered %d messages, %+v", len(out.Messages), out.Conversations[0])
		}
		return err
	})
	facts := best(func() error {
		out, err := db.AccountDeletionFacts(ctx, "load-7")
		if err == nil && (len(out.Messages) != 2000 || len(out.ThreadIDs) != 200) {
			err = fmt.Errorf("answered %d messages, %d threads", len(out.Messages), len(out.ThreadIDs))
		}
		return err
	})
	t.Logf("MessageOwners (1000 ids, 100 conversations) %v; AccountDeletionFacts (2000 of 20k messages) %v (race %v)",
		owners, facts, raceEnabled)
	if budget := 100 * time.Millisecond; !raceEnabled && (owners > budget || facts > budget) {
		t.Errorf("MessageOwners took %v, AccountDeletionFacts %v: over 100 ms", owners, facts)
	}
	messages, candidates, err := db.OutboxQueryPlans(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for name, plan := range map[string]string{"messages": messages, "candidates": candidates} {
		if strings.Contains(plan, "SCAN m\n") || strings.HasSuffix(plan, "SCAN m") || strings.Contains(plan, "SCAN messages") {
			t.Errorf("%s plan scans messages:\n%s", name, plan)
		}
	}
}

//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// reminderFixture is testdata/query-fixture-reminders-expected.json: every reminder return of the split fixture's app
// DB, its accounts, and what today's Swift store answers for the reminder lookups over the split seed, before
// (current) and after (legacy) the memberships are deleted. Tests/PlainpostDBTests/CoreSplitQueryFixtureTests.swift
// wrote it (P5-T2a, before the Swift SQL went).
type reminderFixture struct {
	Returns []struct {
		Key           string   `json:"key"`
		AccountID     string   `json:"accountID"`
		RFCMessageIDs []string `json:"rfcMessageIDs"`
		ReturnedAt    float64  `json:"returnedAt"`
		Seen          bool     `json:"seen"`
	} `json:"returns"`
	Accounts []TriageAccount `json:"accounts"`
	Current  reminderPass    `json:"current"`
	Legacy   reminderPass    `json:"legacy"`
}

type reminderPass struct {
	Messages []struct {
		MessageID             string   `json:"messageID"`
		IsReturnedReminder    bool     `json:"isReturnedReminder"`
		ConversationKey       *string  `json:"conversationKey"`
		NewestLiveFromAccount bool     `json:"newestLiveFromAccount"`
		SeenJobs              []string `json:"seenJobs"`
	} `json:"messages"`
	LiveInbox          map[string][]ReminderMessage `json:"liveInbox"`
	ReturnedMessageIDs map[string][]string          `json:"returnedMessageIDs"`
	Chips              map[string]float64           `json:"chips"`
}

// TestReminderLookupsMatchSwiftStore holds the reminder lookups (ReminderReturnMessages, ReminderChipsOf,
// ConversationFacts) to Swift's answers over the same rows, composed as the Swift seam composes them.
func TestReminderLookupsMatchSwiftStore(t *testing.T) {
	text, err := os.ReadFile("testdata/query-fixture-reminders-expected.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture reminderFixture
	if err := json.Unmarshal(text, &fixture); err != nil {
		t.Fatal(err)
	}
	db := splitSeededStore(t)
	ctx := context.Background()
	addresses := map[string]string{}
	for _, a := range fixture.Accounts {
		addresses[a.AccountID] = a.Address
	}
	var lookups, unseen []ReminderLookup
	tc := TriageContext{Now: time.Unix(1_700_010_000, 0).UTC(), Location: time.UTC}
	for _, r := range fixture.Returns {
		lookup := ReminderLookup{Key: r.Key, AccountID: r.AccountID, RFCMessageIDs: r.RFCMessageIDs}
		lookups = append(lookups, lookup)
		if !r.Seen {
			unseen = append(unseen, lookup)
			for _, id := range r.RFCMessageIDs {
				tc.Returns = append(tc.Returns, ReminderReturn{AccountID: r.AccountID, RFCMessageID: id, ReturnedAt: r.ReturnedAt})
			}
		}
	}
	check := func(t *testing.T, want reminderPass) {
		// Each job's live Inbox messages, newest first.
		matches, err := db.ReminderReturnMessages(ctx, lookups, "")
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range matches {
			if got, want := m.LiveInbox, want.LiveInbox[m.Key]; !slices.Equal(got, nonNilMessages(want)) {
				t.Errorf("%s live Inbox: got %v, want %v", m.Key, got, want)
			}
		}
		// returnedReminderMessageIDs: the unseen returns' live Inbox mail, in all accounts or one.
		for scope, want := range want.ReturnedMessageIDs {
			var got []string
			for _, m := range matches {
				i := slices.IndexFunc(unseen, func(l ReminderLookup) bool { return l.Key == m.Key })
				if i < 0 || (scope != "all" && unseen[i].AccountID != scope) {
					continue
				}
				for _, message := range m.LiveInbox {
					got = append(got, message.MessageID)
				}
			}
			slices.Sort(got)
			got = slices.Compact(got)
			if !slices.Equal(got, nonNil(want)) && !(len(got) == 0 && len(want) == 0) {
				t.Errorf("returned message IDs %s: got %v, want %v", scope, got, want)
			}
		}
		ids := make([]string, len(want.Messages))
		for i, m := range want.Messages {
			ids[i] = m.MessageID
		}
		chips, err := db.ReminderChipsOf(ctx, tc, ids)
		if err != nil {
			t.Fatal(err)
		}
		gotChips := map[string]float64{}
		for _, c := range chips {
			gotChips[c.MessageID] = c.ReturnedAt
		}
		if len(gotChips) != len(want.Chips) {
			t.Errorf("chips: got %v, want %v", gotChips, want.Chips)
		}
		for id, at := range want.Chips {
			if gotChips[id] != at {
				t.Errorf("chip %s: got %v, want %v", id, gotChips[id], at)
			}
		}
		for _, m := range want.Messages {
			_, chip := gotChips[m.MessageID]
			if chip != m.IsReturnedReminder {
				t.Errorf("%s returned reminder: got %v, want %v", m.MessageID, chip, m.IsReturnedReminder)
			}
			key, found, fromAccount, err := db.ConversationFacts(ctx, m.MessageID, addresses)
			if err != nil {
				t.Fatal(err)
			}
			if found != (m.ConversationKey != nil) || (found && key != *m.ConversationKey) {
				t.Errorf("%s conversation key: got %q (%v), want %v", m.MessageID, key, found, m.ConversationKey)
			}
			if fromAccount != m.NewestLiveFromAccount {
				t.Errorf("%s newest live from account: got %v, want %v", m.MessageID, fromAccount, m.NewestLiveFromAccount)
			}
			// markReminderSeen: the unseen returns naming the message's conversation.
			conversation, err := db.ReminderReturnMessages(ctx, unseen, m.MessageID)
			if err != nil {
				t.Fatal(err)
			}
			var jobs []string
			for _, c := range conversation {
				if c.InConversation {
					jobs = append(jobs, c.Key)
				}
			}
			slices.Sort(jobs)
			if !slices.Equal(jobs, m.SeenJobs) && !(len(jobs) == 0 && len(m.SeenJobs) == 0) {
				t.Errorf("%s seen jobs: got %v, want %v", m.MessageID, jobs, m.SeenJobs)
			}
		}
	}
	t.Run("current", func(t *testing.T) { check(t, fixture.Current) })
	if err := db.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec("DELETE FROM mailbox_messages")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	t.Run("legacy", func(t *testing.T) { check(t, fixture.Legacy) })
}

func nonNil(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

func nonNilMessages(values []ReminderMessage) []ReminderMessage {
	if values == nil {
		return []ReminderMessage{}
	}
	return values
}

// TestReminderLookupsReadALegacyAccountlessRow: a message with a NULL account_id (a legacy row) is read, not an error.
// It has no account, so no return's account matches it and it has no address.
func TestReminderLookupsReadALegacyAccountlessRow(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db, err := Open(ctx, t.TempDir(), store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.ExecScript(ctx, `INSERT INTO messages (id, account_id, thread_id, from_email, subject, preview,
            smart_category, rfc_message_id, sent_at) VALUES
        ('legacy', NULL, 't1', 'a@example.com', 'Hello', '', 'personal', '<legacy@x>', 1700000000),
        ('live', 'acc', 't1', 'b@example.com', 'Hello', '', 'personal', '<live@x>', 1700000001);`); err != nil {
		t.Fatal(err)
	}
	matches, err := db.ReminderReturnMessages(ctx, []ReminderLookup{
		{Key: "job", AccountID: "acc", RFCMessageIDs: []string{"<live@x>"}},
	}, "legacy")
	if err != nil {
		t.Fatalf("ReminderReturnMessages over a NULL-account anchor: %v", err)
	}
	if len(matches) != 1 || matches[0].InConversation {
		t.Fatalf("matches %+v: an accountless anchor shares no account's conversation", matches)
	}
	key, found, fromAccount, err := db.ConversationFacts(ctx, "legacy", map[string]string{"": "a@example.com", "acc": "a@example.com"})
	if err != nil || !found || key != "t1" || fromAccount {
		t.Fatalf("ConversationFacts of a NULL-account row = %q, %v, %v, %v; want t1, found, not from an account", key, found, fromAccount, err)
	}
}

// TestConversationFactsMatchThrUIDLiterally: 'thr_uid_' is a literal prefix, not LIKE's thr?uid? (an `_` is a
// wildcard unless escaped), so thread IDs like 'thrXuidY1' aren't legacy subject groups.
func TestConversationFactsMatchThrUIDLiterally(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db, err := Open(ctx, t.TempDir(), store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.ExecScript(ctx, `INSERT INTO messages (id, account_id, thread_id, from_email, subject, preview,
            smart_category, sent_at) VALUES
        ('m1', 'acc', 'thrXuidY1', 'them@example.com', 'Plans', '', 'personal', 1700000000),
        ('m2', 'acc', 'thrXuidY2', 'me@example.com', 'Re: Plans', '', 'personal', 1700000100),
        ('l1', 'acc', 'thr_uid_1', 'them@example.com', 'Plans', '', 'personal', 1700000000),
        ('l2', 'acc', 'thr_uid_2', 'me@example.com', 'Re: Plans', '', 'personal', 1700000100);`); err != nil {
		t.Fatal(err)
	}
	addresses := map[string]string{"acc": "me@example.com"}
	key, found, fromAccount, err := db.ConversationFacts(ctx, "m1", addresses)
	if err != nil || !found || key != "thrXuidY1" || fromAccount {
		t.Fatalf("m1 = %q, %v, %v, %v; want its own thread, not grouped with m2 by subject", key, found, fromAccount, err)
	}
	key, found, fromAccount, err = db.ConversationFacts(ctx, "l1", addresses)
	if err != nil || !found || key != "legacy_subject_plans" || !fromAccount {
		t.Fatalf("l1 = %q, %v, %v, %v; want the legacy subject group, newest from the account", key, found, fromAccount, err)
	}
}

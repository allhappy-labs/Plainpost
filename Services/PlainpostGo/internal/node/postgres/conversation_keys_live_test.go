package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
)

// Issue #23, slice 6: the projection commit stores each message's conversation key, and the backfill recomputes
// the same key from the stored headers for a row that has none, in batches, once.
func TestLiveConversationKeysAreStoredAtIngestAndBackfilled(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	sent := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	page := testDelta(logical, 1, "m1", "t1", "r1", "one", 0)
	page.BaselineComplete = true // the client projection serves a baselined account only
	base := page.Messages[0]
	messages := []mail.Message{base, base, base, base, base}
	messages[0].RFCMessageID, messages[0].InReplyTo, messages[0].References = "<m9@x.example>", []string{"<m8@x.example>"}, []string{"<m1@x.example>", "<m8@x.example>"}
	messages[1].RFCMessageID = "<m1@x.example>"
	messages[2].SentAt, messages[2].From, messages[2].Subject = &sent, []mail.Address{{Mailbox: "carol@x.example"}}, "Re: Plan"
	want := map[string]string{
		"m1": "cv1_e29e6c859690347cdbadfcbbd18f391c9533705f",
		"m2": "cv1_e29e6c859690347cdbadfcbbd18f391c9533705f",
		"m3": "cv1s_e3831a0a9e0a99133bb8f180477cb0ff1406c61d",
	}
	page.Messages, page.Memberships = nil, nil
	for i, m := range messages {
		id := mail.MessageID("m" + string(rune('1'+i)))
		m.ID, m.Attachments = id, nil
		page.Messages = append(page.Messages, m)
		page.Memberships = append(page.Memberships, mail.Membership{LogicalMailbox: logical, Provider: page.Provider, RawID: "r" + string(id), MessageID: id})
		if want[string(id)] == "" {
			// No ids, no Date: a local key, from the account and the Node message ID.
			want[string(id)] = *messageConversationKey(liveAccount.String(), id, "", nil, nil, nil, nil, "")
		}
	}
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, page); err != nil {
		t.Fatal(err)
	}
	stored := func() map[string]string {
		t.Helper()
		rows, err := repository.pool.Query(ctx, "SELECT id, COALESCE(conversation_key,'') FROM node_messages WHERE account_id=$1", liveAccount.String())
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		keys := map[string]string{}
		for rows.Next() {
			var id, key string
			if err := rows.Scan(&id, &key); err != nil {
				t.Fatal(err)
			}
			keys[id] = key
		}
		return keys
	}
	check := func(when string) {
		t.Helper()
		got := stored()
		if len(got) != len(want) {
			t.Fatalf("%s: %d rows, want %d", when, len(got), len(want))
		}
		for id, key := range want {
			if got[id] != key {
				t.Fatalf("%s: %s key = %q, want %q", when, id, got[id], key)
			}
		}
	}
	check("ingest")
	// The client projection serves the stored key (one read and a page's batch read); a row without one reads ""
	// and MessageConversationKey gives the same key from the headers the read returns.
	served := func(when string, stored bool) {
		t.Helper()
		ids := []mail.MessageID{}
		for id := range want {
			ids = append(ids, mail.MessageID(id))
		}
		batch, err := repository.ReadClientProjectionMessages(ctx, liveAccount, ids)
		if err != nil || len(batch) != len(ids) {
			t.Fatalf("%s: batch read = %d, %v", when, len(batch), err)
		}
		for index, id := range ids {
			one, err := repository.ReadClientProjectionMessage(ctx, liveAccount, id)
			if err != nil {
				t.Fatal(err)
			}
			for _, read := range []ClientProjectionMessage{one, batch[index]} {
				if stored && read.ConversationKey != want[string(id)] || !stored && read.ConversationKey != "" {
					t.Fatalf("%s: %s served key = %q, want %q (stored %v)", when, id, read.ConversationKey, want[string(id)], stored)
				}
				if got := MessageConversationKey(liveAccount, read.Message); got != want[string(id)] {
					t.Fatalf("%s: %s key from the read headers = %q, want %q", when, id, got, want[string(id)])
				}
			}
		}
	}
	served("ingest", true)

	// Rows stored before 0106: no key. The backfill fills them two at a time.
	if _, err := repository.pool.Exec(ctx, "UPDATE node_messages SET conversation_key=NULL WHERE account_id=$1", liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	served("before the backfill", false)
	total, batches := 0, 0
	for {
		filled, done, err := repository.FillConversationKeys(ctx, 2)
		if err != nil {
			t.Fatal(err)
		}
		total, batches = total+filled, batches+1
		if done {
			break
		}
		if batches > 10 {
			t.Fatal("the backfill never finished")
		}
	}
	if total != len(want) || batches != 3 {
		t.Fatalf("filled %d rows in %d batches, want %d in 3", total, batches, len(want))
	}
	check("backfill")
	served("backfill", true)
	if filled, done, err := repository.FillConversationKeys(ctx, 2); err != nil || filled != 0 || !done {
		t.Fatalf("a second pass: filled %d, done %v, %v", filled, done, err)
	}
}

package ffi

import (
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/threading"
)

// Gmail's threads through the core (Spec A phase 5, decision 10; P5-h1b): a Gmail OAuth account synced from the IMAP
// fixture standing in for Gmail (DebugStartIMAPFixture's serveAs gmail) stores each message's X-GM-THRID, threads by
// Gmail's threads (in the spike corpus each message is a thread of its own, so it keeps its header ID), and its
// backfill job finds nothing left to read and writes its marker. core/engine/device's Gmail tests carry the rule's
// transcript (splits, joins, a backfill a checkpoint stops, replies that arrive meanwhile).
func TestServeAsGmailThreadsByXGMTHRID(t *testing.T) {
	w := newAccountWorld(t, nil)
	w.httpFixture(`{` + googleTokenHost + `,"answers":[` + tokenAnswer("A1", "", "https://mail.google.com/") + `]}`)
	w.ok(w.call(`{"kind":"DebugStartIMAPFixture","username":"me@example.com","password":"A1","messageCount":4,"serveAs":"gmail"}`))
	w.vault.set("acc_me/googleRefreshToken", "R1")
	w.ok(w.call(`{"kind":"RegisterAccount","accountID":"acc_me","email":"me@example.com","username":"me@example.com",` +
		`"servers":{"imap":{"host":"imap.gmail.com","port":993,"security":"ssl"},"smtp":{"host":"smtp.gmail.com","port":465,"security":"implicitTLS"}},` +
		`"authKind":"oauthGoogle","secretRefs":{"refreshToken":{"accountID":"acc_me","kind":"googleRefreshToken"}},` +
		`"oauthClient":{"clientID":"00000000-0000-0000-0000-000000000001"}}`))
	w.ok(w.submit(`{"kind":"SyncNow","accountID":"acc_me"}`))
	c := lookup(w.handle)
	if c == nil {
		t.Fatal("no core")
	}
	if !c.sync.engine.WaitPasses(10 * time.Second) {
		t.Fatal("the backfill job didn't end")
	}
	rows, err := c.sync.store.DumpRows(c.ctx, `SELECT id, thread_id, header_thread_id, provider_thread_id, rfc_message_id
        FROM messages WHERE account_id = 'acc_me'`)
	if err != nil || len(rows) != 4 {
		t.Fatalf("rows %v, %v", rows, err)
	}
	threads := map[string]bool{}
	for _, row := range rows {
		provider, _ := row["provider_thread_id"].(string)
		if provider == "" {
			t.Fatalf("%v has no X-GM-THRID", row["id"])
		}
		threads[provider] = true
		rfc, _ := row["rfc_message_id"].(string)
		if want := threading.ThreadID("acc_me", rfc, "", nil, "", ""); row["thread_id"] != want || row["header_thread_id"] != want {
			t.Fatalf("%v: thread %v, header %v, want %s", row["id"], row["thread_id"], row["header_thread_id"], want)
		}
	}
	if len(threads) != 4 {
		t.Fatalf("Gmail threads %v, want four", threads)
	}
	marker, err := c.sync.store.DumpRows(c.ctx, `SELECT value FROM core_store_meta WHERE key = 'thread_backfill:acc_me'`)
	if err != nil || len(marker) != 1 {
		t.Fatalf("backfill marker %v, %v", marker, err)
	}
}

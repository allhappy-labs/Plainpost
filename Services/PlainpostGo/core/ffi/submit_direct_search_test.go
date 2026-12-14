package ffi

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
)

func TestDirectWindowedSearchAndTimeBasedKeepDays(t *testing.T) {
	now := time.Now().UTC()
	msgs := []providertest.Message{
		{
			Raw: []byte(fmt.Sprintf(
				"Message-ID: <old-foletti@example.com>\r\nFrom: Foletti Computer <orders@foletti.ch>\r\nTo: me@example.com\r\nSubject: Order #555001\r\nDate: %s\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nOld Foletti receipt from 8 months ago\r\n",
				now.AddDate(0, -8, 0).Format(time.RFC1123Z),
			)),
			InternalDate: now.AddDate(0, -8, 0),
		},
		{
			Raw: []byte(fmt.Sprintf(
				"Message-ID: <mid-note@example.com>\r\nFrom: Alice <alice@example.com>\r\nTo: me@example.com\r\nSubject: Mid note\r\nDate: %s\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nThree months ago note\r\n",
				now.AddDate(0, -3, 0).Format(time.RFC1123Z),
			)),
			InternalDate: now.AddDate(0, -3, 0),
		},
		{
			Raw: []byte(fmt.Sprintf(
				"Message-ID: <recent-foletti@example.com>\r\nFrom: Foletti Computer <orders@foletti.ch>\r\nTo: me@example.com\r\nSubject: Order #710789\r\nDate: %s\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nRecent Foletti order\r\n",
				now.AddDate(0, 0, -3).Format(time.RFC1123Z),
			)),
			InternalDate: now.AddDate(0, 0, -3),
		},
	}
	trashMsgs := []providertest.Message{
		{
			Raw: []byte(fmt.Sprintf(
				"Message-ID: <trash-foletti@example.com>\r\nFrom: Foletti Computer <orders@foletti.ch>\r\nTo: me@example.com\r\nSubject: Deleted Foletti Order\r\nDate: %s\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nDeleted Foletti receipt\r\n",
				now.AddDate(0, -7, 0).Format(time.RFC1123Z),
			)),
			InternalDate: now.AddDate(0, -7, 0),
		},
		{
			Raw: []byte(fmt.Sprintf(
				"Message-ID: <trash-recent@example.com>\r\nFrom: Other <o@example.com>\r\nTo: me@example.com\r\nSubject: Recent trash\r\nDate: %s\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nRecent trash item\r\n",
				now.AddDate(0, 0, -2).Format(time.RFC1123Z),
			)),
			InternalDate: now.AddDate(0, 0, -2),
		},
	}
	server, err := providertest.Serve(providertest.Options{
		User: "me@example.com", Password: "pw",
		Mailboxes: []providertest.Mailbox{
			{Name: "INBOX", SpecialUse: `\Inbox`, Messages: msgs},
			{Name: "Trash", SpecialUse: `\Trash`, Messages: trashMsgs},
		},
		Condstore: true,
	}, providertest.ServeConfig{IMAPAddress: "127.0.0.1:0", SMTPAddress: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })

	w := newAccountWorld(t, nil)
	w.vault.mu.Lock()
	w.vault.secrets["acc_me/imapPassword"], w.vault.secrets["acc_me/smtpPassword"] = "pw", "pw"
	w.vault.mu.Unlock()
	imap, smtp := server.Endpoints()
	w.ok(w.call(fmt.Sprintf(`{"kind":"RegisterAccount","accountID":"acc_me","email":"me@example.com","username":"me@example.com",`+
		`"servers":{"imap":{"host":%q,"port":%d,"security":"ssl"},"smtp":{"host":%q,"port":%d,"security":"startTLS"}},`+
		`"authKind":"password","secretRefs":{"imapPassword":{"accountID":"acc_me","kind":"imapPassword"},"smtpPassword":{"accountID":"acc_me","kind":"smtpPassword"}}}`,
		imap.Host, imap.Port, smtp.Host, smtp.Port)))
	// Enable Trash sync as recent so Trash is also windowed and tests M3 exclusion.
	w.ok(w.call(`{"kind":"JournalIntent","ops":[{"kind":"SaveMailboxSyncPreference","accountID":"acc_me","mailboxPath":"Trash","mode":"recent"}]}`))

	// Save 30-day Keep on this device preference (matching new account setup) and verify readback.
	w.ok(w.call(`{"kind":"JournalIntent","ops":[{"kind":"SaveSyncPreferences","accountID":"acc_me","downloadCompleteHistory":false,"recentMessageLimit":100,"realTimeMonitoringEnabled":true,"keepDays":30}]}`))
	prefs := w.ok(w.call(`{"kind":"SyncPreferences","accountID":"acc_me"}`)).SyncPreferencesResult
	if prefs.Preferences == nil || prefs.Preferences.KeepDays == nil || *prefs.Preferences.KeepDays != 30 {
		t.Fatalf("SyncPreferences keepDays = %+v, want 30", prefs.Preferences)
	}

	// First sync downloads only the 3-day-old message in INBOX (floor > 0).
	w.ok(w.submitWithin(`{"kind":"SyncNow","accountID":"acc_me"}`, 60e9))
	query := `{"list":"mailbox","path":"INBOX","accounts":{"all":false,"ids":["acc_me"]},"limit":100}`
	if rows := w.ok(w.call(`{"kind":"MailboxRows","query":` + query + `,"grouping":"message"}`)).MailboxRowsResult; len(rows.Rows) != 1 {
		t.Fatalf("after 30d sync: %d rows, want 1", len(rows.Rows))
	}

	// M6: NodeSearchAccounts lists acc_me in BOTH AccountIDs and DirectWindowedAccountIDs.
	accounts := w.ok(w.call(`{"kind":"NodeSearchAccounts","scope":{"accountIDs":[],"mailboxIDs":[]}}`)).NodeSearchAccountsResult
	if len(accounts.AccountIDs) != 1 || accounts.AccountIDs[0] != "acc_me" {
		t.Fatalf("NodeSearchAccounts = %+v, want [acc_me]", accounts.AccountIDs)
	}
	if len(accounts.DirectWindowedAccountIDs) != 1 || accounts.DirectWindowedAccountIDs[0] != "acc_me" {
		t.Fatalf("M6 DirectWindowedAccountIDs = %+v, want [acc_me]", accounts.DirectWindowedAccountIDs)
	}

	// Record cursor before Direct search so we can verify H5 (sparse hits leave cursor untouched).
	db := lookup(w.handle).sync.store
	cursorBefore, haveBefore, err := db.SyncCursor(context.Background(), "acc_me", "INBOX")
	if err != nil || !haveBefore {
		t.Fatalf("SyncCursor before search = %+v, %v, %v", cursorBefore, haveBefore, err)
	}

	// M3 + H5: NodeSearch finds the 8-month-old INBOX Foletti email, excludes Trash Foletti email,
	// and leaves core_sync_cursors untouched.
	found := w.ok(w.submitWithin(`{"kind":"NodeSearch","query":"foletti","scope":{"accountIDs":[],"mailboxIDs":[]},"mode":"messages","limit":20}`, 60e9)).NodeSearchResult
	if len(found.Hits) != 1 || found.Hits[0].MessageSearchHit == nil || found.Hits[0].MessageSearchHit.Subject != "Order #555001" {
		t.Fatalf("NodeSearch Direct hits = %+v, want single INBOX hit Order #555001 (Trash excluded)", found.Hits)
	}
	if len(found.BodySearch.DirectSearchedAccountIDs) != 1 || found.BodySearch.DirectSearchedAccountIDs[0] != "acc_me" {
		t.Fatalf("DirectSearchedAccountIDs = %+v, want [acc_me]", found.BodySearch.DirectSearchedAccountIDs)
	}
	if len(found.BodySearch.PartialHistoryAccountIDs) != 0 || len(found.BodySearch.TruncatedAccountIDs) != 0 {
		t.Fatalf("unexpected partial/truncated = %+v", found.BodySearch)
	}
	cursorAfter, _, err := db.SyncCursor(context.Background(), "acc_me", "INBOX")
	if err != nil || cursorAfter != cursorBefore {
		t.Fatalf("H5: cursor mutated by Direct search: before=%+v after=%+v", cursorBefore, cursorAfter)
	}

	// When IMAP server is down, NodeSearch reports PartialHistoryAccountIDs = [acc_me] cleanly (no error).
	server.SetDown(true)
	offline := w.ok(w.submitWithin(`{"kind":"NodeSearch","query":"foletti","scope":{"accountIDs":[],"mailboxIDs":[]},"mode":"messages","limit":20}`, 60e9)).NodeSearchResult
	if len(offline.BodySearch.PartialHistoryAccountIDs) != 1 || offline.BodySearch.PartialHistoryAccountIDs[0] != "acc_me" {
		t.Fatalf("offline PartialHistoryAccountIDs = %+v, want [acc_me]", offline.BodySearch.PartialHistoryAccountIDs)
	}
	server.SetDown(false)

	// Widening Keep on this device from 30 -> 180 days backfills the 3-month-old message on SyncNow!
	w.ok(w.call(`{"kind":"JournalIntent","ops":[{"kind":"SaveSyncPreferences","accountID":"acc_me","downloadCompleteHistory":false,"recentMessageLimit":100,"realTimeMonitoringEnabled":true,"keepDays":180}]}`))
	w.ok(w.submitWithin(`{"kind":"SyncNow","accountID":"acc_me"}`, 60e9))
	// Wait briefly for the background continuation to finish widening the window.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		rows := w.ok(w.call(`{"kind":"MailboxRows","query":` + query + `,"grouping":"message"}`)).MailboxRowsResult
		if len(rows.Rows) == 2 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if rows := w.ok(w.call(`{"kind":"MailboxRows","query":` + query + `,"grouping":"message"}`)).MailboxRowsResult; len(rows.Rows) != 2 {
		t.Fatalf("after widening to 180d: %d rows, want 2", len(rows.Rows))
	}
}

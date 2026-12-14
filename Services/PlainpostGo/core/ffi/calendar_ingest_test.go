package ffi

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// P7-i1 through the ABI: the writer's device engine carries its calendar hooks (startEngine). A Direct account's
// invitation mail synced by SyncNow is described and ingested without any seeding, CalendarInvitations answers it, and
// erasing the message on the device removes the calendar's rows of it. A sync with no calendar mail opens no calendar
// file.
func TestCalendarDirectInvitationsFromADeviceSync(t *testing.T) {
	w, c, id := syncedDirectInvitation(t)

	// Erasure on the device (to Trash, then Delete Permanently there) reaches the calendar.
	ctx := context.Background()
	if _, err := c.sync.engine.PerformAction(ctx, device.ActionRequest{AccountID: "acc_me", MessageID: id, Action: device.ActionDelete}); err != nil {
		t.Fatal(err)
	}
	w.ok(w.submit(`{"kind":"SyncNow","accountID":"acc_me"}`))
	if _, err := c.sync.engine.PerformAction(ctx, device.ActionRequest{AccountID: "acc_me", MessageID: id, Action: device.ActionDeletePermanently, ShownIn: "Trash"}); err != nil {
		t.Fatal(err)
	}
	assertNoCalendarRows(t, c, "acc_me", id)
}

// Account deletion (the apps' PurgeAccountMail, then RemoveAccount without deleteSecrets) erases what the calendar keeps
// of the account's messages: their leaves are mail content.
func TestCalendarDirectInvitationsGoWithAccountDeletion(t *testing.T) {
	w, c, id := syncedDirectInvitation(t)
	w.ok(w.submit(`{"kind":"AccountStoreWrite","ops":[{"kind":"PurgeAccountMail","accountID":"acc_me"}]}`))
	w.ok(w.call(`{"kind":"RemoveAccount","accountID":"acc_me"}`))
	assertNoCalendarRows(t, c, "acc_me", id)
}

func assertNoCalendarRows(t *testing.T, c *core, accountID, id string) {
	t.Helper()
	ctx := context.Background()
	db, release, err := c.calendarStore(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	account, _ := device.AccountIdentity(accountID)
	counts, err := db.MessageRows(ctx, account, id)
	if err != nil {
		t.Fatal(err)
	}
	for table, n := range counts {
		if n != 0 {
			t.Fatalf("%s keeps %d rows of the erased message", table, n)
		}
	}
}

// syncedDirectInvitation syncs one invitation mail to acc_me and waits until CalendarInvitations answers it actionable.
func syncedDirectInvitation(t *testing.T) (*accountWorld, *core, string) {
	t.Helper()
	w := newAccountWorld(t, nil)
	started := w.ok(w.call(`{"kind":"DebugStartIMAPFixture","username":"me@example.com","password":"pw","messageCount":2}`)).DebugIMAPFixtureStarted
	w.vault.set("acc_me/imapPassword", "pw")
	w.vault.set("acc_me/smtpPassword", "pw")
	w.ok(w.call(fixtureRegistration("acc_me", started)))
	c := lookup(w.handle)
	calendarFile := filepath.Join(c.config.DataDir, store.CalendarFileName)

	w.ok(w.submit(`{"kind":"SyncNow","accountID":"acc_me"}`))
	if _, err := os.Stat(calendarFile); err == nil {
		t.Fatal("a sync with no calendar mail made a calendar file")
	}

	c.sync.mu.Lock()
	server := c.sync.imapFixtures[0].(*providertest.Server)
	c.sync.mu.Unlock()
	server.Deliver("INBOX", []byte("Message-ID: <abi-review@example.org>\r\nFrom: Olga <organizer@example.org>\r\nTo: me@example.com\r\n"+
		"Subject: Invitation: Review\r\nDate: Tue, 10 Nov 2026 09:00:00 +0000\r\nMIME-Version: 1.0\r\n"+
		"Content-Type: text/calendar; charset=utf-8; method=REQUEST\r\n\r\n"+directInvitation))
	w.ok(w.submit(`{"kind":"SyncNow","accountID":"acc_me"}`))
	rows, err := c.sync.store.DumpRows(c.ctx, `SELECT id FROM messages WHERE subject = 'Invitation: Review'`)
	if err != nil || len(rows) != 1 {
		t.Fatalf("synced invitation: %v %d", err, len(rows))
	}
	id := rows[0]["id"].(string)
	request := fmt.Sprintf(`{"kind":"CalendarInvitations","accountID":"acc_me","messageIDs":[%q]}`, id)
	var invitations []api.CalendarWireInvitation
	deadline := time.Now().Add(10 * time.Second)
	for {
		invitations = w.ok(w.call(request)).CalendarInvitationsResult.Invitations
		if len(invitations) == 1 && invitations[0].State == api.CalendarWireInvitationStateActionable || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(invitations) != 1 || invitations[0].State != api.CalendarWireInvitationStateActionable || invitations[0].Title != "Review" {
		t.Fatalf("invitations %+v", invitations)
	}
	return w, c, id
}

// fixtureRegistration is RegisterAccount for accountID on the core's IMAP fixture (as me@example.com, password pw).
func fixtureRegistration(accountID string, started *api.DebugIMAPFixtureStarted) string {
	return fmt.Sprintf(`{"kind":"RegisterAccount","accountID":%q,"email":"me@example.com","username":"me@example.com",`+
		`"servers":{"imap":{"host":%q,"port":%d,"security":"ssl"},"smtp":{"host":%q,"port":%d,"security":"implicitTLS"}},`+
		`"authKind":"password","secretRefs":{"imapPassword":{"accountID":%q,"kind":"imapPassword"},"smtpPassword":{"accountID":%q,"kind":"smtpPassword"}}}`,
		accountID, started.Host, started.Port, started.Host, *started.SMTPPort, accountID, accountID)
}

// imapFixture is the core's first IMAP fixture's registration details (DebugStartIMAPFixture's answer).
func imapFixture(t *testing.T, c *core) *api.DebugIMAPFixtureStarted {
	t.Helper()
	c.sync.mu.Lock()
	server := c.sync.imapFixtures[0].(*providertest.Server)
	c.sync.mu.Unlock()
	imap, smtp := server.Endpoints()
	smtpPort := int64(smtp.Port)
	return &api.DebugIMAPFixtureStarted{Host: imap.Host, Port: int64(imap.Port), SMTPPort: &smtpPort}
}

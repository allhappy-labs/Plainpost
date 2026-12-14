package device

import (
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail/identity"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
)

// PRV-5: two folders whose stableIDs collide keep two mailbox rows (CacheMailboxes replaced one with the other by
// ID before), every listing leaves them alone, and a message without a Message-ID in the non-canonical one gets
// that folder's disambiguated local ID. Folders that collide with nothing keep their old IDs.
func TestCollidingFoldersKeepTheirOwnRows(t *testing.T) {
	boxes := defaultMailboxes(nil, nil)
	boxes = append(boxes,
		providertest.Mailbox{Name: "Receipts", Messages: []providertest.Message{{Raw: rawMessage("", "a@example.test", "Upper", "1")}}},
		providertest.Mailbox{Name: "receipts", Messages: []providertest.Message{{Raw: rawMessage("", "b@example.test", "Lower", "2")}}},
	)
	f := newFixture(t, boxes)
	f.sync(Request{Mailboxes: []string{"Receipts", "receipts"}})

	rows := f.rows(`SELECT id, path FROM mailboxes WHERE lower(path) = 'receipts' ORDER BY path`)
	if len(rows) != 2 || rows[0]["path"] != "Receipts" || rows[1]["path"] != "receipts" {
		t.Fatalf("mailbox rows %v, want one per folder", rows)
	}
	if rows[0]["id"] != identity.MailboxID(testAccount, "Receipts") {
		t.Fatalf("the bytewise lowest folder changed ID: %v", rows[0]["id"])
	}
	if rows[1]["id"] == rows[0]["id"] || rows[1]["id"] != identity.MailboxIDAmong(testAccount, "receipts", []string{"Receipts"}) {
		t.Fatalf("the other folder's ID %v", rows[1]["id"])
	}
	if inbox := f.rows(`SELECT id FROM mailboxes WHERE path = 'INBOX'`); len(inbox) != 1 || inbox[0]["id"] != identity.MailboxID(testAccount, "INBOX") {
		t.Fatalf("a folder without a collision changed ID: %v", inbox)
	}

	upper := identity.LocalMessageID(testAccount, "Receipts", int64(f.server.UIDValidity("Receipts")), 1)
	lower := identity.LocalMessageIDAmong(testAccount, "receipts", []string{"Receipts"}, int64(f.server.UIDValidity("receipts")), 1)
	for _, id := range []string{upper, lower} {
		if n := f.count(`SELECT count(*) FROM messages WHERE id = ?`, id); n != 1 {
			t.Fatalf("no message %s", id)
		}
	}

	// The next listing is identical: nothing is rewritten.
	changed := f.events.changed
	f.sync(Request{Mailboxes: []string{"Receipts", "receipts"}})
	if f.events.changed != changed {
		t.Fatal("a repeat listing rewrote the colliding mailbox rows")
	}
}

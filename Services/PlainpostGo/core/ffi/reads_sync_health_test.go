package ffi

import (
	"encoding/json"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// SyncStatus answers the engine's health record as the schema's syncHealth and syncActivity: empty members absent,
// an activity without a health (a first pass running) on its own.
func TestSyncHealthResult(t *testing.T) {
	if health, activity := syncHealthResult(nil); health != nil || activity != nil {
		t.Fatal("no record answers nothing")
	}
	health, activity := syncHealthResult(&sqlite.SyncHealthRecord{State: "retrying", Since: 10, Failures: 2, Problem: "offline",
		Reason: "Plainpost can't reach Gmail.", Action: "retry", NextRetryAt: 70, UpdatedAt: 40,
		Activity: &sqlite.SyncActivityRecord{MailboxPath: "[Gmail]/Sent Mail", MailboxName: "Sent Mail", Kind: "history", StartedAt: 30}})
	got, _ := json.Marshal(struct {
		Health   any `json:"health"`
		Activity any `json:"activity"`
	}{health, activity})
	want := `{"health":{"state":"retrying","since":10,"failures":2,"problem":"offline","reason":"Plainpost can't reach Gmail.","action":"retry","nextRetryAt":70,"updatedAt":40},"activity":{"mailboxPath":"[Gmail]/Sent Mail","mailboxName":"Sent Mail","kind":"history","startedAt":30}}`
	if string(got) != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	health, activity = syncHealthResult(&sqlite.SyncHealthRecord{Activity: &sqlite.SyncActivityRecord{MailboxPath: "INBOX", Kind: "downloading"}})
	if health != nil || activity == nil || activity.MailboxName != nil {
		t.Fatalf("activity only: %+v %+v", health, activity)
	}
}

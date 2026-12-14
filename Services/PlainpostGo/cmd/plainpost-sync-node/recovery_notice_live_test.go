package main

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
)

// A use really writes the service notice the other devices get as a push, in
// its tenant, naming the new device. Nothing else about the key is in it.
func TestLiveRecoveryUseQueuesAServiceNotice(t *testing.T) {
	if os.Getenv("TEST_POSTGRES_URL") == "" {
		t.Skip("TEST_POSTGRES_URL is required")
	}
	node := newMultiConformanceNode(t).(*multiConformanceNode)
	defer node.close()
	d := node.Device(t)
	// The account holds no mail account yet: the notice still has somewhere to go.
	key := d.addRecoveryKey(t)
	use := d.buildRecoveryUse(t, key, d.trustChain(t))
	if response := d.raw(t, http.MethodPost, "/v1/recovery/use", use.body); response.Status != http.StatusOK {
		t.Fatalf("use = %d %s", response.Status, response.Body)
	}
	var subject, sender string
	var mailbox []byte
	if err := node.owner.QueryRow(context.Background(), "SELECT subject, sender, logical_mailbox FROM node_notification_events WHERE tenant_id=$1 AND kind='recovery_key_used' AND event_id LIKE 'recovery-key-used:%'", node.tenant.String()).Scan(&subject, &sender, &mailbox); err != nil {
		t.Fatal(err)
	}
	// Addressed to the account, so an account with no mailbox is told too.
	want := notification.AccountNoticeMailbox(d.account)
	if !bytes.Equal(mailbox, want[:]) {
		t.Fatalf("addressed to %x, want the account's %x", mailbox, want)
	}
	if !strings.Contains(subject, "A recovery key added a new iPhone or iPad on ") || strings.Contains(subject, "Recovered iPhone") || !strings.Contains(subject, "replace your recovery key") || sender != "Plainpost Sync" {
		t.Fatalf("notice = %q from %q", subject, sender)
	}
}

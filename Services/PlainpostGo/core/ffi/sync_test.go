package ffi

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// The device sync through the ABI (P4-c): the writer opens core-mail.sqlite, DebugStartIMAPFixture serves the spike
// corpus, SyncNow syncs a registered password account into the store with SyncState and MailboxChanged events, and
// the request kinds' roles and bounds hold.

func TestSyncNowThroughTheABI(t *testing.T) {
	w := newAccountWorld(t, nil)
	started := w.ok(w.call(`{"kind":"DebugStartIMAPFixture","username":"me@example.com","password":"pw","messageCount":120}`))
	fixture := started.DebugIMAPFixtureStarted
	if fixture == nil {
		t.Fatalf("result = %+v", started)
	}
	w.vault.set("acc_me/imapPassword", "pw")
	w.vault.set("acc_me/smtpPassword", "pw")
	w.ok(w.call(fmt.Sprintf(`{"kind":"RegisterAccount","accountID":"acc_me","email":"me@example.com","username":"me@example.com",`+
		`"servers":{"imap":{"host":%q,"port":%d,"security":"ssl"},"smtp":{"host":%q,"port":%d,"security":"implicitTLS"}},`+
		`"authKind":"password","secretRefs":{"imapPassword":{"accountID":"acc_me","kind":"imapPassword"},"smtpPassword":{"accountID":"acc_me","kind":"smtpPassword"}}}`,
		fixture.Host, fixture.Port, fixture.Host, fixture.Port)))

	if response := w.call(`{"kind":"SyncNow","accountID":"acc_me"}`); response.Ok || response.Error.Code != api.CoreErrorCodeUnsupportedRequest {
		t.Fatalf("SyncNow through call = %+v", response)
	}
	w.ok(w.submit(`{"kind":"HistoricalSync","accountID":"acc_me","mailbox":"INBOX"}`))
	w.events.waitFor(t, "MailboxChanged", func(e api.EventEnvelope) bool {
		return e.Event.MailboxChanged != nil && e.Event.MailboxChanged.Seq > 0
	})
	w.events.waitFor(t, "SyncState done", func(e api.EventEnvelope) bool {
		return e.Event.SyncState != nil && e.Event.SyncState.Phase == api.SyncStatePhaseDone
	})
	w.ok(w.submit(`{"kind":"SyncNow"}`))
	w.ok(w.submit(`{"kind":"RunFor","deadlineMs":5000}`))
	// CR-9: the sync pass reads the core's own rules; the host's push is gone.
	if response := w.call(`{"kind":"SetMailRules","rules":[]}`); response.Ok || response.Error.Code != api.CoreErrorCodeInvalidRequest {
		t.Fatalf("SetMailRules = %+v, want it refused as no request", response)
	}
	Lifecycle(w.handle, LifecycleSuspending)
	Lifecycle(w.handle, LifecycleForeground)
	if response := w.submit(`{"kind":"SyncNow","accountID":"acc_nobody"}`); response.Ok || response.Error.Code != api.CoreErrorCodeUnknownAccount {
		t.Fatalf("unknown account = %+v", response.Error)
	}
	if response := w.call(`{"kind":"RunFor","deadlineMs":0}`); response.Ok || response.Error.Code != api.CoreErrorCodeInvalidRequest {
		t.Fatalf("RunFor 0 = %+v", response)
	}
}

func TestReaderRefusesSyncAndWriterCreatesTheStore(t *testing.T) {
	handle, dir := openCore(t, nil, Host{})
	_ = handle
	if _, err := os.Stat(filepath.Join(dir, "core-mail.sqlite")); err != nil {
		t.Fatalf("the writer didn't create the store: %v", err)
	}
	events := newRecorder()
	reader, _ := openCore(t, map[string]any{"role": "reader", "dataDir": dir}, events.host())
	callID := uint64(1)
	submitJSON(reader, callID, `{"request":{"kind":"SyncNow"}}`)
	if response := events.callResult(t, callID); response.Ok || response.Error.Code != api.CoreErrorCodeForbidden {
		t.Fatalf("reader SyncNow = %+v", response)
	}
}

package ffi

import (
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// DebugStartIMAPFixture's serveAs (R4-F4): an OAuth account's sync, which always signs in to its provider's own
// servers, reaches the fixture. It needs debugHooks and allowTestAnchors, which only a DEBUG bridge sets.

func TestServeAsGates(t *testing.T) {
	request := `{"kind":"DebugStartIMAPFixture","username":"me@example.com","password":"A1","messageCount":1,"serveAs":"gmail"}`
	for name, test := range map[string]struct {
		config map[string]any
		code   api.CoreErrorCode
	}{
		"no debugHooks":       {map[string]any{"debugHooks": false, "allowTestAnchors": true}, api.CoreErrorCodeDebugDisabled},
		"no allowTestAnchors": {map[string]any{"debugHooks": true, "allowTestAnchors": false}, api.CoreErrorCodeForbidden},
		"neither":             {map[string]any{"debugHooks": false, "allowTestAnchors": false}, api.CoreErrorCodeDebugDisabled},
	} {
		t.Run(name, func(t *testing.T) {
			w := newAccountWorld(t, test.config)
			if response := w.call(request); response.Ok || response.Error == nil || response.Error.Code != test.code {
				t.Fatalf("response = %+v, want %s", response.Error, test.code)
			}
		})
	}
	w := newAccountWorld(t, nil)
	if response := w.call(`{"kind":"DebugStartIMAPFixture","username":"u","password":"p","messageCount":1,"serveAs":"icloud"}`); response.Ok {
		t.Fatal("an unknown serveAs was accepted")
	}
}

// A Gmail OAuth account syncs from the fixture: the core refreshes the stored grant at the scripted token endpoint
// and signs in over XOAUTH2 with the new access token.
func TestServeAsGmailSyncsAnOAuthAccount(t *testing.T) {
	w := newAccountWorld(t, nil)
	httpID := w.httpFixture(`{` + googleTokenHost + `,"answers":[` + tokenAnswer("A1", "", "https://mail.google.com/") + `]}`)
	w.ok(w.call(`{"kind":"DebugStartIMAPFixture","username":"me@example.com","password":"A1","messageCount":5,"serveAs":"gmail"}`))
	w.vault.set("acc_me/googleRefreshToken", "R1")
	w.ok(w.call(`{"kind":"RegisterAccount","accountID":"acc_me","email":"me@example.com","username":"me@example.com",` +
		`"servers":{"imap":{"host":"imap.gmail.com","port":993,"security":"ssl"},"smtp":{"host":"smtp.gmail.com","port":465,"security":"implicitTLS"}},` +
		`"authKind":"oauthGoogle","secretRefs":{"refreshToken":{"accountID":"acc_me","kind":"googleRefreshToken"}},` +
		`"oauthClient":{"clientID":"00000000-0000-0000-0000-000000000001"}}`))
	w.ok(w.submit(`{"kind":"SyncNow","accountID":"acc_me"}`))
	count := w.ok(w.call(`{"kind":"MailboxCount","query":{"list":"mailbox","path":"INBOX","accounts":{"all":false,"ids":["acc_me"]},"limit":0}}`)).MailboxCountResult
	if count == nil || count.Count != 5 {
		t.Fatalf("INBOX count = %+v, want 5", count)
	}
	requests := w.httpRequests(httpID)
	if len(requests) == 0 || deref(requests[0].RefreshToken) != "R1" {
		t.Fatalf("token requests = %+v", requests)
	}
}

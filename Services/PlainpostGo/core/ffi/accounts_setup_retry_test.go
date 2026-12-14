package ffi

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/mail/identity"
	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// A 503 at setup means retrying, on the core's registry path (CR-6). Main's CoreOAuthAccountIntegrationTests checked
// it through the Swift engine before the registry moved into the core; CR-6 deleted that test with the Swift path.
//
// An OAuth account as AddAccount leaves it once its login check passed (the secret in the vault, the registry row and
// setup INBOX, the account engine's registration) whose first pass finds the provider's token endpoint down: a
// transient failure the core retries quietly. Setup stands: the pass answers Accepted, the account's health is
// retrying, it stays signed in (a 503 asks for no new sign-in), and the pass refreshed the grant setup stored.
// AddAccount's own login check dials the provider's real servers (the fixture's stand-in redirects sync sessions
// only), so the test stores what that check would.
func TestA503AtSetupsFirstSyncMeansRetrying(t *testing.T) {
	w := newAccountWorld(t, map[string]any{"oauthClients": map[string]any{"microsoft": map[string]any{"clientID": "00000000-0000-0000-0000-000000000009"}}})
	w.ok(w.call(`{"kind":"DebugStartIMAPFixture","username":"me@outlook.com","password":"A1","messageCount":1,"serveAs":"microsoft"}`))
	tokens := w.httpFixture(`{"host":"login.microsoftonline.com","path":"/common/oauth2/v2.0/token","answers":[` +
		`{"status":503,"body":"{\"error\":\"temporarily_unavailable\"}"}]}`)
	id := rules.StableAccountID(rules.PersonalScope, "me@outlook.com")

	c := lookup(w.handle)
	row := sqlite.RegistryAccount{ID: id, Scope: rules.PersonalScope.String(), Email: "me@outlook.com", DisplayName: "Me",
		Username: "me@outlook.com", AuthKind: sqlite.RegistryAuthOAuthMicrosoft, AuthState: sqlite.RegistryAuthStateOK,
		IMAP:   sqlite.RegistryEndpoint{Host: "outlook.office365.com", Port: 993, Security: "ssl"},
		SMTP:   sqlite.RegistryEndpoint{Host: "smtp.office365.com", Port: 587, Security: "startTLS"},
		Origin: sqlite.RegistryOriginDevice}
	w.vault.secrets[id+"/microsoftRefreshToken"] = "R1"
	inbox := sqlite.SetupInbox{ID: identity.MailboxID(id, "INBOX"), Name: "INBOX", Path: "INBOX", SpecialUse: &inboxSpecialUse}
	if added, err := c.sync.store.AddRegistryAccount(context.Background(), row, inbox, time.Now()); err != nil || !added {
		t.Fatalf("AddRegistryAccount = %v, %v", added, err)
	}
	account, err := registration(row)
	if err == nil {
		err = c.accounts.CheckRegistration(account)
	}
	if err == nil {
		err = c.accounts.Register(account)
	}
	if err != nil {
		t.Fatal(err)
	}
	c.announceAccounts(true, id)

	// Setup's first pass (the apps' AccountSetupService syncs the INBOX once the add answered): a 503 refresh.
	if response := w.submit(fmt.Sprintf(`{"kind":"SyncNow","accountID":%q}`, id)); !response.Ok {
		t.Fatalf("SyncNow over a down token endpoint failed setup: %+v", response.Error)
	}
	requests := w.httpRequests(tokens)
	if len(requests) == 0 || deref(requests[0].RefreshToken) != "R1" {
		t.Fatalf("the pass didn't refresh the stored grant: %+v", requests)
	}
	status := w.ok(w.call(fmt.Sprintf(`{"kind":"SyncStatus","accountIDs":[%q]}`, id))).SyncStatusResult
	index := slices.IndexFunc(status.Accounts, func(a api.AccountSyncState) bool { return a.AccountID == id })
	if index < 0 || status.Accounts[index].Health == nil || status.Accounts[index].Health.State != api.SyncHealthStateRetrying {
		t.Fatalf("health after a 503 = %+v, want retrying", status)
	}
	accounts := w.ok(w.call(`{"kind":"Accounts"}`)).AccountsResult
	if len(accounts.Accounts) != 1 || accounts.Accounts[0].AccountID != id || accounts.Accounts[0].AuthState != api.RegistryAccountAuthStateOk {
		t.Fatalf("Accounts after a 503 = %+v", accounts)
	}
}

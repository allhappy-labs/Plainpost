package ffi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/switcher"
	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The registry calls through the ABI (CR-5): AddAccount, UpdateAccount, DeleteAccount and Accounts against the
// in-core IMAP fixture (with its SMTP listener) and a fake vault, a deletion a failed step left and its resume, the
// switcher's catalog rows and the facts the Node client reads from the core. A canary password checks that a
// credential never reaches a log, an event, an error, a response or the store.

const credentialCanary = "pw-CANARY-7f3a9c"

// registryWorld is an account world with the IMAP fixture taking me@example.com with password.
type registryWorld struct {
	*accountWorld
	fixture api.DebugIMAPFixtureStarted
}

func newRegistryWorld(t *testing.T, password string) *registryWorld {
	t.Helper()
	w := newAccountWorld(t, nil)
	fixture := w.ok(w.call(fmt.Sprintf(`{"kind":"DebugStartIMAPFixture","username":"me@example.com","password":%q,"messageCount":1}`, password))).DebugIMAPFixtureStarted
	return &registryWorld{accountWorld: w, fixture: *fixture}
}

// servers is the fixture's IMAP (implicit TLS) and SMTP (STARTTLS) on loopback: a test build's security override.
func (w *registryWorld) servers() string {
	return fmt.Sprintf(`{"imap":{"host":%q,"port":%d,"security":"ssl"},"smtp":{"host":%q,"port":%d,"security":"startTLS"}}`,
		w.fixture.Host, w.fixture.Port, w.fixture.Host, *w.fixture.SMTPPort)
}

func (w *registryWorld) anchors() string { return fmt.Sprintf(`[%q]`, *w.fixture.CertificateDER) }

func (w *registryWorld) add(email, password string) api.ResponseEnvelope {
	w.t.Helper()
	return w.submitWithin(fmt.Sprintf(`{"kind":"AddAccount","profile":{"email":%q,"displayName":"Me","username":"me@example.com","servers":%s},`+
		`"credentials":{"kind":"password","imapPassword":%q},"trustAnchorsDER":%s,"timeoutSeconds":20}`,
		email, w.servers(), password, w.anchors()), 60*time.Second)
}

func (w *registryWorld) accounts() api.AccountsResult {
	w.t.Helper()
	return *w.ok(w.call(`{"kind":"Accounts"}`)).AccountsResult
}

// noCanary fails when the canary is in any event so far or in the store's files.
func (w *registryWorld) noCanary() {
	w.t.Helper()
	for _, event := range w.events.snapshot() {
		raw, _ := json.Marshal(event)
		if bytes.Contains(raw, []byte(credentialCanary)) {
			w.t.Fatalf("an event carries the credential: %s", raw)
		}
	}
	dir := lookup(w.handle).config.DataDir
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), "core-") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err == nil && bytes.Contains(raw, []byte(credentialCanary)) {
			w.t.Fatalf("%s holds the credential", entry.Name())
		}
	}
}

func responseHasCanary(response api.ResponseEnvelope) bool {
	raw, _ := json.Marshal(response)
	return bytes.Contains(raw, []byte(credentialCanary))
}

func TestRegistryCallsAddUpdateAndDeleteAnAccount(t *testing.T) {
	w := newRegistryWorld(t, credentialCanary)
	id := rules.StableAccountID(rules.PersonalScope, "me@example.com")

	// A refused login stores nothing, and its error names no credential.
	wrong := w.add("me@example.com", credentialCanary+"-wrong")
	if wrong.Ok || wrong.Error.Code != api.CoreErrorCodeProviderFailure || responseHasCanary(wrong) {
		t.Fatalf("a wrong password: %+v", wrong.Error)
	}
	if entries := w.vault.entries(); len(entries) != 0 {
		t.Fatalf("a refused add reached the vault: %v", entries)
	}
	if got := w.accounts(); !got.Loaded || len(got.Accounts) != 0 {
		t.Fatalf("Accounts after a refused add = %+v", got)
	}

	added := w.add("Me@Example.com ", credentialCanary)
	if !added.Ok || responseHasCanary(added) {
		t.Fatalf("add %+v", added.Error)
	}
	if got := added.Result.AccountAdded; got.AccountID != id || got.Outcome != api.AccountAddedOutcomeAdded {
		t.Fatalf("AccountAdded %+v, want %s", got, id)
	}
	w.events.waitFor(t, "AccountsChanged for the add", func(e api.EventEnvelope) bool {
		return e.Event.AccountsChanged != nil && slices.Equal(e.Event.AccountsChanged.AccountIDs, []string{id})
	})
	// The secrets went to the vault once each; the SMTP password is the IMAP one.
	if got, want := w.vault.entries(), []string{"put " + id + "/imapPassword " + credentialCanary, "put " + id + "/smtpPassword " + credentialCanary}; !slices.Equal(got, want) {
		t.Fatalf("vault %v, want %v", got, want)
	}
	listed := w.accounts()
	if !listed.Loaded || len(listed.Accounts) != 1 {
		t.Fatalf("Accounts = %+v", listed)
	}
	account := listed.Accounts[0]
	if account.AccountID != id || account.Scope != "personal" || account.DisplayName != "Me" || account.AuthKind != api.AccountAuthKindPassword ||
		account.AuthState != api.RegistryAccountAuthStateOk || account.Origin != api.RegistryAccountOriginDevice || account.Servers == nil ||
		account.Servers.SMTP.Security != api.SubmitSecurityStartTLS || account.Source == nil || account.Source.Source != "direct" || account.Source.Generation != 1 {
		t.Fatalf("account %+v", account)
	}
	// The engine serves it at once: a registered account's IMAP check.
	if verify := w.submitWithin(fmt.Sprintf(`{"kind":"VerifyIMAP","accountID":%q,"trustAnchorsDER":%s,"timeoutSeconds":20}`, id, w.anchors()), 60*time.Second); !verify.Ok {
		t.Fatalf("the added account isn't served: %+v", verify.Error)
	}
	// Adding it again changes nothing and checks nothing.
	before := len(w.vault.entries())
	if again := w.add("me@example.com", credentialCanary); !again.Ok || again.Result.AccountAdded.Outcome != api.AccountAddedOutcomeAlreadyOnDevice {
		t.Fatalf("add again %+v", again)
	}
	if len(w.vault.entries()) != before {
		t.Fatalf("a second add reached the vault: %v", w.vault.entries()[before:])
	}

	// UpdateAccount: the name and the Sent folder, then a new sign-in that clears needsSignIn.
	if response := w.submit(fmt.Sprintf(`{"kind":"UpdateAccount","accountID":%q,"displayName":"Work","sentMailbox":"Sent Items"}`, id)); !response.Ok {
		t.Fatalf("update %+v", response.Error)
	}
	if got := w.accounts().Accounts[0]; got.DisplayName != "Work" || got.SentMailbox == nil || *got.SentMailbox != "Sent Items" {
		t.Fatalf("after update %+v", got)
	}
	c := lookup(w.handle)
	if facts, err := (storeFacts{c}).NodeHostFacts(context.Background(), id); err != nil || facts.SentMailbox != "Sent Items" || facts.DraftsMailboxPath != "Drafts" {
		t.Fatalf("store facts %+v, %v", facts, err)
	}
	if _, err := c.sync.store.SetRegistryAuthState(context.Background(), id, sqlite.RegistryAuthStateNeedsSignIn, time.Now()); err != nil {
		t.Fatal(err)
	}
	signIn := w.submitWithin(fmt.Sprintf(`{"kind":"UpdateAccount","accountID":%q,"credentials":{"kind":"password","imapPassword":%q},"trustAnchorsDER":%s,"timeoutSeconds":20}`,
		id, credentialCanary, w.anchors()), 60*time.Second)
	if !signIn.Ok || responseHasCanary(signIn) {
		t.Fatalf("sign in again %+v", signIn.Error)
	}
	if got := w.accounts().Accounts[0]; got.AuthState != api.RegistryAccountAuthStateOk || got.DisplayName != "Work" {
		t.Fatalf("after sign-in %+v", got)
	}
	// A new sign-in the server refuses changes nothing, and its error names no credential.
	refused := w.submitWithin(fmt.Sprintf(`{"kind":"UpdateAccount","accountID":%q,"credentials":{"kind":"password","imapPassword":%q},"trustAnchorsDER":%s,"timeoutSeconds":20}`,
		id, credentialCanary+"-new", w.anchors()), 60*time.Second)
	if refused.Ok || refused.Error.Code != api.CoreErrorCodeProviderFailure || responseHasCanary(refused) {
		t.Fatalf("refused sign-in %+v", refused.Error)
	}
	if w.vault.secrets[id+"/imapPassword"] != credentialCanary {
		t.Fatal("a refused sign-in replaced the stored password")
	}

	// DeleteAccount: purge, secrets, rows, then AccountsChanged.
	deleted := w.submit(fmt.Sprintf(`{"kind":"DeleteAccount","accountID":%q}`, id))
	if !deleted.Ok || deleted.Result.AccountDeleted.AccountID != id {
		t.Fatalf("delete %+v", deleted.Error)
	}
	if got := w.accounts(); !got.Loaded || len(got.Accounts) != 0 {
		t.Fatalf("Accounts after delete = %+v", got)
	}
	for _, kind := range []string{"imapPassword", "smtpPassword", "googleRefreshToken", "microsoftRefreshToken"} {
		if _, kept := w.vault.secrets[id+"/"+kind]; kept {
			t.Fatalf("the vault kept %s", kind)
		}
	}
	if sources, _ := c.sync.store.MailSources(context.Background()); len(sources) != 0 {
		t.Fatalf("sources after delete %+v", sources)
	}
	if deletions, _ := c.sync.store.AccountDeletions(context.Background()); len(deletions) != 0 {
		t.Fatalf("deletion left open %+v", deletions)
	}
	if again := w.submit(fmt.Sprintf(`{"kind":"DeleteAccount","accountID":%q}`, id)); again.Ok || again.Error.Code != api.CoreErrorCodeUnknownAccount {
		t.Fatalf("delete again %+v", again)
	}
	w.noCanary()
}

func TestADeletionAFailedStepLeftFinishesLater(t *testing.T) {
	w := newRegistryWorld(t, credentialCanary)
	id := rules.StableAccountID(rules.PersonalScope, "me@example.com")
	if added := w.add("me@example.com", credentialCanary); !added.Ok {
		t.Fatalf("add %+v", added.Error)
	}
	w.vault.mu.Lock()
	w.vault.failDeletes = 4 // the vault is locked: every secret delete fails once
	w.vault.mu.Unlock()
	failed := w.submit(fmt.Sprintf(`{"kind":"DeleteAccount","accountID":%q}`, id))
	if failed.Ok || failed.Error.Code != api.CoreErrorCodeHostFailed {
		t.Fatalf("delete with a locked vault %+v", failed)
	}
	// The account is gone from Accounts while its deletion is under way; UpdateAccount doesn't see it either.
	if got := w.accounts(); len(got.Accounts) != 0 {
		t.Fatalf("Accounts during the deletion = %+v", got)
	}
	if response := w.submit(fmt.Sprintf(`{"kind":"UpdateAccount","accountID":%q,"displayName":"x"}`, id)); response.Ok || response.Error.Code != api.CoreErrorCodeUnknownAccount {
		t.Fatalf("update during the deletion %+v", response)
	}
	c := lookup(w.handle)
	if facts, _ := (storeFacts{c}).NodeHostFacts(context.Background(), id); !facts.DeletionPending {
		t.Fatal("the facts don't say a deletion is under way")
	}
	// The writer's next open finishes it (here: the same resume, on demand).
	changes := func() int {
		n := 0
		for _, e := range w.events.snapshot() {
			if e.Event.AccountsChanged != nil && slices.Equal(e.Event.AccountsChanged.AccountIDs, []string{id}) {
				n++
			}
		}
		return n
	}
	before := changes() // the add's
	c.resumeAccountDeletions()
	w.events.waitFor(t, "AccountsChanged for the resumed deletion", func(api.EventEnvelope) bool { return changes() > before })
	if _, found, _ := c.sync.store.RegistryAccount(context.Background(), id); found {
		t.Fatal("the registry row stayed")
	}
	if deletions, _ := c.sync.store.AccountDeletions(context.Background()); len(deletions) != 0 {
		t.Fatalf("the deletion stayed open: %+v", deletions)
	}
	if _, kept := w.vault.secrets[id+"/imapPassword"]; kept {
		t.Fatal("the vault kept the password")
	}
	w.noCanary()
}

// #65: the host's fenced PurgeAccountMail (the apps' first step of a deletion) hides the account and records its
// deletion in one commit, then removes the mail in batches. A quit between batches leaves both rows and no source:
// the writer's next open (resumeAccountDeletions) finishes the purge under the deletion, unfenced, and the rest of it.
func TestAPurgeAQuitStoppedBetweenBatchesIsFinishedByTheDeletionsResume(t *testing.T) {
	w := newRegistryWorld(t, credentialCanary)
	id := rules.StableAccountID(rules.PersonalScope, "me@example.com")
	if added := w.add("me@example.com", credentialCanary); !added.Ok {
		t.Fatalf("add %+v", added.Error)
	}
	c := lookup(w.handle)
	ctx := context.Background()
	sources, err := c.sync.store.MailSources(ctx)
	if err != nil || len(sources) != 1 {
		t.Fatalf("sources %+v %v", sources, err)
	}
	if err := c.sync.store.ExecForTest(ctx, `INSERT INTO messages (id, account_id, thread_id, subject, from_email, preview, smart_category, mailbox_path)
		VALUES ('m-quit', ?, 't-quit', 's', 'a@example.test', 'p', 'personal', 'INBOX')`, id); err != nil {
		t.Fatal(err)
	}
	restore := sqlite.SetPurgeBatchGateForTest(func(accountID string, _ int) error {
		if accountID == id {
			return context.Canceled
		}
		return nil
	})
	stopped := w.submit(fmt.Sprintf(`{"kind":"AccountStoreWrite","ops":[{"kind":"PurgeAccountMail","accountID":%q,"expectedDirectGeneration":%d}]}`,
		id, sources[0].Generation))
	restore()
	if stopped.Ok {
		t.Fatal("the stopped purge reported success")
	}
	deletion, recorded, err := c.sync.store.AccountDeletion(ctx, id)
	if err != nil || !recorded || deletion.SourceGeneration == nil || *deletion.SourceGeneration != sources[0].Generation {
		t.Fatalf("the hide's deletion = %+v %v %v", deletion, recorded, err)
	}
	if pending, _ := c.sync.store.PendingAccountPurges(ctx); !slices.Equal(pending, []string{id}) {
		t.Fatalf("pending purges %v", pending)
	}
	if left, _ := c.sync.store.MailSources(ctx); len(left) != 0 {
		t.Fatalf("the hide left the source %+v", left)
	}
	if got := w.accounts(); len(got.Accounts) != 0 {
		t.Fatalf("Accounts during the deletion = %+v", got)
	}
	changes := func() int {
		n := 0
		for _, e := range w.events.snapshot() {
			if e.Event.AccountsChanged != nil && slices.Equal(e.Event.AccountsChanged.AccountIDs, []string{id}) {
				n++
			}
		}
		return n
	}
	before := changes()
	c.resumeAccountDeletions()
	w.events.waitFor(t, "AccountsChanged for the resumed deletion", func(api.EventEnvelope) bool { return changes() > before })
	if pending, _ := c.sync.store.PendingAccountPurges(ctx); len(pending) != 0 {
		t.Fatalf("the purge stayed pending: %v", pending)
	}
	if deletions, _ := c.sync.store.AccountDeletions(ctx); len(deletions) != 0 {
		t.Fatalf("the deletion stayed open: %+v", deletions)
	}
	if _, found, _ := c.sync.store.RegistryAccount(ctx, id); found {
		t.Fatal("the registry row stayed")
	}
	if _, kept := w.vault.secrets[id+"/imapPassword"]; kept {
		t.Fatal("the vault kept the password")
	}
	if summary, err := c.sync.store.MessageSummary(ctx, "m-quit"); err != nil || summary != nil {
		t.Fatalf("the account's message outlived its deletion: %+v %v", summary, err)
	}
	w.noCanary()
}

func TestTheSwitchersCatalogAccountsAreTheCoresRows(t *testing.T) {
	w := newAccountWorld(t, nil)
	c := lookup(w.handle)
	accounts := switchAccounts{c}
	ctx := context.Background()
	if err := accounts.AddNodeAccount(ctx, switcher.NewNodeAccount{AccountID: "acc2_node", ProviderIdentity: "node@example.test", ProviderKind: "generic"}); err != nil {
		t.Fatal(err)
	}
	if err := accounts.AddNodeAccount(ctx, switcher.NewNodeAccount{AccountID: "acc2_gmail", ProviderIdentity: "pat@gmail.com", ProviderKind: "gmail"}); err != nil {
		t.Fatal(err)
	}
	w.vault.secrets["acc2_gmail/imapPassword"] = "app-password"
	listed := w.accounts()
	if len(listed.Accounts) != 2 {
		t.Fatalf("Accounts %+v", listed)
	}
	for _, account := range listed.Accounts {
		switch account.AccountID {
		case "acc2_node":
			if account.Servers != nil || account.Origin != api.RegistryAccountOriginNode {
				t.Fatalf("a generic catalog account %+v", account)
			}
		case "acc2_gmail":
			if account.Servers == nil || account.Servers.IMAP.Host != "imap.gmail.com" || account.AuthKind != api.AccountAuthKindPassword {
				t.Fatalf("a Gmail catalog account %+v (app password, #50)", account)
			}
		}
	}
	local, err := accounts.LocalAccounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	signIns := map[string]switcher.SignIn{}
	for _, account := range local {
		signIns[account.ID] = account.SignIn
	}
	if signIns["acc2_node"] != switcher.NotSignedInHere || signIns["acc2_gmail"] != switcher.SignedInHere {
		t.Fatalf("sign-ins %v", signIns)
	}
	// A server-less account is never probed: it was never signed in here.
	for _, entry := range w.vault.entries() {
		if strings.Contains(entry, "acc2_node") {
			t.Fatalf("probed a server-less account: %s", entry)
		}
	}
}

// accounts reads Accounts on an account world.
func (w *accountWorld) accounts() api.AccountsResult {
	w.t.Helper()
	return *w.ok(w.call(`{"kind":"Accounts"}`)).AccountsResult
}

func TestTheBuildsOAuthClientsComeWithTheOpenConfig(t *testing.T) {
	w := newAccountWorld(t, map[string]any{"oauthClients": map[string]any{"microsoft": map[string]any{"clientID": "00000000-0000-0000-0000-000000000009"}}})
	c := lookup(w.handle)
	if err := c.sync.store.PutRegistryAccount(context.Background(), sqlite.RegistryAccount{ID: "acc2_ms", Email: "me@outlook.com",
		Username: "me@outlook.com", AuthKind: sqlite.RegistryAuthOAuthMicrosoft,
		IMAP: sqlite.RegistryEndpoint{Host: "outlook.office365.com", Port: 993, Security: "ssl"},
		SMTP: sqlite.RegistryEndpoint{Host: "smtp.office365.com", Port: 587, Security: "startTLS"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.accounts.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	// No registration named a client: the build's serves it (no ErrNoOAuthClient), so the refresh asks the vault.
	w.vault.secrets["acc2_ms/microsoftRefreshToken"] = "R1"
	fixture := w.httpFixture(`{"host":"login.microsoftonline.com","path":"/common/oauth2/v2.0/token","answers":[` +
		tokenAnswer("A1", "", "https://outlook.office.com/IMAP.AccessAsUser.All https://outlook.office.com/SMTP.Send") + `]}`)
	refreshed := w.submit(`{"kind":"OAuthRefresh","provider":"microsoft","accountID":"acc2_ms"}`)
	if !refreshed.Ok {
		t.Fatalf("refresh with the build's client %+v", refreshed.Error)
	}
	requests := w.httpRequests(fixture)
	if len(requests) != 1 || requests[0].RefreshToken == nil || *requests[0].RefreshToken != "R1" {
		t.Fatalf("token requests %+v", requests)
	}
	// Without the build's Microsoft client a Microsoft add doesn't fit its sign-in: refused before any check or put.
	bare := newAccountWorld(t, nil)
	response := bare.submit(`{"kind":"AddAccount","profile":{"email":"me@outlook.com","username":"me@outlook.com",` +
		`"servers":{"imap":{"host":"outlook.office365.com","port":993},"smtp":{"host":"smtp.office365.com","port":587}}},` +
		`"credentials":{"kind":"microsoftOAuth","refreshToken":"R1"}}`)
	if response.Ok || response.Error.Code != api.CoreErrorCodeInvalidRequest || len(bare.vault.entries()) != 0 {
		t.Fatalf("a Microsoft add without the build's client %+v, vault %v", response.Error, bare.vault.entries())
	}
}

// A Node-only account's removal is fenced at the source generation the switcher decided on: a source that moved
// records no deletion, so no later resume deletes the account unfenced.
func TestANodeOnlyRemovalWhoseSourceMovedRecordsNothing(t *testing.T) {
	w := newAccountWorld(t, nil)
	c := lookup(w.handle)
	ctx := context.Background()
	putRegistryAccount(t, c, "pat")
	if err := c.sync.store.ExecForTest(ctx, `INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id,
		provider_identity, generation, mode_changed_at) VALUES ('pat', 'node_backed', 'node', ?, ?, 'p', 4, 0)`,
		"00000000-0000-4000-8000-000000000001", strings.Repeat("A", 43)); err != nil {
		t.Fatal(err)
	}
	err := switchAccounts{c}.RemoveNodeAccount(ctx, store.MailSource{AccountID: "pat", Kind: "node_backed", Generation: 3})
	if reason, ok := sqlite.AsRefusal(err); !ok || reason != sqlite.RefusalGenerationConflict {
		t.Fatalf("a removal at a stale generation: %v", err)
	}
	if deletions, _ := c.sync.store.AccountDeletions(ctx); len(deletions) != 0 {
		t.Fatalf("a refused removal recorded a deletion: %+v", deletions)
	}
	if _, found, _ := c.sync.store.RegistryAccount(ctx, "pat"); !found {
		t.Fatal("a refused removal removed the row")
	}
}

// AddAccount finishes a deletion of the same ID that a failed step left, so its resume never takes the new account.
func TestAnAddFinishesARecordedDeletionOfTheSameAccountFirst(t *testing.T) {
	w := newRegistryWorld(t, credentialCanary)
	id := rules.StableAccountID(rules.PersonalScope, "me@example.com")
	c := lookup(w.handle)
	if err := c.sync.store.PutAccountDeletion(context.Background(), sqlite.AccountDeletion{AccountID: id}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if added := w.add("me@example.com", credentialCanary); !added.Ok || added.Result.AccountAdded.Outcome != api.AccountAddedOutcomeAdded {
		t.Fatalf("add %+v", added)
	}
	if deletions, _ := c.sync.store.AccountDeletions(context.Background()); len(deletions) != 0 {
		t.Fatalf("the old deletion stayed: %+v", deletions)
	}
	if got := w.accounts(); len(got.Accounts) != 1 || got.Accounts[0].AccountID != id {
		t.Fatalf("Accounts %+v", got)
	}
}

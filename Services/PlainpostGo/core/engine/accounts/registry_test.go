package accounts

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"sync"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/provider/failure"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
)

// fakeRegistry is core_accounts in memory, with a switch to fail every write.
type fakeRegistry struct {
	mu      sync.Mutex
	rows    map[string]Record
	fail    error
	signIns []string
}

func newFakeRegistry(records ...Record) *fakeRegistry {
	r := &fakeRegistry{rows: map[string]Record{}}
	for _, record := range records {
		r.rows[record.ID] = record
	}
	return r
}

func (r *fakeRegistry) LoadAccounts(context.Context) ([]Record, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail != nil {
		return nil, r.fail
	}
	list := make([]Record, 0, len(r.rows))
	for _, record := range r.rows {
		list = append(list, record)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
	return list, nil
}

func (r *fakeRegistry) PutAccount(_ context.Context, record Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail != nil {
		return r.fail
	}
	r.rows[record.ID] = record
	return nil
}

func (r *fakeRegistry) SetNeedsSignIn(_ context.Context, accountID string, needsSignIn bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail != nil {
		return r.fail
	}
	r.signIns = append(r.signIns, accountID)
	if record, ok := r.rows[accountID]; ok {
		record.NeedsSignIn = needsSignIn
		r.rows[accountID] = record
	}
	return nil
}

func (r *fakeRegistry) RemoveAccount(_ context.Context, accountID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail != nil {
		return r.fail
	}
	delete(r.rows, accountID)
	return nil
}

func (r *fakeRegistry) row(id string) (Record, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	record, ok := r.rows[id]
	return record, ok
}

func storedRecord(id string, auth AuthKind) Record {
	record := Record{ID: id, Email: id + "@example.com", Username: id + "@example.com", Auth: auth,
		IMAP: Endpoint{Host: "imap.example.com", Port: 993, Security: IMAPSecuritySSL},
		SMTP: Endpoint{Host: "smtp.example.com", Port: 587, Security: "startTLS"}}
	switch auth {
	case AuthOAuthGoogle:
		record.IMAP.Host, record.SMTP.Host, record.SMTP.Port = "imap.gmail.com", "smtp.gmail.com", 465
	case AuthOAuthMicrosoft:
		record.IMAP.Host, record.SMTP.Host = "outlook.office365.com", "smtp.office365.com"
	}
	return record
}

func TestLoadServesTheStoredAccountsWithDerivedRefsAndState(t *testing.T) {
	broken := storedRecord("acc2_broken", "oauthYahoo")
	offServers := storedRecord("acc2_off", AuthOAuthGoogle)
	offServers.IMAP.Host = "imap.example.com"
	signIn := storedRecord("acc2_google", AuthOAuthGoogle)
	signIn.NeedsSignIn = true
	registry := newFakeRegistry(storedRecord("acc2_password", AuthPassword), signIn, broken, offServers)
	engine := New(Deps{Secrets: newWorld(t, providertest.Options{}), Registry: registry})
	n, err := engine.Load(context.Background())
	if n != 2 {
		t.Fatalf("loaded %d, want the two that hold together", n)
	}
	if err == nil || !errors.Is(err, ErrInvalidAccount) {
		t.Fatalf("err = %v, want the broken rows named", err)
	}
	if got := engine.IDs(); !reflect.DeepEqual(got, []string{"acc2_google", "acc2_password"}) {
		t.Fatalf("IDs = %v", got)
	}
	password, _ := engine.Account("acc2_password")
	if password.IMAPPassword != ref(t, "acc2_password", host.SecretKindIMAPPassword) ||
		password.SMTPPassword != ref(t, "acc2_password", host.SecretKindSMTPPassword) || password.RefreshToken.IsDevice() {
		t.Fatalf("password refs = %+v", password)
	}
	google, _ := engine.Account("acc2_google")
	if google.RefreshToken != ref(t, "acc2_google", host.SecretKindGoogleRefreshToken) || google.IMAPPassword.IsDevice() {
		t.Fatalf("google refs = %+v", google)
	}
	if state, _ := engine.State("acc2_google"); state != StateNeedsSignIn {
		t.Fatalf("stored needsSignIn came back as %s", state)
	}
	if state, _ := engine.State("acc2_password"); state != StateOK {
		t.Fatalf("password state = %s", state)
	}
}

func TestLoadWithoutARegistryOrWithAFailingOne(t *testing.T) {
	engine := New(Deps{})
	if n, err := engine.Load(context.Background()); n != 0 || err != nil {
		t.Fatalf("no registry: %d, %v", n, err)
	}
	failing := newFakeRegistry()
	failing.fail = errors.New("disk")
	engine = New(Deps{Registry: failing})
	if n, err := engine.Load(context.Background()); n != 0 || err == nil {
		t.Fatalf("failing registry: %d, %v", n, err)
	}
}

func TestRegisterAndRemoveWriteThroughTheRegistryFirst(t *testing.T) {
	w := newWorld(t, providertest.Options{})
	registry := newFakeRegistry()
	w.engine.deps.Registry = registry
	account := w.account(AuthPassword)
	if err := w.engine.Register(account); err != nil {
		t.Fatal(err)
	}
	row, ok := registry.row(account.ID)
	if !ok || row.Email != account.Email || row.Auth != AuthPassword || row.IMAP != account.IMAP || row.SMTP != account.SMTP || row.NeedsSignIn {
		t.Fatalf("row = %+v, %v", row, ok)
	}
	// A registration the registry doesn't take isn't served.
	registry.fail = errors.New("store closed")
	other := account
	other.ID, other.Email, other.Username = "acc2_other", "other@example.com", "other@example.com"
	other.IMAPPassword = ref(t, other.ID, host.SecretKindIMAPPassword)
	other.SMTPPassword = ref(t, other.ID, host.SecretKindSMTPPassword)
	if err := w.engine.Register(other); err == nil || errors.Is(err, ErrInvalidAccount) {
		t.Fatalf("Register on a failing registry = %v", err)
	}
	if _, ok := w.engine.Account(other.ID); ok {
		t.Fatal("an unstored registration is served")
	}
	// Nor is a removal the registry didn't take: the account stays, so the next open doesn't bring it back.
	if _, _, err := w.engine.Remove(context.Background(), account.ID); err == nil {
		t.Fatal("Remove on a failing registry succeeded")
	}
	if _, ok := w.engine.Account(account.ID); !ok {
		t.Fatal("the account went though its row stayed")
	}
	registry.fail = nil
	if removed, ok, err := w.engine.Remove(context.Background(), account.ID); err != nil || !ok || removed.ID != account.ID {
		t.Fatalf("Remove = %+v, %v, %v", removed, ok, err)
	}
	if _, ok := registry.row(account.ID); ok {
		t.Fatal("the row stayed")
	}
}

func TestNeedsSignInIsPersistedAndANewRegistrationClearsIt(t *testing.T) {
	w := newWorld(t, providertest.Options{XOAuth2: true, Password: "never"})
	registry := newFakeRegistry()
	w.engine.deps.Registry = registry
	w.tokens = []string{answer("A1", "", ""), answer("A2", "", "")}
	w.register(AuthOAuthGoogle, map[host.SecretKind]string{host.SecretKindGoogleRefreshToken: "R1"})
	_, err := w.send(t, testMessage)
	if f := providerFailureOf(t, err); f.Kind != failure.AuthFailed {
		t.Fatalf("failure = %+v", f)
	}
	if row, _ := registry.row("acc_me_example_com"); !row.NeedsSignIn {
		t.Fatalf("needsSignIn not stored: %+v", row)
	}
	if !reflect.DeepEqual(registry.signIns, []string{"acc_me_example_com"}) {
		t.Fatalf("stored needsSignIn %v times, want once", registry.signIns)
	}
	if err := w.engine.Register(w.account(AuthOAuthGoogle)); err != nil {
		t.Fatal(err)
	}
	if row, _ := registry.row("acc_me_example_com"); row.NeedsSignIn {
		t.Fatal("a new sign-in left needsSignIn stored")
	}
	// A loaded copy of the store serves the same state.
	reopened := New(Deps{Secrets: w, Registry: registry, AllowAnyOAuthServer: true})
	if _, err := reopened.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	if state, _ := reopened.State("acc_me_example_com"); state != StateOK {
		t.Fatalf("reopened state = %s", state)
	}
}

func TestALoadedOAuthAccountTakesItsProvidersClientFromTheLatestRegistration(t *testing.T) {
	registry := newFakeRegistry(storedRecord("acc2_loaded", AuthOAuthGoogle))
	engine := New(Deps{Registry: registry})
	if _, err := engine.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	loaded, _ := engine.Account("acc2_loaded")
	if _, err := engine.oauthClient(loaded); !errors.Is(err, ErrNoOAuthClient) {
		t.Fatalf("client before any registration: %v", err)
	}
	fresh := Account{ID: "acc2_fresh", Email: "fresh@gmail.com", Username: "fresh@gmail.com", Auth: AuthOAuthGoogle,
		IMAP: Endpoint{Host: "imap.gmail.com", Port: 993, Security: IMAPSecuritySSL}, SMTP: Endpoint{Host: "smtp.gmail.com", Port: 465, Security: "implicitTLS"},
		ClientID: "client.apps.googleusercontent.com", ClientSecret: []byte("s")}
	fresh.RefreshToken = ref(t, fresh.ID, host.SecretKindGoogleRefreshToken)
	if err := engine.Register(fresh); err != nil {
		t.Fatal(err)
	}
	client, err := engine.oauthClient(loaded)
	if err != nil || client.ID != fresh.ClientID || string(client.Secret) != "s" {
		t.Fatalf("client = %+v, %v", client, err)
	}
	microsoft := storedRecord("acc2_ms", AuthOAuthMicrosoft)
	msAccount, _ := accountOf(microsoft)
	if _, err := engine.oauthClient(msAccount); !errors.Is(err, ErrNoOAuthClient) {
		t.Fatalf("another provider's client was used: %v", err)
	}
}

func TestARefreshWithoutAClientIsACredentialError(t *testing.T) {
	w := newWorld(t, providertest.Options{XOAuth2: true})
	registry := newFakeRegistry(Record{ID: "acc_me_example_com", Email: "me@example.com", Username: "me@example.com",
		Auth: AuthOAuthGoogle, IMAP: w.account(AuthOAuthGoogle).IMAP, SMTP: w.account(AuthOAuthGoogle).SMTP})
	w.engine.deps.Registry = registry
	if _, err := w.engine.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	w.secrets[ref(t, "acc_me_example_com", host.SecretKindGoogleRefreshToken)] = []byte("R1")
	_, err := w.send(t, testMessage)
	var credential *CredentialError
	if !errors.As(err, &credential) || !errors.Is(err, ErrNoOAuthClient) {
		t.Fatalf("err = %v, want a CredentialError of ErrNoOAuthClient", err)
	}
	if len(w.entries()) != 0 {
		t.Fatalf("a refresh without a client did I/O: %v", w.entries())
	}
	equalLog(t, w.stateLog(), []string{"acc_me_example_com unavailable"})
}

func TestPersistWritesEveryServedAccount(t *testing.T) {
	w := newWorld(t, providertest.Options{})
	w.register(AuthPassword, nil)
	registry := newFakeRegistry()
	w.engine.deps.Registry = registry
	if err := w.engine.Persist(context.Background()); err != nil {
		t.Fatal(err)
	}
	if row, ok := registry.row("acc_me_example_com"); !ok || row.Auth != AuthPassword {
		t.Fatalf("row = %+v, %v", row, ok)
	}
}

// CR-5: the build's OAuth clients come with the open config, so an OAuth account loaded from the store refreshes
// before any registration, and an OAuth registration may leave its client out.
func TestTheBuildsOAuthClientsServeALoadedAccountAtOnce(t *testing.T) {
	registry := newFakeRegistry(storedRecord("acc2_loaded", AuthOAuthGoogle))
	engine := New(Deps{Registry: registry, AllowAnyOAuthServer: true,
		OAuthClients: map[AuthKind]OAuthClient{AuthOAuthGoogle: {ID: "build.apps.googleusercontent.com", Secret: []byte("b")}}})
	if _, err := engine.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	loaded, _ := engine.Account("acc2_loaded")
	if client, err := engine.oauthClient(loaded); err != nil || client.ID != "build.apps.googleusercontent.com" || string(client.Secret) != "b" {
		t.Fatalf("client = %+v, %v", client, err)
	}
	withoutClient, err := AccountOf(storedRecord("acc2_fresh", AuthOAuthGoogle))
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Register(withoutClient); err != nil {
		t.Fatalf("a registration without its own client, with the build's: %v", err)
	}
	microsoft, _ := AccountOf(storedRecord("acc2_ms", AuthOAuthMicrosoft))
	if err := engine.Register(microsoft); !errors.Is(err, ErrInvalidAccount) {
		t.Fatalf("a provider the build names no client for: %v", err)
	}
	if err := engine.CheckRegistration(microsoft); !errors.Is(err, ErrInvalidAccount) {
		t.Fatalf("CheckRegistration of a provider without a client: %v", err)
	}
	if _, _, err := engine.SetupAccessToken(context.Background(), AuthOAuthMicrosoft, "R"); !errors.Is(err, ErrNoOAuthClient) {
		t.Fatalf("SetupAccessToken without a Microsoft client: %v", err)
	}
	if _, _, err := engine.SetupAccessToken(context.Background(), AuthOAuthGoogle, "R"); !errors.Is(err, ErrWrongAuth) {
		t.Fatalf("SetupAccessToken for Google mail (no Google mail sign-in, #50): %v", err)
	}
}

// A store-loaded account carries no OAuth client (the registry keeps none): its Google Calendar grant takes Google's
// from the build, so a Google or Gmail app-password account keeps its calendar across opens; other servers don't.
func TestALoadedAccountsCalendarGrantUsesTheBuildsGoogleClient(t *testing.T) {
	appPassword := storedRecord("acc2_apppw", AuthPassword)
	appPassword.IMAP.Host, appPassword.SMTP.Host = "imap.gmail.com", "smtp.gmail.com"
	registry := newFakeRegistry(storedRecord("acc2_google", AuthOAuthGoogle), appPassword, storedRecord("acc2_other", AuthPassword))
	build := OAuthClient{ID: "build.apps.googleusercontent.com", Secret: []byte("b")}
	engine := New(Deps{Registry: registry, AllowAnyOAuthServer: true, OAuthClients: map[AuthKind]OAuthClient{AuthOAuthGoogle: build}})
	if _, err := engine.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]bool{"acc2_google": true, "acc2_apppw": true, "acc2_other": false} {
		account, ok := engine.Account(id)
		if !ok || account.GoogleCalendar() != want {
			t.Fatalf("%s: GoogleCalendar() = %v, want %v", id, account.GoogleCalendar(), want)
		}
		if want && (account.ClientID != build.ID || string(account.ClientSecret) != "b") {
			t.Fatalf("%s: client = %q", id, account.ClientID)
		}
		if !want && account.ClientID != "" {
			t.Fatalf("%s: a non-Gmail password account got a client: %q", id, account.ClientID)
		}
	}
	without := New(Deps{Registry: newFakeRegistry(appPassword)})
	if _, err := without.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	if account, _ := without.Account("acc2_apppw"); account.GoogleCalendar() {
		t.Fatal("a build without a Google client has no calendar grant")
	}
}

// CR-5: an account that came through the Sync Node and was never signed in here has no server: Load leaves it out
// without calling the row broken.
func TestLoadLeavesOutANodeAccountThatKnowsNoServer(t *testing.T) {
	node := Record{ID: "acc2_node", Email: "node@example.test", Username: "node@example.test", Auth: AuthPassword, Origin: "node",
		IMAP: Endpoint{Port: 993, Security: IMAPSecuritySSL}, SMTP: Endpoint{Port: 465, Security: "implicitTLS"}}
	engine := New(Deps{Registry: newFakeRegistry(node, storedRecord("acc2_device", AuthPassword))})
	n, err := engine.Load(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("Load = %d, %v", n, err)
	}
	if _, ok := engine.Account("acc2_node"); ok {
		t.Fatal("a server-less Node account is served")
	}
}

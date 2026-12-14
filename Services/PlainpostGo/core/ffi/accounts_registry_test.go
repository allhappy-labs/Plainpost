package ffi

import (
	"context"
	"reflect"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/api"

	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// CR-3: a writer keeps its accounts in core_accounts and loads them at open; RegisterAccount and RemoveAccount
// write through; a store swap (ResetStore, CarryOverHeld) keeps them.

func registryRow(t *testing.T, handle int64, id string) (sqlite.RegistryAccount, bool) {
	t.Helper()
	db := lookup(handle).sync.registry.Load()
	if db == nil {
		t.Fatal("the writer has no registry store")
	}
	row, found, err := db.RegistryAccount(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return row, found
}

func TestWriterLoadsItsAccountsFromTheStoreAtOpen(t *testing.T) {
	dir := t.TempDir()
	w := newAccountWorld(t, map[string]any{"dataDir": dir})
	w.register("password", "", 465)
	row, found := registryRow(t, w.handle, "acc_me")
	if !found || row.AuthKind != "password" || row.IMAP.Host != "127.0.0.1" || row.SMTP.Port != 465 ||
		row.SMTP.Security != "implicitTLS" || row.Scope != "personal" || row.Origin != "device" || row.AuthState != "ok" {
		t.Fatalf("row = %+v, %v", row, found)
	}
	Close(w.handle)

	// The next open serves the account before the host registers anything.
	w = newAccountWorld(t, map[string]any{"dataDir": dir})
	if got := lookup(w.handle).accounts.IDs(); !reflect.DeepEqual(got, []string{"acc_me"}) {
		t.Fatalf("loaded accounts = %v", got)
	}
	account, _ := lookup(w.handle).accounts.Account("acc_me")
	if !account.IMAPPassword.IsDevice() || !account.SMTPPassword.IsDevice() || account.RefreshToken.IsDevice() {
		t.Fatalf("derived refs = %+v", account)
	}
	w.ok(w.call(`{"kind":"RemoveAccount","accountID":"acc_me"}`))
	if _, found := registryRow(t, w.handle, "acc_me"); found {
		t.Fatal("RemoveAccount left the row")
	}
	Close(w.handle)

	w = newAccountWorld(t, map[string]any{"dataDir": dir})
	if got := lookup(w.handle).accounts.IDs(); len(got) != 0 {
		t.Fatalf("a removed account came back: %v", got)
	}
}

func TestAStoreSwapKeepsTheAccounts(t *testing.T) {
	w := newAccountWorld(t, nil)
	w.register("password", "", 465)
	w.ok(w.submit(`{"kind":"ResetStore","force":true}`))
	if _, found := registryRow(t, w.handle, "acc_me"); !found {
		t.Fatal("ResetStore's new file lost the account")
	}
	w.ok(w.submit(`{"kind":"CarryOverHeld"}`))
	if _, found := registryRow(t, w.handle, "acc_me"); !found {
		t.Fatal("CarryOverHeld lost the account")
	}
	if got := lookup(w.handle).accounts.IDs(); !reflect.DeepEqual(got, []string{"acc_me"}) {
		t.Fatalf("served accounts = %v", got)
	}
}

// A server security value the registry can't keep (a forward-compatible enum value this core doesn't know) is the
// host's mistake, not a closed store.
func TestARegistrationTheRegistryRefusesIsAnInvalidRequest(t *testing.T) {
	w := newAccountWorld(t, nil)
	response := w.call(`{"kind":"RegisterAccount","accountID":"acc_me","email":"me@example.com","username":"me@example.com",` +
		`"servers":{"imap":{"host":"127.0.0.1","port":993,"security":"quantumTLS"},"smtp":{"host":"127.0.0.1","port":465,"security":"implicitTLS"}},` +
		`"authKind":"password","secretRefs":{"imapPassword":{"accountID":"acc_me","kind":"imapPassword"},"smtpPassword":{"accountID":"acc_me","kind":"smtpPassword"}}}`)
	if response.Error == nil || response.Error.Code != api.CoreErrorCodeInvalidRequest {
		t.Fatalf("response = %+v", response.Error)
	}
	if got := lookup(w.handle).accounts.IDs(); len(got) != 0 {
		t.Fatalf("a refused registration is served: %v", got)
	}
}

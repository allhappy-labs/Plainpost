//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

func registryFixture() RegistryAccount {
	return RegistryAccount{
		ID: "acc2_registry", Email: "person@example.test", DisplayName: "Person", Username: "person@example.test",
		AuthKind: RegistryAuthPassword,
		IMAP:     RegistryEndpoint{Host: "imap.example.test", Port: 993, Security: "ssl"},
		SMTP:     RegistryEndpoint{Host: "smtp.example.test", Port: 587, Security: "startTLS"},
	}
}

func TestRegistryAccountRoundTripsWithDefaults(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	created := time.Unix(1_000, 0).UTC()
	if err := db.PutRegistryAccount(ctx, registryFixture(), created); err != nil {
		t.Fatal(err)
	}
	got, found, err := db.RegistryAccount(ctx, "acc2_registry")
	if err != nil || !found {
		t.Fatalf("RegistryAccount = %v, %v", found, err)
	}
	want := registryFixture()
	want.Scope, want.AuthState, want.Origin = RegistryScopePersonal, RegistryAuthStateOK, RegistryOriginDevice
	want.CreatedAt, want.UpdatedAt = created, created
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("row = %+v\nwant %+v", got, want)
	}
	if _, found, err := db.RegistryAccount(ctx, "acc2_other"); found || err != nil {
		t.Fatalf("unknown account = %v, %v", found, err)
	}
}

func TestRegistryPutKeepsCreatedAtAndMovesUpdatedAtOnlyOnChange(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	t0, t1, t2 := time.Unix(1_000, 0).UTC(), time.Unix(2_000, 0).UTC(), time.Unix(3_000, 0).UTC()
	account := registryFixture()
	if err := db.PutRegistryAccount(ctx, account, t0); err != nil {
		t.Fatal(err)
	}
	// The host registers the same account again: nothing changes.
	if err := db.PutRegistryAccount(ctx, account, t1); err != nil {
		t.Fatal(err)
	}
	got, _, _ := db.RegistryAccount(ctx, account.ID)
	if !got.CreatedAt.Equal(t0) || !got.UpdatedAt.Equal(t0) {
		t.Fatalf("same registration moved the times: %v, %v", got.CreatedAt, got.UpdatedAt)
	}
	sent := "Sent Items"
	account.SentMailbox = &sent
	account.Scope = "tenant_team"
	if err := db.PutRegistryAccount(ctx, account, t2); err != nil {
		t.Fatal(err)
	}
	got, _, _ = db.RegistryAccount(ctx, account.ID)
	if !got.CreatedAt.Equal(t0) || !got.UpdatedAt.Equal(t2) || got.SentMailbox == nil || *got.SentMailbox != sent || got.Scope != "tenant_team" {
		t.Fatalf("changed registration = %+v", got)
	}
}

func TestRegistryRefusesRowsItsChecksWould(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	for name, change := range map[string]func(*RegistryAccount){
		"no id":          func(a *RegistryAccount) { a.ID = "" },
		"no email":       func(a *RegistryAccount) { a.Email = "" },
		"no username":    func(a *RegistryAccount) { a.Username = "" },
		"auth kind":      func(a *RegistryAccount) { a.AuthKind = "oauthYahoo" },
		"auth state":     func(a *RegistryAccount) { a.AuthState = "unavailable" },
		"origin":         func(a *RegistryAccount) { a.Origin = "cloud" },
		"imap security":  func(a *RegistryAccount) { a.IMAP.Security = "implicitTLS" },
		"smtp security":  func(a *RegistryAccount) { a.SMTP.Security = "ssl" },
		"imap port zero": func(a *RegistryAccount) { a.IMAP.Port = 0 },
		"smtp port high": func(a *RegistryAccount) { a.SMTP.Port = 65536 },
		"no imap host":   func(a *RegistryAccount) { a.IMAP.Host = "" },
	} {
		account := registryFixture()
		change(&account)
		if err := db.PutRegistryAccount(ctx, account, time.Now()); !errors.Is(err, ErrInvalidRegistryAccount) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if list, _ := db.RegistryAccounts(ctx); len(list) != 0 {
		t.Fatalf("refused rows were written: %+v", list)
	}
}

func TestRegistryAuthStateAndDelete(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	if found, err := db.SetRegistryAuthState(ctx, "acc2_registry", RegistryAuthStateNeedsSignIn, time.Now()); found || err != nil {
		t.Fatalf("auth state of no account = %v, %v", found, err)
	}
	if err := db.PutRegistryAccount(ctx, registryFixture(), time.Unix(1_000, 0)); err != nil {
		t.Fatal(err)
	}
	if found, err := db.SetRegistryAuthState(ctx, "acc2_registry", RegistryAuthStateNeedsSignIn, time.Unix(2_000, 0)); !found || err != nil {
		t.Fatalf("SetRegistryAuthState = %v, %v", found, err)
	}
	got, _, _ := db.RegistryAccount(ctx, "acc2_registry")
	if got.AuthState != RegistryAuthStateNeedsSignIn || !got.UpdatedAt.Equal(time.Unix(2_000, 0).UTC()) {
		t.Fatalf("row = %+v", got)
	}
	if _, err := db.SetRegistryAuthState(ctx, "acc2_registry", "unavailable", time.Now()); !errors.Is(err, ErrInvalidRegistryAccount) {
		t.Fatalf("unavailable is not persisted: err = %v", err)
	}
	if deleted, err := db.DeleteRegistryAccount(ctx, "acc2_registry"); !deleted || err != nil {
		t.Fatalf("DeleteRegistryAccount = %v, %v", deleted, err)
	}
	if deleted, err := db.DeleteRegistryAccount(ctx, "acc2_registry"); deleted || err != nil {
		t.Fatalf("second DeleteRegistryAccount = %v, %v", deleted, err)
	}
	if list, err := db.RegistryAccounts(ctx); len(list) != 0 || err != nil {
		t.Fatalf("RegistryAccounts = %+v, %v", list, err)
	}
}

// CR-6's guard: a Node-backed account's row stays until its deletion is recorded (the release would otherwise read
// it as not signed in here and delete the account with its mail); a recorded deletion or a Direct source lets it go.
func TestDeleteRegistryAccountKeepsANodeBackedRowUntilItsDeletionIsRecorded(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	if err := db.PutRegistryAccount(ctx, registryFixture(), time.Unix(1_000, 0)); err != nil {
		t.Fatal(err)
	}
	if err := db.ExecForTest(ctx, `INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id,
		provider_identity, generation, mode_changed_at) VALUES ('acc2_registry', 'node_backed', 'node', 'node-1', 'AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA',
		'person@example.test', 2, 0)`); err != nil {
		t.Fatal(err)
	}
	if deleted, err := db.DeleteRegistryAccount(ctx, "acc2_registry"); deleted || !errors.Is(err, ErrNodeBackedRegistryAccount) {
		t.Fatalf("DeleteRegistryAccount of a Node-backed account = %v, %v", deleted, err)
	}
	if _, found, _ := db.RegistryAccount(ctx, "acc2_registry"); !found {
		t.Fatal("the Node-backed account's row went")
	}
	generation := int64(2)
	if err := db.PutAccountDeletion(ctx, AccountDeletion{AccountID: "acc2_registry", SourceGeneration: &generation}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if deleted, err := db.DeleteRegistryAccount(ctx, "acc2_registry"); !deleted || err != nil {
		t.Fatalf("DeleteRegistryAccount with its deletion recorded = %v, %v", deleted, err)
	}
}

func TestAccountDeletionsRoundTrip(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	db := openStore(t, t.TempDir(), store.Writer)
	generation := int64(4)
	first := AccountDeletion{AccountID: "acc2_a", SourceGeneration: &generation, SecretKinds: []string{"imapPassword", "smtpPassword"}}
	if err := db.PutAccountDeletion(ctx, first, time.Unix(1_000, 0)); err != nil {
		t.Fatal(err)
	}
	if err := db.PutAccountDeletion(ctx, AccountDeletion{AccountID: "acc2_b"}, time.Unix(2_000, 0)); err != nil {
		t.Fatal(err)
	}
	// The purge ran: the row is updated in place and keeps its created_at.
	first.Purge = json.RawMessage(`{"removed":3}`)
	first.SecretKinds = []string{"smtpPassword"}
	if err := db.PutAccountDeletion(ctx, first, time.Unix(3_000, 0)); err != nil {
		t.Fatal(err)
	}
	list, err := db.AccountDeletions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].AccountID != "acc2_a" || list[1].AccountID != "acc2_b" {
		t.Fatalf("deletions = %+v", list)
	}
	a, b := list[0], list[1]
	if a.SourceGeneration == nil || *a.SourceGeneration != 4 || !reflect.DeepEqual(a.SecretKinds, []string{"smtpPassword"}) ||
		string(a.Purge) != `{"removed":3}` || !a.CreatedAt.Equal(time.Unix(1_000, 0).UTC()) {
		t.Fatalf("first = %+v", a)
	}
	if b.SourceGeneration != nil || len(b.SecretKinds) != 0 || b.Purge != nil {
		t.Fatalf("second = %+v", b)
	}
	for _, bad := range []AccountDeletion{{}, {AccountID: "x", Purge: json.RawMessage(`{`)}} {
		if err := db.PutAccountDeletion(ctx, bad, time.Now()); !errors.Is(err, ErrInvalidAccountDeletion) {
			t.Errorf("PutAccountDeletion(%+v) = %v", bad, err)
		}
	}
	if deleted, err := db.DeleteAccountDeletion(ctx, "acc2_a"); !deleted || err != nil {
		t.Fatalf("DeleteAccountDeletion = %v, %v", deleted, err)
	}
	if list, _ := db.AccountDeletions(ctx); len(list) != 1 {
		t.Fatalf("after delete = %+v", list)
	}
}

// TestVersionBumpCarriesTheRegistryOver: a schema bump keeps every account and every deletion under way (CR-3):
// without them the device would forget its accounts at the next bump.
func TestVersionBumpCarriesTheRegistryOver(t *testing.T) {
	requireSQLite(t)
	ctx := context.Background()
	dir := t.TempDir()
	db := openStore(t, dir, store.Writer)
	account := registryFixture()
	account.AuthKind, account.AuthState = RegistryAuthOAuthGoogle, RegistryAuthStateNeedsSignIn
	if err := db.PutRegistryAccount(ctx, account, time.Unix(1_000, 0)); err != nil {
		t.Fatal(err)
	}
	if err := db.PutAccountDeletion(ctx, AccountDeletion{AccountID: "acc2_gone", SecretKinds: []string{"googleRefreshToken"}}, time.Unix(1_000, 0)); err != nil {
		t.Fatal(err)
	}
	wantAccounts, _ := db.RegistryAccounts(ctx)
	wantDeletions, _ := db.AccountDeletions(ctx)
	mustExec(t, db.db, `PRAGMA user_version = 999`)
	_ = db.Close()

	db = openStore(t, dir, store.Writer)
	if !db.WasReset() {
		t.Fatal("WasReset = false")
	}
	gotAccounts, err := db.RegistryAccounts(ctx)
	if err != nil || !reflect.DeepEqual(gotAccounts, wantAccounts) {
		t.Fatalf("accounts = %+v, %v\nwant %+v", gotAccounts, err, wantAccounts)
	}
	gotDeletions, err := db.AccountDeletions(ctx)
	if err != nil || !reflect.DeepEqual(gotDeletions, wantDeletions) {
		t.Fatalf("deletions = %+v, %v\nwant %+v", gotDeletions, err, wantDeletions)
	}
}

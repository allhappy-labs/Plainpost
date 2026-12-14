package ffi

import (
	"context"
	"errors"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The account engine's registry on the writer's store (core-account-registry design CR-3): core_accounts, which the
// engine loads at the writer's open and writes through to on a registration (AddAccount, UpdateAccount, and
// RegisterAccount until CR-6), a removal and needsSignIn. A reader core serves no account itself (it has no writer
// store; RegisterAccount there keeps one in memory), but answers Accounts from the file its writer keeps.

// errNoRegistryStore: the writer's store is closed or being swapped (ResetStore, CarryOverHeld); a registration then
// fails and the host's retry lands on the new file.
var errNoRegistryStore = errors.New("the core's store is not open")

// storeRegistry is accounts.Registry over the writer's current store (syncDeps.registry). It doesn't hold swap: the
// engine writes from requests that may already hold it shared, and a write racing a swap fails or lands in the old
// file, which the carry-over brings along (Persist puts the engine's view back after a swap).
type storeRegistry struct{ c *core }

func (r storeRegistry) db() (*sqlite.DB, error) {
	if db := r.c.sync.registry.Load(); db != nil {
		return db, nil
	}
	return nil, errNoRegistryStore
}

func (r storeRegistry) LoadAccounts(ctx context.Context) ([]accounts.Record, error) {
	db, err := r.db()
	if err != nil {
		return nil, err
	}
	rows, err := db.RegistryAccounts(ctx)
	if err != nil {
		return nil, err
	}
	records := make([]accounts.Record, 0, len(rows))
	for _, row := range rows {
		records = append(records, recordOfRow(row))
	}
	return records, nil
}

func (r storeRegistry) PutAccount(ctx context.Context, record accounts.Record) error {
	db, err := r.db()
	if err != nil {
		return err
	}
	row := rowOfRecord(record)
	// What a registration doesn't carry keeps its stored value (AddAccount and UpdateAccount write them first).
	stored, found, err := db.RegistryAccount(ctx, record.ID)
	if err != nil {
		return err
	}
	if found {
		if row.Scope == "" {
			row.Scope = stored.Scope
		}
		if row.DisplayName == "" {
			row.DisplayName = stored.DisplayName
		}
		if row.SentMailbox == nil {
			row.SentMailbox = stored.SentMailbox
		}
		if row.Origin == "" {
			row.Origin = stored.Origin
		}
	}
	return db.PutRegistryAccount(ctx, row, time.Now())
}

func (r storeRegistry) SetNeedsSignIn(ctx context.Context, accountID string, needsSignIn bool) error {
	db, err := r.db()
	if err != nil {
		return err
	}
	state := sqlite.RegistryAuthStateOK
	if needsSignIn {
		state = sqlite.RegistryAuthStateNeedsSignIn
	}
	_, err = db.SetRegistryAuthState(ctx, accountID, state, time.Now())
	return err
}

func (r storeRegistry) RemoveAccount(ctx context.Context, accountID string) error {
	db, err := r.db()
	if err != nil {
		return err
	}
	_, err = db.DeleteRegistryAccount(ctx, accountID)
	return err
}

func recordOfRow(row sqlite.RegistryAccount) accounts.Record {
	endpoint := func(e sqlite.RegistryEndpoint) accounts.Endpoint {
		return accounts.Endpoint{Host: e.Host, Port: uint16(e.Port), Security: e.Security}
	}
	return accounts.Record{
		ID: row.ID, Scope: row.Scope, Email: row.Email, DisplayName: row.DisplayName, Username: row.Username,
		Auth: accounts.AuthKind(row.AuthKind), NeedsSignIn: row.AuthState == sqlite.RegistryAuthStateNeedsSignIn,
		IMAP: endpoint(row.IMAP), SMTP: endpoint(row.SMTP), SentMailbox: row.SentMailbox, Origin: row.Origin,
	}
}

func rowOfRecord(record accounts.Record) sqlite.RegistryAccount {
	endpoint := func(e accounts.Endpoint) sqlite.RegistryEndpoint {
		return sqlite.RegistryEndpoint{Host: e.Host, Port: int(e.Port), Security: e.Security}
	}
	state := sqlite.RegistryAuthStateOK
	if record.NeedsSignIn {
		state = sqlite.RegistryAuthStateNeedsSignIn
	}
	return sqlite.RegistryAccount{
		ID: record.ID, Scope: record.Scope, Email: record.Email, DisplayName: record.DisplayName, Username: record.Username,
		AuthKind: string(record.Auth), AuthState: state, IMAP: endpoint(record.IMAP), SMTP: endpoint(record.SMTP),
		SentMailbox: record.SentMailbox, Origin: record.Origin,
	}
}

// loadAccounts fills the account engine from the writer's store at open: the accounts are the core's, not handed to
// it by the host (RegisterAccount stays until CR-6 moves the apps to AddAccount). Open then finishes the deletions a
// crash left (resumeAccountDeletions, once the handle exists).
func (c *core) loadAccounts() {
	if c.config.Role != api.CoreRoleWriter {
		return
	}
	n, err := c.accounts.Load(c.ctx)
	if err != nil {
		c.log(api.LogEventLevelError, "account registry: "+err.Error(), "")
	}
	if n > 0 {
		c.log(api.LogEventLevelInfo, "account registry: loaded accounts from the store", "")
	}
	// The jobs loop started with the store (startJobs) and its first pass can run before the registry is filled:
	// a send it found without its account waits AccountWait. Told as a RegisterAccount would, it runs now.
	if runner := c.jobs.runner.Load(); runner != nil {
		for _, id := range c.accounts.IDs() {
			runner.AccountRegistered(id)
		}
	}
}

// persistAccounts writes the engine's accounts into the store after its file was swapped (ResetStore, CarryOverHeld).
func (c *core) persistAccounts(ctx context.Context) {
	if c.config.Role != api.CoreRoleWriter {
		return
	}
	if err := c.accounts.Persist(ctx); err != nil {
		c.log(api.LogEventLevelWarning, "account registry: after the store was swapped: "+err.Error(), "")
	}
}

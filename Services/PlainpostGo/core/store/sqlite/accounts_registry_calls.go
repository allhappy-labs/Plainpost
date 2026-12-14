package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// The registry calls' store half (core-account-registry design §2.4, CR-5): AddAccount's one transaction (the
// registry row, its Direct source and the setup's INBOX), the switcher's catalog rows, the end of a deletion, and
// the facts the Node client reads before a source op, a Direct send or a draft append, which the host answered
// until CR-5 (NodeHostFacts) and the core now reads from its own tables.

// HasServers reports whether the row names its servers: an account that came through the Sync Node and was never
// signed in here (origin node, schema 29) knows none.
func (a RegistryAccount) HasServers() bool { return a.IMAP.Host != "" && a.SMTP.Host != "" }

// NodeRegistryAccount is the row of an account the switcher's catalog sync bound to a Node mailbox: its address as
// its name and username, password sign-in (Gmail mail signs in with an app password, #50), and Gmail's servers for
// a Gmail one; another knows no server until it is signed in here (UpdateAccount).
func NodeRegistryAccount(accountID, providerIdentity string, gmail bool) RegistryAccount {
	account := RegistryAccount{
		ID: accountID, Scope: RegistryScopePersonal, Email: providerIdentity, DisplayName: providerIdentity,
		Username: providerIdentity, AuthKind: RegistryAuthPassword, AuthState: RegistryAuthStateOK, Origin: RegistryOriginNode,
		// Placeholders nothing reads while the hosts are empty (schema.go's CR-3 block).
		IMAP: RegistryEndpoint{Port: 993, Security: "ssl"}, SMTP: RegistryEndpoint{Port: 465, Security: "implicitTLS"},
	}
	if gmail {
		account.IMAP.Host, account.SMTP.Host = "imap.gmail.com", "smtp.gmail.com"
	}
	return account
}

// AddRegistryAccountOp is AddAccount's write: the registry row, and the setup's INBOX and Direct source
// (cacheAccountSetup with directSource), in one transaction.
type AddRegistryAccountOp struct {
	Account RegistryAccount `json:"account"`
	Inbox   SetupInbox      `json:"inbox"`
}

// AddRegistryAccountResult: Added false when the registry already had the account (nothing was written).
type AddRegistryAccountResult struct {
	Kind  string `json:"kind"`
	Added bool   `json:"added"`
}

func addRegistryAccount(o *OpTx, in AddRegistryAccountOp) (any, error) {
	a := in.Account.normalized()
	if !validRegistryAccount(a) || !a.HasServers() {
		return nil, &InvalidOpError{Message: ErrInvalidRegistryAccount.Error()}
	}
	var exists bool
	if err := o.QueryRow(`SELECT EXISTS(SELECT 1 FROM core_accounts WHERE account_id = ?)`, a.ID).Scan(&exists); err != nil {
		return nil, err
	}
	if exists {
		return AddRegistryAccountResult{Kind: "AddRegistryAccountResult"}, nil
	}
	var sent any
	if a.SentMailbox != nil {
		sent = *a.SentMailbox
	}
	at := o.Seconds()
	if _, err := o.Exec(`INSERT INTO core_accounts (`+registryColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.ID, a.Scope, a.Email, a.DisplayName, a.Username, a.AuthKind, a.AuthState, a.IMAP.Host, a.IMAP.Port,
		a.IMAP.Security, a.SMTP.Host, a.SMTP.Port, a.SMTP.Security, sent, a.Origin, at, at); err != nil {
		return nil, err
	}
	if _, err := cacheAccountSetup(o, CacheAccountSetupOp{AccountID: a.ID, Inbox: in.Inbox, DirectSource: true}); err != nil {
		return nil, err
	}
	return AddRegistryAccountResult{Kind: "AddRegistryAccountResult", Added: true}, nil
}

// AddRegistryAccount runs AddRegistryAccountOp at now, in one write transaction with the change log the setup's
// source write logs (sourceChanged). It isn't a journal op: no host sends it; AddAccount does. A refusal (another mail
// source already stored for the ID) is a *RefusalError.
func (d *DB) AddRegistryAccount(ctx context.Context, account RegistryAccount, inbox SetupInbox, now time.Time) (bool, error) {
	added := false
	err := d.Update(ctx, func(tx *sql.Tx) error {
		o := &OpTx{Ctx: ctx, Tx: tx, Now: func() time.Time { return now }}
		result, err := addRegistryAccount(o, AddRegistryAccountOp{Account: account, Inbox: inbox})
		if err != nil {
			return err
		}
		added = result.(AddRegistryAccountResult).Added
		return o.flush()
	})
	return added, err
}

// InsertRegistryAccountIfAbsent writes a row only when the account has none (the switcher's catalog account: a
// retry after a crash between the source and the row is safe, and a device account's row is never overwritten).
func (d *DB) InsertRegistryAccountIfAbsent(ctx context.Context, account RegistryAccount, now time.Time) (bool, error) {
	a := account.normalized()
	if !validRegistryAccount(a) {
		return false, ErrInvalidRegistryAccount
	}
	var sent any
	if a.SentMailbox != nil {
		sent = *a.SentMailbox
	}
	at := TimeSeconds(now)
	inserted := false
	err := d.Update(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `INSERT INTO core_accounts (`+registryColumns+`)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(account_id) DO NOTHING`,
			a.ID, a.Scope, a.Email, a.DisplayName, a.Username, a.AuthKind, a.AuthState, a.IMAP.Host, a.IMAP.Port,
			a.IMAP.Security, a.SMTP.Host, a.SMTP.Port, a.SMTP.Security, sent, a.Origin, at, at)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		inserted = n > 0
		return err
	})
	if err != nil {
		return false, fmt.Errorf("core store: insert account %s: %w", a.ID, err)
	}
	return inserted, nil
}

// FinishAccountDeletion removes what is left of a deleted account in one transaction: its registry row, its mail
// source (PurgeAccountMail took it already; a source written since goes too) and the deletion's own row, last.
func (d *DB) FinishAccountDeletion(ctx context.Context, accountID string) error {
	err := d.Update(ctx, func(tx *sql.Tx) error {
		for _, statement := range []string{
			`DELETE FROM core_accounts WHERE account_id = ?`,
			`DELETE FROM account_mail_sources WHERE account_id = ?`,
			`DELETE FROM core_account_deletions WHERE account_id = ?`,
		} {
			if _, err := tx.ExecContext(ctx, statement, accountID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("core store: finish deleting account %s: %w", accountID, err)
	}
	return nil
}

// AccountDeletion is one deletion under way (false when there is none).
func (d *DB) AccountDeletion(ctx context.Context, accountID string) (AccountDeletion, bool, error) {
	list, err := d.AccountDeletions(ctx)
	if err != nil {
		return AccountDeletion{}, false, err
	}
	for _, deletion := range list {
		if deletion.AccountID == accountID {
			return deletion, true, nil
		}
	}
	return AccountDeletion{}, false, nil
}

// AccountHostFacts are what the Node client reads right before a source op, a Direct send or a draft append
// (nodeclient.AccountFacts): until CR-5 the host's NodeHostFacts answer, now the core's own tables.
type AccountHostFacts struct {
	// DeliveryJobsUnresolved: an approval decision still to run, or a delivery that may have sent (core_jobs).
	DeliveryJobsUnresolved bool
	// JobsUnresolved is the same fact: the other core_jobs kinds don't hold a switch (snoozes, Remind Me, Send Later
	// and follow-ups are handed over by the switch itself; an Undo Send is fenced by the source generation), and the
	// AI jobs that Swift's durable_jobs counted are fenced by the generation too (design §2.2).
	JobsUnresolved bool
	// DeletionPending: a deletion of the account is under way (core_account_deletions).
	DeletionPending bool
	// SentMailbox is the registry's Sent folder ("" when the row names none, or there is no row).
	SentMailbox string
	// DraftsMailboxPath is the account's \Drafts special-use mailbox (the first by ID), else "Drafts".
	DraftsMailboxPath string
}

// AccountHostFacts reads an account's facts in one statement.
func (d *DB) AccountHostFacts(ctx context.Context, accountID string) (AccountHostFacts, error) {
	var (
		facts        AccountHostFacts
		sent, drafts sql.NullString
	)
	err := d.queryRow(ctx, `SELECT
			EXISTS(SELECT 1 FROM core_jobs j WHERE j.account_id = ?1 AND `+unresolvedDeliveryJob+`),
			EXISTS(SELECT 1 FROM core_account_deletions WHERE account_id = ?1),
			(SELECT sent_mailbox FROM core_accounts WHERE account_id = ?1),
			(SELECT path FROM mailboxes WHERE account_id = ?1 AND lower(special_use) = '\drafts' ORDER BY id LIMIT 1)`,
		accountID).Scan(&facts.DeliveryJobsUnresolved, &facts.DeletionPending, &sent, &drafts)
	if err != nil {
		return AccountHostFacts{}, fmt.Errorf("core store: account %s facts: %w", accountID, err)
	}
	facts.JobsUnresolved = facts.DeliveryJobsUnresolved
	if sent.Valid {
		facts.SentMailbox = sent.String
	}
	facts.DraftsMailboxPath = "Drafts"
	if drafts.Valid && drafts.String != "" {
		facts.DraftsMailboxPath = drafts.String
	}
	return facts, nil
}

// accountDeletionPending is the core's half of the deletion fact, read in a source op's transaction.
func accountDeletionPending(ctx context.Context, tx sqlTx, accountID string) (bool, error) {
	var pending bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM core_account_deletions WHERE account_id = ?)`, accountID).Scan(&pending)
	return pending, err
}

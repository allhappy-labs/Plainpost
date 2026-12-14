package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/host"
)

// The account registry (core-account-registry design §2.2, CR-3): core_accounts, one row per mail account on this
// device, and core_account_deletions, a deletion under way. The account engine (core/engine/accounts) loads the
// registry at a writer's open and writes through to it; the rows come from AddAccount, UpdateAccount and the
// switcher's catalog accounts (CR-5, accounts_registry_calls.go), and from RegisterAccount until CR-6. No secret and no secret ref is stored: a ref is derived from the ID and the auth kind (§2.3).

// Registry values (core_accounts' CHECKs).
const (
	RegistryScopePersonal = "personal"

	RegistryAuthPassword       = "password"
	RegistryAuthOAuthGoogle    = "oauthGoogle"
	RegistryAuthOAuthMicrosoft = "oauthMicrosoft"

	RegistryAuthStateOK          = "ok"
	RegistryAuthStateNeedsSignIn = "needsSignIn"

	RegistryOriginDevice = "device"
	RegistryOriginNode   = "node"
)

// ErrInvalidRegistryAccount is a row PutRegistryAccount refuses (the table's CHECKs, said before the write).
var ErrInvalidRegistryAccount = errors.New("core store: invalid account registry row")

// ErrInvalidAccountDeletion is a row PutAccountDeletion refuses.
var ErrInvalidAccountDeletion = errors.New("core store: invalid account deletion row")

// RegistryEndpoint is one server of a registry row. Security is the core-api-v1 value: ssl, startTLS or onThisMac
// for IMAP; implicitTLS, startTLS or onThisMac for SMTP.
type RegistryEndpoint struct {
	Host     string
	Port     int
	Security string
}

// RegistryAccount is one core_accounts row.
type RegistryAccount struct {
	ID string
	// Scope is personal or the team tenant ID the acc2_ ID was hashed under; empty is personal.
	Scope       string
	Email       string
	DisplayName string
	Username    string
	AuthKind    string
	// AuthState is ok or needsSignIn; empty is ok.
	AuthState   string
	IMAP        RegistryEndpoint
	SMTP        RegistryEndpoint
	SentMailbox *string
	// Origin is device (set up on this device) or node; empty is device.
	Origin    string
	CreatedAt time.Time
	UpdatedAt time.Time
}

func (a RegistryAccount) normalized() RegistryAccount {
	if a.Scope == "" {
		a.Scope = RegistryScopePersonal
	}
	if a.AuthState == "" {
		a.AuthState = RegistryAuthStateOK
	}
	if a.Origin == "" {
		a.Origin = RegistryOriginDevice
	}
	return a
}

func validRegistryAccount(a RegistryAccount) bool {
	in := func(v string, set ...string) bool {
		for _, s := range set {
			if v == s {
				return true
			}
		}
		return false
	}
	port := func(p int) bool { return p >= 1 && p <= 65535 }
	return a.ID != "" && a.Email != "" && a.Username != "" &&
		in(a.AuthKind, RegistryAuthPassword, RegistryAuthOAuthGoogle, RegistryAuthOAuthMicrosoft) &&
		in(a.AuthState, RegistryAuthStateOK, RegistryAuthStateNeedsSignIn) &&
		in(a.Origin, RegistryOriginDevice, RegistryOriginNode) &&
		// Schema 29: a Node account that knows no server has neither host; any other row has both.
		(a.IMAP.Host != "" && a.SMTP.Host != "" || a.Origin == RegistryOriginNode && a.IMAP.Host == "" && a.SMTP.Host == "") &&
		port(a.IMAP.Port) && in(a.IMAP.Security, "ssl", "startTLS", "onThisMac") &&
		port(a.SMTP.Port) && in(a.SMTP.Security, "implicitTLS", "startTLS", "onThisMac")
}

const registryColumns = `account_id, scope, email, display_name, username, auth_kind, auth_state, imap_host, imap_port,
	imap_security, smtp_host, smtp_port, smtp_security, sent_mailbox, origin, created_at, updated_at`

func scanRegistryAccount(scan func(...any) error) (RegistryAccount, error) {
	var (
		a                RegistryAccount
		sent             sql.NullString
		created, updated float64
	)
	if err := scan(&a.ID, &a.Scope, &a.Email, &a.DisplayName, &a.Username, &a.AuthKind, &a.AuthState, &a.IMAP.Host,
		&a.IMAP.Port, &a.IMAP.Security, &a.SMTP.Host, &a.SMTP.Port, &a.SMTP.Security, &sent, &a.Origin, &created,
		&updated); err != nil {
		return RegistryAccount{}, err
	}
	if sent.Valid {
		a.SentMailbox = &sent.String
	}
	a.CreatedAt, a.UpdatedAt = secondsTime(created), secondsTime(updated)
	return a, nil
}

// RegistryAccounts is every core_accounts row, by account ID.
func (d *DB) RegistryAccounts(ctx context.Context) ([]RegistryAccount, error) {
	rows, err := d.query(ctx, `SELECT `+registryColumns+` FROM core_accounts ORDER BY account_id`)
	if err != nil {
		return nil, fmt.Errorf("core store: account registry: %w", err)
	}
	defer rows.Close()
	list := []RegistryAccount{}
	for rows.Next() {
		a, err := scanRegistryAccount(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("core store: account registry: %w", err)
		}
		list = append(list, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: account registry: %w", err)
	}
	return list, nil
}

// RegistryAccount is one core_accounts row (false when there is none).
func (d *DB) RegistryAccount(ctx context.Context, accountID string) (RegistryAccount, bool, error) {
	a, err := scanRegistryAccount(d.queryRow(ctx, `SELECT `+registryColumns+` FROM core_accounts WHERE account_id = ?`, accountID).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return RegistryAccount{}, false, nil
	}
	if err != nil {
		return RegistryAccount{}, false, fmt.Errorf("core store: account registry: %w", err)
	}
	return a, true, nil
}

// PutRegistryAccount inserts or replaces an account's row at now. A replaced row keeps its created_at; updated_at
// moves only when a column changed, so a host registering the same account again writes nothing.
func (d *DB) PutRegistryAccount(ctx context.Context, account RegistryAccount, now time.Time) error {
	a := account.normalized()
	if !validRegistryAccount(a) {
		return ErrInvalidRegistryAccount
	}
	var sent any
	if a.SentMailbox != nil {
		sent = *a.SentMailbox
	}
	at := TimeSeconds(now)
	err := d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO core_accounts (`+registryColumns+`)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(account_id) DO UPDATE SET scope = excluded.scope, email = excluded.email,
				display_name = excluded.display_name, username = excluded.username, auth_kind = excluded.auth_kind,
				auth_state = excluded.auth_state, imap_host = excluded.imap_host, imap_port = excluded.imap_port,
				imap_security = excluded.imap_security, smtp_host = excluded.smtp_host, smtp_port = excluded.smtp_port,
				smtp_security = excluded.smtp_security, sent_mailbox = excluded.sent_mailbox, origin = excluded.origin,
				updated_at = excluded.updated_at
			WHERE (scope, email, display_name, username, auth_kind, auth_state, imap_host, imap_port, imap_security,
				smtp_host, smtp_port, smtp_security, origin) IS NOT (excluded.scope, excluded.email, excluded.display_name,
				excluded.username, excluded.auth_kind, excluded.auth_state, excluded.imap_host, excluded.imap_port,
				excluded.imap_security, excluded.smtp_host, excluded.smtp_port, excluded.smtp_security, excluded.origin)
				OR sent_mailbox IS NOT excluded.sent_mailbox`,
			a.ID, a.Scope, a.Email, a.DisplayName, a.Username, a.AuthKind, a.AuthState, a.IMAP.Host, a.IMAP.Port,
			a.IMAP.Security, a.SMTP.Host, a.SMTP.Port, a.SMTP.Security, sent, a.Origin, at, at)
		return err
	})
	if err != nil {
		return fmt.Errorf("core store: put account %s: %w", a.ID, err)
	}
	return nil
}

// SetRegistryAuthState records an account's sign-in state (ok or needsSignIn). It reports whether the account has
// a row; a state equal to the stored one writes nothing.
func (d *DB) SetRegistryAuthState(ctx context.Context, accountID, state string, now time.Time) (bool, error) {
	if state != RegistryAuthStateOK && state != RegistryAuthStateNeedsSignIn {
		return false, ErrInvalidRegistryAccount
	}
	found := false
	err := d.Update(ctx, func(tx *sql.Tx) error {
		var stored string
		switch err := tx.QueryRowContext(ctx, `SELECT auth_state FROM core_accounts WHERE account_id = ?`, accountID).Scan(&stored); {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return err
		}
		found = true
		if stored == state {
			return nil
		}
		_, err := tx.ExecContext(ctx, `UPDATE core_accounts SET auth_state = ?, updated_at = ? WHERE account_id = ?`,
			state, TimeSeconds(now), accountID)
		return err
	})
	if err != nil {
		return false, fmt.Errorf("core store: account %s auth state: %w", accountID, err)
	}
	return found, nil
}

// ErrNodeBackedRegistryAccount: DeleteRegistryAccount refused the row of an account whose mail source is Node-backed
// and whose deletion isn't recorded. The switcher's release reads a missing row as "not signed in here" and deletes
// the account with its mail and secrets, so only a recorded deletion (DeleteAccount, a release's removal) drops it.
var ErrNodeBackedRegistryAccount = errors.New("the account is Node-backed: only its deletion removes its registry row")

// DeleteRegistryAccount deletes an account's row; it reports whether there was one. It refuses
// (ErrNodeBackedRegistryAccount) while the account is Node-backed and no deletion of it is recorded.
func (d *DB) DeleteRegistryAccount(ctx context.Context, accountID string) (bool, error) {
	deleted := false
	err := d.Update(ctx, func(tx *sql.Tx) error {
		var held bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM account_mail_sources WHERE account_id = ? AND kind = 'node_backed')
			AND NOT EXISTS(SELECT 1 FROM core_account_deletions WHERE account_id = ?)`, accountID, accountID).Scan(&held); err != nil {
			return err
		}
		if held {
			return ErrNodeBackedRegistryAccount
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM core_accounts WHERE account_id = ?`, accountID)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		deleted = n > 0
		return err
	})
	if err != nil {
		return false, fmt.Errorf("core store: delete account %s: %w", accountID, err)
	}
	return deleted, nil
}

// MailSecretKinds are every device secret an account's mail can hold, which a deletion deletes.
var MailSecretKinds = []host.SecretKind{host.SecretKindIMAPPassword, host.SecretKindSMTPPassword,
	host.SecretKindGoogleRefreshToken, host.SecretKindMicrosoftRefreshToken}

// AccountDeletion is one core_account_deletions row: a deletion under way.
type AccountDeletion struct {
	AccountID string
	// SourceGeneration is the account's mail source generation when the deletion began (nil: it had none).
	SourceGeneration *int64
	// SecretKinds are the device secret kinds (core/host SecretKind values) still to delete.
	SecretKinds []string
	// Purge is PurgeAccountMail's result once it ran (nil before).
	Purge     json.RawMessage
	CreatedAt time.Time
}

// PutAccountDeletion inserts or replaces a deletion's row. A replaced row keeps its created_at.
func (d *DB) PutAccountDeletion(ctx context.Context, deletion AccountDeletion, now time.Time) error {
	if deletion.AccountID == "" || deletion.SourceGeneration != nil && *deletion.SourceGeneration < 0 ||
		len(deletion.Purge) > 0 && !json.Valid(deletion.Purge) {
		return ErrInvalidAccountDeletion
	}
	kinds := deletion.SecretKinds
	if kinds == nil {
		kinds = []string{}
	}
	encoded, err := json.Marshal(kinds)
	if err != nil {
		return ErrInvalidAccountDeletion
	}
	var generation, purge any
	if deletion.SourceGeneration != nil {
		generation = *deletion.SourceGeneration
	}
	if len(deletion.Purge) > 0 {
		purge = string(deletion.Purge)
	}
	err = d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO core_account_deletions (account_id, source_generation, secret_kinds_json,
				purge_json, created_at) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(account_id) DO UPDATE SET source_generation = excluded.source_generation,
				secret_kinds_json = excluded.secret_kinds_json, purge_json = excluded.purge_json`,
			deletion.AccountID, generation, string(encoded), purge, TimeSeconds(now))
		return err
	})
	if err != nil {
		return fmt.Errorf("core store: put account deletion %s: %w", deletion.AccountID, err)
	}
	return nil
}

// AccountDeletions is every deletion under way, oldest first.
func (d *DB) AccountDeletions(ctx context.Context) ([]AccountDeletion, error) {
	rows, err := d.query(ctx, `SELECT account_id, source_generation, secret_kinds_json, purge_json, created_at
		FROM core_account_deletions ORDER BY created_at, account_id`)
	if err != nil {
		return nil, fmt.Errorf("core store: account deletions: %w", err)
	}
	defer rows.Close()
	list := []AccountDeletion{}
	for rows.Next() {
		var (
			deletion   AccountDeletion
			generation sql.NullInt64
			kinds      string
			purge      sql.NullString
			created    float64
		)
		if err := rows.Scan(&deletion.AccountID, &generation, &kinds, &purge, &created); err != nil {
			return nil, fmt.Errorf("core store: account deletions: %w", err)
		}
		if generation.Valid {
			deletion.SourceGeneration = &generation.Int64
		}
		if err := json.Unmarshal([]byte(kinds), &deletion.SecretKinds); err != nil {
			return nil, fmt.Errorf("core store: account deletion %s secret kinds: %w", deletion.AccountID, err)
		}
		if purge.Valid {
			deletion.Purge = json.RawMessage(purge.String)
		}
		deletion.CreatedAt = secondsTime(created)
		list = append(list, deletion)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core store: account deletions: %w", err)
	}
	return list, nil
}

// DeleteAccountDeletion deletes a deletion's row (the deletion finished); it reports whether there was one.
func (d *DB) DeleteAccountDeletion(ctx context.Context, accountID string) (bool, error) {
	deleted := false
	err := d.Update(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `DELETE FROM core_account_deletions WHERE account_id = ?`, accountID)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		deleted = n > 0
		return err
	})
	if err != nil {
		return false, fmt.Errorf("core store: delete account deletion %s: %w", accountID, err)
	}
	return deleted, nil
}

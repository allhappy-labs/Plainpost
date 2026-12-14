package postgres

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// SearchOverride is a mail account's (logical mailbox's) own body index
// choice.
type SearchOverride string

const (
	// SearchOverrideInherit follows the account's default.
	SearchOverrideInherit SearchOverride = "inherit"
	// SearchOverrideOn keeps a body index for the mail account.
	SearchOverrideOn SearchOverride = "on"
	// SearchOverrideOff indexes the mail account's headers only.
	SearchOverrideOff SearchOverride = "off"
)

// Search scopes: what a node_messages row's search document holds, and what
// a queued rebuild rewrites a mail account's rows to. 1 and 2 are the flat
// documents of before the weighted index: never written now, a row holding one
// differs from every target, so reconcile queues its mail account's rebuild
// and the rebuild rewrites it weighted (3 headers only, 4 full).
const (
	searchScopeLegacyHeaders int16 = 1
	searchScopeLegacyFull    int16 = 2
	searchScopeHeaders       int16 = 3
	searchScopeFull          int16 = 4
)

// mailSearchScope is what a scope's document holds.
func mailSearchScope(scope int16) mail.SearchScope {
	if scope == searchScopeHeaders || scope == searchScopeLegacyHeaders {
		return mail.SearchHeaders
	}
	return mail.SearchFull
}

// searchVectorSQL is a weighted search document from the parameters holding a
// message's search fields (mail.SearchFields): subject A, sender B, recipients
// and attachment names C, body D (core/policy/searchrank).
func searchVectorSQL(subject, sender, recipients, body string) string {
	return "setweight(to_tsvector('simple'," + subject + "::text),'A')||setweight(to_tsvector('simple'," + sender +
		"::text),'B')||setweight(to_tsvector('simple'," + recipients + "::text),'C')||setweight(to_tsvector('simple'," +
		body + "::text),'D')"
}

// SearchSettings is an account's body index settings.
type SearchSettings struct {
	// Default is the account's stored choice, else the config default.
	Default bool
	// Accounts holds every logical mailbox of the account, sorted by ID
	// bytes.
	Accounts []SearchAccountSetting
}

// SearchAccountSetting is one mail account's setting. Effective is whether
// its body index is on; Rebuilding is whether its rows are still being
// rewritten to match. BodiesIndexed is whether the mailbox's node_search_applied
// marker records the full scope: only then does the index hold every row's
// bodies. A missing marker (before the first reconcile, mid-rebuild, or after
// a rebuild that skipped rows) or a headers-only one is false, whatever
// Effective says.
type SearchAccountSetting struct {
	Logical       identity.LogicalMailboxID
	Override      SearchOverride
	Effective     bool
	Rebuilding    bool
	BodiesIndexed bool
}

// SearchSettingsUpdate replaces the account's default and the listed mail
// accounts' overrides. Unlisted mailboxes keep their override.
type SearchSettingsUpdate struct {
	Default   bool
	Overrides map[identity.LogicalMailboxID]SearchOverride
}

// ErrUnknownLogicalMailbox is a settings update naming a logical mailbox the
// account does not have.
var ErrUnknownLogicalMailbox = errors.New("unknown logical mailbox")

// ErrInvalidSearchOverride is a settings update whose override is not
// inherit, on or off.
var ErrInvalidSearchOverride = errors.New("invalid search override")

var errSearchSettingsUnavailable = errors.New("search settings are unavailable")

// SearchSettings reads the account's settings. configDefault is the cell's
// PLAINPOST_NODE_SEARCH_BODY_INDEX_DEFAULT, in force while the account has
// stored no choice.
func (r *Repository) SearchSettings(ctx context.Context, account identity.AccountID, configDefault bool) (SearchSettings, error) {
	if r == nil || r.pool == nil || ctx == nil || account.IsZero() {
		return SearchSettings{}, errSearchSettingsUnavailable
	}
	var settings SearchSettings
	err := r.transact(ctx, func(tx pgx.Tx) error {
		var err error
		settings, err = readSearchSettings(ctx, tx, account, configDefault)
		return err
	})
	if err != nil {
		return SearchSettings{}, err
	}
	return settings, nil
}

// PutSearchSettings stores the account's default and the listed overrides in
// one transaction, and queues a rebuild for every mailbox whose effective
// setting changed (restarting one already queued). It returns the settings
// after the update.
func (r *Repository) PutSearchSettings(ctx context.Context, account identity.AccountID, configDefault bool, update SearchSettingsUpdate) (SearchSettings, error) {
	if r == nil || r.pool == nil || ctx == nil || account.IsZero() {
		return SearchSettings{}, errSearchSettingsUnavailable
	}
	for logical, override := range update.Overrides {
		if logical == (identity.LogicalMailboxID{}) {
			return SearchSettings{}, ErrUnknownLogicalMailbox
		}
		switch override {
		case SearchOverrideInherit, SearchOverrideOn, SearchOverrideOff:
		default:
			return SearchSettings{}, ErrInvalidSearchOverride
		}
	}
	var settings SearchSettings
	err := r.transact(ctx, func(tx pgx.Tx) error {
		// The account row is the fence for every settings write: the
		// settings and override rows may not exist yet, so locking them
		// would leave concurrent first writers unsynchronized.
		var locked string
		if err := tx.QueryRow(ctx, "SELECT id::text FROM node_accounts WHERE id=$1 FOR UPDATE", account.String()).Scan(&locked); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return mail.ErrNotFound
			}
			return err
		}
		before, err := readSearchSettings(ctx, tx, account, configDefault)
		if err != nil {
			return err
		}
		index := make(map[identity.LogicalMailboxID]int, len(before.Accounts))
		for i, mailbox := range before.Accounts {
			index[mailbox.Logical] = i
		}
		for logical := range update.Overrides {
			if _, ok := index[logical]; !ok {
				return ErrUnknownLogicalMailbox
			}
		}
		if _, err := tx.Exec(ctx, "INSERT INTO node_search_settings(account_id,body_index) VALUES($1,$2) ON CONFLICT (tenant_id,account_id) DO UPDATE SET body_index=EXCLUDED.body_index,updated_at=clock_timestamp()", account.String(), update.Default); err != nil {
			return err
		}
		after := SearchSettings{Default: update.Default, Accounts: make([]SearchAccountSetting, len(before.Accounts))}
		for i, previous := range before.Accounts {
			next := previous
			if override, ok := update.Overrides[previous.Logical]; ok {
				next.Override = override
				switch override {
				case SearchOverrideInherit:
					_, err = tx.Exec(ctx, "DELETE FROM node_search_mailbox_overrides WHERE account_id=$1 AND logical_mailbox=$2", account.String(), previous.Logical.Bytes())
				default:
					_, err = tx.Exec(ctx, "INSERT INTO node_search_mailbox_overrides(account_id,logical_mailbox,body_index) VALUES($1,$2,$3) ON CONFLICT (tenant_id,account_id,logical_mailbox) DO UPDATE SET body_index=EXCLUDED.body_index", account.String(), previous.Logical.Bytes(), override == SearchOverrideOn)
				}
				if err != nil {
					return err
				}
			}
			next.Effective = effectiveBodyIndex(next.Override, update.Default)
			if next.Effective != previous.Effective {
				target := searchScopeHeaders
				if next.Effective {
					target = searchScopeFull
				}
				if _, err := tx.Exec(ctx, "INSERT INTO node_search_rebuilds(account_id,logical_mailbox,target) VALUES($1,$2,$3) ON CONFLICT (tenant_id,account_id,logical_mailbox) DO UPDATE SET target=EXCLUDED.target,after_message=''", account.String(), previous.Logical.Bytes(), target); err != nil {
					return err
				}
				next.Rebuilding = true
			}
			after.Accounts[i] = next
		}
		settings = after
		return nil
	})
	if err != nil {
		return SearchSettings{}, err
	}
	r.wakeSearchRebuild(ctx, account)
	return settings, nil
}

func effectiveBodyIndex(override SearchOverride, accountDefault bool) bool {
	switch override {
	case SearchOverrideOn:
		return true
	case SearchOverrideOff:
		return false
	default:
		return accountDefault
	}
}

func readSearchSettings(ctx context.Context, tx pgx.Tx, account identity.AccountID, configDefault bool) (SearchSettings, error) {
	settings := SearchSettings{Default: configDefault}
	err := tx.QueryRow(ctx, "SELECT body_index FROM node_search_settings WHERE account_id=$1", account.String()).Scan(&settings.Default)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return SearchSettings{}, err
	}
	rows, err := tx.Query(ctx, `SELECT logical.id,override.body_index,rebuild.logical_mailbox IS NOT NULL,COALESCE(applied.scope=4,false)
		FROM node_logical_mailboxes AS logical
		LEFT JOIN node_search_mailbox_overrides AS override
		  ON override.tenant_id=logical.tenant_id AND override.account_id=logical.account_id AND override.logical_mailbox=logical.id
		LEFT JOIN node_search_rebuilds AS rebuild
		  ON rebuild.tenant_id=logical.tenant_id AND rebuild.account_id=logical.account_id AND rebuild.logical_mailbox=logical.id
		LEFT JOIN node_search_applied AS applied
		  ON applied.tenant_id=logical.tenant_id AND applied.account_id=logical.account_id AND applied.logical_mailbox=logical.id
		WHERE logical.account_id=$1
		ORDER BY logical.id`, account.String())
	if err != nil {
		return SearchSettings{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		var override *bool
		var mailbox SearchAccountSetting
		if err := rows.Scan(&raw, &override, &mailbox.Rebuilding, &mailbox.BodiesIndexed); err != nil {
			return SearchSettings{}, err
		}
		if mailbox.Logical, err = identity.NewLogicalMailboxID(raw); err != nil {
			return SearchSettings{}, errSearchSettingsUnavailable
		}
		switch {
		case override == nil:
			mailbox.Override = SearchOverrideInherit
		case *override:
			mailbox.Override = SearchOverrideOn
		default:
			mailbox.Override = SearchOverrideOff
		}
		mailbox.Effective = effectiveBodyIndex(mailbox.Override, settings.Default)
		settings.Accounts = append(settings.Accounts, mailbox)
	}
	if err := rows.Err(); err != nil {
		return SearchSettings{}, err
	}
	return settings, nil
}

// SetSearchBodyIndexDefault sets the cell's
// PLAINPOST_NODE_SEARCH_BODY_INDEX_DEFAULT, the effective setting of every
// account that has stored no choice. The projection commit and
// ReconcileSearchScopes read it. Unset, it is off: a repository nobody
// configured fails closed and keeps no bodies. Every production path sets it
// from config. Set it once, before the repository serves any tenant.
func (r *Repository) SetSearchBodyIndexDefault(on bool) {
	r.searchBodyIndexOn.Store(on)
}

func (r *Repository) searchBodyIndexDefault() bool {
	return r.searchBodyIndexOn.Load()
}

// commitSearchScope is the search scope a projection commit writes for the
// logical mailbox's messages: the mailbox override, else the account's stored
// choice, else configDefault. Both rows are read FOR SHARE, so a concurrent
// PutSearchSettings (FOR UPDATE on the same rows) waits for the commit, or
// the commit for it; a row that does not exist yet locks nothing, and the
// serializable transaction aborts the interleave instead.
func commitSearchScope(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID, configDefault bool) (int16, error) {
	var stored, override *bool
	if err := tx.QueryRow(ctx, "SELECT body_index FROM node_search_settings WHERE account_id=$1 FOR SHARE", account.String()).Scan(&stored); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}
	if err := tx.QueryRow(ctx, "SELECT body_index FROM node_search_mailbox_overrides WHERE account_id=$1 AND logical_mailbox=$2 FOR SHARE", account.String(), logical.Bytes()).Scan(&override); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}
	on := configDefault
	if stored != nil {
		on = *stored
	}
	if override != nil {
		on = *override
	}
	return searchScopeFor(on), nil
}

func searchScopeFor(bodyIndex bool) int16 {
	if bodyIndex {
		return searchScopeFull
	}
	return searchScopeHeaders
}

// searchScopeMismatchSQL ($1 account, $2 logical mailbox, $3 target scope) is
// whether any row of the mailbox (for target 1 also an orphan) holds another
// scope.
const searchScopeMismatchSQL = `SELECT EXISTS (SELECT 1 FROM node_messages AS message
	WHERE message.account_id=$1 AND message.search_scope<>$3
	  AND (EXISTS (SELECT 1 FROM node_memberships AS membership WHERE membership.account_id=message.account_id AND membership.message_id=message.id AND membership.logical_mailbox=$2)
	    OR ($3=3 AND NOT EXISTS (SELECT 1 FROM node_memberships AS membership WHERE membership.account_id=message.account_id AND membership.message_id=message.id))))`

// maxSearchRebuildBatch bounds one RebuildSearchBatch.
const maxSearchRebuildBatch = 5000

type searchQueued struct {
	logical identity.LogicalMailboxID
	target  int16
}

// RebuildSearchBatch rewrites up to limit rows of one queued rebuild of the
// account whose search_scope differs from the queued target, after the
// queue row's after_message keyset. Queued rebuilds are tried headers-first
// (target 1, then 2), then by logical mailbox; one whose batch fails is
// passed over for the next, so no mail account's rebuild waits on another's.
//
// The rows are locked FOR UPDATE and read in the transaction that rewrites
// them, so a projection commit of one of them waits and its newer document
// is the one that stays. Target 1 builds the headers-only document from the
// readable header columns, never a body, so turning an index off needs no
// key; it also rewrites the account's rows that have no membership at all
// (an orphan is never searchable, so headers-only loses nothing). A row whose
// header columns do not decode is indexed by sender, recipients and subject;
// one whose document cannot be written gets an empty document. Target 2
// opens each message's sealed bodies; a row that cannot be read or written
// is skipped (logged as a count with a fixed code) and stays headers-only.
//
// A batch that rewrote anything bumps the mailbox's search revision, making
// older search cursors stale. A batch that reaches the end of the mailbox
// deletes the queue row and records the mailbox's applied scope. remaining
// is whether the account still has a queued rebuild. When every queued
// rebuild fails, err is the failure, tenantkeys.ErrUnavailable first, with
// every queue row unchanged.
func (r *Repository) RebuildSearchBatch(ctx context.Context, account identity.AccountID, limit int) (rewritten int, remaining bool, err error) {
	if r == nil || r.pool == nil || ctx == nil {
		return 0, false, errSearchSettingsUnavailable
	}
	if account.IsZero() || limit < 1 || limit > maxSearchRebuildBatch {
		return 0, false, mail.ErrConflict
	}
	var queue []searchQueued
	err = r.transact(ctx, func(tx pgx.Tx) error {
		queue = nil
		rows, err := tx.Query(ctx, "SELECT logical_mailbox,target FROM node_search_rebuilds WHERE account_id=$1 ORDER BY target,logical_mailbox", account.String())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var raw []byte
			var queued searchQueued
			if err := rows.Scan(&raw, &queued.target); err != nil {
				return err
			}
			if queued.logical, err = identity.NewLogicalMailboxID(raw); err != nil {
				return mail.ErrConflict
			}
			queue = append(queue, queued)
		}
		return rows.Err()
	})
	if err != nil {
		return 0, false, err
	}
	var failure error
	for _, queued := range queue {
		rewritten, err := r.rebuildSearchMailbox(ctx, account, queued.logical, limit)
		if err == nil {
			remaining, err := r.searchRebuildRemaining(ctx, account)
			if err != nil {
				return 0, false, err
			}
			return rewritten, remaining, nil
		}
		if ctx.Err() != nil {
			return 0, false, ctx.Err()
		}
		if failure == nil || (errors.Is(err, tenantkeys.ErrUnavailable) && !errors.Is(failure, tenantkeys.ErrUnavailable)) {
			failure = err
		}
	}
	return 0, len(queue) != 0, failure
}

func (r *Repository) searchRebuildRemaining(ctx context.Context, account identity.AccountID) (bool, error) {
	var remaining bool
	err := r.transact(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM node_search_rebuilds WHERE account_id=$1)", account.String()).Scan(&remaining)
	})
	return remaining, err
}

// maxSearchRowRefusals bounds how many rows of one batch PostgreSQL may
// refuse before the mailbox's batch fails (and is passed over).
const maxSearchRowRefusals = 16

// searchRowRefused is a row whose document write PostgreSQL refused with a
// data error. The write aborted the transaction, so the batch runs again
// with the row set aside: no savepoint is ever taken (a transaction past 64
// subtransactions slows every snapshot in the cluster).
type searchRowRefused struct{ id string }

func (refused *searchRowRefused) Error() string { return "search document refused" }

// rebuildSearchMailbox runs one batch of logical's queued rebuild.
func (r *Repository) rebuildSearchMailbox(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, limit int) (int, error) {
	refused := map[string]struct{}{}
	for {
		rewritten, skipped, err := r.rebuildSearchMailboxOnce(ctx, account, logical, limit, refused)
		var refusal *searchRowRefused
		if errors.As(err, &refusal) && len(refused) < maxSearchRowRefusals {
			refused[refusal.id] = struct{}{}
			continue
		}
		if err != nil {
			return 0, err
		}
		if skipped > 0 {
			slog.Warn("node search rebuild skipped unreadable messages", "code", "message_unreadable", "messages", skipped)
		}
		return rewritten, nil
	}
}

// rebuildSearchMailboxOnce is one attempt at the batch. A refused row
// (refused) is written with an empty document for target 1 and skipped for
// target 2.
func (r *Repository) rebuildSearchMailboxOnce(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, limit int, refused map[string]struct{}) (int, int, error) {
	var rewritten, skipped int
	err := r.transact(ctx, func(tx pgx.Tx) error {
		rewritten, skipped = 0, 0
		var target int16
		var after string
		err := tx.QueryRow(ctx, "SELECT target,after_message FROM node_search_rebuilds WHERE account_id=$1 AND logical_mailbox=$2 FOR UPDATE", account.String(), logical.Bytes()).Scan(&target, &after)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		batch, err := lockSearchRebuildBatch(ctx, tx, account, logical, target, after, limit)
		if err != nil {
			return err
		}
		if r.searchRebuildHook != nil {
			if err := r.searchRebuildHook(ctx, logical); err != nil {
				return err
			}
		}
		for _, row := range batch {
			_, isRefused := refused[row.id]
			if target == searchScopeHeaders {
				if isRefused {
					if _, err := tx.Exec(ctx, "UPDATE node_messages SET search_document=''::tsvector,search_scope=3 WHERE account_id=$1 AND id=$2", account.String(), row.id); err != nil {
						return err
					}
				} else if err := writeSearchDocument(ctx, tx, account, row.id, row.headerFields(), target); err != nil {
					return err
				}
				rewritten++
				continue
			}
			if isRefused {
				skipped++
				continue
			}
			message, err := r.readMessageRow(ctx, tx, account, mail.MessageID(row.id), false)
			if err != nil {
				if isSearchRowDataError(err) && !isDatabaseError(err) {
					skipped++
					continue
				}
				return err
			}
			if err := writeSearchDocument(ctx, tx, account, row.id, message.SearchFieldsFor(mail.SearchFull), target); err != nil {
				return err
			}
			rewritten++
		}
		if rewritten > 0 {
			if err := bumpSearchRevision(ctx, tx, account, logical); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "DELETE FROM node_search_applied WHERE account_id=$1 AND logical_mailbox=$2", account.String(), logical.Bytes()); err != nil {
				return err
			}
		}
		if len(batch) < limit {
			if _, err := tx.Exec(ctx, "DELETE FROM node_search_rebuilds WHERE account_id=$1 AND logical_mailbox=$2", account.String(), logical.Bytes()); err != nil {
				return err
			}
			// The marker says every row holds the target scope. A skipped row
			// (target 2) doesn't, so the marker stays unknown and search v2
			// never claims the mailbox's bodies were indexed.
			var short bool
			if err := tx.QueryRow(ctx, searchScopeMismatchSQL, account.String(), logical.Bytes(), target).Scan(&short); err != nil {
				return err
			}
			if short {
				return nil
			}
			_, err = tx.Exec(ctx, "INSERT INTO node_search_applied(account_id,logical_mailbox,scope) VALUES($1,$2,$3) ON CONFLICT (tenant_id,account_id,logical_mailbox) DO UPDATE SET scope=EXCLUDED.scope", account.String(), logical.Bytes(), target)
			return err
		}
		_, err = tx.Exec(ctx, "UPDATE node_search_rebuilds SET after_message=$3 WHERE account_id=$1 AND logical_mailbox=$2", account.String(), logical.Bytes(), batch[len(batch)-1].id)
		return err
	})
	if err != nil {
		return 0, 0, err
	}
	return rewritten, skipped, nil
}

// isDatabaseError is an error PostgreSQL raised: the transaction is aborted,
// so the batch cannot go on past it.
func isDatabaseError(err error) bool {
	var pgError *pgconn.PgError
	return errors.As(err, &pgError)
}

// isSearchRowDataError is an error about one row's data: a projection that
// does not decode, a sealed value that does not open, or a value PostgreSQL
// refuses (SQLSTATE class 22, data exception, or 54, program limit). Any
// other error (a disk, memory, timeout or connection fault) is operational
// and fails the batch, to be retried.
func isSearchRowDataError(err error) bool {
	var pgError *pgconn.PgError
	if errors.As(err, &pgError) {
		return strings.HasPrefix(pgError.Code, "22") || strings.HasPrefix(pgError.Code, "54")
	}
	return errors.Is(err, mail.ErrConflict) || errors.Is(err, contentseal.ErrCorrupt)
}

// writeSearchDocument writes one row's document and scope. A data error
// from PostgreSQL is returned as searchRowRefused, for the batch to run again
// without the row; any other error as it is.
func writeSearchDocument(ctx context.Context, tx pgx.Tx, account identity.AccountID, id string, fields mail.SearchFields, scope int16) error {
	_, err := tx.Exec(ctx, "UPDATE node_messages SET search_document="+searchVectorSQL("$3", "$4", "$5", "$6")+",search_scope=$7 WHERE account_id=$1 AND id=$2",
		account.String(), id, fields.Subject, fields.Sender, fields.Recipients, fields.Body, scope)
	if err != nil && ctx.Err() == nil && !retryable(err) && isSearchRowDataError(err) {
		return &searchRowRefused{id: id}
	}
	return err
}

// searchRebuildRow is a locked row's ID and its readable header columns.
type searchRebuildRow struct {
	id, sender, subject        string
	recipients                 []string
	from, replyTo, to, cc, bcc string
	senderAddress              *string
}

// headerFields is the row's headers-only search fields. Header columns that
// do not decode leave sender, recipients and subject.
func (row searchRebuildRow) headerFields() mail.SearchFields {
	message := mail.Message{Sender: row.sender, Recipients: row.recipients, Subject: row.subject}
	decoded := message
	for _, value := range []struct {
		encoded string
		target  *[]mail.Address
	}{{row.from, &decoded.From}, {row.replyTo, &decoded.ReplyTo}, {row.to, &decoded.To}, {row.cc, &decoded.CC}, {row.bcc, &decoded.BCC}} {
		if decodeProjectionJSON(value.encoded, value.target) != nil {
			return message.SearchFieldsFor(mail.SearchHeaders)
		}
	}
	if row.senderAddress != nil {
		var value mail.Address
		if decodeProjectionJSON(*row.senderAddress, &value) != nil {
			return message.SearchFieldsFor(mail.SearchHeaders)
		}
		decoded.SenderAddress = &value
	}
	return decoded.SearchFieldsFor(mail.SearchHeaders)
}

const searchRebuildColumns = "message.id,message.sender,message.recipients,message.subject,message.from_addresses::text,message.sender_address::text,message.reply_to_addresses::text,message.to_addresses::text,message.cc_addresses::text,message.bcc_addresses::text"

// lockSearchRebuildBatch locks and reads the next limit rows of logical
// whose scope differs from target, in message ID order after after. A
// headers-only target also takes the account's rows with no membership.
func lockSearchRebuildBatch(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID, target int16, after string, limit int) ([]searchRebuildRow, error) {
	rows, err := tx.Query(ctx, `SELECT `+searchRebuildColumns+`
		FROM node_messages AS message
		WHERE message.account_id=$1 AND message.id>$3 AND message.search_scope<>$4
		  AND (EXISTS (SELECT 1 FROM node_memberships AS membership WHERE membership.account_id=message.account_id AND membership.message_id=message.id AND membership.logical_mailbox=$2)
		    OR ($4=3 AND NOT EXISTS (SELECT 1 FROM node_memberships AS membership WHERE membership.account_id=message.account_id AND membership.message_id=message.id)))
		ORDER BY message.id
		LIMIT $5
		FOR UPDATE OF message`, account.String(), logical.Bytes(), after, target, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var batch []searchRebuildRow
	for rows.Next() {
		row, err := scanSearchRebuildRow(rows)
		if err != nil {
			return nil, err
		}
		batch = append(batch, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return batch, nil
}

func scanSearchRebuildRow(row pgx.Row) (searchRebuildRow, error) {
	var value searchRebuildRow
	err := row.Scan(&value.id, &value.sender, &value.recipients, &value.subject, &value.from, &value.senderAddress, &value.replyTo, &value.to, &value.cc, &value.bcc)
	return value, err
}

// rewriteOrphanHeadersOnly rewrites message headers-only once it has no
// membership left: it is not searchable, and a later membership in a mail
// account whose body index is on queues that account's rebuild
// (noteSearchScopeMismatch).
func rewriteOrphanHeadersOnly(ctx context.Context, tx pgx.Tx, account identity.AccountID, message string) error {
	row, err := scanSearchRebuildRow(tx.QueryRow(ctx, `SELECT `+searchRebuildColumns+` FROM node_messages AS message
		WHERE message.account_id=$1 AND message.id=$2 AND message.search_scope<>3
		  AND NOT EXISTS (SELECT 1 FROM node_memberships AS membership WHERE membership.account_id=message.account_id AND membership.message_id=message.id)
		FOR UPDATE OF message`, account.String(), message))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// No fallback: a headers-only document is at most a few tens of KiB,
	// far below PostgreSQL's 1 MiB tsvector limit, so it is never refused
	// for its content; anything else fails the commit, to be retried.
	fields := row.headerFields()
	_, err = tx.Exec(ctx, "UPDATE node_messages SET search_document="+searchVectorSQL("$3", "$4", "$5", "$6")+",search_scope=3 WHERE account_id=$1 AND id=$2",
		account.String(), row.id, fields.Subject, fields.Sender, fields.Recipients, fields.Body)
	return err
}

// noteSearchScopeMismatch records that logical's messages hold a scope
// other than scope (a membership gained by a message written under another
// setting): it forgets the applied scope and queues a rebuild to scope. A
// rebuild already queued to scope keeps its progress unless a message lies
// behind its cursor.
func noteSearchScopeMismatch(ctx context.Context, tx pgx.Tx, account identity.AccountID, logical identity.LogicalMailboxID, scope int16, messages []string) error {
	if _, err := tx.Exec(ctx, "DELETE FROM node_search_applied WHERE account_id=$1 AND logical_mailbox=$2", account.String(), logical.Bytes()); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO node_search_rebuilds(account_id,logical_mailbox,target) VALUES($1,$2,$3)
		ON CONFLICT (tenant_id,account_id,logical_mailbox) DO UPDATE SET target=EXCLUDED.target,
		  after_message=CASE WHEN node_search_rebuilds.target<>EXCLUDED.target OR EXISTS (SELECT 1 FROM unnest($4::text[]) AS message(id) WHERE message.id<=node_search_rebuilds.after_message) THEN '' ELSE node_search_rebuilds.after_message END`,
		account.String(), logical.Bytes(), scope, messages)
	return err
}

// ReconcileSearchScopes queues a rebuild for every logical mailbox of the
// account whose rows may not hold its effective setting (the cell default
// included: SetSearchBodyIndexDefault), keeping the progress of a rebuild
// already queued to the same target, and drops a queued rebuild that no
// longer applies. It returns the number of mailboxes left queued. The
// Rebuilder runs it at start and after every settings change.
//
// It reads a mail account's rows only while the account's applied scope is
// unknown (node_search_applied has no row: before its first reconcile or
// rebuild, or after a rebuild batch rewrote rows); otherwise it compares the
// applied scope with the effective setting, so a cell restart costs a few
// indexed lookups per mail account, whatever its size.
func (r *Repository) ReconcileSearchScopes(ctx context.Context, account identity.AccountID) (int, error) {
	if r == nil || r.pool == nil || ctx == nil || account.IsZero() {
		return 0, errSearchSettingsUnavailable
	}
	settings, err := r.SearchSettings(ctx, account, r.searchBodyIndexDefault())
	if err != nil {
		return 0, err
	}
	queued := 0
	for _, mailbox := range settings.Accounts {
		var isQueued, scanned bool
		err := r.transact(ctx, func(tx pgx.Tx) error {
			isQueued, scanned = false, false
			current, err := readSearchSettings(ctx, tx, account, r.searchBodyIndexDefault())
			if err != nil {
				return err
			}
			var effective *bool
			for _, candidate := range current.Accounts {
				if candidate.Logical == mailbox.Logical {
					effective = &candidate.Effective
				}
			}
			if effective == nil {
				return nil
			}
			target := searchScopeFor(*effective)
			var applied *int16
			if err := tx.QueryRow(ctx, "SELECT scope FROM node_search_applied WHERE account_id=$1 AND logical_mailbox=$2", account.String(), mailbox.Logical.Bytes()).Scan(&applied); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			mismatched := applied != nil && *applied != target
			if applied == nil {
				scanned = true
				if err := tx.QueryRow(ctx, searchScopeMismatchSQL, account.String(), mailbox.Logical.Bytes(), target).Scan(&mismatched); err != nil {
					return err
				}
				if !mismatched {
					if _, err := tx.Exec(ctx, "INSERT INTO node_search_applied(account_id,logical_mailbox,scope) VALUES($1,$2,$3) ON CONFLICT (tenant_id,account_id,logical_mailbox) DO UPDATE SET scope=EXCLUDED.scope", account.String(), mailbox.Logical.Bytes(), target); err != nil {
						return err
					}
				}
			}
			if !mismatched {
				_, err := tx.Exec(ctx, "DELETE FROM node_search_rebuilds WHERE account_id=$1 AND logical_mailbox=$2", account.String(), mailbox.Logical.Bytes())
				return err
			}
			if _, err := tx.Exec(ctx, "INSERT INTO node_search_rebuilds(account_id,logical_mailbox,target) VALUES($1,$2,$3) ON CONFLICT (tenant_id,account_id,logical_mailbox) DO UPDATE SET target=EXCLUDED.target,after_message='' WHERE node_search_rebuilds.target<>EXCLUDED.target", account.String(), mailbox.Logical.Bytes(), target); err != nil {
				return err
			}
			isQueued = true
			return nil
		})
		if err != nil {
			return 0, err
		}
		if scanned && r.searchReconcileScanHook != nil {
			r.searchReconcileScanHook(mailbox.Logical)
		}
		if isQueued {
			queued++
		}
	}
	return queued, nil
}

// SearchRebuildWake registers the running Rebuilder of the context's tenant
// and account: PutSearchSettings calls wake after it commits (on its own
// goroutine; wake must not block). release unregisters it.
func (r *Repository) SearchRebuildWake(ctx context.Context, account identity.AccountID, wake func()) (release func()) {
	if r == nil || r.pool == nil || ctx == nil || wake == nil {
		return func() {}
	}
	key := searchRebuildKey{tenant: r.tenantOf(ctx), account: account}
	listener := &searchRebuildListener{wake: wake}
	r.searchRebuildWakes.mu.Lock()
	if r.searchRebuildWakes.listeners == nil {
		r.searchRebuildWakes.listeners = map[searchRebuildKey]*searchRebuildListener{}
	}
	r.searchRebuildWakes.listeners[key] = listener
	r.searchRebuildWakes.mu.Unlock()
	return func() {
		r.searchRebuildWakes.mu.Lock()
		if r.searchRebuildWakes.listeners[key] == listener {
			delete(r.searchRebuildWakes.listeners, key)
		}
		r.searchRebuildWakes.mu.Unlock()
	}
}

func (r *Repository) wakeSearchRebuild(ctx context.Context, account identity.AccountID) {
	key := searchRebuildKey{tenant: r.tenantOf(ctx), account: account}
	r.searchRebuildWakes.mu.Lock()
	listener := r.searchRebuildWakes.listeners[key]
	r.searchRebuildWakes.mu.Unlock()
	if listener != nil {
		listener.wake()
	}
}

// searchRebuildListener is one running Rebuilder's wake; release compares
// it by identity, so a successor's stays registered.
type searchRebuildListener struct {
	wake func()
}

type searchRebuildKey struct {
	tenant  tenant.ID
	account identity.AccountID
}

type searchRebuildWakes struct {
	mu        sync.Mutex
	listeners map[searchRebuildKey]*searchRebuildListener
}

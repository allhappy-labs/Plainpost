package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// maxProviderRefs bounds one MessagesForProviderRefs or SearchIndexMatches
// call: a provider text search answers at most provider.MaxTextSearchLimit
// refs per mail account.
const maxProviderRefs = 1000

// ProviderHit is a projected message a provider text search found.
type ProviderHit struct {
	MessageID  mail.MessageID
	ReceivedAt time.Time
}

// SearchPageAndSettings is SearchPage together with the account's search
// settings, under the cell default the projection commit writes by
// (SetSearchBodyIndexDefault), read in the same repeatable-read snapshot: the
// settings say what the page's index documents held when the page was read
// (a rebuild that finishes just after the page can't make it claim bodies
// it didn't search).
func (r *Repository) SearchPageAndSettings(ctx context.Context, account identity.AccountID, allCurrent bool, selected []identity.LogicalMailboxID, query string, after *mail.SearchBoundary, limit int) (mail.SearchPage, SearchSettings, error) {
	if r == nil || r.pool == nil || ctx == nil {
		return mail.SearchPage{}, SearchSettings{}, mail.ErrConflict
	}
	selectedBytes, err := validSearchPageRequest(account, allCurrent, selected, query, after, limit)
	if err != nil {
		return mail.SearchPage{}, SearchSettings{}, err
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return mail.SearchPage{}, SearchSettings{}, normalizeNodeError(err)
	}
	defer tx.Rollback(ctx)
	page, err := searchPageTx(ctx, tx, account, allCurrent, selected, selectedBytes, query, after, limit)
	if err != nil {
		return mail.SearchPage{}, SearchSettings{}, err
	}
	settings, err := readSearchSettings(ctx, tx, account, r.searchBodyIndexDefault())
	if err != nil {
		return mail.SearchPage{}, SearchSettings{}, normalizeNodeError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return mail.SearchPage{}, SearchSettings{}, normalizeNodeError(err)
	}
	return page, settings, nil
}

// MessagesForProviderRefs maps a provider text search's refs for logical onto
// the messages the projection knows. A ref names a message only through a
// membership of logical (node_memberships by its key: logical mailbox,
// provider mailbox, epoch and raw ID) in an active epoch whose mailbox last
// reported the ref's UIDVALIDITY, and never a message with a confirmed
// tombstone. A ref of another mail account, an unknown UIDVALIDITY (zero),
// another epoch or an unknown UID maps to nothing, so a provider answer can
// never surface a message the projection doesn't hold. Hits are distinct and
// ordered by message ID.
func (r *Repository) MessagesForProviderRefs(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, refs []provider.ProviderMessageRef) ([]ProviderHit, error) {
	if r == nil || r.pool == nil || ctx == nil || account.IsZero() || logical == (identity.LogicalMailboxID{}) || len(refs) > maxProviderRefs {
		return nil, mail.ErrConflict
	}
	var mailboxes, rawIDs []string
	var epochs, validities []int64
	for _, ref := range refs {
		if ref.Mailbox.Logical != logical || ref.Mailbox.ExpectedUIDValidity == 0 || ref.Mailbox.Provider.Validate() != nil || len(ref.RawID) < 1 || len(ref.RawID) > 512 {
			continue
		}
		mailboxes = append(mailboxes, ref.Mailbox.Provider.ID)
		epochs = append(epochs, int64(ref.Mailbox.Provider.Epoch)) // Validate bounds it to mail.MaxCounter
		validities = append(validities, int64(ref.Mailbox.ExpectedUIDValidity))
		rawIDs = append(rawIDs, ref.RawID)
	}
	if len(rawIDs) == 0 {
		return nil, nil
	}
	rows, err := r.pool.Query(ctx, `WITH ref AS (
  SELECT * FROM unnest($3::text[],$4::bigint[],$5::bigint[],$6::text[]) AS ref(provider_mailbox_id,epoch,uid_validity,raw_id)
)
SELECT DISTINCT message.id,message.received_at
FROM ref
JOIN node_provider_mailboxes AS provider
  ON provider.account_id=$1 AND provider.logical_mailbox=$2
 AND provider.provider_mailbox_id=ref.provider_mailbox_id AND provider.epoch=ref.epoch
 AND provider.active AND provider.observed_uid_validity=ref.uid_validity
JOIN node_memberships AS membership
  ON membership.account_id=$1 AND membership.logical_mailbox=$2
 AND membership.provider_mailbox_id=ref.provider_mailbox_id AND membership.epoch=ref.epoch
 AND membership.raw_id=ref.raw_id
JOIN node_messages AS message
  ON message.account_id=membership.account_id AND message.id=membership.message_id
WHERE NOT EXISTS (
  SELECT 1 FROM node_tombstones AS tombstone
  WHERE tombstone.account_id=message.account_id AND tombstone.message_id=message.id AND tombstone.provider_confirmed
)
ORDER BY message.id`, account.String(), logical.Bytes(), mailboxes, epochs, validities, rawIDs)
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer rows.Close()
	var hits []ProviderHit
	for rows.Next() {
		var hit ProviderHit
		if err := rows.Scan(&hit.MessageID, &hit.ReceivedAt); err != nil {
			return nil, normalizeNodeError(err)
		}
		hits = append(hits, hit)
	}
	if err := rows.Err(); err != nil {
		return nil, normalizeNodeError(err)
	}
	return hits, nil
}

// HasSearchWords is whether query has a word or phrase the index could match
// (compileNodeSearch). The apps' empty search, "*", has none; nor does a
// query the Node doesn't answer (errNodeSearchUnsupported).
func (r *Repository) HasSearchWords(ctx context.Context, query string) (bool, error) {
	if r == nil || r.pool == nil || ctx == nil {
		return false, mail.ErrConflict
	}
	if err := mail.ValidateSearchQuery(query); err != nil {
		return false, err
	}
	compiled, err := compileNodeSearch(ctx, r.pool, query, time.Now().UTC(), 1)
	if errors.Is(err, errNodeSearchUnsupported) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return compiled.hasText, nil
}

// SearchIndexMatches is the subset of ids whose search document matches
// query, as the server index search does (search_document @@ its prefix
// compiled query, compileNodeSearch), ordered by ID. Search v2 drops these from
// the provider hits: the index part of the search returns them.
func (r *Repository) SearchIndexMatches(ctx context.Context, account identity.AccountID, ids []mail.MessageID, query string) ([]mail.MessageID, error) {
	if r == nil || r.pool == nil || ctx == nil || account.IsZero() || len(ids) > maxProviderRefs {
		return nil, mail.ErrConflict
	}
	if err := mail.ValidateSearchQuery(query); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	compiled, err := compileNodeSearch(ctx, r.pool, query, time.Now().UTC(), 3)
	if errors.Is(err, errNodeSearchUnsupported) || err == nil && !compiled.hasText {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	values := make([]string, len(ids))
	for index, id := range ids {
		values[index] = string(id)
	}
	rows, err := r.pool.Query(ctx, "SELECT message.id FROM node_messages AS message WHERE message.account_id=$1 AND message.id=ANY($2::text[]) AND ("+compiled.predicate+") ORDER BY message.id",
		append([]any{account.String(), values}, compiled.args[:compiled.predicateArgs]...)...)
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer rows.Close()
	var matched []mail.MessageID
	for rows.Next() {
		var id mail.MessageID
		if err := rows.Scan(&id); err != nil {
			return nil, normalizeNodeError(err)
		}
		matched = append(matched, id)
	}
	if err := rows.Err(); err != nil {
		return nil, normalizeNodeError(err)
	}
	return matched, nil
}

// ProviderSearchMailboxes lists logical's active provider mailboxes for a
// provider text search: each with its role (none when it has no role) and
// the UIDVALIDITY its epoch last observed (zero before its first sync).
// More than provider.MaxTextSearchMailboxes is provider.ErrResourceLimit.
func (r *Repository) ProviderSearchMailboxes(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID) ([]provider.TextSearchMailbox, error) {
	if r == nil || r.pool == nil || ctx == nil || account.IsZero() || logical == (identity.LogicalMailboxID{}) {
		return nil, mail.ErrConflict
	}
	rows, err := r.pool.Query(ctx, `SELECT mailbox.provider_mailbox_id,mailbox.epoch,COALESCE(mailbox.observed_uid_validity,0)::bigint,COALESCE(role.special_use,'none')
		FROM node_provider_mailboxes AS mailbox
		LEFT JOIN node_provider_mailbox_roles AS role
		  ON role.account_id=mailbox.account_id AND role.logical_mailbox=mailbox.logical_mailbox
		 AND role.provider_mailbox_id=mailbox.provider_mailbox_id AND role.provider_epoch=mailbox.epoch
		WHERE mailbox.account_id=$1 AND mailbox.logical_mailbox=$2 AND mailbox.active
		ORDER BY mailbox.provider_mailbox_id,mailbox.epoch
		LIMIT $3`, account.String(), logical.Bytes(), provider.MaxTextSearchMailboxes+1)
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer rows.Close()
	var mailboxes []provider.TextSearchMailbox
	for rows.Next() {
		var id, role string
		var epoch uint64
		var validity int64
		if err := rows.Scan(&id, &epoch, &validity, &role); err != nil {
			return nil, normalizeNodeError(err)
		}
		if len(mailboxes) == provider.MaxTextSearchMailboxes {
			return nil, provider.ErrResourceLimit
		}
		use := provider.SpecialUse(role)
		if !acceptedProviderMailboxRole(use) {
			use = provider.SpecialUseNone
		}
		mailboxes = append(mailboxes, provider.TextSearchMailbox{Ref: provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: id, Epoch: epoch}, ExpectedUIDValidity: uint32(validity)}, Role: use})
	}
	if err := rows.Err(); err != nil {
		return nil, normalizeNodeError(err)
	}
	return mailboxes, nil
}

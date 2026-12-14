package postgres

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

var (
	ErrProjectionUnavailable = errors.New("client projection is unavailable")
	ErrProjectionStale       = errors.New("client projection cursor is stale")
)

const clientProjectionQueryLimit = 201

// projectionQueryer is shared by a pool and a repeatable-read transaction so
// the existing public ReadMessage can retain its behavior while snapshot pages
// load every dependent record from one transaction.
type projectionQueryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

// ClientProjectionScope is Node-internal material for cursor binding. Snapshot, delta and search
// families never carry provider identifiers. The sole exception is the mail-mode mirror route
// (/v1/mail/mirror/coordinates), which returns provider mailbox path, UIDVALIDITY, UID, flags and
// RFC Message-ID only to an authenticated, trusted device of the same Plainpost account so a
// native local store can key rows by (account, mailbox, UIDVALIDITY, UID). See
// Protocol/node-sync-v1/mail-mode.md "Security".
type ClientProjectionScope struct {
	LogicalMailbox    identity.LogicalMailboxID
	ProviderMailboxID string
	ProviderEpoch     uint64
	// LogicalCreatedAt is when the logical mailbox's row was made (node_logical_mailboxes.created_at, microseconds):
	// an account removed and added again under the same logical mailbox is another incarnation. A per-account delta
	// cursor binds it (issue #84); the whole-scope digest does not, so cursors minted before it stay good.
	LogicalCreatedAt int64
}

type ClientProjectionMessage struct {
	Message mail.Message
	// ConversationKey is node_messages.conversation_key (conversation-key-v1), "" while the row has none (stored
	// before 0106 and not yet backfilled); the client API then computes it from the same headers
	// (MessageConversationKey), so every message it serves carries the Node's key.
	ConversationKey string
	Flags           []mail.MessageFlag
	Labels          []string
	AttachmentOwner identity.LogicalMailboxID
}

type ClientProjectionSnapshotBoundary struct {
	ReceivedAt time.Time
	MessageID  mail.MessageID
}

type ClientProjectionSnapshotRequest struct {
	Limit         int
	After         *ClientProjectionSnapshotBoundary
	ExpectedHead  uint64
	ExpectedScope []ClientProjectionScope
	// LogicalMailboxes narrows messages and scope to these provider accounts
	// of the Plainpost account. Empty = every account (only new routes pass
	// empty); legacy routes pass the primary logical mailbox. Every named
	// logical mailbox must belong to the account, otherwise mail.ErrNotFound.
	LogicalMailboxes []identity.LogicalMailboxID
}

type ClientProjectionSnapshotPage struct {
	Head     uint64
	Scope    []ClientProjectionScope
	Messages []ClientProjectionMessage
	// RestoreGeneration is the database's restore generation, read in the page's snapshot: 0 until the first
	// restore, one more after each. A cursor is bound to it (NA-3).
	RestoreGeneration uint64
}

type ClientProjectionDeltaRequest struct {
	Bootstrap     bool
	Base          uint64
	Target        uint64
	AfterRevision uint64
	AfterOrdinal  int
	Limit         int
	// LogicalMailboxes narrows changes and scope exactly like
	// ClientProjectionSnapshotRequest.LogicalMailboxes. Empty = every account.
	LogicalMailboxes []identity.LogicalMailboxID
	// ExcludeWaitingAccounts leaves every provider account whose first import
	// (baseline) is incomplete out of the scope and the changes instead of
	// failing the whole page, and reports those accounts in WaitingAccounts.
	// Without it an incomplete baseline makes the page unavailable.
	ExcludeWaitingAccounts bool
	// ResetAccounts, when set, is called in the page's transaction with the scope and restore generation it read,
	// before any change is: the accounts it returns are left out of the changes like waiting ones and named in the
	// page's ResetAccounts (a per-account delta cursor, issue #84: an account whose own scope changed since the
	// cursor). An error ends the read with it. Not called for a bootstrap.
	ResetAccounts func(scope []ClientProjectionScope, restoreGeneration uint64) ([]identity.LogicalMailboxID, error)
}

type ClientProjectionDeltaChange struct {
	Revision uint64
	Ordinal  int
	Change   mail.ProjectionChange
}

type ClientProjectionDeltaPage struct {
	Head     uint64
	Earliest uint64
	Scope    []ClientProjectionScope
	Changes  []ClientProjectionDeltaChange
	// WaitingAccounts lists, sorted by logical mailbox bytes, the accounts
	// excluded because their first import is incomplete.
	WaitingAccounts []identity.LogicalMailboxID
	// RestoreGeneration is as in ClientProjectionSnapshotPage.
	RestoreGeneration uint64
	// ResetAccounts are what the request's ResetAccounts returned: accounts left out of Changes.
	ResetAccounts []identity.LogicalMailboxID
}

// ClientProjectionHead returns only the account's positive durable projection
// revision. It deliberately does not inspect active mailbox scope or baseline
// completion: status may describe degraded provider work while safe cached
// projections remain available. Callers receive no provider or scope detail.
func (r *Repository) ClientProjectionHead(ctx context.Context, account identity.AccountID) (uint64, error) {
	if r == nil || r.pool == nil || ctx == nil || account.IsZero() {
		return 0, ErrProjectionUnavailable
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	var head uint64
	if err := r.pool.QueryRow(ctx, "SELECT revision FROM node_projection_heads WHERE account_id=$1", account.String()).Scan(&head); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, ErrProjectionUnavailable
		}
		return 0, normalizeNodeError(err)
	}
	if head == 0 {
		return 0, ErrProjectionUnavailable
	}
	return head, nil
}

// ClientStatusProjectionHead is the onboarding-safe variant of
// ClientProjectionHead. A valid authenticated account may legitimately have
// no projection row before its first mailbox assignment; status represents
// that state as revision zero instead of treating it as a database outage.
func (r *Repository) ClientStatusProjectionHead(ctx context.Context, account identity.AccountID) (uint64, error) {
	if r == nil || r.pool == nil || ctx == nil || account.IsZero() {
		return 0, ErrProjectionUnavailable
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	var head uint64
	if err := r.pool.QueryRow(ctx, "SELECT revision FROM node_projection_heads WHERE account_id=$1", account.String()).Scan(&head); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil
		}
		return 0, normalizeNodeError(err)
	}
	return head, nil
}

// ClientProjectionDiagnostics reads the durable timestamps and quota used by
// the client status surface. It deliberately returns no provider credentials
// or storage paths.
func (r *Repository) ClientProjectionDiagnostics(ctx context.Context, account identity.AccountID) (updatedAt time.Time, usedBytes, limitBytes uint64, err error) {
	if r == nil || r.pool == nil || ctx == nil || account.IsZero() {
		return time.Time{}, 0, 0, ErrProjectionUnavailable
	}
	if err = ctx.Err(); err != nil {
		return time.Time{}, 0, 0, err
	}
	if err = r.pool.QueryRow(ctx, "SELECT updated_at FROM node_projection_heads WHERE account_id=$1", account.String()).Scan(&updatedAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			updatedAt = time.Time{}
		} else {
			return time.Time{}, 0, 0, normalizeNodeError(err)
		}
	}
	if err = r.pool.QueryRow(ctx, "SELECT used_bytes,limit_bytes FROM node_attachment_quota WHERE account_id=$1", account.String()).Scan(&usedBytes, &limitBytes); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return updatedAt, 0, 0, nil
		}
		return time.Time{}, 0, 0, normalizeNodeError(err)
	}
	return updatedAt, usedBytes, limitBytes, nil
}

// ClientProjectionSnapshot acquires the projection head, active baseline
// scope, page IDs, normalized records, membership metadata, and attachments
// from one read-only repeatable-read snapshot.
func (r *Repository) ClientProjectionSnapshot(ctx context.Context, account identity.AccountID, request ClientProjectionSnapshotRequest) (ClientProjectionSnapshotPage, error) {
	if r == nil || r.pool == nil || account.IsZero() || request.Limit < 1 || request.Limit > clientProjectionQueryLimit || request.After != nil && (request.After.MessageID.Validate() != nil || request.After.ReceivedAt.IsZero()) {
		return ClientProjectionSnapshotPage{}, mail.ErrConflict
	}
	logicalFilter, ok := clientProjectionLogicalFilter(request.LogicalMailboxes)
	if !ok {
		return ClientProjectionSnapshotPage{}, mail.ErrConflict
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return ClientProjectionSnapshotPage{}, normalizeNodeError(err)
	}
	defer tx.Rollback(ctx)
	if err := requireClientProjectionLogicalMailboxes(ctx, tx, account, logicalFilter); err != nil {
		return ClientProjectionSnapshotPage{}, err
	}
	head, _, scope, _, restoreGeneration, err := r.clientProjectionScope(ctx, tx, account, logicalFilter, false)
	if err != nil {
		return ClientProjectionSnapshotPage{}, err
	}
	if request.ExpectedHead != 0 && request.ExpectedHead != head || request.ExpectedScope != nil && !sameClientProjectionScope(request.ExpectedScope, scope) {
		return ClientProjectionSnapshotPage{}, ErrProjectionStale
	}
	var rows pgx.Rows
	if request.After == nil {
		rows, err = tx.Query(ctx, clientProjectionSnapshotFirstSQL, account.String(), request.Limit, logicalFilter)
	} else {
		rows, err = tx.Query(ctx, clientProjectionSnapshotAfterSQL, account.String(), request.After.ReceivedAt.UTC(), string(request.After.MessageID), request.Limit, logicalFilter)
	}
	if err != nil {
		return ClientProjectionSnapshotPage{}, normalizeNodeError(err)
	}
	var ids []mail.MessageID
	for rows.Next() {
		var id mail.MessageID
		if err := rows.Scan(&id); err != nil {
			return ClientProjectionSnapshotPage{}, normalizeNodeError(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return ClientProjectionSnapshotPage{}, normalizeNodeError(err)
	}
	rows.Close()
	page := ClientProjectionSnapshotPage{Head: head, Scope: append([]ClientProjectionScope(nil), scope...), RestoreGeneration: restoreGeneration}
	if page.Messages, err = r.readClientProjectionMessages(ctx, tx, account, ids); err != nil {
		return ClientProjectionSnapshotPage{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ClientProjectionSnapshotPage{}, normalizeNodeError(err)
	}
	return page, nil
}

// ClientProjectionDeltas reads only committed change-ledger rows through a
// repeatable-read target. A continuation may survive newer commits because its
// target remains explicit and immutable.
func (r *Repository) ClientProjectionDeltas(ctx context.Context, account identity.AccountID, request ClientProjectionDeltaRequest) (ClientProjectionDeltaPage, error) {
	if r == nil || r.pool == nil || account.IsZero() || request.Limit < 1 || request.Limit > clientProjectionQueryLimit || request.AfterOrdinal < -1 {
		return ClientProjectionDeltaPage{}, mail.ErrConflict
	}
	logicalFilter, ok := clientProjectionLogicalFilter(request.LogicalMailboxes)
	if !ok {
		return ClientProjectionDeltaPage{}, mail.ErrConflict
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return ClientProjectionDeltaPage{}, normalizeNodeError(err)
	}
	defer tx.Rollback(ctx)
	if err := requireClientProjectionLogicalMailboxes(ctx, tx, account, logicalFilter); err != nil {
		return ClientProjectionDeltaPage{}, err
	}
	head, earliest, scope, waiting, restoreGeneration, err := r.clientProjectionScope(ctx, tx, account, logicalFilter, request.ExcludeWaitingAccounts)
	if err != nil {
		return ClientProjectionDeltaPage{}, err
	}
	if request.Bootstrap {
		if err := tx.Commit(ctx); err != nil {
			return ClientProjectionDeltaPage{}, normalizeNodeError(err)
		}
		return ClientProjectionDeltaPage{Head: head, Earliest: earliest, Scope: append([]ClientProjectionScope(nil), scope...), WaitingAccounts: waiting, RestoreGeneration: restoreGeneration}, nil
	}
	target := request.Target
	if target == 0 {
		target = head
	}
	// A base past the head is a cursor from a timeline this database no longer has: a restore rolled the head
	// back. That is a stale cursor, which the device recovers from by mirroring again. Answered as a conflict it
	// failed the device's pass on every attempt, and once new commits had pushed the head past the base the read
	// succeeded and skipped every revision in between (NA-3).
	if target > head || request.Base != ^uint64(0) && request.Base > head {
		return ClientProjectionDeltaPage{}, ErrProjectionStale
	}
	if request.Base > target || request.AfterRevision < request.Base || request.AfterRevision > target || request.AfterRevision == request.Base && request.AfterOrdinal < -1 {
		return ClientProjectionDeltaPage{}, mail.ErrConflict
	}
	// Base+1 is the next requested revision. It may equal earliest; only older
	// requests are impossible after retention pruning.
	if request.Base != ^uint64(0) && request.Base+1 < earliest {
		return ClientProjectionDeltaPage{}, ErrProjectionStale
	}
	page := ClientProjectionDeltaPage{Head: target, Earliest: earliest, Scope: append([]ClientProjectionScope(nil), scope...), WaitingAccounts: waiting, RestoreGeneration: restoreGeneration}
	if request.ResetAccounts != nil {
		reset, err := request.ResetAccounts(page.Scope, restoreGeneration)
		if err != nil {
			return ClientProjectionDeltaPage{}, err
		}
		page.ResetAccounts = append([]identity.LogicalMailboxID(nil), reset...)
	}
	if request.Base == target {
		// The range (base, target] is empty: a caught-up cursor (every idle
		// long-poll re-arm) has no change to read.
		if err := tx.Commit(ctx); err != nil {
			return ClientProjectionDeltaPage{}, normalizeNodeError(err)
		}
		return page, nil
	}
	waitingFilter := make([][]byte, 0, len(waiting)+len(page.ResetAccounts))
	for _, logical := range waiting {
		waitingFilter = append(waitingFilter, logical.Bytes())
	}
	for _, logical := range page.ResetAccounts {
		waitingFilter = append(waitingFilter, logical.Bytes())
	}
	rows, err := tx.Query(ctx, clientProjectionDeltasSQL, account.String(), request.Base, target, request.AfterRevision, request.AfterOrdinal, request.Limit, logicalFilter, waitingFilter)
	if err != nil {
		return ClientProjectionDeltaPage{}, normalizeNodeError(err)
	}
	defer rows.Close()
	for rows.Next() {
		var item ClientProjectionDeltaChange
		var rawLogical []byte
		var providerID, kind string
		var providerEpoch uint64
		var messageID, threadID *string
		if err := rows.Scan(&item.Revision, &item.Ordinal, &rawLogical, &providerID, &providerEpoch, &kind, &messageID, &threadID, &item.Change.FlagsOnly); err != nil {
			return ClientProjectionDeltaPage{}, normalizeNodeError(err)
		}
		logical, err := identity.NewLogicalMailboxID(rawLogical)
		if err != nil {
			return ClientProjectionDeltaPage{}, mail.ErrConflict
		}
		item.Change.LogicalMailbox = logical
		item.Change.Provider = mail.ProviderMailbox{ID: providerID, Epoch: providerEpoch}
		item.Change.Kind = mail.ProjectionChangeKind(kind)
		if messageID != nil {
			item.Change.MessageID = mail.MessageID(*messageID)
		}
		if threadID != nil {
			item.Change.ThreadID = mail.ThreadID(*threadID)
		}
		if err := item.Change.Validate(); err != nil {
			return ClientProjectionDeltaPage{}, mail.ErrConflict
		}
		page.Changes = append(page.Changes, item)
	}
	if err := rows.Err(); err != nil {
		return ClientProjectionDeltaPage{}, normalizeNodeError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return ClientProjectionDeltaPage{}, normalizeNodeError(err)
	}
	return page, nil
}

func (r *Repository) ReadClientProjectionMessage(ctx context.Context, account identity.AccountID, id mail.MessageID) (ClientProjectionMessage, error) {
	if r == nil || r.pool == nil || account.IsZero() || id.Validate() != nil {
		return ClientProjectionMessage{}, mail.ErrConflict
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return ClientProjectionMessage{}, normalizeNodeError(err)
	}
	defer tx.Rollback(ctx)
	message, err := r.readClientProjectionMessage(ctx, tx, account, id)
	if err != nil {
		return ClientProjectionMessage{}, err
	}
	// Missing/cross-account messages must remain indistinguishable from a
	// caller that has no projection-head row. Check account-scoped existence
	// first, then enforce availability only for a message that was found.
	// Availability is the owning provider account's: another account's
	// incomplete baseline must not hide an already projected message.
	if _, _, _, _, _, err := r.clientProjectionScope(ctx, tx, account, [][]byte{message.AttachmentOwner.Bytes()}, false); err != nil {
		return ClientProjectionMessage{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ClientProjectionMessage{}, normalizeNodeError(err)
	}
	return message, nil
}

// ReadClientProjectionMessages is ReadClientProjectionMessage for each of ids,
// in order, in one read transaction: a search page's messages in a few round
// trips instead of a transaction each.
func (r *Repository) ReadClientProjectionMessages(ctx context.Context, account identity.AccountID, ids []mail.MessageID) ([]ClientProjectionMessage, error) {
	if r == nil || r.pool == nil || account.IsZero() {
		return nil, mail.ErrConflict
	}
	for _, id := range ids {
		if id.Validate() != nil {
			return nil, mail.ErrConflict
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer tx.Rollback(ctx)
	messages, err := r.readClientProjectionMessages(ctx, tx, account, ids)
	if err != nil {
		return nil, err
	}
	// Each owning provider account's availability, once (ReadClientProjectionMessage).
	checked := make(map[identity.LogicalMailboxID]struct{}, 1)
	for _, message := range messages {
		if _, done := checked[message.AttachmentOwner]; done {
			continue
		}
		checked[message.AttachmentOwner] = struct{}{}
		if _, _, _, _, _, err := r.clientProjectionScope(ctx, tx, account, [][]byte{message.AttachmentOwner.Bytes()}, false); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, normalizeNodeError(err)
	}
	return messages, nil
}

// clientProjectionLogicalFilter returns the non-nil SQL array for an optional
// logical mailbox scope. Empty means every account of the Plainpost account.
func clientProjectionLogicalFilter(values []identity.LogicalMailboxID) ([][]byte, bool) {
	result := make([][]byte, 0, len(values))
	seen := make(map[identity.LogicalMailboxID]struct{}, len(values))
	for _, value := range values {
		if value == (identity.LogicalMailboxID{}) {
			return nil, false
		}
		if _, duplicate := seen[value]; duplicate {
			return nil, false
		}
		seen[value] = struct{}{}
		result = append(result, value.Bytes())
	}
	return result, true
}

// requireClientProjectionLogicalMailboxes proves every scoped logical mailbox
// belongs to the account inside the read transaction.
func requireClientProjectionLogicalMailboxes(ctx context.Context, tx pgx.Tx, account identity.AccountID, logicalFilter [][]byte) error {
	if len(logicalFilter) == 0 {
		return nil
	}
	var found int
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM node_logical_mailboxes WHERE account_id=$1 AND id=ANY($2::bytea[])", account.String(), logicalFilter).Scan(&found); err != nil {
		return normalizeNodeError(err)
	}
	if found != len(logicalFilter) {
		return mail.ErrNotFound
	}
	return nil
}

// projectionSchemaExpressions are the SQL of two values clientProjectionScope's statement reads from schema newer
// than the oldest one the projection is read from (the migrations' own before-and-after checks read it from a
// schema of their time): the database's restore generation (the table came with 0092; 0 before) and whether an
// account's first import completed (the column came with 0110; never before). Once both were seen they are there
// for good.
func (r *Repository) projectionSchemaExpressions(ctx context.Context, tx pgx.Tx) (restoreGeneration, firstImportDone string, err error) {
	const storedGeneration = "COALESCE((SELECT generation FROM node_restore_generation),0)"
	const storedFirstImport = "config.first_import_completed_at IS NOT NULL"
	if r.projectionSchemaCurrent.Load() {
		return storedGeneration, storedFirstImport, nil
	}
	var generationTable, firstImportColumn bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('node_restore_generation') IS NOT NULL,
		EXISTS(SELECT 1 FROM pg_attribute WHERE attrelid=to_regclass('node_provider_session_configs') AND attname='first_import_completed_at' AND NOT attisdropped)`).Scan(&generationTable, &firstImportColumn); err != nil {
		return "", "", normalizeNodeError(err)
	}
	restoreGeneration, firstImportDone = "0::bigint", "false"
	if generationTable {
		restoreGeneration = storedGeneration
	}
	if firstImportColumn {
		firstImportDone = storedFirstImport
	}
	if generationTable && firstImportColumn {
		r.projectionSchemaCurrent.Store(true)
	}
	return restoreGeneration, firstImportDone, nil
}

func (r *Repository) clientProjectionScope(ctx context.Context, tx pgx.Tx, account identity.AccountID, logicalFilter [][]byte, excludeWaiting bool) (uint64, uint64, []ClientProjectionScope, []identity.LogicalMailboxID, uint64, error) {
	restoreGenerationSQL, firstImportDoneSQL, err := r.projectionSchemaExpressions(ctx, tx)
	if err != nil {
		return 0, 0, nil, nil, 0, err
	}
	if logicalFilter == nil {
		logicalFilter = [][]byte{}
	}
	// One statement: the head row, joined with each active provider mailbox
	// of the scope (none: one row with NULL provider columns). The earliest
	// retained revision is never older than the oldest change row left, so a
	// head written before its prune, or by an older binary, cannot make a
	// pruned range look servable.
	rows, err := tx.Query(ctx, `SELECT head.revision,GREATEST(head.earliest_retained_revision,COALESCE((SELECT min(change.revision) FROM node_projection_changes AS change WHERE change.account_id=head.account_id),head.earliest_retained_revision)),
		  `+restoreGenerationSQL+`,
		  provider.logical_mailbox,provider.provider_mailbox_id,provider.epoch,provider.baseline_complete,provider.provider_kind,provider.generic_profile,provider.first_import_done,provider.logical_created_at
		FROM node_projection_heads AS head
		LEFT JOIN (
		  SELECT provider.logical_mailbox,provider.provider_mailbox_id,provider.epoch,provider.baseline_state='complete' AS baseline_complete,config.provider_kind,config.generic_profile,
		    `+firstImportDoneSQL+` AS first_import_done,
		    (SELECT (extract(epoch FROM logical.created_at)*1000000)::bigint FROM node_logical_mailboxes AS logical WHERE logical.account_id=provider.account_id AND logical.id=provider.logical_mailbox) AS logical_created_at
		  FROM node_provider_mailboxes AS provider
		  LEFT JOIN node_provider_session_configs AS config
		    ON config.account_id=provider.account_id
		   AND config.logical_mailbox=provider.logical_mailbox
		   AND config.enabled
		  WHERE provider.account_id=$1 AND provider.active
		    AND (cardinality($2::bytea[])=0 OR provider.logical_mailbox=ANY($2::bytea[]))
		) AS provider ON true
		WHERE head.account_id=$1
		ORDER BY provider.logical_mailbox,provider.provider_mailbox_id,provider.epoch`, account.String(), logicalFilter)
	if err != nil {
		return 0, 0, nil, nil, 0, normalizeNodeError(err)
	}
	defer rows.Close()
	var head, earliest, restoreGeneration uint64
	found := false
	var scope []ClientProjectionScope
	var waiting []identity.LogicalMailboxID
	for rows.Next() {
		var rawLogical []byte
		var item ClientProjectionScope
		var providerID *string
		var providerEpoch *uint64
		var baselineComplete *bool
		var providerKind *string
		var rawProfile []byte
		var firstImportDone *bool
		var logicalCreatedAt *int64
		if err := rows.Scan(&head, &earliest, &restoreGeneration, &rawLogical, &providerID, &providerEpoch, &baselineComplete, &providerKind, &rawProfile, &firstImportDone, &logicalCreatedAt); err != nil {
			return 0, 0, nil, nil, 0, normalizeNodeError(err)
		}
		found = true
		if head == 0 {
			return 0, 0, nil, nil, 0, ErrProjectionUnavailable
		}
		if rawLogical == nil {
			continue
		}
		if providerID == nil || providerEpoch == nil || baselineComplete == nil {
			return 0, 0, nil, nil, 0, mail.ErrConflict
		}
		item.ProviderMailboxID, item.ProviderEpoch = *providerID, *providerEpoch
		if logicalCreatedAt != nil {
			item.LogicalCreatedAt = *logicalCreatedAt
		}
		logical, err := identity.NewLogicalMailboxID(rawLogical)
		if err != nil {
			return 0, 0, nil, nil, 0, mail.ErrConflict
		}
		if providerKind != nil {
			included, err := syncProviderMailboxIncluded(*providerKind, rawProfile, item.ProviderMailboxID)
			if err != nil {
				return 0, 0, nil, nil, 0, mail.ErrConflict
			}
			if !included {
				continue
			}
		}
		if !*baselineComplete {
			if firstImportDone != nil && *firstImportDone {
				// The account finished its first import before: a folder that is not complete now (one the Node
				// just created, one whose UIDVALIDITY changed, one added later) is left out by itself. Making
				// the whole account wait for it took the account out of every device's deltas, new Inbox mail
				// included, and refused its snapshot, until that folder was imported (NA-1). The folder joins
				// the scope when its baseline completes.
				continue
			}
			if !excludeWaiting {
				return 0, 0, nil, nil, 0, ErrProjectionUnavailable
			}
			if providerKind == nil {
				// A logical mailbox without an enabled session configuration
				// (for example a reservation left behind by a failed setup) is
				// not a provider account: /v1/mail/accounts never lists it, so
				// it is neither waiting nor counted toward the waiting bound.
				// It has no committed changes before its first import.
				continue
			}
			// Rows arrive ordered by logical mailbox, so one account's views are
			// contiguous and the waiting list stays sorted by logical bytes.
			if len(waiting) == 0 || waiting[len(waiting)-1] != logical {
				waiting = append(waiting, logical)
			}
			continue
		}
		item.LogicalMailbox = logical
		scope = append(scope, item)
	}
	if err := rows.Err(); err != nil {
		return 0, 0, nil, nil, 0, normalizeNodeError(err)
	}
	if !found {
		return 0, 0, nil, nil, 0, ErrProjectionUnavailable
	}
	if len(waiting) != 0 {
		// A waiting account is left out entirely, including views that already
		// completed their baseline, so its scope enters the cursor only once.
		filtered := scope[:0]
		for _, item := range scope {
			if !containsLogicalMailbox(waiting, item.LogicalMailbox) {
				filtered = append(filtered, item)
			}
		}
		scope = filtered
	}
	return head, earliest, scope, waiting, restoreGeneration, nil
}

func containsLogicalMailbox(values []identity.LogicalMailboxID, value identity.LogicalMailboxID) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}

func (r *Repository) readClientProjectionMessage(ctx context.Context, source projectionQueryer, account identity.AccountID, id mail.MessageID) (ClientProjectionMessage, error) {
	message, key, err := r.readMessageRowKeyed(ctx, source, account, id, true)
	if err != nil {
		return ClientProjectionMessage{}, err
	}
	rows, err := source.Query(ctx, clientProjectionMembershipsSQL, account.String(), string(id))
	if err != nil {
		return ClientProjectionMessage{}, normalizeNodeError(err)
	}
	memberships, err := scanClientProjectionMemberships(rows)
	if err != nil {
		return ClientProjectionMessage{}, err
	}
	projected, err := clientProjectionMessage(message, memberships)
	projected.ConversationKey = key
	return projected, err
}

// readClientProjectionMessages is readClientProjectionMessage for every id, in
// order, with all of their reads queued in one batch: one round trip for a
// snapshot page instead of three per message.
func (r *Repository) readClientProjectionMessages(ctx context.Context, tx pgx.Tx, account identity.AccountID, ids []mail.MessageID) ([]ClientProjectionMessage, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if account.IsZero() {
		return nil, mail.ErrConflict
	}
	reads := make([]messageRowRead, len(ids))
	memberships := make([][]clientProjectionMembership, len(ids))
	batch := &pgx.Batch{}
	for index, id := range ids {
		if id.Validate() != nil {
			return nil, mail.ErrConflict
		}
		read, membership := &reads[index], &memberships[index]
		batch.Queue(readMessageColumns+readMessageVisible, account.String(), string(id)).QueryRow(read.scan)
		batch.Queue(readMessageAttachmentsSQL, account.String(), string(id)).Query(func(rows pgx.Rows) error {
			var err error
			read.attachments, err = scanMessageAttachments(rows)
			return err
		})
		batch.Queue(clientProjectionMembershipsSQL, account.String(), string(id)).Query(func(rows pgx.Rows) error {
			var err error
			*membership, err = scanClientProjectionMemberships(rows)
			return err
		})
	}
	if err := tx.SendBatch(ctx, batch).Close(); err != nil {
		if errors.Is(err, mail.ErrNotFound) || errors.Is(err, mail.ErrConflict) {
			return nil, err
		}
		return nil, normalizeNodeError(err)
	}
	messages := make([]ClientProjectionMessage, 0, len(ids))
	for index, id := range ids {
		message, err := r.finishMessageRow(ctx, account, id, &reads[index])
		if err != nil {
			return nil, err
		}
		projected, err := clientProjectionMessage(message, memberships[index])
		if err != nil {
			return nil, err
		}
		projected.ConversationKey = reads[index].storedConversationKey()
		messages = append(messages, projected)
	}
	return messages, nil
}

const clientProjectionMembershipsSQL = `SELECT membership.logical_mailbox,membership.flags::text,membership.labels::text,
		COALESCE(config.provider_kind,''),COALESCE(role.special_use,'none')
	FROM node_memberships AS membership
	JOIN node_provider_mailboxes AS provider
		ON provider.account_id=membership.account_id
		AND provider.logical_mailbox=membership.logical_mailbox
		AND provider.provider_mailbox_id=membership.provider_mailbox_id
		AND provider.epoch=membership.epoch
		AND provider.active
	LEFT JOIN node_provider_session_configs AS config
		ON config.account_id=provider.account_id
		AND config.logical_mailbox=provider.logical_mailbox
		AND config.enabled
	LEFT JOIN node_provider_mailbox_roles AS role
		ON role.account_id=provider.account_id
		AND role.logical_mailbox=provider.logical_mailbox
		AND role.provider_mailbox_id=provider.provider_mailbox_id
		AND role.provider_epoch=provider.epoch
	WHERE membership.account_id=$1 AND membership.message_id=$2
	ORDER BY membership.logical_mailbox,membership.provider_mailbox_id,membership.epoch,membership.raw_id`

// clientProjectionMembership is one active membership row of a message
// (clientProjectionMembershipsSQL).
type clientProjectionMembership struct {
	rawLogical                  []byte
	encodedFlags, encodedLabels string
	providerKind, rawSpecialUse string
}

// scanClientProjectionMemberships reads and closes rows.
func scanClientProjectionMemberships(rows pgx.Rows) ([]clientProjectionMembership, error) {
	defer rows.Close()
	var memberships []clientProjectionMembership
	for rows.Next() {
		var membership clientProjectionMembership
		if err := rows.Scan(&membership.rawLogical, &membership.encodedFlags, &membership.encodedLabels, &membership.providerKind, &membership.rawSpecialUse); err != nil {
			return nil, normalizeNodeError(err)
		}
		memberships = append(memberships, membership)
	}
	if err := rows.Err(); err != nil {
		return nil, normalizeNodeError(err)
	}
	return memberships, nil
}

// clientProjectionMessage merges message's active memberships into its flags,
// labels and owning logical mailbox; none is mail.ErrNotFound.
func clientProjectionMessage(message mail.Message, memberships []clientProjectionMembership) (ClientProjectionMessage, error) {
	flags := map[mail.MessageFlag]struct{}{}
	labels := map[string]struct{}{}
	var owner identity.LogicalMailboxID
	for _, membership := range memberships {
		logical, err := identity.NewLogicalMailboxID(membership.rawLogical)
		if err != nil {
			return ClientProjectionMessage{}, mail.ErrConflict
		}
		if owner == (identity.LogicalMailboxID{}) {
			owner = logical
		}
		var membershipFlags []mail.MessageFlag
		if err := decodeProjectionJSON(membership.encodedFlags, &membershipFlags); err != nil {
			return ClientProjectionMessage{}, mail.ErrConflict
		}
		for _, flag := range membershipFlags {
			if err := flag.Validate(); err != nil {
				return ClientProjectionMessage{}, mail.ErrConflict
			}
			flags[flag] = struct{}{}
			if membership.providerKind == string(provider.ProviderGeneric) && flag == mail.FlagFlagged {
				labels["FLAGGED"] = struct{}{}
			}
		}
		var membershipLabels []mail.ProviderLabel
		if err := decodeProjectionJSON(membership.encodedLabels, &membershipLabels); err != nil {
			return ClientProjectionMessage{}, mail.ErrConflict
		}
		for _, label := range membershipLabels {
			if err := label.Validate(); err != nil {
				return ClientProjectionMessage{}, mail.ErrConflict
			}
			labels[label.ID] = struct{}{}
		}
		if membership.providerKind == string(provider.ProviderGeneric) {
			canonical, err := genericSpecialUseLabels([]provider.SpecialUse{provider.SpecialUse(membership.rawSpecialUse)})
			if err != nil {
				return ClientProjectionMessage{}, err
			}
			for _, label := range canonical {
				labels[label.ID] = struct{}{}
			}
		}
	}
	if owner == (identity.LogicalMailboxID{}) {
		return ClientProjectionMessage{}, mail.ErrNotFound
	}
	result := ClientProjectionMessage{Message: message, AttachmentOwner: owner}
	for flag := range flags {
		result.Flags = append(result.Flags, flag)
	}
	sort.Slice(result.Flags, func(left, right int) bool { return result.Flags[left] < result.Flags[right] })
	for label := range labels {
		result.Labels = append(result.Labels, label)
	}
	sort.Strings(result.Labels)
	return result, nil
}

func genericSpecialUseLabels(roles []provider.SpecialUse) ([]mail.ProviderLabel, error) {
	labels := make(map[string]mail.ProviderLabel, len(roles))
	for _, role := range roles {
		var label mail.ProviderLabel
		switch role {
		case provider.SpecialUseNone:
			continue
		case provider.SpecialUseInbox:
			label = mail.ProviderLabel{ID: "INBOX", DisplayName: "Inbox"}
		case provider.SpecialUseSent:
			label = mail.ProviderLabel{ID: "SENT", DisplayName: "Sent"}
		case provider.SpecialUseDrafts:
			label = mail.ProviderLabel{ID: "DRAFTS", DisplayName: "Drafts"}
		case provider.SpecialUseTrash:
			label = mail.ProviderLabel{ID: "TRASH", DisplayName: "Trash"}
		case provider.SpecialUseJunk:
			label = mail.ProviderLabel{ID: "JUNK", DisplayName: "Junk"}
		case provider.SpecialUseArchive:
			label = mail.ProviderLabel{ID: "ARCHIVE", DisplayName: "Archive"}
		case provider.SpecialUseAll:
			label = mail.ProviderLabel{ID: "ALL", DisplayName: "All"}
		default:
			return nil, mail.ErrConflict
		}
		if err := label.Validate(); err != nil {
			return nil, mail.ErrConflict
		}
		labels[label.ID] = label
	}
	result := make([]mail.ProviderLabel, 0, len(labels))
	for _, label := range labels {
		result = append(result, label)
	}
	sort.Slice(result, func(left, right int) bool { return result[left].ID < result[right].ID })
	return result, nil
}

func sameClientProjectionScope(left, right []ClientProjectionScope) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index].LogicalMailbox != right[index].LogicalMailbox || left[index].ProviderMailboxID != right[index].ProviderMailboxID || left[index].ProviderEpoch != right[index].ProviderEpoch {
			return false
		}
	}
	return true
}

const clientProjectionSnapshotFirstSQL = `WITH active AS (
	SELECT logical_mailbox,provider_mailbox_id,epoch FROM node_provider_mailboxes WHERE account_id=$1 AND active
		AND (cardinality($3::bytea[])=0 OR logical_mailbox=ANY($3::bytea[]))
)
SELECT message.id FROM node_messages AS message
WHERE message.account_id=$1
	AND EXISTS (SELECT 1 FROM node_memberships AS membership JOIN active ON active.logical_mailbox=membership.logical_mailbox AND active.provider_mailbox_id=membership.provider_mailbox_id AND active.epoch=membership.epoch WHERE membership.account_id=message.account_id AND membership.message_id=message.id)
	AND NOT EXISTS (SELECT 1 FROM node_tombstones AS tombstone WHERE tombstone.account_id=message.account_id AND tombstone.message_id=message.id AND tombstone.provider_confirmed)
ORDER BY message.received_at DESC,message.id ASC LIMIT $2`

const clientProjectionSnapshotAfterSQL = `WITH active AS (
	SELECT logical_mailbox,provider_mailbox_id,epoch FROM node_provider_mailboxes WHERE account_id=$1 AND active
		AND (cardinality($5::bytea[])=0 OR logical_mailbox=ANY($5::bytea[]))
)
SELECT message.id FROM node_messages AS message
WHERE message.account_id=$1 AND (message.received_at<$2 OR (message.received_at=$2 AND message.id>$3))
	AND EXISTS (SELECT 1 FROM node_memberships AS membership JOIN active ON active.logical_mailbox=membership.logical_mailbox AND active.provider_mailbox_id=membership.provider_mailbox_id AND active.epoch=membership.epoch WHERE membership.account_id=message.account_id AND membership.message_id=message.id)
	AND NOT EXISTS (SELECT 1 FROM node_tombstones AS tombstone WHERE tombstone.account_id=message.account_id AND tombstone.message_id=message.id AND tombstone.provider_confirmed)
ORDER BY message.received_at DESC,message.id ASC LIMIT $4`

const clientProjectionDeltasSQL = `SELECT revision,ordinal,logical_mailbox,provider_mailbox_id,provider_epoch,change_kind,message_id,thread_id,flags_only
FROM node_projection_changes
WHERE account_id=$1 AND revision>$2 AND revision<=$3 AND (revision>$4 OR (revision=$4 AND ordinal>$5)) AND NOT baseline_suppressed
	AND (cardinality($7::bytea[])=0 OR logical_mailbox=ANY($7::bytea[]))
	AND NOT (logical_mailbox=ANY($8::bytea[]))
ORDER BY revision,ordinal LIMIT $6`

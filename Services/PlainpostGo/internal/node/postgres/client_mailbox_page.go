package postgres

import (
	"context"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// ClientProjectionMailboxPageRequest pages one provider mailbox (POST /v1/mail/mailbox-page): the messages with an
// active membership in it, in the snapshot's order (received time newest first, then message ID).
type ClientProjectionMailboxPageRequest struct {
	LogicalMailbox identity.LogicalMailboxID
	// MailboxPath is the provider mailbox ID, as mirror coordinates and unread counts name it; INBOX in any case names
	// the account's Inbox however the provider spells it (mailboxPageScope).
	MailboxPath string
	Limit       int
	// Before starts the page strictly below a device's edge, compared at the wire's whole second (the wire carries
	// receivedAt to the second): a message of an earlier second, or of the edge's second with a greater message ID.
	Before *ClientProjectionSnapshotBoundary
	// After continues exactly after a message this route served (its stored received time). At most one of Before
	// and After is set.
	After *ClientProjectionSnapshotBoundary
}

// ClientProjectionMailboxPage reads one page of a provider mailbox in one read-only repeatable-read snapshot. The
// page's Scope is the mailbox's one active, baseline-complete view (its epoch and the account's incarnation), or
// empty when the account has no such mailbox the projection serves: then the page is empty too. A logical mailbox
// that is not the account's is mail.ErrNotFound; an account whose first import is incomplete, or a mailbox whose own
// baseline is, is ErrProjectionUnavailable.
//
// The read starts from the mailbox's memberships, not from the account's messages by date (clientProjectionMailboxPageSQL),
// so a sparse folder costs its own size, not the account's.
func (r *Repository) ClientProjectionMailboxPage(ctx context.Context, account identity.AccountID, request ClientProjectionMailboxPageRequest) (ClientProjectionSnapshotPage, error) {
	if r == nil || r.pool == nil || account.IsZero() || request.LogicalMailbox == (identity.LogicalMailboxID{}) || request.MailboxPath == "" ||
		request.Limit < 1 || request.Limit > clientProjectionQueryLimit || request.Before != nil && request.After != nil ||
		!validProjectionBoundary(request.Before) || !validProjectionBoundary(request.After) {
		return ClientProjectionSnapshotPage{}, mail.ErrConflict
	}
	logicalFilter := [][]byte{request.LogicalMailbox.Bytes()}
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
	page := ClientProjectionSnapshotPage{Head: head, RestoreGeneration: restoreGeneration}
	mailbox := mailboxPageScope(scope, request.MailboxPath)
	if mailbox == nil {
		// Not served: no such active mailbox (unknown, removed, retired, or one the provider kind leaves out) is an
		// empty page, the truth about what the Node holds there. One still importing is not empty yet.
		var importing bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM node_provider_mailboxes WHERE account_id=$1 AND logical_mailbox=$2
			AND (provider_mailbox_id=$3 OR (upper($3)='INBOX' AND upper(provider_mailbox_id)='INBOX')) AND active AND baseline_state<>'complete')`,
			account.String(), request.LogicalMailbox.Bytes(), request.MailboxPath).Scan(&importing); err != nil {
			return ClientProjectionSnapshotPage{}, normalizeNodeError(err)
		}
		if importing {
			return ClientProjectionSnapshotPage{}, ErrProjectionUnavailable
		}
		return page, tx.Commit(ctx)
	}
	page.Scope = []ClientProjectionScope{*mailbox}
	path := mailbox.ProviderMailboxID
	var rows pgx.Rows
	switch {
	case request.After != nil:
		rows, err = tx.Query(ctx, clientProjectionMailboxPageAfterSQL, account.String(), request.LogicalMailbox.Bytes(), path, mailbox.ProviderEpoch, request.Limit, request.After.ReceivedAt.UTC(), string(request.After.MessageID))
	case request.Before != nil:
		rows, err = tx.Query(ctx, clientProjectionMailboxPageBeforeSQL, account.String(), request.LogicalMailbox.Bytes(), path, mailbox.ProviderEpoch, request.Limit, request.Before.ReceivedAt.UTC().Truncate(time.Second), string(request.Before.MessageID))
	default:
		rows, err = tx.Query(ctx, clientProjectionMailboxPageFirstSQL, account.String(), request.LogicalMailbox.Bytes(), path, mailbox.ProviderEpoch, request.Limit)
	}
	if err != nil {
		return ClientProjectionSnapshotPage{}, normalizeNodeError(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[mail.MessageID])
	if err != nil {
		return ClientProjectionSnapshotPage{}, normalizeNodeError(err)
	}
	if page.Messages, err = r.readClientProjectionMessages(ctx, tx, account, ids); err != nil {
		return ClientProjectionSnapshotPage{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ClientProjectionSnapshotPage{}, normalizeNodeError(err)
	}
	return page, nil
}

// mailboxPageScope is the served mailbox a page request names: the one with exactly its path, else, for INBOX in any
// case, the account's Inbox however the provider spells it (RFC 3501 §5.1: INBOX is case-insensitive); nil when the
// account has none.
func mailboxPageScope(scope []ClientProjectionScope, path string) *ClientProjectionScope {
	var inbox *ClientProjectionScope
	for index := range scope {
		switch candidate := scope[index].ProviderMailboxID; {
		case candidate == path:
			return &scope[index]
		case inbox == nil && strings.EqualFold(path, "INBOX") && strings.EqualFold(candidate, "INBOX"):
			inbox = &scope[index]
		}
	}
	return inbox
}

func validProjectionBoundary(boundary *ClientProjectionSnapshotBoundary) bool {
	return boundary == nil || boundary.MessageID.Validate() == nil && !boundary.ReceivedAt.IsZero()
}

// clientProjectionMailboxPageSQL is the page's query with its position bound in place of %BOUND%. It reads the
// mailbox's memberships at its active epoch first ($2 logical mailbox, $3 provider mailbox ID, $4 epoch: a range of
// node_memberships' primary key), each message once however many times the provider lists it, then those messages
// by primary key, and sorts them: a page costs the folder's size, never a walk of the account's messages by date
// (TestLiveMailboxPageReadsTheFoldersMembershipsFirst). Provider-confirmed tombstones are left out, as in the
// account snapshot.
const clientProjectionMailboxPageSQL = `WITH box AS MATERIALIZED (
	SELECT DISTINCT membership.message_id FROM node_memberships AS membership
	WHERE membership.account_id=$1 AND membership.logical_mailbox=$2 AND membership.provider_mailbox_id=$3 AND membership.epoch=$4
)
SELECT message.id FROM box JOIN node_messages AS message ON message.account_id=$1 AND message.id=box.message_id
WHERE %BOUND%
	NOT EXISTS (SELECT 1 FROM node_tombstones AS tombstone WHERE tombstone.account_id=message.account_id AND tombstone.message_id=message.id AND tombstone.provider_confirmed)
ORDER BY message.received_at DESC,message.id ASC LIMIT $5`

var (
	clientProjectionMailboxPageFirstSQL  = mailboxPageSQL("")
	clientProjectionMailboxPageBeforeSQL = mailboxPageSQL(projectionPageBound(projectionBeforeBoundSQL, "$6", "$7"))
	clientProjectionMailboxPageAfterSQL  = mailboxPageSQL(projectionPageBound(projectionAfterBoundSQL, "$6", "$7"))
)

const (
	// projectionBeforeBoundSQL is "below a device's edge": %AT% is the edge's whole second, %ID% its message ID. A
	// message of an earlier second, or of the edge's second with a greater ID, is below it.
	projectionBeforeBoundSQL = "(message.received_at<%AT% OR (message.received_at<%AT%+interval '1 second' AND message.id>%ID%)) AND"
	// projectionAfterBoundSQL is "after a served message": %AT% and %ID% are its stored received time and ID.
	projectionAfterBoundSQL = "(message.received_at<%AT% OR (message.received_at=%AT% AND message.id>%ID%)) AND"
)

// projectionPageBound is a position predicate with its parameters named.
func projectionPageBound(predicate, at, id string) string {
	return strings.ReplaceAll(strings.ReplaceAll(predicate, "%AT%", at), "%ID%", id)
}

func mailboxPageSQL(bound string) string {
	return strings.Replace(clientProjectionMailboxPageSQL, "%BOUND%", bound, 1)
}

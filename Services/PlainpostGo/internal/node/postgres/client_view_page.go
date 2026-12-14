package postgres

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// ClientProjectionViewFilterKind names which of an account's messages a view page lists (POST /v1/mail/view-page).
type ClientProjectionViewFilterKind string

const (
	// ClientProjectionViewFlagged: a message with an active membership whose flags hold flagged.
	ClientProjectionViewFlagged ClientProjectionViewFilterKind = "flagged"
	// ClientProjectionViewUnseen: a message with an active membership in MailboxPath that is neither seen nor deleted.
	ClientProjectionViewUnseen ClientProjectionViewFilterKind = "unseen"
	// ClientProjectionViewThread: a message whose Message-ID, an In-Reply-To or a References entry, normalized, is one
	// of Roots.
	ClientProjectionViewThread ClientProjectionViewFilterKind = "thread"
)

// MaxClientProjectionViewRoots is the most roots one thread filter names.
const MaxClientProjectionViewRoots = 256

// ClientProjectionViewFilter is a view page's filter. MailboxPath is set exactly for unseen (INBOX in any case names
// the account's Inbox however the provider spells it, as on the mailbox page), Roots exactly for thread: 1 to
// MaxClientProjectionViewRoots Message-IDs, each trimmed of ASCII spaces and tabs, without enclosing angle brackets
// and ASCII lowercased (the request codec checks that).
type ClientProjectionViewFilter struct {
	Kind        ClientProjectionViewFilterKind
	MailboxPath string
	Roots       []string
}

// ClientProjectionViewPageRequest pages the messages of one provider account that match Filter, in the snapshot's
// order (received time newest first, then message ID). Before and After are the mailbox page's.
type ClientProjectionViewPageRequest struct {
	LogicalMailbox identity.LogicalMailboxID
	Filter         ClientProjectionViewFilter
	Limit          int
	Before         *ClientProjectionSnapshotBoundary
	After          *ClientProjectionSnapshotBoundary
}

func (filter ClientProjectionViewFilter) valid() bool {
	switch filter.Kind {
	case ClientProjectionViewFlagged:
		return filter.MailboxPath == "" && filter.Roots == nil
	case ClientProjectionViewUnseen:
		return filter.MailboxPath != "" && filter.Roots == nil
	case ClientProjectionViewThread:
		return filter.MailboxPath == "" && len(filter.Roots) > 0 && len(filter.Roots) <= MaxClientProjectionViewRoots && !slices.Contains(filter.Roots, "")
	}
	return false
}

// ClientProjectionViewPage reads one page of a view in one read-only repeatable-read snapshot: the account's messages
// with an active membership (one in a provider mailbox the projection serves, at its current epoch) that match the
// filter, each once, without provider-confirmed tombstones. The page's Scope is the account's served mailboxes (the
// account snapshot's scope), whatever the filter. A logical mailbox that is not the account's is mail.ErrNotFound; an
// account whose first import is incomplete is ErrProjectionUnavailable. For unseen, a mailbox the account doesn't
// serve is an empty page, and one whose own baseline is still importing is ErrProjectionUnavailable.
//
// Flagged and unseen read the matching memberships first (clientProjectionViewMembershipSQL), so a page costs the
// account's memberships (flagged) or the folder's unread ones (unseen), never a walk of the account's messages by
// date. Thread has no index to start from (Message-IDs are stored as the provider wrote them): it reads every message
// of the account below the position and keeps the matching ones (clientProjectionViewThreadSQL).
func (r *Repository) ClientProjectionViewPage(ctx context.Context, account identity.AccountID, request ClientProjectionViewPageRequest) (ClientProjectionSnapshotPage, error) {
	if r == nil || r.pool == nil || account.IsZero() || request.LogicalMailbox == (identity.LogicalMailboxID{}) || !request.Filter.valid() ||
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
	page := ClientProjectionSnapshotPage{Head: head, Scope: append([]ClientProjectionScope(nil), scope...), RestoreGeneration: restoreGeneration}
	paths, epochs := make([]string, 0, len(scope)), make([]uint64, 0, len(scope))
	for _, item := range scope {
		paths, epochs = append(paths, item.ProviderMailboxID), append(epochs, item.ProviderEpoch)
	}
	arguments := []any{account.String(), request.LogicalMailbox.Bytes(), paths, epochs, request.Limit}
	var queries *viewPageQueries
	switch request.Filter.Kind {
	case ClientProjectionViewFlagged:
		queries = &clientProjectionViewFlaggedSQL
	case ClientProjectionViewUnseen:
		mailbox := mailboxPageScope(scope, request.Filter.MailboxPath)
		if mailbox == nil {
			// As the mailbox page: a mailbox the account doesn't serve is an empty page, one still importing is not
			// empty yet.
			var importing bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM node_provider_mailboxes WHERE account_id=$1 AND logical_mailbox=$2
				AND (provider_mailbox_id=$3 OR (upper($3)='INBOX' AND upper(provider_mailbox_id)='INBOX')) AND active AND baseline_state<>'complete')`,
				account.String(), request.LogicalMailbox.Bytes(), request.Filter.MailboxPath).Scan(&importing); err != nil {
				return ClientProjectionSnapshotPage{}, normalizeNodeError(err)
			}
			if importing {
				return ClientProjectionSnapshotPage{}, ErrProjectionUnavailable
			}
			return page, tx.Commit(ctx)
		}
		arguments[2], arguments[3] = []string{mailbox.ProviderMailboxID}, []uint64{mailbox.ProviderEpoch}
		queries = &clientProjectionViewUnseenSQL
	case ClientProjectionViewThread:
		queries = &clientProjectionViewThreadSQL
	}
	if len(scope) == 0 {
		return page, tx.Commit(ctx)
	}
	if request.Filter.Kind == ClientProjectionViewThread {
		arguments = append(arguments, request.Filter.Roots, viewRootKeys(request.Filter.Roots))
		// The planner prices each message's reference lists far above their cost (a set-returning function is
		// 100 rows to it), so a whole-account walk crosses the JIT thresholds, and compiling took about 0.9 s of a
		// 0.1 s read (TestViewPageTiming). This transaction only reads the page.
		if _, err := tx.Exec(ctx, "SET LOCAL jit = off"); err != nil {
			return ClientProjectionSnapshotPage{}, normalizeNodeError(err)
		}
	}
	statement := queries.first
	switch {
	case request.After != nil:
		statement, arguments = queries.after, append(arguments, request.After.ReceivedAt.UTC(), string(request.After.MessageID))
	case request.Before != nil:
		statement, arguments = queries.before, append(arguments, request.Before.ReceivedAt.UTC().Truncate(time.Second), string(request.Before.MessageID))
	}
	rows, err := tx.Query(ctx, statement, arguments...)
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

// viewPageQueries are one filter's statements: the first page, below a device's edge, after a served message.
type viewPageQueries struct{ first, before, after string }

// Every view statement binds $1 the account, $2 the logical mailbox, $3 and $4 the served provider mailboxes' IDs
// and epochs (pairwise) and $5 the limit; thread binds $6 its roots and $7 their keys. The position follows them
// (at, id), in %BOUND%: the mailbox page's predicates (projectionPageBound).
func newViewPageQueries(template, at, id string) viewPageQueries {
	bound := func(predicate string) string { return strings.Replace(template, "%BOUND%", predicate, 1) }
	return viewPageQueries{first: bound(""), before: bound(projectionPageBound(projectionBeforeBoundSQL, at, id)), after: bound(projectionPageBound(projectionAfterBoundSQL, at, id))}
}

// clientProjectionViewMembershipSQL reads the matching memberships of the served mailboxes first (%MEMBERSHIP% is the
// filter's predicate on them; each mailbox is a range of node_memberships' primary key, or of node_memberships_unread
// for unseen), each message once, then those messages by primary key, and sorts them: a page costs the matching
// memberships' mailboxes, never a walk of the account's messages by date (TestLiveViewPageReadsMembershipsFirst).
const clientProjectionViewMembershipSQL = `WITH box AS MATERIALIZED (
	SELECT DISTINCT membership.message_id FROM unnest($3::text[],$4::bigint[]) AS active(provider_mailbox_id,epoch)
	JOIN node_memberships AS membership ON membership.account_id=$1 AND membership.logical_mailbox=$2
		AND membership.provider_mailbox_id=active.provider_mailbox_id AND membership.epoch=active.epoch
	WHERE %MEMBERSHIP%
)
SELECT message.id FROM box JOIN node_messages AS message ON message.account_id=$1 AND message.id=box.message_id
WHERE %BOUND%
	NOT EXISTS (SELECT 1 FROM node_tombstones AS tombstone WHERE tombstone.account_id=message.account_id AND tombstone.message_id=message.id AND tombstone.provider_confirmed)
ORDER BY message.received_at DESC,message.id ASC LIMIT $5`

// clientProjectionViewThreadSQL reads every message of the account below the position and keeps those whose
// Message-ID, In-Reply-To or References entry is a root, and only then the served ones without a tombstone. Matching
// tries each stored ID's cheap key first (viewRootKeySQL, $7) and normalizes only the IDs whose key is a root's
// (viewRootSQL, $6); the match is materialized so the membership and tombstone probes run for matching messages alone:
// about 50 ms for 30,000 messages (TestViewPageTiming).
var clientProjectionViewThreadSQL = newViewPageQueries(`WITH matched AS MATERIALIZED (
	SELECT message.id,message.received_at FROM node_messages AS message
	WHERE message.account_id=$1 AND %BOUND%
		(`+viewRootMatchSQL("message.rfc_message_id")+`
		OR EXISTS (SELECT 1 FROM jsonb_array_elements_text(message.in_reply_to) AS reference(id) WHERE `+viewRootMatchSQL("reference.id")+`)
		OR EXISTS (SELECT 1 FROM jsonb_array_elements_text(message.message_references) AS reference(id) WHERE `+viewRootMatchSQL("reference.id")+`))
)
SELECT matched.id FROM matched
WHERE EXISTS (SELECT 1 FROM node_memberships AS membership JOIN unnest($3::text[],$4::bigint[]) AS active(provider_mailbox_id,epoch)
		ON membership.provider_mailbox_id=active.provider_mailbox_id AND membership.epoch=active.epoch
		WHERE membership.account_id=$1 AND membership.message_id=matched.id AND membership.logical_mailbox=$2)
	AND NOT EXISTS (SELECT 1 FROM node_tombstones AS tombstone WHERE tombstone.account_id=$1 AND tombstone.message_id=matched.id AND tombstone.provider_confirmed)
ORDER BY matched.received_at DESC,matched.id ASC LIMIT $5`, "$8", "$9")

var (
	clientProjectionViewFlaggedSQL = newViewPageQueries(strings.Replace(clientProjectionViewMembershipSQL, "%MEMBERSHIP%", `COALESCE(membership.flags, '[]'::jsonb) ? '`+string(mail.FlagFlagged)+`'`, 1), "$6", "$7")
	// The unread-count predicate, written as node_memberships_unread's, so the folder's unread memberships alone are read.
	clientProjectionViewUnseenSQL = newViewPageQueries(strings.Replace(clientProjectionViewMembershipSQL, "%MEMBERSHIP%", unreadMembershipSQL, 1), "$6", "$7")
)

// viewRootMatchSQL is "value, normalized, is a root": its key first, which is cheap, then the exact form.
func viewRootMatchSQL(value string) string {
	return `(` + viewRootKeySQL(value) + `=ANY($7::text[]) AND ` + viewRootSQL(value) + `=ANY($6::text[]))`
}

// viewRootKeySQL is value without every space, tab and angle bracket at its ends, ASCII lowercased: a key that every
// value normalizing to a root shares with that root (viewRootKeys), so it can rule a value out before viewRootSQL.
func viewRootKeySQL(value string) string {
	return asciiLowerSQL(`btrim(` + value + `,' <>'||chr(9))`)
}

// viewRootKeys are the roots' keys (viewRootKeySQL): a value normalizes to a root only by dropping spaces, tabs and
// angle brackets at its ends and ASCII lowercasing, so it has that root's key.
func viewRootKeys(roots []string) []string {
	keys := make([]string, 0, len(roots))
	for _, root := range roots {
		key := []byte(strings.Trim(root, " <>\t"))
		for index, character := range key {
			if character >= 'A' && character <= 'Z' {
				key[index] = character + ('a' - 'A')
			}
		}
		keys = append(keys, string(key))
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}

// viewRootSQL is value (a stored Message-ID or reference) as a thread filter's roots are spelled: trimmed of ASCII
// spaces and tabs, without every enclosing pair of angle brackets, ASCII lowercased (the request codec's
// NormalizedViewRoot; view-page-v1 "thread-roots-normalized"). The usual <id> and a bare id take one expression;
// anything else (a space or a bracket at an end not of that shape) strips its pairs one at a time.
func viewRootSQL(value string) string {
	return `(CASE WHEN ` + value + ` ~ '^<[^<> \t]*>$' THEN ` + asciiLowerSQL("substr("+value+",2,length("+value+")-2)") + `
		WHEN ` + value + ` !~ '^[<> \t]|[<> \t]$' THEN ` + asciiLowerSQL(value) + `
		ELSE ` + asciiLowerSQL(`(WITH RECURSIVE strip(id) AS (SELECT btrim(`+value+`, ' '||chr(9))
			UNION ALL SELECT btrim(substr(id,2,length(id)-2), ' '||chr(9)) FROM strip WHERE length(id)>=2 AND left(id,1)='<' AND right(id,1)='>')
			SELECT id FROM strip ORDER BY length(id) LIMIT 1)`) + ` END)`
}

// asciiLowerSQL lowercases ASCII letters only: lower() under the C collation folds nothing else, whatever the
// database's own collation (which might fold others, or fold I as Turkish does).
func asciiLowerSQL(value string) string {
	return `lower((` + value + `) COLLATE "C")`
}

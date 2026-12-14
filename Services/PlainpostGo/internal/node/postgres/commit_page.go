package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// commitBatchStatements is how many queued statements a page commit sends at once: enough that a page is a few
// round trips, few enough that a page of large bodies is not one message to the server.
const commitBatchStatements = 256

// commitPage is what a provider page's commit reads of the rows it is about to write, once for the page (NA-7).
type commitPage struct {
	// tombstoned: one of the page's messages has a tombstone; the page is refused.
	tombstoned bool
	// threads is the thread each of the page's messages is in now; a message that is not there has no row yet.
	// Those rows are locked for the commit.
	threads map[string]string
	// attachments marks the messages (the page's, and the ones its memberships name) that have attachment rows.
	attachments map[string]bool
	// members is the message each of the page's raw IDs is mapped to now. Those rows are locked for the commit.
	members map[string]string
	// scopes is the search scope of the messages the page's memberships name without writing them.
	scopes map[string]int16
}

// loadCommitPage reads commitPage for delta. Rows are locked in key order, one statement per table.
func loadCommitPage(ctx context.Context, tx pgx.Tx, account identity.AccountID, delta mail.ProviderDelta, written map[mail.MessageID]struct{}) (commitPage, error) {
	page := commitPage{threads: map[string]string{}, attachments: map[string]bool{}, members: map[string]string{}, scopes: map[string]int16{}}
	messageIDs := make([]string, 0, len(delta.Messages))
	for _, message := range delta.Messages {
		messageIDs = append(messageIDs, string(message.ID))
	}
	rawIDs := make([]string, 0, len(delta.Memberships))
	// named are the messages of the page's memberships; unwritten the ones among them the page does not write.
	named := append([]string(nil), messageIDs...)
	var unwritten []string
	for _, membership := range delta.Memberships {
		rawIDs = append(rawIDs, membership.RawID)
		if _, ok := written[membership.MessageID]; !ok {
			named = append(named, string(membership.MessageID))
			unwritten = append(unwritten, string(membership.MessageID))
		}
	}
	pairs := func(query string, into func(key, value string), args ...any) error {
		rows, err := tx.Query(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var key, value string
			if err := rows.Scan(&key, &value); err != nil {
				return err
			}
			into(key, value)
		}
		return rows.Err()
	}
	if len(messageIDs) != 0 {
		if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM node_tombstones WHERE account_id=$1 AND message_id=ANY($2))", account.String(), messageIDs).Scan(&page.tombstoned); err != nil {
			return commitPage{}, err
		}
		if page.tombstoned {
			return page, nil
		}
		if err := pairs("SELECT id,thread_id FROM node_messages WHERE account_id=$1 AND id=ANY($2) ORDER BY id FOR UPDATE",
			func(id, thread string) { page.threads[id] = thread }, account.String(), messageIDs); err != nil {
			return commitPage{}, err
		}
	}
	if len(named) != 0 {
		if err := pairs("SELECT DISTINCT message_id,'' FROM node_attachments WHERE account_id=$1 AND message_id=ANY($2)",
			func(id, _ string) { page.attachments[id] = true }, account.String(), named); err != nil {
			return commitPage{}, err
		}
	}
	if len(rawIDs) != 0 {
		if err := pairs(`SELECT raw_id,message_id FROM node_memberships
			WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3 AND epoch=$4 AND raw_id=ANY($5)
			ORDER BY raw_id FOR UPDATE`,
			func(rawID, message string) { page.members[rawID] = message },
			account.String(), delta.LogicalMailbox.Bytes(), delta.Provider.ID, delta.Provider.Epoch, rawIDs); err != nil {
			return commitPage{}, err
		}
	}
	if len(unwritten) != 0 {
		rows, err := tx.Query(ctx, "SELECT id,search_scope FROM node_messages WHERE account_id=$1 AND id=ANY($2)", account.String(), unwritten)
		if err != nil {
			return commitPage{}, err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			var scope int16
			if err := rows.Scan(&id, &scope); err != nil {
				return commitPage{}, err
			}
			page.scopes[id] = scope
		}
		if err := rows.Err(); err != nil {
			return commitPage{}, err
		}
	}
	return page, nil
}

// sendCommitBatch sends the queued statements in one round trip and returns the first failure. A statement that
// fails aborts the transaction, as it did when each was sent alone.
func sendCommitBatch(ctx context.Context, tx pgx.Tx, batch *pgx.Batch) error {
	if batch.Len() == 0 {
		return nil
	}
	results := tx.SendBatch(ctx, batch)
	for range batch.Len() {
		if _, err := results.Exec(); err != nil {
			_ = results.Close()
			return err
		}
	}
	return results.Close()
}

// queryCommitBatch sends the queued statements in one round trip and hands each one's answer to row, in the order
// they were queued.
func queryCommitBatch(ctx context.Context, tx pgx.Tx, batch *pgx.Batch, row func(pgx.Row) error) error {
	if batch.Len() == 0 {
		return nil
	}
	results := tx.SendBatch(ctx, batch)
	for range batch.Len() {
		if err := row(results.QueryRow()); err != nil {
			_ = results.Close()
			return err
		}
	}
	return results.Close()
}

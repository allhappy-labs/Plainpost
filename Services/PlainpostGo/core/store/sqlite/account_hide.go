package sqlite

// Reads leave a purging account's mail out (ST-10, account_purge.go). A purge's hide step records the account in
// core_account_purges; from that commit until its last batch every read of mail rows filters them with one of the
// terms below, written into the statement where it reads the row. The terms are plain SQL: with no purge pending
// (always, but for the seconds one runs) the subquery is empty and costs a lookup in an empty table.
//
// The guards: TestEveryMailReadHidesPurgingAccounts (hide_lint_test.go) reads the package's statements and fails one
// that reads a mail table with no term and isn't on its writer-internal list; TestReadsHidePurgingAccounts runs the
// reads with a purge pending and fails a traced statement that names a mail table without the term.

// purgingAccountsSQL lists the accounts whose purge is pending.
const purgingAccountsSQL = `SELECT account_id FROM core_account_purges`

// hideTermMarker is in every term below: the runtime guard looks for it in a traced statement.
const hideTermMarker = "core_account_purges"

// hideColumn is alias.name, or name with no alias.
func hideColumn(alias, name string) string {
	if alias == "" {
		return name
	}
	return alias + "." + name
}

// visible is true of a row (of table alias, "" for none) with an account_id column whose account isn't being
// purged. A read that shows soft-deleted rows (a message read by its ID), and the tables with no is_deleted
// (threads, mailbox_messages), use it.
func visible(alias string) string {
	account := hideColumn(alias, "account_id")
	return "(" + account + " IS NULL OR " + account + " NOT IN (" + purgingAccountsSQL + "))"
}

// liveRow is true of a live row (messages, mail_search_documents: is_deleted = 0) whose account isn't being purged.
// The is_deleted term stays a conjunct of its own, so the partial indexes on is_deleted = 0 still serve.
func liveRow(alias string) string {
	return hideColumn(alias, "is_deleted") + " = 0 AND " + visible(alias)
}

// visibleMessage is true when the message whose ID is in column (a child row's message_id: bodies, attachments,
// search rows read without their message) isn't a purging account's.
func visibleMessage(column string) string {
	return "NOT EXISTS (SELECT 1 FROM messages hidden_message WHERE hidden_message.id = " + column +
		" AND hidden_message.account_id IN (" + purgingAccountsSQL + "))"
}

// planProbe opens a statement that counts or probes rows only to choose a read's plan (sparse or dense, memberships
// or not): it shows no row, so it reads every account's. The guards pass a statement that carries it.
const planProbe = "/* plan probe */ "

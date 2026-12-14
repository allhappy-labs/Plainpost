package sqlite

// Table classes. Every table the mail store creates declares what a schema bump (SchemaVersion) may do to it, here
// and nowhere else (AR-7; calendarsqlite's cache and durable groups are the model):
//
//   - TableCache: the provider, the Node or the app can give it back (messages and their memberships, bodies,
//     attachments, search, sync state, the Node mirror, the change log). A bump wipes and resyncs it.
//   - TableDurable: it holds what exists nowhere else (a draft, the outbox, a queued change, a label, a rule, a
//     snooze, a comment or an assignment someone made). A bump carries its rows over by column name (carryover.go)
//     and it only ever changes additively: a column with a default, an index, a trigger, a new table; never a drop,
//     a rename or a narrower CHECK, because a row the new schema refuses fails the whole carry-over.
//
// A new table is added to tableClasses with its class. A durable one is also added to carryOverTables (the copy
// order, parents first); TestEveryTableHasAClass and TestDurableTablesAreCarriedOver fail until it is.

// TableClass says what a schema bump does to a table.
type TableClass int

const (
	// TableCache: wiped and resynced on a schema bump.
	TableCache TableClass = iota + 1
	// TableDurable: carried over on a schema bump; changed only additively.
	TableDurable
)

func (c TableClass) String() string {
	switch c {
	case TableCache:
		return "cache"
	case TableDurable:
		return "durable"
	}
	return "unclassified"
}

// tableClasses classifies every table schemaSQL creates. The durable ones are the carryOverTables, as before the
// registry existed; core_store_meta is a cache, but the "client.carried." keys in it are kept (carriedMetaPrefix).
var tableClasses = map[string]TableClass{
	// Core mail: re-synced from the provider or Node.
	"account_sync_readiness": TableCache, "mailbox_sync_state": TableCache, "mailboxes": TableCache,
	"threads": TableCache, "messages": TableCache, "message_bodies": TableCache, "mailbox_messages": TableCache,
	"incoming_message_attachments": TableCache,
	// Core mail: what the user chose or started.
	"account_mail_sources": TableDurable, "sync_preferences": TableDurable, "mailbox_sync_preferences": TableDurable,
	"mail_labels": TableDurable, "message_label_assignments": TableDurable, "message_label_exclusions": TableDurable,
	"message_seen_intents": TableDurable, "mail_queued_changes": TableDurable, "mail_confirmed_changes": TableDurable,
	"auto_done_log": TableDurable,

	// The search projection: rebuilt from the messages.
	"mail_search_documents": TableCache, "mail_search_fts": TableCache, "mail_search_html_backfill": TableCache,
	"mail_search_maintenance": TableCache, "mail_search_state": TableCache,

	// The Node mirror: rebuilt from the Node.
	"node_mirror_account_bootstrap": TableCache, "node_mirror_attachment_links": TableCache,
	"node_mirror_cursors": TableCache, "node_mirror_membership_links": TableCache,
	"node_mirror_message_links": TableCache, "node_mirror_pass_state": TableCache,
	"node_mirror_unread_counts": TableCache,

	// The intent journal, outbox and drafts: not recoverable.
	"mail_intent_journal": TableDurable, "mail_intent_batch_operations": TableDurable,
	"node_bulk_hidden": TableDurable, "node_bulk_jobs": TableDurable, "node_send_intents": TableDurable,
	"mail_intent_bulk_jobs": TableDurable, "mail_intent_bulk_members": TableDurable,
	"drafts": TableDurable, "direct_send_intents": TableDurable, "send_requests": TableDurable,
	"mail_rule_message_actions": TableDurable, "mail_rule_run_items": TableDurable, "core_mail_rule_runs": TableDurable,

	// The core's own tables.
	"core_store_meta": TableCache, "core_changes": TableCache, "core_sync_cursors": TableCache,
	"node_client_status": TableCache,
	"core_mutations":     TableDurable, "core_server_drafts": TableDurable,
	// The definitions.
	"core_mail_rules": TableDurable, "core_mail_rule_status": TableDurable, "core_inbox_splits": TableDurable,
	"core_sender_split_overrides": TableDurable, "core_reminder_returns": TableDurable,
	"core_reminder_return_messages": TableDurable, "core_inbox_notification_policies": TableDurable,
	"core_definitions_import": TableDurable,
	// The user-record sync.
	"core_user_record_outbox": TableDurable, "core_user_record_remote": TableDurable,
	"core_user_record_repull": TableDurable, "core_user_record_sync_state": TableDurable,
	"core_user_record_kinds": TableDurable, "core_user_record_inbox": TableDurable,
	"core_reminder_removed_mailboxes": TableDurable,
	// Jobs, snoozes and the carried-orphan record.
	"core_jobs":           TableDurable,
	"core_direct_snoozes": TableDurable, "core_direct_snoozed_messages": TableDurable,
	"core_carried_messages": TableDurable, "core_carried_copies": TableDurable,
	// The undo stack (schema 19, client-runtime design §2.5): an open entry undoes a change the user made.
	"undo_entries": TableDurable,
	// PerformAction's keys and spent confirmation tokens (schema 22, agent-actions slice 5).
	"action_requests": TableDurable, "action_tokens": TableDurable,
	// Conversation objects (schema 23, conversation-state design §5.1): the Direct-local ones and the unsent writes are
	// held nowhere else; the Node's are re-pulled from cursor 0.
	"core_conversation_state": TableDurable, "core_conversation_object_outbox": TableDurable,
	"core_conversation_objects": TableCache, "core_conversation_object_sync": TableCache,
	// The local agent grants (schema 24, agent-actions slice 7): a person's approvals and each grant's last sequence.
	"agent_grants": TableDurable,
	// The approval queue (schema 26, agent-actions #71): changes held for a person's answer, and the answers.
	"action_approvals": TableDurable, "action_approval_keys": TableDurable,
	// The account registry and its deletion intents (schema 27, core-account-registry design CR-3): an account
	// exists nowhere else on the device once the app DB's accounts table goes (CR-10).
	"core_accounts": TableDurable, "core_account_deletions": TableDurable,
	// The activity log (schema 30, TF-14): who did what, kept 400 days; nothing else holds it.
	"core_activity": TableDurable,
	// Account purges (schema 34, ST-10): a pending purge and its log outlive a bump, so the purge resumes.
	"core_account_purges": TableDurable, "core_account_purge_messages": TableDurable,
}

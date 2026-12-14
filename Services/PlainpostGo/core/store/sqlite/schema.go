package sqlite

// SchemaVersion is the core file's `PRAGMA user_version`. Any change to schemaSQL bumps it; a writer that finds
// another version wipes the file and resyncs (decision 11). There is no migration code: since P4-f0 the user-content
// tables are carried over into the new version by column name (carryover.go), which is the migration a bump gets.
// 10: node_client_status (P6-fb). 11: the definition tables (P6-u2). 12: the user-record sync tables (P6-u1).
// 13: core_jobs (P6-j). 14: core_direct_snoozes, core_direct_snoozed_messages (P6-d1g). 15: core_mutations kind
// calendarMail (P7-e1, the device calendar's iMIP messages in the outbox). 16: messages.auto_submitted (CAL-7, an
// out-of-office reply wakes no local snooze). 17: node_client_status state and last_probe clockWrong (ENG-4, a device
// clock the Node refuses). 18: core_carried_messages, core_carried_copies (STO-6, the carried-orphan record: a carried
// row goes only when the server deleted its message). 19: mail_intent_journal not_before, actor and withdrawal, and
// undo_entries (client-runtime design slice A2: Direct accounts on the router, the undo window and one undo stack).
// 20: core_jobs kinds directSendLater and directFollowUp (core-account-registry design CR-11: Direct Send Later and
// follow-ups on a device that declares deviceJobs). 21: core_changes account_ids, thread_ids and overflow
// (client-runtime design slice B1: change entries name the accounts and threads they touched). 22: action_requests
// and action_tokens (agent-actions slice 5: a PerformAction key is bound to the action it ran, a card's token is spent
// by one key). 23: messages.conversation_key, the conversation-object tables, drafts' and core_server_drafts' revisions
// and the user-record scope and base revision (conversation-state design slice 5, §5.1). 24: agent_grants
// (agent-actions slice 7: the local agent grants an outside agent's signed PerformAction names). 25:
// node_client_status state and last_probe appUpdateRequired (the version handshake, issue #22: a Node that serves no
// client at this app's protocol level); message_bodies (ST-8: body_text and body_html leave messages, so list and
// count reads stop paging through bodies); the two auxiliary indexes, messages_account_unread and threads_account,
// are in the schema. 26: action_approvals (agent-actions #71: the approval queue, a change held for a person's answer).
// 27: core_accounts and core_account_deletions (the core-account-registry design CR-3: the account registry and its
// deletion intents in the core). 28: core_jobs kinds approvedDelivery and denySend (CR-4: a send request's approval
// decision is a core job, not a Swift durable job). 29: core_accounts may hold an account with no servers when it
// came through the Sync Node (CR-5: the switcher's catalog accounts are the core's rows, not the host's). 30:
// core_activity (team-foundations TF-14, #24: the core's append-only activity log, durable). 31:
// core_user_record_outbox, _remote, _repull, _inbox and core_mail_rule_status name their Node (node_id; #76: user
// records per membership, each Node client syncs only its own). 32: core_mail_rule_runs and core_user_record_outbox
// available_at (#82: Apply to Existing runs in the core, its run and its Node request's Undo hold leave the app DB).
// 33: mail_intent_bulk_jobs and mail_intent_bulk_members (#46: a Node account's batch change is one Node bulk job).
// 34: core_account_purges, core_account_purge_messages (ST-10, issue #65: an account's purge hides its mail at once
// and removes it in batches, under its recorded deletion, which resumes it after a crash). 35: auto_done_log reason
// (Auto Done in the core: done, kept or leftInbox; a carried row is done). 36: core_mutations kind sentCopyAppend (the
// durable retry of a Sent copy's APPEND that failed after the send, docs/plans/2026-12-03-sent-copy-design.md) and
// the trigger that drops its bytes once it ends.
// Each version's schemaSQL is frozen in testdata/core-schema-v<N>.sql, and the older ones are
// carried into this one by a test (schema_fixture_test.go): a bump freezes the new schema there.
//
// Every table declares its class in tables.go (cache: wiped and resynced by a bump; durable: carried over, changed only
// additively). A new table without one fails TestEveryTableHasAClass.
const SchemaVersion = 36

// The schema (Spec A phase 4 plan, decisions 2, 3 and 10).
//
// Phase 4 moves these tables of the Swift app DB (Sources/PlainpostDB) into core-mail.sqlite, with the names,
// columns, types, defaults, CHECKs, indexes and triggers of a v108 app DB (v108-mailbox-selectable). Since phase 5
// Swift reads them through the core (decision 7); only the allow-listed functions (the Node mirror and journal, the
// source fences, migrations, ImportPending and DEBUG seeding) still read through the read-only attach:
//
//   - core mail: account_mail_sources, account_sync_readiness, sync_preferences, mailbox_sync_preferences,
//     mailbox_sync_state, mailboxes, threads, messages, mailbox_messages, incoming_message_attachments, mail_labels,
//     message_label_assignments, message_label_exclusions, message_seen_intents, mail_queued_changes,
//     mail_confirmed_changes, auto_done_log (MarkAutoDone's bookkeeping, decision 17)
//   - search projection: mail_search_documents, mail_search_fts (FTS5, external content, with its triggers),
//     mail_search_html_backfill, mail_search_maintenance, mail_search_state
//   - Node mirror and intent journal: node_mirror_account_bootstrap, node_mirror_attachment_links,
//     node_mirror_cursors, node_mirror_membership_links, node_mirror_message_links, node_mirror_pass_state,
//     node_mirror_unread_counts, mail_intent_journal, mail_intent_batch_operations, node_bulk_hidden,
//     node_bulk_jobs, node_send_intents
//   - outbox and drafts: drafts, direct_send_intents, send_requests
//   - rule bookkeeping: mail_rule_message_actions, mail_rule_run_items
//
// Not in a v108 DB, though the spec lists them, so not here: device_projection_*, device_compose_*, wake_outbox,
// device_send_reviews, message_fts and message_search_metadata (all dropped by earlier Swift migrations).
//
// Left in the app DB:
//   - durable_jobs and its satellites (durable_job_terminal_events, durable_job_produced_drafts,
//     durable_operation_artifacts, operation_schedules, sync_job_scopes): the job queue is shared by mail and AI
//     jobs, and splitting it is P4-c's runner work. Mail jobs move with the core's runner.
//   - mail_rule_runs (the parent of mail_rule_run_items until schema 32, whose core_mail_rule_runs replaces it) and
//     the rule, template, signature, split, sender, reminder, notification-policy and user-record tables (decision 2's definition tables). Since schema 11 (P6-u2) the core
//     has its own definition tables (core_mail_rules and the rest, below), filled by ImportUserRecords and its
//     commands; the app DB's stay until a later migration drops them.
//   - accounts, the vault, AI caches, auto drafts, translations, writing style, approvals, audit, notifications,
//     calendar and account-deletion bookkeeping.
//
// Cross-file foreign keys are stripped: those to accounts(id) (account_mail_sources, account_sync_readiness,
// mail_labels, mail_confirmed_changes, node_mirror_account_bootstrap, node_mirror_message_links,
// node_mirror_unread_counts, mail_intent_journal, mail_intent_batch_operations, node_send_intents,
// direct_send_intents) and mail_rule_run_items.run_id → mail_rule_runs(id). The core removes an account's rows
// itself (RemoveAccount). Foreign keys between moved tables stay.
//
// App-DB triggers on moved tables that write Swift-owned tables stay out (decision 9 replaces them with change
// kinds): auto_drafts_message_deleted, auto_drafts_message_rethreaded, auto_drafts_newer_message,
// auto_drafts_user_draft and message_translations_delete_on_soft_delete.
//
// core_changes is the core's own durable change log (decision 10): one row per change, written in the change's
// transaction; Swift replays it with ChangesSince(seq), and it is trimmed below the lowest acknowledged seq.
// AUTOINCREMENT keeps a trimmed seq from being reused.
//
// messages carries three core-only columns (phase 5, decision 10; P5-h1a, P5-h1b), messagesCoreOnlyColumns, at the end
// of its column list: ImportPending copies by the app DB's columns, and ddl_compat_test.go strips them before comparing.
// mail_intent_journal carries mailIntentJournalCoreOnlyColumns the same way (schema 19), after its columns and before
// its table CHECKs.
//
// ddl_compat_test.go compares every moved table against
// testdata/app-schema.sql, a dump of a freshly migrated app DB (regenerate it with the one-liner in that file).

// movedTables lists the app-DB tables this schema carries, in schemaSQL's order.
func movedTables() []string {
	return []string{
		"account_mail_sources", "account_sync_readiness", "sync_preferences", "mailbox_sync_preferences", "mailbox_sync_state", "mailboxes", "threads", "messages", "mailbox_messages", "incoming_message_attachments", "mail_labels", "message_label_assignments", "message_label_exclusions", "message_seen_intents", "mail_queued_changes", "mail_confirmed_changes", "auto_done_log",
		"mail_search_documents", "mail_search_fts", "mail_search_html_backfill", "mail_search_maintenance", "mail_search_state",
		"node_mirror_account_bootstrap", "node_mirror_attachment_links", "node_mirror_cursors", "node_mirror_membership_links", "node_mirror_message_links", "node_mirror_pass_state", "node_mirror_unread_counts", "mail_intent_journal", "mail_intent_batch_operations", "node_bulk_hidden", "node_bulk_jobs", "node_send_intents",
		"drafts", "direct_send_intents", "send_requests",
		"mail_rule_message_actions", "mail_rule_run_items",
	}
}

// messagesCoreOnlyColumns are the columns the core adds to messages (decision 10):
//   - provider_thread_id: the provider's thread ID (Gmail's X-GM-THRID; P5-h1b), which a Direct account's threads
//     follow (threading.go); NULL for providers without one and for rows the X-GM-THRID backfill hasn't reached.
//   - header_thread_id: the header rule's thread ID of every message the threader wrote (a message with a provider
//     thread may have another thread ID); NULL for a row it hasn't (ImportPending's copy, a sent copy, the Node
//     mirror). messages_account_provider_header finds the provider threads contending for one.
//   - conversation_key: the message's conversation key (conversation-key-v1; the conversation-state design, §2.2): a
//     pure function of its own headers (convkey.Key), written by every writer of a message row (the sync, a sent
//     copy, the Node mirror; conversation_keys.go). NULL for a row a writer didn't key (the DEBUG seeding writers,
//     a row an older writer left). messages_account_conversation_key finds a conversation's messages by key.
//   - parent_rfc_message_id: the parent link (threading.ParentLink): In-Reply-To, else the last References entry.
//     Generated from the stored headers, so every writer (the sync, a sent copy, the Node mirror, ImportPending's
//     copy, the DEBUG seeding writers) keeps it right without writing it; messages_account_parent_rfc finds a
//     message's children with it.
const messagesCoreOnlyColumns = `, provider_thread_id TEXT, header_thread_id TEXT, auto_submitted INTEGER NOT NULL DEFAULT 0, conversation_key TEXT, parent_rfc_message_id TEXT GENERATED ALWAYS AS (
        NULLIF(COALESCE(NULLIF(in_reply_to, ''),
            CASE WHEN json_valid(references_json) AND json_type(references_json) = 'array'
                THEN json_extract(references_json, '$[#-1]') END), '')
    ) VIRTUAL`

// draftsCoreOnlyColumns are the columns the core adds to drafts (schema 23, the conversation-state design §3.5 and
// §5.1): the draft's revision (compare-and-set in every mode; 0 until a save gives it one), the revision its pending
// save is based on, and its editor (a principal and a device; NULL for none). Carried over with the drafts.
const draftsCoreOnlyColumns = `, revision INTEGER NOT NULL DEFAULT 0 CHECK (revision >= 0), base_revision INTEGER NOT NULL DEFAULT 0 CHECK (base_revision >= 0), editor_principal TEXT, editor_device TEXT`

// mailIntentJournalCoreOnlyColumns are the columns the core adds to mail_intent_journal (schema 19, client-runtime
// design §2.2 and §2.5):
//   - not_before: the change leaves no earlier (the undo window, O2); NULL leaves at once.
//   - actor: who made the change (#24 fills it; NULL until then).
//   - withdrawal: how a `failed` row ended without effect when it wasn't refused: cancelled (undone inside its
//     window) or message_gone (the message is gone everywhere; nothing was put back).
const mailIntentJournalCoreOnlyColumns = `, not_before REAL, actor TEXT, withdrawal TEXT CHECK (withdrawal IS NULL OR (state = 'failed' AND withdrawal IN ('cancelled','message_gone')))`

// autoDoneLogCoreOnlyColumns are the columns the core adds to auto_done_log (schema 35, Auto Done in the core):
//   - reason: why the message is kept from Auto Done for good: done (Auto Done marked it Done), kept (the person moved
//     it back to the Inbox on this device) or leftInbox (a sync saw it leave this device's Inbox while it carried an
//     Auto Done label). A row carried from before schema 35 is done.
const autoDoneLogCoreOnlyColumns = `, reason TEXT NOT NULL DEFAULT 'done' CHECK (reason IN ('done', 'kept', 'leftInbox'))`

const schemaSQL = `
-- Core mail: sources, sync state and preferences, mailboxes, threads, messages and their memberships, attachments, labels, seen intents, queued and confirmed changes, auto-done bookkeeping.

CREATE TABLE account_mail_sources (
    account_id TEXT PRIMARY KEY NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('direct', 'node_backed')),
    mode TEXT CHECK (mode IN ('node', 'fallback')),
    node_id TEXT CHECK (node_id = lower(node_id)),
    logical_mailbox_id TEXT,
    provider_identity TEXT,
    generation INTEGER NOT NULL CHECK (generation >= 0),
    mode_changed_at REAL NOT NULL,
    CHECK (
        (kind = 'direct' AND mode IS NULL AND node_id IS NULL
            AND logical_mailbox_id IS NULL)
        OR (kind = 'node_backed' AND mode IS NOT NULL AND node_id IS NOT NULL
            AND length(logical_mailbox_id) = 43 AND provider_identity IS NOT NULL)
    )
);
CREATE UNIQUE INDEX account_mail_sources_logical
    ON account_mail_sources (node_id, logical_mailbox_id)
    WHERE kind = 'node_backed';

CREATE TABLE account_sync_readiness (
    account_id TEXT PRIMARY KEY,
    state TEXT NOT NULL,
    sync_job_id TEXT NOT NULL,
    updated_at REAL NOT NULL
, scope_fingerprint TEXT);

CREATE TABLE sync_preferences (
    account_id TEXT PRIMARY KEY,
    download_complete_history INTEGER NOT NULL DEFAULT 0,
    recent_message_limit INTEGER NOT NULL DEFAULT 100,
    real_time_monitoring_enabled INTEGER NOT NULL DEFAULT 1
);

CREATE TABLE mailbox_sync_preferences (
    account_id TEXT NOT NULL,
    mailbox_path TEXT NOT NULL,
    mode TEXT NOT NULL,
    PRIMARY KEY (account_id, mailbox_path)
);

CREATE TABLE mailbox_sync_state (
    account_id TEXT NOT NULL,
    mailbox_path TEXT NOT NULL,
    phase TEXT NOT NULL DEFAULT 'discovery',
    uid_validity INTEGER,
    uid_next INTEGER,
    highest_mod_sequence INTEGER,
    oldest_uid INTEGER,
    newest_uid INTEGER,
    downloaded_count INTEGER NOT NULL DEFAULT 0,
    estimated_total INTEGER,
    complete INTEGER NOT NULL DEFAULT 0,
    last_error TEXT,
    updated_at REAL NOT NULL, baseline_complete INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (account_id, mailbox_path)
);

CREATE TABLE mailboxes (
    id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL,
    name TEXT NOT NULL,
    path TEXT NOT NULL,
    special_use TEXT
, is_selectable INTEGER NOT NULL DEFAULT 1);
CREATE INDEX mailboxes_account_id ON mailboxes (account_id);

CREATE TABLE threads (
    id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL,
    subject_normalized TEXT NOT NULL,
    participant_emails TEXT NOT NULL
);
CREATE INDEX threads_account ON threads (account_id);

CREATE TABLE messages (
    id TEXT PRIMARY KEY,
    thread_id TEXT,
    from_email TEXT NOT NULL,
    from_display_name TEXT,
    subject TEXT NOT NULL,
    preview TEXT NOT NULL,
    smart_category TEXT NOT NULL,
    smart_priority TEXT NOT NULL DEFAULT 'normal',
    smart_requires_action INTEGER NOT NULL DEFAULT 0,
    smart_confidence REAL,
    labels_json TEXT NOT NULL DEFAULT '[]',
    is_seen INTEGER NOT NULL DEFAULT 0,
    mailbox_path TEXT NOT NULL DEFAULT 'INBOX',
    is_deleted INTEGER NOT NULL DEFAULT 0,
    sent_at REAL
, rfc_message_id TEXT, in_reply_to TEXT, references_json TEXT NOT NULL DEFAULT '[]', reply_to_email TEXT, to_emails TEXT NOT NULL DEFAULT '', cc_emails TEXT NOT NULL DEFAULT '', account_id TEXT, is_flagged INTEGER NOT NULL DEFAULT 0, bcc_emails TEXT NOT NULL DEFAULT '', list_unsubscribe_json TEXT, provider_thread_id TEXT, header_thread_id TEXT, auto_submitted INTEGER NOT NULL DEFAULT 0, conversation_key TEXT, parent_rfc_message_id TEXT GENERATED ALWAYS AS (
        NULLIF(COALESCE(NULLIF(in_reply_to, ''),
            CASE WHEN json_valid(references_json) AND json_type(references_json) = 'array'
                THEN json_extract(references_json, '$[#-1]') END), '')
    ) VIRTUAL);
CREATE INDEX messages_account_rfc_message_id
    ON messages (account_id, rfc_message_id);
CREATE INDEX messages_account_sent_at
    ON messages (account_id, sent_at DESC)
    WHERE is_deleted = 0;
CREATE INDEX messages_from_email
    ON messages (from_email COLLATE NOCASE)
    WHERE is_deleted = 0;
CREATE INDEX messages_mailbox_list_page
    ON messages (sent_at DESC, id DESC)
    WHERE is_deleted = 0;
CREATE INDEX messages_sent_at ON messages (sent_at DESC);
CREATE INDEX messages_thread_id ON messages (thread_id);
CREATE INDEX messages_account_unread ON messages (account_id) WHERE is_seen = 0 AND is_deleted = 0;

-- A message's bodies, out of its row (schema 25, ST-8): with them inline every messages row was as fat as its
-- mail, and a list or a count that reads no body still paged through them. A message without a row has no body yet.
CREATE TABLE message_bodies (
    message_id TEXT PRIMARY KEY NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    body_text TEXT NOT NULL DEFAULT '',
    body_html TEXT
);

CREATE TABLE mailbox_messages (
    account_id TEXT NOT NULL,
    mailbox_path TEXT NOT NULL,
    uid_validity INTEGER NOT NULL,
    uid INTEGER NOT NULL,
    message_id TEXT NOT NULL,
    flags TEXT NOT NULL DEFAULT '',
    mod_sequence INTEGER,
    internal_date REAL,
    byte_size INTEGER,
    PRIMARY KEY (account_id, mailbox_path, uid_validity, uid)
);
CREATE INDEX mailbox_messages_message_id ON mailbox_messages (message_id);
CREATE INDEX mailbox_messages_message_path
    ON mailbox_messages (message_id, mailbox_path COLLATE NOCASE);
CREATE TRIGGER messages_flagged_after_membership_delete AFTER DELETE ON mailbox_messages
BEGIN
    UPDATE messages SET is_flagged = EXISTS (
        SELECT 1 FROM mailbox_messages
        WHERE message_id = OLD.message_id AND lower(flags) LIKE '%flagged%'
    ) WHERE id = OLD.message_id;
END;
CREATE TRIGGER messages_flagged_after_membership_flags AFTER UPDATE OF flags, message_id ON mailbox_messages
BEGIN
    UPDATE messages SET is_flagged = EXISTS (
        SELECT 1 FROM mailbox_messages
        WHERE message_id = NEW.message_id AND lower(flags) LIKE '%flagged%'
    ) WHERE id = NEW.message_id;
    UPDATE messages SET is_flagged = EXISTS (
        SELECT 1 FROM mailbox_messages
        WHERE message_id = OLD.message_id AND lower(flags) LIKE '%flagged%'
    ) WHERE id = OLD.message_id;
END;
CREATE TRIGGER messages_flagged_after_membership_insert AFTER INSERT ON mailbox_messages
BEGIN
    UPDATE messages SET is_flagged = EXISTS (
        SELECT 1 FROM mailbox_messages
        WHERE message_id = NEW.message_id AND lower(flags) LIKE '%flagged%'
    ) WHERE id = NEW.message_id;
END;

CREATE TABLE incoming_message_attachments (
    message_id TEXT NOT NULL
        REFERENCES messages(id) ON DELETE CASCADE,
    part_path TEXT NOT NULL,
    ordinal INTEGER NOT NULL,
    filename TEXT NOT NULL,
    mime_type TEXT,
    byte_count INTEGER NOT NULL,
    sha256 TEXT NOT NULL,
    payload BLOB NOT NULL, content_id TEXT,
    PRIMARY KEY (message_id, part_path)
);

CREATE TABLE mail_labels (
    id TEXT PRIMARY KEY NOT NULL,
    title TEXT NOT NULL,
    normalized_title TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    smart_inbox_enabled INTEGER NOT NULL DEFAULT 0,
    scope_account_id TEXT,
    created_at REAL NOT NULL,
    updated_at REAL NOT NULL
, synced INTEGER NOT NULL DEFAULT 0, auto_done INTEGER NOT NULL DEFAULT 0, auto_done_since REAL);
CREATE INDEX mail_labels_scope_title_idx
    ON mail_labels(scope_account_id, normalized_title);
CREATE TRIGGER mail_labels_auto_done_added
AFTER INSERT ON mail_labels
WHEN NEW.auto_done = 1
BEGIN
    UPDATE mail_labels SET auto_done_since = CAST(strftime('%s', 'now') AS REAL) WHERE id = NEW.id;
END;
CREATE TRIGGER mail_labels_auto_done_on
AFTER UPDATE OF auto_done ON mail_labels
WHEN NEW.auto_done = 1 AND OLD.auto_done = 0
BEGIN
    UPDATE mail_labels SET auto_done_since = CAST(strftime('%s', 'now') AS REAL) WHERE id = NEW.id;
END;

CREATE TABLE message_label_assignments (
    message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    label_id TEXT NOT NULL REFERENCES mail_labels(id) ON DELETE CASCADE,
    source_kind TEXT NOT NULL CHECK(source_kind IN ('user', 'rule', 'smartInbox')),
    source_id TEXT NOT NULL DEFAULT '',
    created_at REAL NOT NULL,
    PRIMARY KEY(message_id, label_id, source_kind, source_id)
);
CREATE INDEX message_label_assignments_label_idx
    ON message_label_assignments(label_id, message_id);

CREATE TABLE message_label_exclusions (
    message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    label_id TEXT NOT NULL REFERENCES mail_labels(id) ON DELETE CASCADE,
    created_at REAL NOT NULL,
    PRIMARY KEY(message_id, label_id)
);

CREATE TABLE message_seen_intents (
    message_id TEXT PRIMARY KEY REFERENCES messages(id) ON DELETE CASCADE,
    desired_seen INTEGER NOT NULL CHECK (desired_seen IN (0, 1)),
    updated_at REAL NOT NULL
);

CREATE TABLE mail_queued_changes (
    operation_id TEXT PRIMARY KEY NOT NULL,
    message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    kind TEXT NOT NULL,
    removed_keys TEXT NOT NULL,
    was_flagged INTEGER NOT NULL CHECK (was_flagged IN (0, 1)),
    shown_at REAL NOT NULL
);
CREATE INDEX mail_queued_changes_message ON mail_queued_changes (message_id);

CREATE TABLE mail_confirmed_changes (
    message_id TEXT PRIMARY KEY NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    account_id TEXT NOT NULL,
    operation_id TEXT NOT NULL,
    destination TEXT,
    removed_keys TEXT,
    destination_keys TEXT,
    flagged INTEGER CHECK (flagged IN (0, 1)),
    confirmed_at REAL NOT NULL, expires_at REAL,
    CHECK (removed_keys IS NOT NULL OR flagged IS NOT NULL)
);
CREATE INDEX mail_confirmed_changes_account ON mail_confirmed_changes (account_id);

CREATE TABLE auto_done_log (
    message_id TEXT PRIMARY KEY,
    label_id TEXT NOT NULL,
    account_id TEXT NOT NULL,
    done_at REAL NOT NULL` + autoDoneLogCoreOnlyColumns + `
);

-- Search projection (the FTS5 external-content table and its triggers stay in this file).

CREATE TABLE mail_search_documents (
    rowid INTEGER PRIMARY KEY,
    message_id TEXT NOT NULL UNIQUE,
    thread_id TEXT,
    account_id TEXT NOT NULL,
    sent_at REAL,
    sort_date REAL NOT NULL,
    sender TEXT NOT NULL DEFAULT '',
    sender_email TEXT NOT NULL DEFAULT '',
    sender_display_name TEXT,
    to_value TEXT NOT NULL DEFAULT '',
    cc_value TEXT NOT NULL DEFAULT '',
    bcc_value TEXT NOT NULL DEFAULT '',
    subject TEXT NOT NULL DEFAULT '',
    preview TEXT NOT NULL DEFAULT '',
    body_text TEXT NOT NULL DEFAULT '',
    filenames TEXT NOT NULL DEFAULT '',
    identifiers TEXT NOT NULL DEFAULT '',
    labels TEXT NOT NULL DEFAULT '',
    mailbox_ids TEXT NOT NULL DEFAULT '',
    mailbox_names TEXT NOT NULL DEFAULT '',
    is_seen INTEGER NOT NULL CHECK (is_seen IN (0, 1)),
    is_flagged INTEGER NOT NULL CHECK (is_flagged IN (0, 1)),
    is_delegated INTEGER NOT NULL CHECK (is_delegated IN (0, 1)),
    is_deleted INTEGER NOT NULL CHECK (is_deleted IN (0, 1)),
    is_trash INTEGER NOT NULL CHECK (is_trash IN (0, 1)),
    is_inbox INTEGER NOT NULL CHECK (is_inbox IN (0, 1)),
    is_sent INTEGER NOT NULL CHECK (is_sent IN (0, 1)),
    has_attachments INTEGER NOT NULL CHECK (has_attachments IN (0, 1)),
    has_documents INTEGER NOT NULL CHECK (has_documents IN (0, 1))
, attachment_metadata_json TEXT NOT NULL DEFAULT '[]', body_source_fingerprint TEXT);
CREATE INDEX mail_search_documents_account_sort
    ON mail_search_documents(account_id, sort_date DESC, message_id ASC);
CREATE INDEX mail_search_documents_attachments
    ON mail_search_documents(account_id, sort_date DESC, message_id ASC) WHERE has_attachments = 1;
CREATE INDEX mail_search_documents_delegated
    ON mail_search_documents(account_id, sort_date DESC, message_id ASC) WHERE is_delegated = 1;
CREATE INDEX mail_search_documents_documents
    ON mail_search_documents(account_id, sort_date DESC, message_id ASC) WHERE has_documents = 1;
CREATE INDEX mail_search_documents_flagged
    ON mail_search_documents(account_id, sort_date DESC, message_id ASC) WHERE is_flagged = 1;
CREATE INDEX mail_search_documents_inbox
    ON mail_search_documents(account_id, sort_date DESC, message_id ASC) WHERE is_inbox = 1;
CREATE INDEX mail_search_documents_sent
    ON mail_search_documents(account_id, sort_date DESC, message_id ASC) WHERE is_sent = 1;
CREATE INDEX mail_search_documents_thread_sort
    ON mail_search_documents(thread_id, sort_date DESC, message_id ASC);
CREATE INDEX mail_search_documents_trash
    ON mail_search_documents(account_id, sort_date DESC, message_id ASC) WHERE is_trash = 1;
CREATE INDEX mail_search_documents_unread
    ON mail_search_documents(account_id, sort_date DESC, message_id ASC) WHERE is_seen = 0;
CREATE TRIGGER mail_search_documents_after_delete
AFTER DELETE ON mail_search_documents BEGIN
    INSERT INTO mail_search_fts(
        mail_search_fts, rowid, sender, to_value, cc_value, bcc_value, subject,
        filenames, labels, mailbox_names, identifiers, body_text
    ) VALUES (
        'delete', old.rowid, old.sender, old.to_value, old.cc_value, old.bcc_value,
        old.subject, old.filenames, old.labels, old.mailbox_names,
        old.identifiers, old.body_text
    );
    INSERT INTO mail_search_state(account_id, revision, state, updated_at)
    VALUES (old.account_id, 1, 'ready', CAST(strftime('%s', 'now') AS REAL))
    ON CONFLICT(account_id) DO UPDATE SET
        revision = mail_search_state.revision + 1,
        updated_at = excluded.updated_at;
END;
CREATE TRIGGER mail_search_documents_after_insert
AFTER INSERT ON mail_search_documents BEGIN
    INSERT INTO mail_search_fts(
        rowid, sender, to_value, cc_value, bcc_value, subject, filenames,
        labels, mailbox_names, identifiers, body_text
    ) VALUES (
        new.rowid, new.sender, new.to_value, new.cc_value, new.bcc_value,
        new.subject, new.filenames, new.labels, new.mailbox_names,
        new.identifiers, new.body_text
    );
    INSERT INTO mail_search_state(account_id, revision, state, updated_at)
    VALUES (new.account_id, 1, 'ready', CAST(strftime('%s', 'now') AS REAL))
    ON CONFLICT(account_id) DO UPDATE SET
        revision = mail_search_state.revision + 1,
        updated_at = excluded.updated_at;
END;
CREATE TRIGGER mail_search_documents_after_update
AFTER UPDATE ON mail_search_documents BEGIN
    INSERT INTO mail_search_fts(
        mail_search_fts, rowid, sender, to_value, cc_value, bcc_value, subject,
        filenames, labels, mailbox_names, identifiers, body_text
    ) VALUES (
        'delete', old.rowid, old.sender, old.to_value, old.cc_value, old.bcc_value,
        old.subject, old.filenames, old.labels, old.mailbox_names,
        old.identifiers, old.body_text
    );
    INSERT INTO mail_search_fts(
        rowid, sender, to_value, cc_value, bcc_value, subject, filenames,
        labels, mailbox_names, identifiers, body_text
    ) VALUES (
        new.rowid, new.sender, new.to_value, new.cc_value, new.bcc_value,
        new.subject, new.filenames, new.labels, new.mailbox_names,
        new.identifiers, new.body_text
    );
    UPDATE mail_search_state
    SET revision = revision + 1,
        updated_at = CAST(strftime('%s', 'now') AS REAL)
    WHERE account_id = old.account_id AND old.account_id <> new.account_id;
    INSERT INTO mail_search_state(account_id, revision, state, updated_at)
    VALUES (new.account_id, 1, 'ready', CAST(strftime('%s', 'now') AS REAL))
    ON CONFLICT(account_id) DO UPDATE SET
        revision = mail_search_state.revision + 1,
        updated_at = excluded.updated_at;
END;

CREATE VIRTUAL TABLE mail_search_fts USING fts5(
    sender, to_value, cc_value, bcc_value, subject, filenames,
    labels, mailbox_names, identifiers, body_text,
    content='mail_search_documents',
    content_rowid='rowid',
    tokenize='unicode61 remove_diacritics 2'
);

CREATE TABLE mail_search_html_backfill (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    last_message_id TEXT NOT NULL DEFAULT '',
    completed_at REAL
);

CREATE TABLE mail_search_maintenance (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    last_optimized_at REAL
);

CREATE TABLE mail_search_state (
    account_id TEXT PRIMARY KEY,
    revision INTEGER NOT NULL CHECK (revision >= 0),
    state TEXT NOT NULL CHECK (state IN ('preparing', 'ready', 'rebuilding', 'unavailable')),
    updated_at REAL NOT NULL
);

-- Node mirror and intent journal.

CREATE TABLE node_mirror_account_bootstrap (
    account_id TEXT PRIMARY KEY NOT NULL,
    node_id TEXT NOT NULL CHECK (node_id = lower(node_id)),
    logical_mailbox_id TEXT NOT NULL CHECK (length(logical_mailbox_id) = 43),
    snapshot_cursor TEXT NOT NULL,
    complete INTEGER NOT NULL CHECK (complete IN (0, 1)),
    reconcile_state TEXT NOT NULL DEFAULT 'none'
        CHECK (reconcile_state IN ('none', 'audit', 'awaiting_baseline')),
    snapshot_generation INTEGER NOT NULL DEFAULT 0 CHECK (snapshot_generation >= 0),
    sweep_pending INTEGER NOT NULL DEFAULT 0 CHECK (sweep_pending IN (0, 1)),
    snapshot_retry_at REAL,
    needs_reseed INTEGER NOT NULL DEFAULT 0 CHECK (needs_reseed IN (0, 1)),
    ever_complete INTEGER NOT NULL DEFAULT 0 CHECK (ever_complete IN (0, 1)),
    updated_at REAL NOT NULL
);

CREATE TABLE node_mirror_attachment_links (
    message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    ordinal INTEGER NOT NULL CHECK (ordinal >= 0),
    node_attachment_id TEXT NOT NULL,
    PRIMARY KEY (message_id, ordinal)
);

CREATE TABLE node_mirror_cursors (
    node_id TEXT PRIMARY KEY NOT NULL CHECK (node_id = lower(node_id)),
    delta_cursor TEXT NOT NULL,
    revision TEXT NOT NULL,
    complete INTEGER NOT NULL CHECK (complete IN (0, 1)),
    updated_at REAL NOT NULL
);

CREATE TABLE node_mirror_membership_links (
    account_id TEXT NOT NULL,
    node_message_id TEXT NOT NULL,
    mailbox_path TEXT NOT NULL,
    uid_validity INTEGER NOT NULL,
    uid INTEGER NOT NULL,
    PRIMARY KEY (account_id, mailbox_path, uid_validity, uid),
    FOREIGN KEY (account_id, node_message_id)
        REFERENCES node_mirror_message_links (account_id, node_message_id) ON DELETE CASCADE
);
CREATE INDEX node_mirror_membership_links_message
    ON node_mirror_membership_links (account_id, node_message_id);

CREATE TABLE node_mirror_message_links (
    account_id TEXT NOT NULL,
    node_message_id TEXT NOT NULL CHECK (length(node_message_id) > 0),
    message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    hydration_state TEXT NOT NULL CHECK (hydration_state IN ('pending', 'complete', 'failed')),
    hydration_attempts INTEGER NOT NULL DEFAULT 0 CHECK (hydration_attempts >= 0),
    hydration_next_at REAL,
    snapshot_generation INTEGER NOT NULL DEFAULT 0 CHECK (snapshot_generation >= 0),
    audit_retry_at REAL,
    PRIMARY KEY (account_id, node_message_id)
);
CREATE INDEX node_mirror_message_links_message ON node_mirror_message_links (message_id);

CREATE TABLE node_mirror_pass_state (
    node_id TEXT PRIMARY KEY NOT NULL CHECK (node_id = lower(node_id)),
    last_succeeded_at REAL NOT NULL
);

CREATE TABLE node_mirror_unread_counts (
    account_id TEXT NOT NULL,
    path_key TEXT NOT NULL CHECK (length(path_key) BETWEEN 1 AND 1024),
    mailbox_path TEXT NOT NULL CHECK (length(mailbox_path) BETWEEN 1 AND 1024),
    node_id TEXT NOT NULL CHECK (node_id = lower(node_id)),
    logical_mailbox_id TEXT NOT NULL CHECK (length(logical_mailbox_id) = 43),
    is_inbox INTEGER NOT NULL CHECK (is_inbox IN (0, 1)),
    server_unread INTEGER NOT NULL CHECK (server_unread >= 0),
    local_unread INTEGER NOT NULL CHECK (local_unread >= 0),
    read_at REAL NOT NULL,
    PRIMARY KEY (account_id, path_key)
);

CREATE TABLE "mail_intent_journal" (
    operation_id TEXT PRIMARY KEY NOT NULL
        CHECK (length(operation_id) = 36 AND operation_id = lower(operation_id)),
    account_id TEXT NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('mark_read','mark_unread','archive','delete','flag','unflag','move','save_draft','send','credential_push')),
    route TEXT CHECK (route IN ('node','direct')),
    state TEXT NOT NULL,
    message_id TEXT, draft_id TEXT,
    created_at REAL NOT NULL, updated_at REAL NOT NULL,
    idempotency_key TEXT
        CHECK (idempotency_key IS NULL OR (length(idempotency_key) = 36 AND idempotency_key = lower(idempotency_key))),
    canonical_operation BLOB
        CHECK (canonical_operation IS NULL OR length(canonical_operation) BETWEEN 1 AND 65536),
    content_hash TEXT CHECK (content_hash IS NULL OR (kind = 'send' AND length(content_hash) BETWEEN 1 AND 128)),
    archive_mailbox TEXT CHECK (archive_mailbox IS NULL OR (kind IN ('archive','move') AND length(archive_mailbox) BETWEEN 1 AND 1024)),
    send_revision TEXT CHECK (send_revision IS NULL OR (kind = 'send' AND length(send_revision) BETWEEN 1 AND 20)),
    reported INTEGER NOT NULL DEFAULT 0 CHECK (reported IN (0, 1)),
    deferral_count INTEGER NOT NULL DEFAULT 0 CHECK (deferral_count >= 0),
    deferral_reason TEXT CHECK (deferral_reason IS NULL OR deferral_reason IN ('mail_server_unreachable','sign_in_refused_for_now','google_unreachable')),
    first_deferred_at REAL,
    deferral_due_at REAL,
    next_attempt_at REAL, send_later_base_revision TEXT CHECK (send_later_base_revision IS NULL OR (kind = 'save_draft' AND length(send_later_base_revision) BETWEEN 1 AND 20)), send_later_carries_markdown INTEGER NOT NULL DEFAULT 0 CHECK (send_later_carries_markdown IN (0, 1)), not_before REAL, actor TEXT, withdrawal TEXT CHECK (withdrawal IS NULL OR (state = 'failed' AND withdrawal IN ('cancelled','message_gone'))),
    CHECK (state IN ('pending','dispatching','admitted','confirmed','uncertain','failed','unconfirmed_after_removal','unconfirmed')),
    CHECK (state IN ('pending','failed') OR route IS NOT NULL),
    CHECK (state NOT IN ('admitted','uncertain','unconfirmed_after_removal','unconfirmed') OR route = 'node'),
    CHECK (canonical_operation IS NULL OR (route = 'node' AND kind NOT IN ('save_draft','credential_push'))),
    CHECK (idempotency_key IS NULL OR (route = 'node' AND kind != 'credential_push')),
    CHECK ((message_id IS NOT NULL) = (kind IN ('mark_read','mark_unread','archive','delete','flag','unflag','move'))),
    CHECK (kind != 'move' OR archive_mailbox IS NOT NULL),
    CHECK ((draft_id IS NOT NULL) = (kind IN ('save_draft','send')))
);
CREATE INDEX mail_intent_journal_account_state ON mail_intent_journal (account_id, state, created_at);
CREATE INDEX mail_intent_journal_idempotency_key ON mail_intent_journal (idempotency_key)
    WHERE idempotency_key IS NOT NULL;
CREATE INDEX mail_intent_journal_message ON mail_intent_journal (message_id) WHERE message_id IS NOT NULL;
CREATE INDEX mail_intent_journal_unreported_send_outcome ON mail_intent_journal (updated_at)
    WHERE kind = 'send' AND reported = 0
      AND state IN ('failed', 'unconfirmed', 'unconfirmed_after_removal');
CREATE INDEX mail_intent_journal_updated_at ON mail_intent_journal (updated_at);
CREATE TRIGGER mail_intent_batch_operations_prune AFTER DELETE ON mail_intent_journal
WHEN OLD.idempotency_key IS NOT NULL
BEGIN
    DELETE FROM mail_intent_batch_operations
    WHERE idempotency_key = OLD.idempotency_key
      AND NOT EXISTS (SELECT 1 FROM mail_intent_journal WHERE idempotency_key = OLD.idempotency_key);
END;
CREATE TRIGGER mail_intent_journal_stamp_after_insert AFTER INSERT ON mail_intent_journal
WHEN NEW.updated_at < (SELECT MAX(updated_at) FROM mail_intent_journal WHERE operation_id != NEW.operation_id)
BEGIN
    UPDATE mail_intent_journal
    SET updated_at = (SELECT MAX(updated_at) FROM mail_intent_journal WHERE operation_id != NEW.operation_id)
    WHERE operation_id = NEW.operation_id;
END;
CREATE TRIGGER mail_intent_journal_stamp_after_update AFTER UPDATE OF updated_at ON mail_intent_journal
WHEN NEW.updated_at < (SELECT MAX(updated_at) FROM mail_intent_journal WHERE operation_id != NEW.operation_id)
BEGIN
    UPDATE mail_intent_journal
    SET updated_at = (SELECT MAX(updated_at) FROM mail_intent_journal WHERE operation_id != NEW.operation_id)
    WHERE operation_id = NEW.operation_id;
END;

CREATE TABLE mail_intent_batch_operations (
    idempotency_key TEXT PRIMARY KEY NOT NULL
        CHECK (length(idempotency_key) = 36 AND idempotency_key = lower(idempotency_key)),
    account_id TEXT NOT NULL,
    canonical_operation BLOB NOT NULL CHECK (length(canonical_operation) BETWEEN 1 AND 65536),
    created_at REAL NOT NULL
);

CREATE TABLE node_bulk_hidden (
    job_id TEXT NOT NULL REFERENCES node_bulk_jobs(job_id) ON DELETE CASCADE,
    message_id TEXT NOT NULL,
    conversation_key TEXT NOT NULL,
    PRIMARY KEY (job_id, message_id)
);
CREATE INDEX node_bulk_hidden_message ON node_bulk_hidden(message_id);

CREATE TABLE node_bulk_jobs (
    job_id TEXT PRIMARY KEY NOT NULL,
    account_id TEXT NOT NULL,
    mailbox_path TEXT NOT NULL,
    payload BLOB NOT NULL,
    due_at REAL NOT NULL,
    scheduled INTEGER NOT NULL DEFAULT 0,
    created_at REAL NOT NULL
);

CREATE TABLE node_send_intents (
    account_id TEXT NOT NULL,
    source_generation INTEGER NOT NULL,
    idempotency_key TEXT NOT NULL,
    canonical_operation_sha256 BLOB NOT NULL CHECK (length(canonical_operation_sha256) = 32),
    state TEXT NOT NULL CHECK (state IN ('reserved', 'pending', 'uncertain', 'applied', 'rejected', 'conflicted')),
    created_at REAL NOT NULL,
    updated_at REAL NOT NULL, canonical_operation BLOB,
    PRIMARY KEY (account_id, idempotency_key)
);
CREATE INDEX node_send_intents_unresolved
    ON node_send_intents (account_id, state);

-- Outbox and drafts.

CREATE TABLE drafts (
    id TEXT PRIMARY KEY,
    payload_json TEXT NOT NULL
, owner_account_id TEXT, ownership_kind TEXT NOT NULL DEFAULT 'ambiguous', revision INTEGER NOT NULL DEFAULT 0 CHECK (revision >= 0), base_revision INTEGER NOT NULL DEFAULT 0 CHECK (base_revision >= 0), editor_principal TEXT, editor_device TEXT);
CREATE INDEX drafts_owner_account ON drafts (owner_account_id);
CREATE INDEX drafts_ownership_kind_owner ON drafts (ownership_kind, owner_account_id);
CREATE TRIGGER drafts_ownership_validate_insert
BEFORE INSERT ON drafts
WHEN NOT (
    (NEW.ownership_kind = 'account' AND NEW.owner_account_id IS NOT NULL)
    OR
    (NEW.ownership_kind IN ('global', 'shared', 'ambiguous')
     AND NEW.owner_account_id IS NULL)
)
BEGIN
    SELECT RAISE(ABORT, 'invalid ownership descriptor');
END;
CREATE TRIGGER drafts_ownership_validate_update
BEFORE UPDATE ON drafts
WHEN NOT (
    (NEW.ownership_kind = 'account' AND NEW.owner_account_id IS NOT NULL)
    OR
    (NEW.ownership_kind IN ('global', 'shared', 'ambiguous')
     AND NEW.owner_account_id IS NULL)
)
BEGIN
    SELECT RAISE(ABORT, 'invalid ownership descriptor');
END;

CREATE TABLE direct_send_intents (
    draft_id TEXT NOT NULL,
    content_hash TEXT NOT NULL,
    account_id TEXT NOT NULL,
    state TEXT NOT NULL CHECK (state IN ('reserved', 'submitting', 'sent', 'uncertain')),
    created_at REAL NOT NULL,
    updated_at REAL NOT NULL, source_generation INTEGER,
    PRIMARY KEY (draft_id, content_hash)
);
CREATE INDEX direct_send_intents_account ON direct_send_intents(account_id);

CREATE TABLE send_requests (
    id TEXT PRIMARY KEY,
    payload_json TEXT NOT NULL
, owner_account_id TEXT, ownership_kind TEXT NOT NULL DEFAULT 'ambiguous');
CREATE INDEX send_requests_owner_account ON send_requests (owner_account_id);
CREATE INDEX send_requests_ownership_kind_owner ON send_requests (ownership_kind, owner_account_id);
CREATE TRIGGER send_requests_ownership_validate_insert
BEFORE INSERT ON send_requests
WHEN NOT (
    (NEW.ownership_kind = 'account' AND NEW.owner_account_id IS NOT NULL)
    OR
    (NEW.ownership_kind IN ('global', 'shared', 'ambiguous')
     AND NEW.owner_account_id IS NULL)
)
BEGIN
    SELECT RAISE(ABORT, 'invalid ownership descriptor');
END;
CREATE TRIGGER send_requests_ownership_validate_update
BEFORE UPDATE ON send_requests
WHEN NOT (
    (NEW.ownership_kind = 'account' AND NEW.owner_account_id IS NOT NULL)
    OR
    (NEW.ownership_kind IN ('global', 'shared', 'ambiguous')
     AND NEW.owner_account_id IS NULL)
)
BEGIN
    SELECT RAISE(ABORT, 'invalid ownership descriptor');
END;

-- Rule bookkeeping.

CREATE TABLE mail_rule_message_actions (
    message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    account_id TEXT NOT NULL,
    action TEXT NOT NULL,
    source_rule_ids_json TEXT NOT NULL,
    created_at REAL NOT NULL, moved_uid_validity INTEGER, moved_uid INTEGER, released_at REAL,
    PRIMARY KEY(message_id, action)
);
CREATE INDEX mail_rule_message_actions_account
    ON mail_rule_message_actions(account_id, action);

CREATE TABLE mail_rule_run_items (
    run_id TEXT NOT NULL,
    ordinal INTEGER NOT NULL,
    message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    account_id TEXT NOT NULL,
    actions_json TEXT NOT NULL,
    job_ids_json TEXT NOT NULL DEFAULT '[]',
    state TEXT NOT NULL,
    error_message TEXT, owner_account_id TEXT, ownership_kind TEXT NOT NULL DEFAULT 'ambiguous',
    PRIMARY KEY(run_id, ordinal)
);
-- Schema 32 (#82): an existing-mail run (ApplyRuleToExisting: Apply to Existing, Block's existing mail), the parent of
-- its mail_rule_run_items. rule_revision is the stored rule record's digest when the run started: one run per rule
-- revision and nodeAccounts that isn't cancelled. fences_json is each device-routed account's Direct source
-- generation then, which every item is checked against; label_ids_json the labels its device items take (the
-- rule's when it started). node_id is the Node of the run's mail_rule_apply.v1 request
-- ('' : none); available_at the Undo window's end (NULL: none).
CREATE TABLE core_mail_rule_runs (
    id TEXT PRIMARY KEY NOT NULL,
    rule_id TEXT NOT NULL,
    rule_revision TEXT NOT NULL,
    node_accounts INTEGER NOT NULL DEFAULT 0 CHECK (node_accounts IN (0, 1)),
    state TEXT NOT NULL DEFAULT 'applying' CHECK (state IN ('applying', 'applied', 'cancelled')),
    created_at REAL NOT NULL,
    available_at REAL,
    node_id TEXT NOT NULL DEFAULT '' CHECK (node_id = lower(node_id)),
    fences_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(fences_json)),
    label_ids_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(label_ids_json)),
    total_items INTEGER NOT NULL DEFAULT 0 CHECK (total_items >= 0),
    enqueued_items INTEGER NOT NULL DEFAULT 0 CHECK (enqueued_items >= 0)
);
CREATE UNIQUE INDEX core_mail_rule_runs_revision ON core_mail_rule_runs (rule_id, rule_revision, node_accounts)
    WHERE state <> 'cancelled';
CREATE INDEX core_mail_rule_runs_applying ON core_mail_rule_runs (created_at) WHERE state = 'applying';

CREATE INDEX mail_rule_run_items_owner_account ON mail_rule_run_items (owner_account_id);
CREATE INDEX mail_rule_run_items_ownership_kind_owner ON mail_rule_run_items (ownership_kind, owner_account_id);
CREATE TRIGGER mail_rule_run_items_ownership_validate_insert
BEFORE INSERT ON mail_rule_run_items
WHEN NOT (
    (NEW.ownership_kind = 'account' AND NEW.owner_account_id IS NOT NULL)
    OR
    (NEW.ownership_kind IN ('global', 'shared', 'ambiguous')
     AND NEW.owner_account_id IS NULL)
)
BEGIN
    SELECT RAISE(ABORT, 'invalid ownership descriptor');
END;
CREATE TRIGGER mail_rule_run_items_ownership_validate_update
BEFORE UPDATE ON mail_rule_run_items
WHEN NOT (
    (NEW.ownership_kind = 'account' AND NEW.owner_account_id IS NOT NULL)
    OR
    (NEW.ownership_kind IN ('global', 'shared', 'ambiguous')
     AND NEW.owner_account_id IS NULL)
)
BEGIN
    SELECT RAISE(ABORT, 'invalid ownership descriptor');
END;

-- Core-only indexes: the core's read queries (query_*.go) need them; the app DB doesn't have them, and
-- ddl_compat_test.go lists them in coreOnlyIndexes.

-- A path's memberships, any or one account (INBOX counts and unread, folder pages, Sent): the PK's mailbox_path
-- is BINARY, and the lists compare it COLLATE NOCASE.
CREATE INDEX mailbox_messages_path_account
    ON mailbox_messages (mailbox_path COLLATE NOCASE, account_id, message_id);
-- The Starred list's date walk.
CREATE INDEX messages_flagged_page
    ON messages (sent_at DESC, id DESC)
    WHERE is_deleted = 0 AND is_flagged = 1;
-- A message's children under the header rule (threading.go): the messages of an account whose parent link names a
-- Message-ID.
CREATE INDEX messages_account_parent_rfc
    ON messages (account_id, parent_rfc_message_id)
    WHERE parent_rfc_message_id IS NOT NULL;
-- A provider thread's members, and the provider threads with a member under a header thread ID (threading.go,
-- P5-h1b): only messages with a provider thread ID (Gmail's).
CREATE INDEX messages_account_provider_thread
    ON messages (account_id, provider_thread_id)
    WHERE provider_thread_id IS NOT NULL;
CREATE INDEX messages_account_provider_header
    ON messages (account_id, header_thread_id, provider_thread_id)
    WHERE provider_thread_id IS NOT NULL;
-- An account's messages under a conversation key (schema 23): the conversation of an object's key, and the key sets
-- the lists join the conversation-object tables on.
CREATE INDEX messages_account_conversation_key
    ON messages (account_id, conversation_key)
    WHERE conversation_key IS NOT NULL;

-- The store's identity (R4): epoch is new in every file a writer creates (a first open, a reset, a file that went
-- missing), so a host that kept an acknowledged seq of another file's change log notices and replays from 0
-- (ChangesSinceResult.epoch). reset_floor (Unix seconds) is written only when a writer started the file over: mail
-- that arrived before it is re-imported, so the sync neither runs the current rules on it nor alerts for it.
-- search_cursor_key (phase 5, decision 2) authenticates search cursors: a random value per file, so readers and the
-- CLI share it, and a reset makes a new one (old cursors answer staleCursor). search_repair (decision 9) is the search
-- index's repair marker: 'done' here, so a fresh file skips the repair pass; ImportPending deletes it in its copy
-- transaction, and a writer that finds it absent repairs the imported documents.
-- Core-only, never carried over.

CREATE TABLE core_store_meta (
    key TEXT PRIMARY KEY NOT NULL,
    value TEXT NOT NULL
);

INSERT INTO core_store_meta (key, value) VALUES ('epoch', lower(hex(randomblob(16))));
INSERT INTO core_store_meta (key, value) VALUES ('search_cursor_key', lower(hex(randomblob(32))));
INSERT INTO core_store_meta (key, value) VALUES ('search_repair', 'done');

-- The core's change log (decision 10). detail is what a change carries beyond its ids (phase 5, P5-h1a): a
-- rethreaded entry's {"message", "from", "to"} (from absent when the message had no thread). account_ids and
-- thread_ids are the accounts and threads the change touched, as its transaction saw them (client-runtime B1);
-- overflow: the change named more ids than the bound, so ids (and thread_ids) are empty.

CREATE TABLE core_changes (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    kind TEXT NOT NULL,
    ids TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(ids) AND json_type(ids) = 'array'),
    created REAL NOT NULL,
    detail TEXT CHECK (detail IS NULL OR (json_valid(detail) AND json_type(detail) = 'object')),
    account_ids TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(account_ids) AND json_type(account_ids) = 'array'),
    thread_ids TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(thread_ids) AND json_type(thread_ids) = 'array'),
    overflow INTEGER NOT NULL DEFAULT 0 CHECK (overflow IN (0, 1))
);

-- The device sync engine's per-mailbox provider cursor (core/engine/device): the provider's opaque cursor, the
-- UIDVALIDITY it belongs to, the floor below which mail waits for a historical sync, and the UIDs the sync read
-- and deliberately didn't store (verification mail it marked deleted), space-separated, so a membership check
-- doesn't read them again. Core-only: Swift's import kept no cursor (it searched the mailbox each pass).

CREATE TABLE core_sync_cursors (
    account_id TEXT NOT NULL,
    mailbox_path TEXT NOT NULL,
    uid_validity INTEGER NOT NULL,
    cursor TEXT NOT NULL DEFAULT '',
    floor INTEGER NOT NULL DEFAULT 0,
    history_complete INTEGER NOT NULL DEFAULT 0 CHECK (history_complete IN (0, 1)),
    baseline INTEGER NOT NULL DEFAULT 1 CHECK (baseline IN (0, 1)),
    skipped_uids TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (account_id, mailbox_path)
);

-- P4-d2: the device engine's mutation journal (core/engine/device, journal.go): one row per mail job the core
-- runs against the provider (Swift's mail durable_jobs kinds mailbox-flag, mailbox-archive and approved-delivery,
-- and the interactive mailbox actions while they run), so an action survives a crash and is retried. Core-only;
-- single user, so no signatures or leases (the Node's journal is internal/node/mutation).

CREATE TABLE core_mutations (
    id TEXT PRIMARY KEY NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('action', 'seen', 'ruleMove', 'approvedDelivery', 'serverDraftErase', 'calendarMail', 'sentCopyAppend')),
    account_id TEXT NOT NULL,
    message_id TEXT,
    idempotency_key TEXT NOT NULL UNIQUE,
    payload_json TEXT NOT NULL CHECK (json_valid(payload_json)),
    state TEXT NOT NULL CHECK (state IN ('queued', 'running', 'completed', 'failed', 'uncertain', 'cancelled')),
    attempt INTEGER NOT NULL DEFAULT 0,
    max_attempts INTEGER NOT NULL DEFAULT 5,
    available_at REAL NOT NULL,
    last_error TEXT,
    created_at REAL NOT NULL,
    updated_at REAL NOT NULL
);
CREATE INDEX core_mutations_due ON core_mutations (state, available_at);
CREATE INDEX core_mutations_message ON core_mutations (message_id);
-- A sentCopyAppend row holds the sent message's bytes only while it may still run: once it ends, however it ends,
-- they go and its IDs stay.
CREATE TRIGGER core_mutations_sent_copy_ended AFTER UPDATE OF state ON core_mutations
    WHEN NEW.kind = 'sentCopyAppend' AND NEW.state NOT IN ('queued', 'running')
BEGIN
    UPDATE core_mutations SET payload_json = json_remove(payload_json, '$.mime') WHERE id = NEW.id;
END;

-- P4-d3 block starts here. The server copy of a draft the core APPENDed to the account's Drafts folder
-- (SyncDraftToServer), with the UIDVALIDITY it was appended under, so a resave, a send or a discard can erase
-- exactly that copy (a serverDraftErase mutation) and never another message after the folder was rebuilt.
-- drafts.payload_json keeps Swift's serverDraftUID/serverDraftMailboxID; this row is the core's own. Core-only.

CREATE TABLE core_server_drafts (
    draft_id TEXT PRIMARY KEY NOT NULL,
    account_id TEXT NOT NULL,
    mailbox_path TEXT NOT NULL,
    uid_validity INTEGER NOT NULL CHECK (uid_validity > 0),
    uid INTEGER NOT NULL CHECK (uid > 0),
    revision INTEGER NOT NULL DEFAULT 0 CHECK (revision >= 0)
);
-- P4-d3 block ends here.

-- P6-fb block starts here (schema 10). The Sync Node reachability supervisor's published status (core/nodeclient/reach;
-- phase 6 plan, decision 6): one row per Node the device's Node-backed accounts are bound to, written only when the
-- Node's state or its account count changes (never per probe), so a reader core (the Mac app's) reads it like any
-- other row. state is the supervisor's status for that Node; since is when it entered state; last_probe and
-- last_probe_at are the probe outcome of the cycle that wrote the row. No row: no Node-backed account (noNode).
-- Core-only and not carried over a version change: the supervisor writes it again on its first cycle.

CREATE TABLE node_client_status (
    node_id TEXT PRIMARY KEY NOT NULL CHECK (node_id = lower(node_id) AND length(node_id) > 0),
    state TEXT NOT NULL CHECK (state IN ('connected', 'connectedDirectly', 'updateRequired', 'reconnectRequired', 'clockWrong', 'appUpdateRequired')),
    since REAL NOT NULL,
    node_backed_account_count INTEGER NOT NULL CHECK (node_backed_account_count > 0),
    last_probe TEXT NOT NULL CHECK (last_probe IN ('healthy', 'unhealthy', 'timedOut', 'unauthorized', 'updateRequired', 'inconclusive', 'clockWrong', 'appUpdateRequired')),
    last_probe_at REAL NOT NULL
);
-- P6-fb block ends here.

-- P6-u2 block starts here (schema 11). The user's mail definitions (phase 6 plan, decision 14), core-owned: the app
-- DB's mail_rules (with its conditions, actions and label tables, as one canonical mail_rule.v1 record),
-- mail_rule_node_status, inbox_splits (as its inbox_split.v1 record), sender_split_overrides, reminder_returns with
-- reminder_return_messages, and inbox_notification_policies. The triage reads use them when a request leaves its
-- definitions out. Named core_* so the app DB's tables of the same purpose (kept until a later migration drops them,
-- after ImportUserRecords) never resolve through the attach in place of these. account_id columns name the app DB's
-- accounts, so carry no foreign key (PurgeAccountMail removes an account's rows). User content: carried over.
-- core_definitions_import is ImportUserRecords' marker (one row once the import ran); it is carried over with the
-- definitions, which core_store_meta isn't, so a schema bump never makes the app import again.

CREATE TABLE core_mail_rules (
    id TEXT PRIMARY KEY NOT NULL,
    record_json TEXT NOT NULL CHECK (json_valid(record_json)),
    scope_account_id TEXT,
    updated_at TEXT NOT NULL
);
CREATE INDEX core_mail_rules_scope ON core_mail_rules (scope_account_id) WHERE scope_account_id IS NOT NULL;

CREATE TABLE core_mail_rule_status (
    rule_id TEXT PRIMARY KEY NOT NULL,
    revision INTEGER NOT NULL CHECK (revision >= 0),
    payload_json TEXT CHECK (payload_json IS NULL OR json_valid(payload_json)),
    node_id TEXT NOT NULL DEFAULT '' CHECK (node_id = lower(node_id))
);

CREATE TABLE core_inbox_splits (
    id TEXT PRIMARY KEY NOT NULL CHECK (id <> 'important'),
    record_json TEXT NOT NULL CHECK (json_valid(record_json)),
    position REAL NOT NULL,
    updated_at REAL NOT NULL
);

CREATE TABLE core_sender_split_overrides (
    address TEXT PRIMARY KEY COLLATE NOCASE,
    record_id TEXT NOT NULL UNIQUE,
    target_split_id TEXT NOT NULL,
    updated_at REAL NOT NULL
);

CREATE TABLE core_reminder_returns (
    job_id TEXT PRIMARY KEY NOT NULL,
    account_id TEXT NOT NULL,
    rfc_message_ids_json TEXT NOT NULL CHECK (json_valid(rfc_message_ids_json)),
    subject TEXT NOT NULL,
    sender TEXT NOT NULL,
    returned_at REAL NOT NULL,
    seen_at REAL,
    alert_settled INTEGER NOT NULL DEFAULT 0 CHECK (alert_settled IN (0, 1))
);
CREATE INDEX core_reminder_returns_unseen ON core_reminder_returns (job_id) WHERE seen_at IS NULL;

CREATE TABLE core_reminder_return_messages (
    job_id TEXT NOT NULL REFERENCES core_reminder_returns(job_id) ON DELETE CASCADE,
    account_id TEXT NOT NULL,
    rfc_message_id TEXT NOT NULL,
    PRIMARY KEY (job_id, rfc_message_id)
);

CREATE TABLE core_inbox_notification_policies (
    account_id TEXT PRIMARY KEY NOT NULL,
    policy TEXT NOT NULL CHECK (policy IN ('important', 'all', 'none'))
);

CREATE TABLE core_definitions_import (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    imported_at REAL NOT NULL
);
-- P6-u2 block ends here.

-- P6-u1 block starts here (schema 12). The user-record sync (phase 6 plan, decision 14): the port of the app DB's
-- user_record_outbox, user_record_remote and user_record_repull, and of the sync's per-Node state (UserDefaults
-- before). core_user_record_kinds holds each kind's registration (a host kind is Swift's: its records reach the host
-- through core_user_record_inbox, read by UserRecordChanges and acknowledged by AckUserRecords). User content:
-- carried over, so a schema bump neither loses a waiting change nor starts the sync over.
-- Schema 31 (#76): every record belongs to one membership, named by its Node (node_id, lowercase). In the outbox and
-- the re-pull, '' is the person's personal membership's Node, whichever it is when the change goes; in the remote
-- state, the statuses and the inbox a row names the Node it came from, and a carried row without one ('') is
-- forgotten at the first pass (userrecords.StoreState), so every Node starts its history over.
-- Schema 32 (#82): an outbox change may be held until available_at (NULL: send now): a mail_rule_apply.v1 request
-- during its Undo window.

CREATE TABLE core_user_record_outbox (
    kind TEXT NOT NULL,
    record_id TEXT NOT NULL,
    operation_id TEXT NOT NULL UNIQUE,
    payload BLOB,
    queued_seq INTEGER NOT NULL,
    base_revision INTEGER CHECK (base_revision IS NULL OR base_revision >= 0),
    scope TEXT NOT NULL DEFAULT 'member' CHECK (scope IN ('member', 'tenant')),
    node_id TEXT NOT NULL DEFAULT '' CHECK (node_id = lower(node_id)),
    available_at REAL,
    PRIMARY KEY (kind, record_id)
);

CREATE TABLE core_user_record_remote (
    kind TEXT NOT NULL,
    record_id TEXT NOT NULL,
    revision INTEGER NOT NULL,
    deleted INTEGER NOT NULL CHECK (deleted IN (0, 1)),
    parked_payload BLOB,
    scope TEXT NOT NULL DEFAULT 'member' CHECK (scope IN ('member', 'tenant')),
    node_id TEXT NOT NULL DEFAULT '' CHECK (node_id = lower(node_id)),
    PRIMARY KEY (node_id, kind, record_id)
);

CREATE TABLE core_user_record_repull (
    kind TEXT NOT NULL,
    account_ids_json TEXT NOT NULL CHECK (json_valid(account_ids_json)),
    node_id TEXT NOT NULL DEFAULT '' CHECK (node_id = lower(node_id)),
    PRIMARY KEY (kind, node_id)
);

CREATE TABLE core_user_record_sync_state (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    state_json TEXT NOT NULL CHECK (json_valid(state_json))
);

CREATE TABLE core_user_record_kinds (
    kind TEXT PRIMARY KEY NOT NULL,
    active INTEGER NOT NULL CHECK (active IN (0, 1)),
    host INTEGER NOT NULL CHECK (host IN (0, 1)),
    delivered_through INTEGER NOT NULL DEFAULT 0,
    initial_marker INTEGER
);

CREATE TABLE core_user_record_inbox (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    kind TEXT NOT NULL,
    entry TEXT NOT NULL CHECK (entry IN ('record', 'reset', 'initialUpload', 'acknowledged')),
    record_id TEXT,
    revision INTEGER,
    deleted INTEGER CHECK (deleted IS NULL OR deleted IN (0, 1)),
    payload BLOB,
    operation_ids_json TEXT CHECK (operation_ids_json IS NULL OR json_valid(operation_ids_json)),
    node_id TEXT CHECK (node_id IS NULL OR node_id = lower(node_id))
);
CREATE INDEX core_user_record_inbox_kind ON core_user_record_inbox (kind, seq);

-- The Node mailboxes of removed accounts (the app DB's reminder_removed_mailboxes): a reminder_return.v1 for one is
-- remembered as unchanged and keeps no text, rather than parked with its subject and sender.
CREATE TABLE core_reminder_removed_mailboxes (
    logical_mailbox_id TEXT PRIMARY KEY NOT NULL
);
-- P6-u1 block ends here.

-- P6-j block starts here (schema 13). The local job runner's jobs (phase 6 plan, decision 10; core/engine/jobs): one
-- row per job, by the host's job ID. kind is undoSend (decision 13), directSnooze / directRemind (decision 19,
-- P6-d1g), directSendLater / directFollowUp (CR-11) or approvedDelivery / denySend (CR-4, schema 28: a send
-- request's approval decision); payload_json is the kind's payload. due_at is when the job is due (lateness counts from it); run_at is
-- when the runner next takes it (due_at, or a retry's time). state: scheduled (waiting), running (claimed: a crash
-- leaves it so and the next pass claims it again), done, failed (failure_reason, failure_message). attempts counts
-- claims. expected_source_generation is the account's mail source generation the job was decided under (the
-- fence a claim checks). claimed_at is the first claim (when the job began). account_id names the app DB's account,
-- so no foreign key (PurgeAccountMail removes an account's rows). User content (an Undo Send waiting to go out):
-- carried over.

CREATE TABLE core_jobs (
    id TEXT PRIMARY KEY NOT NULL CHECK (length(id) > 0),
    kind TEXT NOT NULL CHECK (kind IN ('undoSend', 'directSnooze', 'directRemind', 'directSendLater', 'directFollowUp', 'approvedDelivery',
        'denySend')),
    account_id TEXT NOT NULL CHECK (length(account_id) > 0),
    due_at REAL NOT NULL,
    run_at REAL NOT NULL,
    payload_json TEXT NOT NULL CHECK (json_valid(payload_json)),
    state TEXT NOT NULL CHECK (state IN ('scheduled', 'running', 'done', 'failed')),
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    expected_source_generation INTEGER CHECK (expected_source_generation IS NULL OR expected_source_generation >= 0),
    created_at REAL NOT NULL,
    claimed_at REAL,
    finished_at REAL,
    failure_reason TEXT,
    failure_message TEXT,
    CHECK ((state = 'failed') = (failure_reason IS NOT NULL)),
    CHECK ((state IN ('done', 'failed')) = (finished_at IS NOT NULL))
);
CREATE INDEX core_jobs_runnable ON core_jobs (run_at, id) WHERE state IN ('scheduled', 'running');
CREATE INDEX core_jobs_account ON core_jobs (account_id, due_at);
-- P6-j block ends here.

-- P6-d1g block starts here (schema 14). A Direct account's snoozes and Remind Me on this device (phase 6 plan,
-- decision 19; core/engine/jobs snooze.go): one core_direct_snoozes row per live directSnooze / directRemind job
-- (job_id is the core_jobs row's ID; no foreign key, so the carry-over copies either table first), with its
-- conversation as the lists group it (conversation_key, NULL until the snoozed message is in the store: a job pulled
-- back from a Node binds when its mail arrives), the account's own addresses at the time (a reply from one wakes
-- nothing), and whether a reply woke it (early_wake, wake_reason 'reply'). core_direct_snoozed_messages are the
-- messages it holds out of the Inbox (the conversation's messages when it was bound, with their Message-IDs for the
-- reminder return): every Inbox list leaves them out (inboxRuleExclusion) until the snooze ends, which deletes both
-- rows. Per device: never synced. User content: carried over.

CREATE TABLE core_direct_snoozes (
    job_id TEXT PRIMARY KEY NOT NULL CHECK (length(job_id) > 0),
    account_id TEXT NOT NULL CHECK (length(account_id) > 0),
    conversation_key TEXT,
    own_addresses_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(own_addresses_json)),
    early_wake INTEGER NOT NULL DEFAULT 0 CHECK (early_wake IN (0, 1)),
    wake_reason TEXT CHECK (wake_reason IS NULL OR wake_reason = 'reply'),
    snoozed_at REAL NOT NULL
);
CREATE INDEX core_direct_snoozes_account ON core_direct_snoozes (account_id);

CREATE TABLE core_direct_snoozed_messages (
    job_id TEXT NOT NULL,
    message_id TEXT NOT NULL,
    rfc_message_id TEXT,
    position INTEGER NOT NULL,
    PRIMARY KEY (job_id, message_id)
);
CREATE INDEX core_direct_snoozed_messages_message ON core_direct_snoozed_messages (message_id);
-- P6-d1g block ends here.

-- STO-6 block starts here (schema 18). The carried-orphan record (orphans.go): each message a carry-over's child rows
-- name (core_carried_messages, with the old file's account column) and its copies in the old file
-- (core_carried_copies). The sweep deletes a message's carried rows only once the server is known to have deleted
-- it; a message that comes back, or whose rows go, leaves the record. No foreign keys (the messages are absent). User
-- content: carried over, so a second reset keeps it.

CREATE TABLE core_carried_messages (
    message_id TEXT PRIMARY KEY NOT NULL,
    account_id TEXT
);

CREATE TABLE core_carried_copies (
    message_id TEXT NOT NULL,
    account_id TEXT NOT NULL,
    mailbox_path TEXT NOT NULL,
    uid_validity INTEGER NOT NULL,
    uid INTEGER NOT NULL,
    PRIMARY KEY (message_id, account_id, mailbox_path, uid_validity, uid)
);
CREATE INDEX core_carried_copies_account ON core_carried_copies (account_id, mailbox_path);
-- STO-6 block ends here.

-- Client-runtime A2 block starts here (schema 19). The undo stack (client-runtime design §2.5, O1): one entry per
-- user change that can be undone, newest first, at most 20 per scope, each open 10 minutes. operations are the
-- journal rows it covers (a JSON array of operation IDs); inverse the changes that undo them once they have left (a
-- JSON array of {operationID, intentKind, messageID, folder?}), written when the entry is made from what the queued
-- change recorded. An inverse is journaled as its own intent and never stacked. User content: carried over.

CREATE TABLE undo_entries (
    id TEXT PRIMARY KEY NOT NULL,
    scope TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL DEFAULT '',
    actor TEXT,
    created_at REAL NOT NULL DEFAULT 0,
    expires_at REAL NOT NULL DEFAULT 0,
    state TEXT NOT NULL DEFAULT 'open' CHECK (state IN ('open','undone')),
    operations TEXT NOT NULL DEFAULT '[]',
    inverse TEXT NOT NULL DEFAULT '[]'
);
CREATE INDEX undo_entries_scope_created ON undo_entries (scope, created_at);
-- Client-runtime A2 block ends here.

-- Agent-actions slice 5 block starts here (schema 22). PerformAction's idempotency keys and spent confirmation tokens
-- (core/actions; ClaimActionRequest). action_requests: each key that ran an action, with the fingerprint (SHA-256 hex
-- of the canonical action as executed and its actor) it ran; the same key with another fingerprint is refused, so
-- one key never journals two actions or joins two into one undo entry. action_tokens: each confirmation token (its
-- SHA-256 hex) an approval spent, with the key that spent it and the token's expiry; another key presenting it is
-- refused. Keys are kept 30 days, tokens until their expiry. Carried over (the journal rows the keys name are).

CREATE TABLE action_requests (
    idempotency_key TEXT PRIMARY KEY NOT NULL,
    fingerprint TEXT NOT NULL DEFAULT '',
    created_at REAL NOT NULL DEFAULT 0
);
CREATE INDEX action_requests_created ON action_requests (created_at);

CREATE TABLE action_tokens (
    token_hash TEXT PRIMARY KEY NOT NULL,
    idempotency_key TEXT NOT NULL DEFAULT '',
    expires_at REAL NOT NULL DEFAULT 0
);
-- Agent-actions slice 5 block ends here.

-- Conversation-state slice 5 block starts here (schema 23; docs/plans/2026-11-19-conversation-state-design.md §3.3,
-- §5.1). Conversation objects (conversation-objects-v1; core/policy/convobjects): per-member and shared state filed
-- on a conversation's anchor (conversation_key) with its key set at write time (keys_json: a JSON array of at most 32
-- keys, the anchor first). A view shows an object when its keys meet the conversation's key set; nothing is re-keyed.
-- scope_id is the logical mailbox (43 base64url characters), object_id the object's ID (s. single-valued, a. append),
-- revision an opaque decimal compared for equality only ('0' before the first write), payload the kind's own JSON,
-- actor the #24 actor's JSON (NULL until #24), deleted a tombstone. Times are Unix seconds.
--   - core_conversation_state: the Direct-local objects (principal self, this device only; the design's §3.6).
--     Durable, carried over.
--   - core_conversation_objects: the objects the device's Nodes let it read, by node_id. A cache: re-pulled from the
--     Node from cursor 0 (core_conversation_object_sync).
--   - core_conversation_object_sync: the changes cursor per (Node, scope). A cache: a reset pulls from 0.
--   - core_conversation_object_outbox: the device's unsent object writes (node_id empty for a Direct-local one): the
--     write's envelope (payload, conversation-object-write.v1) and the revision it is based on (base_revision, '0'
--     creates), under the operation ID its retries reuse. Durable, carried over.

CREATE TABLE core_conversation_state (
    scope_id TEXT NOT NULL CHECK (length(scope_id) = 43),
    object_id TEXT NOT NULL CHECK (substr(object_id, 1, 2) IN ('s.', 'a.')),
    conversation_key TEXT NOT NULL,
    keys_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(keys_json) AND json_type(keys_json) = 'array'),
    object_kind TEXT NOT NULL,
    owner TEXT NOT NULL,
    visibility TEXT NOT NULL CHECK (visibility IN ('owner', 'scope')),
    revision TEXT NOT NULL DEFAULT '0',
    payload BLOB NOT NULL DEFAULT x'',
    actor TEXT,
    deleted INTEGER NOT NULL DEFAULT 0 CHECK (deleted IN (0, 1)),
    created_at REAL NOT NULL DEFAULT 0,
    updated_at REAL NOT NULL DEFAULT 0,
    PRIMARY KEY (scope_id, object_id)
);
CREATE INDEX core_conversation_state_key ON core_conversation_state (conversation_key);

CREATE TABLE core_conversation_objects (
    node_id TEXT NOT NULL,
    scope_id TEXT NOT NULL CHECK (length(scope_id) = 43),
    object_id TEXT NOT NULL CHECK (substr(object_id, 1, 2) IN ('s.', 'a.')),
    conversation_key TEXT NOT NULL,
    keys_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(keys_json) AND json_type(keys_json) = 'array'),
    object_kind TEXT NOT NULL,
    owner TEXT NOT NULL,
    visibility TEXT NOT NULL CHECK (visibility IN ('owner', 'scope')),
    revision TEXT NOT NULL DEFAULT '0',
    payload BLOB NOT NULL DEFAULT x'',
    actor TEXT,
    deleted INTEGER NOT NULL DEFAULT 0 CHECK (deleted IN (0, 1)),
    created_at REAL NOT NULL DEFAULT 0,
    updated_at REAL NOT NULL DEFAULT 0,
    PRIMARY KEY (scope_id, object_id)
);
CREATE INDEX core_conversation_objects_key ON core_conversation_objects (conversation_key);
CREATE INDEX core_conversation_objects_node ON core_conversation_objects (node_id, scope_id);

CREATE TABLE core_conversation_object_sync (
    node_id TEXT NOT NULL,
    scope_id TEXT NOT NULL CHECK (length(scope_id) = 43),
    cursor TEXT NOT NULL DEFAULT '0',
    updated_at REAL NOT NULL DEFAULT 0,
    PRIMARY KEY (node_id, scope_id)
);

CREATE TABLE core_conversation_object_outbox (
    scope_id TEXT NOT NULL CHECK (length(scope_id) = 43),
    object_id TEXT NOT NULL CHECK (substr(object_id, 1, 2) IN ('s.', 'a.')),
    node_id TEXT NOT NULL DEFAULT '',
    base_revision TEXT NOT NULL DEFAULT '0',
    payload BLOB NOT NULL,
    operation_id TEXT NOT NULL UNIQUE,
    queued_at REAL NOT NULL DEFAULT 0,
    PRIMARY KEY (scope_id, object_id)
);
-- Conversation-state slice 5 block ends here.

-- Agent-actions slice 7 block starts here (schema 24; agent-actions design §8, owner decision 2026-11-21). The local
-- agent grants (team-foundations design §2.5's agent-grant.v1 as the core keeps it; core/agentgrants, core/actions):
-- each MCP client a person approved, by grant_id (derived from IssueAgentGrant's idempotency key; issue_fingerprint is
-- the SHA-256 hex of that request, so a retry answers the same grant). agent_key is the client's P-256 public key
-- (SEC1 uncompressed, 65 bytes), capabilities a JSON array of classes, logical_mailbox_ids a JSON array (NULL: every
-- mailbox). issued_by and revoked_by are actor JSON. last_sequence is the highest signed-request sequence accepted
-- (each request names one above it), last_used_at when. Times are Unix seconds. Durable, carried over: a grant a
-- person approved, and the sequence that keeps its signed requests from running twice, outlive a bump.

CREATE TABLE agent_grants (
    grant_id TEXT PRIMARY KEY NOT NULL,
    issue_fingerprint TEXT NOT NULL DEFAULT '',
    label TEXT NOT NULL DEFAULT '',
    client_name TEXT NOT NULL DEFAULT '',
    agent_key BLOB NOT NULL DEFAULT x'',
    capabilities TEXT NOT NULL DEFAULT '[]',
    logical_mailbox_ids TEXT,
    not_before REAL NOT NULL DEFAULT 0,
    expires_at REAL NOT NULL DEFAULT 0,
    issued_at REAL NOT NULL DEFAULT 0,
    issued_by TEXT NOT NULL DEFAULT '{}',
    revoked_at REAL,
    revoked_by TEXT,
    last_sequence INTEGER NOT NULL DEFAULT 0 CHECK (last_sequence >= 0),
    last_used_at REAL
);
CREATE INDEX agent_grants_key ON agent_grants (agent_key);
-- Agent-actions slice 7 block ends here.

-- Agent-actions #71 block starts here (schema 26; agent-actions design §4.2's queue verdict, §14). The approval queue:
-- each change a PerformAction's queue verdict held for a person's answer (core/actions Hold and Answer), by
-- approval_id (derived from the request's idempotency key; fingerprint the SHA-256 hex of the action and actor it
-- held, so a retry holds it once). action is the mail-actions-v1 action as proposed, actor and answered_by actor JSON,
-- owner the grant ID it acts under ('' for the app's own runner: the per-owner bound), context the request's context
-- JSON, card the policy's card JSON, account_ids the targets' accounts JSON, expected_sources the request's
-- expectedSources JSON. state: waiting, approved, denied, expired, refused; selection the targets a person kept
-- (JSON), result the approved run's ActionResult JSON, refusal the reason a re-decision refused it, run_key the
-- idempotency key the approved run takes (an HMAC of the approval under the executor's key, written with the approval
-- and kept so a retry, after a restart too, runs under it; never listed). Times are Unix seconds. Durable, carried
-- over: a held change and a person's answer outlive a bump. action_approval_keys: the other requests' keys whose
-- identical proposal (the same owner and action) was held while one waited, each answering that approval
-- (approval_key the ID the key derives, fingerprint what it held).

CREATE TABLE action_approvals (
    approval_id TEXT PRIMARY KEY NOT NULL,
    fingerprint TEXT NOT NULL DEFAULT '',
    action_id TEXT NOT NULL DEFAULT '',
    action TEXT NOT NULL DEFAULT '{}',
    actor TEXT NOT NULL DEFAULT '{}',
    owner TEXT NOT NULL DEFAULT '',
    grant_label TEXT,
    reason TEXT,
    context TEXT NOT NULL DEFAULT '{}',
    card TEXT NOT NULL DEFAULT '{}',
    account_ids TEXT NOT NULL DEFAULT '[]',
    expected_sources TEXT,
    undo_title TEXT,
    undo_window_ms INTEGER,
    created_at REAL NOT NULL DEFAULT 0,
    expires_at REAL NOT NULL DEFAULT 0,
    state TEXT NOT NULL DEFAULT 'waiting' CHECK (state IN ('waiting', 'approved', 'denied', 'expired', 'refused')),
    answered_at REAL,
    answered_by TEXT,
    selection TEXT,
    result TEXT,
    refusal TEXT,
    run_key TEXT
);
CREATE INDEX action_approvals_waiting ON action_approvals (state, owner);
CREATE INDEX action_approvals_created ON action_approvals (created_at);

CREATE TABLE action_approval_keys (
    approval_key TEXT PRIMARY KEY NOT NULL,
    approval_id TEXT NOT NULL DEFAULT '',
    fingerprint TEXT NOT NULL DEFAULT ''
);
CREATE INDEX action_approval_keys_approval ON action_approval_keys (approval_id);
-- Agent-actions #71 block ends here.

-- CR-3 block starts here (schema 27). The account registry (core-account-registry design §2.2): one row per mail
-- account on this device, which the account engine (core/engine/accounts) loads at open instead of being handed it
-- by the host. No secret and no secret ref is stored: a ref is derived from (account_id, auth_kind) (§2.3). scope is
-- 'personal' or the team tenant ID the acc2_ ID was hashed under (conversation-state §2.4). No foreign key to
-- account_mail_sources (#26 forbids narrowing a durable table); one transaction writes both rows. User content:
-- carried over. Schema 29 (CR-5): an account that came through the Sync Node (origin 'node') and was never signed in
-- here knows no server: its imap_host and smtp_host are empty, and its ports and securities are placeholders nothing
-- reads (993 ssl, 465 implicitTLS).

CREATE TABLE core_accounts (
    account_id TEXT PRIMARY KEY NOT NULL CHECK (length(account_id) > 0),
    scope TEXT NOT NULL DEFAULT 'personal' CHECK (length(scope) > 0),
    email TEXT NOT NULL CHECK (length(email) > 0),
    display_name TEXT NOT NULL DEFAULT '',
    username TEXT NOT NULL CHECK (length(username) > 0),
    auth_kind TEXT NOT NULL CHECK (auth_kind IN ('password', 'oauthGoogle', 'oauthMicrosoft')),
    auth_state TEXT NOT NULL DEFAULT 'ok' CHECK (auth_state IN ('ok', 'needsSignIn')),
    imap_host TEXT NOT NULL CHECK (length(imap_host) > 0 OR origin = 'node'),
    imap_port INTEGER NOT NULL CHECK (imap_port BETWEEN 1 AND 65535),
    imap_security TEXT NOT NULL CHECK (imap_security IN ('ssl', 'startTLS', 'onThisMac')),
    smtp_host TEXT NOT NULL CHECK (length(smtp_host) > 0 OR origin = 'node'),
    smtp_port INTEGER NOT NULL CHECK (smtp_port BETWEEN 1 AND 65535),
    smtp_security TEXT NOT NULL CHECK (smtp_security IN ('implicitTLS', 'startTLS', 'onThisMac')),
    sent_mailbox TEXT,
    origin TEXT NOT NULL DEFAULT 'device' CHECK (origin IN ('device', 'node')),
    created_at REAL NOT NULL,
    updated_at REAL NOT NULL
);

-- An account deletion under way (replaces the app DB's account_deletion_intents and its core_purge_json): written
-- before anything is removed and deleted last, so a deletion a crash interrupted is finished at the next open.
-- secret_kinds_json is the JSON array of the device secret kinds still to delete; purge_json is PurgeAccountMail's
-- result once it ran (NULL before).
CREATE TABLE core_account_deletions (
    account_id TEXT PRIMARY KEY NOT NULL CHECK (length(account_id) > 0),
    source_generation INTEGER CHECK (source_generation IS NULL OR source_generation >= 0),
    secret_kinds_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(secret_kinds_json) AND json_type(secret_kinds_json) = 'array'),
    purge_json TEXT CHECK (purge_json IS NULL OR json_valid(purge_json)),
    created_at REAL NOT NULL
);
-- CR-3 block ends here.

-- TF-14 block starts here (schema 30; team-foundations design 2.7, #24). The core's activity log (activity.go): one
-- row per target of every mutation the core accepted, never content. seq orders it (AUTOINCREMENT: a pruned seq never
-- comes back); at is whole seconds since 1970, UTC; the actor is the device (the principal ID is the carried
-- core_store_meta key client.carried.activity.device-id) with the request's origin, run and surface. account_id is ''
-- for a draft owned by no account; thread_id the conversation when known. Append-only: no row is ever updated; rows
-- go only past the 400-day retention and with their account (PurgeAccountMail). One operation's entry for a target is
-- written once (core_activity_operation), so a retried request logs nothing twice.
CREATE TABLE core_activity (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id TEXT NOT NULL DEFAULT '',
    thread_id TEXT,
    at INTEGER NOT NULL CHECK (at > 0),
    origin TEXT NOT NULL CHECK (origin IN ('human', 'agent', 'rule', 'schedule')),
    run_id TEXT CHECK (run_id IS NULL OR length(run_id) BETWEEN 1 AND 128),
    surface TEXT CHECK (surface IS NULL OR length(surface) BETWEEN 1 AND 32),
    action TEXT NOT NULL CHECK (length(action) BETWEEN 3 AND 64),
    target_kind TEXT NOT NULL CHECK (length(target_kind) BETWEEN 1 AND 32),
    target_id TEXT NOT NULL CHECK (length(target_id) BETWEEN 1 AND 512),
    logical_mailbox_id TEXT,
    result TEXT NOT NULL CHECK (result IN ('applied', 'rejected', 'conflicted', 'uncertain')),
    operation_id TEXT,
    undo_of TEXT
);
CREATE UNIQUE INDEX core_activity_operation ON core_activity (operation_id, action, target_kind, target_id)
    WHERE operation_id IS NOT NULL;
CREATE INDEX core_activity_account ON core_activity (account_id, seq);
CREATE INDEX core_activity_thread ON core_activity (thread_id, seq) WHERE thread_id IS NOT NULL;
CREATE INDEX core_activity_at ON core_activity (at);
CREATE INDEX core_activity_target ON core_activity (target_kind, target_id, seq);
CREATE TRIGGER core_activity_append_only
BEFORE UPDATE ON core_activity
BEGIN
    SELECT RAISE(ABORT, 'core_activity is append-only');
END;
-- TF-14 block ends here.

-- #46 block starts here (schema 33). A Node account's bulk intent (core/nodeclient/router bulk_intent.go): one batch
-- change of one kind over many messages of one Node account goes to its Node as one bulk_mail job, while each message
-- keeps its own journal row (its presentation, undo, ordering and outcome are the row's). mail_intent_bulk_jobs is
-- the job: its Node job ID, its stable idempotency key (a retry after a lost answer posts the same bytes, so the Node
-- holds one job), the signed schedule_job once it is begun, and its state: pending (inside the undo window),
-- dispatching (signed, its answer not read), submitted (the Node took it; its outcomes are read until each member
-- ended), then done, failed, cancelled (every member was undone before it left) or dissolved (it never left: its
-- members went on as single changes). mail_intent_bulk_members ties each journal row to its job, with the Node
-- messages the job names for it (a JSON array, set when the job is begun); a member whose row is gone is never read
-- (the reads join the journal). Removing an account removes its jobs. Not recoverable: carried over.
CREATE TABLE mail_intent_bulk_jobs (
    job_id TEXT PRIMARY KEY NOT NULL CHECK (length(job_id) BETWEEN 1 AND 128),
    account_id TEXT NOT NULL DEFAULT '',
    kind TEXT NOT NULL DEFAULT 'archive' CHECK (kind IN ('mark_read','mark_unread','archive','delete','move')),
    folder TEXT CHECK (folder IS NULL OR (kind IN ('archive','move') AND length(folder) BETWEEN 1 AND 1024)),
    idempotency_key TEXT NOT NULL DEFAULT '' UNIQUE
        CHECK (length(idempotency_key) = 36 AND idempotency_key = lower(idempotency_key)),
    state TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending','dispatching','submitted','done','failed','cancelled','dissolved')),
    canonical_operation BLOB CHECK (canonical_operation IS NULL OR length(canonical_operation) BETWEEN 1 AND 1048576),
    not_before REAL,
    next_read_at REAL,
    created_at REAL NOT NULL DEFAULT 0,
    updated_at REAL NOT NULL DEFAULT 0,
    CHECK (kind != 'move' OR folder IS NOT NULL),
    CHECK (state NOT IN ('dispatching','submitted') OR canonical_operation IS NOT NULL)
);
CREATE INDEX mail_intent_bulk_jobs_account_state ON mail_intent_bulk_jobs (account_id, state);
CREATE TABLE mail_intent_bulk_members (
    operation_id TEXT PRIMARY KEY NOT NULL,
    job_id TEXT NOT NULL DEFAULT '' REFERENCES mail_intent_bulk_jobs(job_id) ON DELETE CASCADE,
    node_message_ids TEXT CHECK (node_message_ids IS NULL OR json_valid(node_message_ids))
);
CREATE INDEX mail_intent_bulk_members_job ON mail_intent_bulk_members (job_id);
-- #46 block ends here.
-- ST-10 block starts here (schema 34). Account purges (account_purge.go, issue #65): core_account_purges holds each
-- account whose purge is pending, from the hide step that removes everything of it but its mail to the last batch
-- that removes its mail; every read of mail leaves its rows out while it is there (account_hide.go).
-- core_account_purge_messages logs each message a purge removed (preserved 0) or moved to another account that holds
-- it (preserved 1), batch by batch, until a PurgeAccountMail of the account reports them: a purge a crash or a
-- failure interrupted reports, on its next call, what every run removed. Durable: carried over, so a bump or reset
-- meanwhile resumes the purge and keeps its log.

CREATE TABLE core_account_purges (
    account_id TEXT PRIMARY KEY NOT NULL,
    started_at REAL NOT NULL
);

CREATE TABLE core_account_purge_messages (
    account_id TEXT NOT NULL,
    message_id TEXT NOT NULL,
    preserved INTEGER NOT NULL CHECK (preserved IN (0, 1)),
    PRIMARY KEY (account_id, message_id)
) WITHOUT ROWID;
-- ST-10 block ends here.
`

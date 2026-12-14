package calendarsqlite

import (
	"fmt"
	"sort"
	"strings"
)

// Two table groups share core-calendar.sqlite (phase 7 plan, decision 6). They live in one file, not two, because a
// step's transition and the projection it changes commit in one transaction, and SQLite doesn't make a transaction
// atomic across attached WAL files.
//
// The cache group (CalendarCacheSchemaVersion) is everything the calendar can fetch again: the collections, the
// provider resources and their projected events, the UID index and the invitation links, the sync checkpoints, the
// invitations and their parts and discovery markers (and, from P7-n1, the Node window cache). A file with another
// cache version drops every table outside the durable group and recreates the cache group; the calendar resyncs.
// Mail is never touched.
//
// The durable group (CalendarOpsSchemaVersion) is what the user chose or started and the provider can't give back:
// the connections (the generation fence every step is admitted under; a step whose connection row is gone could never
// run or settle), the setup and disconnect journals, the operation journal and its aliases (and, from P7-n1/P7-e1,
// the Node accounts' intent ledger and the iMIP outbox links). It only ever migrates additively: each version's
// statements add tables, columns with defaults, indexes or triggers, never drop or narrow one, so no schema change
// ever drops a durable row, and a file a newer build wrote stays readable by an older one. Step states are checked
// in Go (core/calendar/storerules), not by CHECK constraints, so a new state (P7-e1's queued) needs no table rebuild.
//
// Other files of this package add their tables from init: addCacheTables for cache tables (with a
// CalendarCacheSchemaVersion bump in this file), addOpsMigration for a durable version (with a
// CalendarOpsSchemaVersion bump).

// CalendarCacheSchemaVersion is the cache group's version. A mismatch drops and recreates only the cache tables.
const CalendarCacheSchemaVersion = 4

// CalendarOpsSchemaVersion is the durable group's version: opsMigrations has one entry per version, 1…this.
const CalendarOpsSchemaVersion = 8

// metaDDL is the file's own table: cache_version, ops_version and epoch (the mail file's epoch this file belongs to).
const metaDDL = `CREATE TABLE IF NOT EXISTS calendar_store_meta (key TEXT PRIMARY KEY NOT NULL, value TEXT NOT NULL) WITHOUT ROWID;`

const metaTable = "calendar_store_meta"

// cacheDDL creates the cache group, parents first. Times are Unix nanoseconds (UTC).
var cacheDDL = []string{`
CREATE TABLE calendar_collections (
 account_id TEXT NOT NULL, connection_id TEXT NOT NULL, id TEXT NOT NULL CHECK(length(id) BETWEEN 1 AND 512),
 resource_url TEXT NOT NULL, name TEXT NOT NULL, color TEXT NOT NULL, timezone TEXT NOT NULL,
 writable INTEGER NOT NULL, scheduling INTEGER NOT NULL, sync_collection INTEGER NOT NULL,
 unreadable INTEGER NOT NULL DEFAULT 0, sync_blocked TEXT NOT NULL DEFAULT '' CHECK(length(CAST(sync_blocked AS BLOB))<=64),
 PRIMARY KEY(account_id,connection_id,id), UNIQUE(account_id,id),
 FOREIGN KEY(account_id,connection_id) REFERENCES calendar_connections(account_id,id) ON DELETE CASCADE
) WITHOUT ROWID;
CREATE TABLE calendar_resources (
 account_id TEXT NOT NULL, connection_id TEXT NOT NULL, calendar_id TEXT NOT NULL,
 provider_id TEXT NOT NULL CHECK(length(CAST(provider_id AS BLOB)) BETWEEN 1 AND 4096),
 provider_kind TEXT NOT NULL CHECK(provider_kind IN ('google','caldav')),
 original_bytes BLOB NOT NULL, etag TEXT NOT NULL, schedule_tag TEXT NOT NULL, tombstone INTEGER NOT NULL,
 span_start INTEGER NOT NULL DEFAULT -9223372036854775808, span_end INTEGER NOT NULL DEFAULT 9223372036854775807,
 PRIMARY KEY(account_id,connection_id,calendar_id,provider_id),
 FOREIGN KEY(account_id,connection_id,calendar_id) REFERENCES calendar_collections(account_id,connection_id,id) ON DELETE CASCADE
);
-- The window's read (Resources) selects by account and calendar across connections.
CREATE INDEX calendar_resources_calendar ON calendar_resources(account_id,calendar_id,provider_id);
-- A window's read (WindowResources) selects by account, calendar and span (storerules.ResourceSpan): the resources
-- that end after the window starts, then their start (G5: no full scan of a calendar's history).
CREATE INDEX calendar_resources_window ON calendar_resources(account_id,calendar_id,span_end,span_start);
CREATE TABLE calendar_events (
 account_id TEXT NOT NULL, connection_id TEXT NOT NULL, calendar_id TEXT NOT NULL,
 event_id TEXT NOT NULL, provider_id TEXT NOT NULL, recurrence_id TEXT NOT NULL, event BLOB NOT NULL,
 PRIMARY KEY(account_id,event_id),
 FOREIGN KEY(account_id,connection_id,calendar_id,provider_id) REFERENCES calendar_resources(account_id,connection_id,calendar_id,provider_id) ON DELETE CASCADE
);
CREATE INDEX calendar_events_resource ON calendar_events(account_id,connection_id,calendar_id,provider_id);
CREATE TABLE calendar_sync_generations (
 account_id TEXT NOT NULL, connection_id TEXT NOT NULL, calendar_id TEXT NOT NULL,
 connection_generation INTEGER NOT NULL CHECK(connection_generation>=1),
 revision INTEGER NOT NULL CHECK(revision>=1),
 checkpoint TEXT NOT NULL, completed_at INTEGER NOT NULL, uid_indexed INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(account_id,connection_id,calendar_id),
 FOREIGN KEY(account_id,connection_id,calendar_id) REFERENCES calendar_collections(account_id,connection_id,id) ON DELETE CASCADE
) WITHOUT ROWID;
CREATE INDEX calendar_sync_generations_calendar ON calendar_sync_generations(account_id,calendar_id);
CREATE TABLE calendar_uid_index (
 account_id TEXT NOT NULL, connection_id TEXT NOT NULL, calendar_id TEXT NOT NULL, provider_id TEXT NOT NULL,
 uid TEXT NOT NULL CHECK(length(CAST(uid AS BLOB)) BETWEEN 1 AND 512),
 organizer TEXT NOT NULL CHECK(length(CAST(organizer AS BLOB))<=512),
 recurrence_key TEXT NOT NULL CHECK(length(CAST(recurrence_key AS BLOB))<=128),
 native_recurrence_id TEXT NOT NULL CHECK(length(CAST(native_recurrence_id AS BLOB))<=512),
 recurring INTEGER NOT NULL, cancelled INTEGER NOT NULL, unidentifiable INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(account_id,connection_id,calendar_id,provider_id,uid,organizer,recurrence_key),
 FOREIGN KEY(account_id,connection_id,calendar_id,provider_id) REFERENCES calendar_resources(account_id,connection_id,calendar_id,provider_id) ON DELETE CASCADE
) WITHOUT ROWID;
-- Resolution reads one UID's rows in (calendar, provider, recurrence key) order.
CREATE INDEX calendar_uid_index_lookup ON calendar_uid_index(account_id,connection_id,uid,calendar_id,provider_id,recurrence_key);
CREATE INDEX calendar_uid_index_calendar ON calendar_uid_index(account_id,connection_id,calendar_id,uid);
CREATE TABLE calendar_invitation_events (
 account_id TEXT NOT NULL, connection_id TEXT NOT NULL, calendar_id TEXT NOT NULL, provider_id TEXT NOT NULL,
 message_id TEXT NOT NULL, invitation_id TEXT NOT NULL CHECK(length(CAST(invitation_id AS BLOB)) BETWEEN 1 AND 512),
 uid TEXT NOT NULL CHECK(length(CAST(uid AS BLOB)) BETWEEN 1 AND 512),
 organizer TEXT NOT NULL CHECK(length(CAST(organizer AS BLOB))<=512),
 attendee_address TEXT NOT NULL CHECK(length(CAST(attendee_address AS BLOB))<=512),
 recurrence_key TEXT NOT NULL CHECK(length(CAST(recurrence_key AS BLOB))<=128),
 native_recurrence_id TEXT NOT NULL CHECK(length(CAST(native_recurrence_id AS BLOB))<=512),
 sequence INTEGER NOT NULL CHECK(sequence BETWEEN 0 AND 9007199254740991),
 stamp TEXT NOT NULL CHECK(length(CAST(stamp AS BLOB))<=128),
 PRIMARY KEY(account_id,connection_id,invitation_id,message_id),
 FOREIGN KEY(account_id,connection_id,calendar_id,provider_id) REFERENCES calendar_resources(account_id,connection_id,calendar_id,provider_id) ON DELETE CASCADE
) WITHOUT ROWID;
CREATE INDEX calendar_invitation_events_resource ON calendar_invitation_events(account_id,connection_id,calendar_id,provider_id);
CREATE INDEX calendar_invitation_events_identity ON calendar_invitation_events(account_id,uid,organizer,attendee_address);
CREATE INDEX calendar_invitation_events_message ON calendar_invitation_events(account_id,message_id);
CREATE TABLE calendar_mail_parts (
 account_id TEXT NOT NULL, message_id TEXT NOT NULL, path TEXT NOT NULL CHECK(length(CAST(path AS BLOB)) BETWEEN 1 AND 512),
 method TEXT NOT NULL CHECK(length(CAST(method AS BLOB))<=32), content_type TEXT NOT NULL CHECK(length(CAST(content_type AS BLOB))<=4096),
 payload BLOB CHECK(payload IS NULL OR length(payload)<=2097152),
 PRIMARY KEY(account_id,message_id,path)
);
CREATE TABLE calendar_mail_discovery (
 account_id TEXT NOT NULL, message_id TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('described','discovered','attempted')),
 attempts INTEGER NOT NULL DEFAULT 0 CHECK(attempts BETWEEN 0 AND 32),
 attempted_at INTEGER,
 PRIMARY KEY(account_id,message_id)
) WITHOUT ROWID;
CREATE TABLE calendar_invitations (
 account_id TEXT NOT NULL, message_id TEXT NOT NULL, invitation_id TEXT NOT NULL,
 uid TEXT NOT NULL CHECK(length(CAST(uid AS BLOB))<=512), invitation BLOB NOT NULL CHECK(length(invitation)<=3145728),
 PRIMARY KEY(account_id,message_id,invitation_id)
);
CREATE INDEX calendar_invitations_identity ON calendar_invitations(account_id,uid);
CREATE INDEX calendar_invitations_id ON calendar_invitations(account_id,invitation_id,message_id);
CREATE TABLE calendar_invitation_jobs (
 account_id TEXT NOT NULL, invitation_id TEXT NOT NULL, message_id TEXT NOT NULL,
 state TEXT NOT NULL DEFAULT 'pending' CHECK(state IN ('pending','uncertain','done','review','skipped')),
 PRIMARY KEY(account_id,invitation_id),
 FOREIGN KEY(account_id,message_id,invitation_id) REFERENCES calendar_invitations(account_id,message_id,invitation_id) ON DELETE CASCADE
) WITHOUT ROWID;
CREATE INDEX calendar_invitation_jobs_state ON calendar_invitation_jobs(account_id,state);
CREATE INDEX calendar_invitation_jobs_message ON calendar_invitation_jobs(account_id,message_id,invitation_id);
-- The identity (fingerprint of the account's verified addresses) a message's stored leaves were last ingested against
-- (calendar.InvitationSettlementStore): another one now makes its stored invitations unsettled. Cache version 4: a
-- store an earlier G5 build opened at version 3 has no such table, so the bump rebuilds it.
CREATE TABLE calendar_invitation_ingests (
 account_id TEXT NOT NULL, message_id TEXT NOT NULL, identity TEXT NOT NULL,
 PRIMARY KEY(account_id,message_id)
) WITHOUT ROWID;
`}

// opsMigrations are the durable group's versions: opsMigrations[v] takes a file from version v-1 to v. Additive
// only (see above). Every statement is idempotent (IF NOT EXISTS), so a version that partly ran before a crash runs
// again whole.
var opsMigrations = map[int]string{
	1: `
CREATE TABLE IF NOT EXISTS calendar_connections (
 account_id TEXT NOT NULL, id TEXT NOT NULL,
 generation INTEGER NOT NULL CHECK(generation>=1),
 enabled INTEGER NOT NULL,
 provider_kind TEXT NOT NULL,
 endpoint TEXT NOT NULL DEFAULT '', username TEXT NOT NULL DEFAULT '',
 sending_mailbox BLOB, attendee_address TEXT NOT NULL DEFAULT '',
 delivery_owner TEXT NOT NULL,
 PRIMARY KEY(account_id,id)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS calendar_setup (
 account_id TEXT NOT NULL,
 operation_id TEXT NOT NULL CHECK(length(operation_id) BETWEEN 1 AND 128),
 connection_id TEXT NOT NULL,
 expected_generation INTEGER NOT NULL,
 generation INTEGER NOT NULL CHECK(generation BETWEEN 1 AND 9007199254740991),
 trust_epoch INTEGER NOT NULL CHECK(trust_epoch>0),
 authorization_digest BLOB CHECK(authorization_digest IS NULL OR length(authorization_digest)=32),
 request_digest BLOB NOT NULL CHECK(length(request_digest)=32),
 state TEXT NOT NULL,
 terminal_result BLOB CHECK(terminal_result IS NULL OR length(terminal_result)<=1048576),
 PRIMARY KEY(account_id,operation_id),
 FOREIGN KEY(account_id,connection_id) REFERENCES calendar_connections(account_id,id) ON DELETE CASCADE
) WITHOUT ROWID;
CREATE UNIQUE INDEX IF NOT EXISTS calendar_setup_code ON calendar_setup(account_id,authorization_digest) WHERE authorization_digest IS NOT NULL;
CREATE INDEX IF NOT EXISTS calendar_setup_connection ON calendar_setup(account_id,connection_id,state);
CREATE TABLE IF NOT EXISTS calendar_disconnect (
 account_id TEXT NOT NULL,
 operation_id TEXT NOT NULL CHECK(length(operation_id) BETWEEN 1 AND 128),
 connection_id TEXT NOT NULL,
 generation INTEGER NOT NULL,
 trust_epoch INTEGER NOT NULL,
 request_digest BLOB NOT NULL CHECK(length(request_digest)=32),
 result BLOB NOT NULL,
 PRIMARY KEY(account_id,operation_id),
 FOREIGN KEY(account_id,connection_id) REFERENCES calendar_connections(account_id,id) ON DELETE CASCADE
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS calendar_operations (
 account_id TEXT NOT NULL, operation_id TEXT NOT NULL CHECK(length(operation_id) BETWEEN 1 AND 128),
 connection_id TEXT NOT NULL,
 connection_generation INTEGER NOT NULL CHECK(connection_generation>=1),
 request_digest BLOB NOT NULL CHECK(length(request_digest)=32), command BLOB NOT NULL, request_body BLOB NOT NULL,
 delivery_owner TEXT NOT NULL,
 calendar_state TEXT NOT NULL, delivery_state TEXT NOT NULL,
 result_code TEXT NOT NULL DEFAULT '', event_id TEXT NOT NULL, revision TEXT NOT NULL DEFAULT '',
 lease_owner TEXT, lease_until INTEGER,
 created_at INTEGER NOT NULL,
 resolved_event BLOB CHECK(resolved_event IS NULL OR length(resolved_event)<=65536),
 frozen_operation BLOB CHECK(frozen_operation IS NULL OR length(frozen_operation)<=12582912),
 intent_digest BLOB, hidden_provider_id TEXT,
 sent_copy TEXT NOT NULL DEFAULT '',
 attempts INTEGER NOT NULL DEFAULT 0 CHECK(attempts>=0),
 reconcile_attempts INTEGER NOT NULL DEFAULT 0 CHECK(reconcile_attempts>=0),
 payload_scrubbed INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(account_id,operation_id),
 CHECK((lease_owner IS NULL)=(lease_until IS NULL)),
 CHECK((frozen_operation IS NULL AND intent_digest IS NULL) OR (frozen_operation IS NOT NULL AND length(intent_digest)=32)),
 CHECK(hidden_provider_id IS NULL OR length(CAST(hidden_provider_id AS BLOB)) BETWEEN 1 AND 4096),
 FOREIGN KEY(account_id,connection_id) REFERENCES calendar_connections(account_id,id) ON DELETE CASCADE
);
-- ClaimPending's walk: the work index holds only operations a worker may still claim, oldest first.
CREATE INDEX IF NOT EXISTS calendar_operations_work ON calendar_operations(created_at,operation_id)
 WHERE frozen_operation IS NOT NULL AND (calendar_state IN ('pending','in_flight','uncertain') OR delivery_state IN ('pending','in_flight'));
CREATE INDEX IF NOT EXISTS calendar_operations_intent ON calendar_operations(account_id,intent_digest,created_at);
CREATE INDEX IF NOT EXISTS calendar_operations_hidden ON calendar_operations(account_id,connection_id,hidden_provider_id) WHERE hidden_provider_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS calendar_operations_connection ON calendar_operations(account_id,connection_id,connection_generation);
CREATE INDEX IF NOT EXISTS calendar_operations_created ON calendar_operations(account_id,created_at);
CREATE TABLE IF NOT EXISTS calendar_operation_aliases (
 account_id TEXT NOT NULL, operation_id TEXT NOT NULL CHECK(length(operation_id) BETWEEN 1 AND 128),
 canonical_id TEXT NOT NULL, request_digest BLOB NOT NULL CHECK(length(request_digest)=32),
 PRIMARY KEY(account_id,operation_id),
 FOREIGN KEY(account_id,canonical_id) REFERENCES calendar_operations(account_id,operation_id) ON DELETE CASCADE
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS calendar_operation_aliases_canonical ON calendar_operation_aliases(account_id,canonical_id);
-- An admitted operation's identity and frozen intent never change; a scrub (disconnect) only ever removes payloads.
CREATE TRIGGER IF NOT EXISTS calendar_operation_immutable BEFORE UPDATE ON calendar_operations
WHEN NEW.account_id IS NOT OLD.account_id OR NEW.operation_id IS NOT OLD.operation_id OR NEW.connection_id IS NOT OLD.connection_id
 OR NEW.connection_generation IS NOT OLD.connection_generation OR NEW.request_digest IS NOT OLD.request_digest
 OR NEW.command IS NOT OLD.command OR NEW.request_body IS NOT OLD.request_body OR NEW.delivery_owner IS NOT OLD.delivery_owner
 OR NEW.created_at IS NOT OLD.created_at OR NEW.resolved_event IS NOT OLD.resolved_event
 OR NEW.intent_digest IS NOT OLD.intent_digest OR NEW.hidden_provider_id IS NOT OLD.hidden_provider_id
 OR (OLD.payload_scrubbed AND NOT NEW.payload_scrubbed)
 OR (NEW.frozen_operation IS NOT OLD.frozen_operation AND (OLD.payload_scrubbed OR NOT NEW.payload_scrubbed OR NEW.frozen_operation IS NULL))
BEGIN SELECT RAISE(ABORT, 'immutable calendar operation'); END;
`,
	// 2: the claim's work index narrows to what a claim can return (P7-s1 follow-up S6): an uncertain write whose
	// reconcile attempts are used up (12, calendar.MaxReconcileAttempts; TestClaimIndexMatchesTheReconcileBound) and
	// a disconnected connection's kept work (payload_scrubbed: retireConnection scrubs every row it keeps and bumps
	// the generation, so the claim's generation fence never admits it again) stay out of it, so a claim no longer
	// walks them. calendar_operations_work goes: no build that reads it shipped (nothing opened the calendar file
	// before P7-b1/u1). UnsettledSteps counts through partial indexes of the steps in flight.
	// Also the carry-over's own bookkeeping (carryover.go). Erasures are the accounts (message_id '') and messages
	// erased while a moved-aside file still waited for its carry-over: the copy skips their rows. Failures count
	// each moved-aside file's failed copies; past maxCarryOverAttempts the file is kept aside for good (kept names
	// where) and the copy isn't tried again.
	2: `
DROP INDEX IF EXISTS calendar_operations_work;
CREATE INDEX IF NOT EXISTS calendar_operations_claim ON calendar_operations(created_at,operation_id)
 WHERE frozen_operation IS NOT NULL AND NOT payload_scrubbed AND (calendar_state IN ('pending','in_flight') OR (calendar_state='uncertain' AND reconcile_attempts<12) OR (calendar_state='confirmed' AND delivery_state IN ('pending','in_flight')));
CREATE INDEX IF NOT EXISTS calendar_operations_calendar_in_flight ON calendar_operations(account_id) WHERE calendar_state='in_flight';
CREATE INDEX IF NOT EXISTS calendar_operations_delivery_in_flight ON calendar_operations(account_id) WHERE delivery_state='in_flight';
CREATE INDEX IF NOT EXISTS calendar_setup_in_flight ON calendar_setup(account_id) WHERE state='in_flight';
CREATE TABLE IF NOT EXISTS calendar_carry_over_erasures (
 account_id TEXT NOT NULL, message_id TEXT NOT NULL,
 PRIMARY KEY(account_id,message_id)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS calendar_carry_over_failures (
 aside TEXT NOT NULL PRIMARY KEY, attempts INTEGER NOT NULL CHECK(attempts>=1), last_error TEXT NOT NULL,
 kept TEXT, failed_at INTEGER NOT NULL
) WITHOUT ROWID;
`,
}

// opsTables are the durable group's tables, parents first: never dropped by a cache change, carried over by a
// reset. Every table a migration creates is listed (TestDurableTablesAreListed).
var opsTables = []string{
	"calendar_connections", "calendar_setup", "calendar_disconnect", "calendar_operations", "calendar_operation_aliases",
	erasuresTable, "calendar_carry_over_failures",
}

// addCacheTables adds a cache table group's DDL from another file's init (P7-n1's node_cache.go).
func addCacheTables(ddl string) { cacheDDL = append(cacheDDL, ddl) }

// addOpsMigration adds a durable version's statements and tables from another file's init.
func addOpsMigration(version int, ddl string, tables ...string) {
	if _, ok := opsMigrations[version]; ok {
		panic(fmt.Sprintf("calendarsqlite: ops migration %d registered twice", version))
	}
	opsMigrations[version] = ddl
	opsTables = append(opsTables, tables...)
}

// isOpsTable reports a durable table (or the meta table): what a cache change keeps.
func isOpsTable(name string) bool {
	if name == metaTable {
		return true
	}
	for _, t := range opsTables {
		if t == name {
			return true
		}
	}
	return false
}

// opsVersions are the registered durable versions, ascending.
func opsVersions() []int {
	versions := make([]int, 0, len(opsMigrations))
	for v := range opsMigrations {
		versions = append(versions, v)
	}
	sort.Ints(versions)
	return versions
}

func cacheSQL() string { return strings.Join(cacheDDL, "\n") }

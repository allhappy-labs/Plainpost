//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/policy/threading"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// P4-f1b: the device's account writes (device_accounts.go), against Swift's semantics (cacheAccountSetup,
// saveSyncPreferences, deleteAccountData + LocalAccountDeletion, markSeen(schedulesDirectFlag: false)).

func changeIDsByKind(t *testing.T, db *DB) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, c := range changeKinds(t, db) {
		out[c.Kind] = append(out[c.Kind], c.IDs...)
	}
	return out
}

func TestCacheAccountSetupWritesInboxAndDirectSourceAndRetries(t *testing.T) {
	db := journalStore(t)
	inbox := map[string]any{"id": "mbx_acc_inbox", "name": "INBOX", "path": "INBOX", "specialUse": `\Inbox`}
	var result CacheAccountSetupResult
	if err := applyJournal(t, db, "CacheAccountSetup", map[string]any{"accountID": "acc", "inbox": inbox, "directSource": true}, &result); err != nil {
		t.Fatal(err)
	}
	if !result.CreatedSource {
		t.Fatal("source not created")
	}
	kind, mode, generation := storedSource(t, db, "acc")
	if kind != "direct" || mode != nil || generation != 1 {
		t.Fatalf("source = %s %v %d", kind, mode, generation)
	}
	if got := mmScalar[string](t, db, `SELECT account_id || path || special_use FROM mailboxes WHERE id = 'mbx_acc_inbox'`); got != `accINBOX\Inbox` {
		t.Fatalf("inbox = %q", got)
	}
	// A retry (the app-DB part didn't finish) keeps the source and succeeds.
	if err := applyJournal(t, db, "CacheAccountSetup", map[string]any{"accountID": "acc", "inbox": inbox, "directSource": true}, &result); err != nil {
		t.Fatal(err)
	}
	if result.CreatedSource {
		t.Fatal("retry created a second source")
	}
	// Another source kind is refused.
	mmExec(t, db, `UPDATE account_mail_sources SET generation = 2 WHERE account_id = 'acc'`)
	wantRefusal(t, applyJournal(t, db, "CacheAccountSetup", map[string]any{"accountID": "acc", "inbox": inbox, "directSource": true}, nil),
		RefusalInvalidMailSource, "moved source")
	// Without a source only the inbox is written.
	if err := applyJournal(t, db, "CacheAccountSetup", map[string]any{"accountID": "acc2",
		"inbox": map[string]any{"id": "mbx_acc2_inbox", "name": "INBOX", "path": "INBOX"}, "directSource": false}, &result); err != nil {
		t.Fatal(err)
	}
	if n := mmScalar[int](t, db, `SELECT COUNT(*) FROM account_mail_sources WHERE account_id = 'acc2'`); n != 0 || result.CreatedSource {
		t.Fatalf("acc2 sources = %d", n)
	}
	if got := changeIDsByKind(t, db)[ChangeAccounts]; fmt.Sprint(got) != "[acc acc acc2]" {
		t.Fatalf("accounts changes = %v", got)
	}
}

// An account added before account_mail_sources existed has no row: the op stores the Direct source
// cacheAccountSetup would have, and leaves every stored row (any kind, generation or mode) as it is.
func TestAdoptImplicitDirectSourcesStoresMissingRowsOnly(t *testing.T) {
	db := journalStore(t)
	inbox := map[string]any{"id": "mbx_set_inbox", "name": "INBOX", "path": "INBOX"}
	if err := applyJournal(t, db, "CacheAccountSetup", map[string]any{"accountID": "set", "inbox": inbox, "directSource": true}, nil); err != nil {
		t.Fatal(err)
	}
	mmExec(t, db, `INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id, provider_identity, generation, mode_changed_at)
		VALUES ('released', 'direct', NULL, NULL, NULL, NULL, 3, 10),
		       ('node', 'node_backed', 'fallback', '30000000-0000-4000-8000-000000000801', 'AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA', 'imap:node@example.com', 4, 10)`)
	before := changeIDsByKind(t, db)

	var result AdoptImplicitDirectSourcesResult
	if err := applyJournal(t, db, "AdoptImplicitDirectSources", map[string]any{
		"accountIDs": []string{"legacy_a", "set", "released", "node", "legacy_b", "legacy_a"},
	}, &result); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(result.AdoptedAccountIDs) != "[legacy_a legacy_b]" {
		t.Fatalf("adopted = %v", result.AdoptedAccountIDs)
	}
	for _, account := range []string{"legacy_a", "legacy_b", "set"} {
		if kind, mode, generation := storedSource(t, db, account); kind != "direct" || mode != nil || generation != 1 {
			t.Fatalf("%s source = %s %v %d", account, kind, mode, generation)
		}
	}
	if kind, _, generation := storedSource(t, db, "released"); kind != "direct" || generation != 3 {
		t.Fatalf("released source = %s %d", kind, generation)
	}
	if kind, mode, generation := storedSource(t, db, "node"); kind != "node_backed" || mode == nil || *mode != "fallback" || generation != 4 {
		t.Fatalf("node source = %s %v %d", kind, mode, generation)
	}
	after := changeIDsByKind(t, db)
	if got := after[ChangeSourceChanged][len(before[ChangeSourceChanged]):]; fmt.Sprint(got) != "[legacy_a legacy_b]" {
		t.Fatalf("source changes = %v", got)
	}
	if got := after[ChangeAccounts][len(before[ChangeAccounts]):]; fmt.Sprint(got) != "[legacy_a legacy_b]" {
		t.Fatalf("accounts changes = %v", got)
	}

	// Once every account has a source the op changes nothing.
	if err := applyJournal(t, db, "AdoptImplicitDirectSources", map[string]any{"accountIDs": []string{"legacy_a", "legacy_b"}}, &result); err != nil {
		t.Fatal(err)
	}
	if len(result.AdoptedAccountIDs) != 0 {
		t.Fatalf("second run adopted %v", result.AdoptedAccountIDs)
	}
	if got := changeIDsByKind(t, db)[ChangeSourceChanged]; len(got) != len(after[ChangeSourceChanged]) {
		t.Fatalf("second run logged %v", got)
	}

	// The adopted source is what a pinned Direct action checks: generation 1 passes, any other is refused.
	one, zero := int64(1), int64(0)
	if err := db.Update(t.Context(), func(tx *sql.Tx) error { return checkSource(t.Context(), tx, "legacy_a", &one) }); err != nil {
		t.Fatalf("pinned generation 1: %v", err)
	}
	if err := db.Update(t.Context(), func(tx *sql.Tx) error { return checkSource(t.Context(), tx, "legacy_a", &zero) }); !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("pinned generation 0: %v", err)
	}

	wantInvalid := func(args map[string]any, label string) {
		t.Helper()
		var invalid *InvalidOpError
		if err := applyJournal(t, db, "AdoptImplicitDirectSources", args, nil); !errors.As(err, &invalid) {
			t.Fatalf("%s: %v", label, err)
		}
	}
	wantInvalid(map[string]any{"accountIDs": []string{}}, "no accounts")
	wantInvalid(map[string]any{"accountIDs": []string{"legacy_c", ""}}, "an empty ID")
	if n := mmScalar[int](t, db, `SELECT COUNT(*) FROM account_mail_sources WHERE account_id = 'legacy_c'`); n != 0 {
		t.Fatal("a refused op wrote a source")
	}
}

func TestSaveSyncPreferencesUpsertsWhatTheEngineReads(t *testing.T) {
	db := journalStore(t)
	for _, limit := range []int64{250, 500} {
		if err := applyJournal(t, db, "SaveSyncPreferences", map[string]any{"accountID": "acc", "downloadCompleteHistory": true,
			"recentMessageLimit": limit, "realTimeMonitoringEnabled": false}, nil); err != nil {
			t.Fatal(err)
		}
	}
	complete, recent, err := db.SyncPreferences(t.Context(), "acc")
	if err != nil || !complete || recent != 500 {
		t.Fatalf("preferences = %v %d %v", complete, recent, err)
	}
	if got := mmScalar[int](t, db, `SELECT real_time_monitoring_enabled FROM sync_preferences WHERE account_id = 'acc'`); got != 0 {
		t.Fatalf("real time = %d", got)
	}
	for _, mode := range []string{"recent", "off"} {
		if err := applyJournal(t, db, "SaveMailboxSyncPreference", map[string]any{"accountID": "acc", "mailboxPath": "Archive", "mode": mode}, nil); err != nil {
			t.Fatal(err)
		}
	}
	modes, err := db.MailboxSyncPreferences(t.Context(), "acc")
	if err != nil || !reflect.DeepEqual(modes, map[string]string{"Archive": "off"}) {
		t.Fatalf("modes = %v %v", modes, err)
	}
	if err := applyJournal(t, db, "SaveMailboxSyncPreference", map[string]any{"accountID": "acc", "mailboxPath": "Archive", "mode": "sometimes"}, nil); err == nil {
		t.Fatal("unknown mode accepted")
	}
}

// seedPurge is two accounts: acc (being deleted) and keep. m1 is acc's alone, m2 is in both (keep holds a copy),
// m3 is keep's own in acc's thread, m4 is keep's alone.
func seedPurge(t *testing.T, db *DB) {
	t.Helper()
	for _, s := range []string{
		`INSERT INTO account_mail_sources (account_id, kind, generation, mode_changed_at) VALUES ('acc', 'direct', 3, 0), ('keep', 'direct', 1, 0)`,
		`INSERT INTO mailboxes (id, account_id, name, path) VALUES ('mbx_acc_inbox', 'acc', 'INBOX', 'INBOX'), ('mbx_keep_inbox', 'keep', 'INBOX', 'INBOX'), ('mbx_keep_arch', 'keep', 'Archive', 'Archive')`,
		`INSERT INTO threads (id, account_id, subject_normalized, participant_emails) VALUES ('thr_acc', 'acc', 's', ''), ('thr_keep', 'keep', 's', '')`,
		`INSERT INTO messages (id, from_email, subject, preview, smart_category, account_id, thread_id, mailbox_path) VALUES
			('m1', 'a', 's', 'p', 'personal', 'acc', 'thr_acc', 'INBOX'),
			('m2', 'a', 's', 'p', 'personal', 'acc', 'thr_acc', 'INBOX'),
			('m5', 'b', 'Re: s', 'p', 'personal', 'keep', 'thr_keep_m5', 'INBOX'),
			('m3', 'a', 's', 'p', 'personal', 'keep', 'thr_acc', 'Elsewhere'),
			('m4', 'a', 's', 'p', 'personal', 'keep', 'thr_keep', 'INBOX')`,
		// m2 carries acc's header ID and acc's Gmail thread; m5, keep's, replies to it.
		`UPDATE messages SET rfc_message_id = '<m2@x>', provider_thread_id = '77', header_thread_id = 'thr_acc' WHERE id = 'm2'`,
		`UPDATE messages SET rfc_message_id = '<m5@x>', in_reply_to = '<m2@x>', header_thread_id = 'thr_keep_m5' WHERE id = 'm5'`,
		`INSERT INTO threads (id, account_id, subject_normalized, participant_emails) VALUES ('thr_keep_m5', 'keep', 's', '')`,
		`INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id) VALUES
			('acc', 'INBOX', 1, 1, 'm1'), ('acc', 'INBOX', 1, 2, 'm2'), ('keep', 'Archive', 1, 9, 'm2'), ('keep', 'INBOX', 1, 4, 'm4'),
			('keep', 'INBOX', 1, 5, 'm5')`,
		`INSERT INTO message_seen_intents (message_id, desired_seen, updated_at) VALUES ('m1', 1, 0)`,
		`INSERT INTO drafts (id, payload_json, owner_account_id, ownership_kind) VALUES ('d1', '{}', 'acc', 'account'), ('d2', '{}', 'keep', 'account')`,
		`INSERT INTO send_requests (id, payload_json, owner_account_id, ownership_kind) VALUES ('s1', '{}', 'acc', 'account')`,
		`INSERT INTO mail_labels (id, title, normalized_title, scope_account_id, created_at, updated_at) VALUES ('lab_acc', 'A', 'a', 'acc', 0, 0), ('lab_all', 'B', 'b', NULL, 0, 0)`,
		`INSERT INTO sync_preferences (account_id) VALUES ('acc'), ('keep')`,
		`INSERT INTO mailbox_sync_preferences (account_id, mailbox_path, mode) VALUES ('acc', 'INBOX', 'off')`,
		`INSERT INTO mailbox_sync_state (account_id, mailbox_path, updated_at) VALUES ('acc', 'INBOX', 0)`,
		`INSERT INTO account_sync_readiness (account_id, state, sync_job_id, updated_at) VALUES ('acc', 'ready', 'j', 0)`,
		`INSERT INTO mail_rule_run_items (run_id, ordinal, message_id, account_id, actions_json, state, owner_account_id, ownership_kind) VALUES
			('run', 0, 'm1', 'acc', '[]', 'queued', 'acc', 'account'), ('run', 1, 'm4', 'keep', '[]', 'queued', 'keep', 'account')`,
		`INSERT INTO auto_done_log (account_id, message_id, label_id, done_at) VALUES ('acc', 'm1', 'lab_acc', 0)`,
	} {
		mmExec(t, db, s)
	}
}

func TestPurgeAccountMailRemovesTheAccountsMovedRowsAndKeepsSharedMessages(t *testing.T) {
	db := journalStore(t)
	seedPurge(t, db)
	// The fence: another generation is refused and nothing changes.
	wantRefusal(t, applyJournal(t, db, "PurgeAccountMail", map[string]any{"accountID": "acc", "expectedDirectGeneration": 2}, nil),
		RefusalGenerationConflict, "stale generation")
	wantRefusal(t, applyJournal(t, db, "PurgeAccountMail", map[string]any{"accountID": "acc", "expectedNodeGeneration": 3}, nil),
		RefusalGenerationConflict, "not node backed")
	var result PurgeAccountMailResult
	if err := applyJournal(t, db, "PurgeAccountMail", map[string]any{"accountID": "acc", "expectedDirectGeneration": 3}, &result); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(result.RemovedMessageIDs, result.PreservedMessageIDs, result.DraftIDs, result.LabelIDs) != "[m1] [m2 m3] [d1] [lab_acc]" {
		t.Fatalf("result = %+v", result)
	}
	// m2 moved to keep, in the mailbox of keep's copy, out of acc's thread into keep's rule: acc's header ID and
	// Gmail thread gone, keep's header ID, and m5 (keep's reply to it) with it. m3 left acc's thread for keep's rule.
	m2Thread := threading.ThreadID("keep", "<m2@x>", "", nil, "s", "a")
	if got := mmScalar[string](t, db, `SELECT account_id || '|' || COALESCE(thread_id, '-') || '|' || mailbox_path || '|' ||
		COALESCE(header_thread_id, '-') || '|' || COALESCE(provider_thread_id, '-') FROM messages WHERE id = 'm2'`); got != "keep|"+m2Thread+"|Archive|"+m2Thread+"|-" {
		t.Fatalf("m2 = %q", got)
	}
	if got := mmScalar[string](t, db, `SELECT thread_id || '|' || header_thread_id FROM messages WHERE id = 'm5'`); got != m2Thread+"|"+m2Thread {
		t.Fatalf("m5 = %q", got)
	}
	m3Thread := threading.ThreadID("keep", "", "", nil, "s", "a")
	if got := mmScalar[string](t, db, `SELECT account_id || '|' || COALESCE(thread_id, '-') || '|' || mailbox_path FROM messages WHERE id = 'm3'`); got != "keep|"+m3Thread+"|Archive" { // no Elsewhere of keep: its first mailbox by path bytes
		t.Fatalf("m3 = %q", got)
	}
	if got := queryStrings(t, db, `SELECT id FROM threads ORDER BY id`); !reflect.DeepEqual(got, uniqueSorted([]string{m2Thread, m3Thread, "thr_keep"})) {
		t.Fatalf("thread rows = %v", got)
	}
	for query, want := range map[string]int{
		`SELECT COUNT(*) FROM messages WHERE id = 'm1'`:                   0,
		`SELECT COUNT(*) FROM message_seen_intents`:                       0,
		`SELECT COUNT(*) FROM mailbox_messages WHERE account_id = 'acc'`:  0,
		`SELECT COUNT(*) FROM mailbox_messages WHERE account_id = 'keep'`: 3,

		`SELECT COUNT(*) FROM mailboxes WHERE account_id = 'acc'`:                                    0,
		`SELECT COUNT(*) FROM mailboxes WHERE account_id = 'keep'`:                                   2,
		`SELECT COUNT(*) FROM drafts`:                                                                1,
		`SELECT COUNT(*) FROM send_requests`:                                                         0,
		`SELECT COUNT(*) FROM mail_labels`:                                                           1,
		`SELECT COUNT(*) FROM sync_preferences`:                                                      1,
		`SELECT COUNT(*) FROM mailbox_sync_preferences`:                                              0,
		`SELECT COUNT(*) FROM mailbox_sync_state`:                                                    0,
		`SELECT COUNT(*) FROM account_sync_readiness`:                                                0,
		`SELECT COUNT(*) FROM account_mail_sources WHERE account_id = 'acc'`:                         0,
		`SELECT COUNT(*) FROM account_mail_sources WHERE account_id = 'keep'`:                        1,
		`SELECT COUNT(*) FROM mail_rule_run_items`:                                                   1,
		`SELECT COUNT(*) FROM auto_done_log`:                                                         0,
		`SELECT COUNT(*) FROM mail_search_documents WHERE message_id = 'm1'`:                         0,
		`SELECT COUNT(*) FROM mail_search_documents WHERE account_id = 'keep' AND message_id = 'm2'`: 1,
	} {
		if got := mmScalar[int](t, db, query); got != want {
			t.Errorf("%s = %d, want %d", query, got, want)
		}
	}
	changes := changeIDsByKind(t, db)
	if fmt.Sprint(changes[store.ChangeRemoved], changes[ChangeDraftDeleted], changes[store.ChangeRethreaded], changes[ChangeAccounts]) !=
		"[m1] [d1] [m2 m3 m5] [acc acc]" { // the hide's and the finish's
		t.Fatalf("changes = %v", changes)
	}
	// Again: nothing left, the missing source passes the fence, nothing but the accounts change is logged.
	if err := applyJournal(t, db, "PurgeAccountMail", map[string]any{"accountID": "acc", "expectedDirectGeneration": 3}, &result); err != nil {
		t.Fatal(err)
	}
	if len(result.RemovedMessageIDs)+len(result.PreservedMessageIDs)+len(result.DraftIDs)+len(result.LabelIDs) != 0 {
		t.Fatalf("rerun = %+v", result)
	}
}

func TestRecordDesiredSeenWritesTheIntentAndReadState(t *testing.T) {
	db := mmOpen(t)
	mmExec(t, db, `INSERT INTO messages (id, from_email, subject, preview, smart_category, account_id, mailbox_path) VALUES ('m1', 'a', 's', 'p', 'personal', 'acc', 'INBOX')`)
	results, err := mmTry(db, map[string]any{"kind": "RecordDesiredSeen", "messageID": "m1", "desiredSeen": true})
	if err != nil || results[0]["value"] != true {
		t.Fatalf("results = %v %v", results, err)
	}
	if got := mmScalar[string](t, db, `SELECT m.is_seen || i.desired_seen FROM messages m JOIN message_seen_intents i ON i.message_id = m.id WHERE m.id = 'm1'`); got != "11" {
		t.Fatalf("seen = %q", got)
	}
	// Withdrawn the way the router withdraws a failed change.
	if results, err := mmTry(db, map[string]any{"kind": "WithdrawSeenIntent", "messageID": "m1", "desiredSeen": true}); err != nil || results[0]["value"] != true {
		t.Fatalf("withdraw = %v %v", results, err)
	}
	mmExec(t, db, `UPDATE messages SET is_deleted = 1 WHERE id = 'm1'`)
	for _, id := range []string{"m1", "missing"} {
		results, err := mmTry(db, map[string]any{"kind": "RecordDesiredSeen", "messageID": id, "desiredSeen": false})
		if err != nil || results[0]["value"] != false {
			t.Fatalf("%s = %v %v", id, results, err)
		}
	}
	if got := changeIDsByKind(t, db)[ChangeMailbox]; fmt.Sprint(got) != "[m1 m1]" {
		t.Fatalf("mailbox changes = %v", got)
	}
}

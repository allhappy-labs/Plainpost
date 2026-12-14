//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// Ports the key assertions of Tests/PlainpostDBTests/MailIntentJournalStoreTests.swift against the journal ops.

func journalStore(t *testing.T) *DB {
	t.Helper()
	return openStore(t, t.TempDir(), store.Writer)
}

func jOpID(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

func jStrp(s string) *string { return &s }

// applyJournal runs one journal op (args plus kind) and decodes its result into out (when non-nil).
func applyJournal(t *testing.T, db *DB, kind string, args map[string]any, out any) error {
	t.Helper()
	op := map[string]any{"kind": kind}
	for k, v := range args {
		op[k] = v
	}
	raw, err := json.Marshal(op)
	if err != nil {
		t.Fatal(err)
	}
	results, err := db.ApplyOps(context.Background(), FamilyJournal, []json.RawMessage{raw},
		func() time.Time { return time.Unix(5000, 0) })
	if err != nil {
		return err
	}
	var head struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(results[0], &head); err != nil || head.Kind != kind+"Result" {
		t.Fatalf("%s result kind = %q (%v)", kind, head.Kind, err)
	}
	if out != nil {
		if err := json.Unmarshal(results[0], out); err != nil {
			t.Fatal(err)
		}
	}
	return nil
}

func mustJournal(t *testing.T, db *DB, kind string, args map[string]any) MailIntentRecord {
	t.Helper()
	var result MailIntentResult
	if err := applyJournal(t, db, kind, args, &result); err != nil {
		t.Fatalf("%s: %v", kind, err)
	}
	return result.Record
}

func wantRefusal(t *testing.T, err error, want Refusal, label string) {
	t.Helper()
	if got, ok := AsRefusal(err); !ok || got != want {
		t.Fatalf("%s: err = %v, want refusal %s", label, err, want)
	}
}

func journalOne(t *testing.T, db *DB, n int, kind MailIntentKind, at float64) MailIntentRecord {
	t.Helper()
	args := map[string]any{"operationID": jOpID(n), "accountID": "acc", "intentKind": kind, "now": at}
	switch {
	case kind.targetsMessage():
		args["messageID"] = fmt.Sprintf("m%d", n)
		if kind == MailIntentMove {
			args["archiveMailbox"] = "Folder"
		}
	case kind.targetsDraft():
		args["draftID"] = fmt.Sprintf("d%d", n)
	}
	return mustJournal(t, db, "JournalMailIntent", args)
}

func changeKinds(t *testing.T, db *DB) []store.Change {
	t.Helper()
	changes, err := db.ChangesSince(context.Background(), 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	return changes
}

func TestOpsRegisteredForJournal(t *testing.T) {
	want := []string{"AdoptImplicitDirectSources", "BeginMailIntentDispatch", "BeginMailIntentDispatches", "CacheAccountSetup", "CreateNodeBackedAccount",
		"DeferDirectMailIntent", "FailDeferredDirectMailIntent", "FailMailIntentSaveStage", "JournalMailIntent",
		"JournalMailIntents", "MarkMailIntentReported", "MarkNodeIntentsUnconfirmed", "PruneMailIntentBatchOperation",
		"PurgeAccountMail", "RecordMailIntentOutcome", "RecoverInterruptedMailIntentDispatches", "RefuseUnroutedMailIntent",
		"ReleaseNodeBackedAccountToDirect", "ReplaceMailSource", "ReserveNodeSend", "SaveMailboxSyncPreference",
		"SaveSyncPreferences", "SettleNodeSend",
		"StoreMailIntentBatchOperation", "StoreMailIntentOperation", "StoreMailIntentSaveKey",
		"SupersedePendingCredentialPushes"}
	got := OpKinds(FamilyJournal)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("journal kinds = %v", got)
	}
}

func TestJournalStartsPendingWithoutRouteAndValidatesItsShape(t *testing.T) {
	db := journalStore(t)
	record := mustJournal(t, db, "JournalMailIntent", map[string]any{"operationID": jOpID(1), "accountID": "acc",
		"intentKind": "mark_read", "messageID": "m1", "now": 1000.0})
	want := MailIntentRecord{OperationID: jOpID(1), AccountID: "acc", Kind: MailIntentMarkRead, State: MailIntentPending,
		MessageID: jStrp("m1"), CreatedAt: 1000, UpdatedAt: 1000, IdempotencyKey: jOpID(1)}
	if got, exp := mustJSON(t, record), mustJSON(t, want); string(got) != string(exp) {
		t.Fatalf("record = %+v", record)
	}
	// The mailbox entry of its message, then intentChanged with its operation ID (client-runtime B1).
	if changes := changeKinds(t, db); len(changes) != 2 || changes[0].Kind != ChangeMailbox || fmt.Sprint(changes[0].IDs) != "[m1]" ||
		changes[1].Kind != ChangeIntentChanged || fmt.Sprint(changes[1].IDs) != "["+jOpID(1)+"]" {
		t.Fatalf("changes = %+v", changes)
	}
	// Re-journaling the same intent is idempotent (and logs nothing); a different intent under the ID conflicts.
	again := mustJournal(t, db, "JournalMailIntent", map[string]any{"operationID": jOpID(1), "accountID": "acc",
		"intentKind": "mark_read", "messageID": "m1", "now": 2000.0})
	if again.UpdatedAt != 1000 {
		t.Fatalf("re-journal rewrote the row: %+v", again)
	}
	if n := len(changeKinds(t, db)); n != 2 {
		t.Fatalf("re-journal logged a change (%d)", n)
	}
	for _, conflicting := range []map[string]any{
		{"accountID": "acc", "intentKind": "archive", "messageID": "m1"},
		{"accountID": "acc", "intentKind": "mark_read", "messageID": "m2"},
		{"accountID": "other", "intentKind": "mark_read", "messageID": "m1"},
	} {
		conflicting["operationID"], conflicting["now"] = jOpID(1), 1.0
		wantRefusal(t, applyJournal(t, db, "JournalMailIntent", conflicting, nil), RefusalGenerationConflict, fmt.Sprint(conflicting))
	}
	invalid := []map[string]any{
		{"operationID": "0000000A-0000-4000-8000-00000000000B", "intentKind": "archive", "messageID": "m"},
		{"operationID": jOpID(2) + "0", "intentKind": "archive", "messageID": "m"},
		{"operationID": jOpID(2), "intentKind": "archive"},
		{"operationID": jOpID(2), "intentKind": "send", "messageID": "m"},
		{"operationID": jOpID(2), "intentKind": "credential_push", "draftID": "d"},
		{"operationID": jOpID(2), "intentKind": "archive", "messageID": "m", "contentHash": "h"},
		{"operationID": jOpID(2), "intentKind": "delete", "messageID": "m", "archiveMailbox": "A"},
		{"operationID": jOpID(2), "intentKind": "move", "messageID": "m"},
		{"operationID": jOpID(2), "intentKind": "send", "draftID": "d", "sendLaterCarriesMarkdown": true},
		{"operationID": jOpID(2), "intentKind": "save_draft", "draftID": "d", "sendLaterBaseRevision": "x1"},
	}
	for _, args := range invalid {
		args["accountID"], args["now"] = "acc", 1.0
		wantRefusal(t, applyJournal(t, db, "JournalMailIntent", args, nil), RefusalInvalidMailIntent, fmt.Sprint(args))
	}
	// A Send Later save journals its revision and Markdown flag.
	saved := mustJournal(t, db, "JournalMailIntent", map[string]any{"operationID": jOpID(3), "accountID": "acc",
		"intentKind": "save_draft", "draftID": "d3", "sendLaterBaseRevision": "7", "sendLaterCarriesMarkdown": true, "now": 1.0})
	if saved.SendLaterBaseRevision == nil || *saved.SendLaterBaseRevision != "7" || !saved.SendLaterCarriesMarkdown {
		t.Fatalf("send later save = %+v", saved)
	}
	// An unknown kind is not an op this store takes.
	err := applyJournal(t, db, "JournalMailIntent", map[string]any{"operationID": jOpID(4), "accountID": "acc",
		"intentKind": "forward", "messageID": "m", "now": 1.0}, nil)
	if _, ok := err.(*InvalidOpError); !ok {
		t.Fatalf("unknown kind: %v", err)
	}
}

func TestBeginDispatchIsACompareAndSwapFromUnstartedPending(t *testing.T) {
	db := journalStore(t)
	journalOne(t, db, 1, MailIntentArchive, 1)
	started := mustJournal(t, db, "BeginMailIntentDispatch", map[string]any{"operationID": jOpID(1), "route": "direct", "now": 5.0})
	if started.State != MailIntentDispatching || *started.Route != MailIntentRouteDirect || started.CreatedAt != 1 || started.UpdatedAt != 5 {
		t.Fatalf("started = %+v", started)
	}
	for _, route := range []string{"direct", "node"} {
		wantRefusal(t, applyJournal(t, db, "BeginMailIntentDispatch", map[string]any{"operationID": jOpID(1), "route": route, "now": 6.0}, nil),
			RefusalGenerationConflict, route)
	}
	wantRefusal(t, applyJournal(t, db, "BeginMailIntentDispatch", map[string]any{"operationID": jOpID(9), "route": "node", "now": 6.0}, nil),
		RefusalMailIntentNotFound, "missing")
	// Credential pushes are Node-only.
	journalOne(t, db, 2, MailIntentCredentialPush, 1)
	wantRefusal(t, applyJournal(t, db, "BeginMailIntentDispatch", map[string]any{"operationID": jOpID(2), "route": "direct", "now": 6.0}, nil),
		RefusalGenerationConflict, "credential push direct")
	if r := mustJournal(t, db, "BeginMailIntentDispatch", map[string]any{"operationID": jOpID(2), "route": "node", "now": 6.0}); *r.Route != MailIntentRouteNode {
		t.Fatalf("credential push node = %+v", r)
	}
	// A direct route carries no key or bytes.
	journalOne(t, db, 3, MailIntentSaveDraft, 1)
	wantRefusal(t, applyJournal(t, db, "BeginMailIntentDispatch", map[string]any{"operationID": jOpID(3), "route": "direct",
		"idempotencyKey": jOpID(3), "now": 6.0}, nil), RefusalInvalidMailIntent, "direct key")
}

func TestDirectDispatchNeverOvertakesAnOlderPendingChangeToTheSameMessage(t *testing.T) {
	db := journalStore(t)
	mustJournal(t, db, "JournalMailIntent", map[string]any{"operationID": jOpID(1), "accountID": "acc", "intentKind": "mark_read", "messageID": "m", "now": 1.0})
	mustJournal(t, db, "JournalMailIntent", map[string]any{"operationID": jOpID(2), "accountID": "acc", "intentKind": "archive", "messageID": "m", "now": 2.0})
	wantRefusal(t, applyJournal(t, db, "BeginMailIntentDispatch", map[string]any{"operationID": jOpID(2), "route": "direct", "now": 3.0}, nil),
		RefusalGenerationConflict, "overtake")
	mustJournal(t, db, "BeginMailIntentDispatch", map[string]any{"operationID": jOpID(1), "route": "direct", "now": 3.0})
	mustJournal(t, db, "BeginMailIntentDispatch", map[string]any{"operationID": jOpID(2), "route": "direct", "now": 3.0})
}

// drive moves a fresh intent to state over route.
func jDrive(t *testing.T, db *DB, n int, kind MailIntentKind, state MailIntentState, route *MailIntentRoute) {
	t.Helper()
	journalOne(t, db, n, kind, 1)
	switch {
	case state == MailIntentPending:
		return
	case state == MailIntentFailed && route == nil:
		mustJournal(t, db, "RefuseUnroutedMailIntent", map[string]any{"operationID": jOpID(n), "now": 2.0})
		return
	}
	mustJournal(t, db, "BeginMailIntentDispatch", map[string]any{"operationID": jOpID(n), "route": *route, "now": 2.0})
	switch state {
	case MailIntentDispatching:
	case MailIntentUnconfirmedAfterRemoval:
		mustJournal(t, db, "MarkNodeIntentsUnconfirmed", map[string]any{"accountID": "acc", "now": 3.0})
	case MailIntentUnconfirmed:
		mustJournal(t, db, "RecordMailIntentOutcome", map[string]any{"operationID": jOpID(n), "state": "uncertain", "now": 3.0})
		mustJournal(t, db, "RecordMailIntentOutcome", map[string]any{"operationID": jOpID(n), "state": "unconfirmed", "now": 4.0})
	default:
		mustJournal(t, db, "RecordMailIntentOutcome", map[string]any{"operationID": jOpID(n), "state": state, "now": 3.0})
	}
}

func TestRecordOutcomeFollowsTheExplicitTransitionTable(t *testing.T) {
	node, direct := MailIntentRouteNode, MailIntentRouteDirect
	sources := []struct {
		state MailIntentState
		route *MailIntentRoute
		kind  MailIntentKind
	}{
		{MailIntentPending, nil, MailIntentSend}, {MailIntentDispatching, &node, MailIntentSend},
		{MailIntentDispatching, &direct, MailIntentSend}, {MailIntentAdmitted, &node, MailIntentSend},
		{MailIntentUncertain, &node, MailIntentSend}, {MailIntentConfirmed, &node, MailIntentSend},
		{MailIntentConfirmed, &direct, MailIntentSend}, {MailIntentFailed, &node, MailIntentSend},
		{MailIntentFailed, &direct, MailIntentSend}, {MailIntentUnconfirmedAfterRemoval, &node, MailIntentSend},
		{MailIntentUnconfirmed, &node, MailIntentSend}, {MailIntentFailed, nil, MailIntentArchive},
	}
	allowed := map[string][]MailIntentState{
		"dispatching/node":   {MailIntentAdmitted, MailIntentConfirmed, MailIntentUncertain, MailIntentFailed},
		"dispatching/direct": {MailIntentConfirmed, MailIntentFailed},
		"admitted/node":      {MailIntentConfirmed, MailIntentUncertain, MailIntentFailed},
		"uncertain/node":     {MailIntentConfirmed, MailIntentFailed, MailIntentUnconfirmed},
	}
	targets := []MailIntentState{MailIntentPending, MailIntentDispatching, MailIntentAdmitted, MailIntentConfirmed,
		MailIntentUncertain, MailIntentFailed, MailIntentUnconfirmedAfterRemoval, MailIntentUnconfirmed}
	// A subtest to each source, in parallel: every pair has a store of its own (#111).
	for _, source := range sources {
		routeName := "nil"
		if source.route != nil {
			routeName = string(*source.route)
		}
		key := string(source.state) + "/" + routeName
		t.Run(key+"/"+string(source.kind), func(t *testing.T) {
			t.Parallel()
			for _, target := range targets {
				db := journalStore(t)
				jDrive(t, db, 1, source.kind, source.state, source.route)
				label := key + " -> " + string(target)
				ok := false
				for _, s := range allowed[key] {
					ok = ok || s == target
				}
				var result MailIntentResult
				err := applyJournal(t, db, "RecordMailIntentOutcome", map[string]any{"operationID": jOpID(1), "state": target, "now": 9999.0}, &result)
				if ok {
					if err != nil || result.Record.State != target || result.Record.UpdatedAt != 9999 {
						t.Fatalf("%s: %v %+v", label, err, result.Record)
					}
				} else {
					wantRefusal(t, err, RefusalGenerationConflict, label)
				}
			}
		})
	}
	db := journalStore(t)
	wantRefusal(t, applyJournal(t, db, "RecordMailIntentOutcome", map[string]any{"operationID": jOpID(99), "state": "confirmed", "now": 1.0}, nil),
		RefusalMailIntentNotFound, "missing")
}

func TestStoredOperationsReplayKeysAndRefusalsFollowTheirRules(t *testing.T) {
	db := journalStore(t)
	bytes := []byte("signed-operation")
	mustJournal(t, db, "JournalMailIntent", map[string]any{"operationID": jOpID(1), "accountID": "acc", "intentKind": "archive",
		"messageID": "m1", "archiveMailbox": "Processed", "now": 1.0})
	begun := mustJournal(t, db, "BeginMailIntentDispatch", map[string]any{"operationID": jOpID(1), "route": "node", "canonicalOperation": bytes, "now": 2.0})
	if *begun.ArchiveMailbox != "Processed" || begun.IdempotencyKey != jOpID(1) {
		t.Fatalf("begun = %+v", begun)
	}
	rekeyed := mustJournal(t, db, "StoreMailIntentOperation", map[string]any{"operationID": jOpID(1), "idempotencyKey": jOpID(2),
		"canonicalOperation": []byte("re-signed"), "now": 3.0})
	if rekeyed.IdempotencyKey != jOpID(2) {
		t.Fatalf("rekeyed = %+v", rekeyed)
	}
	mustJournal(t, db, "RecordMailIntentOutcome", map[string]any{"operationID": jOpID(1), "state": "uncertain", "now": 4.0})
	wantRefusal(t, applyJournal(t, db, "StoreMailIntentOperation", map[string]any{"operationID": jOpID(1), "idempotencyKey": jOpID(3),
		"canonicalOperation": bytes, "now": 5.0}, nil), RefusalGenerationConflict, "re-sign uncertain with bytes")
	// An uncertain send without bytes may gain its first operation.
	mustJournal(t, db, "JournalMailIntent", map[string]any{"operationID": jOpID(4), "accountID": "acc", "intentKind": "send",
		"draftID": "d4", "contentHash": "hash-4", "now": 1.0})
	mustJournal(t, db, "BeginMailIntentDispatch", map[string]any{"operationID": jOpID(4), "route": "node", "now": 2.0})
	mustJournal(t, db, "RecordMailIntentOutcome", map[string]any{"operationID": jOpID(4), "state": "uncertain", "now": 3.0})
	mustJournal(t, db, "StoreMailIntentOperation", map[string]any{"operationID": jOpID(4), "idempotencyKey": jOpID(4), "canonicalOperation": bytes, "now": 4.0})
	// A draft save never stores its bytes (the schema refuses them; the op refuses after begin).
	journalOne(t, db, 5, MailIntentSaveDraft, 1)
	if err := applyJournal(t, db, "BeginMailIntentDispatch", map[string]any{"operationID": jOpID(5), "route": "node", "canonicalOperation": bytes, "now": 2.0}, nil); err == nil {
		t.Fatal("a save stored its bytes")
	}
	mustJournal(t, db, "BeginMailIntentDispatch", map[string]any{"operationID": jOpID(5), "route": "node", "now": 2.0})
	wantRefusal(t, applyJournal(t, db, "StoreMailIntentOperation", map[string]any{"operationID": jOpID(5), "idempotencyKey": jOpID(5),
		"canonicalOperation": bytes, "now": 3.0}, nil), RefusalGenerationConflict, "save bytes")
	// A row-specific refusal: pending, unrouted → failed, unrouted; never a started row.
	mustJournal(t, db, "JournalMailIntent", map[string]any{"operationID": jOpID(7), "accountID": "acc", "intentKind": "send",
		"draftID": "d7", "contentHash": "hash-7", "now": 1.0})
	refused := mustJournal(t, db, "RefuseUnroutedMailIntent", map[string]any{"operationID": jOpID(7), "now": 2.0})
	if refused.State != MailIntentFailed || refused.Route != nil {
		t.Fatalf("refused = %+v", refused)
	}
	wantRefusal(t, applyJournal(t, db, "RefuseUnroutedMailIntent", map[string]any{"operationID": jOpID(4), "now": 2.0}, nil),
		RefusalGenerationConflict, "refuse started")
}

func TestASaveStageJournalsItsKeyAndFailsOnlyWithoutSendBytes(t *testing.T) {
	db := journalStore(t)
	mustJournal(t, db, "JournalMailIntent", map[string]any{"operationID": jOpID(1), "accountID": "acc", "intentKind": "send",
		"draftID": "d1", "contentHash": "hash-1", "now": 1.0})
	begun := mustJournal(t, db, "BeginMailIntentDispatch", map[string]any{"operationID": jOpID(1), "route": "node",
		"idempotencyKey": jOpID(2), "sendRevision": "2", "now": 2.0})
	if *begun.SendRevision != "2" || begun.IdempotencyKey != jOpID(2) {
		t.Fatalf("begun = %+v", begun)
	}
	keyed := mustJournal(t, db, "StoreMailIntentSaveKey", map[string]any{"operationID": jOpID(1), "idempotencyKey": jOpID(3), "sendRevision": "4", "now": 3.0})
	if keyed.IdempotencyKey != jOpID(3) || *keyed.SendRevision != "4" {
		t.Fatalf("keyed = %+v", keyed)
	}
	mustJournal(t, db, "RecordMailIntentOutcome", map[string]any{"operationID": jOpID(1), "state": "uncertain", "now": 4.0})
	mustJournal(t, db, "StoreMailIntentOperation", map[string]any{"operationID": jOpID(1), "idempotencyKey": jOpID(1), "canonicalOperation": []byte("send"), "now": 5.0})
	wantRefusal(t, applyJournal(t, db, "StoreMailIntentSaveKey", map[string]any{"operationID": jOpID(1), "idempotencyKey": jOpID(4), "sendRevision": "8", "now": 6.0}, nil),
		RefusalGenerationConflict, "save key after bytes")
	wantRefusal(t, applyJournal(t, db, "FailMailIntentSaveStage", map[string]any{"operationID": jOpID(1), "now": 6.0}, nil),
		RefusalGenerationConflict, "fail after bytes")
	// Only a send carries a send revision.
	journalOne(t, db, 5, MailIntentSaveDraft, 1)
	mustJournal(t, db, "BeginMailIntentDispatch", map[string]any{"operationID": jOpID(5), "route": "node", "idempotencyKey": jOpID(5), "now": 2.0})
	wantRefusal(t, applyJournal(t, db, "StoreMailIntentSaveKey", map[string]any{"operationID": jOpID(5), "idempotencyKey": jOpID(6), "sendRevision": "2", "now": 3.0}, nil),
		RefusalInvalidMailIntent, "save revision")
	mustJournal(t, db, "StoreMailIntentSaveKey", map[string]any{"operationID": jOpID(5), "idempotencyKey": jOpID(6), "now": 3.0})
	if failed := mustJournal(t, db, "FailMailIntentSaveStage", map[string]any{"operationID": jOpID(5), "now": 4.0}); failed.State != MailIntentFailed {
		t.Fatalf("failed = %+v", failed)
	}
}

func TestDirectDeferralsHoldTheRowAndANodeDispatchClearsThem(t *testing.T) {
	db := journalStore(t)
	journalOne(t, db, 1, MailIntentArchive, 1)
	mustJournal(t, db, "BeginMailIntentDispatch", map[string]any{"operationID": jOpID(1), "route": "direct", "now": 2.0})
	deferred := mustJournal(t, db, "DeferDirectMailIntent", map[string]any{"operationID": jOpID(1), "now": 3.0,
		"transient": map[string]any{"reason": "mail_server_unreachable", "attempts": 2, "startedAt": 2.5, "nextAttemptAt": 60.0}})
	if deferred.State != MailIntentPending || deferred.Route != nil || deferred.DeferralCount != 2 ||
		*deferred.DeferralReason != DeferralMailServerUnreachable || *deferred.FirstDeferredAt != 2.5 ||
		*deferred.DeferralDueAt != 60 || *deferred.NextAttemptAt != 60 {
		t.Fatalf("deferred = %+v", deferred)
	}
	// A passing deferral keeps the run.
	mustJournal(t, db, "BeginMailIntentDispatch", map[string]any{"operationID": jOpID(1), "route": "direct", "now": 61.0})
	passing := mustJournal(t, db, "DeferDirectMailIntent", map[string]any{"operationID": jOpID(1), "now": 62.0})
	if passing.DeferralCount != 2 || passing.NextAttemptAt != nil || *passing.DeferralDueAt != 60 {
		t.Fatalf("passing = %+v", passing)
	}
	wantRefusal(t, applyJournal(t, db, "DeferDirectMailIntent", map[string]any{"operationID": jOpID(1), "now": 63.0}, nil),
		RefusalGenerationConflict, "defer pending")
	wantRefusal(t, applyJournal(t, db, "DeferDirectMailIntent", map[string]any{"operationID": jOpID(1), "now": 63.0,
		"transient": map[string]any{"reason": "google_unreachable", "attempts": 0, "startedAt": 1.0, "nextAttemptAt": 2.0}}, nil),
		RefusalInvalidMailIntent, "zero attempts")
	// A Node dispatch ends the run.
	node := mustJournal(t, db, "BeginMailIntentDispatch", map[string]any{"operationID": jOpID(1), "route": "node", "now": 64.0})
	if node.DeferralCount != 0 || node.DeferralReason != nil || node.DeferralDueAt != nil {
		t.Fatalf("node = %+v", node)
	}
	// Failing after deferrals keeps the reason.
	journalOne(t, db, 2, MailIntentFlag, 1)
	mustJournal(t, db, "BeginMailIntentDispatch", map[string]any{"operationID": jOpID(2), "route": "direct", "now": 2.0})
	failed := mustJournal(t, db, "FailDeferredDirectMailIntent", map[string]any{"operationID": jOpID(2), "reason": "sign_in_refused_for_now", "now": 3.0})
	if failed.State != MailIntentFailed || *failed.DeferralReason != DeferralSignInRefusedForNow {
		t.Fatalf("failed = %+v", failed)
	}
}

func TestBatchDispatchStoresBytesOnceAndReSigningMovesTheKey(t *testing.T) {
	db := journalStore(t)
	if err := applyJournal(t, db, "JournalMailIntents", map[string]any{"intentKind": "archive", "archiveMailbox": "Archive", "now": 1.0,
		"entries": []map[string]any{{"operationID": jOpID(1), "accountID": "acc", "messageID": "m1"},
			{"operationID": jOpID(2), "accountID": "acc", "messageID": "m2"}}}, nil); err != nil {
		t.Fatal(err)
	}
	// A duplicate in a batch rolls back the whole batch.
	if err := applyJournal(t, db, "JournalMailIntents", map[string]any{"intentKind": "archive", "now": 1.0,
		"entries": []map[string]any{{"operationID": jOpID(3), "accountID": "acc", "messageID": "m3"},
			{"operationID": jOpID(1), "accountID": "acc", "messageID": "m1"}}}, nil); err == nil {
		t.Fatal("duplicate batch row journaled")
	}
	var count int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM mail_intent_journal`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("rows = %d (%v)", count, err)
	}
	var begun MailIntentsResult
	if err := applyJournal(t, db, "BeginMailIntentDispatches", map[string]any{"operationIDs": []string{jOpID(1), jOpID(2)},
		"canonicalOperation": []byte("batch"), "idempotencyKey": jOpID(10), "now": 2.0}, &begun); err != nil {
		t.Fatal(err)
	}
	if len(begun.Records) != 2 || begun.Records[1].IdempotencyKey != jOpID(10) || *begun.Records[0].Route != MailIntentRouteNode {
		t.Fatalf("begun = %+v", begun)
	}
	// Re-signed under a new key: the old bytes go.
	var moved MailIntentsResult
	if err := applyJournal(t, db, "StoreMailIntentBatchOperation", map[string]any{"replacing": jOpID(10), "idempotencyKey": jOpID(11),
		"canonicalOperation": []byte("batch2"), "now": 3.0}, &moved); err != nil {
		t.Fatal(err)
	}
	if len(moved.Records) != 2 || moved.Records[0].OperationID != jOpID(1) || moved.Records[0].IdempotencyKey != jOpID(11) {
		t.Fatalf("moved = %+v", moved)
	}
	var keys []string
	rows, _ := db.db.Query(`SELECT idempotency_key FROM mail_intent_batch_operations ORDER BY idempotency_key`)
	for rows.Next() {
		var k string
		_ = rows.Scan(&k)
		keys = append(keys, k)
	}
	rows.Close()
	if fmt.Sprint(keys) != fmt.Sprint([]string{jOpID(11)}) {
		t.Fatalf("batch keys = %v", keys)
	}
	wantRefusal(t, applyJournal(t, db, "StoreMailIntentBatchOperation", map[string]any{"replacing": jOpID(10), "idempotencyKey": jOpID(12),
		"canonicalOperation": []byte("x"), "now": 4.0}, nil), RefusalMailIntentNotFound, "old key gone")
	// A row no longer pending fails the whole batch begin.
	journalOne(t, db, 3, MailIntentArchive, 1)
	wantRefusal(t, applyJournal(t, db, "BeginMailIntentDispatches", map[string]any{"operationIDs": []string{jOpID(3), jOpID(1)},
		"canonicalOperation": []byte("batch"), "idempotencyKey": jOpID(20), "now": 5.0}, nil), RefusalGenerationConflict, "started row")
	if r := jMustRecord(t, db, jOpID(3)); r.State != MailIntentPending {
		t.Fatalf("batch begin not rolled back: %+v", r)
	}
	// Prune drops bytes only once no row carries the key.
	if err := applyJournal(t, db, "PruneMailIntentBatchOperation", map[string]any{"idempotencyKey": jOpID(11)}, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM mail_intent_batch_operations`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("pruned a carried key: %d", count)
	}
}

func jMustRecord(t *testing.T, db *DB, operationID string) MailIntentRecord {
	t.Helper()
	r, err := scanMailIntent(db.db.QueryRow(`SELECT `+mailIntentColumns+` FROM mail_intent_journal WHERE operation_id = ?`, operationID))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestAccountLevelJournalOps(t *testing.T) {
	db := journalStore(t)
	node, direct := MailIntentRouteNode, MailIntentRouteDirect
	jDrive(t, db, 1, MailIntentArchive, MailIntentDispatching, &node)
	jDrive(t, db, 2, MailIntentSend, MailIntentAdmitted, &node)
	jDrive(t, db, 3, MailIntentMarkRead, MailIntentUncertain, &node)
	jDrive(t, db, 4, MailIntentArchive, MailIntentDispatching, &direct)
	jDrive(t, db, 5, MailIntentFlag, MailIntentConfirmed, &node)
	var counted MailIntentCountResult
	if err := applyJournal(t, db, "MarkNodeIntentsUnconfirmed", map[string]any{"accountID": "acc", "now": 50.0}, &counted); err != nil || counted.Count != 3 {
		t.Fatalf("unconfirmed = %+v (%v)", counted, err)
	}
	if r := jMustRecord(t, db, jOpID(4)); r.State != MailIntentDispatching {
		t.Fatalf("direct row touched: %+v", r)
	}
	last := changeKinds(t, db)
	if c := last[len(last)-2]; c.Kind != ChangeMailbox || fmt.Sprint(c.IDs) != "[m1 m3]" {
		t.Fatalf("unconfirmed change = %+v", c)
	}
	if c := last[len(last)-1]; c.Kind != ChangeIntentChanged || fmt.Sprint(c.IDs) != fmt.Sprint([]string{jOpID(1), jOpID(2), jOpID(3)}) {
		t.Fatalf("unconfirmed intents = %+v", c)
	}
	// Credential pushes: all pending ones but the kept one fail.
	journalOne(t, db, 6, MailIntentCredentialPush, 1)
	journalOne(t, db, 7, MailIntentCredentialPush, 1)
	journalOne(t, db, 8, MailIntentCredentialPush, 1)
	if err := applyJournal(t, db, "SupersedePendingCredentialPushes", map[string]any{"accountID": "acc", "keeping": jOpID(7), "now": 60.0}, &counted); err != nil || counted.Count != 2 {
		t.Fatalf("superseded = %+v (%v)", counted, err)
	}
	if jMustRecord(t, db, jOpID(7)).State != MailIntentPending || jMustRecord(t, db, jOpID(8)).State != MailIntentFailed {
		t.Fatal("superseded the wrong rows")
	}
	// Recovery: dispatching(node) last written before the cutoff becomes uncertain; direct stays.
	jDrive(t, db, 9, MailIntentDelete, MailIntentDispatching, &node)
	if err := applyJournal(t, db, "RecoverInterruptedMailIntentDispatches", map[string]any{"dispatchedBefore": 1e9, "now": 70.0}, &counted); err != nil || counted.Count != 1 {
		t.Fatalf("recovered = %+v (%v)", counted, err)
	}
	if jMustRecord(t, db, jOpID(9)).State != MailIntentUncertain || jMustRecord(t, db, jOpID(4)).State != MailIntentDispatching {
		t.Fatal("recovery moved the wrong rows")
	}
	// Reported: a flag only, no change logged.
	before := len(changeKinds(t, db))
	if err := applyJournal(t, db, "MarkMailIntentReported", map[string]any{"operationID": jOpID(2)}, nil); err != nil {
		t.Fatal(err)
	}
	var reported int
	db.db.QueryRow(`SELECT reported FROM mail_intent_journal WHERE operation_id = ?`, jOpID(2)).Scan(&reported)
	if reported != 1 || len(changeKinds(t, db)) != before {
		t.Fatalf("reported = %d, changes %d → %d", reported, before, len(changeKinds(t, db)))
	}
}

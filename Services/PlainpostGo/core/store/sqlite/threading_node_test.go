//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/policy/threading"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

const threadNodeLogical = "AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE"

// Exercise real source ops, mirror writes and Direct page writes: both Gmail joins and splits
// retain their exact stored IDs across Direct -> Node -> fallback -> Node -> Direct.
func TestGmailThreadIDsSurviveDirectNodeSwitches(t *testing.T) {
	for _, split := range []bool{false, true} {
		t.Run(map[bool]string{false: "join", true: "split"}[split], func(t *testing.T) {
			db := openStore(t, t.TempDir(), store.Writer)
			a := threadMessage(1, "<a@x>", "", nil, "ann@x")
			b := threadMessage(2, "<b@x>", "", nil, "bob@x")
			a.ProviderThreadID, b.ProviderThreadID = "9001", "9001"
			if split {
				b.ProviderThreadID, b.InReplyTo = "9002", a.RFCMessageID
			}
			commitThreadPage(t, db, a, b)
			if _, err := db.ThreadStoredMail(context.Background(), threadAccount); err != nil {
				t.Fatal(err)
			}
			want := queryStrings(t, db, `SELECT id || '=' || thread_id FROM messages ORDER BY id`)
			before := lastSeq(t, db)
			check := func() {
				t.Helper()
				if err := providerRuleIsPure(db, threadAccount); err != nil {
					t.Fatal(err)
				}
				if got := queryStrings(t, db, `SELECT id || '=' || thread_id FROM messages ORDER BY id`); !reflect.DeepEqual(got, want) {
					t.Fatalf("IDs after switch %v, want %v", got, want)
				}
				if moves := rethreads(t, db, before); len(moves) != 0 {
					t.Fatalf("switch regrouped Gmail: %+v", moves)
				}
			}
			for generation, mode := range []string{"node", "fallback", "node"} {
				mmApplyFamily(t, db, FamilyJournal, map[string]any{
					"kind": "ReplaceMailSource", "expectedGeneration": generation,
					"deliveryJobsUnresolved": false, "jobsUnresolved": false, "deletionPending": false,
					"source": map[string]any{"accountID": threadAccount, "kind": "node_backed", "mode": mode,
						"nodeID": mmNode, "logicalMailboxID": threadNodeLogical, "providerIdentity": "gmail:me@x", "generation": generation + 1},
				})
				if _, err := db.ThreadStoredMail(context.Background(), threadAccount); err != nil {
					t.Fatal(err)
				}
				if mode == "node" {
					for index, m := range []store.IncomingMessage{a, b} {
						msg := mmMessage(m.ID)
						msg["from"], msg["subject"], msg["rfcMessageID"] = m.FromEmail, m.Subject, *m.RFCMessageID
						if m.InReplyTo != nil {
							msg["inReplyTo"] = *m.InReplyTo
						}
						membership := mmMembership("INBOX", 1, int64(index+1))
						membership["key"].(map[string]any)["accountID"] = threadAccount
						mmApply(t, db, mmCommit{message: msg, nodeMessage: m.ID, memberships: []map[string]any{membership},
							providerThread: m.ProviderThreadID, scope: mmScope(threadAccount, mmNode, threadNodeLogical)}.op())
					}
				} else {
					commitThreadPage(t, db, a, b)
				}
				check()
			}
			mmApplyFamily(t, db, FamilyJournal, map[string]any{
				"kind": "ReleaseNodeBackedAccountToDirect", "deletionPending": false,
				"source": map[string]any{"accountID": threadAccount, "kind": "node_backed", "mode": "node", "nodeID": mmNode,
					"logicalMailboxID": threadNodeLogical, "providerIdentity": "gmail:me@x", "generation": 3},
			})
			if _, err := db.ThreadStoredMail(context.Background(), threadAccount); err != nil {
				t.Fatal(err)
			}
			commitThreadPage(t, db, a, b)
			check()
		})
	}
}

// A deployed P5 device may have already recorded a header-rule pass. The new rule must
// revisit all its existing Node rows once, including raw Gmail IDs and legacy broken chains.
func TestNodeExistingRowsRegroupOnceForTheNewRule(t *testing.T) {
	for _, scoped := range []bool{false, true} {
		t.Run(map[bool]string{false: "raw", true: "gm2"}[scoped], func(t *testing.T) {
			db := openStore(t, t.TempDir(), store.Writer)
			importPendingCopy(t, db, threadAccount)
			mmNodeBacked(t, db, threadAccount, mmNode, threadNodeLogical, "node")
			provider := "9001"
			if scoped {
				provider = "gm2." + strings.Repeat("0a", 20)
			}
			mmExec(t, db, `UPDATE messages SET provider_thread_id = ? WHERE account_id = ?`, provider, threadAccount)
			// Seed the marker an older release left, without this release's rule/version.
			mmExec(t, db, `INSERT INTO core_store_meta(key,value) VALUES (?, 'header')`, "thread_pass:"+threadAccount)
			seq, err := db.ThreadStoredMail(context.Background(), threadAccount)
			if err != nil || seq == 0 {
				t.Fatalf("existing Node rows: seq %d, err %v", seq, err)
			}
			set, got, headers, err := storedThreadingSet(db, threadAccount)
			if err != nil {
				t.Fatal(err)
			}
			if scoped {
				for i := range set {
					set[i].ProviderThreadID = ""
				}
			}
			want, wantHeaders := threading.Assign(threadAccount, set)
			if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(headers, wantHeaders) {
				t.Fatalf("stored %v/%v, want %v/%v", got, headers, want, wantHeaders)
			}
			// A repeat is a no-op.
			after := lastSeq(t, db)
			if seq, err := db.ThreadStoredMail(context.Background(), threadAccount); err != nil || seq != 0 || lastSeq(t, db) != after {
				t.Fatalf("repeat seq %d, err %v", seq, err)
			}
		})
	}
}

// threadNodeFlip moves the Node-backed account (seeded by mmNodeBacked) to mode through the production
// compare-and-swap, ReplaceMailSource, which bumps the generation from expected to expected+1.
func threadNodeFlip(t *testing.T, db *DB, expected int, mode string) {
	t.Helper()
	mmApplyFamily(t, db, FamilyJournal, map[string]any{
		"kind": "ReplaceMailSource", "expectedGeneration": expected,
		"deliveryJobsUnresolved": false, "jobsUnresolved": false, "deletionPending": false,
		"source": map[string]any{"accountID": threadAccount, "kind": "node_backed", "mode": mode,
			"nodeID": mmNode, "logicalMailboxID": threadNodeLogical, "providerIdentity": "imap:x", "generation": expected + 1},
	})
}

// threadPassMarkerOf is the account's stored existing-rows pass marker ("" for none).
func threadPassMarkerOf(t *testing.T, db *DB) string {
	t.Helper()
	got := queryStrings(t, db, `SELECT value FROM core_store_meta WHERE key = ?`, threadPassKeyPrefix+threadAccount)
	if len(got) == 0 {
		return ""
	}
	return got[0]
}

// A source flip between batches (a real one: every ReplaceMailSource bumps the generation) stops the pass with no
// completion marker; the next run finishes it, and a later flip doesn't run it again.
func TestNodeThreadPassFencesEveryBatchAndResumesAfterASwitch(t *testing.T) {
	db := openStore(t, t.TempDir(), store.Writer)
	importPendingCopy(t, db, threadAccount)
	mmNodeBacked(t, db, threadAccount, mmNode, threadNodeLogical, "fallback")
	previousBatch := threadPassBatch
	threadPassBatch = 1
	t.Cleanup(func() { threadPassBatch = previousBatch; regroupBatchDone = nil })
	flipped := false
	regroupBatchDone = func() {
		if !flipped {
			flipped = true
			threadNodeFlip(t, db, 1, "node")
		}
	}
	if _, err := db.ThreadStoredMail(context.Background(), threadAccount); !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("source flip: %v", err)
	}
	if !flipped {
		t.Fatal("pass did not reach a batch")
	}
	if marker := threadPassMarkerOf(t, db); marker != "" {
		t.Fatalf("stopped pass left marker %q", marker)
	}
	regroupBatchDone = nil
	if _, err := db.ThreadStoredMail(context.Background(), threadAccount); err != nil {
		t.Fatal(err)
	}
	assertStoredIDsArePure(t, db, threadAccount)
	if marker := threadPassMarkerOf(t, db); marker != threadPassRule {
		t.Fatalf("marker %q", marker)
	}
	// A new source generation alone doesn't make the marker stale: the rule is the same in every mode.
	mmExec(t, db, `UPDATE messages SET thread_id = 'thr_uid_stale' WHERE id = ?`, threadAccount+"_c")
	threadNodeFlip(t, db, 2, "fallback")
	after := lastSeq(t, db)
	if seq, err := db.ThreadStoredMail(context.Background(), threadAccount); err != nil || seq != 0 || lastSeq(t, db) != after {
		t.Fatalf("pass reran after a flip: seq %d, err %v", seq, err)
	}
	if got := mmScalar[string](t, db, `SELECT thread_id FROM messages WHERE id = ?`, threadAccount+"_c"); got != "thr_uid_stale" {
		t.Fatalf("pass reran after a flip: %q", got)
	}
}

// An account that stays in Node mode never runs the device's sync engine (ThreadStoredMail's caller), so the
// mirror runs the existing-rows pass: before its first commit of an op list, and on each successful mirror pass of
// the Node (an account without new mail). Legacy header-rule rows regroup under Gmail's threads once, the moves
// are logged, and a repeat changes nothing.
func TestNodeMirrorRegroupsLegacyRowsOfANodeModeAccountOnce(t *testing.T) {
	for _, trigger := range []string{"commit", "passSucceeded"} {
		t.Run(trigger, func(t *testing.T) {
			db := openStore(t, t.TempDir(), store.Writer)
			importPendingCopy(t, db, threadAccount)
			mmNodeBacked(t, db, threadAccount, mmNode, threadNodeLogical, "node")
			// Every legacy row is in one Gmail thread, which the header rule split across several.
			mmExec(t, db, `UPDATE messages SET provider_thread_id = '9001' WHERE account_id = ?`, threadAccount)
			mmExec(t, db, `INSERT INTO core_store_meta(key,value) VALUES (?, 'header')`, threadPassKeyPrefix+threadAccount)
			if got := queryStrings(t, db, `SELECT DISTINCT thread_id FROM messages WHERE account_id = ? AND thread_id IS NOT NULL`, threadAccount); len(got) < 2 {
				t.Fatalf("seed already grouped: %v", got)
			}
			before := lastSeq(t, db)
			// The repeat commits into another Gmail thread, so its own rethread step leaves the 9001 rows alone.
			mirror := func(uid int64) {
				t.Helper()
				if trigger == "passSucceeded" {
					mmApply(t, db, map[string]any{"kind": "RecordNodeMirrorPassSucceeded", "nodeID": mmNode, "at": 1})
					return
				}
				id := threadAccount + "_new" + strconv.FormatInt(uid, 10)
				msg := mmMessage(id)
				msg["rfcMessageID"] = "<new" + strconv.FormatInt(uid, 10) + "@x>"
				membership := mmMembership("INBOX", 1, uid)
				membership["key"].(map[string]any)["accountID"] = threadAccount
				mmApply(t, db, mmCommit{message: msg, nodeMessage: id, memberships: []map[string]any{membership},
					providerThread: strconv.FormatInt(9000+uid, 10), scope: mmScope(threadAccount, mmNode, threadNodeLogical)}.op())
			}
			mirror(1)
			assertStoredIDsArePure(t, db, threadAccount)
			if got := queryStrings(t, db, `SELECT DISTINCT thread_id FROM messages WHERE account_id = ?`, threadAccount); len(got) != 1 {
				t.Fatalf("not regrouped under the Gmail thread: %v", got)
			}
			moved := map[string]bool{}
			for _, c := range rethreads(t, db, before) {
				for _, id := range c.IDs {
					moved[id] = true
				}
			}
			for _, id := range []string{"_l1", "_l2", "_l3", "_a", "_b", "_c", "_n"} {
				if !moved[threadAccount+id] {
					t.Fatalf("%s's move isn't logged as rethreaded: %v", id, moved)
				}
			}
			if marker := mmScalar[string](t, db, `SELECT value FROM core_store_meta WHERE key = ?`, threadPassKeyPrefix+threadAccount); marker != threadPassRule {
				t.Fatalf("marker %q", marker)
			}
			// Once: a stray legacy ID after the marker isn't revisited by the next mirror pass.
			mmExec(t, db, `UPDATE messages SET thread_id = 'thr_uid_stale' WHERE id = ?`, threadAccount+"_l1")
			after := lastSeq(t, db)
			mirror(2)
			if got := mmScalar[string](t, db, `SELECT thread_id FROM messages WHERE id = ?`, threadAccount+"_l1"); got != "thr_uid_stale" {
				t.Fatalf("pass ran again: %q", got)
			}
			for _, c := range rethreads(t, db, after) {
				for _, id := range c.IDs {
					if id != threadAccount+"_new2" {
						t.Fatalf("repeat moved %s", id)
					}
				}
			}
		})
	}
}

// A flaky Node flips the account Node → fallback → Node over and over, each flip a ReplaceMailSource that bumps the
// generation. The existing-rows pass runs once (here from the mirror) and neither the device's pass in fallback nor
// the mirror's after the flip back runs it again: a row left off the rule after the marker stays as it is, and
// nothing is rethreaded.
func TestNodeThreadPassRunsOnceAcrossModeFlips(t *testing.T) {
	db := openStore(t, t.TempDir(), store.Writer)
	importPendingCopy(t, db, threadAccount)
	mmNodeBacked(t, db, threadAccount, mmNode, threadNodeLogical, "node")
	mmExec(t, db, `UPDATE messages SET provider_thread_id = '9001' WHERE account_id = ?`, threadAccount)
	mmExec(t, db, `INSERT INTO core_store_meta(key,value) VALUES (?, 'header')`, threadPassKeyPrefix+threadAccount)
	before := lastSeq(t, db)
	mmApply(t, db, map[string]any{"kind": "RecordNodeMirrorPassSucceeded", "nodeID": mmNode, "at": 1})
	assertStoredIDsArePure(t, db, threadAccount)
	if len(rethreads(t, db, before)) == 0 {
		t.Fatal("legacy rows weren't regrouped")
	}
	if marker := threadPassMarkerOf(t, db); marker != threadPassRule {
		t.Fatalf("marker %q", marker)
	}
	mmExec(t, db, `UPDATE messages SET thread_id = 'thr_uid_stale' WHERE id = ?`, threadAccount+"_l1")
	after := lastSeq(t, db)
	generation := 1
	for round := 0; round < 3; round++ {
		threadNodeFlip(t, db, generation, "fallback")
		generation++
		if seq, err := db.ThreadStoredMail(context.Background(), threadAccount); err != nil || seq != 0 {
			t.Fatalf("round %d fallback pass: seq %d, err %v", round, seq, err)
		}
		threadNodeFlip(t, db, generation, "node")
		generation++
		mmApply(t, db, map[string]any{"kind": "RecordNodeMirrorPassSucceeded", "nodeID": mmNode, "at": float64(round + 2)})
	}
	if got := mmScalar[string](t, db, `SELECT thread_id FROM messages WHERE id = ?`, threadAccount+"_l1"); got != "thr_uid_stale" {
		t.Fatalf("a flip reran the pass: %q", got)
	}
	if moves := rethreads(t, db, after); len(moves) != 0 {
		t.Fatalf("a flip rethreaded: %+v", moves)
	}
	if marker := threadPassMarkerOf(t, db); marker != threadPassRule {
		t.Fatalf("marker %q", marker)
	}
}

// A P6-th build stored "gmail-raw-v1:<generation>" after a pass under this same rule. It counts as done at any
// generation, on the device's pass and the mirror's: no spurious regroup. Any other marker (an older rule's
// "header", or none) still runs the pass once.
func TestThreadPassLegacyMarkers(t *testing.T) {
	for _, tc := range []struct {
		marker string
		runs   bool
	}{{"gmail-raw-v1:1", false}, {"gmail-raw-v1:7", false}, {threadPassRule, false}, {"header", true}, {"gmail-raw-v0", true}} {
		for _, path := range []string{"device", "mirror"} {
			t.Run(tc.marker+"/"+path, func(t *testing.T) {
				db := openStore(t, t.TempDir(), store.Writer)
				importPendingCopy(t, db, threadAccount)
				mode := map[string]string{"device": "fallback", "mirror": "node"}[path]
				mmNodeBacked(t, db, threadAccount, mmNode, threadNodeLogical, mode)
				threadNodeFlip(t, db, 1, mode) // generation 2: neither legacy suffix names it
				mmExec(t, db, `INSERT INTO core_store_meta(key,value) VALUES (?, ?)`, threadPassKeyPrefix+threadAccount, tc.marker)
				pure := providerRuleIsPure(db, threadAccount) == nil
				if pure {
					t.Fatal("seed is already on the rule")
				}
				if path == "device" {
					if _, err := db.ThreadStoredMail(context.Background(), threadAccount); err != nil {
						t.Fatal(err)
					}
				} else {
					mmApply(t, db, map[string]any{"kind": "RecordNodeMirrorPassSucceeded", "nodeID": mmNode, "at": 1})
				}
				ran := providerRuleIsPure(db, threadAccount) == nil
				if ran != tc.runs {
					t.Fatalf("pass ran %v, want %v", ran, tc.runs)
				}
				want := tc.marker
				if tc.runs {
					want = threadPassRule
				}
				if marker := threadPassMarkerOf(t, db); marker != want {
					t.Fatalf("marker %q, want %q", marker, want)
				}
			})
		}
	}
}

// Joining a Node from Direct rewrites the stored set's provenance: the join regroups (even with a done marker).
// The flip itself only makes the pass due (SW-P1: it no longer rethreads the account inside its own transaction);
// the batched pass that follows it regroups and records the marker. Leaving the Node only drops namespaced gm2. IDs,
// which the rule already ignores, so the rows stay on the rule with no pass; the Direct X-GM-THRID backfill (keyed on
// the new generation) is what reads the provider's threads again and regroups.
func TestThreadPassAcrossJoinAndRelease(t *testing.T) {
	db := openStore(t, t.TempDir(), store.Writer)
	importPendingCopy(t, db, threadAccount)
	if _, err := db.ThreadStoredMail(context.Background(), threadAccount); err != nil {
		t.Fatal(err)
	}
	if marker := threadPassMarkerOf(t, db); marker != threadPassRule {
		t.Fatalf("Direct marker %q", marker)
	}
	// A row off the rule (a writer outside it), behind a done marker.
	mmExec(t, db, `UPDATE messages SET thread_id = 'thr_uid_stale' WHERE id = ?`, threadAccount+"_c")
	before := lastSeq(t, db)
	threadNodeFlip(t, db, 0, "node")
	if marker := threadPassMarkerOf(t, db); marker == threadPassRule {
		t.Fatal("the flip left the pass marked done: nothing would regroup the joined account")
	}
	if rethreads(t, db, before) != nil {
		t.Fatal("the flip rethreaded inside its own transaction")
	}
	// What the mirror runs before its first commit, and a fallback sync at its start.
	if _, err := db.ThreadStoredMail(context.Background(), threadAccount); err != nil {
		t.Fatal(err)
	}
	assertStoredIDsArePure(t, db, threadAccount)
	moved := false
	for _, c := range rethreads(t, db, before) {
		moved = moved || slices.Contains(c.IDs, threadAccount+"_c")
	}
	if !moved {
		t.Fatal("the join didn't regroup")
	}
	if marker := threadPassMarkerOf(t, db); marker != threadPassRule {
		t.Fatalf("join marker %q", marker)
	}
	// The Node mirrors namespaced IDs (a non-primary logical mailbox); the rule ignores them.
	mmExec(t, db, `UPDATE messages SET provider_thread_id = 'gm2.' || id WHERE account_id = ?`, threadAccount)
	after := lastSeq(t, db)
	mmApply(t, db, map[string]any{"kind": "RecordNodeMirrorPassSucceeded", "nodeID": mmNode, "at": 1})
	mmApplyFamily(t, db, FamilyJournal, map[string]any{
		"kind": "ReleaseNodeBackedAccountToDirect", "deletionPending": false,
		"source": map[string]any{"accountID": threadAccount, "kind": "node_backed", "mode": "node", "nodeID": mmNode,
			"logicalMailboxID": threadNodeLogical, "providerIdentity": "imap:x", "generation": 1},
	})
	if got := queryStrings(t, db, `SELECT id FROM messages WHERE account_id = ? AND provider_thread_id IS NOT NULL`, threadAccount); len(got) != 0 {
		t.Fatalf("release kept gm2. IDs on %v", got)
	}
	assertStoredIDsArePure(t, db, threadAccount)
	if seq, err := db.ThreadStoredMail(context.Background(), threadAccount); err != nil || seq != 0 {
		t.Fatalf("Direct pass after release: seq %d, err %v", seq, err)
	}
	if moves := rethreads(t, db, after); len(moves) != 0 {
		t.Fatalf("release or the passes after it rethreaded: %+v", moves)
	}
	if pending, _, err := db.ThreadBackfillPending(context.Background(), threadAccount); err != nil || !pending {
		t.Fatalf("Direct backfill after release: pending %v, err %v", pending, err)
	}
}

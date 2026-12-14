package router_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The scenarios of Tests/PlainpostNodeMailModeTests/MailIntentRouterArchiveBatchTests.swift (10), one Go test per
// Swift test, over router-v1's world: Get Me To Zero's Done, every message journaled at once, then sent to the Sync
// Node as archives of up to 100 messages, never one operation per message. The mirrored messages are committed
// directly (the world's seedMessage), so the Node copies are "node-b<index>".

// seedBatch mirrors count linked messages of account 0; their local IDs, in order.
func (w *world) seedBatch(count int) []string {
	w.t.Helper()
	ids := make([]string, count)
	for index := range count {
		ids[index] = w.seed(fmt.Sprintf("b%06d", index), 0, true)
	}
	return ids
}

func nodeCopy(index int) string { return fmt.Sprintf("node-b%06d", index) }

func (w *world) journalBatch(messages []string) []router.JournaledIntent {
	w.t.Helper()
	journaled, err := w.router.JournalArchiveBatch(w.ctx, messages, "Archive")
	if err != nil {
		w.t.Fatal(err)
	}
	return journaled
}

func operationIDs(journaled []router.JournaledIntent) []string {
	out := make([]string, len(journaled))
	for i, entry := range journaled {
		out[i] = entry.OperationID
	}
	return out
}

func (w *world) countRows(query string, args ...any) int {
	w.t.Helper()
	rows, err := w.db.DumpRows(w.ctx, query, args...)
	if err != nil {
		w.t.Fatal(err)
	}
	return len(rows)
}

func (w *world) inState(state sqlite.MailIntentState) int {
	w.t.Helper()
	rows, err := w.db.MailIntents(w.ctx, w.accounts[0], state)
	if err != nil {
		w.t.Fatal(err)
	}
	return len(rows)
}

func TestManyMessagesGoAsAFewNodeArchives(t *testing.T) {
	w := scenario(t, "node")
	const count = 1_000
	messages := w.seedBatch(count)
	before := w.node.MutationPostCount()

	journaled := w.journalBatch(messages)
	if len(journaled) != count || w.inState(sqlite.MailIntentPending) != count {
		t.Fatalf("every message is journaled before anything is sent: %d journaled, %d pending", len(journaled), w.inState(sqlite.MailIntentPending))
	}
	if w.node.MutationPostCount() != before {
		t.Fatal("journaling sent something")
	}
	outcomes := map[string]router.Dispatch{}
	ids := operationIDs(journaled)
	for start := 0; start < len(ids); start += router.ArchiveBatchChunk {
		for id, d := range w.router.DispatchArchiveBatch(w.ctx, ids[start:min(start+router.ArchiveBatchChunk, len(ids))]) {
			outcomes[id] = d
		}
	}
	if posts := w.node.MutationPostCount() - before; posts > count/router.ArchiveBatchChunk {
		t.Fatalf("%d Node mutations for %d messages", posts, count)
	}
	if len(outcomes) != count {
		t.Fatalf("%d outcomes", len(outcomes))
	}
	for id, d := range outcomes {
		if d.Outcome != router.OutcomeConfirmed {
			t.Fatalf("%s: %+v", id, d)
		}
	}
	if got := w.inState(sqlite.MailIntentConfirmed); got != count {
		t.Fatalf("confirmed %d", got)
	}
	// The signed bytes are stored once per chunk, not on each of its rows.
	if envelopes := w.countRows(`SELECT idempotency_key FROM mail_intent_batch_operations`); envelopes > count/router.ArchiveBatchChunk {
		t.Fatalf("%d envelopes", envelopes)
	}
	if rows := w.countRows(`SELECT operation_id FROM mail_intent_journal WHERE canonical_operation IS NOT NULL`); rows != 0 {
		t.Fatalf("%d rows carry their own bytes", rows)
	}
	if stored, _, err := w.db.MailIntentCanonicalOperation(w.ctx, journaled[0].OperationID); err != nil || stored == nil {
		t.Fatalf("a row still reads its chunk's bytes, for replay: %v", err)
	}
}

func TestBatchBytesArePrunedWithTheirRows(t *testing.T) {
	w := scenario(t, "node")
	messages := w.seedBatch(3)
	w.node.ScriptMutationStates("pending")
	journaled := w.journalBatch(messages)
	w.router.DispatchArchiveBatch(w.ctx, operationIDs(journaled))
	envelopes := func() int { return w.countRows(`SELECT idempotency_key FROM mail_intent_batch_operations`) }
	if envelopes() != 1 {
		t.Fatalf("envelopes %d", envelopes())
	}
	if err := w.db.ExecForTest(w.ctx, `DELETE FROM mail_intent_journal WHERE operation_id = ?`, journaled[0].OperationID); err != nil {
		t.Fatal(err)
	}
	if envelopes() != 1 {
		t.Fatal("kept while a row still carries its key")
	}
	if err := w.db.ExecForTest(w.ctx, `DELETE FROM mail_intent_journal`); err != nil {
		t.Fatal(err)
	}
	if envelopes() != 0 {
		t.Fatal("the bytes go with their last row")
	}
}

func TestAStaleEpochChunkIsResignedUnderANewKey(t *testing.T) {
	w := scenario(t, "node")
	messages := w.seedBatch(5)
	w.node.AnswerNextMutationAsStaleEpoch()
	journaled := w.journalBatch(messages)

	outcomes := w.router.DispatchArchiveBatch(w.ctx, operationIDs(journaled))

	for id, d := range outcomes {
		if d.Outcome != router.OutcomeConfirmed {
			t.Fatalf("%s: %+v", id, d)
		}
	}
	key := router.ArchiveBatchKey(operationIDs(journaled))
	newKey := router.OperationIDDerivedFrom("plainpost.mail-intent.rekey\x00" + key)
	if got := w.node.AcceptedIdempotencyKeys(); fmt.Sprint(got) != fmt.Sprint([]string{key, newKey}) {
		t.Fatalf("accepted %v", got)
	}
	for _, entry := range journaled {
		if got := w.intent(entry.OperationID).IdempotencyKey; got != newKey {
			t.Fatalf("key %s", got)
		}
		stored, _, err := w.db.MailIntentCanonicalOperation(w.ctx, entry.OperationID)
		if err != nil {
			t.Fatal(err)
		}
		operation, err := wire.DecodeOperation(stored)
		if err != nil || operation.IdempotencyKey != newKey {
			t.Fatalf("stored under %s: %v", operation.IdempotencyKey, err)
		}
	}
}

func TestRowsLeftPendingDrainAsChunks(t *testing.T) {
	w := scenario(t, "node")
	messages := w.seedBatch(250)
	before := w.node.MutationPostCount()
	w.journalBatch(messages)

	w.drain(0)

	if posts := w.node.MutationPostCount() - before; posts != 3 {
		t.Fatalf("posts %d", posts)
	}
	if got := w.inState(sqlite.MailIntentConfirmed); got != 250 {
		t.Fatalf("confirmed %d", got)
	}
}

func TestOneSettleReplayPerChunk(t *testing.T) {
	w := scenario(t, "node")
	messages := w.seedBatch(150)
	w.node.ScriptMutationStates("pending", "pending")
	journaled := w.journalBatch(messages)
	for id, d := range w.router.DispatchArchiveBatch(w.ctx, operationIDs(journaled)) {
		if d.Outcome != router.OutcomeWaitingForNode {
			t.Fatalf("%s: %+v", id, d)
		}
	}
	before := w.node.MutationPostCount()

	w.settle(0)

	if posts := w.node.MutationPostCount() - before; posts != 2 {
		t.Fatalf("one replay per chunk, not per message: %d", posts)
	}
}

func TestAnUnresolvableMessageFailsAloneNotItsChunk(t *testing.T) {
	w := scenario(t, "node")
	messages := w.seedBatch(5)
	w.node.MakeUnresolvable(nodeCopy(2))
	journaled := w.journalBatch(messages)

	outcomes := w.router.DispatchArchiveBatch(w.ctx, operationIDs(journaled))

	for index, entry := range journaled {
		d := outcomes[entry.OperationID]
		if index == 2 {
			if d.Outcome != router.OutcomeFailed {
				t.Fatalf("the unresolvable message fails: %+v", d)
			}
		} else if d.Outcome != router.OutcomeConfirmed {
			t.Fatalf("row %d: %+v", index, d)
		}
	}
	if got := w.inState(sqlite.MailIntentConfirmed); got != 4 {
		t.Fatalf("confirmed %d", got)
	}
}

func TestAnAlreadyArchivedMessageTheNodeRefusesIsDoneNotFailed(t *testing.T) {
	w := scenario(t, "node")
	messages := w.seedBatch(5)
	// The mirror already shows two of them in Archive (and out of the Inbox).
	for _, index := range []int{1, 3} {
		if err := w.db.ExecForTest(w.ctx, `UPDATE node_mirror_membership_links SET mailbox_path = 'Archive' WHERE node_message_id = ?`,
			nodeCopy(index)); err != nil {
			t.Fatal(err)
		}
	}
	w.node.MakeUnresolvable(nodeCopy(1), nodeCopy(3), nodeCopy(4))
	journaled := w.journalBatch(messages)

	outcomes := w.router.DispatchArchiveBatch(w.ctx, operationIDs(journaled))

	for index, entry := range journaled {
		d := outcomes[entry.OperationID]
		if index == 4 {
			if d.Outcome != router.OutcomeFailed {
				t.Fatalf("the Inbox message the Node refuses fails: %+v", d)
			}
		} else if d.Outcome != router.OutcomeConfirmed {
			t.Fatalf("row %d: %+v", index, d)
		}
	}
	if w.inState(sqlite.MailIntentConfirmed) != 4 || w.inState(sqlite.MailIntentFailed) != 1 {
		t.Fatalf("confirmed %d failed %d", w.inState(sqlite.MailIntentConfirmed), w.inState(sqlite.MailIntentFailed))
	}
}

func TestAnUnresolvableMessageFailsAloneInTheDrain(t *testing.T) {
	w := scenario(t, "node")
	messages := w.seedBatch(4)
	w.node.MakeUnresolvable(nodeCopy(0))
	w.journalBatch(messages)

	w.drain(0)

	if w.inState(sqlite.MailIntentConfirmed) != 3 || w.inState(sqlite.MailIntentFailed) != 1 {
		t.Fatalf("confirmed %d failed %d", w.inState(sqlite.MailIntentConfirmed), w.inState(sqlite.MailIntentFailed))
	}
}

func TestFallbackDispatchesEachArchiveRowDirectly(t *testing.T) {
	w := scenario(t, "node")
	messages := w.seedBatch(5)
	journaled := w.journalBatch(messages)
	w.mustFlip(0, "fallback")
	before := w.node.MutationPostCount()

	outcomes := w.router.DispatchArchiveBatch(w.ctx, operationIDs(journaled))

	if w.node.MutationPostCount() != before {
		t.Fatal("a fallback batch reached the Node")
	}
	if calls := w.direct.log(); len(calls) != 5 {
		t.Fatalf("direct %v", calls)
	}
	for id, d := range outcomes {
		if d.Outcome != router.OutcomeConfirmed {
			t.Fatalf("%s: %+v", id, d)
		}
	}
}

func TestDirectAccountsArchivesAreNotJournaled(t *testing.T) {
	w := scenario(t, "direct")
	message := w.seed("m1", 0, false)
	if _, err := w.router.JournalArchiveBatch(w.ctx, []string{message}, "Archive"); !errors.Is(err, router.ErrNotNodeBacked) {
		t.Fatalf("err %v", err)
	}
	if rows := w.allIntents(0); len(rows) != 0 {
		t.Fatalf("journaled %d", len(rows))
	}
}

// MR-2 in a batch: a row whose message has two Inbox copies on the Node names both, in the one Node archive.
func TestABatchedArchiveNamesEveryInboxCopyOfAMessage(t *testing.T) {
	w := scenario(t, "node")
	messages := w.seedBatch(3)
	w.commitCopy("node-b000001-copy", messages[1], "INBOX", 9101)
	w.commitCopy("node-b000001-sent", messages[1], "Sent", 9102)
	journaled := w.journalBatch(messages)
	for id, d := range w.router.DispatchArchiveBatch(w.ctx, operationIDs(journaled)) {
		if d.Outcome != router.OutcomeConfirmed {
			t.Fatalf("%s: %+v", id, d)
		}
	}
	_, variant := w.accepted(router.ArchiveBatchKey(operationIDs(journaled)))
	raw, _ := variant["messageIDs"].([]any)
	var got []string
	for _, value := range raw {
		id, _ := value.(string)
		got = append(got, id)
	}
	eq(t, got, []string{nodeCopy(0), nodeCopy(1), "node-b000001-copy", nodeCopy(2)}, "the archive's Node messages")
}

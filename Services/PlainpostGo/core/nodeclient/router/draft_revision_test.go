package router_test

import (
	"errors"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Node mode's draft compare-and-set (conversation-state design §3.5): a save expects the Node revision the draft's
// last applied save left (its stored base), not whatever the Node holds now, so another device's save in between
// is a conflict, after a restart too; RebaseDraft is "keep mine".
func TestANodeDraftSaveFromAStaleBaseIsConflicted(t *testing.T) {
	w := scenario(t, "node")
	draftID := w.newDraft("d1", "Hello")
	baseOf := func() int64 {
		t.Helper()
		state, _, err := w.db.DraftRevisionOf(w.ctx, draftID)
		if err != nil {
			t.Fatal(err)
		}
		return state.BaseRevision
	}

	eq(t, w.save(draftID, nil, nil).Outcome, router.OutcomeConfirmed, "first save")
	eq(t, baseOf(), int64(2), "base after the first save")

	// Another device saves right after this device's next save.
	w.node.EditDraftOnAnotherDeviceAfterNextSave()
	eq(t, w.save(draftID, nil, nil).Outcome, router.OutcomeConfirmed, "second save")
	eq(t, baseOf(), int64(4), "base after the second save")
	eq(t, w.node.DraftRevision(draftID), uint64(6), "the Node after the other device's save")

	w.rebuild(nil)
	conflicted := w.save(draftID, nil, nil)
	eq(t, conflicted.Outcome, router.OutcomeFailed, "a save from a stale base")
	if conflicted.DraftConflict == nil || conflicted.DraftConflict.Where != sqlite.DraftConflictNode || conflicted.DraftConflict.Current != 6 ||
		!errors.Is(conflicted.DraftConflict, sqlite.ErrDraftConflict) {
		t.Fatalf("conflict %+v", conflicted.DraftConflict)
	}
	eq(t, w.node.DraftRevision(draftID), uint64(6), "the other device's save stands")
	eq(t, baseOf(), int64(4), "a conflicted save leaves the base")

	if _, err := w.db.RebaseDraft(w.ctx, draftID, conflicted.DraftConflict.Current); err != nil {
		t.Fatal(err)
	}
	kept := w.save(draftID, nil, nil)
	eq(t, kept.Outcome, router.OutcomeConfirmed, "keep mine")
	eq(t, kept.SavedRevision, "8", "saved over the other device's revision")
	eq(t, baseOf(), int64(8), "base after keep mine")
}

// A draft this device has no base for that the Node holds (opened from the Node, from before revisions, after a
// route change): its save never expects the Node's current revision, which would overwrite an edit made elsewhere
// since unseen (#77). It is a conflict naming the Node's revision, before anything is sent; Keep my version
// (RebaseDraft) saves over exactly that revision.
func TestANodeDraftWithoutABaseThatTheNodeHoldsConflicts(t *testing.T) {
	w := scenario(t, "node")
	draftID := w.newDraft("d1", "Hello")
	// Another device saved the draft three times since this device last read it.
	w.node.HoldDraft(draftID, 6)
	posts := w.node.MutationPostCount()

	conflicted := w.save(draftID, nil, nil)
	eq(t, conflicted.Outcome, router.OutcomeFailed, "a first save without a base")
	eq(t, conflicted.Failure, "This draft changed on another device. Keep your version, or keep both.", "failure")
	if conflicted.DraftConflict == nil || conflicted.DraftConflict.Where != sqlite.DraftConflictNode || conflicted.DraftConflict.Current != 6 ||
		!errors.Is(conflicted.DraftConflict, sqlite.ErrDraftConflict) {
		t.Fatalf("conflict %+v", conflicted.DraftConflict)
	}
	eq(t, w.node.MutationPostCount(), posts, "nothing sent")
	eq(t, w.node.DraftRevision(draftID), uint64(6), "the other device's save stands")
	eq(t, w.state(conflicted.OperationID), sqlite.MailIntentFailed, "the save failed")

	if _, err := w.db.RebaseDraft(w.ctx, draftID, conflicted.DraftConflict.Current); err != nil {
		t.Fatal(err)
	}
	kept := w.save(draftID, nil, nil)
	eq(t, kept.Outcome, router.OutcomeConfirmed, "keep mine")
	eq(t, kept.SavedRevision, "8", "saved over exactly the revision the conflict named")
	state, _, err := w.db.DraftRevisionOf(w.ctx, draftID)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, state.BaseRevision, int64(8), "base after keep mine")
}

// A draft made on this device that the Node doesn't have creates it (expects 0), and its base is what the create
// left.
func TestAFreshDeviceDraftCreatesTheNodeDraft(t *testing.T) {
	w := scenario(t, "node")
	draftID := w.newDraft("d1", "Hello")
	d := w.save(draftID, nil, nil)
	eq(t, d.Outcome, router.OutcomeConfirmed, "first save")
	eq(t, d.SavedRevision, "2", "created from 0")
	eq(t, w.node.DraftRevision(draftID), uint64(2), "the Node holds it")
	state, _, err := w.db.DraftRevisionOf(w.ctx, draftID)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, state.BaseRevision, int64(2), "base")
}

// A draft re-opened after a successful save (a new process: the encoder holds nothing) is checked against the base
// that save left: at it the save goes through; once another device saved since, it conflicts.
func TestAReopenedNodeDraftIsCheckedAgainstItsNewBase(t *testing.T) {
	w := scenario(t, "node")
	draftID := w.newDraft("d1", "Hello")
	eq(t, w.save(draftID, nil, nil).Outcome, router.OutcomeConfirmed, "first save")

	w.rebuild(nil)
	w.editDraft(draftID, "Hello again")
	d := w.save(draftID, nil, nil)
	eq(t, d.Outcome, router.OutcomeConfirmed, "a save at the base")
	eq(t, d.SavedRevision, "4", "from the base 2")

	w.rebuild(nil)
	w.node.HoldDraft(draftID, 6)
	w.editDraft(draftID, "Hello once more")
	conflicted := w.save(draftID, nil, nil)
	eq(t, conflicted.Outcome, router.OutcomeFailed, "a save from the base 4 after another device's")
	if conflicted.DraftConflict == nil || conflicted.DraftConflict.Current != 6 {
		t.Fatalf("conflict %+v", conflicted.DraftConflict)
	}
	eq(t, w.node.DraftRevision(draftID), uint64(6), "the other device's save stands")
}

// A send of a draft with no base that the Node holds never leaves: its save stage conflicts first.
func TestASendOfANodeDraftWithoutABaseNeverLeaves(t *testing.T) {
	w := scenario(t, "node")
	draftID := w.newDraft("d1", "Hello")
	w.node.HoldDraft(draftID, 6)
	posts := w.node.MutationPostCount()
	d := w.sendDraft(draftID)
	eq(t, d.Outcome, router.OutcomeFailed, "send")
	if d.DraftConflict == nil || d.DraftConflict.Where != sqlite.DraftConflictNode || d.DraftConflict.Current != 6 {
		t.Fatalf("conflict %+v", d.DraftConflict)
	}
	eq(t, w.node.MutationPostCount(), posts, "nothing sent")
	eq(t, w.inFlight(draftID), false, "the draft is free again")
}

// A first save whose answer was lost, redone after a restart, finds the Node past what its create left (another
// device saved since): a conflict, not a save over it.
func TestARedoneLostCreateConflictsOnceTheDraftMovedOn(t *testing.T) {
	w := scenario(t, "node")
	draftID := w.newDraft("d1", "Hello from the router test")
	w.node.FailNextMutationAfterDispatch(1)
	w.sessions.failReconcile(1)
	d := w.save(draftID, nil, nil)
	eq(t, w.state(d.OperationID), sqlite.MailIntentUncertain, "uncertain")
	w.sessions.drainRetained()
	eq(t, w.node.DraftRevision(draftID), uint64(2), "the lost create landed")
	w.node.HoldDraft(draftID, 4)
	w.rebuild(nil)
	w.settle(0)
	eq(t, w.state(d.OperationID), sqlite.MailIntentFailed, "the redo conflicts")
	eq(t, w.node.DraftRevision(draftID), uint64(4), "the other device's save stands")
}

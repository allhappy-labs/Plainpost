package router_test

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The send scenarios of Tests/PlainpostNodeMailModeTests/MailIntentRouterTests.swift that r1 left for P6-r2 (17:
// sends, the send stage, the queued-send lifetime, the approved hash, send notices), one Go test per Swift test,
// over router-v1's world. A restart is a new router over the same store (rebuild); the transport's retained answer
// survives it as the Swift harness's FakeNodeMailServer does. The absent-journal probe and the ordering-read
// failpoint stay Swift-only plumbing (r1).

func (w *world) sendDraft(draftID string) router.Dispatch {
	w.t.Helper()
	d, err := w.router.SendIntent(w.ctx, draftID, nil, "")
	if err != nil {
		w.t.Fatalf("send %s: %v", draftID, err)
	}
	return d
}

func (w *world) editDraft(draftID, body string) {
	w.t.Helper()
	draft, found, err := w.db.LoadDraft(w.ctx, draftID)
	if err != nil || !found {
		w.t.Fatalf("draft %s: %v", draftID, err)
	}
	draft.BodyPlain = body
	w.storeDraft(draft)
}

func (w *world) inFlight(draftID string) bool {
	w.t.Helper()
	locked, err := w.db.MailIntentSendInFlight(w.ctx, draftID)
	if err != nil {
		w.t.Fatal(err)
	}
	return locked
}

// sendWithLostSave sends a draft whose save answer is lost and whose reconcile fails: the row is uncertain with its
// save key and target revision journaled and no send bytes. drainRetained drops the transport's retained answer.
func (w *world) sendWithLostSave(drainRetained bool) (string, string) {
	w.t.Helper()
	draft := w.newDraft("lost", "Hello")
	w.node.FailNextMutationAfterDispatch(1)
	w.sessions.failReconcile(1)
	d := w.sendDraft(draft)
	if d.Outcome != router.OutcomeUncertain {
		w.t.Fatalf("a lost save: %+v", d)
	}
	record := w.intent(d.OperationID)
	if record.IdempotencyKey != router.SaveKey(d.OperationID) || record.SendRevision == nil || *record.SendRevision != "2" {
		w.t.Fatalf("the save key and revision are journaled: %+v", record)
	}
	if stored, _, _ := w.db.MailIntentCanonicalOperation(w.ctx, d.OperationID); stored != nil {
		w.t.Fatal("no send bytes yet")
	}
	if drainRetained {
		w.sessions.drainRetained()
	}
	return draft, d.OperationID
}

func sentRevision(t *testing.T, w *world, key string) string {
	t.Helper()
	accepted, ok := w.node.Accepted(key)
	if !ok {
		t.Fatalf("no mutation under %s", key)
	}
	operation, err := wire.DecodeOperation(accepted.CanonicalOperation)
	if err != nil {
		t.Fatal(err)
	}
	var send struct {
		DraftID          string `json:"draftID"`
		ExpectedRevision string `json:"expectedRevision"`
		Kind             string `json:"kind"`
	}
	if err := json.Unmarshal(operation.Variant, &send); err != nil || send.Kind != "send" {
		t.Fatalf("not a send: %s", operation.Variant)
	}
	return send.ExpectedRevision
}

func TestAdmittedNodeSendIsNeverRepeatedDirectlyAfterFallback(t *testing.T) {
	w := scenario(t, "node")
	w.node.ScriptMutationStates("applied", "pending")
	d := w.sendDraft(w.newDraft("d1", "Hello"))
	eq(t, d.Outcome, router.OutcomeWaitingForNode, "outcome")
	w.mustFlip(0, "fallback")
	w.drain(0)
	if calls := w.direct.log(); len(calls) != 0 {
		t.Fatalf("direct %v", calls)
	}
	record := w.intent(d.OperationID)
	if record.State != sqlite.MailIntentAdmitted || record.Route == nil || *record.Route != sqlite.MailIntentRouteNode {
		t.Fatalf("record %+v", record)
	}
	eq(t, w.node.MutationCount(), 2, "Node mutations")
}

func TestFallbackSendIsMacOwnedAndNeverReachesNode(t *testing.T) {
	w := scenario(t, "fallback")
	d := w.sendDraft(w.newDraft("d1", "Hello"))
	eq(t, d.Outcome, router.OutcomeConfirmed, "outcome")
	eq(t, len(w.direct.log()), 1, "direct sends")
	w.mustFlip(0, "node")
	w.drain(0)
	eq(t, w.node.MutationCount(), 0, "Node mutations")
	eq(t, w.node.MutationPostCount(), 0, "Node posts")
}

func TestASendWhoseSaveWasLostIsRedoneAfterARestartAndSentOnce(t *testing.T) {
	w := scenario(t, "node")
	_, operationID := w.sendWithLostSave(true)

	w.rebuild(nil)
	w.settle(0)

	eq(t, w.state(operationID), sqlite.MailIntentConfirmed, "state")
	if got := w.node.AcceptedKinds(); !slices.Equal(got, []string{"save_draft", "save_draft", "send"}) {
		t.Fatalf("the save is redone, the send leaves once: %v", got)
	}
	keys, states := w.node.AcceptedIdempotencyKeys(), w.node.AcceptedStates()
	eq(t, keys[len(keys)-1], operationID, "the send's key")
	eq(t, states[len(states)-1], "applied", "the send's state")
	eq(t, sentRevision(t, w, operationID), "4", "the redone save moved the draft to 4; the send is signed there")
	eq(t, *w.intent(operationID).SendRevision, "4", "journaled revision")
}

func TestARedoWhileTheOriginalSaveIsStillPendingSendsOnce(t *testing.T) {
	w := scenario(t, "node")
	w.node.ScriptMutationStates("pending")
	d := w.sendDraft(w.newDraft("d1", "Hello"))
	eq(t, d.Outcome, router.OutcomeWaitingForNode, "the save stays pending on the Node; the send was never signed")
	eq(t, w.state(d.OperationID), sqlite.MailIntentUncertain, "and the row settles later")
	if stored, _, _ := w.db.MailIntentCanonicalOperation(w.ctx, d.OperationID); stored != nil {
		t.Fatal("no send bytes")
	}

	w.rebuild(nil)
	w.settle(0)

	eq(t, w.state(d.OperationID), sqlite.MailIntentConfirmed, "state")
	if got := w.node.AcceptedKinds(); !slices.Equal(got, []string{"save_draft", "save_draft", "send"}) {
		t.Fatalf("kinds %v", got)
	}
	if got := w.node.AcceptedStates(); !slices.Equal(got, []string{"pending", "applied", "applied"}) {
		t.Fatalf("the original save is left as it is: %v", got)
	}
}

// Adapted: Swift lets two settle passes of one router work on one row (disableSingleFlightForTesting); the Go router
// has no such switch, so the two passes are two routers over the store (A, a process whose redone save is held on
// the wire; B, which redoes it again and sends). The rule it pins is the store's: a save stage never fails once its
// send bytes are stored.
func TestASaveStageIsNeverFailedOnceItsSendBytesAreStored(t *testing.T) {
	w := scenario(t, "node")
	_, operationID := w.sendWithLostSave(true)
	a := w.rebuild(nil)
	gate := w.node.Hold("/v1/mutations")
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.SettleAdmitted(w.ctx, w.accounts[0])
	}()
	select {
	case <-gate.Arrived():
	case <-time.After(10 * time.Second):
		t.Fatal("A's redone save never reached the Node")
	}
	heldKey := router.OperationIDDerivedFrom("plainpost.mail-intent.rekey\x00" + router.SaveKey(operationID))
	w.node.ScriptMutationStates("applied", "pending") // B: save applied, send admitted

	w.rebuild(nil)
	w.settle(0)
	if stored, _, _ := w.db.MailIntentCanonicalOperation(w.ctx, operationID); stored == nil {
		t.Fatal("B stored and posted the send")
	}
	// A's held save now meets its key bound to other bytes: a 409, twice.
	w.node.BindKey(heldKey, "applied")
	gate.Release()
	<-done

	record := w.intent(operationID)
	if record.State == sqlite.MailIntentFailed {
		t.Fatal("A's failed save must not fail a send that may have left")
	}
	if !w.inFlight(*record.DraftID) {
		t.Fatal("the draft stays locked")
	}
	if sends := slices.DeleteFunc(w.node.AcceptedKinds(), func(kind string) bool { return kind != "send" }); len(sends) != 1 {
		t.Fatalf("sends %v", sends)
	}
}

func TestARetainedSaveReceiptAttachesToItsSendAfterARestart(t *testing.T) {
	w := scenario(t, "node")
	_, operationID := w.sendWithLostSave(false)

	w.rebuild(nil)
	w.settle(0)

	eq(t, w.state(operationID), sqlite.MailIntentConfirmed, "state")
	if got := w.node.AcceptedKinds(); !slices.Equal(got, []string{"save_draft", "send"}) {
		t.Fatalf("the retained applied save is used, not redone: %v", got)
	}
}

func TestAnUncertainSendWhoseSaveIsRejectedFailsAndUnlocksItsDraft(t *testing.T) {
	w := scenario(t, "node")
	w.node.ScriptMutationStates("rejected")
	draft, operationID := w.sendWithLostSave(true)

	w.settle(0)

	eq(t, w.state(operationID), sqlite.MailIntentFailed, "state")
	if w.inFlight(draft) {
		t.Fatal("the draft lock is released")
	}
	if got := w.node.AcceptedKinds(); !slices.Equal(got, []string{"save_draft"}) {
		t.Fatalf("kinds %v", got)
	}
}

func TestAnUncertainSendWhoseDraftWasEditedFailsAndNeverSends(t *testing.T) {
	w := scenario(t, "node")
	draft, operationID := w.sendWithLostSave(true)
	w.editDraft(draft, "edited while waiting")

	w.rebuild(nil)
	w.settle(0)

	eq(t, w.state(operationID), sqlite.MailIntentFailed, "state")
	if w.inFlight(draft) || slices.Contains(w.node.AcceptedKinds(), "send") {
		t.Fatal("unlocked and never sent")
	}
}

func TestASendIsBoundToTheApprovedSaveRevision(t *testing.T) {
	w := scenario(t, "node")
	w.node.EditDraftOnAnotherDeviceAfterNextSave()

	d := w.sendDraft(w.newDraft("d1", "Hello"))

	eq(t, d.Outcome, router.OutcomeFailed, "a send of content the user never approved must not go out")
	if got := w.node.AcceptedKinds(); !slices.Equal(got, []string{"save_draft", "send"}) {
		t.Fatalf("kinds %v", got)
	}
	if got := w.node.AcceptedStates(); !slices.Equal(got, []string{"applied", "conflicted"}) {
		t.Fatalf("the Node's revision check refused the send: %v", got)
	}
	eq(t, sentRevision(t, w, d.OperationID), "2", "signed at the approved save's revision")
}

func TestAQueuedSendOfAnEditedDraftIsRefusedAndNeverSent(t *testing.T) {
	w := scenario(t, "node")
	draft := w.newDraft("d1", "Hello")
	stored, _, _ := w.db.LoadDraft(w.ctx, draft)
	w.sessions.setReachable(false)
	d := w.sendDraft(draft)
	eq(t, d.Outcome, router.OutcomeWaitingForNode, "outcome")
	eq(t, *w.intent(d.OperationID).ContentHash, stored.ContentHash(), "the approved hash is journaled")
	w.editDraft(draft, "edited after send")

	w.sessions.setReachable(true)
	w.drain(0)
	w.mustFlip(0, "fallback")
	w.drain(0)

	eq(t, w.state(d.OperationID), sqlite.MailIntentFailed, "state")
	eq(t, w.node.MutationPostCount(), 0, "posts")
	eq(t, len(w.direct.log()), 0, "direct")
}

// The 2026-10-25 send that never went: a draft the Node can't take (an older Node without draft uploads, which
// answers the upload 404) fails the Send at once, so it is "Couldn't send" with its draft, never pending with no
// route and "Queued for Sync Node" for ever.
func TestASendWhoseDraftTheNodeCanNeverTakeFailsInsteadOfWaiting(t *testing.T) {
	w := scenario(t, "node")
	w.node.RefuseDraftUploads(true)
	draft := w.newDraft("big", strings.Repeat("photo ", 100_000))

	d := w.sendDraft(draft)

	eq(t, d.Failure, "Your server can't take messages this large yet. Update your server, then send it again.", "failure")
	record := w.intent(d.OperationID)
	if record.State != sqlite.MailIntentFailed || record.Route != nil {
		t.Fatalf("record %+v", record)
	}
	eq(t, w.node.MutationPostCount(), 0, "posts")
	w.drain(0)
	eq(t, w.node.MutationPostCount(), 0, "posts after a later pass")
	if w.inFlight(draft) {
		t.Fatal("the draft may be sent again")
	}
	latest, err := w.db.LatestSendIntents(w.ctx, w.accounts[0])
	if err != nil || len(latest) != 1 || latest[0].State != sqlite.MailIntentFailed {
		t.Fatalf("Drafts marks it Not sent: %+v %v", latest, err)
	}
}

// A draft over the inline cap goes up as a draft upload; its save names the uploaded bytes, and the send follows.
func TestALargeSendGoesUpAsADraftUploadAndIsSent(t *testing.T) {
	w := scenario(t, "node")
	draft := w.newDraft("big", strings.Repeat("photo ", 100_000))

	d := w.sendDraft(draft)

	eq(t, d.Outcome, router.OutcomeConfirmed, "outcome")
	if got := w.node.AcceptedKinds(); !slices.Equal(got, []string{"save_draft", "send"}) {
		t.Fatalf("accepted %v", got)
	}
	if w.node.UploadChunkPosts() != 2 {
		t.Fatalf("%d pieces", w.node.UploadChunkPosts())
	}
	saved, ok := w.node.ReferencedSave(draft)
	if !ok || len(saved) <= 184_320 || !strings.Contains(string(saved), "photo photo") {
		t.Fatalf("the Node saved the uploaded bytes: %d %v", len(saved), ok)
	}
}

// An upload the Node can't take now (it is away or busy) leaves the send queued, never failed; a later pass
// resumes the upload and sends it once.
func TestALargeSendWhoseUploadTheNodeCantTakeNowWaitsAndIsSentLater(t *testing.T) {
	w := scenario(t, "node")
	w.node.FailUploadCompletions(nodetest.UploadFailure{Category: nodetest.ProblemUnavailable}, 2)
	draft := w.newDraft("big", strings.Repeat("photo ", 100_000))

	d := w.sendDraft(draft)

	eq(t, d.Outcome, router.OutcomeWaitingForNode, "outcome")
	eq(t, w.state(d.OperationID), sqlite.MailIntentPending, "state")
	eq(t, w.node.MutationPostCount(), 0, "posts")
	w.drain(0)
	if got := w.node.AcceptedKinds(); !slices.Equal(got, []string{"save_draft", "send"}) {
		t.Fatalf("accepted %v", got)
	}
	eq(t, w.node.UploadChunkPosts(), 4, "the first piece stayed on the Node: one first try, one retry of the last, then the last")
}

// A large Send Later save is taken like a small one: it is filed at expected + 2 and its pin is the digest of the
// uploaded bytes.
func TestALargeSendLaterSaveIsTakenWithItsUploadedBytes(t *testing.T) {
	w := scenario(t, "node")
	draft := w.newDraft("big", strings.Repeat("photo ", 100_000))
	held := w.save(draft, nil, &router.SendLaterSave{CarriesMarkdown: true})
	eq(t, held.Outcome, router.OutcomeConfirmed, "outcome")
	eq(t, held.SavedRevision, "2", "filed at expected + 2")
	keys := w.node.AcceptedIdempotencyKeys()
	if len(keys) != 1 {
		t.Fatalf("keys %v", keys)
	}
	accepted, variant := w.accepted(keys[0])
	if accepted.Kind != "save_draft" || variant["rfc5322Digest"] == nil || variant["rfc5322"] != nil {
		t.Fatalf("a referenced save: %v", variant)
	}
	saved, _ := w.node.ReferencedSave(draft)
	digest := sha256.Sum256(saved)
	if variant["rfc5322Digest"] != base64.RawURLEncoding.EncodeToString(digest[:]) {
		t.Fatal("the save names the bytes the Node saved")
	}
}

// A Node save renders the whole draft, as Swift's DraftRenderer does: its attachments (what makes most drafts large)
// and its recipients' names go into the saved bytes, never left behind.
func TestANodeSaveCarriesTheDraftsAttachmentsAndRecipientNames(t *testing.T) {
	w := scenario(t, "node")
	photo := []byte(strings.Repeat("JPEGDATA", 40_000))
	draft := w.storeDraft(sqlite.DraftRecord{ID: "drf_attached", AccountID: w.accounts[0], From: "user0@example.test",
		To: []string{"jane@example.test"}, Cc: []string{}, Bcc: []string{}, Subject: "Photos", BodyPlain: "See attached.",
		CreatedBy: "local-user", RecipientNames: map[string]string{"jane@example.test": "Jane Doe"},
		Attachments: []sqlite.DraftAttachment{{ID: "att1", Filename: "photo.jpg", MIMEType: "image/jpeg", Data: photo}}})

	d := w.sendDraft(draft.ID)

	eq(t, d.Outcome, router.OutcomeConfirmed, "outcome")
	saved, ok := w.node.ReferencedSave(draft.ID)
	if !ok {
		t.Fatal("a draft over the inline cap with its attachment goes up as an upload")
	}
	for _, want := range []string{`filename="photo.jpg"`, "Jane Doe", base64.StdEncoding.EncodeToString(photo[:57])} {
		if !strings.Contains(string(saved), want) {
			t.Fatalf("the saved bytes lack %q", want)
		}
	}
}

func TestASendOverTheSendingLimitFailsWithItsReason(t *testing.T) {
	w := scenario(t, "node")
	w.node.RefuseSends("sending_limit_reached")
	draft := w.newDraft("d1", "Hello")

	d := w.sendDraft(draft)

	eq(t, d.Failure, "This message has more recipients than Plainpost Sync allows.", "failure")
	eq(t, w.state(d.OperationID), sqlite.MailIntentFailed, "state")
	if w.inFlight(draft) {
		t.Fatal("the draft may be sent again")
	}
}

func TestASendWhoseSaveIsStillOnItsWayIsQueuedNotUncertain(t *testing.T) {
	for _, state := range []string{"recorded", "pending"} {
		t.Run(state, func(t *testing.T) {
			w := scenario(t, "node")
			w.node.ScriptMutationStates(state, state, state, state, state, state, state, state)
			d := w.sendDraft(w.newDraft("d1", "Hello"))
			eq(t, d.Outcome, router.OutcomeWaitingForNode, "outcome")
			if got := w.node.AcceptedKinds(); !slices.Equal(got, []string{"save_draft"}) {
				t.Fatalf("no send signed yet: %v", got)
			}
		})
	}
}

func TestAQueuedSendFailsBackToDraftsAfterAnHourWithoutTheNode(t *testing.T) {
	w := scenario(t, "node")
	w.sessions.setReachable(false)
	d := w.sendDraft(w.newDraft("d1", "Hello"))
	eq(t, d.Outcome, router.OutcomeWaitingForNode, "Queued for Plainpost Sync while it is away")

	w.advance(59 * 60)
	w.drain(0)
	eq(t, w.state(d.OperationID), sqlite.MailIntentPending, "state at 59 min")

	w.advance(2 * 60)
	w.sessions.setReachable(true)
	w.drain(0)
	eq(t, w.state(d.OperationID), sqlite.MailIntentFailed, "never sent long after the user moved on")
	eq(t, w.node.MutationPostCount(), 0, "posts")
}

func TestADraftWithASendInFlightIsLockedAgainstASecondSend(t *testing.T) {
	w := scenario(t, "node")
	draft := w.newDraft("d1", "Hello")
	w.sessions.setReachable(false)
	w.sendDraft(draft)

	if _, err := w.router.SendIntent(w.ctx, draft, nil, ""); !errors.Is(err, router.ErrSendInProgress) {
		t.Fatalf("err %v", err)
	}
	eq(t, len(w.allIntents(0)), 1, "rows")
}

func TestAFallbackSendDeliversOnlyTheApprovedContent(t *testing.T) {
	w := scenario(t, "fallback")
	draft := w.newDraft("d1", "Hello")
	stored, _, _ := w.db.LoadDraft(w.ctx, draft)
	w.sendDraft(draft)
	w.direct.mu.Lock()
	hashes := append([]string{}, w.direct.approvedHashes...)
	w.direct.mu.Unlock()
	if !slices.Equal(hashes, []string{stored.ContentHash()}) {
		t.Fatalf("hashes %v", hashes)
	}
}

func TestOnlyOutcomesTheCallerWasNotToldAreLeftForANotice(t *testing.T) {
	w := scenario(t, "fallback")
	// Interactive: the caller gets the failure.
	w.direct.failNext("refusal", 1)
	interactive := w.sendDraft(w.newDraft("d1", "Hello"))
	eq(t, interactive.Outcome, router.OutcomeFailed, "interactive")
	// Queued in Node mode, then failed by a fallback drain.
	w.mustFlip(0, "node")
	w.sessions.setReachable(false)
	queued := w.sendDraft(w.newDraft("d2", "Hello again"))
	eq(t, queued.Outcome, router.OutcomeWaitingForNode, "queued")
	w.mustFlip(0, "fallback")
	w.direct.failNext("refusal", 1)
	w.drain(0)
	eq(t, w.state(queued.OperationID), sqlite.MailIntentFailed, "state")

	unreported, err := w.db.UnreportedSendOutcomes(w.ctx, -1e18, "", 20)
	if err != nil || len(unreported) != 1 || unreported[0].OperationID != queued.OperationID {
		t.Fatalf("unreported %+v %v", unreported, err)
	}
}

// Go-only (Swift's router is an actor): sends of one draft submitted at once journal one row and send it once.
func TestConcurrentSendsOfOneDraftJournalOneRowAndSendOnce(t *testing.T) {
	w := scenario(t, "node")
	draft := w.newDraft("d1", "Hello")
	w.sessions.setReachable(false)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := w.router.SendIntent(w.ctx, draft, nil, ""); err != nil && !errors.Is(err, router.ErrSendInProgress) {
				t.Errorf("send: %v", err)
			}
		}()
	}
	wg.Wait()
	eq(t, len(w.allIntents(0)), 1, "rows")
	w.sessions.setReachable(true)
	w.drain(0)
	w.drain(0)
	if got := w.node.AcceptedKinds(); !slices.Equal(got, []string{"save_draft", "send"}) {
		t.Fatalf("sent once: %v", got)
	}
}

package nodetest

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/protocol/activity"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func decode[T any](t *testing.T, raw []byte) T {
	t.Helper()
	var value T
	if err := decodeStrict(raw, &value); err != nil {
		t.Fatalf("decode %T from %s: %v", value, raw, err)
	}
	return value
}

func TestStatusOverHTTP2WithTheNodesCertificate(t *testing.T) {
	h := newHarness(t, 1)
	request, _ := http.NewRequest(http.MethodGet, h.node.URL()+"/v1/status", nil)
	response, err := h.node.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	// Unsigned: the verifying Node refuses it in its middleware.
	if response.ProtoMajor != 2 || response.StatusCode != http.StatusUnauthorized || response.TLS == nil ||
		response.TLS.PeerCertificates[0].Subject.CommonName != "node.example.ts.net" {
		t.Fatalf("HTTP/%d %d, TLS %v", response.ProtoMajor, response.StatusCode, response.TLS != nil)
	}
	got := h.send(http.MethodGet, "/v1/status", nil)
	status := decode[statusResultWire](t, got.Body)
	if got.Status != 200 || status.Kind != "node-sync.status-result.v1" || status.State != "ready" || status.Hosted != nil {
		t.Fatalf("status %d %s", got.Status, got.Body)
	}
	h.node.SetStatusHosted(&HostedStatus{State: "active"})
	if got := h.send(http.MethodGet, "/v1/status", nil); !bytes.Contains(got.Body, []byte(`"hosted":{"state":"active"}`)) {
		t.Fatalf("hosted status %s", got.Body)
	}
	if want := []string{"GET /v1/status", "GET /v1/status", "GET /v1/status"}; strings.Join(h.node.Requests(), ",") != strings.Join(want, ",") {
		t.Fatalf("requests %v", h.node.Requests())
	}
	if arrivals := h.node.Arrivals(); arrivals[1].Sequence != "1" || arrivals[2].Sequence != "2" || arrivals[1].BodySHA256 != sha256B64(nil) {
		t.Fatalf("arrivals %+v", arrivals)
	}
}

func TestCapabilities(t *testing.T) {
	h := newHarness(t, 1)
	if got := h.send(http.MethodGet, "/v1/capabilities", nil); got.Status != 404 {
		t.Fatalf("an older Node: %d", got.Status)
	}
	h.node.SetDeltaWait(true)
	h.node.SetUnreadCounts(&UnreadCounts{})
	got := h.send(http.MethodGet, "/v1/capabilities", nil)
	if string(got.Body) != `{"features":["mail_deltas_wait.v1","mail_unread_counts.v1"],"kind":"node-sync.capabilities.v1"}` {
		t.Fatalf("capabilities %s", got.Body)
	}
	got = h.send(http.MethodGet, "/v1/mail/capabilities", nil)
	if string(got.Body) != `{"googleImport":true,"imapImport":true,"kind":"node-sync.mail-capabilities.v1","mirrorCoordinates":true,"multiAccount":true,"version":"1"}` {
		t.Fatalf("mail capabilities %s", got.Body)
	}
	h.node.SetServesMailMode(false)
	if got := h.send(http.MethodGet, "/v1/mail/capabilities", nil); got.Status != 404 {
		t.Fatalf("a Node before mail mode: %d", got.Status)
	}
}

func TestMailAccountsListsAssignmentsWithEpochs(t *testing.T) {
	h := newHarness(t, 1)
	h.node.SetListingEpoch(AccountB, 4)
	got := h.send(http.MethodGet, "/v1/mail/accounts", nil)
	result := decode[mailAccountsResultWire](t, got.Body)
	if len(result.Accounts) != 2 || !result.Accounts[0].Primary || result.Accounts[1].ProviderIdentity != "user1@example.test" ||
		result.Accounts[1].Assignments[0].AuthorityEpoch != "4" || result.PrimaryState != "available" {
		t.Fatalf("accounts %s", got.Body)
	}
	// Assignments are sorted maps, as the Node's MarshalJSON writes them.
	if !bytes.Contains(got.Body, []byte(`{"authorityEpoch":"1","displayName":"Inbox","logicalMailboxID":"ERERERERERERERERERERERERERERERERERERERERERE","mailboxHandle":"INBOX","role":"inbox"}`)) {
		t.Fatalf("assignment order %s", got.Body)
	}
	h.node.SetListedAccounts()
	if result := decode[mailAccountsResultWire](t, h.send(http.MethodGet, "/v1/mail/accounts", nil).Body); result.PrimaryState != "none" {
		t.Fatalf("no accounts: %s", result.PrimaryState)
	}
}

func TestSnapshotPagesNewestFirstAndCoordinatesAndMessage(t *testing.T) {
	h := newHarness(t, 1)
	for index, id := range []string{"m1", "m2", "m3"} {
		h.node.AddMessage(MessageSpec{ID: id, RFCMessageID: ptr("<" + id + "@example.test>"), ReceivedAt: Epoch.Add(time.Duration(index) * time.Minute),
			Memberships: []Membership{{Path: "INBOX", UIDValidity: 7, UID: uint32(index + 1), Flags: []string{"seen", "flagged"}}}})
	}
	h.node.AddMessage(MessageSpec{ID: "other", Logical: ptr(AccountB), Memberships: []Membership{{Path: "INBOX", UIDValidity: 1, UID: 1}}})
	first := decode[snapshotPageWire](t, h.send(http.MethodPost, "/v1/mail/snapshot", SnapshotRequestBody(AccountA, "", 2)).Body)
	if len(first.Messages) != 2 || first.Messages[0].ID != "m3" || first.Messages[1].ID != "m2" || first.NextCursor == "" {
		t.Fatalf("first page %+v", first)
	}
	second := decode[snapshotPageWire](t, h.send(http.MethodPost, "/v1/mail/snapshot", SnapshotRequestBody(AccountA, first.NextCursor, 2)).Body)
	if len(second.Messages) != 1 || second.Messages[0].ID != "m1" || second.NextCursor != "" {
		t.Fatalf("second page %+v", second)
	}
	// A head that moved makes the continued snapshot stale.
	h.node.Touch("m1")
	if got := h.send(http.MethodPost, "/v1/mail/snapshot", SnapshotRequestBody(AccountA, first.NextCursor, 2)); got.Status != 409 ||
		!bytes.Contains(got.Body, []byte(`"stale_cursor"`)) {
		t.Fatalf("stale continuation %d %s", got.Status, got.Body)
	}
	coordinates := decode[mirrorCoordinatesResultWire](t, h.send(http.MethodPost, "/v1/mail/mirror/coordinates", CoordinatesRequestBody("m1", "missing")).Body)
	if len(coordinates.Records) != 1 || coordinates.Records[0].Memberships[0].UID != "1" ||
		strings.Join(coordinates.Records[0].Memberships[0].Flags, ",") != "flagged,seen" {
		t.Fatalf("coordinates %+v", coordinates)
	}
	h.node.SetConflicting("m2")
	if got := h.send(http.MethodPost, "/v1/mail/mirror/coordinates", CoordinatesRequestBody("m2")); got.Status != 409 {
		t.Fatalf("conflicting coordinates %d", got.Status)
	}
	message := decode[messageResultWire](t, h.send(http.MethodGet, MessagePath(AccountA, "m2"), nil).Body)
	if message.Message.ID != "m2" || *message.Message.TextBody.Value != "Body text" {
		t.Fatalf("message %+v", message)
	}
	if got := h.send(http.MethodGet, MessagePath(AccountB, "m2"), nil); got.Status != 404 {
		t.Fatalf("another mailbox's message: %d", got.Status)
	}
}

func TestSnapshotByteBudgetOmitsBodiesAndRefusesUnfittable(t *testing.T) {
	h := newHarness(t, 1)
	h.node.AddMessage(MessageSpec{ID: "big", Text: strings.Repeat("x", 100), ReceivedAt: Epoch.Add(time.Minute), Memberships: []Membership{{Path: "INBOX", UIDValidity: 1, UID: 2}}})
	h.node.AddMessage(MessageSpec{ID: "small", Text: "s", ReceivedAt: Epoch, Memberships: []Membership{{Path: "INBOX", UIDValidity: 1, UID: 1}}})
	h.node.SetSnapshotByteBudget(ptr(10))
	page := decode[snapshotPageWire](t, h.send(http.MethodPost, "/v1/mail/snapshot", SnapshotRequestBody(AccountA, "", 50)).Body)
	// The lone oversized message goes with its bodies omitted; the next still fits the budget.
	if len(page.Messages) != 2 || page.Messages[0].ID != "big" || page.Messages[0].TextBody.State != BodyOmittedOversized ||
		page.Messages[1].TextBody.State != BodyComplete || page.NextCursor != "" {
		t.Fatalf("lone oversized page %+v", page)
	}
	h.node.MakeUnfittable("big", true)
	if got := h.send(http.MethodPost, "/v1/mail/snapshot", SnapshotRequestBody(AccountA, "", 50)); got.Status != 409 {
		t.Fatalf("unfittable %d", got.Status)
	}
	if served := h.node.SnapshotServed(); len(served) != 2 || served[0] != "big" {
		t.Fatalf("served %v", served)
	}
}

func TestDeltasPageChangesAndStaleCursor(t *testing.T) {
	h := newHarness(t, 1)
	start := decode[mailDeltaPageWire](t, h.send(http.MethodPost, "/v1/mail/deltas", DeltaRequestBody("", 2, 0)).Body)
	if start.NextCursor != "d:0" || len(start.Changes) != 0 || start.Kind != "node-sync.mail-delta-page.v1" {
		t.Fatalf("initial page %+v", start)
	}
	h.node.AddMessage(MessageSpec{ID: "m1", Memberships: []Membership{{Path: "INBOX", UIDValidity: 1, UID: 1}}})
	h.node.RemoveMembership("m1", "INBOX")
	h.node.EpochReset(AccountA)
	page := decode[mailDeltaPageWire](t, h.send(http.MethodPost, "/v1/mail/deltas", DeltaRequestBody("d:0", 2, 0)).Body)
	if len(page.Changes) != 2 || page.Changes[0].Kind != "upsert" || *page.Changes[0].MessageID != "m1" || page.Changes[1].MessageID != nil ||
		page.NextCursor != "d:2" || page.Revision != "4" {
		t.Fatalf("page %+v", page)
	}
	// Like the Node, a cursor is bound to the limit it was minted with: "d:2" came at limit 2 (ENG-1).
	for _, limit := range []uint16{1, 50} {
		if got := h.send(http.MethodPost, "/v1/mail/deltas", DeltaRequestBody("d:2", limit, 0)); got.Status != 409 {
			t.Fatalf("d:2 at limit %d: %d", limit, got.Status)
		}
	}
	h.node.SetDeltaWait(true)
	if got := h.send(http.MethodPost, "/v1/mail/deltas", DeltaRequestBody("d:2", 1, 25000)); got.Status != 409 || h.node.MaxHeldDeltaReads() != 0 {
		t.Fatalf("a held read at another limit is refused before it holds: %d, held %d", got.Status, h.node.MaxHeldDeltaReads())
	}
	h.node.SetDeltaWait(false)
	h.node.FailNextDeltaWithStaleCursor()
	if got := h.send(http.MethodPost, "/v1/mail/deltas", DeltaRequestBody("d:2", 2, 0)); got.Status != 409 {
		t.Fatalf("stale delta %d", got.Status)
	}
	h.node.FailRoute("/v1/mail/deltas", ProblemAnswer(ProblemUnavailable, ""), 1)
	if got := h.send(http.MethodPost, "/v1/mail/deltas", DeltaRequestBody("d:2", 2, 0)); got.Status != 503 {
		t.Fatalf("failed route %d", got.Status)
	}
}

func TestHeldDeltaReadWaitsOnTheClock(t *testing.T) {
	h := newHarness(t, 1)
	if got := h.send(http.MethodPost, "/v1/mail/deltas", DeltaRequestBody("d:0", 50, 25000)); got.Status != 400 {
		t.Fatalf("an older Node refuses the wait field: %d", got.Status)
	}
	h.node.SetDeltaWait(true)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// The wait ends on the Node's clock.
	done := make(chan nodeclient.Response, 1)
	go func() { done <- h.send(http.MethodPost, "/v1/mail/deltas", DeltaRequestBody("d:0", 50, 25000)) }()
	if err := h.clock.WaitForTimers(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if h.node.HeldDeltaReads() != 1 {
		t.Fatalf("held %d", h.node.HeldDeltaReads())
	}
	h.clock.Advance(25 * time.Second)
	if page := decode[mailDeltaPageWire](t, (<-done).Body); len(page.Changes) != 0 {
		t.Fatalf("timed-out page %+v", page)
	}

	// A change ends it at once.
	go func() { done <- h.send(http.MethodPost, "/v1/mail/deltas", DeltaRequestBody("d:0", 50, 25000)) }()
	if err := h.clock.WaitForTimers(ctx, 1); err != nil {
		t.Fatal(err)
	}
	h.node.Touch("absent") // no such message: nothing published
	h.node.BaselineComplete(AccountA)
	if page := decode[mailDeltaPageWire](t, (<-done).Body); len(page.Changes) != 1 || page.Changes[0].Kind != "baseline_complete" {
		t.Fatalf("woken page %+v", page)
	}
	if h.node.MaxHeldDeltaReads() != 1 || h.node.DeltaWaitRequests() != 3 || h.clock.Pending() != 0 {
		t.Fatalf("held max %d, wait requests %d, timers %d", h.node.MaxHeldDeltaReads(), h.node.DeltaWaitRequests(), h.clock.Pending())
	}
}

func TestAttachmentStreamsItsBytes(t *testing.T) {
	h := newHarness(t, 1)
	payload := bytes.Repeat([]byte("attachment"), 1000)
	h.node.AddMessage(MessageSpec{ID: "m1", Memberships: []Membership{{Path: "INBOX", UIDValidity: 1, UID: 1}},
		Attachments: []StoredAttachment{{Metadata: Attachment{ID: "att-1", Filename: "a.bin", MIME: "application/octet-stream", Size: "10000", Disposition: "attachment"}, Bytes: payload}}})
	var sink bytes.Buffer
	head, err := h.session.Stream(context.Background(), nodeclient.Request{Method: http.MethodGet, Path: AttachmentPath(AccountA, "att-1")}, &sink)
	if err != nil || head.Status != 200 || head.Bytes != int64(len(payload)) || !bytes.Equal(sink.Bytes(), payload) ||
		head.Header.Get("Content-Disposition") != "attachment; filename=a.bin" {
		t.Fatalf("stream %+v %v", head, err)
	}
	if state := h.custodyState(); state.NextSequence != 2 || state.Pending != nil {
		t.Fatalf("custody after the stream %+v", state)
	}
}

func TestUnreadCounts(t *testing.T) {
	h := newHarness(t, 1)
	if got := h.send(http.MethodGet, "/v1/mail/unread-counts", nil); got.Status != 404 {
		t.Fatalf("without the route: %d", got.Status)
	}
	h.node.SetUnreadCounts(&UnreadCounts{Accounts: []AccountUnreadCounts{{Logical: AccountA, Mailboxes: []MailboxUnreadCount{{Path: "INBOX", Inbox: true, Unread: 3}}}}})
	h.node.FailUnreadCounts(1)
	if got := h.send(http.MethodGet, "/v1/mail/unread-counts", nil); got.Status != 503 {
		t.Fatalf("failing: %d", got.Status)
	}
	got := h.send(http.MethodGet, "/v1/mail/unread-counts", nil)
	if string(got.Body) != `{"accounts":[{"logicalMailboxID":"ERERERERERERERERERERERERERERERERERERERERERE","mailboxes":[{"inbox":true,"mailboxPath":"INBOX","unread":"3"}]}],"kind":"node-sync.mail-unread-counts.v1"}` {
		t.Fatalf("counts %s", got.Body)
	}
}

// signedOperation signs a variant through the session (the lane's custody) after the epoch is set.
func signedOperation(t *testing.T, h *harness, key string, variant any) []byte {
	t.Helper()
	raw, err := json.Marshal(variant)
	if err != nil {
		t.Fatal(err)
	}
	operation, err := h.session.SignMutation(context.Background(), AccountA, key, raw, activity.OperationActor{})
	if err != nil {
		t.Fatal(err)
	}
	return EncodeMutationBody(operation)
}

func TestMutationsDedupeByKeyAndDecide(t *testing.T) {
	h := newHarness(t, 1)
	if _, err := h.session.SignMutation(context.Background(), AccountA, "k", []byte(`{}`), activity.OperationActor{}); err == nil {
		t.Fatal("signed without an authority epoch")
	}
	h.session.SetAuthorityEpoch(AccountA, 2)
	h.session.SetAuthorityEpoch(AccountA, 1) // epochs only rise
	if epoch, _ := h.session.AuthorityEpoch(AccountA); epoch != 2 {
		t.Fatalf("epoch %d", epoch)
	}
	archive := signedOperation(t, h, "k-archive", messageIDsVariantWire{Kind: "archive", MessageIDs: []string{"m1"}})
	operation, canonical, err := DecodeMutationBody(archive)
	if err != nil || operation.AuthorityEpoch != 2 || operation.NodeID != VectorNode || operation.ClientID != LaneEnrollment(1).ClientID {
		t.Fatalf("operation %+v %v", operation, err)
	}
	unsigned, _ := UnsignedOperation(canonical)
	if !verifyP256(h.custody.PublicKey(), OperationTranscript(unsigned), operation.Signature) {
		t.Fatal("the operation's signature doesn't verify under the custody key")
	}
	h.node.ScriptMutationStates("pending")
	if got := decode[mutationResultWire](t, h.send(http.MethodPost, "/v1/mutations", archive).Body); got.State != "pending" || got.IdempotencyKey != "k-archive" {
		t.Fatalf("first %+v", got)
	}
	// The same bytes replay the stored state; once settled, its new state.
	h.node.SettlePendingMutations("applied")
	if got := decode[mutationResultWire](t, h.send(http.MethodPost, "/v1/mutations", archive).Body); got.State != "applied" {
		t.Fatalf("replay %+v", got)
	}
	// Other bytes under the bound key are a 409.
	other := signedOperation(t, h, "k-archive", messageIDsVariantWire{Kind: "archive", MessageIDs: []string{"m2"}})
	if got := h.send(http.MethodPost, "/v1/mutations", other); got.Status != 409 {
		t.Fatalf("rebound key %d", got.Status)
	}
	// Unresolvable messages and an epoch below the listing's are conflicted.
	h.node.MakeUnresolvable("m9")
	if got := decode[mutationResultWire](t, h.send(http.MethodPost, "/v1/mutations",
		signedOperation(t, h, "k-unresolvable", messageIDsVariantWire{Kind: "archive", MessageIDs: []string{"m9"}})).Body); got.State != "conflicted" {
		t.Fatalf("unresolvable %+v", got)
	}
	h.node.SetListingEpoch(AccountA, 3)
	if got := decode[mutationResultWire](t, h.send(http.MethodPost, "/v1/mutations",
		signedOperation(t, h, "k-stale", messageIDsVariantWire{Kind: "delete", MessageIDs: []string{"m1"}})).Body); got.State != "conflicted" {
		t.Fatalf("stale epoch %+v", got)
	}
	h.session.SetAuthorityEpoch(AccountA, 3)
	h.node.AnswerNextMutationAsStaleEpoch()
	if got := decode[mutationResultWire](t, h.send(http.MethodPost, "/v1/mutations",
		signedOperation(t, h, "k-moved", messageIDsVariantWire{Kind: "delete", MessageIDs: []string{"m1"}})).Body); got.State != "conflicted" {
		t.Fatalf("epoch moved %+v", got)
	}
	if result := decode[mailAccountsResultWire](t, h.send(http.MethodGet, "/v1/mail/accounts", nil).Body); result.Accounts[0].Assignments[0].AuthorityEpoch != "4" {
		t.Fatalf("listing epoch after the move %+v", result.Accounts[0].Assignments[0])
	}
	if h.node.MutationCount() != 4 || h.node.MutationPostCount() != 6 || strings.Join(h.node.AcceptedKinds(), ",") != "archive,archive,delete,delete" ||
		strings.Join(h.node.AcceptedStates(), ",") != "applied,conflicted,conflicted,conflicted" {
		t.Fatalf("accepted %v %v (%d/%d)", h.node.AcceptedKinds(), h.node.AcceptedStates(), h.node.MutationCount(), h.node.MutationPostCount())
	}
	if logical, _ := h.node.LastMutationLogical(); logical != AccountA {
		t.Fatal("last mutation mailbox")
	}
}

func TestMutationLostAfterDispatchIsRecordedAndSendsCanBeRefused(t *testing.T) {
	h := newHarness(t, 1)
	h.session.SetAuthorityEpoch(AccountA, 1)
	body := signedOperation(t, h, "k-lost", setReadVariant{Kind: "set_read", MessageIDs: []string{"m1"}, Read: false})
	h.node.FailNextMutationAfterDispatch(1)
	_, err := h.session.Send(context.Background(), nodeclient.Request{Method: http.MethodPost, Path: "/v1/mutations", Body: body})
	if !errors.Is(err, nodeclient.ErrTransportFailureAfterDispatch) {
		t.Fatalf("lost answer: %v", err)
	}
	if accepted, ok := h.node.Accepted("k-lost"); !ok || accepted.Kind != "set_unread" || accepted.State != "applied" {
		t.Fatalf("accepted %+v", accepted)
	}
	if state := h.custodyState(); state.Pending == nil || state.Pending.Sequence != 1 || state.Retained == nil || state.RetainedKey != "k-lost" {
		t.Fatalf("custody keeps the uncertain mutation: %+v", state)
	}
	pending := h.custodyState().Pending
	if _, err := h.custody.Settle(context.Background(), laneAccount, &nodeclient.Reservation{Sequence: pending.Sequence, IssuedAt: pending.IssuedAt, Digest: pending.Digest},
		nodeclient.SettleOutcome{Kind: nodeclient.SettleCommit}); err != nil {
		t.Fatal(err)
	}
	h.node.RefuseSends("sending_limit_reached")
	refused := h.send(http.MethodPost, "/v1/mutations", signedOperation(t, h, "k-send", draftRevisionVariant{DraftID: "d1", ExpectedRevision: "1", Kind: "send"}))
	if refused.Status != 409 || !bytes.Contains(refused.Body, []byte(`"reason":"sending_limit_reached"`)) {
		t.Fatalf("refused send %d %s", refused.Status, refused.Body)
	}
	if _, ok := h.node.Accepted("k-send"); ok {
		t.Fatal("a refused send was recorded")
	}
}

type setReadVariant struct {
	Kind       string   `json:"kind"`
	MessageIDs []string `json:"messageIDs"`
	Read       bool     `json:"read"`
}

type draftRevisionVariant struct {
	DraftID          string `json:"draftID"`
	ExpectedRevision string `json:"expectedRevision"`
	Kind             string `json:"kind"`
}

type saveDraftVariant struct {
	DraftID          string `json:"draftID"`
	ExpectedRevision string `json:"expectedRevision"`
	Kind             string `json:"kind"`
	RFC5322          string `json:"rfc5322"`
	RFC5322Bytes     uint32 `json:"rfc5322Bytes"`
}

func TestDraftRevisionsGuardSavesAndSends(t *testing.T) {
	h := newHarness(t, 1)
	h.session.SetAuthorityEpoch(AccountA, 1)
	save := func(key, expected string) string {
		body := signedOperation(t, h, key, saveDraftVariant{DraftID: "d1", ExpectedRevision: expected, Kind: "save_draft",
			RFC5322: base64.RawURLEncoding.EncodeToString([]byte("Subject: x\r\n\r\nx")), RFC5322Bytes: 15})
		return decode[mutationResultWire](t, h.send(http.MethodPost, "/v1/mutations", body).Body).State
	}
	if got := h.send(http.MethodGet, "/v1/drafts/d1", nil); got.Status != 404 {
		t.Fatalf("unknown draft %d", got.Status)
	}
	if state := save("k1", "0"); state != "applied" || h.node.DraftRevision("d1") != 2 {
		t.Fatalf("first save %s, revision %d", state, h.node.DraftRevision("d1"))
	}
	h.node.EditDraftOnAnotherDeviceAfterNextSave()
	if state := save("k2", "2"); state != "applied" || h.node.DraftRevision("d1") != 6 {
		t.Fatalf("second save %s, revision %d", state, h.node.DraftRevision("d1"))
	}
	if state := save("k3", "4"); state != "conflicted" {
		t.Fatalf("a save at an old revision %s", state)
	}
	if got := decode[draftStateWire](t, h.send(http.MethodGet, "/v1/drafts/d1", nil).Body); got.Revision != "6" || got.State != "appended" {
		t.Fatalf("draft state %+v", got)
	}
}

type scheduleJobVariant struct {
	DueAt   string `json:"dueAt"`
	JobID   string `json:"jobID"`
	JobKind string `json:"jobKind"`
	Kind    string `json:"kind"`
	Payload string `json:"payload"`
}

func TestSnoozeIsAScheduledJobReadBack(t *testing.T) {
	h := newHarness(t, 1)
	h.session.SetAuthorityEpoch(AccountA, 1)
	schedule := signedOperation(t, h, "k-snooze", scheduleJobVariant{DueAt: "2027-01-16T08:00:00Z", JobID: "job-1", JobKind: "snooze_return",
		Kind: "schedule_job", Payload: "e30"})
	if got := decode[mutationResultWire](t, h.send(http.MethodPost, "/v1/mutations", schedule).Body); got.State != "applied" {
		t.Fatalf("schedule %+v", got)
	}
	read := canonicalJSON(scheduledJobsReadRequestWire{JobKind: "snooze_return", Kind: "node-sync.scheduled-jobs-read-request.v1",
		LogicalMailboxID: identity.EncodeLogicalMailboxID(AccountA)})
	got := h.send(http.MethodPost, "/v1/scheduled-jobs/read", read)
	if string(got.Body) != `{"jobs":[{"dueAt":"2027-01-16T08:00:00Z","jobID":"job-1","jobKind":"snooze_return","payload":"e30","state":"scheduled"}],"kind":"node-sync.scheduled-jobs-result.v1"}` {
		t.Fatalf("jobs %s", got.Body)
	}
	cancel := signedOperation(t, h, "k-cancel", struct {
		JobID string `json:"jobID"`
		Kind  string `json:"kind"`
	}{JobID: "job-1", Kind: "cancel_scheduled_job"})
	h.send(http.MethodPost, "/v1/mutations", cancel)
	if jobs := h.node.ScheduledJobs(); len(jobs) != 1 || jobs[0].State != "cancelled" {
		t.Fatalf("after cancel %+v", jobs)
	}
	if got := h.send(http.MethodPost, "/v1/snooze", nil); got.Status != 404 {
		t.Fatalf("/v1/snooze is not a Node route: %d", got.Status)
	}
}

func TestSearchV2(t *testing.T) {
	h := newHarness(t, 1)
	for index, subject := range []string{"Invoice March", "Lunch", "invoice April"} {
		h.node.AddMessage(MessageSpec{ID: "m" + string(rune('1'+index)), Subject: subject, ReceivedAt: Epoch.Add(time.Duration(index) * time.Minute),
			Memberships: []Membership{{Path: "INBOX", UIDValidity: 1, UID: uint32(index + 1)}}})
	}
	h.node.AddMessage(MessageSpec{ID: "b1", Subject: "invoice B", Logical: ptr(AccountB), Memberships: []Membership{{Path: "INBOX", UIDValidity: 1, UID: 1}}})
	request := func(after string, mailboxes ...identity.LogicalMailboxID) searchPageV2Wire {
		ids := []string{}
		for _, mailbox := range mailboxes {
			ids = append(ids, identity.EncodeLogicalMailboxID(mailbox))
		}
		body := canonicalJSON(searchRequestWire{After: after, Kind: "node-sync.search-request.v2", Limit: 1, LogicalMailboxIDs: ids, Query: "INVOICE"})
		return decode[searchPageV2Wire](t, h.send(http.MethodPost, "/v1/search", body).Body)
	}
	first := request("", AccountA)
	if len(first.Messages) != 1 || first.Messages[0].ID != "m3" || first.NextCursor != "1" || !first.BodySearched || first.Owners[0] != identity.EncodeLogicalMailboxID(AccountA) {
		t.Fatalf("first page %+v", first)
	}
	if second := request(first.NextCursor, AccountA); len(second.Messages) != 1 || second.Messages[0].ID != "m1" || second.NextCursor != "" {
		t.Fatalf("second page %+v", second)
	}
	if all := request("", AccountB); all.Messages[0].ID != "b1" {
		t.Fatalf("mailbox B %+v", all)
	}
	v1 := []byte(`{"after":"","kind":"node-sync.search-request.v1","limit":1,"logicalMailboxIDs":[],"query":"x"}`)
	if got := h.send(http.MethodPost, "/v1/search", v1); got.Status != 400 || h.node.Searches() != 3 {
		t.Fatalf("v1 kind %d, searches %d", got.Status, h.node.Searches())
	}
}

// user_records_cas.v1 as the Node answers it: a stale expected revision is a 409 conflict with the stored record, the
// tenant scope is its own sequence.
func TestUserRecordCompareAndSetAndTenantScope(t *testing.T) {
	h := newHarness(t, 1)
	expected := func(v string) *string { return &v }
	put := func(op, scope string, revision *string) []byte {
		return canonicalJSON(userRecordPutRequestWire{ExpectedRevision: revision, Kind: "node-sync.user-record-put-request.v1", OperationID: op, Payload: b64([]byte(`{"a":1}`)), Scope: scope})
	}
	if got := decode[userRecordResultWire](t, h.send(http.MethodPut, "/v1/user-records/template.v1/t", put("op-1", "", expected("0"))).Body); got.Revision != "1" {
		t.Fatalf("create %+v", got)
	}
	stale := h.send(http.MethodPut, "/v1/user-records/template.v1/t", put("op-2", "", expected("0")))
	conflict := decode[userRecordConflictWire](t, stale.Body)
	if stale.Status != http.StatusConflict || conflict.Kind != "node-sync.user-record-conflict.v1" || conflict.UserRecord == nil || conflict.UserRecord.Revision != "1" {
		t.Fatalf("stale %d %s", stale.Status, stale.Body)
	}
	if got := decode[userRecordResultWire](t, h.send(http.MethodPut, "/v1/user-records/template.v1/t", put("op-1", "tenant", expected("0"))).Body); got.Revision != "1" {
		t.Fatalf("tenant create %+v", got)
	}
	absent := h.send(http.MethodPut, "/v1/user-records/template.v1/u", put("op-3", "tenant", expected("4")))
	if absent.Status != http.StatusConflict || string(absent.Body) != `{"kind":"node-sync.user-record-conflict.v1"}` {
		t.Fatalf("absent %d %s", absent.Status, absent.Body)
	}
	if len(h.node.UserRecords()) != 1 || len(h.node.TenantRecords()) != 1 {
		t.Fatalf("member %+v tenant %+v", h.node.UserRecords(), h.node.TenantRecords())
	}
	body := canonicalJSON(userRecordChangesRequestWire{Kind: "node-sync.user-record-changes-request.v1", Limit: 10, Scope: "tenant", Since: "0"})
	if page := decode[userRecordChangesResultWire](t, h.send(http.MethodPost, "/v1/user-records/changes", body).Body); len(page.Records) != 1 || page.Revision != "1" {
		t.Fatalf("tenant changes %+v", page)
	}
}

func TestUserRecords(t *testing.T) {
	h := newHarness(t, 1)
	put := canonicalJSON(userRecordPutRequestWire{Kind: "node-sync.user-record-put-request.v1", OperationID: "op-1", Payload: b64([]byte(`{"a":1}`))})
	first := decode[userRecordResultWire](t, h.send(http.MethodPut, "/v1/user-records/mail_rule.v1/r1", put).Body)
	replay := decode[userRecordResultWire](t, h.send(http.MethodPut, "/v1/user-records/mail_rule.v1/r1", put).Body)
	if first.Revision != "1" || replay != first {
		t.Fatalf("put %+v, replay %+v", first, replay)
	}
	h.node.PutUserRecord("snippet.v1", "s1", []byte("x"))
	del := canonicalJSON(userRecordDeleteRequestWire{Kind: "node-sync.user-record-delete-request.v1", OperationID: "op-2"})
	if got := decode[userRecordResultWire](t, h.send(http.MethodDelete, "/v1/user-records/mail_rule.v1/r1", del).Body); !got.Deleted || got.Revision != "3" {
		t.Fatalf("delete %+v", got)
	}
	changes := func(since string) userRecordChangesResultWire {
		body := canonicalJSON(userRecordChangesRequestWire{Kind: "node-sync.user-record-changes-request.v1", Limit: 1, Since: since})
		return decode[userRecordChangesResultWire](t, h.send(http.MethodPost, "/v1/user-records/changes", body).Body)
	}
	page := changes("0")
	if len(page.Records) != 1 || page.Records[0].RecordID != "s1" || !page.More || page.Revision != "2" || *page.Records[0].Payload != b64([]byte("x")) {
		t.Fatalf("first changes %+v", page)
	}
	page = changes(page.Revision)
	if len(page.Records) != 1 || !page.Records[0].Deleted || page.Records[0].Payload != nil || page.More || page.Revision != "3" {
		t.Fatalf("second changes %+v", page)
	}
	if got := h.send(http.MethodPut, "/v1/user-records/BadKind/r1", put); got.Status != 404 {
		t.Fatalf("bad kind %d", got.Status)
	}
	if got := h.send(http.MethodGet, "/v1/user-records/mail_rule.v1/r1", nil); got.Status != 400 {
		t.Fatalf("wrong method %d", got.Status)
	}
	// A record the Node lost without a tombstone (the re-pull gap) is just gone from the changes.
	h.node.ForgetUserRecord("snippet.v1", "s1")
	if records := h.node.UserRecords(); len(records) != 1 || records[0].RecordID != "r1" {
		t.Fatalf("records %+v", records)
	}
}

func TestScripterReadsNodeOpsStrictly(t *testing.T) {
	noLeaks(t)
	node := New(t, Config{})
	scripter := NewScripter(node)
	if handled, err := scripter.Apply(json.RawMessage(`{"op":"addMessage","ref":"m1","memberships":[["INBOX",7,1,[]]],"omitBodies":true}`)); !handled || err != nil {
		t.Fatalf("omitBodies: %v %v", handled, err)
	}
	node.mail.mu.Lock()
	omitted := node.mail.messages["m1"] != nil && node.mail.messages["m1"].omitBodiesInPages
	node.mail.mu.Unlock()
	if !omitted {
		t.Fatal("omitBodies didn't reach the Node's pages")
	}
	if handled, err := scripter.Apply(json.RawMessage(`{"op":"tombstone","ref":"m1","bogus":1}`)); !handled || err == nil {
		t.Fatalf("an unknown argument was accepted: %v %v", handled, err)
	}
	if handled, err := scripter.Apply(json.RawMessage(`{"op":"pass","anything":1}`)); handled || err != nil {
		t.Fatalf("a client op: %v %v", handled, err)
	}
}

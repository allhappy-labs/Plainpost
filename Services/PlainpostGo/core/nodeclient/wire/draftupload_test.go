package wire

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The Go reader of platform-v1.json's draft-upload families (the Swift twin is NodeSyncPlatformCodecTests; the
// Node's is clientapi's platform_contract_test.go), and the ports of NodeSyncDraftUploadTests and
// NodeMailMutationEncoderTests' large-draft cases.

func TestVectorPlatformDraftUploads(t *testing.T) {
	var file struct {
		Vectors []struct{ Family, Expect, JSON string }
	}
	if err := json.Unmarshal(protocolFile(t, "platform-v1.json"), &file); err != nil {
		t.Fatal(err)
	}
	codecs := map[string]func([]byte) ([]byte, error){
		"draftUploadReadRequest": func(raw []byte) ([]byte, error) {
			digest, total, err := DecodeDraftUploadReadRequest(raw)
			if err != nil {
				return nil, err
			}
			return EncodeDraftUploadReadRequest(digest, total)
		},
		"draftUploadChunk": func(raw []byte) ([]byte, error) {
			chunk, err := DecodeDraftUploadChunk(raw)
			if err != nil {
				return nil, err
			}
			return EncodeDraftUploadChunk(chunk)
		},
		"draftUpload": func(raw []byte) ([]byte, error) {
			status, err := DecodeDraftUploadStatus(raw)
			if err != nil {
				return nil, err
			}
			return EncodeDraftUploadStatus(status)
		},
	}
	ran := map[string]int{}
	for index, vector := range file.Vectors {
		codec, ok := codecs[vector.Family]
		if !ok {
			continue
		}
		ran[vector.Family]++
		encoded, err := codec([]byte(vector.JSON))
		if got := map[bool]string{true: "valid", false: "invalid"}[err == nil]; got != vector.Expect {
			t.Errorf("vector %d %s: got %s (%v), want %s", index, vector.JSON, got, err, vector.Expect)
			continue
		}
		if err == nil && string(encoded) != vector.JSON {
			t.Errorf("vector %d: re-encodes as %s", index, encoded)
		}
	}
	for family := range codecs {
		if ran[family] == 0 {
			t.Errorf("no %s vector", family)
		}
	}
	// Not canonical, an unknown member, another kind: refused.
	for _, raw := range []string{
		`{"digest":"ungWv48Bz-pBQUDeXa4iI7ADYaOWF3qctBD_YfIAFa0","kind":"node-sync.draft-upload.v1","totalBytes":3,"receivedBytes":3}`,
		`{"digest":"ungWv48Bz-pBQUDeXa4iI7ADYaOWF3qctBD_YfIAFa0","extra":1,"kind":"node-sync.draft-upload.v1","receivedBytes":3,"totalBytes":3}`,
		`{"digest":"ungWv48Bz-pBQUDeXa4iI7ADYaOWF3qctBD_YfIAFa0","kind":"node-sync.draft-upload-read-request.v1","receivedBytes":3,"totalBytes":3}`,
		`{"digest":"ungWv48Bz-pBQUDeXa4iI7ADYaOWF3qctBD_YfIAFa","kind":"node-sync.draft-upload.v1","receivedBytes":3,"totalBytes":3}`,
	} {
		if _, err := DecodeDraftUploadStatus([]byte(raw)); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
}

// uploadNode is a scripted upload server (Swift's UploadNode): it holds the first alreadyHas bytes and records
// each piece; with routes false it is an older Node (404).
type uploadNode struct {
	content    []byte
	alreadyHas int
	routes     bool
	offsets    []int
	stored     []byte
	// drops: the next requests on a route fail after dispatch (the answer was lost).
	drops map[string]int
	// answers: the next requests on a route get this status and body instead.
	answers map[string][]nodeclient.Response
	reads   int
	wrong   bool // answers name another digest
}

func (n *uploadNode) Send(_ context.Context, request nodeclient.Request) (nodeclient.Response, error) {
	if !n.routes {
		return nodeclient.Response{Status: 404}, nil
	}
	if n.drops[request.Path] > 0 {
		n.drops[request.Path]--
		return nodeclient.Response{}, fmt.Errorf("%w: lost", nodeclient.ErrTransportFailureAfterDispatch)
	}
	if queued := n.answers[request.Path]; len(queued) > 0 {
		n.answers[request.Path] = queued[1:]
		return queued[0], nil
	}
	digest := sha256.Sum256(n.content)
	if n.wrong {
		digest[0] ^= 1
	}
	answer := func(received int) (nodeclient.Response, error) {
		body, err := EncodeDraftUploadStatus(DraftUploadStatus{Digest: digest, ReceivedBytes: received, TotalBytes: len(n.content)})
		return nodeclient.Response{Status: 200, Body: body}, err
	}
	switch request.Path {
	case DraftUploadReadPath:
		n.reads++
		return answer(n.alreadyHas)
	case DraftUploadChunkPath:
		chunk, err := DecodeDraftUploadChunk(request.Body)
		if err != nil {
			return nodeclient.Response{Status: 400}, nil
		}
		n.offsets = append(n.offsets, chunk.Offset)
		n.stored = append(n.stored, chunk.Chunk...)
		return answer(min(chunk.Offset+len(chunk.Chunk), len(n.content)))
	}
	return nodeclient.Response{Status: 404}, nil
}

func uploadContent(size int) []byte {
	content := make([]byte, size)
	for index := range content {
		content[index] = byte(index % 251)
	}
	return content
}

func TestAnUploadSendsOnlyWhatTheNodeIsMissingAndReturnsTheDigest(t *testing.T) {
	content := uploadContent(1_300_000)
	node := &uploadNode{content: content, alreadyHas: DraftUploadChunkBytes, routes: true}
	digest, err := UploadDraftContent(context.Background(), node, content)
	if err != nil || digest != sha256.Sum256(content) {
		t.Fatalf("digest %x %v", digest, err)
	}
	if !slices.Equal(node.offsets, []int{524_288, 1_048_576}) {
		t.Fatalf("the first piece was already there: %v", node.offsets)
	}
	if !bytes.Equal(node.stored, content[DraftUploadChunkBytes:]) {
		t.Fatal("stored bytes")
	}
}

func TestAnOlderNodeAnswers404ToAnUpload(t *testing.T) {
	_, err := UploadDraftContent(context.Background(), &uploadNode{content: uploadContent(300_000)}, uploadContent(300_000))
	var response *ResponseError
	if !errors.As(err, &response) || response.Kind != KindNotFound {
		t.Fatalf("got %v", err)
	}
}

func TestAnUploadRequestIsAskedOnceMoreAfterADroppedConnection(t *testing.T) {
	content := uploadContent(600_000)
	node := &uploadNode{content: content, routes: true, drops: map[string]int{DraftUploadReadPath: 1, DraftUploadChunkPath: 1}}
	if _, err := UploadDraftContent(context.Background(), node, content); err != nil {
		t.Fatal(err)
	}
	if node.reads != 1 || !slices.Equal(node.offsets, []int{0, 524_288}) {
		t.Fatalf("reads %d offsets %v", node.reads, node.offsets)
	}
	// Twice in a row: the upload fails (the save stays pending).
	node = &uploadNode{content: content, routes: true, drops: map[string]int{DraftUploadChunkPath: 2}}
	if _, err := UploadDraftContent(context.Background(), node, content); !errors.Is(err, nodeclient.ErrTransportFailureAfterDispatch) {
		t.Fatalf("got %v", err)
	}
	// An unavailable Node is asked once more; an unreachable one is not.
	unavailable := nodeclient.Response{Status: 503, Body: []byte(`{"category":"unavailable","kind":"node-sync.problem.v1"}`)}
	node = &uploadNode{content: content, routes: true, answers: map[string][]nodeclient.Response{DraftUploadReadPath: {unavailable}}}
	if _, err := UploadDraftContent(context.Background(), node, content); err != nil || node.reads != 1 {
		t.Fatalf("after 503: %v, reads %d", err, node.reads)
	}
}

func TestAnUploadAnswerNamingOtherBytesIsInvalid(t *testing.T) {
	content := uploadContent(600_000)
	_, err := UploadDraftContent(context.Background(), &uploadNode{content: content, routes: true, wrong: true}, content)
	var response *ResponseError
	if !errors.As(err, &response) || response.Kind != KindInvalidResponse {
		t.Fatalf("got %v", err)
	}
	if _, err := UploadDraftContent(context.Background(), &uploadNode{routes: true}, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty content: %v", err)
	}
	if _, err := UploadDraftContent(context.Background(), &uploadNode{routes: true}, make([]byte, maxUploadedDraftBytes+1)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("over the cap: %v", err)
	}
}

func TestPiecesAreWholeExceptTheLast(t *testing.T) {
	var digest [sha256.Size]byte
	for _, bad := range []DraftUploadChunk{
		{Digest: digest, TotalBytes: 600_000, Offset: 0, Chunk: make([]byte, 10)},
		{Digest: digest, TotalBytes: 600_000, Offset: 1000, Chunk: make([]byte, 10)},
		{Digest: digest, TotalBytes: 600_000, Offset: 600_000, Chunk: make([]byte, 1)},
		{Digest: digest, TotalBytes: 0, Offset: 0, Chunk: nil},
	} {
		if _, err := EncodeDraftUploadChunk(bad); err == nil {
			t.Errorf("encoded %d@%d of %d", len(bad.Chunk), bad.Offset, bad.TotalBytes)
		}
	}
	if _, err := EncodeDraftUploadChunk(DraftUploadChunk{Digest: digest, TotalBytes: 600_000, Offset: 524_288, Chunk: make([]byte, 600_000-524_288)}); err != nil {
		t.Fatal(err)
	}
}

// uploadWorld is an encoder over a real lane to a nodetest Node listing account A with its drafts mailbox.
type uploadWorld struct {
	t       *testing.T
	ctx     context.Context
	node    *nodetest.Node
	session nodeclient.Session
	encoder *Encoder
}

func newUploadWorld(t *testing.T) *uploadWorld {
	t.Helper()
	clock := nodetest.NewClock(time.Date(2027, 1, 15, 8, 0, 0, 0, time.UTC))
	laneCustody := nodetest.NewCustody(nodetest.NewKeychain(), nodetest.KeyFromScalar([]byte{7}))
	laneCustody.Enroll(encoderVectorAccount, nodetest.LaneEnrollment(1))
	signer := nodetest.NewCustody(nodetest.NewKeychain(), nodetest.KeyFromScalar([]byte{9}))
	signer.Enroll(signerAccount, nodetest.Enrollment{NodeAccountID: nodetest.VectorOperationAccount,
		ClientID: nodetest.VectorOperationClient, NodeID: nodetest.VectorNode, TrustEpoch: 1,
		Endpoint: "https://" + nodetest.DefaultHost, NextSequence: 1})
	node := nodetest.New(t, nodetest.Config{Clock: clock, Verify: laneCustody.Verification(encoderVectorAccount)})
	var in encoderVectorInput
	epoch := "1"
	in.Node.Accounts = append(in.Node.Accounts, struct {
		LogicalMailbox string   `json:"logicalMailbox"`
		Roles          []string `json:"roles"`
		AuthorityEpoch *string  `json:"authorityEpoch"`
	}{"A", []string{"inbox", "drafts"}, &epoch})
	scriptNode(t, "upload", node, in)
	nodeID, err := identity.ParseDeviceID(nodetest.VectorNode)
	if err != nil {
		t.Fatal(err)
	}
	lane := nodetest.NewLane(node, &signShapeCustody{Custody: laneCustody, signer: signer}, clock, nodeID)
	t.Cleanup(func() { _ = lane.Close() })
	ctx := context.Background()
	session, err := lane.Session(ctx, encoderVectorAccount, encoderVectorAccount)
	if err != nil {
		t.Fatal(err)
	}
	return &uploadWorld{t: t, ctx: ctx, node: node, session: session, encoder: NewEncoder(session)}
}

// largeDraft is a draft of about bytes RFC 5322 bytes: its body is that much text.
func largeDraft(id string, bytes int, markdown *string) Draft {
	return Draft{ID: id, From: "grace@example.test", To: []string{"jane@example.test"}, Bcc: []string{"boss@example.test"},
		Subject: "Photo", BodyPlain: strings.Repeat("photo ", bytes/6), BodyMarkdown: markdown}
}

func (w *uploadWorld) save(draft Draft, key string) ([]byte, error) {
	return w.encoder.Operation(w.ctx, Intent{Kind: IntentSaveDraft, Draft: &draft}, nodetest.AccountA, key)
}

func referencedVariant(t *testing.T, signed []byte) map[string]any {
	t.Helper()
	operation, err := DecodeOperation(signed)
	if err != nil {
		t.Fatal(err)
	}
	var variant map[string]any
	if err := json.Unmarshal(operation.Variant, &variant); err != nil {
		t.Fatal(err)
	}
	return variant
}

func refusalMessage(err error) string {
	var refusal *EncodeError
	if errors.As(err, &refusal) && refusal.Kind == ErrorDraftRefusal {
		return refusal.Message
	}
	return fmt.Sprintf("not a draft refusal: %v", err)
}

func TestASaveOverTheInlineCapGoesUpInPiecesAndNamesItsBytes(t *testing.T) {
	w := newUploadWorld(t)
	markdown := "**Photo** attached"
	draft := largeDraft("photo", 1_200_000, &markdown)

	signed, err := w.encoder.SaveOperation(w.ctx, draft, nil, true, nodetest.AccountA, "save-photo")
	if err != nil {
		t.Fatal(err)
	}
	variant := referencedVariant(t, signed)
	if _, inline := variant["rfc5322"]; inline || variant["draftID"] != "photo" || variant["expectedRevision"] != "0" ||
		variant["bodyMarkdown"] != b64([]byte(markdown)) || fmt.Sprint(variant["bcc"]) != "[boss@example.test]" {
		t.Fatalf("a save over the inline cap names its uploaded bytes: %v", variant)
	}
	count := int(variant["rfc5322Bytes"].(float64))
	if count <= maxInlineDraftBytes || len(signed) > MaxCanonicalOperationBytes {
		t.Fatalf("%d bytes; operation %d bytes", count, len(signed))
	}
	chunks := w.node.UploadChunkPosts()
	if chunks != (count+DraftUploadChunkBytes-1)/DraftUploadChunkBytes {
		t.Fatalf("%d pieces for %d bytes", chunks, count)
	}

	// A retry signs the same operation under the same idempotency key; a complete upload is not sent again.
	again, err := w.encoder.SaveOperation(w.ctx, draft, ptr("0"), true, nodetest.AccountA, "save-photo")
	if err != nil {
		t.Fatal(err)
	}
	first, _ := UnsignedOperation(signed)
	retried, _ := UnsignedOperation(again)
	if !bytes.Equal(first, retried) {
		t.Fatalf("retry differs:\n%s\n%s", first, retried)
	}
	if w.node.UploadChunkPosts() != chunks {
		t.Fatal("a complete upload went up again")
	}

	// The Node saves exactly the uploaded bytes, whose SHA-256 the signature names; the pin is that digest.
	response, err := w.session.Send(w.ctx, nodeclient.Request{Method: "POST", Path: "/v1/mutations", Body: MutationRequestBody(signed)})
	if err != nil {
		t.Fatal(err)
	}
	if answer := ClassifyMutationResponse(response); answer.Kind != AnswerResult || answer.Result.State != "applied" {
		t.Fatalf("answer %+v", answer)
	}
	saved, ok := w.node.ReferencedSave("photo")
	digest := sha256.Sum256(saved)
	if !ok || len(saved) != count || b64(digest[:]) != variant["rfc5322Digest"] {
		t.Fatalf("saved %d bytes (%v)", len(saved), ok)
	}
	if pin, ok := PinAfterSave(signed); !ok || pin != (DraftPin{Revision: "2", Digest: b64(digest[:])}) {
		t.Fatalf("pin %+v %v", pin, ok)
	}
}

func ptr[T any](value T) *T { return &value }

func TestAnInterruptedUploadResumesWhereTheNodeLeftOff(t *testing.T) {
	w := newUploadWorld(t)
	draft := largeDraft("photo", 1_200_000, nil)
	if _, err := w.save(draft, "save-1"); err != nil {
		t.Fatal(err)
	}
	if got := w.node.UploadChunkPosts(); got != 3 {
		t.Fatalf("%d pieces", got)
	}
	w.node.TruncateUploads(DraftUploadChunkBytes)
	if _, err := w.save(draft, "save-2"); err != nil {
		t.Fatal(err)
	}
	if got := w.node.UploadChunkPosts(); got != 5 {
		t.Fatalf("only the two missing pieces go up again: %d", got)
	}
}

func TestANodeWithoutDraftUploadsRefusesALargeSaveForGood(t *testing.T) {
	for _, hosted := range []bool{false, true} {
		w := newUploadWorld(t)
		w.encoder.SetWording(Wording{Hosted: hosted})
		w.node.RefuseDraftUploads(true)
		// Small saves still go inline to a Node from before uploads.
		small, err := w.save(largeDraft("small", 600, nil), "save-small")
		if err != nil {
			t.Fatal(err)
		}
		if _, inline := referencedVariant(t, small)["rfc5322"]; !inline {
			t.Fatal("inline save")
		}
		_, err = w.save(largeDraft("photo", 600_000, nil), "save-photo")
		want := "Your server can't take messages this large yet. Update your server, then send it again."
		if hosted {
			want = "Plainpost Sync can't take messages this large yet. Try sending it again later."
		}
		if got := refusalMessage(err); got != want {
			t.Errorf("hosted %v: %q", hosted, got)
		}
	}
}

// An upload the Node drops (its bytes didn't match) goes up once more; a second miss, a full quota or an invalid
// upload is refused for good, never "can't reach the Node".
func TestUploadFailuresThatWontClearAreRefused(t *testing.T) {
	w := newUploadWorld(t)
	w.node.FailUploadCompletions(nodetest.UploadFailure{Category: nodetest.ProblemConflict, Reason: "draft_upload_digest_mismatch"}, 1)
	signed, err := w.save(largeDraft("photo", 600_000, nil), "save-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, referenced := referencedVariant(t, signed)["rfc5322Digest"]; !referenced {
		t.Fatal("uploaded again")
	}

	refused := "This message couldn't be uploaded to your own server. Try again; if it keeps happening, remove an attachment."
	for _, c := range []struct {
		failure nodetest.UploadFailure
		want    string
	}{
		{nodetest.UploadFailure{Category: nodetest.ProblemConflict, Reason: "draft_upload_digest_mismatch"}, refused},
		{nodetest.UploadFailure{Category: nodetest.ProblemConflict, Reason: "draft_upload_chunk_conflict"}, refused},
		{nodetest.UploadFailure{Category: nodetest.ProblemConflict}, refused},
		{nodetest.UploadFailure{Category: nodetest.ProblemConflict, Reason: "draft_upload_quota"},
			"Your own server has too many large messages waiting. Send or delete one, then try again."},
		{nodetest.UploadFailure{Category: nodetest.ProblemInvalidRequest}, refused},
	} {
		w := newUploadWorld(t)
		w.node.FailUploadCompletions(c.failure, 2)
		_, err := w.save(largeDraft("photo", 600_000, nil), "save-2")
		if got := refusalMessage(err); got != c.want {
			t.Errorf("%+v: %q", c.failure, got)
		}
	}

	hosted := newUploadWorld(t)
	hosted.encoder.SetWording(Wording{Hosted: true})
	hosted.node.FailUploadCompletions(nodetest.UploadFailure{Category: nodetest.ProblemConflict, Reason: "draft_upload_quota"}, 1)
	_, err = hosted.save(largeDraft("photo", 600_000, nil), "save-3")
	if got := refusalMessage(err); got != "Plainpost Sync has too many large messages waiting. Send or delete one, then try again." {
		t.Errorf("hosted quota: %q", got)
	}
	hosted.node.FailUploadCompletions(nodetest.UploadFailure{Category: nodetest.ProblemInvalidRequest}, 1)
	_, err = hosted.save(largeDraft("photo", 600_000, nil), "save-4")
	if got := refusalMessage(err); got != "This message couldn't be uploaded to Plainpost Sync. Try again; if it keeps happening, remove an attachment." {
		t.Errorf("hosted refused: %q", got)
	}
}

// A Node that is away or busy leaves the save to be tried later: the error is not a refusal.
func TestAnUploadTheNodeCantTakeNowIsNotARefusal(t *testing.T) {
	w := newUploadWorld(t)
	w.node.FailUploadCompletions(nodetest.UploadFailure{Category: nodetest.ProblemUnavailable}, 2)
	_, err := w.save(largeDraft("photo", 600_000, nil), "save-1")
	var refusal *EncodeError
	var response *ResponseError
	if err == nil || errors.As(err, &refusal) || !errors.As(err, &response) || response.Category != ProblemUnavailable {
		t.Fatalf("got %v", err)
	}
	// The next try resumes: the first piece is already there.
	before := w.node.UploadChunkPosts()
	if _, err := w.save(largeDraft("photo", 600_000, nil), "save-1"); err != nil {
		t.Fatal(err)
	}
	if got := w.node.UploadChunkPosts() - before; got != 1 {
		t.Fatalf("%d pieces on the retry", got)
	}
}

func TestADraftOverTheNodesCapIsRefusedBeforeAnythingGoesUp(t *testing.T) {
	w := newUploadWorld(t)
	_, err := w.save(largeDraft("huge", maxUploadedDraftBytes+1_000, nil), "save-huge")
	if got := refusalMessage(err); got != "This message is too large to send through your own server (max 25 MB)." {
		t.Fatalf("%q", got)
	}
	markdown := strings.Repeat("a", maxReferencedMarkdown+1)
	_, err = w.encoder.SaveOperation(w.ctx, largeDraft("large", 300_000, &markdown), nil, true, nodetest.AccountA, "save-large")
	if got := refusalMessage(err); got != TooLargeToScheduleMessage {
		t.Fatalf("%q", got)
	}
	if got := w.node.UploadChunkPosts(); got != 0 {
		t.Fatalf("%d pieces went up", got)
	}
	// Under the inline cap with its source is still inline.
	small := "**Hi**"
	signed, err := w.encoder.SaveOperation(w.ctx, largeDraft("small", 600, &small), nil, true, nodetest.AccountA, "save-small")
	if err != nil {
		t.Fatal(err)
	}
	if _, inline := referencedVariant(t, signed)["rfc5322"]; !inline {
		t.Fatal("inline")
	}
}

// A referenced save whose upload is gone (expired) is settled conflicted by the Node, never saved without bytes.
func TestAReferencedSaveWithoutItsUploadIsConflicted(t *testing.T) {
	w := newUploadWorld(t)
	signed, err := w.save(largeDraft("photo", 600_000, nil), "save-1")
	if err != nil {
		t.Fatal(err)
	}
	w.node.DropUploads()
	response, err := w.session.Send(w.ctx, nodeclient.Request{Method: "POST", Path: "/v1/mutations", Body: MutationRequestBody(signed)})
	if err != nil {
		t.Fatal(err)
	}
	if answer := ClassifyMutationResponse(response); answer.Kind != AnswerResult || answer.Result.State != "conflicted" {
		t.Fatalf("answer %+v", answer)
	}
	if _, ok := w.node.ReferencedSave("photo"); ok {
		t.Fatal("saved without bytes")
	}
}

// An upload request is retried once after any failure Swift's NodeSyncClient.execute retries: everything but
// an unreachable Node, a cancellation, a refused session and a Node answer other than unavailable.
func TestUploadRetriesAsSwiftsExecuteDoes(t *testing.T) {
	ctx := context.Background()
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	for _, test := range []struct {
		name  string
		ctx   context.Context
		err   error
		retry bool
	}{
		{"transport before dispatch", ctx, nodeclient.ErrTransportFailure, true},
		{"transport after dispatch", ctx, nodeclient.ErrTransportFailureAfterDispatch, true},
		{"invalid value", ctx, nodeclient.ErrInvalidValue, true},
		{"any other error", ctx, errors.New("boom"), true},
		{"unreachable", ctx, nodeclient.ErrNodeUnreachable, false},
		{"authentication rejected", ctx, nodeclient.ErrAuthenticationRejected, false},
		{"cancelled", cancelled, nodeclient.ErrTransportFailure, false},
		{"unavailable answer", ctx, &ResponseError{Kind: KindProblem, Category: ProblemUnavailable}, true},
		{"other problem answer", ctx, &ResponseError{Kind: KindProblem, Category: ProblemConflict}, false},
	} {
		if got := retryableUpload(test.ctx, test.err); got != test.retry {
			t.Errorf("%s: retry %v, want %v", test.name, got, test.retry)
		}
	}
}

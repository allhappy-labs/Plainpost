package wire

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail/compose"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The Go reader of Protocol/node-client-v1/fixtures/encoder-v1.json. The Swift twin is
// Tests/PlainpostNodeMailModeTests/NodeClientVectorCaptureTests+Encoder.swift (EncoderVectorDriver).

const (
	encoderVectorAccount = "acc-0"
	// signerAccount is the custody record that signs operations: the README's account and client IDs.
	// The lane's own record (nodetest.LaneEnrollment) uses UUIDv4 IDs, which the request transcript needs.
	signerAccount = "operations"
)

type encoderVectorInput struct {
	Kind             string          `json:"kind"`
	Call             string          `json:"call"`
	Intent           json.RawMessage `json:"intent"`
	LogicalMailbox   string          `json:"logicalMailbox"`
	IdempotencyKey   string          `json:"idempotencyKey"`
	ExpectedRevision *string         `json:"expectedRevision"`
	IncludesMarkdown bool            `json:"includesMarkdown"`
	DraftID          string          `json:"draftID"`
	Node             struct {
		Legacy   bool `json:"legacy"`
		Accounts []struct {
			LogicalMailbox string   `json:"logicalMailbox"`
			Roles          []string `json:"roles"`
			AuthorityEpoch *string  `json:"authorityEpoch"`
		} `json:"accounts"`
		Drafts []struct {
			DraftID  string `json:"draftID"`
			State    string `json:"state"`
			Revision string `json:"revision"`
		} `json:"drafts"`
	} `json:"node"`
	Ledger []struct {
		DraftID        string `json:"draftID"`
		LogicalMailbox string `json:"logicalMailbox"`
		Revision       string `json:"revision"`
	} `json:"ledger"`
}

type encoderVectorRefusal struct {
	Error   string  `json:"error"`
	Message *string `json:"message"`
}

type encoderVectorExpect struct {
	Requests        []string              `json:"requests"`
	Operation       json.RawMessage       `json:"operation"`
	CanonicalBase64 string                `json:"canonicalBase64"`
	Refused         *encoderVectorRefusal `json:"refused"`
}

type vectorIntent struct {
	Kind       string          `json:"kind"`
	MessageIDs []string        `json:"messageIDs"`
	Read       *bool           `json:"read"`
	Flagged    *bool           `json:"flagged"`
	Add        []string        `json:"add"`
	Remove     []string        `json:"remove"`
	Path       *string         `json:"path"`
	Draft      json.RawMessage `json:"draft"`
	DraftID    *string         `json:"draftID"`
}

// intentKeys are each intent's members besides kind (the Swift driver's `only` lists).
var intentKeys = map[string][]string{
	"setRead": {"messageIDs", "read"}, "archive": {"messageIDs"}, "delete": {"messageIDs"},
	"setLabels": {"messageIDs", "add", "remove"}, "setFlagged": {"messageIDs", "flagged"}, "move": {"messageIDs", "path"},
	"saveDraft": {"draft"}, "send": {"draft"}, "deleteDraft": {"draftID"},
}

func vectorLogical(t *testing.T, id, name string) identity.LogicalMailboxID {
	t.Helper()
	switch name {
	case "A":
		return nodetest.AccountA
	case "B":
		return nodetest.AccountB
	case "foreign":
		return nodetest.ForeignAccount
	}
	t.Fatalf("[%s] unknown logical mailbox %q", id, name)
	return identity.LogicalMailboxID{}
}

func vectorDraft(t *testing.T, id string, raw json.RawMessage) Draft {
	t.Helper()
	var w struct {
		ID           string   `json:"id"`
		From         *string  `json:"from"`
		To           []string `json:"to"`
		Cc           []string `json:"cc"`
		Bcc          []string `json:"bcc"`
		Subject      string   `json:"subject"`
		BodyPlain    string   `json:"bodyPlain"`
		BodyMarkdown *string  `json:"bodyMarkdown"`
		InReplyTo    *string  `json:"inReplyTo"`
		References   []string `json:"references"`
		// An attachment as draft-render-v1 writes one, and repeat: the decoded bytes that many times (default 1),
		// so a case over the inline cap stays a few lines.
		Attachments []struct {
			ID       string `json:"id"`
			Filename string `json:"filename"`
			MIMEType string `json:"mimeType"`
			Data     string `json:"data"`
			Repeat   *int   `json:"repeat"`
		} `json:"attachments"`
		RecipientNames map[string]string `json:"recipientNames"`
	}
	if err := decodeStrict(raw, &w); err != nil || w.ID == "" {
		t.Fatalf("[%s] draft %s: %v", id, raw, err)
	}
	from := "user0@example.test"
	if w.From != nil {
		from = *w.From
	}
	var attachments []compose.Attachment
	for _, attachment := range w.Attachments {
		data, err := base64.StdEncoding.DecodeString(attachment.Data)
		if err != nil {
			t.Fatalf("[%s] attachment %s data: %v", id, attachment.ID, err)
		}
		times := 1
		if attachment.Repeat != nil {
			times = *attachment.Repeat
		}
		attachments = append(attachments, compose.Attachment{ID: attachment.ID, Filename: attachment.Filename,
			MIMEType: attachment.MIMEType, Data: bytes.Repeat(data, times)})
	}
	return Draft{ID: w.ID, From: from, To: w.To, Cc: w.Cc, Bcc: w.Bcc, Subject: w.Subject, BodyPlain: w.BodyPlain,
		BodyMarkdown: w.BodyMarkdown, InReplyTo: w.InReplyTo, References: w.References, Attachments: attachments,
		RecipientNames: w.RecipientNames}
}

func vectorIntentOf(t *testing.T, id string, raw json.RawMessage) Intent {
	t.Helper()
	var members map[string]json.RawMessage
	if err := json.Unmarshal(raw, &members); err != nil {
		t.Fatalf("[%s] intent %s: %v", id, raw, err)
	}
	var w vectorIntent
	if err := decodeStrict(raw, &w); err != nil {
		t.Fatalf("[%s] intent %s: %v", id, raw, err)
	}
	allowed, known := intentKeys[w.Kind]
	if !known {
		t.Fatalf("[%s] unknown intent kind %q", id, w.Kind)
	}
	for key := range members {
		if key != "kind" && !contains(allowed, key) {
			t.Fatalf("[%s] intent %s has no member %q", id, w.Kind, key)
		}
	}
	intent := Intent{Kind: IntentKind(w.Kind), MessageIDs: w.MessageIDs, AddLabels: w.Add, RemoveLabels: w.Remove}
	switch w.Kind {
	case "setRead":
		intent.Read = *w.Read
	case "setFlagged":
		intent.Flagged = *w.Flagged
	case "move":
		intent.Path = *w.Path
	case "saveDraft", "send":
		draft := vectorDraft(t, id, w.Draft)
		intent.Draft = &draft
	case "deleteDraft":
		intent.DraftID = *w.DraftID
	}
	return intent
}

func contains(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}

// signShapeCustody is the lane's custody with operations signed by a second record carrying the README's
// account and client IDs; it keeps each OperationToSign (the P6-a sign-shape check).
type signShapeCustody struct {
	nodeclient.Custody
	signer *nodetest.Custody

	mu     sync.Mutex
	signed []nodeclient.OperationToSign
}

func (c *signShapeCustody) SignOperation(ctx context.Context, _ string, operation nodeclient.OperationToSign) ([]byte, error) {
	c.mu.Lock()
	c.signed = append(c.signed, operation)
	c.mu.Unlock()
	return c.signer.SignOperation(ctx, signerAccount, operation)
}

func (c *signShapeCustody) operations() []nodeclient.OperationToSign {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]nodeclient.OperationToSign(nil), c.signed...)
}

func jsonAnswer(t *testing.T, value any) nodetest.Answer {
	t.Helper()
	body, err := canonicalJSON(value)
	if err != nil {
		t.Fatal(err)
	}
	return nodetest.Answer{Status: 200, Body: body, Header: map[string]string{"Content-Type": "application/json"}}
}

// mailAccountWire is one /v1/mail/accounts entry as the Node writes it (clientapi's mail_mode_codec.go; no reason
// for a ready account).
type mailAccountWire struct {
	Assignments      []discoveredMailboxWire `json:"assignments"`
	LogicalMailboxID string                  `json:"logicalMailboxID"`
	Primary          bool                    `json:"primary"`
	ProviderIdentity string                  `json:"providerIdentity"`
	ProviderKind     string                  `json:"providerKind"`
	Reason           string                  `json:"reason,omitempty"`
	State            string                  `json:"state"`
}

// scriptNode answers the case's catalog, legacy assignments and drafts on the Node's routes.
func scriptNode(t *testing.T, id string, node *nodetest.Node, in encoderVectorInput) {
	t.Helper()
	var listed []mailAccountWire
	var all []discoveredMailboxWire
	for index, account := range in.Node.Accounts {
		logical := identity.EncodeLogicalMailboxID(vectorLogical(t, id, account.LogicalMailbox))
		epoch := "1"
		if account.AuthorityEpoch != nil {
			epoch = *account.AuthorityEpoch
		}
		assignments := []discoveredMailboxWire{}
		for _, role := range account.Roles {
			assignments = append(assignments, discoveredMailboxWire{AuthorityEpoch: &epoch, DisplayName: strings.ToUpper(role[:1]) + role[1:],
				LogicalMailboxID: &logical, MailboxHandle: strings.ToUpper(role), Role: role})
		}
		all = append(all, assignments...)
		listed = append(listed, mailAccountWire{Assignments: assignments, LogicalMailboxID: logical, Primary: index == 0,
			ProviderIdentity: "user" + strconv.Itoa(index) + "@example.test", ProviderKind: "gmail", State: "ready"})
	}
	if in.Node.Legacy {
		node.FailRoute("/v1/mail/accounts", nodetest.Answer{Status: 404}, 4)
		if all == nil {
			all = []discoveredMailboxWire{}
		}
		node.FailRoute("/v1/mailboxes/assignments", jsonAnswer(t, struct {
			Assignments []discoveredMailboxWire `json:"assignments"`
			Kind        string                  `json:"kind"`
		}{all, "node-sync.mailbox-assignments-result.v1"}), 4)
	} else {
		primary := "available"
		if len(listed) == 0 {
			primary, listed = "none", []mailAccountWire{}
		}
		node.FailRoute("/v1/mail/accounts", jsonAnswer(t, struct {
			Accounts     []mailAccountWire `json:"accounts"`
			Kind         string            `json:"kind"`
			PrimaryState string            `json:"primaryState"`
		}{listed, "node-sync.mail-accounts-result.v1", primary}), 4)
	}
	for _, draft := range in.Node.Drafts {
		node.FailRoute("/v1/drafts/"+draft.DraftID, jsonAnswer(t, struct {
			DraftID  string `json:"draftID"`
			Kind     string `json:"kind"`
			Revision string `json:"revision"`
			State    string `json:"state"`
		}{draft.DraftID, "node-sync.draft-state.v1", draft.Revision, draft.State}), 4)
	}
}

// scrubbed is the canonical operation without its signature, issuedAt replaced (README, "Signed bytes").
func scrubbed(t *testing.T, id string, signed []byte) any {
	t.Helper()
	var members map[string]any
	if err := json.Unmarshal(signed, &members); err != nil {
		t.Fatalf("[%s] signed operation: %v", id, err)
	}
	delete(members, "signature")
	if _, ok := members["issuedAt"]; ok {
		members["issuedAt"] = "<issued-at>"
	}
	return members
}

func jsonValue(t *testing.T, id string, raw []byte) any {
	t.Helper()
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("[%s] json %s: %v", id, raw, err)
	}
	return value
}

func TestVectorEncoder(t *testing.T) {
	result := contracttest.Run(t, "node-client-v1", "encoder-v1.json", func(t *testing.T, c contracttest.Case) {
		var in encoderVectorInput
		c.DecodeInput(t, &in)
		var want encoderVectorExpect
		c.DecodeExpect(t, &want)
		if in.Kind != "encode" {
			t.Fatalf("[%s] unknown kind %q", c.ID, in.Kind)
		}

		clock := nodetest.NewClock(time.Date(2027, 1, 15, 8, 0, 0, 0, time.UTC))
		laneCustody := nodetest.NewCustody(nodetest.NewKeychain(), nodetest.KeyFromScalar([]byte{7}))
		laneCustody.Enroll(encoderVectorAccount, nodetest.LaneEnrollment(1))
		signer := nodetest.NewCustody(nodetest.NewKeychain(), nodetest.KeyFromScalar([]byte{9}))
		signer.Enroll(signerAccount, nodetest.Enrollment{NodeAccountID: nodetest.VectorOperationAccount,
			ClientID: nodetest.VectorOperationClient, NodeID: nodetest.VectorNode, TrustEpoch: 1,
			Endpoint: "https://" + nodetest.DefaultHost, NextSequence: 1})
		custody := &signShapeCustody{Custody: laneCustody, signer: signer}
		node := nodetest.New(t, nodetest.Config{Clock: clock, Verify: laneCustody.Verification(encoderVectorAccount)})
		scriptNode(t, c.ID, node, in)
		nodeID, err := identity.ParseDeviceID(nodetest.VectorNode)
		if err != nil {
			t.Fatal(err)
		}
		lane := nodetest.NewLane(node, custody, clock, nodeID)
		t.Cleanup(func() { _ = lane.Close() })
		ctx := context.Background()
		session, err := lane.Session(ctx, encoderVectorAccount, encoderVectorAccount)
		if err != nil {
			t.Fatal(err)
		}

		encoder := NewEncoder(session)
		for _, prior := range in.Ledger {
			encoder.Hydrate(prior.DraftID, vectorLogical(t, c.ID, prior.LogicalMailbox), prior.Revision)
		}
		logical := vectorLogical(t, c.ID, in.LogicalMailbox)
		var signed []byte
		switch in.Call {
		case "operation":
			signed, err = encoder.Operation(ctx, vectorIntentOf(t, c.ID, in.Intent), logical, in.IdempotencyKey)
		case "sendOperation":
			if in.ExpectedRevision == nil {
				t.Fatalf("[%s] sendOperation without expectedRevision", c.ID)
			}
			signed, err = encoder.SendOperation(ctx, in.DraftID, *in.ExpectedRevision, logical, in.IdempotencyKey)
		case "saveOperation":
			intent := vectorIntentOf(t, c.ID, in.Intent)
			if intent.Kind != IntentSaveDraft {
				t.Fatalf("[%s] saveOperation of a %s intent", c.ID, intent.Kind)
			}
			signed, err = encoder.SaveOperation(ctx, *intent.Draft, in.ExpectedRevision, in.IncludesMarkdown, logical, in.IdempotencyKey)
		default:
			t.Fatalf("[%s] unknown call %q", c.ID, in.Call)
		}

		if got := node.Requests(); !reflect.DeepEqual(got, want.Requests) && !(len(got) == 0 && len(want.Requests) == 0) {
			t.Errorf("[%s] requests = %q, want %q", c.ID, got, want.Requests)
		}
		operations := custody.operations()
		if want.Refused != nil {
			if err == nil {
				t.Fatalf("[%s] signed %s, want refused %+v", c.ID, signed, *want.Refused)
			}
			var got encoderVectorRefusal
			var refusal *EncodeError
			var answer *ResponseError
			switch {
			case errors.As(err, &refusal):
				got = encoderVectorRefusal{Error: refusal.Kind, Message: &refusal.Message}
			case errors.As(err, &answer) && answer.Kind != KindProblem:
				got = encoderVectorRefusal{Error: answer.Kind}
			default:
				t.Fatalf("[%s] error %v (%T), want refused %+v", c.ID, err, err, *want.Refused)
			}
			if !reflect.DeepEqual(got, *want.Refused) {
				t.Errorf("[%s] refused = %s, want %s", c.ID, describeRefusal(got), describeRefusal(*want.Refused))
			}
			if len(operations) != 0 {
				t.Errorf("[%s] a refusal signed %d operations", c.ID, len(operations))
			}
			return
		}
		if err != nil {
			t.Fatalf("[%s] %v", c.ID, err)
		}
		if got, wantOperation := scrubbed(t, c.ID, signed), jsonValue(t, c.ID, want.Operation); !reflect.DeepEqual(got, wantOperation) {
			gotJSON, _ := json.Marshal(got)
			t.Errorf("[%s] operation = %s\nwant %s", c.ID, gotJSON, want.Operation)
		}
		checkSignShape(t, c.ID, signed, want.CanonicalBase64, operations)
	})
	if result.Ran == 0 {
		t.Fatal("no encoder-v1 case ran")
	}
}

func describeRefusal(r encoderVectorRefusal) string {
	if r.Message == nil {
		return "{" + r.Error + "}"
	}
	return "{" + r.Error + ", " + strconv.Quote(*r.Message) + "}"
}

// checkSignShape is the P6-a sign-shape check: the unsigned canonical operation custody signs is the
// vector's canonicalBase64 byte for byte, rebuilt both from the signed result and from the
// OperationToSign custody was handed, and that OperationToSign's Variant is the bytes' operation member.
func checkSignShape(t *testing.T, id string, signed []byte, canonicalBase64 string, operations []nodeclient.OperationToSign) {
	t.Helper()
	want, err := base64.StdEncoding.DecodeString(canonicalBase64)
	if err != nil || len(want) == 0 {
		t.Fatalf("[%s] canonicalBase64: %v", id, err)
	}
	unsigned, err := UnsignedOperation(signed)
	if err != nil {
		t.Fatalf("[%s] unsigned: %v", id, err)
	}
	if !bytes.Equal(unsigned, want) {
		t.Errorf("[%s] unsigned canonical bytes:\n got %s\nwant %s", id, unsigned, want)
	}
	if len(operations) != 1 {
		t.Fatalf("[%s] custody signed %d operations, want 1", id, len(operations))
	}
	operation := operations[0]
	actor := operation.SignedActor()
	rebuilt, err := canonicalJSON(unsignedOperationWire{AccountID: nodetest.VectorOperationAccount,
		Actor:          operationActorWire{Origin: string(actor.Origin), RunID: actor.RunID, Surface: actor.Surface},
		AuthorityEpoch: strconv.FormatUint(operation.AuthorityEpoch, 10), ClientID: nodetest.VectorOperationClient,
		IdempotencyKey: operation.IdempotencyKey, IssuedAt: operation.IssuedAt.UTC().Format(time.RFC3339), Kind: OperationKind,
		LogicalMailboxID: identity.EncodeLogicalMailboxID(operation.LogicalMailboxID), NodeID: nodetest.VectorNode,
		Operation: json.RawMessage(operation.Variant), TrustEpoch: "1"})
	if err != nil {
		t.Fatalf("[%s] rebuild: %v", id, err)
	}
	if !bytes.Equal(rebuilt, want) {
		t.Errorf("[%s] OperationToSign's canonical bytes:\n got %s\nwant %s", id, rebuilt, want)
	}
	var members struct {
		Operation json.RawMessage `json:"operation"`
	}
	if err := json.Unmarshal(want, &members); err != nil {
		t.Fatalf("[%s] canonical: %v", id, err)
	}
	if !bytes.Equal(operation.Variant, members.Operation) {
		t.Errorf("[%s] OperationToSign.Variant = %s, want %s", id, operation.Variant, members.Operation)
	}
}

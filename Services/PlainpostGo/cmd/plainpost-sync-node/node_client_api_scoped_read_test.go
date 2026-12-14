package main

import (
	"bytes"
	"context"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type nodeClientAPIScopedReadStub struct {
	*nodeClientAPIServiceStub
	messageScope, attachmentScope identity.LogicalMailboxID
	messageCalls, attachmentCalls int
}

func (stub *nodeClientAPIScopedReadStub) ScopedMessage(_ context.Context, _ sessionauth.Principal, logical identity.LogicalMailboxID, request clientapi.MessageRequest) (*clientapi.MessageResult, error) {
	stub.messageCalls++
	stub.messageScope = logical
	return &clientapi.MessageResult{Message: clientapi.Message{ID: request.MessageID}}, nil
}

func (stub *nodeClientAPIScopedReadStub) OpenScopedAttachment(_ context.Context, _ sessionauth.Principal, logical identity.LogicalMailboxID, _ clientapi.AttachmentRequest) (*clientapi.AttachmentOpenResult, error) {
	stub.attachmentCalls++
	stub.attachmentScope = logical
	return nil, nil
}

// The production snapshot forwards the scoped reads to the stable read
// service, and a read service without them keeps the scoped routes
// unavailable rather than falling back to the account-wide reads.
func TestNodeClientAPIForwardsScopedReadsOnlyWhenTheReadServiceHasThem(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	var _ clientapi.MailScopedReadService = (*nodeClientAPI)(nil)

	plain := newNodeClientAPI(nodeClientAPIDependencies{Reads: &nodeClientAPIServiceStub{}, Controls: &nodeClientAPIServiceStub{}})
	if _, err := plain.ScopedMessage(context.Background(), sessionauth.Principal{}, logical, clientapi.MessageRequest{MessageID: "m1"}); clientapi.ProblemCategory(err) != clientapi.ProblemUnavailable {
		t.Fatalf("scoped message without capability = %v, want unavailable", err)
	}
	if _, err := plain.OpenScopedAttachment(context.Background(), sessionauth.Principal{}, logical, clientapi.AttachmentRequest{AttachmentID: "a1"}); clientapi.ProblemCategory(err) != clientapi.ProblemUnavailable {
		t.Fatalf("scoped attachment without capability = %v, want unavailable", err)
	}

	reads := &nodeClientAPIScopedReadStub{nodeClientAPIServiceStub: &nodeClientAPIServiceStub{}}
	api := newNodeClientAPI(nodeClientAPIDependencies{Reads: reads, Controls: &nodeClientAPIServiceStub{}})
	result, err := api.ScopedMessage(context.Background(), sessionauth.Principal{}, logical, clientapi.MessageRequest{MessageID: "m1"})
	if err != nil || result == nil || result.Message.ID != "m1" || reads.messageCalls != 1 || reads.messageScope != logical {
		t.Fatalf("scoped message = %#v, %v; calls %d", result, err, reads.messageCalls)
	}
	if opened, err := api.OpenScopedAttachment(context.Background(), sessionauth.Principal{}, logical, clientapi.AttachmentRequest{AttachmentID: "a1"}); err != nil || opened != nil || reads.attachmentCalls != 1 || reads.attachmentScope != logical {
		t.Fatalf("scoped attachment = %#v, %v; calls %d", opened, err, reads.attachmentCalls)
	}
}

// A read service without unread counts keeps GET /v1/mail/unread-counts
// unavailable; it never falls back to another service.
func TestNodeClientAPIUnreadCountsAreUnavailableWithoutTheReadCapability(t *testing.T) {
	plain := newNodeClientAPI(nodeClientAPIDependencies{Reads: &nodeClientAPIServiceStub{}, Controls: &routeProbe{nodeClientAPIServiceStub: &nodeClientAPIServiceStub{}, reached: map[string]int{}}})
	if _, err := plain.MailUnreadCounts(context.Background(), sessionauth.Principal{}); clientapi.ProblemCategory(err) != clientapi.ProblemUnavailable {
		t.Fatalf("unread counts without capability = %v, want unavailable", err)
	}
}

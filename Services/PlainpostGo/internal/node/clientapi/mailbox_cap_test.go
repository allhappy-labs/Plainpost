package clientapi

import (
	"context"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/provider"
)

func TestMailboxLimitIsAConflictWithItsReason(t *testing.T) {
	err := mapGoogleSetupError(provider.ErrMailboxLimit)
	if ProblemCategory(err) != ProblemConflict || ProblemReasonOf(err) != ReasonMailboxLimitReached {
		t.Fatalf("mapped = %v (%s, %s)", err, ProblemCategory(err), ProblemReasonOf(err))
	}
	if !ReasonMailboxLimitReached.valid() || ReasonMailboxLimitReached.validForAccount() {
		t.Fatal("mailbox_limit_reached is a refusal, never an account's state")
	}
}

func TestMailboxLimitInTheMailCapabilities(t *testing.T) {
	principal := clientAPIHTTPPrincipal(t)
	for _, limit := range []int{0, 10} {
		service := &Service{mailboxLimit: func(context.Context) int { return limit }}
		capabilities, err := service.MailCapabilities(context.Background(), principal)
		if err != nil || capabilities.MailboxLimit != limit {
			t.Fatalf("limit %d: capabilities=%+v err=%v", limit, capabilities, err)
		}
	}
	off, err := EncodeMailCapabilitiesV1(MailCapabilities{MultiAccount: true})
	if err != nil || string(off) != `{"googleImport":false,"imapImport":false,"kind":"node-sync.mail-capabilities.v1","mirrorCoordinates":false,"multiAccount":true,"version":"1"}` {
		t.Fatalf("off = %s, %v", off, err)
	}
	on, err := EncodeMailCapabilitiesV1(MailCapabilities{MultiAccount: true, MailboxLimit: 10})
	if err != nil || string(on) != `{"googleImport":false,"imapImport":false,"kind":"node-sync.mail-capabilities.v1","mailboxLimit":10,"mirrorCoordinates":false,"multiAccount":true,"version":"1"}` {
		t.Fatalf("on = %s, %v", on, err)
	}
	if decoded, err := DecodeMailCapabilitiesV1(on); err != nil || decoded.MailboxLimit != 10 {
		t.Fatalf("decoded = %+v, %v", decoded, err)
	}
	for _, bad := range []string{
		`{"googleImport":false,"imapImport":false,"kind":"node-sync.mail-capabilities.v1","mailboxLimit":0,"mirrorCoordinates":false,"multiAccount":true,"version":"1"}`,
		`{"googleImport":false,"imapImport":false,"kind":"node-sync.mail-capabilities.v1","mailboxLimit":201,"mirrorCoordinates":false,"multiAccount":true,"version":"1"}`,
	} {
		if _, err := DecodeMailCapabilitiesV1([]byte(bad)); err == nil {
			t.Fatalf("decoded %s", bad)
		}
	}
}

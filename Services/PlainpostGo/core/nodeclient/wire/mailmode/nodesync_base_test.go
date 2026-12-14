package mailmode

import (
	"strings"
	"testing"
)

func TestMessagePathTokenIsRawBase64URLOfTheIDBytes(t *testing.T) {
	for id, want := range map[string]string{
		"message-001": "bWVzc2FnZS0wMDE",
		"a":           "YQ",
		"ab":          "YWI",
		"abc":         "YWJj",
		"???>>>":      "Pz8_Pj4-",
		"é":           "w6k",
	} {
		got, err := MessagePathToken(id)
		if err != nil || got != want {
			t.Fatalf("MessagePathToken(%q) = %q, %v; want %q", id, got, err, want)
		}
		back, ok := DecodeMessagePathToken(got)
		if !ok || back != id {
			t.Fatalf("DecodeMessagePathToken(%q) = %q, %v; want %q", got, back, ok, id)
		}
	}
	for _, id := range []string{"", " lead", "trail ", "\tx", "x\n", "nul\x00byte", "bad\xffutf8", strings.Repeat("m", 513)} {
		if token, err := MessagePathToken(id); err == nil {
			t.Fatalf("MessagePathToken(%q) = %q, want an error", id, token)
		}
	}
	if _, err := MessagePathToken(strings.Repeat("m", 512)); err != nil {
		t.Fatalf("512-byte ID refused: %v", err)
	}
	for _, segment := range []string{"", "YQ=", "YR", "a+b", "YQ/"} {
		if id, ok := DecodeMessagePathToken(segment); ok {
			t.Fatalf("DecodeMessagePathToken(%q) = %q, want refusal", segment, id)
		}
	}
}

func TestMailPathsValidateTheirSegments(t *testing.T) {
	logical := "BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc"
	path, err := MailMessagePath(logical, "message-001")
	if err != nil || path != "/v1/mail/messages/"+logical+"/bWVzc2FnZS0wMDE" {
		t.Fatalf("message path = %q, %v", path, err)
	}
	capability := strings.Repeat("A", 43)
	path, err = MailAttachmentPath(logical, capability)
	if err != nil || path != "/v1/mail/attachments/"+logical+"/"+capability {
		t.Fatalf("attachment path = %q, %v", path, err)
	}
	if _, err := MailMessagePath("not-a-mailbox", "m"); err == nil {
		t.Fatal("bad logical mailbox accepted")
	}
	if _, err := MailAttachmentPath(logical, "short"); err == nil {
		t.Fatal("bad capability accepted")
	}
	// 43 characters whose last one carries nonzero padding bits are not canonical.
	if ValidAttachmentCapability(strings.Repeat("A", 42) + "B") {
		t.Fatal("noncanonical capability accepted")
	}
}

func TestDeltaRequestCarriesTheMailDeltaWait(t *testing.T) {
	encoded, err := EncodeDeltaRequestV1(DeltaRequest{After: "c", Limit: 200, WaitMilliseconds: MaxDeltaWaitMilliseconds})
	want := `{"after":"c","kind":"node-sync.delta-request.v1","limit":200,"waitMilliseconds":25000}`
	if err != nil || string(encoded) != want {
		t.Fatalf("encoded = %s, %v", encoded, err)
	}
	if decoded, err := DecodeDeltaRequestV1(encoded); err != nil || decoded.WaitMilliseconds != 25000 {
		t.Fatalf("decoded = %+v, %v", decoded, err)
	}
	immediate, err := EncodeDeltaRequestV1(DeltaRequest{After: "c", Limit: 1})
	if err != nil || strings.Contains(string(immediate), "waitMilliseconds") {
		t.Fatalf("zero wait must be omitted: %s, %v", immediate, err)
	}
	if _, err := EncodeDeltaRequestV1(DeltaRequest{Limit: 1, WaitMilliseconds: MaxDeltaWaitMilliseconds + 1}); err == nil {
		t.Fatal("wait over the bound encoded")
	}
	if MaxDeltaWaitMilliseconds != 25000 || MaxPageSize != 200 {
		t.Fatalf("bounds = %d %d", MaxDeltaWaitMilliseconds, MaxPageSize)
	}
}

func TestNodeCapabilitiesNameTheMailFeatures(t *testing.T) {
	encoded, err := EncodeNodeCapabilitiesV1(NodeCapabilities{Features: []string{GmailAppPasswordCapability, MailDeltasWaitCapability, MailUnreadCountsCapability, MicrosoftOAuthCapability, ProviderSearchCapability}})
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeNodeCapabilitiesV1(encoded)
	if err != nil || len(decoded.Features) != 5 {
		t.Fatalf("decoded = %+v, %v", decoded, err)
	}
	if _, err := EncodeNodeCapabilitiesV1(NodeCapabilities{Features: []string{MailUnreadCountsCapability, MailDeltasWaitCapability}}); err == nil {
		t.Fatal("unsorted features encoded")
	}
	empty, err := EncodeNodeCapabilitiesV1(NodeCapabilities{})
	if err != nil || string(empty) != `{"features":[],"kind":"node-sync.capabilities.v1"}` {
		t.Fatalf("empty = %s, %v", empty, err)
	}
}

func TestLogicalMailboxIDWireForm(t *testing.T) {
	id := mailModeTestLogical(7)
	encoded, err := EncodeLogicalMailboxIDV1(id)
	if err != nil || encoded != "BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc" {
		t.Fatalf("encoded = %q, %v", encoded, err)
	}
	if decoded, err := DecodeLogicalMailboxIDV1(encoded); err != nil || decoded != id {
		t.Fatalf("decoded = %v, %v", decoded, err)
	}
	for _, bad := range []string{"", "AAAA", encoded + "=", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"} {
		if _, err := DecodeLogicalMailboxIDV1(bad); err == nil {
			t.Fatalf("%q decoded", bad)
		}
	}
}

func TestProblemReasonsRoundTripNewHostedReasons(t *testing.T) {
	for reason, wire := range map[ProblemReason]string{
		ReasonProviderMethodUnavailable: "provider_method_unavailable",
		ReasonHostedPaused:              "hosted_paused",
		ReasonHostedSuspended:           "hosted_suspended",
		ReasonProviderSignInMismatch:    "provider_sign_in_mismatch",
		ReasonMailboxLimitReached:       "mailbox_limit_reached",
	} {
		if string(reason) != wire {
			t.Fatalf("reason %q, want %q", reason, wire)
		}
		want := `{"category":"conflict","kind":"node-sync.problem.v1","reason":"` + wire + `"}`
		encoded, err := EncodeProblemV1(Problem{Category: ProblemConflict, Reason: reason})
		if err != nil || string(encoded) != want {
			t.Fatalf("EncodeProblemV1(%s) = %s, %v; want %s", reason, encoded, err, want)
		}
		if decoded, err := DecodeProblemV1(encoded); err != nil || decoded != (Problem{Category: ProblemConflict, Reason: reason}) {
			t.Fatalf("DecodeProblemV1(%s) = %#v, %v", encoded, decoded, err)
		}
		if reason.validForAccount() {
			t.Fatalf("%s is valid for an account; /v1/mail/accounts never reports it", reason)
		}
	}
}

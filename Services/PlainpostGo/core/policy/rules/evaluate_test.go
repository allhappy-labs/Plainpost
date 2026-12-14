package rules

import (
	"fmt"
	"testing"
)

// threadRecord is a Mute rule: a thread condition on the root's Message-ID.
func threadRecord(operator, value string) []byte {
	return []byte(fmt.Sprintf(`{"kind":"mail_rule.v1","id":"mute","name":"Muted: Plans","isEnabled":true,"scope":{"type":"allAccounts"},"conditions":[{"id":"c","field":"thread","operator":%q,"value":%q}],"actions":["skipInbox","suppressNotification"],"labelIDs":[],"createdAt":"2026-10-16T12:00:00Z","updatedAt":"2026-10-16T12:00:00Z"}`, operator, value))
}

func threadRule(t *testing.T) Rule {
	t.Helper()
	rule, err := DecodeRecord(threadRecord("threadIs", "root@x.com"))
	if err != nil {
		t.Fatalf("thread rule did not decode: %v", err)
	}
	return rule
}

func TestRootMessageIDMatchesItself(t *testing.T) {
	if !Matches(Message{From: "a@x.com", RFCMessageID: "<root@x.com>"}, "acc", threadRule(t)) {
		t.Fatal("the root message must match its own thread rule")
	}
}

func TestReplyCarryingRootInReferencesMatches(t *testing.T) {
	message := Message{From: "new@y.com", RFCMessageID: "<r2@y.com>", InReplyTo: []string{"<r1@z.com>"}, References: []string{"<root@x.com>", "<r1@z.com>"}}
	if !Matches(message, "acc", threadRule(t)) {
		t.Fatal("a reply whose References carry the root must match")
	}
}

// The muted root's ID is in In-Reply-To, and the reply dropped References.
func TestReplyWithOnlyInReplyToStillMatches(t *testing.T) {
	if !Matches(Message{From: "new@y.com", RFCMessageID: "<r1@z.com>", InReplyTo: []string{"<root@x.com>"}}, "acc", threadRule(t)) {
		t.Fatal("a reply with only In-Reply-To of the root must match")
	}
}

func TestOtherThreadDoesNotMatch(t *testing.T) {
	for _, message := range []Message{
		{From: "a@x.com"},
		{From: "a@x.com", RFCMessageID: "<other@x.com>", InReplyTo: []string{"<o1@x.com>"}, References: []string{"<o1@x.com>", "<root@x.com.evil>", "<xroot@x.com>"}},
	} {
		if Matches(message, "acc", threadRule(t)) {
			t.Fatalf("%+v matched another thread's rule", message)
		}
	}
}

func TestBracketsAndCaseAreIgnored(t *testing.T) {
	rule, err := DecodeRecord(threadRecord("threadIs", " <Root@X.COM> "))
	if err != nil {
		t.Fatal(err)
	}
	if rule.Conditions[0].Value != "root@x.com" {
		t.Fatalf("value = %q, want root@x.com", rule.Conditions[0].Value)
	}
	for _, message := range []Message{
		{RFCMessageID: "ROOT@x.com"},
		{InReplyTo: []string{" <root@X.com> "}},
		{References: []string{"<a@b>", "<ROOT@X.COM>"}},
	} {
		if !Matches(message, "acc", rule) {
			t.Fatalf("%+v did not match", message)
		}
	}
}

func TestThreadConditionRejectsOtherOperators(t *testing.T) {
	for _, operator := range []string{"emailIs", "domainIs", "contains", "thread_is"} {
		if _, err := DecodeRecord(threadRecord(operator, "root@x.com")); err == nil {
			t.Errorf("a thread condition with %q decoded", operator)
		}
	}
	for _, value := range []string{"", " ", "<>", " < > "} {
		if _, err := DecodeRecord(threadRecord("threadIs", value)); err == nil {
			t.Errorf("a thread value of %q decoded", value)
		}
	}
	other := []byte(`{"kind":"mail_rule.v1","id":"r","name":"r","isEnabled":true,"scope":{"type":"allAccounts"},"conditions":[{"id":"c","field":"from","operator":"threadIs","value":"a@x.com"}],"actions":["skipInbox"],"labelIDs":[],"createdAt":"2026-10-16T12:00:00Z","updatedAt":"2026-10-16T12:00:00Z"}`)
	if _, err := DecodeRecord(other); err == nil {
		t.Error("a from condition with threadIs decoded")
	}
}

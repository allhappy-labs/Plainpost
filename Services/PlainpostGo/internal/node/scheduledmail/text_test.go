package scheduledmail

import (
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
)

func TestRecipientLabelUsesTheFirstNameAndCountsTheRest(t *testing.T) {
	for _, test := range []struct {
		to   []mail.Address
		want string
	}{
		{nil, "your recipients"},
		{[]mail.Address{{DisplayName: "Ada Lovelace", Mailbox: "ada@example.test"}}, "Ada"},
		{[]mail.Address{{Mailbox: "ada@example.test"}}, "ada@example.test"},
		{[]mail.Address{{DisplayName: "Ada", Mailbox: "a@x.test"}, {Mailbox: "b@x.test"}}, "Ada and 1 other"},
		{[]mail.Address{{DisplayName: "Ada", Mailbox: "a@x.test"}, {Mailbox: "b@x.test"}, {Mailbox: "c@x.test"}}, "Ada and 2 others"},
	} {
		if got := recipientLabel(test.to); got != test.want {
			t.Errorf("recipientLabel(%v) = %q, want %q", test.to, got, test.want)
		}
	}
}

func TestLateTextRoundsToMinutesHoursOrDays(t *testing.T) {
	for _, test := range []struct {
		late time.Duration
		want string
	}{
		{30 * time.Second, "1 min"}, {5 * time.Minute, "5 min"}, {59 * time.Minute, "59 min"},
		{90 * time.Minute, "2 h"}, {2 * time.Hour, "2 h"}, {47 * time.Hour, "47 h"}, {72 * time.Hour, "3 days"},
	} {
		if got := lateText(test.late); got != test.want {
			t.Errorf("lateText(%v) = %q, want %q", test.late, got, test.want)
		}
	}
}

func TestPayloadRecipientsKeepTheDisplayName(t *testing.T) {
	got := payloadRecipients([]string{"Ada Lovelace <ada@example.test>", "bob@example.test", "not an address"})
	if len(got) != 3 || recipientLabel(got) != "Ada and 2 others" || got[1].Mailbox != "bob@example.test" || got[2].Mailbox != "not an address" {
		t.Fatalf("payloadRecipients = %#v", got)
	}
}

func TestUserReasonKeepsOnlyUserFacingText(t *testing.T) {
	for reason, want := range map[string]string{
		savingReason:                                savingReason,
		unreachableReason:                           unreachableReason,
		uncertainReason:                             uncertainReason,
		"A recipient's address was refused.":        "A recipient's address was refused.",
		"lease expired after the last attempt":      genericReason,
		"ERROR: deadlock detected (SQLSTATE 40P01)": genericReason,
		"": genericReason,
	} {
		if got := userReason(reason); got != want {
			t.Errorf("userReason(%q) = %q, want %q", reason, got, want)
		}
	}
	for _, outcome := range []provider.OperationOutcome{
		{State: provider.OutcomeRejected, Code: provider.CodeRecipientRejected},
		{State: provider.OutcomeRejected, Code: provider.CodePermissionDenied},
		{State: provider.OutcomeConflicted, Code: provider.CodePreconditionFailed},
		{State: provider.OutcomeRejected, Code: provider.CodeMessageTooLarge},
	} {
		if reason := outcomeReason(outcome); userReason(reason) != reason {
			t.Errorf("outcomeReason(%v) = %q is not a known reason", outcome, reason)
		}
	}
	if got := outcomeReason(provider.OperationOutcome{State: provider.OutcomeRejected, Code: provider.CodeMessageTooLarge}); got != "It's too large for your mail provider." {
		t.Errorf("too large = %q", got)
	}
	for _, err := range []error{
		provider.NewError(provider.TagAuthentication, provider.RetryNever, 0, nil),
		provider.NewError(provider.TagPermission, provider.RetryNever, 0, nil),
		provider.NewError(provider.TagInvalid, provider.RetryNever, 0, nil),
		&provider.ProviderError{Tag: provider.TagPermission, Retry: provider.RetryNever, Detail: provider.DetailSMTPAuthDisabled},
	} {
		if reason := errorReason(err); userReason(reason) != reason {
			t.Errorf("errorReason(%v) = %q is not a known reason", err, reason)
		}
	}
	// A Microsoft account with SMTP AUTH off and a message too large for Graph says
	// so, instead of blaming the sign-in or the provider.
	smtpOff := &provider.ProviderError{Tag: provider.TagPermission, Retry: provider.RetryNever, Detail: provider.DetailSMTPAuthDisabled}
	if got := errorReason(smtpOff); got != "Your Microsoft account doesn't allow sending from mail apps over SMTP, and this message is too large to send another way. Remove an attachment and try again." {
		t.Errorf("SMTP AUTH off = %q", got)
	}
}

func TestFailurePreviewDoesNotSayNotSentForAPossibleSend(t *testing.T) {
	if got := failurePreview(uncertainReason); got != "May have been sent. Check Sent before sending it again." {
		t.Fatalf("uncertain preview = %q", got)
	}
	if got := failurePreview(recipientReason); got != "Not sent: A recipient's address was refused." {
		t.Fatalf("refusal preview = %q", got)
	}
}

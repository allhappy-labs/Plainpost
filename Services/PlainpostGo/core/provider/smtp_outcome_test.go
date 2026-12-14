package provider

import (
	"context"
	"errors"
	"testing"

	smtpwire "github.com/allhappy-labs/plainpost/services/core/provider/smtp/wire"
)

// SMTPSubmissionOutcome is the single mapping shared by the runtime and the
// calendar acceptance harness; every result and error class is closed here.
func TestSMTPSubmissionOutcomeMapsEveryResultAndError(t *testing.T) {
	for _, tc := range []struct {
		name       string
		kind       ProviderKind
		policy     SentPolicy
		result     smtpwire.Result
		err        error
		state      OperationState
		code       OutcomeCode
		sent       SentCopyState
		appendSent bool
		tag        ErrorTag
		retry      RetryDisposition
	}{
		{name: "gmail accepted", kind: ProviderGmail, policy: SentProviderManaged, result: smtpwire.Accepted, state: OutcomeApplied, code: CodeAccepted, sent: SentCopyProviderManaged},
		{name: "generic append required", kind: ProviderGeneric, policy: SentAppendRequired, result: smtpwire.Accepted, state: OutcomeApplied, code: CodeAccepted, sent: SentCopyUnknown, appendSent: true},
		{name: "generic provider managed", kind: ProviderGeneric, policy: SentProviderManaged, result: smtpwire.Accepted, state: OutcomeApplied, code: CodeAccepted, sent: SentCopyProviderManaged},
		{name: "generic sent disabled", kind: ProviderGeneric, policy: SentDisabled, result: smtpwire.Accepted, state: OutcomeApplied, code: CodeAccepted, sent: SentCopyNotApplicable},
		{name: "delivery uncertain", kind: ProviderGeneric, policy: SentDisabled, result: smtpwire.DeliveryUncertain, state: OutcomeDeliveryUncertain, code: CodeAcceptanceUnknown, sent: SentCopyUnknown},
		{name: "unsupported", kind: ProviderGeneric, policy: SentDisabled, result: smtpwire.Unsupported, state: OutcomeRejected, code: CodeUnsupported, sent: SentCopyNotApplicable},
		{name: "rejected", kind: ProviderGeneric, policy: SentDisabled, result: smtpwire.Rejected, state: OutcomeRejected, code: CodeProviderRejected, sent: SentCopyNotApplicable},
		{name: "unavailable", err: smtpwire.ErrUnavailable, tag: TagUnavailable, retry: RetrySafe},
		{name: "cancelled", err: context.Canceled, tag: TagUnavailable, retry: RetrySafe},
		{name: "authentication", err: smtpwire.ErrAuthentication, tag: TagAuthentication, retry: RetryNever},
		{name: "tls", err: smtpwire.ErrTLS, tag: TagTLS, retry: RetryNever},
		{name: "resource limit", err: smtpwire.ErrResourceLimit, tag: TagResourceLimit, retry: RetryNever},
		{name: "protocol", err: smtpwire.ErrProtocol, tag: TagProtocol, retry: RetryNever},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outcome, appendSent, err := SMTPSubmissionOutcome(tc.kind, tc.policy, tc.result, tc.err)
			if tc.err != nil {
				var providerErr *ProviderError
				if !errors.As(err, &providerErr) || providerErr.Tag != tc.tag || providerErr.Retry != tc.retry || outcome != (OperationOutcome{}) || appendSent {
					t.Fatalf("error mapping = %+v %v %v", outcome, appendSent, err)
				}
				return
			}
			if err != nil || outcome.State != tc.state || outcome.Code != tc.code || outcome.SentCopy != tc.sent || appendSent != tc.appendSent {
				t.Fatalf("outcome = %+v append=%v err=%v", outcome, appendSent, err)
			}
		})
	}
}

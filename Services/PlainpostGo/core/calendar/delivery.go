package calendar

import (
	"context"
	"errors"
	"net/mail"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// ErrTrustChanged means the account trust epoch frozen at admission is no
// longer current. Undispatched work fails instead of acting on stale authority.
var ErrTrustChanged = errors.New("calendar_trust_epoch_changed")

type MailSubmission struct {
	ID, MessageID, From string
	To                  []string
	MIME                []byte
}

// MailSubmitter resolves the currently mapped mailbox provider session. Calendar
// code never opens SMTP itself.
type MailSubmitter interface {
	Submit(context.Context, identity.AccountID, identity.LogicalMailboxID, MailSubmission) (provider.OperationOutcome, error)
}

// CanDispatch permits only work with no potentially accepted external effect.
func CanDispatch(state StepState) bool { return state == "pending" }

func validMailAddress(s string) bool {
	a, e := mail.ParseAddress(s)
	return e == nil && a.Address == s && !strings.ContainsAny(s, "\r\n") && len(s) <= 512
}

func validateSubmission(m MailSubmission) error {
	if !validMailAddress(m.From) || len(m.To) == 0 || len(m.To) > 256 || len(m.MIME) == 0 || len(m.MIME) > 3<<20 {
		return ErrInvalid
	}
	seen := map[string]bool{}
	for _, a := range m.To {
		key := strings.ToLower(a)
		if !validMailAddress(a) || seen[key] {
			return ErrInvalid
		}
		seen[key] = true
	}
	return nil
}

// NotDispatchedError proves an external mutation was never started, so the
// phase may safely return to pending (or fail) without reconciliation.
type NotDispatchedError struct{ Err error }

func (e *NotDispatchedError) Error() string { return "calendar_not_dispatched" }
func (e *NotDispatchedError) Unwrap() error { return e.Err }

// undispatched returns the cause of a proven non-dispatch.
func undispatched(err error) (error, bool) {
	var typed *NotDispatchedError
	if !errors.As(err, &typed) {
		return nil, false
	}
	return typed.Err, true
}

type dispatchFenceKey struct{}
type trustEpochKey struct{}

// WithDispatchFence installs the final authority check for one external effect.
func WithDispatchFence(ctx context.Context, check func(context.Context) error) context.Context {
	return context.WithValue(ctx, dispatchFenceKey{}, check)
}

// CheckDispatchFence is called inside the provider/session lane, after any
// blocking discovery, read, or lane acquisition, immediately before the
// external mutation. Its failure is always a NotDispatchedError.
func CheckDispatchFence(ctx context.Context) error {
	if e := ctx.Err(); e != nil {
		return &NotDispatchedError{Err: e}
	}
	if check, ok := ctx.Value(dispatchFenceKey{}).(func(context.Context) error); ok {
		if e := check(ctx); e != nil {
			return &NotDispatchedError{Err: e}
		}
	}
	return nil
}

func WithTrustEpoch(ctx context.Context, epoch uint64) context.Context {
	return context.WithValue(ctx, trustEpochKey{}, epoch)
}

func TrustEpochFromContext(ctx context.Context) uint64 {
	v, _ := ctx.Value(trustEpochKey{}).(uint64)
	return v
}

// submissionResult maps one attempted SMTP submission. Acceptance confirms
// submission only; Sent-copy progress is reported separately and never causes
// retransmission. Unknown or unprovable results remain uncertain.
func submissionResult(outcome provider.OperationOutcome, err error) (StepState, string, string) {
	if err != nil {
		var providerErr *provider.ProviderError
		if errors.As(err, &providerErr) {
			switch providerErr.Retry {
			case provider.RetrySafe:
				return "pending", "delivery_retry", ""
			case provider.RetryNever:
				return "failed", "delivery_rejected", string(provider.SentCopyNotApplicable)
			}
		}
		return "uncertain", "acceptance_unknown", string(provider.SentCopyUnknown)
	}
	if outcome.ValidateForOperation(provider.OperationSubmit) != nil {
		return "uncertain", "acceptance_unknown", string(provider.SentCopyUnknown)
	}
	switch outcome.State {
	case provider.OutcomeApplied:
		if outcome.Code == provider.CodeAccepted {
			return "confirmed", "submission_accepted", string(outcome.SentCopy)
		}
	case provider.OutcomeRejected, provider.OutcomeConflicted:
		return "failed", "delivery_rejected", string(outcome.SentCopy)
	}
	return "uncertain", "acceptance_unknown", string(provider.SentCopyUnknown)
}

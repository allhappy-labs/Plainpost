package router

import (
	"errors"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The Direct route's error classification (DirectMailDispatchErrors' rules over the core's error codes): only a
// failure that provably happened before the provider acted fails or defers a row; anything else stays ambiguous.
func TestEngineDirectClassifiesByCoreError(t *testing.T) {
	d := EngineDirect{}
	cases := []struct {
		name      string
		err       error
		refusal   string
		deferral  string
		transient *sqlite.DirectDeferralReason
		ambiguous bool
	}{
		{name: "a provider refusal fails the row", err: &sqlite.ActionRefusal{Message: "The mail server refused to move this message."},
			refusal: "The mail server refused to move this message."},
		{name: "the account back on its Node defers", err: sqlite.ErrSourceChanged, deferral: "This account's mail is handled by your server again."},
		{name: "a gone draft fails", err: sqlite.ErrDraftNotFound, refusal: "Draft not found."},
		{name: "another account's message fails", err: device.ErrWrongAccount, refusal: "Account not found."},
		{name: "a temporary sign-in refusal is transient", err: &provider.ProviderError{Tag: provider.TagAuthentication, Retry: provider.RetrySafe},
			transient: ptrTo(sqlite.DeferralSignInRefusedForNow)},
		{name: "a definite sign-in refusal fails", err: &provider.ProviderError{Tag: provider.TagAuthentication, Retry: provider.RetryNever},
			refusal: "Your mail server refused this account's sign-in. Nothing was sent."},
		{name: "an unreachable server before any command is transient",
			err:       &provider.ProviderError{Tag: provider.TagUnavailable, Retry: provider.RetrySafe, Detail: provider.DetailUnreachable},
			transient: ptrTo(sqlite.DeferralMailServerUnreachable)},
		{name: "a timeout may have crossed a command: ambiguous",
			err: &provider.ProviderError{Tag: provider.TagUnavailable, Retry: provider.RetrySafe, Detail: provider.DetailTimeout}, ambiguous: true},
		{name: "a lost connection is ambiguous", err: errors.New("connection reset"), ambiguous: true},
		{name: "a flip after the draft copy went up is ambiguous", err: device.ErrSourceChangedAfterAppend, ambiguous: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := d.classify(c.err)
			var refusal *DirectRefusal
			var deferral *DirectDeferral
			switch {
			case c.refusal != "":
				if !errors.As(got, &refusal) || refusal.Message != c.refusal {
					t.Fatalf("got %v, want refusal %q", got, c.refusal)
				}
			case c.transient != nil:
				if !errors.As(got, &deferral) || deferral.Code == nil || *deferral.Code != *c.transient {
					t.Fatalf("got %v, want transient %s", got, *c.transient)
				}
			case c.deferral != "":
				if !errors.As(got, &deferral) || deferral.Code != nil || deferral.Reason != c.deferral {
					t.Fatalf("got %v, want passing deferral %q", got, c.deferral)
				}
			case c.ambiguous:
				if errors.As(got, &refusal) || errors.As(got, &deferral) {
					t.Fatalf("got %v, want ambiguous", got)
				}
			}
		})
	}
	if d.classify(nil) != nil {
		t.Fatal("success must stay nil")
	}
}

func ptrTo[T any](v T) *T { return &v }

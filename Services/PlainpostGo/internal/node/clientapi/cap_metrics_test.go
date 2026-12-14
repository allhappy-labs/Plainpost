package clientapi

import (
	"context"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/mutation"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
)

// The process counts each cap's refusals and each held-back provider operation, with no
// tenant, account or mailbox in any label, for /metrics (abuse.yml).
func TestCapRefusalsAreCountedWithoutATenant(t *testing.T) {
	before := capCounts()
	mapMutationError(mutation.ErrSendingLimitReached)
	mapGoogleSetupError(provider.ErrMailboxLimit)
	f := newCapFixture(1, 1, false)
	if _, err := f.apply(t, "schedule_job", scheduler.KindScheduledSend); ProblemReasonOf(err) != ReasonSendingLimitReached {
		t.Fatalf("daily cap = %v", err)
	}
	principal := mutationVerifierPrincipal(t)
	canonical, _ := mutationVerifierOperation(t, principal, mutationVerifierMailbox(t, 8), "counted-limit")
	spent := provider.NewOperationLimiter(provider.OperationLimit{PerMinute: 1, Burst: 1})
	_ = spent.Wait(context.Background())
	service := &Service{mutations: &mutationApplierStub{}, operationLimit: spent}
	if _, err := service.ApplyMutation(context.Background(), principal, MutationRequest{CanonicalOperation: canonical}); ProblemReasonOf(err) != ReasonProviderRateLimited {
		t.Fatalf("limited = %v", err)
	}
	CountProviderSearchLimited()
	after := capCounts()
	for key, want := range map[string]uint64{"recipients": 1, "scheduled_sends": 1, "mailboxes": 1, "mutation": 1, "search": 1} {
		if got := after[key] - before[key]; got != want {
			t.Fatalf("%s counted %d, want %d", key, got, want)
		}
	}
	text := string(CapMetrics())
	for _, line := range []string{
		"# TYPE plainpost_node_cap_refusals_total counter",
		`plainpost_node_cap_refusals_total{cap="mailboxes"} `,
		`plainpost_node_cap_refusals_total{cap="recipients"} `,
		`plainpost_node_cap_refusals_total{cap="scheduled_sends"} `,
		"# TYPE plainpost_node_provider_ops_limited_total counter",
		`plainpost_node_provider_ops_limited_total{operation="mutation"} `,
		`plainpost_node_provider_ops_limited_total{operation="search"} `,
	} {
		if !strings.Contains(text, line) {
			t.Fatalf("metrics lack %q:\n%s", line, text)
		}
	}
	for _, line := range strings.Split(text, "\n") {
		if !strings.HasPrefix(line, "#") && (strings.Contains(line, "tenant") || strings.Contains(line, "account") || strings.Contains(line, "mailbox=")) {
			t.Fatalf("a series names a tenant, an account or a mailbox: %s", line)
		}
	}
}

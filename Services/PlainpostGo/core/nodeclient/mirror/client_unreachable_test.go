package mirror

import (
	"testing"
)

// Swift NodeSyncClient (:386, :525) never asks an unreachable Node again at once: the caller's back-off retries.
func TestAnUnreachableNodesReadIsNotAskedAgainAtOnce(t *testing.T) {
	h := newHarness(t, []string{"node"})
	h.node.SetHealthy(false)
	_, err := NewClient(h.session).MailAccounts(h.ctx)
	if !IsKind(err, ErrorTransport) {
		t.Fatalf("error %v, want transport", err)
	}
	if requests := h.node.Requests(); len(requests) != 1 {
		t.Fatalf("requests %q, want one", requests)
	}
}

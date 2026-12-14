package clientapi

import (
	"fmt"
	"sync/atomic"
)

// The process's abuse-cap counters (spec §12.5, TM-H11) for /metrics. They carry no
// tenant, account or mailbox: on-call sees that a cap is being pressed, and finds who
// from what the cell may see (on-call.md, "Abuse").
var (
	refusedScheduledSends atomic.Uint64
	refusedRecipients     atomic.Uint64
	refusedMailboxes      atomic.Uint64
	limitedMutations      atomic.Uint64
	limitedSearches       atomic.Uint64
)

// CountProviderSearchLimited counts a search v2 provider search held back by the
// provider-operation budget (search.ProviderGateConfig.Limited).
func CountProviderSearchLimited() { limitedSearches.Add(1) }

func capCounts() map[string]uint64 {
	return map[string]uint64{
		"scheduled_sends": refusedScheduledSends.Load(), "recipients": refusedRecipients.Load(), "mailboxes": refusedMailboxes.Load(),
		"mutation": limitedMutations.Load(), "search": limitedSearches.Load(),
	}
}

// CapMetrics is the counters in Prometheus text format: refusals by cap, and provider
// operations held back by operation. Each process counts its own; sum across them.
func CapMetrics() []byte {
	return fmt.Appendf(nil, "# HELP plainpost_node_cap_refusals_total Requests refused at a per-tenant cap, by cap; sum across processes.\n"+
		"# TYPE plainpost_node_cap_refusals_total counter\n"+
		"plainpost_node_cap_refusals_total{cap=\"mailboxes\"} %d\n"+
		"plainpost_node_cap_refusals_total{cap=\"recipients\"} %d\n"+
		"plainpost_node_cap_refusals_total{cap=\"scheduled_sends\"} %d\n"+
		"# HELP plainpost_node_provider_ops_limited_total User-started provider operations held back by the provider-operation budget, by operation; sum across processes.\n"+
		"# TYPE plainpost_node_provider_ops_limited_total counter\n"+
		"plainpost_node_provider_ops_limited_total{operation=\"mutation\"} %d\n"+
		"plainpost_node_provider_ops_limited_total{operation=\"search\"} %d\n",
		refusedMailboxes.Load(), refusedRecipients.Load(), refusedScheduledSends.Load(), limitedMutations.Load(), limitedSearches.Load())
}

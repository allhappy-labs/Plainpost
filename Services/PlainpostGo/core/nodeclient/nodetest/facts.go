package nodetest

import (
	"context"
	"fmt"
	"sync"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
)

// HostFacts is a fake nodeHostFacts: per-account facts set by the test, with the reads counted (the
// router and supervisor read them right before each op).
type HostFacts struct {
	mu    sync.Mutex
	facts map[string]nodeclient.AccountFacts
	err   map[string]error
	reads []string
}

var _ nodeclient.HostFacts = (*HostFacts)(nil)

// NewHostFacts is empty: an unknown account reads zero facts.
func NewHostFacts() *HostFacts {
	return &HostFacts{facts: map[string]nodeclient.AccountFacts{}, err: map[string]error{}}
}

// Set replaces account's facts.
func (h *HostFacts) Set(account string, facts nodeclient.AccountFacts) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.facts[account] = facts
}

// Update changes account's facts in place.
func (h *HostFacts) Update(account string, change func(*nodeclient.AccountFacts)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	facts := h.facts[account]
	change(&facts)
	h.facts[account] = facts
}

// Fail makes account's reads fail with err (nil heals it).
func (h *HostFacts) Fail(account string, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.err[account] = err
}

// Reads is the accounts read, in order.
func (h *HostFacts) Reads() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.reads...)
}

func (h *HostFacts) NodeHostFacts(ctx context.Context, account string) (nodeclient.AccountFacts, error) {
	if err := ctx.Err(); err != nil {
		return nodeclient.AccountFacts{}, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reads = append(h.reads, account)
	if err := h.err[account]; err != nil {
		return nodeclient.AccountFacts{}, fmt.Errorf("nodetest: host facts %s: %w", account, err)
	}
	return h.facts[account], nil
}

package switcher

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
)

// RecheckInterval is how often a waiting switch is checked, so an account switches within a minute of the
// Node's copy being ready (NodePendingSwitchRunner.recheckInterval).
const RecheckInterval = 15 * time.Second

// FailingLimit is how long a switch to a ready copy may keep failing for a reason that may pass before it stops
// with a problem (NodePendingSwitchRunner.failingLimit).
const FailingLimit = 300 * time.Second

// ListingGrace is how long after the move a Node that doesn't list the account yet is waited for.
const ListingGrace = 120 * time.Second

// ProblemReason is why automatic switching stopped for an account.
type ProblemReason string

const (
	// ProblemMissingOnNode: the Node no longer lists the account (pending.missing_on_node).
	ProblemMissingOnNode ProblemReason = "missingOnNode"
	// ProblemAmbiguousOnNode: the Node lists it more than once (pending.ambiguous_on_node).
	ProblemAmbiguousOnNode ProblemReason = "ambiguousOnNode"
	// ProblemKeepsFailing: the copy is ready, but switching kept failing past FailingLimit; Code is the last
	// error's code (pending.keeps_failing is the log's).
	ProblemKeepsFailing ProblemReason = "keepsFailing"
	// ProblemRefused: the switch failed for a reason waiting won't fix; Code is the error's.
	ProblemRefused ProblemReason = "refused"
	// ProblemNotOnDevice: a move's attach named an account this device doesn't have (code switch.not_on_device;
	// Swift's "This account is no longer on this Mac."). Only in an attach answer, never stored.
	ProblemNotOnDevice ProblemReason = "notOnDevice"
)

// Problem is NodePendingSwitch.Problem without its words: the app words it from Reason and Code.
type Problem struct {
	Reason ProblemReason `json:"reason"`
	// Code is the code to report: pending.missing_on_node, pending.ambiguous_on_node, or the error's.
	Code string `json:"code"`
	// ReportCode: the app shows Code under its message (the message alone doesn't say enough).
	ReportCode bool `json:"reportCode"`
}

// PendingSwitch is NodePendingSwitch: an account the Node has accepted that this device hasn't switched yet.
type PendingSwitch struct {
	AccountID  string    `json:"accountID"`
	RecordedAt time.Time `json:"recordedAt"`
	Problem    *Problem  `json:"problem,omitempty"`
	// FailingSince is when switching to a ready copy first failed since it last waited (nil while it hasn't).
	FailingSince *time.Time `json:"failingSince,omitempty"`
}

func failureProblem(reason ProblemReason) *Problem {
	code := map[ProblemReason]string{ProblemMissingOnNode: "pending.missing_on_node", ProblemAmbiguousOnNode: "pending.ambiguous_on_node"}[reason]
	return &Problem{Reason: reason, Code: code, ReportCode: true}
}

// pendingKey is the core_store_meta key of a membership's pending switches (Swift's defaults key
// plainpost.sync-node.pending-switch.v1.<plainpostAccountID>; "device" without a membership).
func pendingKey(membership string) string {
	if membership == "" {
		membership = "device"
	}
	return "client.node-pending-switch.v1." + membership
}

// pendingStore is NodePendingSwitchStore over core_store_meta: local account IDs only, never an address.
type pendingStore struct {
	store Store
	key   string
	// mu serialises read-modify-writes (an attach records while a pass runs); nil in tests that use one goroutine.
	mu *sync.Mutex
}

func (p pendingStore) load(ctx context.Context) ([]PendingSwitch, error) {
	raw, ok, err := p.store.ClientMetaValue(ctx, p.key)
	if err != nil || !ok {
		return nil, err
	}
	var entries []PendingSwitch
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		// A value this build can't read is dropped: the catalog pass records the switches again.
		return nil, nil
	}
	return entries, nil
}

func (p pendingStore) save(ctx context.Context, entries []PendingSwitch) error {
	if len(entries) == 0 {
		return p.store.SetClientMetaValue(ctx, p.key, "")
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		return fmt.Errorf("switcher: pending switches: %w", err)
	}
	return p.store.SetClientMetaValue(ctx, p.key, string(raw))
}

func (p pendingStore) update(ctx context.Context, change func([]PendingSwitch) []PendingSwitch) error {
	if p.mu != nil {
		p.mu.Lock()
		defer p.mu.Unlock()
	}
	entries, err := p.load(ctx)
	if err != nil {
		return err
	}
	return p.save(ctx, change(entries))
}

// record records (or re-records, clearing any problem) a pending switch for the account.
func (p pendingStore) record(ctx context.Context, account string, now time.Time) error {
	return p.update(ctx, func(entries []PendingSwitch) []PendingSwitch {
		kept := entries[:0:0]
		for _, entry := range entries {
			if entry.AccountID != account {
				kept = append(kept, entry)
			}
		}
		return append(kept, PendingSwitch{AccountID: account, RecordedAt: now.UTC()})
	})
}

// recordIfAbsent records a pending switch for each account that has none: one already waiting keeps its time,
// and one stopped with a problem keeps it until the user moves it again.
func (p pendingStore) recordIfAbsent(ctx context.Context, accounts []string, now time.Time) error {
	return p.update(ctx, func(entries []PendingSwitch) []PendingSwitch {
		known := map[string]bool{}
		for _, entry := range entries {
			known[entry.AccountID] = true
		}
		for _, account := range accounts {
			if !known[account] {
				known[account] = true
				entries = append(entries, PendingSwitch{AccountID: account, RecordedAt: now.UTC()})
			}
		}
		return entries
	})
}

func (p pendingStore) set(ctx context.Context, account string, change func(*PendingSwitch)) error {
	return p.update(ctx, func(entries []PendingSwitch) []PendingSwitch {
		for index := range entries {
			if entries[index].AccountID == account {
				change(&entries[index])
			}
		}
		return entries
	})
}

func (p pendingStore) clear(ctx context.Context, account string) error {
	return p.update(ctx, func(entries []PendingSwitch) []PendingSwitch {
		kept := entries[:0:0]
		for _, entry := range entries {
			if entry.AccountID != account {
				kept = append(kept, entry)
			}
		}
		return kept
	})
}

// PlannerAccount is a local account as the planner sees it.
type PlannerAccount struct {
	ID    string
	Email string
	// Direct: still synced from this device.
	Direct bool
}

// Decision is NodePendingSwitchPlanner.Decision.
type Decision struct {
	Kind DecisionKind
	// Failure is set for DecideFail.
	Failure ProblemReason
}

// DecisionKind is what to do now with one pending switch.
type DecisionKind string

const (
	// DecideSwitchNow: the Node's copy is ready.
	DecideSwitchNow DecisionKind = "switchNow"
	// DecideWait: the Node is still catching up (or can't sign in to it, or reports a state this client doesn't
	// know, which its own row explains): check again later.
	DecideWait DecisionKind = "wait"
	// DecideForget: the account is gone or already on the Node.
	DecideForget DecisionKind = "forget"
	// DecideStopped: automatic switching stopped; the account keeps its problem until moved again.
	DecideStopped DecisionKind = "stopped"
	// DecideFail: can't switch on its own (missing or ambiguous on the Node).
	DecideFail DecisionKind = "fail"
)

// Planned is one pending switch's decision.
type Planned struct {
	AccountID string
	Decision  Decision
}

// Plan is NodePendingSwitchPlanner.decide: pure, so the runner's choices are testable.
func Plan(pending []PendingSwitch, local []PlannerAccount, catalog []wire.MailAccount, now time.Time, listingGrace time.Duration) []Planned {
	out := make([]Planned, 0, len(pending))
	for _, entry := range pending {
		var account *PlannerAccount
		for index := range local {
			if local[index].ID == entry.AccountID {
				account = &local[index]
				break
			}
		}
		decide := func(kind DecisionKind, failure ProblemReason) {
			out = append(out, Planned{AccountID: entry.AccountID, Decision: Decision{Kind: kind, Failure: failure}})
		}
		if account == nil || !account.Direct {
			decide(DecideForget, "")
			continue
		}
		if entry.Problem != nil {
			decide(DecideStopped, "")
			continue
		}
		address := normalized(account.Email)
		var copies []wire.MailAccount
		for _, candidate := range catalog {
			if normalized(candidate.ProviderIdentity) == address {
				copies = append(copies, candidate)
			}
		}
		switch {
		case len(copies) == 0:
			// Right after the Node took it, its list may not show it yet.
			if now.Sub(entry.RecordedAt) < listingGrace {
				decide(DecideWait, "")
			} else {
				decide(DecideFail, ProblemMissingOnNode)
			}
		case len(copies) > 1:
			decide(DecideFail, ProblemAmbiguousOnNode)
		case copies[0].State == wire.MailAccountReady:
			decide(DecideSwitchNow, "")
		default:
			decide(DecideWait, "")
		}
	}
	return out
}

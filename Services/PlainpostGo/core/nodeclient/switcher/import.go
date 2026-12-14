package switcher

import (
	"context"
	"time"
)

// The cut-over of Swift's stored pending switches (P6-h0). Swift keeps them in UserDefaults
// (NodePendingSwitchStore: key plainpost.sync-node.pending-switch.v1.<plainpostAccountID>, the Mac service's
// standard defaults with the membership's account ID or "device", the iPhone app's standard defaults under
// "device"), as a JSONEncoder [NodePendingSwitch]: accountID, recordedAt and failingSince as Foundation's default
// Date (seconds since 2001-01-01), problem {message, code?}. The host loads them with its own store, sends them
// once through ImportNodePendingSwitches, then removes the defaults key; the core keeps them in core_store_meta
// (pendingKey).

// ImportedPendingSwitch is one of Swift's stored pending switches, as the host sends it.
type ImportedPendingSwitch struct {
	AccountID    string
	RecordedAt   time.Time
	FailingSince *time.Time
	// ProblemCode is nil while the switch waits; the stored problem's code otherwise ("" for one without a code:
	// its message alone said enough).
	ProblemCode *string
}

// importedProblem is a Swift problem without its words: the planner's failures keep their reason; any other code
// is a stopped switch to report (Swift stored a code only when the message alone didn't say enough).
func importedProblem(code *string) *Problem {
	switch {
	case code == nil:
		return nil
	case *code == "pending.missing_on_node":
		return failureProblem(ProblemMissingOnNode)
	case *code == "pending.ambiguous_on_node":
		return failureProblem(ProblemAmbiguousOnNode)
	case *code == "":
		return &Problem{Reason: ProblemRefused, Code: "imported"}
	}
	return &Problem{Reason: ProblemRefused, Code: *code, ReportCode: true}
}

// ImportSwiftPendingSwitches adds Swift's stored pending switches to plainpostAccountID's store ("device" or ""
// for a device without a membership). An account the core already has a pending switch for keeps the core's, so
// a repeated import changes nothing. It answers how many it added.
func (s *Switcher) ImportSwiftPendingSwitches(ctx context.Context, plainpostAccountID string, entries []ImportedPendingSwitch) (int, error) {
	if plainpostAccountID == "device" {
		plainpostAccountID = ""
	}
	added := 0
	err := pendingStore{store: s.cfg.Store, key: pendingKey(plainpostAccountID), mu: &s.pendingMu}.update(ctx,
		func(current []PendingSwitch) []PendingSwitch {
			added = 0
			known := map[string]bool{}
			for _, entry := range current {
				known[entry.AccountID] = true
			}
			for _, entry := range entries {
				if entry.AccountID == "" || known[entry.AccountID] {
					continue
				}
				known[entry.AccountID] = true
				imported := PendingSwitch{AccountID: entry.AccountID, RecordedAt: entry.RecordedAt.UTC(), Problem: importedProblem(entry.ProblemCode)}
				if entry.FailingSince != nil {
					since := entry.FailingSince.UTC()
					imported.FailingSince = &since
				}
				current = append(current, imported)
				added++
			}
			return current
		})
	if err != nil {
		return 0, err
	}
	if added > 0 {
		s.changed(Change{Accounts: importedIDs(entries)})
	}
	return added, nil
}

func importedIDs(entries []ImportedPendingSwitch) []string {
	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		ids = append(ids, entry.AccountID)
	}
	return ids
}

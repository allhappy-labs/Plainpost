package triage

import (
	"slices"

	"github.com/allhappy-labs/plainpost/services/core/policy/notifyfilter"
)

// SenderLimit is NotificationMailFilterRecord.senderLimit: each pin list keeps its newest entries up to this, so the
// notification extension stays within its memory limit.
const SenderLimit = 2000

// AccountPolicy is one account's new-mail alert choice (InboxNotificationPolicy): important, all or none.
type AccountPolicy struct {
	Address string              `json:"address"`
	Policy  notifyfilter.Policy `json:"policy"`
}

// NotificationRecord is NotificationMailFilterRecord(policies:splits:overrides:smartInboxEnabled:), the notification
// extension's record for these accounts' policies and the splits: what the Important tab leaves out, as far as a push
// can tell. Every account gets the same splits and pins. An unknown policy reads as important; a later policy for the
// same canonical address replaces an earlier one.
//   - Without Smart Inbox there's no Important tab, so nothing is claimed or pinned and Important alerts everything.
//   - Mail goes to the first split that matches. A label or filter split (which a push can't evaluate) may take any
//     category after it, so none after it is claimed; a category belongs to the first category split holding it,
//     and is claimed unless that split also shows in Important.
//   - Sender pins, newest first: to Important, or to a split also shown there, is pinned Important; to another split,
//     pinned elsewhere; to a split that no longer exists, no pin. Each list keeps its first SenderLimit entries.
func NotificationRecord(policies []AccountPolicy, splits []Split, overrides []Override, smartInboxEnabled bool) notifyfilter.Record {
	plan := NewPlan(splits, overrides)
	byAddress := map[string]notifyfilter.Policy{}
	for _, row := range policies {
		policy := row.Policy
		switch policy {
		case notifyfilter.PolicyImportant, notifyfilter.PolicyAll, notifyfilter.PolicyNone:
		default:
			policy = notifyfilter.PolicyImportant
		}
		byAddress[notifyfilter.Canonical(row.Address)] = policy
	}
	claiming := map[string]struct{}{}
	important := map[string]struct{}{}
	elsewhere := map[string]struct{}{}
	if smartInboxEnabled {
		decided := map[string]bool{}
		for _, split := range plan.Splits {
			if !split.Source.isCategory() {
				break
			}
			for _, category := range split.Source.Categories {
				if decided[category] {
					continue
				}
				decided[category] = true
				if !split.AlsoShowInImportant {
					claiming[category] = struct{}{}
				}
			}
		}
		pins := slices.Clone(overrides)
		slices.SortStableFunc(pins, func(a, b Override) int { return b.UpdatedAt.Compare(a.UpdatedAt) })
		var pinnedImportant, pinnedElsewhere []string
		for _, pin := range pins {
			sender := notifyfilter.Canonical(NormalizedAddress(pin.Address))
			if pin.Target == ImportantID {
				pinnedImportant = append(pinnedImportant, sender)
				continue
			}
			index := slices.IndexFunc(plan.Splits, func(split Split) bool { return split.ID == pin.Target })
			if index < 0 {
				continue
			}
			if plan.Splits[index].AlsoShowInImportant {
				pinnedImportant = append(pinnedImportant, sender)
			} else {
				pinnedElsewhere = append(pinnedElsewhere, sender)
			}
		}
		important = firstSet(pinnedImportant, SenderLimit)
		elsewhere = firstSet(pinnedElsewhere, SenderLimit)
	}
	record := notifyfilter.Record{Accounts: make(map[string]notifyfilter.Account, len(byAddress))}
	for address, policy := range byAddress {
		record.Accounts[address] = notifyfilter.Account{
			Policy: policy, ClaimingCategories: claiming, PinnedImportant: important, PinnedElsewhere: elsewhere,
		}
	}
	return record
}

func firstSet(values []string, limit int) map[string]struct{} {
	set := map[string]struct{}{}
	for index, value := range values {
		if index == limit {
			break
		}
		set[value] = struct{}{}
	}
	return set
}

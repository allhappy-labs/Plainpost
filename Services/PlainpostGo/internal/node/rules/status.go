package rules

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// RuleCounts is what the Node did with one rule, counted in messages (a message the
// rule both marked read and moved counts once).
type RuleCounts struct {
	RuleID string
	// Applied: messages the rule acted on. A message that had already left the Inbox,
	// or was gone, when its move ran is not counted.
	Applied   int
	Failed    int
	Skipped   int
	LastError string // the latest failure's code; "" without failures
	// NoJunkLogical: mailboxes where a Junk move was skipped and that still have no
	// Junk folder.
	NoJunkLogical []identity.LogicalMailboxID
}

type StatusStore interface {
	RuleActionCounts(ctx context.Context, account identity.AccountID, ruleIDs []string) ([]RuleCounts, error)
	MailboxIdentities(ctx context.Context, account identity.AccountID) ([]MailboxIdentity, error)
	// RuleStatusRecord is the rule's current mail_rule_status.v1 payload, if any.
	RuleStatusRecord(ctx context.Context, account identity.AccountID, ruleID string) ([]byte, bool, error)
}

type StatusWriter interface {
	PutStatus(ctx context.Context, account identity.AccountID, ruleID string, payload []byte) error
}

type StatusWriterFunc func(context.Context, identity.AccountID, string, []byte) error

func (f StatusWriterFunc) PutStatus(ctx context.Context, account identity.AccountID, ruleID string, payload []byte) error {
	return f(ctx, account, ruleID, payload)
}

type statusRecord struct {
	Kind                   string   `json:"kind"`
	RuleID                 string   `json:"ruleID"`
	Applied                int      `json:"applied"`
	Failed                 int      `json:"failed"`
	Skipped                int      `json:"skipped"`
	LastError              string   `json:"lastError"`
	NoJunkFolderAccountIDs []string `json:"noJunkFolderAccountIDs"`
	UpdatedAt              string   `json:"updatedAt"`
}

// sameResults reports whether two records say the same, whenever they were written.
func (s statusRecord) sameResults(other statusRecord) bool {
	s.UpdatedAt, other.UpdatedAt = "", ""
	return s.Kind == other.Kind && s.RuleID == other.RuleID && s.Applied == other.Applied && s.Failed == other.Failed &&
		s.Skipped == other.Skipped && s.LastError == other.LastError && slices.Equal(s.NoJunkFolderAccountIDs, other.NoJunkFolderAccountIDs)
}

// WriteStatus publishes each rule's results as a mail_rule_status.v1 user record,
// which devices pull and show in Rules & Labels. A rule whose results did not change
// since its last record is not written again, so a pass that only waited (a mailbox
// that is down) adds no revision for devices to pull.
func WriteStatus(ctx context.Context, account identity.AccountID, store StatusStore, writer StatusWriter, ruleIDs []string, now time.Time) error {
	if len(ruleIDs) == 0 {
		return nil
	}
	counts, err := store.RuleActionCounts(ctx, account, ruleIDs)
	if err != nil {
		return err
	}
	identities, err := store.MailboxIdentities(ctx, account)
	if err != nil {
		return err
	}
	accountIDs := map[identity.LogicalMailboxID]string{}
	for _, mailbox := range identities {
		accountIDs[mailbox.Logical] = StableAccountID(mailbox.ProviderIdentity)
	}
	for _, count := range counts {
		noJunk := []string{}
		for _, logical := range count.NoJunkLogical {
			if id := accountIDs[logical]; id != "" {
				noJunk = append(noJunk, id)
			}
		}
		slices.Sort(noJunk)
		record := statusRecord{
			Kind: StatusRecordKind, RuleID: count.RuleID, Applied: count.Applied, Failed: count.Failed,
			Skipped: count.Skipped, LastError: count.LastError, NoJunkFolderAccountIDs: slices.Compact(noJunk),
			UpdatedAt: now.UTC().Format(time.RFC3339),
		}
		current, found, err := store.RuleStatusRecord(ctx, account, count.RuleID)
		if err != nil {
			return err
		}
		var previous statusRecord
		if found && json.Unmarshal(current, &previous) == nil && previous.sameResults(record) {
			continue
		}
		payload, err := json.Marshal(record)
		if err != nil {
			return err
		}
		if err := writer.PutStatus(ctx, account, count.RuleID, payload); err != nil {
			return err
		}
	}
	return nil
}

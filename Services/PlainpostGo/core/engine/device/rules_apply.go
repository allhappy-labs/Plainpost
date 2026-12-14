package device

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/features"
	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Apply to Existing and Block's existing mail, run by the core (issue #82; core-account-registry design CR-9, CR-10):
// the port of MailRuleProcessor.applyExisting and of the app DB's run and Undo hold. The rule runs where the routing
// table says for existing mail (rules.Route, PassExistingMail): a device-routed account's matches are recorded here
// (rule actions and labels), a node-routed one's (with nodeAccounts) go to its Node as one mail_rule_apply.v1 request
// through the core's user-record outbox, held there until the Undo window ends. Protocol/mail-rules-v1 apply-v1 pins it.

// ApplyRequest is one ApplyRuleToExisting.
type ApplyRequest struct {
	// Rule is the rule as the host shows it: it must be the stored one (else ErrRuleChanged).
	Rule rules.Rule
	// NodeAccounts: Block's existing mail, which also moves the mail of accounts whose Node runs rules.
	NodeAccounts bool
	// AvailableAt is the Undo window's end (zero: none).
	AvailableAt time.Time
	Now         time.Time
	// Limit is how many device items run before ApplyRule returns (0: all); the rest wait for ResumeRuleRun.
	Limit int
}

// SkippedAccount is an account in the rule's scope whose existing mail nobody runs the rule on now (route none).
type SkippedAccount struct {
	AccountID string
	Reason    features.Reason
}

// ApplyOutcome is ApplyRule's answer.
type ApplyOutcome struct {
	RunID string
	// Existing: this rule revision's run was there (not cancelled); nothing new was written.
	Existing bool
	Skipped  []SkippedAccount
	// NodeRequest: the run's request for its Node is queued (held until AvailableAt).
	NodeRequest bool
	RunResult
}

// RunResult is what running a run's device items did.
type RunResult struct {
	Remaining  int
	AccountIDs []string
	Seq        int64
}

var (
	// ErrRuleChanged: the rule sent isn't the stored one (another device changed it, or it was deleted).
	ErrRuleChanged = errors.New("device: the rule changed since it was shown")
	// ErrDifferentNodes: the matches are on accounts of more than one Node (one request goes to one Node).
	ErrDifferentNodes = errors.New("device: these accounts are on different Nodes")
	// ErrNodeUnnamed: a node-routed account names no Node.
	ErrNodeUnnamed = errors.New("device: the account doesn't name its Node")
)

// ruleRunBatch is how many device items one transaction runs.
const ruleRunBatch = 100

// RuleRevision is a stored rule record's revision: its digest (the record changes with every edit, updatedAt with it).
func RuleRevision(record []byte) string {
	sum := sha256.Sum256(record)
	return hex.EncodeToString(sum[:16])
}

// ApplyRule starts (or finds) the rule revision's run and runs its device items (ApplyRequest.Limit of them).
func ApplyRule(ctx context.Context, db *sqlite.DB, request ApplyRequest) (ApplyOutcome, error) {
	stored, ok, err := db.StoredRuleRecord(ctx, request.Rule.ID)
	if err != nil {
		return ApplyOutcome{}, err
	}
	sent, err := rules.EncodeRecord(request.Rule)
	if err != nil || !ok || !bytes.Equal(stored, sent) {
		return ApplyOutcome{}, ErrRuleChanged
	}
	rule, err := rules.DecodeRecord(stored)
	if err != nil {
		return ApplyOutcome{}, ErrRuleChanged
	}
	revision := RuleRevision(stored)
	skipped, err := skippedAccounts(ctx, db, rule)
	if err != nil {
		return ApplyOutcome{}, err
	}
	preview, err := PreviewRule(ctx, db, rule, request.NodeAccounts)
	if err != nil {
		return ApplyOutcome{}, err
	}
	nodeAccounts := map[string]bool{}
	for _, id := range preview.NodeAccountIDs {
		nodeAccounts[id] = true
	}
	var device, node []RuleMatch
	for _, m := range preview.Matches {
		if nodeAccounts[m.AccountID] {
			node = append(node, m)
		} else {
			device = append(device, m)
		}
	}
	nodeID := ""
	for _, m := range node {
		source, err := db.AccountMailSourceOf(ctx, m.AccountID)
		if err != nil {
			return ApplyOutcome{}, err
		}
		if source.NodeID == nil || *source.NodeID == "" {
			return ApplyOutcome{}, ErrNodeUnnamed
		}
		switch {
		case nodeID == "":
			nodeID = *source.NodeID
		case nodeID != *source.NodeID:
			return ApplyOutcome{}, ErrDifferentNodes
		}
	}
	fences := map[string]int64{}
	for _, m := range device {
		if _, known := fences[m.AccountID]; known {
			continue
		}
		source, err := db.AccountMailSourceOf(ctx, m.AccountID)
		if err != nil {
			return ApplyOutcome{}, err
		}
		if source.Recorded {
			fences[m.AccountID] = source.Generation
		} else {
			fences[m.AccountID] = sqlite.NoSourceRow
		}
	}
	runID, err := newRuleRunID()
	if err != nil {
		return ApplyOutcome{}, err
	}
	start := sqlite.RuleRunStart{RunID: runID, RuleID: rule.ID, RuleRevision: revision, NodeAccounts: request.NodeAccounts,
		Now: seconds(request.Now), Fences: fences, LabelIDs: rule.LabelIDs}
	if !request.AvailableAt.IsZero() {
		start.AvailableAt = seconds(request.AvailableAt)
	}
	ordinal := int64(0)
	item := func(m RuleMatch, state string) sqlite.RuleRunItem {
		actions := make([]string, 0, len(m.Actions))
		for _, a := range m.Actions {
			actions = append(actions, string(a))
		}
		it := sqlite.RuleRunItem{Ordinal: ordinal, MessageID: m.MessageID, AccountID: m.AccountID, Actions: actions, State: state}
		ordinal++
		return it
	}
	for _, m := range device {
		start.Items = append(start.Items, item(m, "pending"))
	}
	for _, m := range node {
		start.Items = append(start.Items, item(m, "node"))
	}
	if nodeID != "" {
		start.NodeID = nodeID
		if start.Request, err = ApplyRequestPayload(runID, rule.ID, request.Now); err != nil {
			return ApplyOutcome{}, err
		}
	}
	id, existing, err := db.StartRuleRun(ctx, start)
	if err != nil {
		return ApplyOutcome{}, err
	}
	out := ApplyOutcome{RunID: id, Existing: existing, Skipped: skipped, NodeRequest: !existing && nodeID != ""}
	out.RunResult, err = RunRuleRun(ctx, db, id, request.Limit)
	return out, err
}

// ResumeRuleRun runs every device item a run still has (the writer's open, after a crash).
func ResumeRuleRun(ctx context.Context, db *sqlite.DB, runID string) (RunResult, error) {
	return RunRuleRun(ctx, db, runID, 0)
}

// RunRuleRun runs up to limit (0: all) of the run's pending device items, a batch per transaction.
func RunRuleRun(ctx context.Context, db *sqlite.DB, runID string, limit int) (RunResult, error) {
	run, err := db.ReadRuleRun(ctx, runID)
	if err != nil {
		return RunResult{}, err
	}
	junk := map[string]bool{}
	for account := range run.Fences {
		cached, err := db.CachedMailboxes(ctx, account)
		if err != nil {
			return RunResult{}, err
		}
		junk[account] = RolesFrom(cached).Junk != ""
	}
	var out RunResult
	accounts := map[string]bool{}
	left := limit
	for {
		batch := ruleRunBatch
		if limit > 0 {
			if left <= 0 {
				break
			}
			batch = min(batch, left)
		}
		result, err := db.RunRuleRunItems(ctx, runID, batch, junk)
		if err != nil {
			return out, err
		}
		for _, account := range result.AccountIDs {
			accounts[account] = true
		}
		if result.Seq > 0 {
			out.Seq = result.Seq
		}
		out.Remaining = result.Remaining
		left -= result.Ran
		if result.Ran == 0 || result.Remaining == 0 {
			break
		}
		if err := ctx.Err(); err != nil {
			return out, err
		}
	}
	for account := range accounts {
		out.AccountIDs = append(out.AccountIDs, account)
	}
	slices.Sort(out.AccountIDs)
	return out, nil
}

// ShowNodeRuleRuns: the Node took these runs' requests. Each run's Junk moves leave the Inbox here now, as an
// ordinary Node move does (showNodeMailRuleRun), to each account's single Junk folder as the device's roles read it.
// The answer is what changed: the accounts whose mail moved and the last change log entry.
func ShowNodeRuleRuns(ctx context.Context, db *sqlite.DB, runIDs []string, now time.Time) (RunResult, error) {
	var out RunResult
	moved := map[string]bool{}
	for _, runID := range runIDs {
		items, _, err := db.RuleRunItems(ctx, runID, []string{"node"})
		if err != nil {
			return out, err
		}
		folders := map[string]string{}
		for _, item := range items {
			if _, known := folders[item.AccountID]; known {
				continue
			}
			cached, err := db.CachedMailboxes(ctx, item.AccountID)
			if err != nil {
				return out, err
			}
			folders[item.AccountID] = RolesFrom(cached).Junk
		}
		for account, path := range folders {
			if path == "" {
				delete(folders, account)
			}
		}
		if len(folders) == 0 {
			continue
		}
		shown, seq, err := db.ShowNodeMailRuleRun(ctx, runID, folders, now)
		if err != nil {
			return out, err
		}
		if shown {
			out.Seq = seq
			for account := range folders {
				moved[account] = true
			}
		}
	}
	for account := range moved {
		out.AccountIDs = append(out.AccountIDs, account)
	}
	slices.Sort(out.AccountIDs)
	return out, nil
}

// ApplyRequestPayload is the run's mail_rule_apply.v1 record (Swift's MailRuleApplyRecordV1.encode: sorted keys,
// requestedAt a whole-second UTC timestamp).
func ApplyRequestPayload(runID, ruleID string, requestedAt time.Time) ([]byte, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(map[string]string{"kind": rules.ApplyRecordKind, "runID": runID, "ruleID": ruleID,
		"requestedAt": requestedAt.UTC().Truncate(time.Second).Format("2006-01-02T15:04:05Z")}); err != nil {
		return nil, err
	}
	return bytes.TrimRight(out.Bytes(), "\n"), nil
}

// skippedAccounts are the accounts in the rule's scope whose existing mail nobody runs it on now (route none).
func skippedAccounts(ctx context.Context, db *sqlite.DB, rule rules.Rule) ([]SkippedAccount, error) {
	ids, err := db.SourceAccountIDs(ctx)
	if err != nil {
		return nil, err
	}
	out := []SkippedAccount{}
	for _, id := range ids {
		if !rules.ScopeIncludes(rule, id) {
			continue
		}
		routing, _ := db.MailRuleRoute(ctx, id, rules.PassExistingMail)
		if routing.Route == rules.RouteNone {
			out = append(out, SkippedAccount{AccountID: id, Reason: routing.Reason})
		}
	}
	return out, nil
}

// newRuleRunID is "rule_run_" and a lowercase UUID v4 (createMailRuleRun's run IDs).
func newRuleRunID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return "rule_run_" + h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32], nil
}

func seconds(t time.Time) float64 {
	if t.IsZero() {
		t = time.Now()
	}
	return float64(t.UnixNano()) / 1e9
}

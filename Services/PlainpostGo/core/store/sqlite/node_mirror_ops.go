package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"
)

// The Node mirror's page commit (phase 6, decision 20; P6-m). core/nodeclient/mirror commits each delta or snapshot
// page as one FamilyMirror op list in one transaction, with per-message error isolation: a message op that is
// refused for that message alone (its identity, its payload) is left out and reported in its outcome, and the rest
// of the page commits. The list's mirror commits share one rethread step (node_mirror_incoming.go), so a chain linked
// only by In-Reply-To rethreads once per page, not once per message.
//
// The new-mail candidates the page's commits return become one ChangeMirroredNewMail entry written in the same
// transaction (decision 20: the core change replaces Swift's per-message recordMirroredNewMailCandidate): its ids
// are the candidates' message IDs inside the alert window at the page's now.

// ChangeMirroredNewMail is a mirror page's fresh Inbox arrivals inside the alert window (ids are message IDs): the
// Node twin of the sync engine's store.ChangeNewMail, which the app replays into its local new-mail alerts (P6-h0).
// The arrival is the INBOX membership's internal_date, which the commit wrote.
const ChangeMirroredNewMail = "mirroredNewMail"

// DefaultMirrorAlertWindow is the new-mail alert window (Swift's newMailNotificationWindow, the device sync
// engine's DefaultAlertWindow).
const DefaultMirrorAlertWindow = 15 * time.Minute

// MirrorOp encodes op (one of this file family's *Op structs) as a FamilyMirror op of kind.
func MirrorOp(kind string, op any) (json.RawMessage, error) {
	encoded, err := json.Marshal(op)
	if err != nil {
		return nil, err
	}
	if !bytes.HasPrefix(encoded, []byte("{")) {
		return nil, fmt.Errorf("core store: op %s isn't an object", kind)
	}
	kindJSON, _ := json.Marshal(kind)
	out := append([]byte(`{"kind":`), kindJSON...)
	if !bytes.Equal(encoded, []byte("{}")) {
		out = append(out, ',')
		out = append(out, encoded[1:]...)
	} else {
		out = append(out, '}')
	}
	return out, nil
}

// OpOutcome is one op of a page: its result, or the per-message refusal that left it out of the commit.
type OpOutcome struct {
	Result json.RawMessage
	Err    error
}

// MirrorPageOptions configures ApplyMirrorPage.
type MirrorPageOptions struct {
	// Now is the page's clock (nil: time.Now).
	Now func() time.Time
	// AlertWindow is how recent a candidate's arrival must be to log it under ChangeMirroredNewMail (0:
	// DefaultMirrorAlertWindow).
	AlertWindow time.Duration
	// RebaseUnreadCountsOf names an account whose stored Node counts take the page's change on the device into their
	// local baselines, in the page's transaction (an older page: its mail was in the Node's counts already, so the
	// counts it shows don't move, and a count refresh sees the page wholly before or after it).
	RebaseUnreadCountsOf string
}

// isolatedMirrorKinds are the per-message ops whose own refusal leaves only that op out of a page.
var isolatedMirrorKinds = map[string]bool{
	"CommitMirroredMessage":   true,
	"SyncMirroredMemberships": true,
	"CompleteMirrorHydration": true,
	"FailMirrorHydration":     true,
}

// isolatedMirrorFailure reports whether err refuses one message only: a key held by another message, a payload the
// store won't take, or an op it can't decode. mirrorScopeChanged (the account flipped), a cursor conflict and storage
// errors stop the page.
func isolatedMirrorFailure(err error) bool {
	var invalid *InvalidOpError
	if errors.As(err, &invalid) {
		return true
	}
	reason, ok := AsRefusal(err)
	return ok && (reason == RefusalMessageIdentityMismatch || reason == RefusalInvalidMirrorPayload)
}

// ApplyMirrorPage runs a mirror page's ops in one write transaction (decision 20). An op of a per-message kind that
// fails with a per-message refusal is left out and its outcome carries the error; every other op commits. Any
// other failure rolls the whole page back and is returned. The transaction is run again without each op left out
// (at most once per op), so the ops that commit see exactly the state they would have without it.
func (d *DB) ApplyMirrorPage(ctx context.Context, list []json.RawMessage, options MirrorPageOptions) ([]OpOutcome, error) {
	now := options.Now
	if now == nil {
		now = time.Now
	}
	window := options.AlertWindow
	if window <= 0 {
		window = DefaultMirrorAlertWindow
	}
	steps, err := parseOps(FamilyMirror, list)
	if err != nil {
		return nil, err
	}
	outcomes := make([]OpOutcome, len(steps))
	skip := map[int]bool{}
	for {
		var failed int
		var failure error
		var results []json.RawMessage
		err := d.Update(ctx, func(tx *sql.Tx) error {
			o := &OpTx{Ctx: ctx, Tx: tx, Now: now}
			var baseline NodeMirrorUnreadBaseline
			if options.RebaseUnreadCountsOf != "" {
				var err error
				if baseline, err = nodeMirrorUnreadBaseline(o, options.RebaseUnreadCountsOf); err != nil {
					return err
				}
			}
			var runErr error
			results, failed, runErr = runOps(o, steps, skip)
			if runErr != nil {
				if failed >= 0 && isolatedMirrorKinds[steps[failed].kind] && isolatedMirrorFailure(runErr) {
					failure = runErr
				}
				return runErr
			}
			if options.RebaseUnreadCountsOf != "" {
				if err := rebaseNodeMirrorUnreadCounts(o, options.RebaseUnreadCountsOf, baseline); err != nil {
					return err
				}
			}
			if err := logMirroredNewMail(o, results, steps, window); err != nil {
				return err
			}
			return o.flush()
		})
		if failure != nil {
			skip[failed] = true
			outcomes[failed] = OpOutcome{Err: failure}
			continue
		}
		if err != nil {
			return nil, err
		}
		for index, result := range results {
			if !skip[index] {
				outcomes[index] = OpOutcome{Result: result}
			}
		}
		return outcomes, nil
	}
}

// logMirroredNewMail logs the page's new-mail candidates inside the alert window at the page's now (Swift's
// insertMacNewMailEvent guard: now ≥ arrival and now − arrival ≤ window).
func logMirroredNewMail(o *OpTx, results []json.RawMessage, steps []opStep, window time.Duration) error {
	now := o.Seconds()
	var ids []string
	for index, raw := range results {
		if raw == nil || steps[index].kind != "CommitMirroredMessage" {
			continue
		}
		var result CommitMirroredMessageResult
		if err := json.Unmarshal(raw, &result); err != nil {
			return err
		}
		candidate := result.NewMailCandidate
		if candidate == nil || now < candidate.ProviderArrivalAt || now-candidate.ProviderArrivalAt > window.Seconds() {
			continue
		}
		ids = append(ids, candidate.MessageID)
	}
	if len(ids) == 0 {
		return nil
	}
	sort.Strings(ids)
	o.Changed(ChangeMirroredNewMail, ids...)
	return nil
}

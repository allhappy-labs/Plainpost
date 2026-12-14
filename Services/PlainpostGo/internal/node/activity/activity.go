// Package activity is the Sync Node's activity log (team-foundations design §2.7, §4.1;
// #24): every mutation it accepts, and every change its own rules and jobs make, lands
// in one append-only, tenant-scoped log (node_activity, migration 0124) as activity.v1
// entries. The wire shape and the actor rules are protocol/activity's; this package
// holds what the Node adds: an entry before the log numbers it (Record), the Log seam,
// how a provider outcome reads as a result, and the retention window.
package activity

import (
	"context"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	wire "github.com/allhappy-labs/plainpost/services/protocol/activity"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Retention is how long an entry is kept: a rolling 400 days, erased with the tenant
// (owner decision Q3 a).
const Retention = 400 * 24 * time.Hour

// Record is an entry before the log gives it its sequence number.
type Record struct {
	At          time.Time
	Actor       wire.Actor
	Action      string
	Target      wire.Target
	Result      wire.Result
	OperationID string
}

// Entry is the record as the entry numbered seq.
func (record Record) Entry(seq uint64) wire.Entry {
	return wire.Entry{Seq: seq, At: record.At, Actor: record.Actor, Action: record.Action, Target: record.Target, Result: record.Result, OperationID: record.OperationID}
}

// Validate checks the record against activity.v1's rules.
func (record Record) Validate() error { return record.Entry(1).Validate() }

// Log appends to an account's activity log. Appending a record whose (operation,
// action, target) is already there is a no-op, so a caller may append again after
// any failure or replay.
type Log interface {
	AppendActivity(context.Context, identity.AccountID, []Record) error
}

// ResultOf is how a provider outcome reads in the log; false for a state that is not
// an end (a run still pending answers nothing).
func ResultOf(state provider.OperationState) (wire.Result, bool) {
	switch state {
	case provider.OutcomeApplied:
		return wire.ResultApplied, true
	case provider.OutcomeRejected:
		return wire.ResultRejected, true
	case provider.OutcomeConflicted:
		return wire.ResultConflicted, true
	case provider.OutcomeDeliveryUncertain:
		return wire.ResultUncertain, true
	default:
		return "", false
	}
}

// RuleActor is the actor of a rule the Node ran: principal node, naming creator, the
// person who made the rule (design §2.7). runID names the rule's run when it has one.
func RuleActor(node identity.DeviceID, creator [16]byte, runID string) (wire.Actor, error) {
	return wire.NodeActor(node, creator, wire.OriginRule, runID, "rule")
}

// ScheduleActor is the actor of a job the Node fired (a scheduled send, a snooze's
// return): principal node, naming creator, the person who scheduled it.
func ScheduleActor(node identity.DeviceID, creator [16]byte) (wire.Actor, error) {
	return wire.NodeActor(node, creator, wire.OriginSchedule, "", "")
}

// Second is t as the log keeps it: UTC, whole seconds.
func Second(t time.Time) time.Time { return t.UTC().Truncate(time.Second) }

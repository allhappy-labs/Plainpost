package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// Node mail mode's store commands (phase 4 plan, decision 16; P4-e2). The write methods Swift's Node mail mode
// (NodeMailMirror, MailIntentRouter, NodePendingSwitch, DeviceNodeMailBridge, …) calls on SQLiteMailStore for
// the moved tables are ports here, one op each, with the Swift SQL's semantics. The Node mirror logic stays in
// Swift until phase 6: these are its storage verbs.
//
// An op is a JSON object whose "kind" names it; its other members are the op's arguments. Each op family
// (ApplyMirrorBatch, JournalIntent, QueuedChange in core-api-v1) runs a list of ops in one write transaction,
// in order, all or nothing: the first op that fails rolls the whole list back. Swift sends one op per call,
// so each Swift method keeps its own transaction. Each op appends the core_changes entries of what it changed
// (decision 10) in that transaction.
//
// Op shapes are the schema's: core/ffi marshals the generated api op to JSON and the op decodes it strictly
// (an unknown member is an error), so a schema/store mismatch fails a test, not silently.

// OpFamily is a group of ops one request kind carries.
type OpFamily string

const (
	FamilyMirror  OpFamily = "mirror"  // ApplyMirrorBatch: the Node mirror, its unread counts, bulk hiding
	FamilyJournal OpFamily = "journal" // JournalIntent: the mail intent journal, Node send intents, mail sources
	FamilyQueued  OpFamily = "queued"  // QueuedChange: queued and confirmed mail changes
	// FamilyDirect: a pure Direct account's journal and undo ops (client-runtime slice A2, node_journal_direct.go).
	// Only the core's router applies them, in process; no host request carries them.
	FamilyDirect OpFamily = "direct"
	// FamilyBulk: a Node account's bulk intents (#46, node_bulk_intents.go). Only the core's router applies them, in
	// process; no host request carries them.
	FamilyBulk OpFamily = "bulk"
)

// Change kinds the Node ops log (decision 10). They are MailStoreChangeSignal's scopes, so the Swift replay of
// ChangesSince posts the same signal Swift's store posts; ids name what changed (message IDs for mailbox,
// account IDs for accounts).
const (
	ChangeMailbox    = "mailbox"
	ChangeAccounts   = "accounts"
	ChangeOperations = "operations"
)

// Refusal is one of Swift's NodeMailModeStoreError cases: a refused write, not a failure. core/ffi answers it
// with the error code store_refused and the reason in storeRefusal.
type Refusal string

const (
	RefusalSchemaUnavailable       Refusal = "schemaUnavailable"
	RefusalGenerationConflict      Refusal = "generationConflict"
	RefusalMessageIdentityMismatch Refusal = "messageIdentityMismatch"
	RefusalMailIntentNotFound      Refusal = "mailIntentNotFound"
	RefusalInvalidMailIntent       Refusal = "invalidMailIntent"
	RefusalMirrorScopeChanged      Refusal = "mirrorScopeChanged"
	RefusalInvalidMirrorPayload    Refusal = "invalidMirrorPayload"
	RefusalDirectSendUnresolved    Refusal = "directSendUnresolved"
	RefusalNodeSendUnresolved      Refusal = "nodeSendUnresolved"
	RefusalOperationUnresolved     Refusal = "operationUnresolved"
	RefusalAccountExists           Refusal = "accountExists"
)

// RefusalError is a refused op.
type RefusalError struct {
	Reason Refusal
	Detail string // for logs; may be empty
}

func (e *RefusalError) Error() string {
	if e.Detail == "" {
		return "core store refused: " + string(e.Reason)
	}
	return fmt.Sprintf("core store refused: %s (%s)", e.Reason, e.Detail)
}

// Refuse is a RefusalError with an optional detail.
func Refuse(reason Refusal, detail ...any) error {
	return &RefusalError{Reason: reason, Detail: fmt.Sprint(detail...)}
}

// AsRefusal is err's refusal reason, if it is one.
func AsRefusal(err error) (Refusal, bool) {
	var refusal *RefusalError
	if errors.As(err, &refusal) {
		return refusal.Reason, true
	}
	return "", false
}

// InvalidOpError is an op this store can't decode or doesn't know: core/ffi answers invalid_request.
type InvalidOpError struct{ Message string }

func (e *InvalidOpError) Error() string { return "core store op: " + e.Message }

// OpTx is what an op runs in: its write transaction, the change log, and the clock.
type OpTx struct {
	Ctx context.Context
	Tx  *sql.Tx
	Now func() time.Time

	changes map[string]map[string]struct{}
	order   []string
	search  *deferredSearch // a mirror commit's deferred search writes (node_types.go)
	threads *mirrorThreads  // the op list's mirror commits waiting for their rethread step (node_mirror_incoming.go)
	passed  map[string]bool // the accounts whose existing-rows thread pass this op list checked (ensureThreadPass)

	sourceChanges []store.SourceChange // the op list's source writes, one sourceChanged entry each (source_fence.go)
}

// Changed records ids under kind; the entries are appended to core_changes, one per kind, when the op list
// commits (in the same transaction).
func (o *OpTx) Changed(kind string, ids ...string) {
	if o.changes == nil {
		o.changes = map[string]map[string]struct{}{}
	}
	set, ok := o.changes[kind]
	if !ok {
		set = map[string]struct{}{}
		o.changes[kind] = set
		o.order = append(o.order, kind)
	}
	for _, id := range ids {
		set[id] = struct{}{}
	}
}

// Seconds is the op's now as Swift's timeIntervalSince1970.
func (o *OpTx) Seconds() float64 { return TimeSeconds(o.Now()) }

// TimeSeconds is t as Swift's timeIntervalSince1970.
func TimeSeconds(t time.Time) float64 { return float64(t.UnixNano()) / 1e9 }

// Exec runs one statement in the op's transaction.
func (o *OpTx) Exec(query string, args ...any) (sql.Result, error) {
	return o.Tx.ExecContext(o.Ctx, query, args...)
}

// Query runs one query in the op's transaction.
func (o *OpTx) Query(query string, args ...any) (*sql.Rows, error) {
	return o.Tx.QueryContext(o.Ctx, query, args...)
}

// QueryRow runs one single-row query in the op's transaction.
func (o *OpTx) QueryRow(query string, args ...any) *sql.Row {
	return o.Tx.QueryRowContext(o.Ctx, query, args...)
}

func (o *OpTx) flush() error {
	for _, kind := range o.order {
		ids := make([]string, 0, len(o.changes[kind]))
		for id := range o.changes[kind] {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		if _, err := AppendChange(o.Ctx, o.Tx, kind, ids); err != nil {
			return err
		}
	}
	// The source writes after their accounts change (P6-e).
	return o.appendSourceChanges()
}

// OpFunc runs one op: raw is the op's JSON (with its kind), the result is marshalled as the op's result.
type OpFunc func(o *OpTx, raw json.RawMessage) (any, error)

var (
	opsMu sync.RWMutex
	ops   = map[OpFamily]map[string]OpFunc{}
)

// RegisterOp adds an op kind to a family (from an init function). Registering a kind twice panics.
func RegisterOp(family OpFamily, kind string, fn OpFunc) {
	opsMu.Lock()
	defer opsMu.Unlock()
	if ops[family] == nil {
		ops[family] = map[string]OpFunc{}
	}
	if _, dup := ops[family][kind]; dup {
		panic(fmt.Sprintf("core store: op %s/%s registered twice", family, kind))
	}
	ops[family][kind] = fn
}

// Op is a typed op: Decode decodes raw into In strictly, and the function's result is the op's.
func Op[In any](fn func(o *OpTx, in In) (any, error)) OpFunc {
	return func(o *OpTx, raw json.RawMessage) (any, error) {
		var in In
		if err := DecodeStrict(raw, &in); err != nil {
			return nil, &InvalidOpError{Message: err.Error()}
		}
		return fn(o, in)
	}
}

// DecodeStrict decodes JSON, rejecting unknown members. A "kind" member is allowed: it's the op's tag.
func DecodeStrict(raw []byte, into any) error {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return err
	}
	if _, ok := probe["kind"]; ok {
		delete(probe, "kind")
		stripped, err := json.Marshal(probe)
		if err != nil {
			return err
		}
		raw = stripped
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(into)
}

// OpKinds are a family's registered kinds, sorted (tests).
func OpKinds(family OpFamily) []string {
	opsMu.RLock()
	defer opsMu.RUnlock()
	kinds := make([]string, 0, len(ops[family]))
	for kind := range ops[family] {
		kinds = append(kinds, kind)
	}
	sort.Strings(kinds)
	return kinds
}

// ApplyOps runs ops of family in one write transaction, in order, and returns each op's result as JSON. The
// first op that fails rolls back all of them and its error is returned (a *RefusalError, an *InvalidOpError, or
// a storage error). now is the clock (nil: time.Now).
func (d *DB) ApplyOps(ctx context.Context, family OpFamily, list []json.RawMessage, now func() time.Time) ([]json.RawMessage, error) {
	if now == nil {
		now = time.Now
	}
	steps, err := parseOps(family, list)
	if err != nil {
		return nil, err
	}
	// An account added again starts empty: its pending purge ends first (account_purge.go).
	if err := d.finishPurgesBeforeSourceWrites(ctx, family, steps, now); err != nil {
		return nil, err
	}
	var results []json.RawMessage
	update := d.Update
	if durableOps(steps) {
		update = d.durableUpdate
	}
	err = update(ctx, func(tx *sql.Tx) error {
		o := &OpTx{Ctx: ctx, Tx: tx, Now: now}
		var runErr error
		results, _, runErr = runOps(o, steps, nil)
		if runErr != nil {
			return runErr
		}
		return o.flush()
	})
	if err != nil {
		return nil, err
	}
	if vacuumOps(steps) {
		// A purge hid the account's mail in that transaction; its batches remove it now, each in its own.
		if err := d.completePurges(ctx, steps, results, now); err != nil {
			return nil, err
		}
		// A purge frees the account's pages: return a bounded batch of them to the OS now (maintenance.go).
		_, _ = d.incrementalVacuum(ctx, vacuumStepsPerPass)
	}
	return results, nil
}

// vacuumOps reports an op list holding a PurgeAccountMail.
func vacuumOps(steps []opStep) bool {
	for _, s := range steps {
		if s.kind == "PurgeAccountMail" {
			return true
		}
	}
	return false
}

// durableOpKinds are the ops whose commit must be durable before the caller acts outside this file (STO-4):
// ReserveNodeSend comes before a signed Node send leaves the process.
var durableOpKinds = map[string]bool{"ReserveNodeSend": true}

// durableOps reports an op list holding such an op: it commits with synchronous=FULL (durableUpdate).
func durableOps(steps []opStep) bool {
	for _, s := range steps {
		if durableOpKinds[s.kind] {
			return true
		}
	}
	return false
}

// opStep is one decoded op of a list.
type opStep struct {
	fn   OpFunc
	raw  json.RawMessage
	kind string
}

// parseOps finds each op's function in family.
func parseOps(family OpFamily, list []json.RawMessage) ([]opStep, error) {
	opsMu.RLock()
	registered := ops[family]
	opsMu.RUnlock()
	steps := make([]opStep, 0, len(list))
	for index, raw := range list {
		var head struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal(raw, &head); err != nil {
			return nil, &InvalidOpError{Message: fmt.Sprintf("op %d: %v", index, err)}
		}
		fn := registered[head.Kind]
		if fn == nil {
			return nil, &InvalidOpError{Message: fmt.Sprintf("op %d: %s has no op %q", index, family, head.Kind)}
		}
		steps = append(steps, opStep{fn: fn, raw: raw, kind: head.Kind})
	}
	return steps, nil
}

// runOps runs steps in o, in order, leaving out the indexes in skip (their results are nil), and returns each
// op's result as JSON. On a failure it returns the failing op's index and its error; the caller rolls back.
func runOps(o *OpTx, steps []opStep, skip map[int]bool) ([]json.RawMessage, int, error) {
	results := make([]json.RawMessage, len(steps))
	for index, s := range steps {
		if skip[index] {
			continue
		}
		// The mirror commits of a run defer their rethread step to its end (one step per run, not per message);
		// any other op runs after it, so it reads and writes thread IDs, thread rows and drafts as they would be
		// had each commit threaded itself.
		if !defersMirrorThreads(s.kind) {
			if err := o.flushMirrorThreads(); err != nil {
				return nil, -1, err
			}
		}
		result, err := s.fn(o, s.raw)
		if err != nil {
			return nil, index, err
		}
		encoded, err := json.Marshal(result)
		if err != nil {
			return nil, -1, fmt.Errorf("core store: op %d result: %w", index, err)
		}
		results[index] = encoded
	}
	if err := o.flushMirrorThreads(); err != nil {
		return nil, -1, err
	}
	return results, -1, nil
}

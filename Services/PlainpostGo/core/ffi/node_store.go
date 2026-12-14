package ffi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Node mail mode's store commands (phase 4 plan, decision 16; P4-e2): ApplyMirrorBatch, JournalIntent and
// QueuedChange run their ops (core/store/sqlite, node_*.go) in one write transaction of the core's store. They
// are local writes with no network, so they're `call`-able (and submit-able); only the writer takes them, a
// reader answers forbidden. A refused op answers store_refused with the reason in storeRefusal (Swift's
// NodeMailModeStoreError), an op the store can't read answers invalid_request.
//
// P6-f (phase 6 plan, decision 6): the three kinds are DEBUG-only (Config.debugHooks), kept for DEBUG seeding and
// tests. Release hosts send the few ops they still write through AccountStoreWrite, HostMirrorWrite and
// HostQueuedWrite (submit_host_store.go), which run here with the same rules.

// nodeStore is the writer's store, the one the device sync engine writes (opened at open; P4-c).
func (c *core) nodeStore(context.Context) (*sqlite.DB, error) {
	if c.sync.store == nil {
		return nil, errors.New("the core's store isn't open")
	}
	return c.sync.store, nil
}

// closeNodeStore closes the core's Node lanes (P6-t, node_lane.go); the store itself closes with the sync
// engine (closeStore). Close calls it after every submit has answered, so no lane request is in flight.
func (c *core) closeNodeStore() {
	c.closeNodeLanes()
	debugNodeRoutes.Delete(c)
	closeNodeSearch(c)
	closeOlderMail(c)
}

func init() {
	registerSubmit(submitSpec{Kind: api.ApplyMirrorBatchKind, Has: func(r api.Request) bool { return r.ApplyMirrorBatch != nil },
		DebugOnly: true, // P6-f: release hosts use the HostMirrorWrite kind (submit_host_store.go)
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			return c.dispatchNodeStore(ctx, request)
		},
	})
	registerSubmit(submitSpec{Kind: api.JournalIntentKind, Has: func(r api.Request) bool { return r.JournalIntent != nil },
		DebugOnly: true, // P6-f: release hosts use the AccountStoreWrite kind (submit_host_store.go)
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			return c.dispatchNodeStore(ctx, request)
		},
	})
	registerSubmit(submitSpec{Kind: api.QueuedChangeKind, Has: func(r api.Request) bool { return r.QueuedChange != nil },
		DebugOnly: true, // P6-f: release hosts use the HostQueuedWrite kind (submit_host_store.go)
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			return c.dispatchNodeStore(ctx, request)
		},
	})
}

// dispatchNodeStore answers a registered Node store request.
func (c *core) dispatchNodeStore(ctx context.Context, request api.Request) api.ResponseEnvelope {
	var family sqlite.OpFamily
	var ops []json.Marshaler
	var journalOps []api.JournalOp
	switch {
	case request.ApplyMirrorBatch != nil:
		family = sqlite.FamilyMirror
		for _, op := range request.ApplyMirrorBatch.Ops {
			ops = append(ops, op)
		}
	case request.JournalIntent != nil:
		family = sqlite.FamilyJournal
		journalOps = request.JournalIntent.Ops
		for _, op := range journalOps {
			ops = append(ops, op)
		}
	case request.QueuedChange != nil:
		family = sqlite.FamilyQueued
		for _, op := range request.QueuedChange.Ops {
			ops = append(ops, op)
		}
	default:
		return errorResponse(api.CoreErrorCodeInvalidRequest, "the request names no kind this core handles")
	}
	return c.applyNodeStore(ctx, family, ops, journalOps)
}

// applyNodeStore runs one Node store op list in a write transaction of the writer's store and answers the
// family's result. journalOps are the journal family's ops (their side effects follow the write).
func (c *core) applyNodeStore(ctx context.Context, family sqlite.OpFamily, ops []json.Marshaler, journalOps []api.JournalOp) api.ResponseEnvelope {
	if c.config.Role != api.CoreRoleWriter {
		return errorResponse(api.CoreErrorCodeForbidden, "Node store writes need the writer core")
	}
	if len(ops) == 0 || len(ops) > api.ApplyMirrorBatchOpsMaxItems {
		return errorResponse(api.CoreErrorCodeInvalidRequest, fmt.Sprintf("a Node store request takes 1…%d ops, got %d", api.ApplyMirrorBatchOpsMaxItems, len(ops)))
	}
	if ctx == nil {
		ctx = c.ctx
	}
	raws := make([]json.RawMessage, 0, len(ops))
	for _, op := range ops {
		raw, err := op.MarshalJSON()
		if err != nil {
			return errorResponse(api.CoreErrorCodeInvalidRequest, err.Error())
		}
		raws = append(raws, raw)
	}
	defer c.useStore()()
	db, err := c.nodeStore(ctx)
	if err != nil {
		return errorResponse(api.CoreErrorCodeInternal, "opening the core store: "+err.Error())
	}
	results, err := db.ApplyOps(ctx, family, raws, nil)
	if err != nil {
		return nodeStoreError(err)
	}
	switch family {
	case sqlite.FamilyMirror:
		out := api.MirrorBatchResult{Results: make([]api.MirrorOpResult, len(results))}
		if err := decodeResults(results, out.Results); err != nil {
			return errorResponse(api.CoreErrorCodeInternal, err.Error())
		}
		return okResponse(api.Result{MirrorBatchResult: &out})
	case sqlite.FamilyJournal:
		for _, op := range journalOps {
			if op.SaveSyncPreferences != nil {
				// Real-time monitoring may have changed: the IDLE watches follow it (P4-f2).
				c.watchAccounts() // the store is held (useStore above)
				// Keep on this device may have grown: a Node account's mirror fetches the older mail now (#105), not
				// at its next tick. The loop reads the window from the store on its pass.
				c.wakeNodeMirror(false)
				break
			}
		}
		c.announceSourceWrites(ctx, db, journalOps, results)
		out := api.JournalIntentResult{Results: make([]api.JournalOpResult, len(results))}
		if err := decodeResults(results, out.Results); err != nil {
			return errorResponse(api.CoreErrorCodeInternal, err.Error())
		}
		// P7-i1/P7-u3: account deletion's purge (deletion only: the apps then call RemoveAccount without deleteSecrets)
		// erases the account's whole calendar, in both groups: what it keeps of the account's messages (their leaves are
		// mail content), its connections, events and operations (a Node-backed account's pending intents move to their
		// heir), and its CalDAV passwords after the commit. The purge recorded the obligation in its own transaction, so a
		// failed erase is retried at the next writer start. The purge's answer never depends on it.
		for index, op := range journalOps {
			if op.PurgeAccountMail == nil || index >= len(out.Results) || out.Results[index].PurgeAccountMailResult == nil {
				continue
			}
			c.directCalendarEraseAccount(ctx, db, op.PurgeAccountMail.AccountID)
		}
		return okResponse(api.Result{JournalIntentResult: &out})
	default:
		out := api.QueuedChangeResult{Results: make([]api.QueuedOpResult, len(results))}
		if err := decodeResults(results, out.Results); err != nil {
			return errorResponse(api.CoreErrorCodeInternal, err.Error())
		}
		return okResponse(api.Result{QueuedChangeResult: &out})
	}
}

// decodeResults decodes each op's result JSON into its schema type (strictly: a store result the schema
// doesn't describe is a core bug, answered internal).
func decodeResults[T any](raws []json.RawMessage, into []T) error {
	for index, raw := range raws {
		if err := json.Unmarshal(raw, &into[index]); err != nil {
			return fmt.Errorf("core store op %d result doesn't match core-api-v1: %w", index, err)
		}
	}
	return nil
}

func nodeStoreError(err error) api.ResponseEnvelope {
	if reason, ok := sqlite.AsRefusal(err); ok {
		refusal := api.StoreRefusal(reason)
		response := errorResponse(api.CoreErrorCodeStoreRefused, err.Error())
		response.Error.StoreRefusal = &refusal
		return response
	}
	var invalid *sqlite.InvalidOpError
	if errors.As(err, &invalid) {
		return errorResponse(api.CoreErrorCodeInvalidRequest, err.Error())
	}
	if errors.Is(err, context.Canceled) {
		return errorResponse(api.CoreErrorCodeClosed, "the core closed during the write")
	}
	return errorResponse(api.CoreErrorCodeInternal, err.Error())
}

// announceSourceWrites wakes the hosts' change replay after a journal list that may have written an account's
// source (P6-e): the write logged sourceChanged, and the replay ends the account's Direct work when it left direct
// sync, without waiting for the next sync's MailboxChanged. One event per account, at the log's last seq.
// results are the ops' results, in order: AdoptImplicitDirectSources names the accounts it wrote there.
func (c *core) announceSourceWrites(ctx context.Context, db *sqlite.DB, ops []api.JournalOp, results []json.RawMessage) {
	var accounts []string
	for index, op := range ops {
		switch {
		case op.ReplaceMailSource != nil:
			accounts = append(accounts, op.ReplaceMailSource.Source.AccountID)
		case op.ReleaseNodeBackedAccountToDirect != nil:
			accounts = append(accounts, op.ReleaseNodeBackedAccountToDirect.Source.AccountID)
		case op.CreateNodeBackedAccount != nil:
			accounts = append(accounts, op.CreateNodeBackedAccount.AccountID)
		case op.CacheAccountSetup != nil && op.CacheAccountSetup.DirectSource:
			accounts = append(accounts, op.CacheAccountSetup.AccountID)
		case op.AdoptImplicitDirectSources != nil && index < len(results):
			// Only the adopted accounts' sources changed: the others' were already stored.
			var adopted api.AdoptImplicitDirectSourcesResult
			if json.Unmarshal(results[index], &adopted) == nil {
				accounts = append(accounts, adopted.AdoptedAccountIDs...)
			}
		}
	}
	if len(accounts) == 0 {
		return
	}
	seq, err := db.LastChangeSeq(ctx)
	if err != nil || seq == 0 {
		return
	}
	for _, account := range accounts {
		c.emitMailboxChanged(account, "", seq)
	}
}

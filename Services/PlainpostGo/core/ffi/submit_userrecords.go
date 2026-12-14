package ffi

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/userrecords"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/allhappy-labs/plainpost/services/core/policy/triage"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The user-record sync's writes (P6-u1; phase 6 plan, decision 14): the host's kinds (SetUserRecordKinds), their local
// changes (PutUserRecord, DeleteUserRecord) and inbox acknowledgements (AckUserRecords), all local writes (call or
// submit, writer only); and UserRecordSync, one pass of core/nodeclient/userrecords' engine against a Node through
// the core's lane (submit only, writer only). Each Node client's tick drives its own Node's pass (#76: user records per
// membership; submit_node_client.go).

func init() {
	registerSubmit(submitSpec{Kind: api.SetUserRecordKindsKind, Has: func(r api.Request) bool { return r.SetUserRecordKinds != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, _ bool) api.ResponseEnvelope {
			return c.withDefinitionStore(ctx, api.SetUserRecordKindsKind, func(ctx context.Context, db *sqlite.DB) api.ResponseEnvelope {
				return c.setUserRecordKinds(ctx, db, *request.SetUserRecordKinds)
			})
		},
	})
	registerSubmit(submitSpec{Kind: api.PutUserRecordKind, Has: func(r api.Request) bool { return r.PutUserRecord != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, _ bool) api.ResponseEnvelope {
			return c.withDefinitionStore(ctx, api.PutUserRecordKind, func(ctx context.Context, db *sqlite.DB) api.ResponseEnvelope {
				p := request.PutUserRecord
				payload := []byte(p.PayloadJSON)
				if len(payload) < 2 || len(payload) > wire.MaxUserRecordPayloadBytes {
					return errorResponse(api.CoreErrorCodeInvalidRequest, "payloadJSON must be 2 bytes to 64 KiB")
				}
				if response := c.queueHostUserRecord(ctx, db, p.RecordKind, p.RecordID, p.OperationID, payload, p.AccountID); response != nil {
					return *response
				}
				return okResponse(api.Result{PutUserRecordResult: &api.PutUserRecordResult{}})
			})
		},
	})
	registerSubmit(submitSpec{Kind: api.DeleteUserRecordKind, Has: func(r api.Request) bool { return r.DeleteUserRecord != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, _ bool) api.ResponseEnvelope {
			return c.withDefinitionStore(ctx, api.DeleteUserRecordKind, func(ctx context.Context, db *sqlite.DB) api.ResponseEnvelope {
				d := request.DeleteUserRecord
				if response := c.queueHostUserRecord(ctx, db, d.RecordKind, d.RecordID, d.OperationID, nil, d.AccountID); response != nil {
					return *response
				}
				return okResponse(api.Result{DeleteUserRecordResult: &api.DeleteUserRecordResult{}})
			})
		},
	})
	registerSubmit(submitSpec{Kind: api.AckUserRecordsKind, Has: func(r api.Request) bool { return r.AckUserRecords != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, _ bool) api.ResponseEnvelope {
			return c.withDefinitionStore(ctx, api.AckUserRecordsKind, func(ctx context.Context, db *sqlite.DB) api.ResponseEnvelope {
				acks := request.AckUserRecords.Acks
				changed := make([]bool, len(acks))
				for i, ack := range acks {
					var retained [][]string
					if ack.RetainedOperationIDs != nil {
						retained = append(retained, ack.RetainedOperationIDs)
					}
					did, err := db.AckHostUserRecordEntries(ctx, ack.RecordKind, ack.Through, retained...)
					if err != nil {
						return userRecordError(fmt.Sprintf("acks[%d]", i), err)
					}
					changed[i] = did
				}
				return okResponse(api.Result{AckUserRecordsResult: &api.AckUserRecordsResult{Changed: changed}})
			})
		},
	})
	registerSubmit(submitSpec{Kind: api.ImportUserRecordSyncStateKind, Has: func(r api.Request) bool { return r.ImportUserRecordSyncState != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, _ bool) api.ResponseEnvelope {
			return c.importUserRecordSyncState(ctx, *request.ImportUserRecordSyncState)
		},
	})
	registerSubmit(submitSpec{Kind: api.UserRecordSyncKind, Has: func(r api.Request) bool { return r.UserRecordSync != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			if refusal := c.nodeLaneGate(submitted); refusal != nil {
				return *refusal
			}
			if ctx == nil {
				ctx = c.ctx
			}
			return c.userRecordSync(ctx, *request.UserRecordSync)
		},
	})
}

func (c *core) setUserRecordKinds(ctx context.Context, db *sqlite.DB, s api.SetUserRecordKinds) api.ResponseEnvelope {
	settings := make([]sqlite.UserRecordKindSetting, len(s.Kinds))
	for i, k := range s.Kinds {
		if !wire.ValidRecordKind(k.RecordKind) {
			return errorResponse(api.CoreErrorCodeInvalidRequest, fmt.Sprintf("kinds[%d]: not a record kind", i))
		}
		settings[i] = sqlite.UserRecordKindSetting{Kind: k.RecordKind, Active: k.Active, Restart: k.Restart != nil && *k.Restart}
	}
	// A restart starts the kind over against every running client's Node (none: the personal membership's, when one
	// runs).
	changed, err := db.SetUserRecordKinds(ctx, settings, c.userRecordNodeIDs()...)
	if err != nil {
		return userRecordError("kinds", err)
	}
	for _, did := range changed {
		if did {
			c.userRecordEngine().RequestSync()
			break
		}
	}
	return okResponse(api.Result{SetUserRecordKindsResult: &api.SetUserRecordKindsResult{Changed: changed}})
}

// importUserRecordSyncState merges Swift's own sync state into the engine's, once, between passes (P6-u4). It takes
// no store hold of its own: the engine's state store takes one per call (withUserRecordStore).
func (c *core) importUserRecordSyncState(ctx context.Context, request api.ImportUserRecordSyncState) api.ResponseEnvelope {
	if ctx == nil {
		ctx = c.ctx
	}
	if c.config.Role != api.CoreRoleWriter {
		return errorResponse(api.CoreErrorCodeForbidden, api.ImportUserRecordSyncStateKind+" needs the writer core")
	}
	imported := userrecords.State{Nodes: map[string]*userrecords.NodeState{}}
	if request.LastNodeID != nil {
		imported.LastNode = *request.LastNodeID
	}
	for i, node := range request.Nodes {
		if node.Cursor < 0 {
			return errorResponse(api.CoreErrorCodeInvalidRequest, fmt.Sprintf("nodes[%d].cursor is negative", i))
		}
		for _, kind := range append(slices.Clone(node.Uploaded), node.Inactive...) {
			if !wire.ValidRecordKind(kind) {
				return errorResponse(api.CoreErrorCodeInvalidRequest, fmt.Sprintf("nodes[%d]: %q isn't a record kind", i, kind))
			}
		}
		key := strings.ToLower(node.NodeID)
		if _, twice := imported.Nodes[key]; twice {
			return errorResponse(api.CoreErrorCodeInvalidRequest, fmt.Sprintf("nodes[%d]: node %s twice", i, node.NodeID))
		}
		imported.Nodes[key] = &userrecords.NodeState{Cursor: uint64(node.Cursor), Uploaded: node.Uploaded, Inactive: node.Inactive}
	}
	merged, err := c.userRecordEngine().ImportState(ctx, imported, func(kind string) bool { return !sqlite.IsCoreUserRecordKind(kind) })
	switch {
	case errors.Is(err, errNoUserRecordStore):
		return errorResponse(api.CoreErrorCodeStoreUnavailable, api.ImportUserRecordSyncStateKind+": the core's store isn't open")
	case err != nil:
		return userRecordError("state", err)
	}
	return okResponse(api.Result{ImportUserRecordSyncStateResult: &api.ImportUserRecordSyncStateResult{Merged: merged}})
}

// queueHostUserRecord queues a host kind's change, for the membership of accountID (nil: none named); nil when queued.
func (c *core) queueHostUserRecord(ctx context.Context, db *sqlite.DB, kind, recordID, operationID string, payload []byte, accountID *string) *api.ResponseEnvelope {
	if !wire.ValidRecordKind(kind) || !wire.ValidRecordIdentifier(recordID) || !wire.ValidRecordIdentifier(operationID) {
		response := errorResponse(api.CoreErrorCodeInvalidRequest, "recordKind, recordID or operationID can't name a user record")
		return &response
	}
	account := ""
	if accountID != nil {
		account = *accountID
	}
	if err := db.PutHostUserRecordChange(ctx, kind, recordID, operationID, payload, account); err != nil {
		response := userRecordError(kind, err)
		return &response
	}
	c.userRecordEngine().RequestSync()
	return nil
}

func userRecordError(what string, err error) api.ResponseEnvelope {
	if errors.Is(err, sqlite.ErrUnregisteredUserRecordKind) || errors.Is(err, sqlite.ErrInvalidDefinition) {
		return errorResponse(api.CoreErrorCodeInvalidRequest, what+": "+err.Error())
	}
	return errorResponse(api.CoreErrorCodeInternal, what+": "+err.Error())
}

// MARK: - The engine

var coreUserRecordEngines sync.Map // *core → *userrecords.Engine

// userRecordEngine is the core's sync engine (one per core: one pass at a time, against one membership's Node), over
// its file.
func (c *core) userRecordEngine() *userrecords.Engine {
	if value, ok := coreUserRecordEngines.Load(c); ok {
		return value.(*userrecords.Engine)
	}
	store := coreUserRecordStore{c}
	engine := userrecords.New(userrecords.Config{
		State: userrecords.StoreState{Store: store},
		Consumers: func(ctx context.Context, target userrecords.Target) ([]userrecords.Consumer, error) {
			return userrecords.StoreConsumers(ctx, store, sqlite.UserRecordNode{ID: strings.ToLower(target.NodeID), Personal: target.Personal})
		},
		Clock: c.nodeLaneOptions().Clock,
	})
	value, _ := coreUserRecordEngines.LoadOrStore(c, engine)
	return value.(*userrecords.Engine)
}

func (c *core) userRecordSync(ctx context.Context, request api.UserRecordSync) api.ResponseEnvelope {
	check, err := nodeCustody{c}.Check(ctx, request.NodeAccountID)
	if err != nil {
		return nodeLaneErrorResponse(err)
	}
	sess, err := c.nodeSession(ctx, request.NodeAccountID)
	if err != nil {
		return nodeLaneErrorResponse(err)
	}
	engine := c.userRecordEngine()
	target := c.userRecordTarget(request.NodeAccountID, check.NodeID.String(), userrecords.SessionTransport{Session: sess})
	var report userrecords.Report
	if request.Force != nil && *request.Force {
		report = engine.Sync(ctx, target)
	} else {
		report = engine.SyncIfDue(ctx, target)
	}
	return okResponse(api.Result{UserRecordSyncResult: &api.UserRecordSyncResult{
		Pulled: int64(report.Pulled), Pushed: int64(report.Pushed), RejectedOperationIDs: nonNil(report.RejectedOperationIDs),
		FailedKinds: nonNil(report.FailedKinds), WaitingKinds: nonNil(report.WaitingKinds), Unsupported: report.Unsupported,
		Failed: report.Failed,
	}})
}

// coreUserRecordStore is the engine's store: each call holds the writer's store only for itself, so a pass waiting on
// the Node never holds off ResetStore.
type coreUserRecordStore struct{ c *core }

var errNoUserRecordStore = errors.New("the core's store isn't open")

func withUserRecordStore[T any](c *core, f func(*sqlite.DB) (T, error)) (T, error) {
	defer c.useStore()()
	var zero T
	if c.config.Role != api.CoreRoleWriter || c.sync.store == nil {
		return zero, errNoUserRecordStore
	}
	return f(c.sync.store)
}

func (s coreUserRecordStore) LoadUserRecordSyncState(ctx context.Context) ([]byte, error) {
	return withUserRecordStore(s.c, func(db *sqlite.DB) ([]byte, error) { return db.LoadUserRecordSyncState(ctx) })
}

func (s coreUserRecordStore) SaveUserRecordSyncState(ctx context.Context, state []byte) error {
	_, err := withUserRecordStore(s.c, func(db *sqlite.DB) (struct{}, error) { return struct{}{}, db.SaveUserRecordSyncState(ctx, state) })
	return err
}

func (s coreUserRecordStore) ForgetUnscopedUserRecordRemoteState(ctx context.Context) error {
	_, err := withUserRecordStore(s.c, func(db *sqlite.DB) (struct{}, error) { return struct{}{}, db.ForgetUnscopedUserRecordRemoteState(ctx) })
	return err
}

func (s coreUserRecordStore) UserRecordKinds(ctx context.Context) ([]sqlite.UserRecordKindSetting, error) {
	return withUserRecordStore(s.c, func(db *sqlite.DB) ([]sqlite.UserRecordKindSetting, error) { return db.UserRecordKinds(ctx) })
}

func (s coreUserRecordStore) UserRecordPendingChanges(ctx context.Context, node sqlite.UserRecordNode, kind string) ([]sqlite.UserRecordChange, error) {
	return withUserRecordStore(s.c, func(db *sqlite.DB) ([]sqlite.UserRecordChange, error) {
		return db.UserRecordPendingChanges(ctx, node, kind)
	})
}

func (s coreUserRecordStore) AcknowledgeUserRecordChanges(ctx context.Context, node sqlite.UserRecordNode, kind string, operationIDs []string) error {
	_, err := withUserRecordStore(s.c, func(db *sqlite.DB) (struct{}, error) {
		if kind == rules.ApplyRecordKind {
			return struct{}{}, acknowledgeRuleApplyRequests(ctx, s.c, db, node, operationIDs) // #82: their runs' moves show
		}
		return struct{}{}, db.AcknowledgeUserRecordChanges(ctx, node, kind, operationIDs)
	})
	return err
}

func (s coreUserRecordStore) ApplyRemoteUserRecords(ctx context.Context, node sqlite.UserRecordNode, kind string, records []sqlite.RemoteUserRecord) (bool, error) {
	changed, err := withUserRecordStore(s.c, func(db *sqlite.DB) (bool, error) { return db.ApplyRemoteUserRecords(ctx, node, kind, records) })
	if err == nil && kind == triage.AutoDoneRecordKind && len(records) > 0 {
		s.c.nudgeAutoDone() // another device's log (decision 2): a pass sees what it keeps away
	}
	return changed, err
}

// RetryParkedUserRecords runs before every push and after every pull of a kind (userrecords.StoreConsumer). For rules
// it first runs the account ID v2 rescope (sqlite.RescopeV1MailRules) over the registered accounts' addresses, so a
// rule pulled with an added account's v1 ID moves to its new ID and is pushed in the same pass.
func (s coreUserRecordStore) RetryParkedUserRecords(ctx context.Context, node sqlite.UserRecordNode, kind string) (bool, error) {
	return withUserRecordStore(s.c, func(db *sqlite.DB) (bool, error) {
		rescoped := false
		if kind == rules.RecordKind {
			var addresses []sqlite.AccountAddress
			for _, id := range s.c.accounts.IDs() {
				if account, ok := s.c.accounts.Account(id); ok {
					addresses = append(addresses, sqlite.AccountAddress{AccountID: account.ID, Email: account.Email})
				}
			}
			var err error
			if rescoped, err = db.RescopeV1MailRules(ctx, addresses); err != nil {
				return false, err
			}
		}
		retried, err := db.RetryParkedUserRecords(ctx, node, kind)
		return rescoped || retried, err
	})
}

func (s coreUserRecordStore) PrepareUserRecordInitialUpload(ctx context.Context, node sqlite.UserRecordNode, kind string) ([]sqlite.UserRecordChange, bool, error) {
	type prepared struct {
		changes []sqlite.UserRecordChange
		ready   bool
	}
	out, err := withUserRecordStore(s.c, func(db *sqlite.DB) (prepared, error) {
		changes, ready, err := db.PrepareUserRecordInitialUpload(ctx, node, kind)
		return prepared{changes, ready}, err
	})
	return out.changes, out.ready, err
}

func (s coreUserRecordStore) ResetUserRecordRemoteState(ctx context.Context, node sqlite.UserRecordNode, kind string) error {
	_, err := withUserRecordStore(s.c, func(db *sqlite.DB) (struct{}, error) {
		return struct{}{}, db.ResetUserRecordRemoteState(ctx, node, kind)
	})
	return err
}

func (s coreUserRecordStore) TakeUserRecordRepullIfAccountAdded(ctx context.Context, node sqlite.UserRecordNode, kind string) (bool, error) {
	return withUserRecordStore(s.c, func(db *sqlite.DB) (bool, error) { return db.TakeUserRecordRepullIfAccountAdded(ctx, node, kind) })
}

// MARK: - Per membership (#76)

// userRecordTarget is a pass against nodeID's Node for nodeAccountID's membership: its client's config (the last
// NodeClientStart's) says its audience, and the first config whose audience is personal is the personal membership
// (it also carries the records that belong to no Node-backed account). Before any NodeClientStart named a membership
// (a host's UserRecordSync with no client started), the one membership is the personal one, as every membership is
// until team setup ships. A Node the configs don't name carries only its own accounts'.
func (c *core) userRecordTarget(nodeAccountID, nodeID string, transport userrecords.Transport) userrecords.Target {
	target := userrecords.Target{NodeID: strings.ToLower(nodeID), Transport: transport}
	var order []string
	if n := c.existingNodeClients(); n != nil {
		n.mu.Lock()
		order = slices.Clone(n.order)
		n.mu.Unlock()
	}
	if len(order) == 0 {
		target.Personal, target.Audience = true, userrecords.AudiencePersonal
		return target
	}
	n := c.existingNodeClients()
	personalSeen := false
	for _, id := range order {
		st := n.get(id)
		if st == nil {
			continue
		}
		config, ok := st.client.Config()
		if !ok {
			continue
		}
		personal := config.Audience != userrecords.AudienceTeam
		if id == nodeAccountID {
			target.Audience = userrecords.AudiencePersonal
			if !personal {
				target.Audience = userrecords.AudienceTeam
			}
			target.Personal = personal && !personalSeen
			return target
		}
		personalSeen = personalSeen || personal
	}
	return target
}

// userRecordNodeIDs are the running clients' Nodes, in the last start's order.
func (c *core) userRecordNodeIDs() []string {
	n := c.existingNodeClients()
	if n == nil {
		return nil
	}
	var out []string
	for _, st := range n.list() {
		if node := st.nodeID(); node != "" && !slices.Contains(out, node) {
			out = append(out, node)
		}
	}
	return out
}

// dropErasedNodeObjectWrites drops the unsent conversation-object writes of each released Node whose records were
// erased (ReleaseNodeAccounts.erasedNodeIDs): a personal release keeps a Node's writes for this device joining it
// again, but an erased Node has none of the records they are based on. A Node a running client serves is left, as
// the release leaves it.
func (c *core) dropErasedNodeObjectWrites(ctx context.Context, nodes []string) error {
	if c.config.Role != api.CoreRoleWriter || len(nodes) == 0 {
		return nil
	}
	running := c.userRecordNodeIDs()
	for _, node := range nodes {
		if slices.Contains(running, node) {
			continue
		}
		if _, err := withUserRecordStore(c, func(db *sqlite.DB) (bool, error) { return db.DropConversationObjectWritesOfNode(ctx, node) }); err != nil {
			return err
		}
	}
	return nil
}

// releaseNodeUserRecords takes released Nodes out of the user-record sync (ReleaseNodeAccounts, #76), before their
// accounts are released: nodeID's, or ("") every Node the sync knows that no running client names. A team
// membership's records leave this device (sqlite.ReleaseUserRecordsOfNode). A Node a running client serves is left:
// the switcher refuses it.
func (c *core) releaseNodeUserRecords(ctx context.Context, nodeID string) error {
	if c.config.Role != api.CoreRoleWriter {
		return nil
	}
	running := c.userRecordNodeIDs()
	engine := c.userRecordEngine()
	var nodes []string
	if nodeID != "" {
		nodes = []string{strings.ToLower(nodeID)}
	} else {
		known, err := engine.Nodes(ctx)
		if err != nil {
			return err
		}
		nodes = known
	}
	// What the release changes is logged in core_changes (definitionsChanged, userRecordsChanged), as any pass's.
	for _, node := range nodes {
		if slices.Contains(running, node) {
			continue
		}
		if err := engine.Forget(ctx, node, func(team bool) error {
			_, err := withUserRecordStore(c, func(db *sqlite.DB) (bool, error) { return db.ReleaseUserRecordsOfNode(ctx, node, team) })
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

package userrecords

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Store is the core's file as the sync uses it (*sqlite.DB; userrecord_sync.go, userrecord_nodes.go). Every call
// about records names the Node of the pass (#76: user records per membership).
type Store interface {
	LoadUserRecordSyncState(ctx context.Context) ([]byte, error)
	SaveUserRecordSyncState(ctx context.Context, state []byte) error
	ForgetUnscopedUserRecordRemoteState(ctx context.Context) error
	UserRecordKinds(ctx context.Context) ([]sqlite.UserRecordKindSetting, error)
	UserRecordPendingChanges(ctx context.Context, node sqlite.UserRecordNode, kind string) ([]sqlite.UserRecordChange, error)
	AcknowledgeUserRecordChanges(ctx context.Context, node sqlite.UserRecordNode, kind string, operationIDs []string) error
	ApplyRemoteUserRecords(ctx context.Context, node sqlite.UserRecordNode, kind string, records []sqlite.RemoteUserRecord) (bool, error)
	RetryParkedUserRecords(ctx context.Context, node sqlite.UserRecordNode, kind string) (bool, error)
	PrepareUserRecordInitialUpload(ctx context.Context, node sqlite.UserRecordNode, kind string) ([]sqlite.UserRecordChange, bool, error)
	ResetUserRecordRemoteState(ctx context.Context, node sqlite.UserRecordNode, kind string) error
	TakeUserRecordRepullIfAccountAdded(ctx context.Context, node sqlite.UserRecordNode, kind string) (bool, error)
}

var _ Store = (*sqlite.DB)(nil)

// StoreState keeps the engine's State in the core's file (core_user_record_sync_state). A state from before the
// sync was per membership (no version) is started over: the file's Node rows without a Node go
// (ForgetUnscopedUserRecordRemoteState), and every Node pulls from 0 and uploads what it lacks, as a first connection.
type StoreState struct{ Store Store }

func (s StoreState) LoadState(ctx context.Context) (State, error) {
	raw, err := s.Store.LoadUserRecordSyncState(ctx)
	if err != nil {
		return State{}, err
	}
	var state State
	if raw != nil {
		if err := json.Unmarshal(raw, &state); err != nil {
			return State{}, err
		}
	}
	if state.Version < StateVersion {
		if err := s.Store.ForgetUnscopedUserRecordRemoteState(ctx); err != nil {
			return State{}, err
		}
		state = State{Version: StateVersion}
	}
	return state, nil
}

func (s StoreState) SaveState(ctx context.Context, state State) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return s.Store.SaveUserRecordSyncState(ctx, raw)
}

// StoreConsumers are the consumers of the store's kinds for node's Node: every core kind (StoreUserRecordConsumer and
// the rule consumers' port) and every host kind registered (SetUserRecordKinds), in kind order. A kind is active
// unless its setting says otherwise; a kind reads as inactive for one pass once an account was added after an
// account's rows of it were removed (takeUserRecordRepullIfAccountAdded, per Node), so the sync pulls it all again.
func StoreConsumers(ctx context.Context, store Store, node sqlite.UserRecordNode) ([]Consumer, error) {
	node.ID = strings.ToLower(node.ID)
	settings, err := store.UserRecordKinds(ctx)
	if err != nil {
		return nil, err
	}
	active := map[string]bool{}
	var out []Consumer
	for _, s := range settings {
		active[s.Kind] = s.Active
		// A core kind is the core's whatever an older build registered (mail_rule_apply.v1 was the host's before #82).
		if s.Host && !sqlite.IsCoreUserRecordKind(s.Kind) {
			out = append(out, StoreConsumer{Store: store, node: node, kind: s.Kind, active: s.Active, host: true, awaiting: s.UploadRequested})
		}
	}
	for _, kind := range sqlite.CoreUserRecordKinds {
		setting := kind
		if kind == rules.ApplyRecordKind {
			setting = rules.RecordKind // Apply to Existing's requests go where the rules sync (#82)
		}
		on, set := active[setting]
		out = append(out, StoreConsumer{Store: store, node: node, kind: kind, active: !set || on})
	}
	return out, nil
}

// StoreConsumer is one store-backed kind against one Node (StoreUserRecordConsumer, MailRuleRecordConsumer,
// MailRuleStatusRecordConsumer; a host kind's records go to its inbox): it sends and applies only that Node's records.
type StoreConsumer struct {
	Store  Store
	node   sqlite.UserRecordNode
	kind   string
	active bool
	host   bool
	// awaiting: the host was asked for the initial upload and hasn't answered (initial_marker).
	awaiting bool
}

func (c StoreConsumer) Kind() string { return c.kind }

// AwaitingHost is true while the host kind's initial-upload request is unanswered.
func (c StoreConsumer) AwaitingHost() bool { return c.host && c.awaiting }

// Active follows the kind's setting, and is false once after an account comes back whose rows of the kind went (a
// host kind: once after the host asked for a restart, SetUserRecordKinds' restart).
func (c StoreConsumer) Active(ctx context.Context) bool {
	if !c.active {
		return false
	}
	repull, err := c.Store.TakeUserRecordRepullIfAccountAdded(ctx, c.node, c.kind)
	return err != nil || !repull
}

// PendingChanges first applies the records that were waiting for something this device now has: a pass asks for
// this even when the Node has nothing new to send.
func (c StoreConsumer) PendingChanges(ctx context.Context) ([]Change, error) {
	if _, err := c.Store.RetryParkedUserRecords(ctx, c.node, c.kind); err != nil {
		return nil, err
	}
	pending, err := c.Store.UserRecordPendingChanges(ctx, c.node, c.kind)
	if err != nil {
		return nil, err
	}
	return changes(pending), nil
}

func (c StoreConsumer) Acknowledge(ctx context.Context, operationIDs []string) error {
	return c.Store.AcknowledgeUserRecordChanges(ctx, c.node, c.kind, operationIDs)
}

func (c StoreConsumer) ApplyRemote(ctx context.Context, records []Record) error {
	remote := make([]sqlite.RemoteUserRecord, 0, len(records))
	for _, r := range records {
		if r.Kind == c.kind {
			remote = append(remote, sqlite.RemoteUserRecord{RecordID: r.RecordID, Revision: r.Revision, Payload: r.Payload, Deleted: r.Deleted})
		}
	}
	if _, err := c.Store.ApplyRemoteUserRecords(ctx, c.node, c.kind, remote); err != nil {
		return err
	}
	_, err := c.Store.RetryParkedUserRecords(ctx, c.node, c.kind)
	return err
}

func (c StoreConsumer) InitialUpload(ctx context.Context) ([]Change, error) {
	prepared, ready, err := c.Store.PrepareUserRecordInitialUpload(ctx, c.node, c.kind)
	if err != nil {
		return nil, err
	}
	if !ready {
		return nil, ErrNotReady
	}
	return changes(prepared), nil
}

func (c StoreConsumer) ResetForNewNode(ctx context.Context) error {
	return c.Store.ResetUserRecordRemoteState(ctx, c.node, c.kind)
}

func changes(entries []sqlite.UserRecordChange) []Change {
	out := make([]Change, len(entries))
	for i, e := range entries {
		out[i] = Change{OperationID: e.OperationID, RecordID: e.RecordID, Payload: e.Payload}
	}
	return out
}

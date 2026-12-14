package userrecords

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
)

// StateVersion is the State a per-membership sync keeps (#76): 1. A stored state without it predates the per-Node
// store rows and starts over (StoreState).
const StateVersion = 1

// State is the sync's per-Node progress (NodeUserRecordSyncStateStoring): keyed by Node ID, one entry per membership's
// Node, so a Node seen for the first time (a new membership, a replaced Node) starts from 0 and receives each kind's
// initial upload, while the others keep theirs.
type State struct {
	Version int `json:"version,omitempty"`
	// LastNode is the Node the last pass ran against ("" before the first).
	LastNode string                `json:"lastNode,omitempty"`
	Nodes    map[string]*NodeState `json:"nodes,omitempty"`
}

// NodeState is one Node's cursor, the kinds uploaded to it and the kinds the last pass found inactive; Team when the
// last pass knew its membership as a team's (its release then takes its records off this device).
type NodeState struct {
	Cursor uint64 `json:"cursor,omitempty"`
	// Generation is the Node's restore generation the cursor was read under (issue #84), nil before a Node that
	// sends it answered a page: a page under another one means the Node was restored since, and the sync starts
	// over as for a stale cursor.
	Generation *uint64  `json:"generation,omitempty"`
	Uploaded   []string `json:"uploaded,omitempty"`
	Inactive   []string `json:"inactive,omitempty"`
	Team       bool     `json:"team,omitempty"`
}

// StateStore keeps State: the core's file (StoreState) or memory (MemoryState).
type StateStore interface {
	LoadState(ctx context.Context) (State, error)
	SaveState(ctx context.Context, state State) error
}

// MemoryState is a StateStore in memory (InMemoryNodeUserRecordSyncState).
type MemoryState struct {
	mu     sync.Mutex
	state  []byte
	writes []uint64
}

func (m *MemoryState) LoadState(context.Context) (State, error) { return m.load() }

func (m *MemoryState) load() (State, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var s State
	if m.state != nil {
		if err := json.Unmarshal(m.state, &s); err != nil {
			return State{}, err
		}
	}
	return s, nil
}

func (m *MemoryState) SaveState(_ context.Context, s State) error {
	encoded, err := json.Marshal(s)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state = encoded
	var cursor uint64
	if n := s.Nodes[s.LastNode]; n != nil {
		cursor = n.Cursor
	}
	m.writes = append(m.writes, cursor)
	return nil
}

// Cursor is node's stored cursor.
func (m *MemoryState) Cursor(node string) uint64 {
	s, _ := m.load()
	if n := s.Nodes[node]; n != nil {
		return n.Cursor
	}
	return 0
}

// Uploaded reports whether kind's initial upload to node is marked done.
func (m *MemoryState) Uploaded(kind, node string) bool {
	s, _ := m.load()
	return s.Nodes[node] != nil && slices.Contains(s.Nodes[node].Uploaded, kind)
}

// stateHandle is one pass's state: changed in memory, saved when it changed (UserDefaultsNodeUserRecordSyncState
// writes only a value that changed).
type stateHandle struct {
	store StateStore
	state State
	saved []byte
}

func loadState(ctx context.Context, store StateStore) (*stateHandle, error) {
	s, err := store.LoadState(ctx)
	if err != nil {
		return nil, err
	}
	saved, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	return &stateHandle{store: store, state: s, saved: saved}, nil
}

func (h *stateHandle) save(ctx context.Context) error {
	encoded, err := json.Marshal(h.state)
	if err != nil {
		return err
	}
	if bytes.Equal(encoded, h.saved) {
		return nil
	}
	if err := h.store.SaveState(ctx, h.state); err != nil {
		return err
	}
	h.saved = encoded
	return nil
}

func (h *stateHandle) node(node string) *NodeState {
	if h.state.Nodes == nil {
		h.state.Nodes = map[string]*NodeState{}
	}
	n := h.state.Nodes[node]
	if n == nil {
		n = &NodeState{}
		h.state.Nodes[node] = n
	}
	return n
}

func (h *stateHandle) cursor(node string) uint64 {
	if n := h.state.Nodes[node]; n != nil {
		return n.Cursor
	}
	return 0
}

func (h *stateHandle) setCursor(cursor uint64, node string) { h.node(node).Cursor = cursor }

func (h *stateHandle) generation(node string) *uint64 {
	if n := h.state.Nodes[node]; n != nil {
		return n.Generation
	}
	return nil
}

func (h *stateHandle) setGeneration(generation uint64, node string) {
	h.node(node).Generation = &generation
}

func (h *stateHandle) uploaded(kind, node string) bool {
	n := h.state.Nodes[node]
	return n != nil && slices.Contains(n.Uploaded, kind)
}

func (h *stateHandle) markUploaded(kind, node string) {
	n := h.node(node)
	if !slices.Contains(n.Uploaded, kind) {
		n.Uploaded = append(n.Uploaded, kind)
		slices.Sort(n.Uploaded)
	}
}

func (h *stateHandle) clearUploaded(kind, node string) {
	n := h.node(node)
	n.Uploaded = slices.DeleteFunc(n.Uploaded, func(k string) bool { return k == kind })
}

func (h *stateHandle) inactive(kind, node string) bool {
	n := h.state.Nodes[node]
	return n != nil && slices.Contains(n.Inactive, kind)
}

func (h *stateHandle) setInactive(inactive bool, kind, node string) {
	n := h.node(node)
	has := slices.Contains(n.Inactive, kind)
	switch {
	case inactive && !has:
		n.Inactive = append(n.Inactive, kind)
		slices.Sort(n.Inactive)
	case !inactive && has:
		n.Inactive = slices.DeleteFunc(n.Inactive, func(k string) bool { return k == kind })
	}
}

// reset forgets node's cursor, the restore generation it was read under, and its uploads; its inactive kinds stay
// (UserDefaultsNodeUserRecordSyncState.reset).
func (h *stateHandle) reset(node string) {
	if n := h.state.Nodes[node]; n != nil {
		n.Cursor, n.Generation, n.Uploaded = 0, nil, nil
	}
}

// MergeImport merges a host's own sync state (Swift's NodeUserRecordSync kept it in UserDefaults until P6-u4) into
// state, for the kinds isHost names (a core kind's progress there predates the core's own sync and is ignored). Node
// IDs compare lowercased. Per node: the host's uploaded and inactive kinds join the core's; when the host had uploaded
// a kind there, the cursor becomes the lower of the two (the core pulls again what it skipped while the kind was the
// host's; a consumer skips revisions it applied), or the host's when the core had no state for that node. The host's
// last Node becomes the core's only when the core has none. Merging the same import again changes nothing a pass
// would notice.
func MergeImport(state *State, imported State, isHost func(kind string) bool) {
	if state.LastNode == "" && imported.LastNode != "" {
		state.LastNode = strings.ToLower(imported.LastNode)
	}
	nodes := make([]string, 0, len(imported.Nodes))
	for node := range imported.Nodes {
		nodes = append(nodes, node)
	}
	slices.Sort(nodes)
	for _, raw := range nodes {
		in := imported.Nodes[raw]
		if in == nil {
			continue
		}
		node := strings.ToLower(raw)
		uploaded := slices.DeleteFunc(slices.Clone(in.Uploaded), func(k string) bool { return !isHost(k) })
		inactive := slices.DeleteFunc(slices.Clone(in.Inactive), func(k string) bool { return !isHost(k) })
		if len(uploaded) == 0 && len(inactive) == 0 {
			continue
		}
		if state.Nodes == nil {
			state.Nodes = map[string]*NodeState{}
		}
		n, existed := state.Nodes[node]
		if !existed {
			n = &NodeState{}
			state.Nodes[node] = n
		}
		if len(uploaded) > 0 {
			if existed {
				n.Cursor = min(n.Cursor, in.Cursor)
			} else {
				n.Cursor = in.Cursor
			}
		}
		n.Uploaded = joinKinds(n.Uploaded, uploaded)
		n.Inactive = joinKinds(n.Inactive, inactive)
	}
}

func joinKinds(have, more []string) []string {
	for _, kind := range more {
		if !slices.Contains(have, kind) {
			have = append(have, kind)
		}
	}
	slices.Sort(have)
	return have
}

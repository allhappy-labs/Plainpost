package accounttrust

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust/trusttest"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

// storeContract is what every Store keeps: a seed is the genesis, a write is
// a CAS on the head's revision whose commits are the canonical v2 wires at
// their positions, and no write moves the head back.
func storeContract(t *testing.T, w *localWorld, store Store) {
	t.Helper()
	ctx := context.Background()
	if _, err := store.Load(ctx); !errors.Is(err, ErrNotSeeded) {
		t.Fatalf("empty load = %v", err)
	}
	genesis := w.genesis()
	commitWire, _ := trust.EncodeTrustStateV2(genesis.State)
	checkpoint := genesis.Checkpoint()
	seed := Head{Revision: 1, Checkpoint: checkpoint, CommitWire: commitWire, Base: checkpoint, FromGenesis: true}
	commit := Commit{Checkpoint: checkpoint, CommitWire: commitWire, EntryWire: w.wire(genesis)}
	if _, err := store.Write(ctx, 1, seed, []Commit{commit}); !errors.Is(err, ErrConflict) {
		t.Fatalf("seed at the wrong revision = %v", err)
	}
	bad := seed
	bad.CommitWire = []byte(`{}`)
	if _, err := store.Write(ctx, 0, bad, []Commit{commit}); !errors.Is(err, ErrRejected) {
		t.Fatalf("seed with a non-v2 commit = %v", err)
	}
	if _, err := store.Write(ctx, 0, seed, []Commit{commit}); err != nil {
		t.Fatal(err)
	}
	loaded := mustHead(t, store)
	if loaded.Checkpoint != checkpoint || loaded.Revision != 1 || !loaded.FromGenesis {
		t.Fatalf("seeded head = %#v", loaded)
	}

	admit := trust.HistoryEntryV2{State: trusttest.Next(genesis.State, w.a, trusttest.Change{Kind: account.TransitionV2Admission, Add: []trusttest.Device{w.b}})}
	written := w.writeNext(store, admit)
	if written.Checkpoint != admit.Checkpoint() || written.Revision != 2 {
		t.Fatalf("next head = %#v", written)
	}
	// The head never moves back to the genesis.
	back := cloneHead(written)
	back.Revision, back.Checkpoint, back.CommitWire = 3, checkpoint, commitWire
	if _, err := store.Write(ctx, 2, back, nil); !errors.Is(err, ErrRejected) {
		t.Fatalf("moving the head back = %v", err)
	}
	// A commit whose wire is not the commit at its position is refused.
	next := trusttest.Next(admit.State, w.a, trusttest.Change{Kind: account.TransitionV2Revocation, Remove: []identity.DeviceID{w.b.ID}})
	nextWire, _ := trust.EncodeTrustStateV2(next)
	moved := cloneHead(written)
	moved.Revision, moved.Checkpoint, moved.CommitWire = 3, trust.CheckpointOfV2(next), nextWire
	previous := *next.PreviousCommitDigest
	wrong := Commit{Checkpoint: moved.Checkpoint, Previous: &previous, CommitWire: commitWire}
	if _, err := store.Write(ctx, 2, moved, []Commit{wrong}); !errors.Is(err, ErrRejected) {
		t.Fatalf("mismatched commit = %v", err)
	}
	commits, err := store.Commits(ctx)
	if err != nil || len(commits) != 2 || commits[0].Checkpoint != checkpoint || commits[1].Checkpoint != admit.Checkpoint() {
		t.Fatalf("commits = %d/%v", len(commits), err)
	}
}

func TestMemoryStoreKeepsTheStoreRules(t *testing.T) {
	w := newWorld(t)
	storeContract(t, w, NewMemoryStore())
}

func TestHeadCodecIsCanonicalAndBound(t *testing.T) {
	w := newWorld(t)
	head := w.seedGenesis()
	plain, err := encodeHead(w.accountID, w.node.NodeID, head)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(plain), `"kind":"node.trust-head.v3"`) {
		t.Fatalf("head document = %s", plain)
	}
	decoded, err := decodeHead(w.accountID, w.node.NodeID, head.Revision, plain)
	if err != nil || decoded.Checkpoint != head.Checkpoint {
		t.Fatalf("decoded = %#v/%v", decoded, err)
	}
	for name, value := range map[string][]byte{
		"spaced":     []byte(" " + string(plain)),
		"too long":   make([]byte, MaxHeadPlaintextBytes+1),
		"other node": plain,
	} {
		node := w.node.NodeID
		if name == "other node" {
			node = w.a.ID
		}
		if _, err := decodeHead(w.accountID, node, head.Revision, value); !errors.Is(err, ErrRejected) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

package accounttrust

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust/trusttest"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

// TestLiveNodeAccountOnPostgres runs a Node-rooted account on migration
// 0064: genesis once, a device join that consumes its offer atomically with
// the head, a reused offer refused, labels served, an operator admission, and
// the head and labels surviving a restart.
func TestLiveNodeAccountOnPostgres(t *testing.T) {
	database := newLiveDatabase(t)
	ctx := context.Background()
	for _, table := range []string{"node_join_offers", "node_pending_devices", "node_device_labels"} {
		var exists bool
		if err := database.pool.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", table).Scan(&exists); err != nil || !exists {
			t.Fatalf("table %s exists = %v/%v", table, exists, err)
		}
	}
	secretStore := database.secretStore(t, liveKeySet(3))
	w := newLocalWorldWithStore(t, true, func(w *localWorld) LocalStore {
		store, err := NewPostgresStore(secretStore, w.accountID, w.node.NodeID)
		if err != nil {
			t.Fatal(err)
		}
		return store
	})
	w.seedGenesis()
	if _, err := SeedGenesis(ctx, w.store, newWorld(t).genesis(), "again"); !errors.Is(err, ErrRefused) {
		t.Fatalf("second genesis = %v", err)
	}

	w.join(w.a, w.b, "MacBook Pro")
	// The consumed offer can't admit anyone else.
	code := w.offer(w.a, 10*time.Minute)
	if _, err := w.authority.RegisterOffer(ctx, w.principal(w.a), code.wire, code.macKey); err != nil {
		t.Fatal(err)
	}
	requestWire, mac := w.request(w.c, code, "Mac mini")
	if _, err := w.authority.SubmitJoin(ctx, requestWire, mac); err != nil {
		t.Fatal(err)
	}
	pending, found, err := w.store.Pending(ctx, code.offer.OfferID)
	if err != nil || !found {
		t.Fatalf("pending = %v/%v", found, err)
	}
	head, previous := w.head()
	entry := w.wire(w.joinAdmission(previous, w.a, w.c, code, pending))
	if _, err := w.authority.Submit(ctx, w.principal(w.a), head.Checkpoint, entry); err != nil {
		t.Fatalf("join = %v", err)
	}
	var used []byte
	if err := database.pool.QueryRow(ctx, "SELECT used_commit_digest FROM node_join_offers WHERE offer_id=$1", code.offer.OfferID.String()).Scan(&used); err != nil || len(used) != 32 {
		t.Fatalf("used digest = %x/%v", used, err)
	}
	requestWire, mac = w.request(w.d, code, "iPad")
	if _, err := w.authority.SubmitJoin(ctx, requestWire, mac); !errors.Is(err, ErrRefused) {
		t.Fatalf("request on a used offer = %v", err)
	}
	// The database refuses to consume a used offer again, even for a writer
	// that skipped every check above.
	head, previous = w.head()
	removal := trust.HistoryEntryV2{State: trusttest.Next(previous, w.a, trusttest.Change{Kind: account.TransitionV2Revocation, Remove: []identity.DeviceID{w.c.ID}})}
	commitWire, _ := trust.EncodeTrustStateV2(removal.State)
	entryWire := w.wire(removal)
	next := cloneHead(head)
	next.Revision, next.Checkpoint, next.CommitWire = head.Revision+1, removal.Checkpoint(), commitWire
	parentDigest := head.Checkpoint.CommitDigest
	offerID := code.offer.OfferID
	if _, err := w.store.WriteWithJoin(ctx, head.Revision, next, []Commit{{Checkpoint: next.Checkpoint, Previous: &parentDigest, CommitWire: commitWire, EntryWire: entryWire}}, JoinEffects{ConsumeOffer: &offerID}); !errors.Is(err, ErrOfferUsed) {
		t.Fatalf("second consumption of an offer = %v", err)
	}
	if after, _ := w.head(); after.Revision != head.Revision {
		t.Fatal("a write that reused an offer moved the head")
	}
	// Expired offers lose their MAC key.
	if err := w.store.PruneOffers(ctx, w.clock.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	var macKey []byte
	if err := database.pool.QueryRow(ctx, "SELECT mac_key FROM node_join_offers WHERE offer_id=$1", code.offer.OfferID.String()).Scan(&macKey); err != nil || string(macKey) != string(make([]byte, 32)) {
		t.Fatalf("pruned mac key = %x/%v", macKey, err)
	}

	operator, err := w.authority.NewOperatorOffer(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	stored, _, _ := w.store.Offer(ctx, operator.Offer.OfferID)
	requestWire, mac = w.request(w.d, joinCode{offer: operator.Offer, wire: stored.Wire, macKey: stored.MACKey}, "iPad")
	if _, err := w.authority.SubmitJoin(ctx, requestWire, mac); err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.authority.OperatorAdmit(ctx, operator.Offer.OfferID, nil); err != nil {
		t.Fatalf("operator admission = %v", err)
	}

	// A restart reads the same head, chain and labels.
	restarted, err := NewPostgresStore(database.secretStore(t, liveKeySet(3)), w.accountID, w.node.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	reloaded, err := restarted.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	current, after := w.head()
	if reloaded.Checkpoint != current.Checkpoint || len(after.Members) != 5 {
		t.Fatalf("restarted head = %+v members=%d", reloaded.Checkpoint, len(after.Members))
	}
	labels, err := restarted.Labels(ctx)
	if err != nil || labels[w.a.ID] != "Owner's Mac" || labels[w.b.ID] != "MacBook Pro" || labels[w.c.ID] != "Mac mini" || labels[w.d.ID] != "iPad" {
		t.Fatalf("labels = %v/%v", labels, err)
	}
	commits, err := restarted.Commits(ctx)
	if err != nil || len(commits) != 4 || !reloaded.FromGenesis {
		t.Fatalf("commits = %d/%v", len(commits), err)
	}
}

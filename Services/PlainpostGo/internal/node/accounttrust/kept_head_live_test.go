package accounttrust

import (
	"context"
	"crypto/sha256"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust/trusttest"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

// stampedCounter counts which consume path the middleware took.
type stampedCounter struct {
	*nodepostgres.Repository
	stamped, plain atomic.Int64
}

func (c *stampedCounter) Consume(ctx context.Context, principal sessionauth.Principal, sequence uint64, digest [sha256.Size]byte) error {
	c.plain.Add(1)
	return c.Repository.Consume(ctx, principal, sequence, digest)
}

func (c *stampedCounter) ConsumeUnderTrust(ctx context.Context, principal sessionauth.Principal, sequence uint64, digest [sha256.Size]byte, stamp sessionauth.TrustStamp) error {
	c.stamped.Add(1)
	return c.Repository.ConsumeUnderTrust(ctx, principal, sequence, digest, stamp)
}

// TestLiveRemovalByAnotherProcessIsRefusedOnTheNextRequest: requests after
// the first are authorized against the kept head and consume their sequence
// in the statement that checks the stored head's stamp, so they read no
// stamp first. A removal written by another process (another store and
// authority over the same database) is refused on the device's very next
// request, which consumes nothing; the other members go on.
func TestLiveRemovalByAnotherProcessIsRefusedOnTheNextRequest(t *testing.T) {
	database := newLiveDatabase(t)
	ctx := context.Background()
	w := newLocalWorldWithStore(t, true, func(w *localWorld) LocalStore {
		store, err := NewPostgresStore(database.secretStore(t, liveKeySet(3)), w.accountID, w.node.NodeID)
		if err != nil {
			t.Fatal(err)
		}
		return store
	})
	w.seedGenesis()
	w.join(w.a, w.b, "MacBook Pro")

	repository, err := nodepostgres.Open(ctx, database.url)
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	sequences := &stampedCounter{Repository: repository}
	authorizer, err := NewAuthorizer(AuthorizerConfig{Store: w.store, Account: w.accountID, NodeID: w.node.NodeID, Audience: w.audience, NodeSigningPublic: w.node.SigningPublic(), NodeAgreementPublic: w.node.AgreementPublic()})
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := sessionauth.NewLocalVerifier(sessionauth.LocalVerifierConfig{AccountID: w.accountID, NodeID: w.node.NodeID, Audience: w.audience, Clock: w.clock.Now, Authority: authorizer})
	if err != nil {
		t.Fatal(err)
	}
	running := &localNode{w: w}
	running.handler = sessionauth.MiddlewareWithRemoval(verifier, sequences, RemovalResponder(w.authority))(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.WriteHeader(http.StatusOK)
	}))
	probe := func(member trusttest.Device, sequence uint64) int {
		t.Helper()
		return running.do(member, sequence, http.MethodPost, "/v1/probe", []byte(`{}`)).Code
	}
	if code := probe(w.b, 1); code != http.StatusOK {
		t.Fatalf("B's first request = %d", code)
	}
	if code := probe(w.b, 2); code != http.StatusOK {
		t.Fatalf("B's second request = %d", code)
	}
	if code := probe(w.b, 2); code != http.StatusConflict {
		t.Fatalf("B's replay = %d, want 409", code)
	}
	if stamped := sequences.stamped.Load(); stamped < 2 {
		t.Fatalf("%d requests consumed under the kept head's stamp, want the second and the replay", stamped)
	}

	// Another process removes B.
	otherStore, err := NewPostgresStore(database.secretStore(t, liveKeySet(3)), w.accountID, w.node.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	other, err := NewLocalAuthority(LocalAuthorityConfig{Store: otherStore, Account: w.accountID, Keys: w.node, Endpoints: []string{w.origin}, RecoveryAudience: w.audience, OperatorAdmission: true, Clock: w.clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	head, previous := w.head()
	if _, err := other.Submit(ctx, w.principal(w.a), head.Checkpoint, w.wire(trust.HistoryEntryV2{State: trusttest.Next(previous, w.a, trusttest.Change{Kind: account.TransitionV2Revocation, Remove: []identity.DeviceID{w.b.ID}})})); err != nil {
		t.Fatalf("removal by another process = %v", err)
	}
	stampedBefore := sequences.stamped.Load()
	if code := probe(w.b, 3); code != http.StatusForbidden {
		t.Fatalf("B's next request after its removal elsewhere = %d, want 403", code)
	}
	if sequences.stamped.Load() != stampedBefore+1 {
		t.Fatal("the removed device's request did not try the kept head's stamp first")
	}
	var last uint64
	if err := database.pool.QueryRow(ctx, "SELECT last_sequence FROM node_client_sequences WHERE client_id=$1", w.b.ID.String()).Scan(&last); err != nil || last != 2 {
		t.Fatalf("B's sequence after the refused request = %d, %v, want 2", last, err)
	}
	if code := probe(w.a, 1); code != http.StatusOK {
		t.Fatalf("A after B's removal = %d", code)
	}
	if code := probe(w.a, 2); code != http.StatusOK {
		t.Fatalf("A's next request = %d", code)
	}
}

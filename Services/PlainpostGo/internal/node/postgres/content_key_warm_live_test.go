package postgres

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
)

// slowFirstKey holds the first DataKey after arm() until release is
// closed, as an OpenBao unwrap on a cache miss would.
type slowFirstKey struct {
	tenantkeys.Provider
	mu      sync.Mutex
	armed   bool
	entered chan struct{}
	release chan struct{}
}

func (k *slowFirstKey) arm() {
	k.mu.Lock()
	k.armed = true
	k.entered, k.release = make(chan struct{}), make(chan struct{})
	k.mu.Unlock()
}

func (k *slowFirstKey) DataKey(ctx context.Context, id tenant.ID) (tenantkeys.DataKey, error) {
	k.mu.Lock()
	armed := k.armed
	k.armed = false
	entered, release := k.entered, k.release
	k.mu.Unlock()
	if armed {
		close(entered)
		<-release
	}
	return k.Provider.DataKey(ctx, id)
}

// A projection commit looks its tenant's key up before its transaction: a
// slow unwrap holds no row lock (here the mailbox row the commit locks FOR
// UPDATE).
func TestLiveContentKeyIsLookedUpBeforeTheTransaction(t *testing.T) {
	repository, schema := liveSchema(t)
	ctx := context.Background()
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureAccount(ctx, liveAccount); err != nil {
		t.Fatal(err)
	}
	logical := logicalMailboxID(t, []byte("01234567890123456789012345678901"))
	keys := &slowFirstKey{Provider: liveContentKeys}
	repository.SetContentSealer(contentseal.New(keys, repository.TenantOf))
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	other, err := openSchema(ctx, os.Getenv("TEST_POSTGRES_URL"), schema)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()

	keys.arm()
	committed := make(chan error, 1)
	go func() {
		committed <- repository.CommitProviderDelta(ctx, liveAccount, liveContentDelta(logical, "m-warm", "raw-warm", "warm body", "", 0))
	}()
	select {
	case <-keys.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the commit never looked up the key")
	}
	tx, err := other.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, lockErr := tx.Exec(ctx, "SELECT 1 FROM node_provider_mailboxes WHERE account_id=$1 FOR UPDATE NOWAIT", liveAccount.String())
	_ = tx.Rollback(ctx)
	close(keys.release)
	if err := <-committed; err != nil {
		t.Fatalf("CommitProviderDelta = %v", err)
	}
	var pgError *pgconn.PgError
	if errors.As(lockErr, &pgError) && pgError.Code == "55P03" {
		t.Fatal("the key lookup ran while the commit held the mailbox row lock")
	}
	if lockErr != nil {
		t.Fatal(lockErr)
	}
}

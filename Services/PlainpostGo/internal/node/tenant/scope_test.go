package tenant

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The core keys its process-wide state by host.AccountScope; on the Node a tenant context must carry
// its tenant as that scope (tenant.WithID wraps host.WithAccountScope).
func TestWithIDSetsTheCoresAccountScope(t *testing.T) {
	id := NewID()
	scope, ok := host.AccountScopeFrom(WithID(context.Background(), id))
	if !ok || scope != host.AccountScope(id) {
		t.Fatalf("AccountScopeFrom(WithID(ctx, %v)) = %v, %v; want the tenant id", id, scope, ok)
	}
	if _, ok := host.AccountScopeFrom(WithID(context.Background(), ID{})); ok {
		t.Fatal("the zero tenant carries a scope")
	}
}

// blockingStore holds Get until release closes, so the first Open keeps its session-owner claim.
type blockingStore struct {
	entered chan struct{}
	release chan struct{}
}

func (s *blockingStore) Get(ctx context.Context, _ host.SecretRef) ([]byte, error) {
	close(s.entered)
	select {
	case <-s.release:
	case <-ctx.Done():
	}
	return nil, host.ErrSecretNotFound
}

func (s *blockingStore) Put(context.Context, host.SecretRef, []byte) error { return nil }
func (s *blockingStore) Delete(context.Context, host.SecretRef) error      { return nil }

type missingStore struct{ blockingStore }

func (missingStore) Get(context.Context, host.SecretRef) ([]byte, error) {
	return nil, host.ErrSecretNotFound
}

// Two tenants may hold the same account ID: the core's provider session owners are keyed by the
// scope tenant.WithID puts in the context, so one tenant's open session doesn't conflict with the
// other's, while the same tenant opening it twice does. Dropping the scope from WithID fails this.
func TestProviderSessionOwnersAreKeyedByTenant(t *testing.T) {
	account, err := identity.ParseAccountID("44444444-4444-4444-8444-444444444445")
	if err != nil {
		t.Fatal(err)
	}
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{5}, 32))
	if err != nil {
		t.Fatal(err)
	}
	config := provider.SessionConfig{
		Account: account, Logical: logical, Provider: provider.ProviderGeneric,
		IMAPUsername: "user", SMTPUsername: "user",
		Generic: &provider.GenericProfile{
			Authentication: provider.AuthenticationAppPassword,
			IMAP:           provider.Endpoint{Host: "mail.example.invalid", Port: 993, Security: provider.TransportImplicitTLS},
			SMTP:           provider.Endpoint{Host: "smtp.example.invalid", Port: 587, Security: provider.TransportSTARTTLS},
			SentPolicy:     provider.SentDisabled,
		},
	}
	tenantA, tenantB := NewID(), NewID()
	holding := &blockingStore{entered: make(chan struct{}), release: make(chan struct{})}
	first := make(chan error, 1)
	go func() {
		_, err := provider.Open(WithID(context.Background(), tenantA), config, holding)
		first <- err
	}()
	select {
	case <-holding.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the first open never read its secret")
	}
	defer func() {
		close(holding.release)
		<-first
	}()

	tag := func(_ provider.ProviderSession, err error) provider.ErrorTag {
		var providerErr *provider.ProviderError
		if !errors.As(err, &providerErr) {
			t.Fatalf("Open() = %v, want a provider error", err)
		}
		return providerErr.Tag
	}
	if got := tag(provider.Open(WithID(context.Background(), tenantB), config, &missingStore{})); got == provider.TagConflict {
		t.Fatal("another tenant's open of the same account ID conflicted: the scope isn't the tenant")
	}
	if got := tag(provider.Open(WithID(context.Background(), tenantA), config, &missingStore{})); got != provider.TagConflict {
		t.Fatalf("the same tenant's second open = %s, want conflict", got)
	}
}

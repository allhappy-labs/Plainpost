package provider

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Two tenants may hold the same account ID: the process-wide session owner
// registry keys by tenant too, so the same (account, logical, kind) opened
// under two tenants does not conflict, while a second open under one tenant
// still does.
func TestProviderSessionOwnerRegistryIsTenantScoped(t *testing.T) {
	account, err := identity.ParseAccountID("c2222222-2222-4222-8222-222222222222")
	if err != nil {
		t.Fatal(err)
	}
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0xc2}, 32))
	if err != nil {
		t.Fatal(err)
	}
	config := SessionConfig{Account: account, Logical: logical, Provider: ProviderGeneric, IMAPUsername: "user", SMTPUsername: "user", Generic: &GenericProfile{Authentication: AuthenticationAppPassword, IMAP: Endpoint{Host: "localhost", Port: 1, Security: TransportImplicitTLS}, SMTP: Endpoint{Host: "localhost", Port: 1, Security: TransportSTARTTLS}, SentPolicy: SentDisabled}}
	tenantA, tenantB := newTestAccountScope(), newTestAccountScope()
	open := func(id host.AccountScope) (ProviderSession, error) {
		return Open(host.WithAccountScope(context.Background(), id), config, &recordingSecretStore{value: []byte("synthetic-password")})
	}

	first, err := open(tenantA)
	if err != nil {
		t.Fatalf("Open(tenant A) = %v", err)
	}
	t.Cleanup(func() { _ = first.Close() })
	second, err := open(tenantB)
	if err != nil {
		t.Fatalf("Open(tenant B) for the same account, mailbox and kind = %v, want a separate owner", err)
	}
	t.Cleanup(func() { _ = second.Close() })

	var providerErr *ProviderError
	if _, err := open(tenantA); !errors.As(err, &providerErr) || providerErr.Tag != TagConflict {
		t.Fatalf("second Open(tenant A) = %v, want TagConflict", err)
	}
	// No tenant in the context keys as the zero tenant, distinct from A and B.
	untenanted, err := Open(context.Background(), config, &recordingSecretStore{value: []byte("synthetic-password")})
	if err != nil {
		t.Fatalf("Open(no tenant) = %v", err)
	}
	t.Cleanup(func() { _ = untenanted.Close() })
}

// The Gmail credential write lane is process-wide and keyed by tenant too: the
// same mailbox credential under two tenants is two lanes, while a second
// write under one tenant still waits.
func TestGmailCredentialWriteLaneIsTenantScoped(t *testing.T) {
	account, err := identity.ParseAccountID("c3333333-3333-4333-8333-333333333333")
	if err != nil {
		t.Fatal(err)
	}
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0xc3}, 32))
	if err != nil {
		t.Fatal(err)
	}
	ref, err := host.NewMailboxSecretRef(account, logical, host.SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	tenantA, tenantB := newTestAccountScope(), newTestAccountScope()
	releaseA, err := acquireCredentialWrite(host.WithAccountScope(context.Background(), tenantA), ref)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseA()

	bounded, cancel := context.WithTimeout(host.WithAccountScope(context.Background(), tenantB), time.Second)
	defer cancel()
	releaseB, err := acquireCredentialWrite(bounded, ref)
	if err != nil {
		t.Fatalf("tenant B's write on the same mailbox credential waited on tenant A's lane: %v", err)
	}
	releaseB()

	blocked, cancelBlocked := context.WithTimeout(host.WithAccountScope(context.Background(), tenantA), 50*time.Millisecond)
	defer cancelBlocked()
	if release, err := acquireCredentialWrite(blocked, ref); err == nil {
		release()
		t.Fatal("a second write under tenant A did not wait for the first")
	}
}

// newTestAccountScope returns a fresh random account scope, as the Node's
// tenant.NewID gives a fresh tenant.
func newTestAccountScope() host.AccountScope {
	var scope host.AccountScope
	if _, err := rand.Read(scope[:]); err != nil {
		panic(err)
	}
	return scope
}

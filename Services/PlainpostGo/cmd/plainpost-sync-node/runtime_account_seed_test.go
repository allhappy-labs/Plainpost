package main

import (
	"context"
	"errors"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type recordingRuntimeAccountSeeder struct {
	accounts []identity.AccountID
	err      error
}

func (seeder *recordingRuntimeAccountSeeder) EnsureAccount(_ context.Context, account identity.AccountID) error {
	seeder.accounts = append(seeder.accounts, account)
	return seeder.err
}

func TestSeedActivatedRuntimeAccountUsesOnlyValidatedEnrollmentAccount(t *testing.T) {
	seeder := &recordingRuntimeAccountSeeder{}
	if err := seedActivatedRuntimeAccount(context.Background(), seeder, "11111111-1111-4111-8111-111111111111"); err != nil {
		t.Fatal(err)
	}
	if len(seeder.accounts) != 1 || seeder.accounts[0].String() != "11111111-1111-4111-8111-111111111111" {
		t.Fatal("validated enrollment account was not seeded exactly once")
	}
	for _, raw := range []string{"", "not-an-account"} {
		before := len(seeder.accounts)
		if err := seedActivatedRuntimeAccount(context.Background(), seeder, raw); err == nil || len(seeder.accounts) != before {
			t.Fatalf("invalid enrollment account %q reached runtime repository", raw)
		}
	}
	seeder.err = errors.New("database unavailable")
	if err := seedActivatedRuntimeAccount(context.Background(), seeder, "22222222-2222-4222-8222-222222222222"); err == nil {
		t.Fatal("runtime account seed failure was ignored")
	}
}

func TestNodeRequestAudienceUsesCanonicalConfiguredTLSEndpoint(t *testing.T) {
	audience, err := nodeRequestAudience("https://node-one.private-beta.ts.net:8443")
	if err != nil || audience != "node-one.private-beta.ts.net:8443" {
		t.Fatalf("audience = %q, %v", audience, err)
	}
	for _, value := range []string{"", "http://node.test:8443", "https://node.test", "https://node.test:8443/path"} {
		if _, err := nodeRequestAudience(value); err == nil {
			t.Fatalf("unsafe endpoint %q supplied request audience", value)
		}
	}
}

package main

import (
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
)

// NL-8: a secret store's link gate is dropped with the store, so the process does not keep one for every tenant
// activation it ever ran.
func TestCentralLinkGateIsForgottenWithItsStore(t *testing.T) {
	store := &secrets.PostgresSecretStore{}
	gate := centralLinkGate(store)
	if centralLinkGate(store) != gate {
		t.Fatal("a store has two gates")
	}
	forgetCentralLinkGate(store)
	if _, kept := centralLinkGates.Load(store); kept {
		t.Fatal("the gate outlived its store")
	}
}

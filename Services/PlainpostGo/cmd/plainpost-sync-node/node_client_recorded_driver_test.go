package main

import (
	"context"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

type recordedDriverProbe struct {
	*nodeClientAPIServiceStub
	started []context.Context
}

func (probe *recordedDriverProbe) StartRecordedDriver(ctx context.Context) {
	probe.started = append(probe.started, ctx)
}

// The published generation's recorded-mutation driver starts from the
// configured context, detached from its cancellation but not its tenant, and
// a replacement's (of the same tenant; TestReplaceMutationKeepsTheConfiguredTenant
// covers another tenant's) also from the configured context. Without a
// context no driver starts.
func TestRecordedDriverStartsWithTheConfiguredTenant(t *testing.T) {
	id := tenant.NewID()
	configured, cancel := context.WithCancel(tenant.WithID(context.Background(), id))
	probe := &recordedDriverProbe{nodeClientAPIServiceStub: &nodeClientAPIServiceStub{}}
	api := newNodeClientAPI(nodeClientAPIDependencies{Context: configured, Reads: probe, Controls: probe, Mutation: probe})
	cancel()
	if len(probe.started) != 1 {
		t.Fatalf("driver starts = %d, want 1", len(probe.started))
	}
	if got, ok := tenant.IDFrom(probe.started[0]); !ok || got != id {
		t.Fatalf("driver context tenant = %v, %t; want %v", got, ok, id)
	}

	replacementID := id
	replacement := &recordedDriverProbe{nodeClientAPIServiceStub: &nodeClientAPIServiceStub{}}
	err := api.ReplaceMutation(tenant.WithID(context.Background(), replacementID), func(context.Context) error { return nil }, func(context.Context) (clientapi.HTTPService, error) { return replacement, nil })
	if err != nil {
		t.Fatal(err)
	}
	if len(replacement.started) != 1 {
		t.Fatalf("replacement driver starts = %d, want 1", len(replacement.started))
	}
	if got, ok := tenant.IDFrom(replacement.started[0]); !ok || got != replacementID {
		t.Fatalf("replacement driver context tenant = %v, %t; want %v", got, ok, replacementID)
	}

	untenanted := &recordedDriverProbe{nodeClientAPIServiceStub: &nodeClientAPIServiceStub{}}
	newNodeClientAPI(nodeClientAPIDependencies{Reads: untenanted, Controls: untenanted, Mutation: untenanted})
	if len(untenanted.started) != 0 {
		t.Fatalf("driver started without a context (%d starts)", len(untenanted.started))
	}
}

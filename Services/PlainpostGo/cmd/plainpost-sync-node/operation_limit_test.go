package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
)

// Each tenant node's platform builds its own provider-operation bucket, and nothing
// else holds it: when the tenant's lease ends and its node is dropped, so is its bucket,
// and a process that has served many tenants keeps none for the ones it let go.
func TestBucketsDropWithTheLease(t *testing.T) {
	cfg := config.Config{SendingLimits: config.SendingLimits{ProviderOpsPerMinute: 1, ProviderOpsBurst: 1, ProviderOpsWait: time.Millisecond}}
	first, second := newNodePlatformFor(nil, false, nodeSendingLimits(cfg, nil)), newNodePlatformFor(nil, false, nodeSendingLimits(cfg, nil))
	a, b := platformOperationLimit(first), platformOperationLimit(second)
	if a == nil || b == nil || a == b {
		t.Fatalf("tenant nodes share or lack a bucket: %p %p", a, b)
	}
	if err := a.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := a.Wait(context.Background()); !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("a spent bucket: %v", err)
	}
	if err := b.Wait(context.Background()); err != nil {
		t.Fatalf("another tenant's bucket was spent: %v", err)
	}
	// Off unless set: a self-hosted Node builds none.
	if off := platformOperationLimit(newNodePlatformFor(nil, false, nodeSendingLimits(config.Config{}, nil))); off != nil {
		t.Fatalf("an unset limit built a bucket")
	}
}

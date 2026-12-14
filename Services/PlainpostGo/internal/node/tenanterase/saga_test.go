package tenanterase

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/tenantkeystest"
)

// scriptedDestroy returns its errors in order, then nil.
type scriptedDestroy struct {
	tenantkeys.Provider
	errs    []error
	forgets int
}

func (k *scriptedDestroy) Destroy(ctx context.Context, id tenant.ID) error {
	if len(k.errs) > 0 {
		err := k.errs[0]
		k.errs = k.errs[1:]
		return err
	}
	return k.Provider.Destroy(ctx, id)
}

func (k *scriptedDestroy) Forget(id tenant.ID) {
	k.forgets++
	k.Provider.Forget(id)
}

// The Node's destroyer is done only when Destroy returns nil; any error,
// ErrDestroyed included, is not done.
func TestNodeKeyDestroyerIsDoneOnlyOnNil(t *testing.T) {
	ctx := context.Background()
	id := tenant.NewID()
	keys := &scriptedDestroy{Provider: tenantkeystest.NewEphemeral(), errs: []error{tenantkeys.ErrUnavailable, tenantkeys.ErrDestroyed, errors.New("transit 503")}}
	destroyer := NodeKeyDestroyer(keys)
	for range 3 {
		done, err := destroyer.DestroyTenantKey(ctx, id)
		if done || err == nil {
			t.Fatalf("DestroyTenantKey = %t, %v; want not done with the error", done, err)
		}
	}
	if keys.forgets != 0 {
		t.Fatal("a failed destroy forgot the key")
	}
	done, err := destroyer.DestroyTenantKey(ctx, id)
	if !done || err != nil || keys.forgets != 1 {
		t.Fatalf("DestroyTenantKey once Destroy returns nil = %t, %v (forgets %d)", done, err, keys.forgets)
	}
}

// The gauge's only label is the stage.
func TestSagaMetricsCarryOnlyTheStage(t *testing.T) {
	saga := &Saga{}
	saga.keyOverdue.Store(2)
	saga.purgeOverdue.Store(1)
	metrics := string(saga.Metrics())
	want := "# HELP plainpost_node_tenant_erase_overdue Overdue tenant erases in the cell, by stage; every process reports the same count, so aggregate with max.\n# TYPE plainpost_node_tenant_erase_overdue gauge\nplainpost_node_tenant_erase_overdue{stage=\"key\"} 2\nplainpost_node_tenant_erase_overdue{stage=\"purge\"} 1\n"
	if metrics != want {
		t.Fatalf("metrics = %q", metrics)
	}
	if strings.Count(metrics, "{") != 2 || strings.Count(metrics, `stage="`) != 2 {
		t.Fatalf("metrics carry another label: %q", metrics)
	}
}

func TestRunOnceRefusesAnUnconfiguredSaga(t *testing.T) {
	if _, err := (&Saga{}).RunOnce(context.Background()); err == nil {
		t.Fatal("an unconfigured saga ran")
	}
}

// A failed purge logs its step and a fixed error class, never the error's
// text.
func TestPurgeFailureNamesTheStepAndClass(t *testing.T) {
	for _, c := range []struct {
		err          error
		stage, class string
	}{
		{&purgeError{stage: purgeStageDeleteNamespace, err: fmt.Errorf("wrapped: %w", attachment.ErrCorrupt)}, "delete_namespace", "attachment_corrupt"},
		{&purgeError{stage: purgeStageDeleteTenant, err: &pgconn.PgError{Code: "42P01", Message: "relation \"secret\" does not exist"}}, "delete_tenant", "sqlstate_42P01"},
		{&purgeError{stage: purgeStageDeleteTenant, err: &pgconn.PgError{Code: "/tmp/x"}}, "delete_tenant", "sqlstate_invalid"},
		{&purgeError{stage: purgeStageOpenStore, err: errors.New("/var/lib/tenant-path")}, "open_store", "other"},
		{errors.New("bare"), "unknown", "other"},
	} {
		stage, class := purgeFailure(c.err)
		if stage != c.stage || class != c.class {
			t.Errorf("purgeFailure(%v) = %s, %s; want %s, %s", c.err, stage, class, c.stage, c.class)
		}
	}
}

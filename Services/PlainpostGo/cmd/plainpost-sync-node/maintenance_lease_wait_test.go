package main

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/lifecycle"
)

var fastMaintenanceLeaseWait = maintenanceLeaseWait{poll: 10 * time.Millisecond, budget: 5 * time.Second}

func holdMaintenanceLease(t *testing.T, path string) *lifecycle.MaintenanceLease {
	t.Helper()
	lease, err := lifecycle.AcquireMaintenanceLease(context.Background(), path)
	if err != nil {
		t.Fatalf("hold maintenance lease = %v", err)
	}
	t.Cleanup(func() { _ = lease.Release() })
	return lease
}

func TestStartupMaintenanceLeaseWaitsForOperationsCommand(t *testing.T) {
	path := filepath.Join(t.TempDir(), "maintenance.lock")
	held := holdMaintenanceLease(t, path)
	released := make(chan struct{})
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = held.Release()
		close(released)
	}()
	lease, err := acquireStartupMaintenanceLease(context.Background(), path, fastMaintenanceLeaseWait)
	if err != nil {
		t.Fatalf("startup lease after the operations command released it = %v", err)
	}
	defer lease.Release()
	select {
	case <-released:
	default:
		t.Fatal("startup took the lease while another process still held it")
	}
}

func TestStartupMaintenanceLeaseBudgetExhaustionRequiresRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "maintenance.lock")
	holdMaintenanceLease(t, path)
	started := time.Now()
	_, err := acquireStartupMaintenanceLease(context.Background(), path, maintenanceLeaseWait{poll: 10 * time.Millisecond, budget: 60 * time.Millisecond})
	if err == nil {
		t.Fatal("startup took a held lease")
	}
	if !errors.Is(err, errMaintenanceLockWaitExpired) || !errors.Is(err, lifecycle.ErrMaintenanceLocked) {
		t.Fatalf("budget exhaustion = %v, want errMaintenanceLockWaitExpired wrapping ErrMaintenanceLocked", err)
	}
	if !requiresProcessRestart(err) {
		t.Fatal("budget exhaustion is not restart-class; the Node would stay down until a manual restart")
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("wait overran its budget: %s", elapsed)
	}
}

func TestStartupMaintenanceLeaseWaitHonorsCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "maintenance.lock")
	holdMaintenanceLease(t, path)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := acquireStartupMaintenanceLease(ctx, path, maintenanceLeaseWait{poll: 10 * time.Millisecond, budget: time.Hour})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("canceled wait = %v, want the context error", err)
	}
	if requiresProcessRestart(err) {
		t.Fatal("a canceled startup asked for a restart")
	}
}

func TestInitializeNodeWaitsForHeldMaintenanceLease(t *testing.T) {
	cfg, pool := preparedStartupNode(t)
	defer pool.Close()
	previous := defaultMaintenanceLeaseWait
	defaultMaintenanceLeaseWait = fastMaintenanceLeaseWait
	t.Cleanup(func() { defaultMaintenanceLeaseWait = previous })
	held := holdMaintenanceLease(t, filepath.Join(cfg.DataDir, "maintenance.lock"))
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = held.Release()
	}()
	resources, err := initializeNode(context.Background(), cfg)
	if err != nil {
		t.Fatalf("initialize while an operations command held the lease = %v", err)
	}
	if err := resources.Close(); err != nil {
		t.Fatal(err)
	}
}

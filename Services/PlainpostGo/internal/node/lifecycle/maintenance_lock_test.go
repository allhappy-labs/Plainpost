package lifecycle

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestMaintenanceLeaseRefusesLiveOwnerAndAllowsReleasedOwner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "restore.lock")
	first, err := AcquireMaintenanceLease(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Release()
	if _, err := AcquireMaintenanceLease(context.Background(), path); !errors.Is(err, ErrMaintenanceLocked) {
		t.Fatalf("second owner error = %v, want ErrMaintenanceLocked", err)
	}
	if err := first.Release(); err != nil {
		t.Fatal(err)
	}
	second, err := AcquireMaintenanceLease(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Release(); err != nil {
		t.Fatal(err)
	}
}

func TestMaintenanceLeaseReclaimsStaleUnlockedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "restore.lock")
	if err := os.WriteFile(path, []byte("stale\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	lease, err := AcquireMaintenanceLease(context.Background(), path)
	if err != nil {
		t.Fatalf("stale lock was not reclaimed: %v", err)
	}
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
}

func TestMaintenanceLeaseAllowsOnlyOneConcurrentOwner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "restore.lock")
	const contenders = 16
	start := make(chan struct{})
	// Every owner keeps its lease until all contenders have attempted, so a
	// later attempt cannot succeed merely because an earlier owner already
	// released (on tmpfs the marker fsync is instant and the goroutines
	// otherwise run one after another).
	attempted := make(chan struct{})
	results := make(chan error, contenders)
	var tried, group sync.WaitGroup
	tried.Add(contenders)
	for range contenders {
		group.Add(1)
		go func() {
			defer group.Done()
			<-start
			lease, err := AcquireMaintenanceLease(context.Background(), path)
			results <- err
			tried.Done()
			if err == nil {
				<-attempted
				_ = lease.Release()
			}
		}()
	}
	close(start)
	tried.Wait()
	close(attempted)
	group.Wait()
	close(results)
	owners := 0
	for err := range results {
		if err == nil {
			owners++
		} else if !errors.Is(err, ErrMaintenanceLocked) {
			t.Fatalf("concurrent owner error = %v", err)
		}
	}
	if owners != 1 {
		t.Fatalf("concurrent owners = %d, want 1", owners)
	}
}

func TestMaintenanceLeaseKeepsStableInodeAcrossRelease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "restore.lock")
	lease, err := AcquireMaintenanceLease(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("lock marker removed during release: %v", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("lock marker metadata = %v, want regular 0600", info.Mode())
	}
}

func TestMaintenanceLeaseContendsAcrossProcessesAndReclaimsAfterCrash(t *testing.T) {
	path := filepath.Join(t.TempDir(), "restore.lock")
	command := exec.Command(os.Args[0], "-test.run=TestMaintenanceLeaseHelperProcess", "--", path)
	command.Env = append(os.Environ(), "PLAINPOST_MAINTENANCE_LOCK_HELPER=1")
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(stdout)
	line, err := reader.ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "locked" {
		_ = command.Process.Kill()
		_ = command.Wait()
		t.Fatalf("child lock handshake = %q/%v", line, err)
	}
	if _, err := AcquireMaintenanceLease(context.Background(), path); !errors.Is(err, ErrMaintenanceLocked) {
		t.Fatalf("cross-process acquisition error = %v, want ErrMaintenanceLocked", err)
	}
	if err := command.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := command.Wait(); err == nil {
		t.Fatal("child process unexpectedly exited cleanly")
	}
	lease, err := AcquireMaintenanceLease(context.Background(), path)
	if err != nil {
		t.Fatalf("lock was not released by crashed child: %v", err)
	}
	defer lease.Release()
}

func TestMaintenanceLeaseHelperProcess(t *testing.T) {
	if os.Getenv("PLAINPOST_MAINTENANCE_LOCK_HELPER") != "1" {
		return
	}
	if len(os.Args) < 2 {
		os.Exit(2)
	}
	lease, err := AcquireMaintenanceLease(context.Background(), os.Args[len(os.Args)-1])
	if err != nil {
		os.Exit(3)
	}
	_ = lease
	_, _ = os.Stdout.WriteString("locked\n")
	select {}
}

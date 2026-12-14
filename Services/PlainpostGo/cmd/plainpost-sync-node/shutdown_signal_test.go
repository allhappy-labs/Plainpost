package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

const shutdownSignalHelperEnv = "PLAINPOST_TEST_SHUTDOWN_SIGNAL_HELPER"

// TestShutdownSignalHelperProcess is the child of
// TestSecondSignalForcesExitDuringShutdown: a shutdown that drains for far longer
// than the test waits.
func TestShutdownSignalHelperProcess(t *testing.T) {
	if os.Getenv(shutdownSignalHelperEnv) != "1" {
		t.Skip("helper process only")
	}
	ctx, stop := notifyShutdownContext(context.Background())
	defer stop()
	fmt.Println("ready")
	<-ctx.Done()
	fmt.Println("draining")
	time.Sleep(time.Minute)
	os.Exit(0)
}

// OPS-4: the first SIGINT starts the graceful shutdown; a second one ends the
// process at once instead of being swallowed for the whole drain.
func TestSecondSignalForcesExitDuringShutdown(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestShutdownSignalHelperProcess$", "-test.count=1")
	cmd.Env = append(os.Environ(), shutdownSignalHelperEnv+"=1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	lines := make(chan string, 8)
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			lines <- strings.TrimSpace(scanner.Text())
		}
		close(lines)
	}()
	waitLine := func(want string) {
		t.Helper()
		deadline := time.After(10 * time.Second)
		for {
			select {
			case line, ok := <-lines:
				if !ok {
					t.Fatalf("helper exited before printing %q", want)
				}
				if line == want {
					return
				}
			case <-deadline:
				t.Fatalf("helper did not print %q", want)
			}
		}
	}
	waitLine("ready")
	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	waitLine("draining")
	// The handler is removed right after ctx ends; give that goroutine a moment.
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	deadline := time.After(10 * time.Second)
	for {
		if err := cmd.Process.Signal(syscall.SIGINT); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Fatal(err)
		}
		select {
		case err := <-exited:
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) {
				t.Fatalf("helper exit = %v, want killed by the second signal", err)
			}
			status, ok := exitErr.Sys().(syscall.WaitStatus)
			if !ok || !status.Signaled() || status.Signal() != syscall.SIGINT {
				t.Fatalf("helper exit status = %v, want terminated by SIGINT", exitErr)
			}
			return
		case <-time.After(200 * time.Millisecond):
		case <-deadline:
			t.Fatal("a second SIGINT did not end the process during shutdown")
		}
	}
}

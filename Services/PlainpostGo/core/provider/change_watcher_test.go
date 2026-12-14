package provider

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func countCommands(commands []string, name string) int {
	count := 0
	for _, command := range commands {
		if strings.EqualFold(command, name) || strings.HasPrefix(strings.ToUpper(command), strings.ToUpper(name)+" ") {
			count++
		}
	}
	return count
}

func waitForServer(t *testing.T, server *steadyServer, what string, condition func(commands []string, logins int) bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		commands, _, logins, _, _ := server.stats()
		if condition(commands, logins) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s; commands %q", what, commands)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// A change watcher IDLEs on a connection of its own, with the session's
// credential: the session's own connection goes on syncing meanwhile, and
// new mail ends the watcher's wait at once.
func TestChangeWatcherIdlesBesideTheSessionsConnection(t *testing.T) {
	server := newSteadyServer(t, true, true)
	server.add(3, 100)
	session, mailbox := server.open(t)
	cursor, _ := syncToEnd(t, session, SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 100})
	server.reset()
	opener, ok := session.(ChangeWatcherOpener)
	if !ok {
		t.Fatalf("%T opens no change watcher", session)
	}
	watcher, err := opener.OpenChangeWatcher()
	if err != nil {
		t.Fatalf("OpenChangeWatcher() = %v", err)
	}
	defer watcher.Close()

	type result struct {
		signal ChangeSignal
		err    error
	}
	done := make(chan result, 1)
	go func() {
		signal, err := watcher.WaitForChange(context.Background(), ChangeRequest{Mailbox: mailbox, Cursor: cursor, MaximumWait: 30 * time.Second})
		done <- result{signal, err}
	}()
	waitForServer(t, server, "the watcher's IDLE", func(commands []string, logins int) bool {
		return logins == 1 && countCommands(commands, "IDLE") == 1
	})

	syncDone := make(chan error, 1)
	go func() {
		_, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncIncremental, Cursor: cursor, PageSize: 100})
		syncDone <- err
	}()
	select {
	case err := <-syncDone:
		if err != nil {
			t.Fatalf("Synchronize() beside the watcher = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the session's sync waited for the watcher's IDLE")
	}

	server.add(1, 100)
	select {
	case got := <-done:
		if got.err != nil || got.signal.Kind != SignalProviderChange || got.signal.Mailbox != mailbox {
			t.Fatalf("watcher WaitForChange() = %#v, %v; want a provider change", got.signal, got.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("new mail did not end the watcher's IDLE")
	}
	if _, _, logins, _, _ := server.stats(); logins != 1 {
		t.Fatalf("logins = %d, want one for the watcher and none for the session", logins)
	}
}

// Closing the session closes its watchers: a wait in progress ends and no
// watcher opens afterwards.
func TestChangeWatcherClosesWithItsSession(t *testing.T) {
	server := newSteadyServer(t, true, true)
	server.add(2, 100)
	session, mailbox := server.open(t)
	cursor, _ := syncToEnd(t, session, SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 100})
	server.reset()
	watcher, err := session.(ChangeWatcherOpener).OpenChangeWatcher()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := watcher.WaitForChange(context.Background(), ChangeRequest{Mailbox: mailbox, Cursor: cursor, MaximumWait: 30 * time.Second})
		done <- err
	}()
	waitForServer(t, server, "the watcher's IDLE", func(commands []string, _ int) bool { return countCommands(commands, "IDLE") == 1 })
	if err := session.Close(); err != nil {
		t.Fatalf("Close() = %v", err)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("the watcher's wait succeeded after its session closed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("closing the session did not end the watcher's wait")
	}
	if _, err := session.(ChangeWatcherOpener).OpenChangeWatcher(); err == nil {
		t.Fatal("a closed session opened a watcher")
	}
	if err := watcher.Close(); err != nil {
		t.Fatalf("closing a watcher twice = %v", err)
	}
}

// Without IDLE a second connection would only poll, which finds nothing
// sooner: no watcher opens, also before the session has logged in once.
func TestChangeWatcherNeedsIdle(t *testing.T) {
	server := newSteadyServer(t, true, false)
	server.add(1, 100)
	session, mailbox := server.open(t)
	var providerErr *ProviderError
	if _, err := session.(ChangeWatcherOpener).OpenChangeWatcher(); !errors.As(err, &providerErr) || providerErr.Tag != TagUnsupported {
		t.Fatalf("OpenChangeWatcher() before a login = %v, want unsupported", err)
	}
	syncToEnd(t, session, SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 100})
	if _, err := session.(ChangeWatcherOpener).OpenChangeWatcher(); !errors.As(err, &providerErr) || providerErr.Tag != TagUnsupported {
		t.Fatalf("OpenChangeWatcher() without IDLE = %v, want unsupported", err)
	}
}

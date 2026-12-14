package calendar

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/calendarsqlite"
)

type refusingCalendarDelete struct {
	*memoryVault
	called chan struct{}
}

func (v refusingCalendarDelete) Delete(context.Context, host.SecretRef) error {
	close(v.called)
	return errors.New("vault temporarily unavailable")
}
func TestCalendarRetiredPasswordRetry(t *testing.T) {
	w := newWorld(t)
	conn := w.configureCalDAV("setup")
	called := make(chan struct{})
	w.engine.cfg.Secrets = refusingCalendarDelete{w.vault, called}
	_, err := w.engine.Disconnect(context.Background(), DisconnectRequest{AccountID: testAccountID, OperationID: "disconnect", ConnectionID: conn, ExpectedGeneration: 1})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-called:
	case <-time.After(time.Second):
		t.Fatal("no delete")
	}
	w.engine.cfg.Secrets = w.vault
	w.restart()
	w.pass()
	if n := w.vault.calendarSecrets(); n != 0 {
		t.Fatalf("%d orphaned passwords after vault recovered and engine restarted", n)
	}
}

func TestCalendarRemoveAccountKeepsCleanupKeysUntilVaultConfirms(t *testing.T) {
	w := newWorld(t)
	w.configureCalDAV("setup")
	w.engine.cfg.Secrets = refusingCalendarDelete{w.vault, make(chan struct{})}
	if err := w.engine.RemoveAccount(context.Background(), testAccountID); err == nil {
		t.Fatal("removal succeeded without deleting the password")
	}
	rows, err := w.store.Connections(context.Background(), w.engine.accountID(testAccountID))
	if err != nil || len(rows) != 1 {
		t.Fatalf("lost cleanup keys: %v %v", rows, err)
	}
	w.engine.cfg.Secrets = w.vault
	if err := w.engine.RemoveAccount(context.Background(), testAccountID); err != nil {
		t.Fatal(err)
	}
	if n := w.vault.calendarSecrets(); n != 0 {
		t.Fatalf("kept %d passwords", n)
	}
	rows, err = w.store.Connections(context.Background(), w.engine.accountID(testAccountID))
	if err != nil || len(rows) != 0 {
		t.Fatalf("kept account rows: %v %v", rows, err)
	}
}

// P7-u3 review: EraseAccount (account deletion) takes the connection rows retryRetiredCredentials would find, and the
// account leaves the registry, so a refused background delete followed by a restart orphaned the password. The store
// keeps the retired secret until the host confirms its deletion.
func TestCalendarErasedAccountPasswordIsRetriedAfterRestart(t *testing.T) {
	w := newWorld(t)
	w.configureCalDAV("setup")
	called := make(chan struct{})
	w.engine.cfg.Secrets = refusingCalendarDelete{w.vault, called}
	if err := w.engine.EraseAccount(context.Background(), testAccountID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-called:
	case <-time.After(time.Second):
		t.Fatal("no delete")
	}
	w.engine.cfg.Secrets = w.vault
	w.restart()
	if retired, err := w.store.RetiredSecrets(context.Background(), 10); err != nil || len(retired) != 1 || retired[0].DeviceAccount != testAccountID {
		t.Fatalf("retired secret not kept across the restart: %v %v", retired, err)
	}
	w.pass()
	if n := w.vault.calendarSecrets(); n != 0 {
		t.Fatalf("%d orphaned passwords after account erasure, vault recovery and restart", n)
	}
	if retired, err := w.store.RetiredSecrets(context.Background(), 10); err != nil || len(retired) != 0 {
		t.Fatalf("retired secret kept after the host deleted it: %v %v", retired, err)
	}
}

// The background delete that succeeds forgets the record.
func TestCalendarErasedAccountPasswordRecordFollowsTheHost(t *testing.T) {
	w := newWorld(t)
	w.configureCalDAV("setup")
	if err := w.engine.EraseAccount(context.Background(), testAccountID); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		retired, err := w.store.RetiredSecrets(context.Background(), 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(retired) == 0 && w.vault.calendarSecrets() == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after a successful delete: %d records, %d passwords", len(retired), w.vault.calendarSecrets())
		}
		time.Sleep(10 * time.Millisecond)
	}

}

// selectiveCalendarDelete refuses the deletion of any secret whose ref names a blocked connection.
type selectiveCalendarDelete struct {
	*memoryVault
	mu      *sync.Mutex
	blocked map[string]bool
}

func (v selectiveCalendarDelete) Delete(ctx context.Context, ref host.SecretRef) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	name := fmt.Sprintf("%+v", ref)
	for id, blocked := range v.blocked {
		if blocked && strings.Contains(name, id) {
			return errors.New("vault refuses this one")
		}
	}
	return v.memoryVault.Delete(ctx, ref)
}

// R7 N2: retired secrets the host keeps refusing to delete don't starve the ones after them: each pass takes the next
// batch (a rotating cursor), so a later secret is deleted within a few passes.
func TestCalendarRetiredSecretsRotateAcrossPasses(t *testing.T) {
	saved := retiredSecretsBatch
	retiredSecretsBatch = 2
	t.Cleanup(func() { retiredSecretsBatch = saved })
	w := newWorld(t)
	ids := []string{w.configureCalDAV("setup-1"), w.configureCalDAV("setup-2"), w.configureCalDAV("setup-3")}
	slices.Sort(ids)
	vault := selectiveCalendarDelete{w.vault, &sync.Mutex{}, map[string]bool{ids[0]: true, ids[1]: true, ids[2]: true}}
	w.engine.cfg.Secrets = vault
	if err := w.engine.EraseAccount(context.Background(), testAccountID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond) // the background deletes, all refused
	vault.mu.Lock()
	vault.blocked[ids[2]] = false // the first two keep failing for good
	vault.mu.Unlock()
	for range 3 {
		w.pass()
	}
	retired, err := w.store.RetiredSecrets(context.Background(), 10)
	if err != nil || len(retired) != 2 || string(retired[0].Connection) != ids[0] || string(retired[1].Connection) != ids[1] {
		t.Fatalf("retired %+v %v: want only the two refused ones left", retired, err)
	}
}

// R7 review S2: RemoveAccount with deleteSecrets erases the account from a kept calendar file too; a CalDAV connection
// only that file still names has its password retired, not dropped with the row.
func TestCalendarRemoveAccountRetiresAKeptFilesPasswords(t *testing.T) {
	w := newWorld(t)
	w.configureCalDAV("setup")
	ctx := context.Background()
	w.engine.Detach(ctx)
	_ = w.store.Close()
	file := filepath.Join(w.dir, store.CalendarFileName)
	saved, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	// The connection leaves main without its password (the kept file below is the only row naming it).
	plain, err := calendarsqlite.Open(ctx, w.dir, store.Writer, calendarsqlite.Options{Epoch: "epoch-1", Mail: w.mail, Now: w.clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	if err := plain.EraseAccount(ctx, w.engine.accountID(testAccountID), testAccountID); err != nil {
		t.Fatal(err)
	}
	retired, err := plain.RetiredSecrets(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range retired {
		if err := plain.ForgetRetiredSecret(ctx, r.DeviceAccount, r.Connection); err != nil {
			t.Fatal(err)
		}
	}
	_ = plain.Close()
	if err := os.WriteFile(file+".failed-1", saved, 0o600); err != nil {
		t.Fatal(err)
	}
	w.engine = w.newEngine()
	w.open("epoch-1", false)
	if n := w.vault.calendarSecrets(); n != 1 {
		t.Fatalf("setup: %d passwords", n)
	}
	if err := w.engine.RemoveAccount(ctx, testAccountID); err != nil {
		t.Fatal(err)
	}
	if n, err := w.store.FailedFileErasures(ctx); err != nil || n != 0 {
		t.Fatalf("pending erasures %d %v", n, err)
	}
	w.pass()
	if n := w.vault.calendarSecrets(); n != 0 {
		t.Fatalf("%d orphaned passwords of the kept file's connection", n)
	}
}

// slowGrantDelete is an Accounts whose grant deletion waits for the host (release) and says when it ended.
type slowGrantDelete struct {
	Accounts
	started chan struct{}
	release chan struct{}
	ended   atomic.Bool
}

func (s *slowGrantDelete) DeleteGoogleCalendarGrant(context.Context, string) error {
	close(s.started)
	<-s.release
	s.ended.Store(true)
	return nil
}

// EraseAccount's grant deletion runs in the background, and Join (the core's close) waits for it and refuses more: no
// deletion asks the host after the close, and none outlives it.
func TestCalendarJoinWaitsForABackgroundGrantDeletion(t *testing.T) {
	w := newWorld(t)
	w.configureCalDAV("setup")
	slow := &slowGrantDelete{Accounts: w.engine.cfg.Accounts, started: make(chan struct{}), release: make(chan struct{})}
	w.engine.cfg.Accounts = slow
	if err := w.engine.EraseAccount(context.Background(), testAccountID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-slow.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the grant deletion never started")
	}
	joined := make(chan struct{})
	go func() {
		w.engine.Join(context.Background())
		close(joined)
	}()
	select {
	case <-joined:
		t.Fatal("Join returned while a background deletion still waited on the host")
	case <-time.After(100 * time.Millisecond):
	}
	close(slow.release)
	select {
	case <-joined:
	case <-time.After(5 * time.Second):
		t.Fatal("Join never returned after the deletion ended")
	}
	if !slow.ended.Load() {
		t.Fatal("Join returned before the deletion ended")
	}
	// Refused after Join: a second erasure starts no deletion.
	ran := false
	w.engine.background("test", func() { ran = true })
	time.Sleep(20 * time.Millisecond)
	if ran {
		t.Fatal("background work started after Join")
	}
}

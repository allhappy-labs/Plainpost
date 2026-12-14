package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/backup"
	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
	"github.com/allhappy-labs/plainpost/services/internal/node/lifecycle"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/jackc/pgx/v5"
)

func TestRunNodeListenerExitCancelsRestoreFactory(t *testing.T) {
	listenerFailure := errors.New("restore factory listener failure")
	factoryEntered := make(chan struct{})
	factoryRelease := make(chan struct{})
	factoryCanceled := make(chan error, 1)
	factoryDone := make(chan struct{})
	var gateReadyCalls atomic.Int32
	runtime := &recordingRuntime{}
	resources := nodeResources{runtime: runtime}
	factory := func(ctx context.Context, _ nodeResources) restoreReadiness {
		close(factoryEntered)
		select {
		case <-ctx.Done():
			factoryCanceled <- ctx.Err()
			close(factoryDone)
			return startupFailure{err: ctx.Err()}
		case <-factoryRelease:
			return readinessFunc(func(context.Context) error {
				gateReadyCalls.Add(1)
				return errors.New("factory unexpectedly completed")
			})
		}
	}
	cfg := config.Config{ClientAddress: "client", AdminAddress: "admin", MetricsAddress: "metrics"}
	clientServer := make(chan *http.Server, 1)
	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	listenersReleased := make(chan struct{})
	defer close(listenersReleased)
	done := make(chan error, 1)
	go func() {
		done <- runNodeWithRestoreGateAndAuth(runCtx, cfg,
			func(context.Context, config.Config) (nodeResources, error) { return resources, nil },
			func(server *http.Server, _ config.Config, _ bool) error {
				if server.Addr == cfg.ClientAddress {
					clientServer <- server
					<-factoryEntered
					return listenerFailure
				}
				// Return only once the run shuts the servers down. Returning when
				// the canceled factory finishes could put this ErrServerClosed on
				// the listener error channel before the client listener's failure.
				shutDown := make(chan struct{})
				server.RegisterOnShutdown(func() { close(shutDown) })
				<-factoryEntered
				select {
				case <-shutDown:
				case <-listenersReleased:
				}
				return http.ErrServerClosed
			}, factory, false)
	}()

	select {
	case err := <-factoryCanceled:
		if !errors.Is(err, context.Canceled) {
			close(factoryRelease)
			t.Fatalf("restore factory context error = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		close(factoryRelease)
		select {
		case <-done:
		case <-time.After(time.Second):
			cancelRun()
		}
		t.Fatal("listener exit did not cancel the restore factory context")
	}
	if err := <-done; !errors.Is(err, listenerFailure) {
		t.Fatalf("runNodeWithRestoreGateAndAuth error = %v, want listener failure", err)
	}
	if got := gateReadyCalls.Load(); got != 0 {
		t.Fatalf("restore gate Ready calls = %d, want 0", got)
	}
	if runtime.started() {
		t.Fatal("runtime started after listener exit canceled restore construction")
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	response := httptest.NewRecorder()
	(<-clientServer).Handler.ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("client admission status = %d, want %d", response.Code, http.StatusServiceUnavailable)
	}
}

func TestRunNodeWithRestoreGateSkipsCanceledRestoreFactory(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var factoryCalls atomic.Int32
	err := runNodeWithRestoreGateAndAuth(ctx,
		config.Config{ClientAddress: "client", AdminAddress: "admin", MetricsAddress: "metrics"},
		func(context.Context, config.Config) (nodeResources, error) {
			return nodeResources{runtime: &recordingRuntime{}}, nil
		},
		func(*http.Server, config.Config, bool) error { return http.ErrServerClosed },
		func(context.Context, nodeResources) restoreReadiness {
			factoryCalls.Add(1)
			return alwaysReady{}
		}, false)
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled startup error = %v, want nil or context cancellation", err)
	}
	if got := factoryCalls.Load(); got != 0 {
		t.Fatalf("restore factory calls = %d, want 0", got)
	}
}

type cancelingInstallationStateReader struct {
	cancel context.CancelFunc
}

func (reader cancelingInstallationStateReader) Load(context.Context) (enrollment.InstallationState, error) {
	reader.cancel()
	return enrollment.InstallationState{}, errors.New("normalized installation failure")
}

func TestProductionNodeOperationsForAccountPreservesCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	operations := &productionNodeOperations{
		installation: cancelingInstallationStateReader{cancel: cancel},
		byAccount:    make(map[identity.AccountID]*clientapi.CoordinatorOperations),
	}
	if _, err := operations.forAccount(ctx, identity.AccountID{1}); !errors.Is(err, context.Canceled) {
		t.Fatalf("forAccount error = %v, want context.Canceled", err)
	}
}

func TestProductionRestoreReadinessConstructorCancelsHeldInstallationLock(t *testing.T) {
	cfg, monitor := preparedStartupNode(t)
	cfg.BackupRoot = filepath.Join(t.TempDir(), "backups")
	cfg.CentralAPIURL = "https://central.tailnet.ts.net:18081"
	resources, err := initializeNode(context.Background(), cfg)
	if err != nil {
		t.Fatalf("initialize production constructor resources: %v", err)
	}
	installation, err := enrollment.NewPostgresInstallationStateStore(resources.secretStore)
	if err != nil {
		resources.Close()
		t.Fatalf("open installation state: %v", err)
	}
	if _, err := installation.LoadOrInitialize(context.Background()); err != nil {
		resources.Close()
		t.Fatalf("seed installation state: %v", err)
	}
	type blockerSetup struct {
		tx  pgx.Tx
		pid int32
		err error
	}
	blockerReady := make(chan blockerSetup, 1)
	constructorResult := make(chan error, 1)
	blockedObserved := make(chan struct{})
	releaseListeners := make(chan struct{})
	listenerFailure := errors.New("listener failed after production constructor blocked")
	factory := func(ctx context.Context, resources nodeResources) restoreReadiness {
		setupCtx, cancelSetup := context.WithTimeout(ctx, 3*time.Second)
		tx, beginErr := monitor.Begin(setupCtx)
		if beginErr != nil {
			cancelSetup()
			blockerReady <- blockerSetup{err: beginErr}
			return startupFailure{err: beginErr}
		}
		var pid int32
		if queryErr := tx.QueryRow(setupCtx, "SELECT pg_backend_pid()").Scan(&pid); queryErr != nil {
			cancelSetup()
			rollbackTestTransaction(tx)
			blockerReady <- blockerSetup{err: queryErr}
			return startupFailure{err: queryErr}
		}
		if _, lockErr := tx.Exec(setupCtx, "SELECT singleton FROM node_installation_state WHERE singleton=true FOR UPDATE"); lockErr != nil {
			cancelSetup()
			rollbackTestTransaction(tx)
			blockerReady <- blockerSetup{err: lockErr}
			return startupFailure{err: lockErr}
		}
		cancelSetup()
		blockerReady <- blockerSetup{tx: tx, pid: pid}
		gate, constructorErr := newProductionRestoreReadiness(ctx, resources, cfg)
		constructorResult <- constructorErr
		if constructorErr != nil {
			return startupFailure{err: constructorErr}
		}
		return gate
	}
	runCtx, cancelRun := context.WithCancel(context.Background())
	done := make(chan error, 1)
	nodeStarted, nodeJoined := false, false
	var blocker blockerSetup
	var releaseOnce sync.Once
	defer func() {
		cancelRun()
		if blocker.tx != nil {
			rollbackTestTransaction(blocker.tx)
		}
		releaseOnce.Do(func() { close(releaseListeners) })
		if nodeStarted && !nodeJoined {
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Errorf("node goroutine did not join during test cleanup")
			}
		}
	}()
	go func() {
		done <- runNodeWithRestoreGateAndAuth(runCtx,
			config.Config{ClientAddress: "client", AdminAddress: "admin", MetricsAddress: "metrics"},
			func(context.Context, config.Config) (nodeResources, error) { return resources, nil },
			func(server *http.Server, _ config.Config, _ bool) error {
				if server.Addr != "client" {
					<-releaseListeners
					return http.ErrServerClosed
				}
				select {
				case <-blockedObserved:
					return listenerFailure
				case <-releaseListeners:
					return http.ErrServerClosed
				}
			}, factory, false)
	}()
	nodeStarted = true

	select {
	case blocker = <-blockerReady:
		if blocker.err != nil {
			t.Fatalf("acquire installation blocker: %v", blocker.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("production factory did not acquire the installation blocker")
	}
	var constructorPID int32
	var blockers []int32
	var waitType, waitEvent string
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case constructorErr := <-constructorResult:
			t.Fatalf("production constructor returned before the installation lock wait: %v", constructorErr)
		default:
		}
		queryCtx, cancelQuery := context.WithTimeout(context.Background(), 250*time.Millisecond)
		err = monitor.QueryRow(queryCtx, `SELECT activity.pid,pg_blocking_pids(activity.pid),activity.wait_event_type,activity.wait_event
			FROM pg_stat_activity AS activity
			WHERE activity.datname=current_database()
				AND $1=ANY(pg_blocking_pids(activity.pid))
				AND activity.query LIKE '%FROM node_installation_state WHERE singleton=true FOR UPDATE%'
			ORDER BY activity.query_start DESC LIMIT 1`, blocker.pid).Scan(&constructorPID, &blockers, &waitType, &waitEvent)
		cancelQuery()
		if err == nil && waitType == "Lock" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil || constructorPID == 0 || waitType != "Lock" || len(blockers) != 1 || blockers[0] != blocker.pid {
		t.Fatalf("constructor lock wait = pid %d blockers %v wait %q/%q err %v; blocker pid %d", constructorPID, blockers, waitType, waitEvent, err, blocker.pid)
	}
	t.Logf("observed production constructor pid=%d wait_event_type=%s wait_event=%s blocked_by=%d", constructorPID, waitType, waitEvent, blocker.pid)
	close(blockedObserved)

	select {
	case err := <-done:
		nodeJoined = true
		if !errors.Is(err, listenerFailure) {
			t.Fatalf("runNodeWithRestoreGateAndAuth error = %v, want listener failure", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("node did not return after listener canceled the blocked production constructor")
	}
	if err := <-constructorResult; !errors.Is(err, context.Canceled) {
		t.Fatalf("production constructor error = %v, want context.Canceled", err)
	}
	var blockerState string
	stateCtx, cancelState := context.WithTimeout(context.Background(), time.Second)
	stateErr := monitor.QueryRow(stateCtx, "SELECT state FROM pg_stat_activity WHERE pid=$1", blocker.pid).Scan(&blockerState)
	cancelState()
	if stateErr != nil || blockerState != "idle in transaction" {
		t.Fatalf("blocker state after runNode return = %q, %v; lock was released too early", blockerState, stateErr)
	}
	probeCtx, cancelProbe := context.WithTimeout(context.Background(), 150*time.Millisecond)
	_, probeErr := monitor.Exec(probeCtx, "UPDATE node_installation_state SET state_revision=state_revision WHERE singleton=true")
	cancelProbe()
	if !errors.Is(probeErr, context.DeadlineExceeded) {
		t.Fatalf("post-return lock probe error = %v, want context deadline while blocker remains held", probeErr)
	}
	assertProductionConstructorOwnersReusable(t, cfg)
}

func rollbackTestTransaction(tx pgx.Tx) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = tx.Rollback(ctx)
}

func assertProductionConstructorOwnersReusable(t *testing.T, cfg config.Config) {
	t.Helper()
	root, err := keyForExternalRecovery(cfg.BackupKeyFile)
	if err != nil {
		t.Fatal(err)
	}
	checkpoint, err := lifecycle.NewFileCheckpointJournal(filepath.Join(cfg.DataDir, "cleanup-checkpoint", "state"), root)
	if err != nil {
		t.Fatalf("reopen cleanup checkpoint after canceled constructor: %v", err)
	}
	if err := checkpoint.Close(); err != nil {
		t.Fatal(err)
	}
	recovery, err := secrets.NewFileErasureRecoveryStore(filepath.Join(cfg.DataDir, "erase-recovery", "active.state"), root)
	if err != nil {
		t.Fatalf("reopen recovery owner after canceled constructor: %v", err)
	}
	if err := recovery.Close(); err != nil {
		t.Fatal(err)
	}
	evidence, err := backup.NewFileOfflineDeletionEvidence(filepath.Join(cfg.DataDir, "deletion-attestation", "state"), root)
	if err != nil {
		t.Fatalf("reopen deletion evidence after canceled constructor: %v", err)
	}
	if err := evidence.Close(); err != nil {
		t.Fatal(err)
	}
	obligations, err := backup.NewFileExternalCopyObligations(filepath.Join(cfg.DataDir, "receipts", "external-copies.state"), root)
	if err != nil {
		t.Fatalf("reopen owned operation manager state after canceled constructor: %v", err)
	}
	if err := obligations.Close(); err != nil {
		t.Fatal(err)
	}
}

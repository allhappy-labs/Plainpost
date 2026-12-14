package nodeclient_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
)

type fakeParts struct {
	mu      *sync.Mutex
	log     *[]string
	config  nodeclient.Config
	started bool
	stopped bool
}

func (p *fakeParts) Start(context.Context) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.started = true
	*p.log = append(*p.log, "start "+p.config.NodeAccountID)
}

func (p *fakeParts) Stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopped = true
	*p.log = append(*p.log, "stop "+p.config.NodeAccountID)
}

func newTestClient(t *testing.T) (*nodeclient.Client, func() []string, *[]bool) {
	t.Helper()
	var mu sync.Mutex
	var log []string
	var changes []bool
	client := nodeclient.NewClient(context.Background(), nodeclient.ClientOptions{
		Build: func(config nodeclient.Config) (nodeclient.Parts, error) {
			if config.NodeAccountID == "broken" {
				return nil, errors.New("broken")
			}
			return &fakeParts{mu: &mu, log: &log, config: config}, nil
		},
		Changed: func(running bool) {
			mu.Lock()
			defer mu.Unlock()
			changes = append(changes, running)
		},
	})
	read := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string{}, log...)
	}
	return client, read, &changes
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestASecondStartWithTheSameConfigChangesNothing(t *testing.T) {
	client, log, _ := newTestClient(t)
	config := nodeclient.Config{NodeAccountID: "a", Policy: "device"}
	if started, err := client.Start(config); err != nil || !started {
		t.Fatalf("first start = %v, %v", started, err)
	}
	if started, err := client.Start(config); err != nil || started {
		t.Fatalf("second start = %v, %v; want false, nil", started, err)
	}
	if got := client.Starts(); got != 1 {
		t.Fatalf("parts built %d times, want 1", got)
	}
	if !equal(log(), []string{"start a"}) {
		t.Fatalf("log = %v", log())
	}
}

func TestAnotherConfigRestartsTheParts(t *testing.T) {
	client, log, _ := newTestClient(t)
	_, _ = client.Start(nodeclient.Config{NodeAccountID: "a", Policy: "device"})
	if started, err := client.Start(nodeclient.Config{NodeAccountID: "b", Policy: "device"}); err != nil || !started {
		t.Fatalf("start b = %v, %v", started, err)
	}
	if !equal(log(), []string{"start a", "stop a", "start b"}) {
		t.Fatalf("log = %v", log())
	}
}

func TestStopKeepsTheConfigAndAnswersWhetherItWasHeld(t *testing.T) {
	client, log, changes := newTestClient(t)
	if client.Stop() {
		t.Fatal("stopping a client never started answered true")
	}
	config := nodeclient.Config{NodeAccountID: "a", Policy: "production"}
	_, _ = client.Start(config)
	if !client.Stop() || client.Running() || client.Held() {
		t.Fatal("stop didn't release the client")
	}
	if kept, ok := client.Config(); !ok || kept != config {
		t.Fatalf("config after stop = %+v, %v", kept, ok)
	}
	if !equal(log(), []string{"start a", "stop a"}) {
		t.Fatalf("log = %v", log())
	}
	if len(*changes) != 2 || !(*changes)[0] || (*changes)[1] {
		t.Fatalf("changes = %v, want [true false]", *changes)
	}
}

func TestASuspensionStopsThePartsAndTheLastResumeStartsThemAgain(t *testing.T) {
	client, log, _ := newTestClient(t)
	_, _ = client.Start(nodeclient.Config{NodeAccountID: "a", Policy: "device"})
	client.Suspend("lifecycle")
	client.Suspend("store")
	client.Suspend("lifecycle") // a second suspend for the same reason is one
	if client.Running() || !client.Held() {
		t.Fatal("a suspended client must stay held and stop running")
	}
	if err := client.Resume("lifecycle"); err != nil || client.Running() {
		t.Fatalf("resume with another suspension left: %v running %v", err, client.Running())
	}
	if err := client.Resume("store"); err != nil || !client.Running() {
		t.Fatalf("last resume: %v running %v", err, client.Running())
	}
	if !equal(log(), []string{"start a", "stop a", "start a"}) {
		t.Fatalf("log = %v", log())
	}
}

func TestAStartWhileSuspendedRunsAtResume(t *testing.T) {
	client, log, _ := newTestClient(t)
	client.Suspend("lifecycle")
	if started, err := client.Start(nodeclient.Config{NodeAccountID: "a", Policy: "device"}); err != nil || !started {
		t.Fatalf("start = %v, %v", started, err)
	}
	if client.Running() {
		t.Fatal("a suspended client ran")
	}
	_ = client.Resume("lifecycle")
	if !client.Running() || !equal(log(), []string{"start a"}) {
		t.Fatalf("log = %v", log())
	}
}

func TestAResumeAfterStopDoesntStart(t *testing.T) {
	client, log, _ := newTestClient(t)
	_, _ = client.Start(nodeclient.Config{NodeAccountID: "a", Policy: "device"})
	client.Suspend("lifecycle")
	client.Stop()
	_ = client.Resume("lifecycle")
	if client.Running() || !equal(log(), []string{"start a", "stop a"}) {
		t.Fatalf("log = %v", log())
	}
}

func TestABuildErrorLeavesTheClientHeldButStopped(t *testing.T) {
	client, _, _ := newTestClient(t)
	if _, err := client.Start(nodeclient.Config{NodeAccountID: "broken", Policy: "device"}); err == nil {
		t.Fatal("a failed build answered no error")
	}
	if client.Running() || !client.Held() {
		t.Fatal("a failed build must leave the client held and stopped")
	}
}

func TestCloseRefusesALaterStart(t *testing.T) {
	client, log, _ := newTestClient(t)
	_, _ = client.Start(nodeclient.Config{NodeAccountID: "a", Policy: "device"})
	client.Close()
	if _, err := client.Start(nodeclient.Config{NodeAccountID: "a", Policy: "device"}); !errors.Is(err, nodeclient.ErrClientClosed) {
		t.Fatalf("start after close = %v", err)
	}
	if !equal(log(), []string{"start a", "stop a"}) {
		t.Fatalf("log = %v", log())
	}
}

func TestMayDispatchFollowsTheVaultAndLockdown(t *testing.T) {
	client, _, _ := newTestClient(t)
	if !client.MayDispatch() {
		t.Fatal("the default must be open")
	}
	client.SetVaultOpen(true, true)
	if client.MayDispatch() {
		t.Fatal("a lockdown must stop dispatch")
	}
	client.SetVaultOpen(false, false)
	if client.MayDispatch() {
		t.Fatal("a locked vault must stop dispatch")
	}
	client.SetVaultOpen(true, false)
	if !client.MayDispatch() {
		t.Fatal("an open vault dispatches")
	}
}

func TestABegunSuspendBlocksAStartUntilItsPartsStopped(t *testing.T) {
	var mu sync.Mutex
	var log []string
	release := make(chan struct{})
	client := nodeclient.NewClient(context.Background(), nodeclient.ClientOptions{
		Build: func(config nodeclient.Config) (nodeclient.Parts, error) {
			return &slowParts{fakeParts: fakeParts{mu: &mu, log: &log, config: config}, release: release}, nil
		},
	})
	_, _ = client.Start(nodeclient.Config{NodeAccountID: "a", Policy: "device"})
	wait := client.BeginSuspend("lifecycle")
	if client.Running() {
		t.Fatal("BeginSuspend must detach the parts at once")
	}
	done := make(chan struct{})
	go func() { wait(); close(done) }()
	resumed := make(chan struct{})
	go func() { _ = client.Resume("lifecycle"); close(resumed) }()
	select {
	case <-resumed:
		t.Fatal("a resume started new parts while the old ones were still stopping")
	default:
	}
	close(release)
	<-done
	<-resumed
	mu.Lock()
	defer mu.Unlock()
	if !equal(log, []string{"start a", "stop a", "start a"}) {
		t.Fatalf("log = %v", log)
	}
}

type slowParts struct {
	fakeParts
	release chan struct{}
}

func (p *slowParts) Stop() {
	<-p.release
	p.fakeParts.Stop()
}

// A suspension that lands while a start builds its parts (the lifecycle's suspend takes no op lock) wins: the parts
// built for that start are dropped, never started under the suspension.
func TestASuspensionDuringAStartsBuildKeepsThePartsStopped(t *testing.T) {
	building, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	var mu sync.Mutex
	var log []string
	client := nodeclient.NewClient(context.Background(), nodeclient.ClientOptions{
		Build: func(config nodeclient.Config) (nodeclient.Parts, error) {
			once.Do(func() { close(building); <-release })
			return &fakeParts{mu: &mu, log: &log, config: config}, nil
		},
	})
	done := make(chan error, 1)
	go func() { _, err := client.Start(nodeclient.Config{NodeAccountID: "a"}); done <- err }()
	<-building
	client.BeginSuspend("lifecycle")()
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if client.Running() {
		t.Fatal("the parts run under the lifecycle's suspension")
	}
	if err := client.Resume("lifecycle"); err != nil || !client.Running() {
		t.Fatalf("after Resume: running %v, err %v", client.Running(), err)
	}
	client.Close()
}

// A foreground that lifts the lifecycle's suspension and starts the parts later (asynchronously) never undoes a
// suspension that came after it.
func TestALateRunAfterEndSuspendKeepsANewerSuspension(t *testing.T) {
	client, _, _ := newTestClient(t)
	if _, err := client.Start(nodeclient.Config{NodeAccountID: "a"}); err != nil {
		t.Fatal(err)
	}
	client.Suspend("lifecycle")
	client.EndSuspend("lifecycle") // foreground
	client.Suspend("lifecycle")    // suspend again before the foreground's start ran
	if err := client.Run(); err != nil {
		t.Fatal(err)
	}
	if client.Running() {
		t.Fatal("a late foreground start ran under the newer suspension")
	}
	client.EndSuspend("lifecycle")
	if err := client.Run(); err != nil || !client.Running() {
		t.Fatalf("after the last foreground: running %v, err %v", client.Running(), err)
	}
	client.Close()
}

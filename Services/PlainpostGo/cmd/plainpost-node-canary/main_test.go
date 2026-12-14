package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/devicesim"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// stubDevice is the device the run and import-imap commands open.
type stubDevice struct {
	*fakeDevice
	imported devicesim.IMAPAccount
}

func (s *stubDevice) ImportIMAP(_ context.Context, a devicesim.IMAPAccount) (identity.LogicalMailboxID, error) {
	s.imported = a
	return identity.LogicalMailboxID{9}, nil
}

// withDevice makes the commands open d and use d's fake clock.
func withDevice(t *testing.T, d *stubDevice) {
	t.Helper()
	previousOpen, previousClock, previousSleep := openDevice, nowFunc, sleepFunc
	openDevice = func(devicesim.Config) (device, error) { return d, nil }
	nowFunc, sleepFunc = d.w.clock, d.w.sleep
	t.Cleanup(func() { openDevice, nowFunc, sleepFunc = previousOpen, previousClock, previousSleep })
}

func stateWithCanary(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeCanaryFile(dir, canaryFile{LogicalMailboxID: identity.EncodeLogicalMailboxID(testLogical), Address: "canary@example.test"}); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestRunOnceExitsNonZeroOnFailure(t *testing.T) {
	d := &stubDevice{fakeDevice: &fakeDevice{w: newWorld(), failAt: "jobs"}}
	withDevice(t, d)
	var out, errOut bytes.Buffer
	if code := run([]string{"run", "--state", stateWithCanary(t), "--name", "eu-1", "--once"}, &out, &errOut); code != 1 {
		t.Fatalf("exit = %d; want 1\n%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), `plainpost_canary_cycles_total{canary="eu-1",outcome="error"} 1`) {
		t.Fatalf("stdout lacks the final exposition:\n%s", out.String())
	}
	if strings.Contains(errOut.String(), "canary@example.test") {
		t.Fatalf("log leaks the mailbox address:\n%s", errOut.String())
	}
}

func TestRunOnceWritesMetricsFileAndExitsZeroOnSuccess(t *testing.T) {
	d := &stubDevice{fakeDevice: &fakeDevice{w: newWorld(), sendAfter: 7 * time.Second, returnAfter: 95 * time.Second}}
	withDevice(t, d)
	file := filepath.Join(t.TempDir(), "metrics.prom")
	var out, errOut bytes.Buffer
	if code := run([]string{"run", "--state", stateWithCanary(t), "--name", "eu-1", "--once", "--metrics-file", file}, &out, &errOut); code != 0 {
		t.Fatalf("exit = %d; want 0\n%s", code, errOut.String())
	}
	written, err := os.ReadFile(file)
	if err != nil || !strings.Contains(string(written), `plainpost_canary_cycles_total{canary="eu-1",outcome="ok"} 1`) || out.Len() != 0 {
		t.Fatalf("metrics file = %q (%v), stdout %q", written, err, out.String())
	}
}

func TestNameMustBeASlug(t *testing.T) {
	for _, name := range []string{"EU 1", "", strings.Repeat("a", 33), "eu_1"} {
		var out, errOut bytes.Buffer
		code := run([]string{"run", "--state", t.TempDir(), "--name", name, "--once"}, &out, &errOut)
		if code != 2 || !strings.Contains(errOut.String(), "--name must match ^[a-z0-9-]{1,32}$") {
			t.Errorf("name %q: exit %d, stderr %q", name, code, errOut.String())
		}
	}
}

func TestImportIMAPDefaultsSMTPToTheIMAPHost(t *testing.T) {
	d := &stubDevice{fakeDevice: &fakeDevice{w: newWorld()}}
	withDevice(t, d)
	state := t.TempDir()
	if err := os.Chmod(state, 0o700); err != nil {
		t.Fatal(err)
	}
	password := filepath.Join(t.TempDir(), "pw")
	if err := os.WriteFile(password, []byte("s3cret\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	code := run([]string{"import-imap", "--state", state, "--host", "imap.example.test", "--port", "993", "--security", "implicit_tls", "--user", "u", "--address", "canary@example.test", "--password-file", password}, &out, &errOut)
	if code != 0 {
		t.Fatalf("exit = %d\n%s", code, errOut.String())
	}
	want := devicesim.IMAPAccount{
		IMAP: devicesim.Endpoint{Host: "imap.example.test", Port: 993, Security: "implicit_tls"},
		SMTP: devicesim.Endpoint{Host: "imap.example.test", Port: 587, Security: "starttls"},
		User: "u", Password: "s3cret", Address: "canary@example.test",
	}
	if d.imported != want {
		t.Fatalf("imported %+v; want %+v", d.imported, want)
	}
	if got := strings.TrimSpace(out.String()); got != identity.EncodeLogicalMailboxID(identity.LogicalMailboxID{9}) {
		t.Fatalf("stdout = %q; want the logical mailbox ID", got)
	}
	stored, err := readCanaryFile(state)
	if err != nil || stored.LogicalMailboxID != strings.TrimSpace(out.String()) || stored.Address != "canary@example.test" {
		t.Fatalf("canary.json = %+v (%v)", stored, err)
	}
	info, _ := os.Stat(filepath.Join(state, "canary.json"))
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("canary.json mode = %v", info.Mode().Perm())
	}
	if strings.Contains(errOut.String(), "s3cret") {
		t.Fatal("password logged")
	}
}

func TestEnsureStateDirectory(t *testing.T) {
	root := t.TempDir()
	created := filepath.Join(root, "new", "eu-1")
	if err := ensureStateDirectory(created); err != nil {
		t.Fatalf("missing directory: %v", err)
	}
	if info, err := os.Stat(created); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("created directory = %v %v; want mode 0700", info, err)
	}
	if err := ensureStateDirectory(created); err != nil {
		t.Fatalf("existing 0700 directory: %v", err)
	}
	loose := filepath.Join(root, "loose")
	if err := os.Mkdir(loose, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(loose, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ensureStateDirectory(loose); err == nil || !strings.Contains(err.Error(), "0700") {
		t.Fatalf("loose directory: %v; want a refusal naming 0700", err)
	}
}

func TestRunWithoutAMailboxNamesImportIMAP(t *testing.T) {
	d := &stubDevice{fakeDevice: &fakeDevice{w: newWorld()}}
	withDevice(t, d)
	state := t.TempDir()
	_ = os.Chmod(state, 0o700)
	var out, errOut bytes.Buffer
	if code := run([]string{"run", "--state", state, "--name", "eu-1", "--once"}, &out, &errOut); code != 2 || !strings.Contains(errOut.String(), "import-imap") {
		t.Fatalf("exit %d, stderr %q", code, errOut.String())
	}
}

// loopSleep is the sleep of a long-running run: polls advance the fake clock,
// the wait between cycles (and only that) blocks until the context ends.
func loopSleep(d *stubDevice, started chan<- struct{}) func(context.Context, time.Duration) error {
	var once sync.Once
	return func(ctx context.Context, wait time.Duration) error {
		if wait > time.Minute {
			once.Do(func() { close(started) })
			<-ctx.Done()
			return ctx.Err()
		}
		return d.w.sleep(ctx, wait)
	}
}

func freeAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().String()
}

func scrape(address string) (string, error) {
	response, err := http.Get("http://" + address + "/metrics")
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	return string(body), err
}

func TestRunServesMetricsRunsCyclesInSequenceAndExitsZeroOnSIGTERM(t *testing.T) {
	d := &stubDevice{fakeDevice: &fakeDevice{w: newWorld(), sendAfter: 7 * time.Second, returnAfter: 95 * time.Second}}
	withDevice(t, d)
	started := make(chan struct{})
	sleepFunc = loopSleep(d, started)
	address := freeAddress(t)
	var out, errOut bytes.Buffer
	exit := make(chan int, 1)
	go func() {
		exit <- run([]string{"run", "--state", stateWithCanary(t), "--name", "eu-1", "--interval", "1h", "--metrics-addr", address}, &out, &errOut)
	}()
	select {
	case <-started: // the first cycle finished and the loop is waiting for the next
	case code := <-exit:
		t.Fatalf("run exited %d: %s", code, errOut.String())
	case <-time.After(20 * time.Second):
		t.Fatal("no cycle finished")
	}
	var text string
	var err error
	for i := 0; i < 50; i++ {
		if text, err = scrape(address); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil || !strings.Contains(text, `plainpost_canary_cycles_total{canary="eu-1",outcome="ok"} 1`) {
		t.Fatalf("scrape = %v\n%s", err, text)
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-exit:
		if code != 0 {
			t.Fatalf("exit = %d after SIGTERM; want 0\n%s", code, errOut.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("run did not exit on SIGTERM")
	}
	if _, err := scrape(address); err == nil {
		t.Fatal("the metrics listener is still up after exit")
	}
	if len(d.drafts) != 1 {
		t.Fatalf("%d cycles ran before SIGTERM; want exactly 1 (no overlap, interval not elapsed)", len(d.drafts))
	}
}

func TestRunSIGTERMMidCycleExitsZeroAndRecordsNothing(t *testing.T) {
	d := &stubDevice{fakeDevice: &fakeDevice{w: newWorld(), sendAfter: -1}}
	withDevice(t, d)
	polling := make(chan struct{})
	var once sync.Once
	sleepFunc = func(ctx context.Context, _ time.Duration) error {
		once.Do(func() { close(polling) })
		<-ctx.Done()
		return ctx.Err()
	}
	var out, errOut bytes.Buffer
	exit := make(chan int, 1)
	go func() {
		exit <- run([]string{"run", "--state", stateWithCanary(t), "--name", "eu-1", "--metrics-addr", freeAddress(t)}, &out, &errOut)
	}()
	select {
	case <-polling:
	case <-time.After(20 * time.Second):
		t.Fatal("the cycle never polled")
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-exit:
		if code != 0 || strings.Contains(errOut.String(), "outcome=") {
			t.Fatalf("exit = %d, log %q; want 0 and no recorded cycle", code, errOut.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("run did not exit on SIGTERM")
	}
}

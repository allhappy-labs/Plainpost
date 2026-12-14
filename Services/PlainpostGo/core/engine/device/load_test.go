package device

import (
	"bufio"
	"context"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
)

// TestSpikeCorpusSync syncs the phase 0 spike's corpus (providertest.SpikeMailboxes) in full and reports the time and
// the Go heap. It runs only with PLAINPOST_DEVICE_LOAD set to the message count (the spike used 10000); the process
// RSS is measured through the bridge (PlainpostCoreBridgeTests).
//
// With PLAINPOST_DEVICE_LOAD_OUT_OF_PROCESS=1 the fixture server runs in a child process (this test binary again,
// TestSpikeCorpusFixtureChild), so its message generation and garbage don't count against the sync: the
// in-process fixture makes each message's bytes on every read, about two thirds of the allocations of a run.
//
// PLAINPOST_DEVICE_LOAD_PAGE sets the page size (DefaultPageSize otherwise).
//
// With PLAINPOST_DEVICE_LOAD_NO_CONDSTORE=1 the server has no CONDSTORE, and a user refresh after the sync is timed
// too: it compares the membership and sweeps every message's flags (gap 2 of P4-c2), nothing having changed.
func TestSpikeCorpusSync(t *testing.T) {
	count, _ := strconv.Atoi(os.Getenv("PLAINPOST_DEVICE_LOAD"))
	if count <= 0 {
		t.Skip("set PLAINPOST_DEVICE_LOAD to a message count")
	}
	condstore := os.Getenv("PLAINPOST_DEVICE_LOAD_NO_CONDSTORE") != "1"
	var f *fixture
	if os.Getenv("PLAINPOST_DEVICE_LOAD_OUT_OF_PROCESS") == "1" {
		port := startFixtureChild(t, count)
		f = newFixtureWith(t, providertest.Options{Mailboxes: providertest.DefaultMailboxes(false), DiscardLogs: true},
			func(account *accounts.Account) { account.IMAP.Port = port })
	} else {
		f = newFixtureWith(t, providertest.Options{Mailboxes: providertest.SpikeMailboxes(count), Condstore: condstore}, nil)
	}
	if page, _ := strconv.Atoi(os.Getenv("PLAINPOST_DEVICE_LOAD_PAGE")); page > 0 {
		f.engine.cfg.PageSize = uint16(page)
	}
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	cpuBefore := processCPU()
	start := time.Now()
	if err := f.engine.SyncNow(context.Background(), Request{AccountID: testAccount, Historical: true, Mailbox: "INBOX"}); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	cpu := processCPU() - cpuBefore
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	if n := f.count(`SELECT count(*) FROM messages`); n != int64(count) {
		t.Fatalf("messages = %d, want %d", n, count)
	}
	t.Logf("%d messages in %v (process CPU %v); Go heap sys %.1f MB, sync alloc %.0f MB", count, elapsed.Round(time.Millisecond),
		cpu.Round(time.Millisecond), float64(stats.HeapSys)/1e6, float64(stats.TotalAlloc-before.TotalAlloc)/1e6)
	if !condstore {
		seq := f.count(`SELECT coalesce(max(seq), 0) FROM core_changes`)
		cpuBefore, start = processCPU(), time.Now()
		if err := f.engine.SyncNow(context.Background(), Request{AccountID: testAccount}); err != nil {
			t.Fatal(err)
		}
		t.Logf("refresh sweeping %d messages' flags in %v (process CPU %v); %d change-log rows", count,
			time.Since(start).Round(time.Millisecond), (processCPU() - cpuBefore).Round(time.Millisecond),
			f.count(`SELECT count(*) FROM core_changes WHERE seq > ?`, seq))
	}
}

// processCPU is this process's user and system CPU time so far: on a loaded machine it moves less than the wall
// clock with what else runs.
func processCPU() time.Duration {
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		return 0
	}
	return time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
}

// startFixtureChild runs the spike corpus server in a child process and trusts its certificate; it returns the
// IMAP port. The child ends when the test does (its stdin closes).
func startFixtureChild(t *testing.T, count int) uint16 {
	t.Helper()
	command := exec.Command(os.Args[0], "-test.run=^TestSpikeCorpusFixtureChild$", "-test.count=1")
	command.Env = append(os.Environ(), "PLAINPOST_DEVICE_FIXTURE_CHILD="+strconv.Itoa(count), "PLAINPOST_DEVICE_LOAD=")
	command.Stderr = os.Stderr
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = command.Wait()
	})
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 1<<20), 1<<20)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) != 3 || fields[0] != "FIXTURE" {
			continue
		}
		port, _ := strconv.Atoi(fields[1])
		der, err := base64.StdEncoding.DecodeString(fields[2])
		if err != nil {
			t.Fatal(err)
		}
		certificate, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		provider.TrustCertificateForTest(certificate)
		go func() { _, _ = io.Copy(io.Discard, stdout) }()
		return uint16(port)
	}
	t.Fatal("the fixture child never said where it listens")
	return 0
}

// TestSpikeCorpusFixtureChild is the child process of an out-of-process TestSpikeCorpusSync: it serves the spike
// corpus until its stdin closes.
func TestSpikeCorpusFixtureChild(t *testing.T) {
	count, _ := strconv.Atoi(os.Getenv("PLAINPOST_DEVICE_FIXTURE_CHILD"))
	if count <= 0 {
		t.Skip("run by TestSpikeCorpusSync")
	}
	server, err := providertest.Serve(providertest.Options{Password: testPassword, Mailboxes: providertest.SpikeMailboxes(count),
		Condstore: os.Getenv("PLAINPOST_DEVICE_LOAD_NO_CONDSTORE") != "1", DiscardLogs: true}, providertest.ServeConfig{IMAPAddress: "127.0.0.1:0", SMTPAddress: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	imap, _ := server.Endpoints()
	fmt.Printf("FIXTURE %d %s\n", imap.Port, base64.StdEncoding.EncodeToString(server.CertificateDER()))
	_, _ = io.Copy(io.Discard, os.Stdin)
}

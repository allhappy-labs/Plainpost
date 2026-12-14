//go:build darwin && cgo

package main

import (
	"context"
	"errors"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider/systemdns"
)

// liveEnv turns on the lookups that go to the network through mDNSResponder.
const liveEnv = "PLAINPOST_LIVE_DNS"

func requireLive(t *testing.T) {
	t.Helper()
	if os.Getenv(liveEnv) != "1" {
		t.Skipf("set %s=1 to look up real MX and SRV records", liveEnv)
	}
}

func TestLiveMXComesFromTheSystemResolver(t *testing.T) {
	requireLive(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	records, err := systemdns.Resolver{}.LookupMX(ctx, "gmail.com")
	if err != nil {
		t.Fatal(err)
	}
	if len(records) == 0 {
		t.Fatal("no MX records for gmail.com")
	}
	for i, record := range records {
		if !strings.HasSuffix(record.Host, ".google.com.") {
			t.Errorf("MX %d = %q, want a google.com. host", i, record.Host)
		}
		if i > 0 && records[i-1].Pref > record.Pref {
			t.Errorf("MX %d out of preference order", i)
		}
	}
}

func TestLiveSRVComesFromTheSystemResolver(t *testing.T) {
	requireLive(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, records, err := systemdns.Resolver{}.LookupSRV(ctx, "", "", "_imaps._tcp.fastmail.com")
	if err != nil {
		t.Fatal(err)
	}
	if len(records) == 0 || records[0].Port != 993 {
		t.Fatalf("SRV _imaps._tcp.fastmail.com = %+v, want port 993", records)
	}
}

func TestLiveAMissingRecordIsNotFoundAtOnce(t *testing.T) {
	requireLive(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	_, _, err := systemdns.Resolver{}.LookupSRV(ctx, "", "", "_imaps._tcp.example.com")
	var dnsErr *net.DNSError
	if !errors.As(err, &dnsErr) || !dnsErr.IsNotFound {
		t.Fatalf("err = %v, want not found", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("the negative answer took %s: it waited for the timeout", elapsed)
	}
}

func TestAnEndedContextReturnsAtOnce(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := (systemdns.Resolver{}).LookupMX(ctx, "example.com"); err == nil {
		t.Fatal("a cancelled lookup answered")
	}
}

func TestSplitUndoesTheFraming(t *testing.T) {
	got := split([]byte{0, 2, 'a', 'b', 0, 0, 0, 1, 'c', 0, 9})
	if len(got) != 3 || string(got[0]) != "ab" || len(got[1]) != 0 || string(got[2]) != "c" {
		t.Fatalf("split = %q", got)
	}
}

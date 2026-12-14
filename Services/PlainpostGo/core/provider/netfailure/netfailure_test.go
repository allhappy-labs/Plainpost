package netfailure

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"syscall"
	"testing"
)

func TestOfTellsDNSUnreachableAndTimeoutApart(t *testing.T) {
	unavailable := errors.New("unavailable")
	for _, test := range []struct {
		name string
		err  error
		want Kind
	}{
		{"servfail", &net.OpError{Op: "dial", Err: &net.DNSError{Err: "server misbehaving", Name: "imap.example.test", IsTemporary: true}}, DNS},
		{"no such host", &net.DNSError{Err: "no such host", Name: "imap.example.test", IsNotFound: true}, DNS},
		{"resolver timeout", &net.DNSError{Err: "i/o timeout", IsTimeout: true}, DNS},
		{"refused", &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}, Unreachable},
		{"no route", fmt.Errorf("wrapped: %w", syscall.EHOSTUNREACH), Unreachable},
		{"dial deadline", fmt.Errorf("dial: %w", context.DeadlineExceeded), Timeout},
		{"other", errors.New("tls: bad certificate"), ""},
		{"nil", nil, ""},
	} {
		if got := Of(test.err); got != test.want {
			t.Errorf("%s: Of() = %q, want %q", test.name, got, test.want)
		}
	}
	wrapped := fmt.Errorf("session: %w", &Error{Kind: DNS, Unavailable: unavailable})
	if !errors.Is(wrapped, unavailable) || KindOf(wrapped) != DNS {
		t.Fatalf("Error is not its wire sentinel or lost its kind: %v", wrapped)
	}
	if KindOf(unavailable) != "" {
		t.Fatal("a bare sentinel carries a kind")
	}
}

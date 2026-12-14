package wire

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/provider/netfailure"
)

// A failed dial is still ErrUnavailable, and now also says why, without the
// host: the app can tell "the name did not resolve" from "unreachable".
func TestDialFailureIsUnavailableAndSaysWhy(t *testing.T) {
	options := Options{
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "server misbehaving", Name: "imap.example.test"}}
		},
		TLSConfig: func(string) *tls.Config { return &tls.Config{} },
	}
	_, err := DialAndAuthenticate(context.Background(), Endpoint{Host: "imap.example.test", Port: 993}, "user", "secret", false, options)
	if !errors.Is(err, ErrUnavailable) || netfailure.KindOf(err) != netfailure.DNS {
		t.Fatalf("DialAndAuthenticate() = %v, want unavailable because of DNS", err)
	}
	if err != nil && strings.Contains(err.Error(), "imap.example.test") {
		t.Fatalf("error %q names the host", err)
	}
}

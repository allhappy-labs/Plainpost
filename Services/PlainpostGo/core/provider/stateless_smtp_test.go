package provider

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/provider/failure"
)

// The apps' hosts reach the dialler in one form: an IPv6 literal unbracketed
// once ("[::1]" dials "[::1]:1025", not "[[::1]]:1025"), and "localhost." is
// loopback for onThisMac as it is in the apps' MailTransportSecurityPolicy.
func TestStatelessSMTPHostReachesTheDialler(t *testing.T) {
	for host, want := range map[string]string{"[::1]": "[::1]:1025", "::1": "[::1]:1025", "localhost.": "localhost.:1025", "127.0.0.1": "127.0.0.1:1025"} {
		var dialed string
		_, providerFailure := SubmitSMTP(context.Background(), SMTPSubmitRequest{
			Host: host, Port: 1025, Security: SMTPSecurityOnThisMac, Mechanism: SMTPAuthPlain, Username: "synthetic-user", Secret: "ab<cd>12",
			From: "sender@example.invalid", To: []string{"recipient@example.invalid"}, Message: []byte("Subject: x\r\n\r\nbody"),
			DialContext: func(_ context.Context, _, address string) (net.Conn, error) {
				dialed = address
				return nil, errors.New("no network here")
			},
		})
		if dialed != want || providerFailure == nil || providerFailure.Kind != failure.Unavailable {
			t.Fatalf("%q: dialled %q (%+v), want %q", host, dialed, providerFailure, want)
		}
	}
}

// The apps' recipient bound is core-api-v1's 1000 (the Node keeps 256), and a
// password holds anything but NUL; an XOAUTH2 token no space or control.
func TestStatelessSMTPBoundsAreTheApps(t *testing.T) {
	to := make([]string, 1000)
	for i := range to {
		to[i] = "r@example.invalid"
	}
	dialed := false
	request := SMTPSubmitRequest{
		Host: "smtp.example.invalid", Port: 587, Security: SMTPSecuritySTARTTLS, Mechanism: SMTPAuthPlain, Username: "synthetic-user",
		Secret: strings.Repeat("p <>\t", 3000), From: "sender@example.invalid", To: to, Message: []byte("Subject: x\r\n\r\nbody"),
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			dialed = true
			return nil, errors.New("no network here")
		},
	}
	if _, f := SubmitSMTP(context.Background(), request); !dialed || f == nil || f.Kind != failure.Unavailable {
		t.Fatalf("1000 recipients, a 15 KB password: dialled %v, %+v", dialed, f)
	}
	for _, tc := range []struct {
		mechanism SMTPAuthMechanism
		secret    string
	}{{SMTPAuthPlain, "pass\x00word"}, {SMTPAuthPlain, strings.Repeat("p", 16<<10+1)}, {SMTPAuthXOAUTH2, "tok en"}, {SMTPAuthXOAUTH2, "tok\x01en"}} {
		dialed = false
		request.Mechanism, request.Secret, request.To = tc.mechanism, tc.secret, to[:1]
		if _, f := SubmitSMTP(context.Background(), request); dialed || f == nil || f.Kind != failure.InvalidCredentialCharacters {
			t.Fatalf("%s %q…: dialled %v, %+v; want invalidCredentialCharacters", tc.mechanism, tc.secret[:min(len(tc.secret), 8)], dialed, f)
		}
	}
}

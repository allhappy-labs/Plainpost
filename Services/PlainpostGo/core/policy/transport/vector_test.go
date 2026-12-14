package transport

import (
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The Go reader of Protocol/autoconfig-v1/fixtures/transport-security.json: IMAP, SMTP and NormalizedHost. The
// Swift reader (TransportSecurityVectorTests, on CoreMailEngine.Endpoints.standard) pins the rule Swift applies until
// CR-6 moves registration into the core.

type transportInput struct {
	Protocol string `json:"protocol"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
}

type transportExpect struct {
	Security       string `json:"security"`
	NormalizedHost string `json:"normalizedHost"`
	Known          bool   `json:"known"`
}

func TestVectorTransportSecurity(t *testing.T) {
	result := contracttest.Run(t, "autoconfig-v1", "transport-security.json", func(t *testing.T, c contracttest.Case) {
		var in transportInput
		c.DecodeInput(t, &in)
		var want transportExpect
		c.DecodeExpect(t, &want)
		var (
			security string
			known    = true
		)
		switch in.Protocol {
		case "imap":
			security = string(IMAP(in.Host, in.Port))
		case "smtp":
			var got SMTPSecurity
			got, known = SMTP(in.Host, in.Port)
			security = string(got)
		default:
			t.Fatalf("[%s] protocol %q", c.ID, in.Protocol)
		}
		if security != want.Security || known != want.Known {
			t.Fatalf("[%s] %s(%q, %d) = %s known %v, want %s known %v", c.ID, in.Protocol, in.Host, in.Port, security, known, want.Security, want.Known)
		}
		if got := NormalizedHost(in.Host); got != want.NormalizedHost {
			t.Fatalf("[%s] NormalizedHost(%q) = %q, want %q", c.ID, in.Host, got, want.NormalizedHost)
		}
	})
	if result.Ran != 26 || result.Skipped != 0 {
		t.Fatalf("result = %+v, want 26 run and none pending", result)
	}
}

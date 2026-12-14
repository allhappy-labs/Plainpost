package provider

import (
	"testing"

	smtpwire "github.com/allhappy-labs/plainpost/services/core/provider/smtp/wire"
)

// The loopback plaintext of the apps' "On this Mac" (Proton Mail Bridge) is a
// stateless-request option only: no Node endpoint can select it. Every Node SMTP
// path maps its endpoint through nodeSMTPSecurity, and session, import and
// runtime validation accept only implicit TLS and STARTTLS.
func TestNodeConfigCannotSelectOnThisMac(t *testing.T) {
	for _, value := range []TransportSecurity{TransportImplicitTLS, TransportSTARTTLS, TransportLoopbackFixture, "", "on_this_mac", "onThisMac", TransportSecurity(SMTPSecurityOnThisMac), "plaintext"} {
		if nodeSMTPSecurity(value) == smtpwire.SecurityOnThisMac {
			t.Fatalf("nodeSMTPSecurity(%q) selects SecurityOnThisMac", value)
		}
		if value != TransportImplicitTLS && value != TransportSTARTTLS && value.productionValid() {
			t.Fatalf("TransportSecurity(%q) is production-valid", value)
		}
		if value != TransportImplicitTLS && value != TransportSTARTTLS && validEndpoint(Endpoint{Host: "127.0.0.1", Port: 1025, Security: value}) {
			t.Fatalf("Endpoint with %q security is valid", value)
		}
	}
}

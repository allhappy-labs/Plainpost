package clientapi

import "testing"

// A provider import's endpoints name implicit TLS or STARTTLS only: the apps'
// "On this Mac" loopback plaintext (Proton Mail Bridge) can never reach the Node.
func TestMailEndpointRefusesOnThisMacAndPlaintext(t *testing.T) {
	for _, security := range []string{"onThisMac", "on_this_mac", "loopback_fixture", "plaintext", ""} {
		if (MailEndpoint{Host: "127.0.0.1", Port: 1025, Security: security}).valid() {
			t.Fatalf("MailEndpoint with security %q is valid", security)
		}
	}
	if !(MailEndpoint{Host: "smtp.example.com", Port: 587, Security: "starttls"}).valid() {
		t.Fatal("a STARTTLS endpoint is refused")
	}
}

package notification

import "testing"

// Central's relay answers a lapsed push entitlement with exactly this body
// (notificationrelay.writeSubmitProblem); the Node must read it as
// not-entitled, not as a credential refusal.
func TestRelayProblemCodeReadsCentralsNotEntitledAnswer(t *testing.T) {
	if got := relayProblemCode([]byte(`{"type":"urn:plainpost:notification-not-entitled","status":403}`)); got != "not-entitled" {
		t.Fatalf("code = %q", got)
	}
	if got := relayProblemCode([]byte(`{"type":"urn:plainpost:notification-relay-unavailable","status":401}`)); got != "" {
		t.Fatalf("code = %q", got)
	}
	if got := relayProblemCode([]byte(`{"code":"not-entitled","kind":"central.link-problem.v1"}`)); got != "not-entitled" {
		t.Fatalf("code = %q", got)
	}
}

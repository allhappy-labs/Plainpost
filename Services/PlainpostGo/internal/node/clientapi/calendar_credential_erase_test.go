package clientapi

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar/google"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenanterase"
)

// A tenant's erase revokes the Google Calendar refresh tokens it reads out
// of the credentials the client API stores: the erase's reader must open
// what this package's writer wrote, or the tokens would never be revoked.
func TestEraseReadsTheStoredCalendarCredential(t *testing.T) {
	// As the Google setup prepares it (calendar_providers.go).
	prepared, err := json.Marshal(google.Credential{AccessToken: "access", RefreshToken: "1//refresh-token", ExpiresAt: time.Now(), Scopes: []string{"https://www.googleapis.com/auth/calendar.events"}, Email: "me@example.test"})
	if err != nil {
		t.Fatal(err)
	}
	stored, err := encodeCalendarStoredCredential(7, "setup-op", prepared)
	if err != nil {
		t.Fatal(err)
	}
	if token := tenanterase.CalendarRefreshToken(stored); string(token) != "1//refresh-token" {
		t.Fatalf("the erase read refresh token %q from the stored credential", token)
	}
}

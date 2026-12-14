package clientapi

import (
	"context"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/limit"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func caldavCreateCoordinates(t *testing.T) (calendar.Connection, calendar.Collection, identity.AccountID) {
	t.Helper()
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	conn := calendar.Connection{ID: "conn", Account: account, Generation: 1, Enabled: true, Kind: "caldav", Delivery: "email", AttendeeAddress: "me@example.test"}
	return conn, calendar.Collection{ID: "cal", Connection: "conn", ProviderID: "https://dav.example.test/cal/", Writable: true}, account
}

func TestCalendarSendingLimitsReachEveryOwner(t *testing.T) {
	runtime := NewCalendarRuntime(&createRoutingStore{}, nil, nil, CalendarOAuthConfig{})
	runtime.SetSendingLimits(SendingLimits{ScheduledSendsPerDay: limit.Fixed(9), RecipientsPerMessage: limit.Fixed(3)})
	if guests, invitations := runtime.creator.GuestLimit.At(context.Background()), runtime.Responses.DailyInvitationLimit.At(context.Background()); guests != 3 || invitations != 9 {
		t.Fatalf("%d %d", guests, invitations)
	}
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	ConfigureCalendarDelivery(runtime, account, nil, nil, nil, nil)
	if got := runtime.Worker.Mail.(CalendarMailDelivery).RecipientLimit.At(context.Background()); got != 3 {
		t.Fatalf("delivery limit %d", got)
	}
}

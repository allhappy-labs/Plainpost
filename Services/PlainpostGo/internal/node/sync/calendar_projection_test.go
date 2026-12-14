package sync

import (
	"context"
	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"strings"
	"testing"
	"time"
)

func TestInvitationProjectionRetainsLazyCalendar(t *testing.T) {
	n, err := provider.NormalizeMIMEMessage(strings.NewReader("Content-Type: text/calendar; method=REQUEST\r\n\r\nBEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	n.ProviderStableID = "m"
	n.ProviderThreadID = "t"
	n.ReceivedAt = time.Now()
	m, err := projectionMessage(&n, identity.LogicalMailboxID{}, rawProviderIdentities)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.CalendarParts) != 1 || m.CalendarParts[0].Method != "REQUEST" || len(m.CalendarParts[0].Bytes) != 0 || len(m.Attachments) != 0 {
		t.Fatalf("lost lazy descriptor: %+v", m)
	}
}

func TestInvitationPartSourceRejectsUnboundRuntime(t *testing.T) {
	source, ok := (&Runtime{}).AttachmentPartSource().(calendar.InvitationPartSource)
	if !ok {
		t.Fatal("runtime does not supply invitation discovery")
	}
	if _, err := source.DiscoverCalendarParts(context.Background(), provider.ProviderMessageRef{}); err == nil {
		t.Fatal("unbound discovery reached provider")
	}
}

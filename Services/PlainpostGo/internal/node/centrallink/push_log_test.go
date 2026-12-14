package centrallink

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// API-7: the overflow warning listed every dropped device ID at Warn, which
// is shipped. It now carries counts only.
func TestPushRecipientOverflowLogsCountsOnly(t *testing.T) {
	var recipients []notification.Recipient
	for index := range maxPushRecipients + 2 {
		device, err := identity.ParseDeviceID(fmt.Sprintf("70000000-0000-4000-8000-%012d", index+1))
		if err != nil {
			t.Fatal(err)
		}
		recipients = append(recipients, notification.Recipient{DeviceID: device})
	}
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	kept := capPushRecipients(recipients)
	if len(kept) != maxPushRecipients || kept[0].DeviceID != recipients[0].DeviceID {
		t.Fatalf("kept %d recipients", len(kept))
	}
	line := logs.String()
	if !strings.Contains(line, "recipients=7") || !strings.Contains(line, "dropped_count=2") {
		t.Fatalf("log = %q, want the counts", line)
	}
	for _, recipient := range recipients {
		if strings.Contains(line, recipient.DeviceID.String()) {
			t.Fatalf("log names device %s: %q", recipient.DeviceID, line)
		}
	}
}

package scheduler

import (
	"strings"
	"testing"
)

func payloadOfSize(t *testing.T, size int) []byte {
	t.Helper()
	raw := []byte(`{"p":"` + strings.Repeat("x", size-8) + `"}`)
	if len(raw) != size {
		t.Fatalf("built %d bytes, want %d", len(raw), size)
	}
	return raw
}

// #46: a bulk_mail payload may hold MaxBulkPayloadBytes; every other kind keeps MaxPayloadBytes, and so does a
// check that names no kind.
func TestValidPayloadForCapsByKind(t *testing.T) {
	if MaxBulkPayloadBytes != 160<<10 || MaxPayloadBytesFor(KindBulkMail) != MaxBulkPayloadBytes || MaxPayloadBytesFor(KindScheduledSend) != MaxPayloadBytes {
		t.Fatalf("caps = %d / %d", MaxPayloadBytesFor(KindBulkMail), MaxPayloadBytesFor(KindScheduledSend))
	}
	for _, tc := range []struct {
		kind string
		size int
		want bool
	}{
		{KindBulkMail, MaxBulkPayloadBytes, true},
		{KindBulkMail, MaxBulkPayloadBytes + 1, false},
		{KindBulkMail, MaxPayloadBytes + 1, true},
		{KindScheduledSend, MaxPayloadBytes, true},
		{KindScheduledSend, MaxPayloadBytes + 1, false},
		{KindFollowUp, MaxPayloadBytes + 1, false},
		{KindSnoozeReturn, MaxPayloadBytes + 1, false},
	} {
		if got := ValidPayloadFor(tc.kind, payloadOfSize(t, tc.size)); got != tc.want {
			t.Errorf("%s %d bytes = %v, want %v", tc.kind, tc.size, got, tc.want)
		}
	}
	if ValidPayload(payloadOfSize(t, MaxPayloadBytes+1)) {
		t.Error("ValidPayload took more than 16 KiB")
	}
	if !ValidAnyKindPayload(payloadOfSize(t, MaxBulkPayloadBytes)) || ValidAnyKindPayload(payloadOfSize(t, MaxBulkPayloadBytes+1)) {
		t.Error("ValidAnyKindPayload is not the bulk cap")
	}
	// The cap changes only the size: a large bulk payload is still refused when it isn't one JSON object.
	if ValidPayloadFor(KindBulkMail, []byte(`["`+strings.Repeat("x", 20000)+`"]`)) || ValidPayloadFor(KindBulkMail, []byte(`{"p":"\u0000"}`)) {
		t.Error("ValidPayloadFor took a payload ValidPayload refuses")
	}
}

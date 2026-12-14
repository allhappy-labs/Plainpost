package provider

import (
	"context"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	imapwire "github.com/allhappy-labs/plainpost/services/core/provider/imap/wire"
)

// TestMessageBoundCoversTheLargestDraft keeps a 35 MiB Node draft appendable and
// submittable: the operation bound, the APPEND literal bound and the draft bound agree.
func TestMessageBoundCoversTheLargestDraft(t *testing.T) {
	if MaxMessageBytes != mail.MaxDraftRFC5322Bytes || imapwire.MaxAppendBytes != MaxMessageBytes {
		t.Fatalf("message bounds = provider %d, imap %d, draft %d", MaxMessageBytes, imapwire.MaxAppendBytes, mail.MaxDraftRFC5322Bytes)
	}
	header := "Message-ID: <large@example.invalid>\r\n\r\n"
	atLimit := make([]byte, MaxMessageBytes)
	copy(atLimit, header)
	for index := len(header); index < len(atLimit); index++ {
		atLimit[index] = 'a'
	}
	if !validRFCMessage(atLimit, "<large@example.invalid>") {
		t.Fatal("a draft at the 35 MiB bound is not a valid provider message")
	}
	if validRFCMessage(append(atLimit, 'a'), "<large@example.invalid>") {
		t.Fatal("a message above the bound is valid")
	}
	if small, large := imapwire.AppendWindow(100), imapwire.AppendWindow(MaxMessageBytes); small != 2*time.Minute || large != 2*time.Minute+280*time.Second {
		t.Fatalf("APPEND windows = %v small, %v at the bound", small, large)
	}
}

// TestProviderCallLeaseCoversTheProviderWindows keeps the journal's provider-call lease
// (mail.ProviderCallLeaseFor, from the provider-start stamp) above the longest the session
// can take for the same message, so restart recovery never runs beside a live call.
func TestProviderCallLeaseCoversTheProviderWindows(t *testing.T) {
	for _, size := range []int{0, 100, 180 << 10, 4 << 20, MaxMessageBytes} {
		if lease, window := mail.ProviderCallLeaseFor(OperationAppend, size), AppendCallWindow(size); lease < window {
			t.Fatalf("append of %d bytes: lease %v < window %v", size, lease, window)
		}
		if lease, window := mail.ProviderCallLeaseFor(OperationSubmit, size), SubmitCallWindow(size); lease < window {
			t.Fatalf("submit of %d bytes: lease %v < window %v", size, lease, window)
		}
	}
	if mail.ProviderCallLeaseFor(OperationMove, MaxMessageBytes) != mail.ProviderCallLease {
		t.Fatal("an operation without a message got a size-scaled lease")
	}
	if mail.MaxProviderCallLease != mail.ProviderCallLeaseFor(OperationSubmit, MaxMessageBytes) || mail.MaxProviderCallLease < SubmitCallWindow(MaxMessageBytes) {
		t.Fatalf("MaxProviderCallLease = %v, largest submit window %v", mail.MaxProviderCallLease, SubmitCallWindow(MaxMessageBytes))
	}
}

// TestSentCopyGetsItsOwnWindowAfterAcceptance: a submission whose DATA used up its
// deadline still files its Sent copy, under SentCopyWindow, instead of failing it at once.
func TestSentCopyGetsItsOwnWindowAfterAcceptance(t *testing.T) {
	spent, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	sentCtx, stop := sentCopyContext(spent, MaxMessageBytes)
	defer stop()
	deadline, ok := sentCtx.Deadline()
	if sentCtx.Err() != nil || !ok || time.Until(deadline) < SentCopyWindow(MaxMessageBytes)-time.Minute {
		t.Fatalf("Sent copy context err=%v deadline=%v", sentCtx.Err(), deadline)
	}
	if small, large := SentCopyWindow(100), SentCopyWindow(MaxMessageBytes); small != 4*time.Minute || large != 4*time.Minute+280*time.Second {
		t.Fatalf("Sent copy windows = %v small, %v at the bound", small, large)
	}
}

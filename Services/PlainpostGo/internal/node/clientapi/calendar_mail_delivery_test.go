package clientapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const responseICS = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nBEGIN:VEVENT\r\nUID:u\r\nDTSTAMP:20260913T120000Z\r\nSEQUENCE:4\r\nDTSTART:20260914T090000Z\r\nDTEND:20260914T100000Z\r\nORGANIZER:mailto:host@example.test\r\nATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:me@example.test\r\nATTENDEE;PARTSTAT=ACCEPTED:mailto:guest@example.test\r\nSUMMARY:Original\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

const recurringResponseICS = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nBEGIN:VEVENT\r\nUID:series\r\nDTSTAMP:20260913T120000Z\r\nSEQUENCE:2\r\nDTSTART:20260914T090000Z\r\nDTEND:20260914T100000Z\r\nRRULE:FREQ=DAILY;COUNT=3\r\nORGANIZER:mailto:host@example.test\r\nATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:me@example.test\r\nATTENDEE;PARTSTAT=ACCEPTED:mailto:guest@example.test\r\nSUMMARY:Standup été\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

func calendarMIMEBody(t *testing.T, mime []byte) []byte {
	t.Helper()
	header, body, ok := bytes.Cut(mime, []byte("\r\n\r\n"))
	if !ok || !bytes.Contains(header, []byte("Content-Type: text/calendar; charset=utf-8; method=")) || !bytes.HasPrefix(header, []byte("Date: ")) && !bytes.Contains(header, []byte("\r\nDate: ")) {
		t.Fatalf("not an RFC 6047 calendar entity: %q", header)
	}
	if bytes.Contains(header, []byte("Content-Transfer-Encoding: base64")) {
		decoded, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(string(body), "\r\n", ""))
		if err != nil {
			t.Fatal(err)
		}
		return decoded
	}
	return body
}

func TestCalendarReceiptWireOmitsSentCopy(t *testing.T) {
	raw, err := encodeCalendarFamily("command-result", CalendarCommandResult{Receipt: calendar.Receipt{OperationID: "op", Owner: "email", Calendar: "confirmed", Delivery: "confirmed", SentCopy: "missing", Code: "submission_accepted", Event: "e", Revision: "r"}})
	if err != nil || bytes.Contains(raw, []byte("sentCopy")) || bytes.Contains(raw, []byte("missing")) {
		t.Fatal("closed receipt schema leaked internal Sent-copy progress", string(raw), err)
	}
}

func TestCalendarWorkerLifecycleWaitsForAdmittedTransition(t *testing.T) {
	entered := make(chan struct{})
	cancelled := make(chan struct{})
	release := make(chan struct{})
	runtime := &CalendarRuntime{StartInvitations: func(ctx context.Context, _ identity.AccountID) <-chan struct{} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			close(entered)
			<-ctx.Done()
			close(cancelled)
			<-release
		}()
		return done
	}}
	p := clientAPIHTTPPrincipalForPolicy()
	runtime.StartWorkers(context.Background(), p.AccountID)
	<-entered
	short, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if e := runtime.StopWorkers(short); e == nil {
		t.Fatal("shutdown abandoned an admitted transition")
	}
	<-cancelled
	close(release)
	long, done := context.WithTimeout(context.Background(), time.Second)
	defer done()
	if e := runtime.StopWorkers(long); e != nil {
		t.Fatal(e)
	}
}

const recurringOrganizerICS = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nBEGIN:VEVENT\r\nUID:weekly\r\nDTSTAMP:20260913T120000Z\r\nSEQUENCE:3\r\nDTSTART:20260914T090000Z\r\nDTEND:20260914T100000Z\r\nRRULE:FREQ=DAILY;COUNT=3\r\nORGANIZER:mailto:host@example.test\r\nATTENDEE;PARTSTAT=ACCEPTED:mailto:host@example.test\r\nATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:me@example.test\r\nATTENDEE;PARTSTAT=ACCEPTED:mailto:guest@example.test\r\nSUMMARY:Weekly\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

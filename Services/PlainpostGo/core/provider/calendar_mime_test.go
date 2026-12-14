package provider

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"io"
	"mime/quotedprintable"
	"strings"
	"testing"
)

func TestCalendarMIMEWithoutFilename(t *testing.T) {
	raw := "From: organizer@example.test\r\nTo: me@example.test\r\nMIME-Version: 1.0\r\nContent-Type: text/calendar; method=REQUEST; charset=utf-8\r\n\r\nBEGIN:VCALENDAR\r\nVERSION:2.0\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nUID:u1\r\nDTSTAMP:20260913T080000Z\r\nDTSTART:20260914T090000Z\r\nORGANIZER:mailto:organizer@example.test\r\nATTENDEE:mailto:me@example.test\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	parts, err := DecodeCalendarParts(strings.NewReader(raw))
	if err != nil || len(parts) != 1 || parts[0].Method != "REQUEST" {
		t.Fatalf("parts=%v err=%v", parts, err)
	}
}

func TestCalendarMIMEFormsAndBounds(t *testing.T) {
	for _, encoding := range []string{"8bit", "base64", "quoted-printable"} {
		payload := "BEGIN:VCALENDAR\r\nMETHOD:REQUEST\r\nEND:VCALENDAR\r\n"
		encoded := payload
		if encoding == "base64" {
			encoded = base64.StdEncoding.EncodeToString([]byte(payload))
		}
		if encoding == "quoted-printable" {
			var b bytes.Buffer
			w := quotedprintable.NewWriter(&b)
			w.Write([]byte(payload))
			w.Close()
			encoded = b.String()
		}
		raw := "MIME-Version: 1.0\r\nContent-Type: multipart/alternative; boundary=b\r\n\r\n--b\r\nContent-Type: text/plain\r\n\r\nHello\r\n--b\r\nContent-Type: text/calendar; method=REQUEST\r\nContent-Transfer-Encoding: " + encoding + "\r\n\r\n" + encoded + "\r\n--b--\r\n"
		parts, err := DecodeCalendarParts(strings.NewReader(raw))
		if err != nil || len(parts) != 1 || string(parts[0].Bytes) != payload {
			t.Fatalf("%s: %v %v", encoding, parts, err)
		}
		msg, err := NormalizeMIMEMessage(strings.NewReader(raw))
		if err != nil || len(msg.CalendarParts) != 1 || len(msg.Parts) != 0 || msg.CalendarParts[0].Path != "2" {
			t.Fatalf("descriptor %v %v", msg, err)
		}
	}
	_, err := DecodeCalendarParts(strings.NewReader("Content-Type: text/calendar\r\n\r\n" + strings.Repeat("x", (2<<20)+1)))
	if err == nil {
		t.Fatal("oversize accepted")
	}
}

func TestCalendarMIMEActualMetadataBackfillAndLazyFetch(t *testing.T) {
	raw := []byte("Content-Type: text/calendar; method=REQUEST\r\n\r\nBEGIN:VCALENDAR\r\nMETHOD:REQUEST\r\nEND:VCALENDAR\r\n")
	fixture, err := newLiveMIMEFixture(raw)
	if err != nil {
		t.Fatal(err)
	}
	server := startLiveMIMEFixtureServer(t, fixture)
	previous := runtimeTLSConfig
	runtimeTLSConfig = func(host string) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: server.roots}
	}
	t.Cleanup(func() { runtimeTLSConfig = previous })
	account := identity.AccountID{1}
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{1}, 32))
	opened, err := Open(context.Background(), SessionConfig{Account: account, Logical: logical, Provider: ProviderGeneric, IMAPUsername: "user", SMTPUsername: "user", Generic: &GenericProfile{Authentication: AuthenticationAppPassword, IMAP: Endpoint{Host: "localhost", Port: server.port(), Security: TransportImplicitTLS}, SMTP: Endpoint{Host: "localhost", Port: 1, Security: TransportSTARTTLS}, SentPolicy: SentDisabled}}, &recordingSecretStore{value: []byte("synthetic")})
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	ref := ProviderMessageRef{Mailbox: MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}, RawID: "1"}
	parts, err := DiscoverCalendarParts(context.Background(), opened, ref)
	if err != nil || len(parts) != 1 || parts[0].Method != "REQUEST" || len(parts[0].Bytes) != 0 {
		t.Fatalf("discovery %+v %v", parts, err)
	}
	part, err := opened.FetchPart(context.Background(), PartRequest{Ref: ref, Path: "1"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(part)
	part.Close()
	if err != nil || !strings.HasPrefix(string(b), "BEGIN:VCALENDAR") {
		t.Fatalf("lazy %q %v", b, err)
	}
	page, err := opened.Synchronize(context.Background(), SyncRequest{Mailbox: ref.Mailbox, Mode: SyncBaseline, PageSize: 1})
	if err != nil || len(page.Changes) != 1 || len(page.Changes[0].Message.CalendarParts) != 1 || len(page.Changes[0].Message.Parts) != 0 {
		t.Fatalf("metadata %+v %v", page, err)
	}
	for _, cmd := range server.commands() {
		if strings.Contains(cmd, " APPEND ") || strings.Contains(cmd, " STORE ") {
			t.Fatal("ingress wrote provider")
		}
	}
}

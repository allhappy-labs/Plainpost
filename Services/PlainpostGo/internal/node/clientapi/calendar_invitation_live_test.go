package clientapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/tenantkeystest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/jackc/pgx/v5/pgxpool"
	"io"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

const apiInvitationMIME = "From: org@example.test\r\nTo: me@example.test\r\nContent-Type: text/calendar; method=REQUEST\r\n\r\nBEGIN:VCALENDAR\r\nVERSION:2.0\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nUID:api-invite\r\nDTSTAMP:20260913T080000Z\r\nDTSTART:20260914T090000Z\r\nORGANIZER:mailto:org@example.test\r\nATTENDEE:mailto:me@example.test\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

type apiInvitationSource struct {
	offline bool
	calls   int
}

func (s *apiInvitationSource) DiscoverCalendarParts(context.Context, provider.ProviderMessageRef) ([]provider.CalendarPart, error) {
	parts, err := provider.DecodeCalendarParts(strings.NewReader(apiInvitationMIME))
	for i := range parts {
		parts[i].Bytes = nil
	}
	return parts, err
}
func (s *apiInvitationSource) FetchPart(_ context.Context, _ identity.LogicalMailboxID, q provider.PartRequest) (provider.FetchedPart, error) {
	s.calls++
	if s.offline {
		return nil, provider.ErrUnavailable
	}
	if q.Path != "1" {
		return nil, provider.ErrInvalid
	}
	parts, err := provider.DecodeCalendarParts(strings.NewReader(apiInvitationMIME))
	if err != nil {
		return nil, err
	}
	return apiInvitationPart{io.NopCloser(bytes.NewReader(parts[0].Bytes))}, nil
}

type apiInvitationPart struct{ io.ReadCloser }

func (apiInvitationPart) Descriptor() provider.PartDescriptor {
	return provider.PartDescriptor{Path: "1", MIMEType: "text/calendar"}
}
func (apiInvitationPart) BytesRead() uint64                 { return 0 }
func (apiInvitationPart) SHA256() ([sha256.Size]byte, bool) { return [sha256.Size]byte{}, false }
func TestInvitationLiveAuthenticatedAPIBackfillAndRetry(t *testing.T) {
	rawURL := os.Getenv("TEST_POSTGRES_URL")
	if rawURL == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
			t.Fatal("PG18 required")
		}
		t.Skip("PG18 fixture required")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, rawURL)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	var version string
	if err := admin.QueryRow(ctx, "SHOW server_version").Scan(&version); err != nil || !strings.HasPrefix(version, "18.") {
		t.Fatalf("PG18 %s %v", version, err)
	}
	schema := fmt.Sprintf("invitation_api_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
	u, _ := url.Parse(rawURL)
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	r, err := postgres.Open(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	r.SetContentSealer(contentseal.New(testContentKeys, r.TenantOf))
	defer r.Close()
	if err := r.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	p := clientAPIHTTPPrincipalForPolicy()
	if err := r.EnsureAccount(ctx, p.AccountID); err != nil {
		t.Fatal(err)
	}
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{4}, 32))
	if err := r.EnsureProviderMailbox(ctx, p.AccountID, logical, "INBOX", 1); err != nil {
		t.Fatal(err)
	}
	n, err := provider.NormalizeMIMEMessage(strings.NewReader(apiInvitationMIME))
	if err != nil {
		t.Fatal(err)
	}
	// This old message intentionally predates calendar descriptor storage.
	m := mail.Message{ID: "m", ThreadID: "t", From: []mail.Address{{Mailbox: n.From[0].Mailbox}}, To: []mail.Address{{Mailbox: n.To[0].Mailbox}}, ReceivedAt: time.Now()}
	delta := mail.ProviderDelta{LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, Revision: 1, Cursor: "c", Messages: []mail.Message{m}, Memberships: []mail.Membership{{LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, RawID: "1", MessageID: "m"}}}
	if _, err := r.CommitProjectionDelta(ctx, p.AccountID, delta); err != nil {
		t.Fatal(err)
	}
	// This message predates calendar descriptor capture: it has no marker.
	if _, err := admin.Exec(ctx, "DELETE FROM "+schema+".node_mail_calendar_discovery WHERE message_id='m'"); err != nil {
		t.Fatal(err)
	}
	source := &apiInvitationSource{offline: true}
	s := calendarTestService()
	s.calendar = NewCalendarRuntime(r, r, nil, CalendarOAuthConfig{}, source)
	assembleCalendarOwners(t, s.calendar, p.AccountID)
	// A failed leaf fetch is retried only after the bounded cooldown.
	now := time.Now()
	calendarIngressClock = func() time.Time { return now }
	t.Cleanup(func() { calendarIngressClock = time.Now })
	read := func() string {
		request := httptest.NewRequest("POST", "/v1/calendar/invitations", strings.NewReader(`{"kind":"node-calendar.invitation-read-request.v1","messageIDs":["m"]}`))
		request.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		policyHTTPHandler(s).ServeHTTP(w, request)
		if w.Code != 200 {
			t.Fatalf("API %d %s", w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	if got := read(); !strings.Contains(got, "pending_parse") {
		t.Fatalf("loading %s", got)
	}
	source.offline = false
	if got := read(); !strings.Contains(got, "pending_parse") || source.calls != 1 {
		t.Fatalf("retry before cooldown fetched again: calls=%d %s", source.calls, got)
	}
	now = now.Add(3 * time.Minute)
	got := read()
	if !strings.Contains(got, "api-invite") || strings.Contains(got, "BEGIN:VCALENDAR") || strings.Contains(got, "ContentType") {
		t.Fatalf("API projection %s", got)
	}
	rows, err := r.Invitations(ctx, p.AccountID, []string{"m"})
	if err != nil || len(rows) != 1 || source.calls != 2 {
		t.Fatalf("durable %+v calls=%d %v", rows, source.calls, err)
	}
	var writes int
	if err := admin.QueryRow(ctx, "SELECT count(*) FROM "+schema+".node_calendar_operations").Scan(&writes); err != nil || writes != 0 {
		t.Fatalf("ingest created provider operation %d %v", writes, err)
	}
}

// testContentKeys is the package tests' one content key provider: every
// repository a test opens seals under it.
var testContentKeys = tenantkeystest.NewEphemeral()

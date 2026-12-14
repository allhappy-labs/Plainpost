package clientapi

import (
	"bytes"
	"context"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"io"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/jackc/pgx/v5/pgxpool"
)

// discoverySource is the IMAP boundary: BODYSTRUCTURE discovery and leaf
// fetches. Each discovery call (single or batched) is one provider session.
type discoverySource struct {
	mu         sync.Mutex
	parts      map[string][]provider.CalendarPart
	body       []byte
	sessions   int
	discovered map[string]int
	fetches    int
}

func (s *discoverySource) DiscoverCalendarParts(_ context.Context, ref provider.ProviderMessageRef) ([]provider.CalendarPart, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions++
	s.discovered[ref.RawID]++
	return s.parts[ref.RawID], nil
}
func (s *discoverySource) DiscoverCalendarPartsBatch(_ context.Context, refs []provider.ProviderMessageRef) ([][]provider.CalendarPart, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions++
	out := make([][]provider.CalendarPart, len(refs))
	for i, ref := range refs {
		s.discovered[ref.RawID]++
		out[i] = s.parts[ref.RawID]
	}
	return out, nil
}
func (s *discoverySource) FetchPart(_ context.Context, _ identity.LogicalMailboxID, q provider.PartRequest) (provider.FetchedPart, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fetches++
	return apiInvitationPart{io.NopCloser(bytes.NewReader(s.body))}, nil
}

func TestCalendarLiveInvitationDiscoveryRunsOncePerMessageAndRequiresAssembly(t *testing.T) {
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
	schema := fmt.Sprintf("invitation_discovery_%d", time.Now().UnixNano())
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
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{7}, 32))
	if err := r.EnsureProviderMailbox(ctx, p.AccountID, logical, "INBOX", 1); err != nil {
		t.Fatal(err)
	}
	ids := []string{"legacy-invite", "legacy-plain", "current-plain"}
	delta := mail.ProviderDelta{LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, Revision: 1, Cursor: "c"}
	for i, id := range ids {
		delta.Messages = append(delta.Messages, mail.Message{ID: mail.MessageID(id), ThreadID: "thread", From: []mail.Address{{Mailbox: "org@example.test"}}, To: []mail.Address{{Mailbox: "me@example.test"}}, ReceivedAt: time.Now()})
		delta.Memberships = append(delta.Memberships, mail.Membership{LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, RawID: fmt.Sprint(i + 1), MessageID: mail.MessageID(id)})
	}
	if _, err := r.CommitProjectionDelta(ctx, p.AccountID, delta); err != nil {
		t.Fatal(err)
	}
	// The legacy messages predate calendar descriptor capture (no marker).
	if _, err := admin.Exec(ctx, `DO $$ BEGIN IF to_regclass('`+schema+`.node_mail_calendar_discovery') IS NOT NULL THEN DELETE FROM `+schema+`.node_mail_calendar_discovery WHERE message_id IN ('legacy-invite','legacy-plain'); END IF; END $$`); err != nil {
		t.Fatal(err)
	}
	described, err := provider.DecodeCalendarParts(strings.NewReader(apiInvitationMIME))
	if err != nil || len(described) != 1 {
		t.Fatal(described, err)
	}
	body := described[0].Bytes
	described[0].Bytes = nil
	source := &discoverySource{parts: map[string][]provider.CalendarPart{"1": described}, body: body, discovered: map[string]int{}}
	s := calendarTestService()
	s.calendar = NewCalendarRuntime(r, r, nil, CalendarOAuthConfig{}, source)
	read := func() CalendarInvitationReadResult {
		t.Helper()
		result, err := s.CalendarInvitations(ctx, p, CalendarInvitationReadRequest{MessageIDs: ids})
		if err != nil {
			t.Fatalf("invitation read: %v", err)
		}
		return result
	}

	// Unassembled runtime: no ingestion, discovery or invitation read.
	if _, err := s.CalendarInvitations(ctx, p, CalendarInvitationReadRequest{MessageIDs: ids}); ProblemCategory(err) != ProblemUnavailable {
		t.Fatalf("invitation read served by an unassembled calendar runtime: %v", err)
	}
	if source.sessions != 0 || source.fetches != 0 {
		t.Fatalf("unassembled runtime opened provider sessions: discovery=%d fetches=%d", source.sessions, source.fetches)
	}

	assembleCalendarOwners(t, s.calendar, p.AccountID)
	first := read()
	if len(first.Invitations) != 1 || first.Invitations[0].UID != "api-invite" {
		t.Fatalf("legacy invitation not discovered: %+v", first.Invitations)
	}
	sessions, fetches := source.sessions, source.fetches
	for i := 0; i < 3; i++ {
		if again := read(); len(again.Invitations) != 1 {
			t.Fatalf("reopen %d = %+v", i, again.Invitations)
		}
	}
	if source.discovered["1"] > 1 || source.discovered["2"] > 1 || source.discovered["3"] != 0 {
		t.Fatalf("discoveries per message = %v, want at most one for legacy messages and none for current ones", source.discovered)
	}
	if source.sessions != sessions || source.fetches != fetches || sessions > 1 {
		t.Fatalf("reopening repeated provider work: sessions %d -> %d (first read %d), fetches %d -> %d", sessions, source.sessions, sessions, fetches, source.fetches)
	}
	var writes int
	if err := admin.QueryRow(ctx, "SELECT count(*) FROM "+schema+".node_calendar_operations").Scan(&writes); err != nil || writes != 0 {
		t.Fatalf("discovery admitted provider operations: %d %v", writes, err)
	}
}

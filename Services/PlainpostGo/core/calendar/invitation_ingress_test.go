package calendar

import (
	"context"
	"crypto/sha256"
	"errors"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"io"
	"strings"
	"testing"
)

type ingressStore struct {
	invitationMemory
	parts []mail.CalendarPart
}

func (s *ingressStore) InvitationParts(context.Context, identity.AccountID, string) ([]mail.CalendarPart, provider.ProviderMessageRef, error) {
	return s.parts, provider.ProviderMessageRef{}, nil
}
func (s *ingressStore) SaveInvitationParts(_ context.Context, _ identity.AccountID, _ string, p []mail.CalendarPart) error {
	s.parts = p
	return nil
}

type ingressSource struct {
	fail       bool
	fetches    int
	discovered int
}

func (s *ingressSource) DiscoverCalendarParts(context.Context, provider.ProviderMessageRef) ([]provider.CalendarPart, error) {
	s.discovered++
	return []provider.CalendarPart{{Path: "2", Method: "REQUEST", ContentType: "text/calendar; method=REQUEST"}}, nil
}
func (s *ingressSource) FetchPart(_ context.Context, _ identity.LogicalMailboxID, q provider.PartRequest) (provider.FetchedPart, error) {
	s.fetches++
	if q.Path != "2" {
		return nil, errors.New("unrelated attachment fetched")
	}
	if s.fail {
		return nil, errors.New("offline")
	}
	return testCalendarPart{io.NopCloser(strings.NewReader("payload"))}, nil
}

type testCalendarPart struct{ io.ReadCloser }

func (testCalendarPart) Descriptor() provider.PartDescriptor {
	return provider.PartDescriptor{Path: "2", MIMEType: "text/calendar"}
}
func (testCalendarPart) BytesRead() uint64 { return 7 }
func (testCalendarPart) SHA256() ([sha256.Size]byte, bool) {
	return sha256.Sum256([]byte("payload")), true
}
func TestInvitationLazyRetryBackfillAndMethodAgreement(t *testing.T) {
	store := &ingressStore{}
	source := &ingressSource{fail: true}
	service := &InvitationService{Store: store, ParseInvitations: func([]byte) ([]Invitation, error) {
		return []Invitation{{UID: "u", Method: "REQUEST", Organizer: "org", Revision: "r", Stamp: "2026-09-13T08:00:00Z"}}, nil
	}, MessageIdentity: func(context.Context, identity.AccountID, string) (MessageProvenance, error) {
		return MessageProvenance{}, nil
	}}
	ingress := InvitationIngress{Store: store, Service: service, Source: source}
	a := identity.AccountID{1}
	ctx := context.Background()
	got, err := ingress.Read(ctx, a, []string{"m"})
	if err != nil || len(got) != 1 || got[0].State != "unresolved" || got[0].Revision != "pending_parse" {
		t.Fatalf("loading %+v %v", got, err)
	}
	source.fail = false
	got, err = ingress.Read(ctx, a, []string{"m"})
	if err != nil || len(got) != 1 || got[0].UID != "u" || source.discovered != 1 || source.fetches != 2 {
		t.Fatalf("retry %+v %v", got, err)
	}
	store.invitationMemory.rows = nil
	store.parts[0].Method = "CANCEL"
	got, err = ingress.Read(ctx, a, []string{"m"})
	if err != nil || got[0].State != "informational" {
		t.Fatalf("method mismatch %+v %v", got, err)
	}
}

func TestInvitationRetriesSecondPartAfterFirstPersisted(t *testing.T) {
	store := &ingressStore{invitationMemory: invitationMemory{rows: []Invitation{{ID: "first", MessageID: "m", UID: "u"}}}, parts: []mail.CalendarPart{{Path: "2", Method: "REQUEST", ContentType: "text/calendar"}}}
	source := &ingressSource{}
	service := &InvitationService{Store: store, ParseInvitations: func([]byte) ([]Invitation, error) {
		return []Invitation{{UID: "second", Method: "REQUEST", Organizer: "org", Revision: "r", Stamp: "2026-09-13T08:00:00Z"}}, nil
	}, MessageIdentity: func(context.Context, identity.AccountID, string) (MessageProvenance, error) {
		return MessageProvenance{}, nil
	}}
	ingress := InvitationIngress{Store: store, Service: service, Source: source}
	got, err := ingress.Read(context.Background(), identity.AccountID{1}, []string{"m"})
	if err != nil || len(got) != 2 || source.fetches != 1 {
		t.Fatalf("partial message never retried %+v %v", got, err)
	}
}

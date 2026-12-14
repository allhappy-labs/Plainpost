package calendar

import (
	"context"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"testing"
)

type reconcileStore struct {
	jobs    []Invitation
	target  InvitationTarget
	done    string
	claimed map[string]bool
}

func (s *reconcileStore) PendingInvitationJobs(context.Context, identity.AccountID) ([]Invitation, error) {
	return s.jobs, nil
}
func (s *reconcileStore) InvitationTarget(context.Context, identity.AccountID, Invitation) (InvitationTarget, error) {
	if s.target.Resource.ProviderID == "" {
		return InvitationTarget{}, ErrNotFound
	}
	return s.target, nil
}
func (s *reconcileStore) ClaimInvitationJob(_ context.Context, _ identity.AccountID, id string) (Invitation, bool, error) {
	if s.claimed == nil {
		s.claimed = map[string]bool{}
	}
	if s.claimed[id] {
		return Invitation{}, false, nil
	}
	s.claimed[id] = true
	for _, v := range s.jobs {
		if string(v.ID) == id {
			return v, true, nil
		}
	}
	return Invitation{}, false, nil
}
func (s *reconcileStore) FinishInvitationJob(_ context.Context, _ identity.AccountID, _ string, state string, result *InvitationResult) error {
	s.done = state
	if result != nil {
		s.target.Resource = result.Resource
	}
	return nil
}

type reconcileProvider struct {
	Provider
	resource Resource
	writes   int
	advance  bool
}

func (p *reconcileProvider) Get(context.Context, Collection, string) (Resource, error) {
	return p.resource, nil
}
func (p *reconcileProvider) Put(_ context.Context, _ Collection, r Resource, etag string) (Resource, error) {
	p.writes++
	if p.advance {
		if etag != p.resource.Revision {
			return Resource{}, ErrConflict
		}
		r.Revision = fmt.Sprintf("etag-%d", p.writes+1)
		p.resource = r
		return r, nil
	}
	if etag != "etag-1" {
		return Resource{}, ErrConflict
	}
	p.resource = r
	return r, nil
}
func TestInvitationReconcileOnlyTrustedLinkedCopy(t *testing.T) {
	for _, tc := range []struct {
		name            string
		trusted, linked bool
		want            int
		state           string
	}{{"unsolicited", true, false, 0, "skipped"}, {"untrusted", false, true, 0, "skipped"}, {"trusted-update", true, true, 1, "done"}, {"etag-conflict", true, true, 0, "review"}} {
		t.Run(tc.name, func(t *testing.T) {
			a := identity.AccountID{1}
			v := Invitation{ID: "first", MessageID: "m", Method: "REQUEST", State: "actionable", Trusted: tc.trusted, UID: "u", Organizer: "org", AttendeeAddress: "me"}
			target := InvitationTarget{Connection: Connection{Account: a, ID: "c", Kind: "caldav", Enabled: true}, Collection: Collection{ID: "col", Connection: "c", Writable: true}, Resource: Resource{Account: a, Connection: "c", Calendar: "col", ProviderID: "/e", Revision: "etag-1"}}
			if !tc.linked {
				target.Resource.ProviderID = ""
			}
			store := &reconcileStore{jobs: []Invitation{v}, target: target}
			p := &reconcileProvider{resource: target.Resource}
			if tc.name == "etag-conflict" {
				p.resource.Revision = "etag-2"
			}
			r := InvitationReconciler{Store: store, Factory: func(context.Context, Connection) (Provider, error) { return p, nil }, Apply: func(Resource, Invitation) ([]byte, error) { return []byte("changed"), nil }}
			if err := r.RunOnce(context.Background(), a); err != nil {
				t.Fatal(err)
			}
			if p.writes != tc.want {
				t.Fatalf("writes %d", p.writes)
			}
			// Ineligible work settles as skipped; only a trusted update that
			// conflicts with its linked copy needs review.
			if store.done != tc.state {
				t.Fatalf("job state %q, want %q", store.done, tc.state)
			}
			if err := r.RunOnce(context.Background(), a); err != nil {
				t.Fatal(err)
			}
			if p.writes != tc.want {
				t.Fatal("job replay")
			}
		})
	}
}

func TestInvitationReconcileCancelledLifecycleDoesNoWork(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := &InvitationReconciler{}
	r.Run(ctx, identity.AccountID{1})
}

func TestInvitationReconcilesAllInstancesInClaimedMessage(t *testing.T) {
	a := identity.AccountID{1}
	v := Invitation{ID: "first", MessageID: "m", Method: "REQUEST", State: "actionable", Trusted: true, UID: "u", Organizer: "org", AttendeeAddress: "me"}
	other := v
	other.ID = "second"
	other.RecurrenceID = "2026-09-14T09:00:00Z"
	target := InvitationTarget{Connection: Connection{Account: a, ID: "c", Kind: "caldav", Enabled: true}, Collection: Collection{ID: "col", Connection: "c", Writable: true}, Resource: Resource{Account: a, Connection: "c", Calendar: "col", ProviderID: "/e", Revision: "etag-1"}}
	store := &reconcileStore{jobs: []Invitation{v, other}, target: target}
	p := &reconcileProvider{resource: target.Resource, advance: true}
	r := InvitationReconciler{Store: store, Factory: func(context.Context, Connection) (Provider, error) { return p, nil }, Apply: func(Resource, Invitation) ([]byte, error) { return []byte("changed"), nil }}
	if err := r.RunOnce(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if store.target.Resource.Revision != "etag-3" {
		t.Fatalf("authoritative revision lost: %s", store.target.Resource.Revision)
	}
	if p.writes != 2 {
		t.Fatalf("lost instance: %d writes", p.writes)
	}
}

func TestCalendarInvitationReconcilerRechecksGenerationAfterPreparation(t *testing.T) {
	a := identity.AccountID{1}
	v := Invitation{ID: "i", Trusted: true, Method: "REQUEST", State: "actionable"}
	target := InvitationTarget{Connection: Connection{Account: a, ID: "c", Generation: 1, Enabled: true, Kind: "caldav"}, Collection: Collection{ID: "col", Connection: "c", Writable: true}, Resource: Resource{Account: a, Connection: "c", Calendar: "col", Kind: "caldav", ProviderID: "/e", Revision: "etag-1"}}
	s := &reconcileStore{jobs: []Invitation{v}, target: target}
	p := &reconcileProvider{resource: target.Resource}
	r := InvitationReconciler{Store: s, Factory: func(context.Context, Connection) (Provider, error) { return p, nil }, Apply: func(Resource, Invitation) ([]byte, error) {
		s.target.Connection.Generation = 2
		return []byte("update"), nil
	}}
	if e := r.RunOnce(context.Background(), a); e != nil {
		t.Fatal(e)
	}
	if p.writes != 0 || s.done != "review" {
		t.Fatal("stale reconciliation wrote", p.writes, s.done)
	}
}

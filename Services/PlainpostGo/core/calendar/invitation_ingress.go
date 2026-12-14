package calendar

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"io"
	"sort"
	"strings"
	"time"
)

type InvitationPartStore interface {
	InvitationStore
	InvitationParts(context.Context, identity.AccountID, string) ([]mail.CalendarPart, provider.ProviderMessageRef, error)
	SaveInvitationParts(context.Context, identity.AccountID, string, []mail.CalendarPart) error
}
type InvitationPartSource interface {
	FetchPart(context.Context, identity.LogicalMailboxID, provider.PartRequest) (provider.FetchedPart, error)
	DiscoverCalendarParts(context.Context, provider.ProviderMessageRef) ([]provider.CalendarPart, error)
}

// InvitationBatchPartSource discovers calendar leaves of several messages of
// one mailbox in a single provider session. Results align with the refs.
type InvitationBatchPartSource interface {
	DiscoverCalendarPartsBatch(context.Context, []provider.ProviderMessageRef) ([][]provider.CalendarPart, error)
}

// InvitationDiscovery is the durable per-message calendar discovery marker.
// "described" messages had their calendar leaves captured at sync, and
// "discovered" ones completed on-demand discovery (including empty results);
// neither is discovered again. Attempts bound provider work after failures.
type InvitationDiscovery struct {
	State       string
	Attempts    int
	AttemptedAt time.Time
}

// InvitationDiscoveryStore persists discovery markers; message erasure removes
// them with the message.
type InvitationDiscoveryStore interface {
	InvitationDiscovery(context.Context, identity.AccountID, string) (InvitationDiscovery, error)
	RecordInvitationAttempt(context.Context, identity.AccountID, string) error
	RecordInvitationDiscovered(context.Context, identity.AccountID, string, []mail.CalendarPart) error
}

// InvitationSettlementStore tells a stored invitation that is settled from one an ingest must redo (G5: a settled
// message's read is a read, with no parse and no write). What an ingest decided rests on the account's verified
// addresses (an attendee is the user's only through one) and on the message's calendar leaves: a message ingested
// against other verified addresses than the account's now, or with a leaf still without its bytes, is not settled.
type InvitationSettlementStore interface {
	// InvitationIdentity is a fingerprint of the account's verified addresses as an ingest reads them now.
	InvitationIdentity(context.Context, identity.AccountID) (string, error)
	// UnsettledInvitationMessages answers, of ids (a read's set), the messages with stored calendar leaves that have
	// a leaf without its bytes or were last ingested against another identity than current. One read.
	UnsettledInvitationMessages(ctx context.Context, a identity.AccountID, ids []string, current string) (map[string]bool, error)
	// RecordInvitationIngest notes that a message's stored leaves were ingested against identity.
	RecordInvitationIngest(ctx context.Context, a identity.AccountID, id, identity string) error
}

type InvitationIngress struct {
	Store   InvitationPartStore
	Service *InvitationService
	Source  InvitationPartSource
	// Now is the attempt clock; nil uses wall time.
	Now func() time.Time
}

const (
	// MaxInvitationsPerRead is the closed invitation-read-result bound.
	MaxInvitationsPerRead = 200
	// Provider work after a failed discovery or leaf fetch is bounded per
	// message: a few attempts with a cooldown, never one per thread open.
	maxDiscoveryAttempts  = 3
	discoveryCooldown     = 2 * time.Minute
	maxDiscoveriesPerRead = 32
)

// Placeholder revisions of synthetic informational invitations.
const (
	InvitationPendingParse = "pending_parse"
	InvitationInvalid      = "invalid_calendar"
	InvitationLimit        = "invitation_limit"
)

type ingressMessage struct {
	id        string
	rows      []Invitation
	parts     []mail.CalendarPart
	ref       provider.ProviderMessageRef
	discovery *InvitationDiscovery
	discover  bool
	pending   bool
	malformed bool
	limited   bool
	settled   bool
}

// Read performs bounded, on-demand loading for both new descriptors and old
// messages. Only selected calendar leaves are downloaded, never whole messages.
// A message synced before calendar descriptors existed is discovered at most
// once; later reads use its durable marker.
func (s *InvitationIngress) Read(ctx context.Context, a identity.AccountID, ids []string) ([]Invitation, error) {
	out, _, err := s.read(ctx, a, ids, false)
	return out, err
}

// ReadLocal is Read without provider work (a device writer's call: decision 5, reads by call, network by submit): it
// ingests the leaves already stored, and lists in work the messages whose leaves need the provider (a missing leaf, an
// old message's discovery) within the attempt bounds, recording no attempt. A message waiting for its discovery shows
// nothing yet; one waiting for a leaf shows pending_parse. The caller's loop runs Read for work.
func (s *InvitationIngress) ReadLocal(ctx context.Context, a identity.AccountID, ids []string) ([]Invitation, []string, error) {
	return s.read(ctx, a, ids, true)
}

func (s *InvitationIngress) read(ctx context.Context, a identity.AccountID, ids []string, local bool) ([]Invitation, []string, error) {
	if a.IsZero() || len(ids) == 0 || len(ids) > MaxInvitationsPerRead || s.Store == nil || s.Service == nil {
		return nil, nil, ErrInvalid
	}
	var work []string
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	markers, _ := s.Store.(InvitationDiscoveryStore)
	messages := make([]*ingressMessage, 0, len(ids))
	discoveries := 0
	for _, id := range ids {
		if id == "" || len(id) > 512 {
			return nil, nil, ErrInvalid
		}
		m := &ingressMessage{id: id}
		messages = append(messages, m)
		rows, err := s.Store.Invitations(ctx, a, []string{id})
		if err != nil {
			return nil, nil, err
		}
		parts, ref, err := s.Store.InvitationParts(ctx, a, id)
		if err != nil {
			return nil, nil, ErrNotFound
		}
		m.rows, m.parts, m.ref = rows, parts, ref
		if markers != nil {
			discovery, err := markers.InvitationDiscovery(ctx, a, id)
			if err != nil {
				return nil, nil, err
			}
			m.discovery = &discovery
		}
		if len(parts) > 0 || len(rows) > 0 {
			continue
		}
		if s.Source == nil || m.discovery != nil && (m.discovery.State == "described" || m.discovery.State == "discovered") {
			m.settled = true
			continue
		}
		if !s.mayAttempt(m.discovery) || discoveries >= maxDiscoveriesPerRead {
			m.pending = m.discovery == nil || m.discovery.Attempts < maxDiscoveryAttempts
			m.settled = true
			continue
		}
		if local {
			work = append(work, id)
			m.settled = true
			continue
		}
		m.discover = true
		discoveries++
	}
	if err := s.discover(ctx, a, messages, markers); err != nil {
		return nil, nil, err
	}
	for _, m := range messages {
		if m.settled || len(m.parts) == 0 {
			continue
		}
		needsProvider, err := s.ingest(ctx, a, m, markers, local)
		if err != nil {
			return nil, nil, err
		}
		if needsProvider {
			work = append(work, m.id)
		}
	}
	return boundInvitationRead(messages), work, nil
}

func (s *InvitationIngress) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *InvitationIngress) mayAttempt(d *InvitationDiscovery) bool {
	if d == nil {
		return true
	}
	return d.Attempts < maxDiscoveryAttempts && (d.AttemptedAt.IsZero() || !s.now().Before(d.AttemptedAt.Add(discoveryCooldown)))
}

// discover runs BODYSTRUCTURE discovery for queued messages, one provider
// session per mailbox when the source supports batches.
func (s *InvitationIngress) discover(ctx context.Context, a identity.AccountID, messages []*ingressMessage, markers InvitationDiscoveryStore) error {
	groups := map[string][]*ingressMessage{}
	var order []string
	for _, m := range messages {
		if !m.discover {
			continue
		}
		key := fmt.Sprintf("%x/%s/%d", m.ref.Mailbox.Logical.Bytes(), m.ref.Mailbox.Provider.ID, m.ref.Mailbox.Provider.Epoch)
		if _, ok := groups[key]; !ok {
			order = append(order, key)
		}
		groups[key] = append(groups[key], m)
	}
	batch, _ := s.Source.(InvitationBatchPartSource)
	for _, key := range order {
		group := groups[key]
		if markers != nil {
			for _, m := range group {
				if err := markers.RecordInvitationAttempt(ctx, a, m.id); err != nil {
					return err
				}
			}
		}
		results := make([][]provider.CalendarPart, len(group))
		failed := make([]bool, len(group))
		if batch != nil && len(group) > 1 {
			refs := make([]provider.ProviderMessageRef, len(group))
			for i, m := range group {
				refs[i] = m.ref
			}
			found, err := batch.DiscoverCalendarPartsBatch(ctx, refs)
			if err != nil || len(found) != len(group) {
				for i := range failed {
					failed[i] = true
				}
			} else {
				results = found
			}
		} else {
			for i, m := range group {
				found, err := s.Source.DiscoverCalendarParts(ctx, m.ref)
				results[i], failed[i] = found, err != nil
			}
		}
		for i, m := range group {
			if failed[i] {
				m.pending, m.settled = true, true
				continue
			}
			parts := []mail.CalendarPart{}
			for _, p := range results[i] {
				parts = append(parts, mail.CalendarPart{Path: p.Path, Method: p.Method, ContentType: p.ContentType})
			}
			if len(parts) > 256 {
				m.malformed, m.settled = true, true
				continue
			}
			var err error
			if markers != nil {
				err = markers.RecordInvitationDiscovered(ctx, a, m.id, parts)
			} else {
				err = s.Store.SaveInvitationParts(ctx, a, m.id, parts)
			}
			if err != nil {
				return err
			}
			m.parts = parts
			if len(parts) == 0 {
				m.settled = true
			}
		}
	}
	return nil
}

// ingest fetches missing calendar leaves (bounded by the attempt marker) and
// parses every leaf into durable invitations. local fetches nothing: it answers
// whether a missing leaf is left for a provider read.
func (s *InvitationIngress) ingest(ctx context.Context, a identity.AccountID, m *ingressMessage, markers InvitationDiscoveryStore, local bool) (needsProvider bool, err error) {
	parts := m.parts
	if len(parts) > 256 {
		return false, ErrInvalid
	}
	// The identity is read before the leaves are ingested: one that changes meanwhile leaves the message unsettled,
	// so the next read ingests it again.
	settlement, _ := s.Store.(InvitationSettlementStore)
	var ingestedAs string
	if settlement != nil {
		if ingestedAs, err = settlement.InvitationIdentity(ctx, a); err != nil {
			return false, err
		}
	}
	missing := false
	for _, p := range parts {
		missing = missing || len(p.Bytes) == 0
	}
	fetch := missing && s.Source != nil
	if missing && s.Source == nil {
		m.pending = true
	}
	if fetch && !m.discover {
		// Discovery in this read already recorded the attempt.
		if !s.mayAttempt(m.discovery) {
			fetch = false
			m.pending = m.discovery.Attempts < maxDiscoveryAttempts
		} else if local {
			fetch, needsProvider, m.pending = false, true, true
		} else if markers != nil {
			if err := markers.RecordInvitationAttempt(ctx, a, m.id); err != nil {
				return false, err
			}
		}
	}
	total := 0
	for i := range parts {
		p := &parts[i]
		if len(p.Bytes) == 0 {
			if !fetch {
				continue
			}
			part, e := s.Source.FetchPart(ctx, m.ref.Mailbox.Logical, provider.PartRequest{Ref: m.ref, Path: p.Path})
			if e != nil {
				m.pending = true
				continue
			}
			b, e := io.ReadAll(io.LimitReader(part, provider.MaxCalendarBytes+1))
			_ = part.Close()
			if e != nil {
				m.pending = true
				continue
			}
			if len(b) > provider.MaxCalendarBytes {
				m.malformed = true
				continue
			}
			p.Bytes = b
		}
		total += len(p.Bytes)
		if total > provider.MaxCalendarBytes {
			return false, ErrInvalid
		}
		parsed, e := s.Service.ParseInvitations(p.Bytes)
		if e != nil {
			m.malformed = true
			continue
		}
		agree := true
		for _, v := range parsed {
			if strings.ToUpper(p.Method) != v.Method {
				agree = false
			}
		}
		if !agree {
			m.malformed = true
			continue
		}
		if _, e = s.Service.IngestInvitation(ctx, a, m.id, p.Bytes); e != nil {
			if errors.Is(e, ErrInvitationLimit) {
				m.limited = true
			} else {
				m.malformed = true
			}
			continue
		}
	}
	if err := s.Store.SaveInvitationParts(ctx, a, m.id, parts); err != nil {
		return false, err
	}
	if settlement != nil {
		if err := settlement.RecordInvitationIngest(ctx, a, m.id, ingestedAs); err != nil {
			return false, err
		}
	}
	rows, err := s.Store.Invitations(ctx, a, []string{m.id})
	if err != nil {
		return false, err
	}
	m.rows = rows
	return needsProvider, nil
}

// boundInvitationRead assembles per-message results in request order within
// the closed 200-invitation bound. A message that cannot fit is represented by
// one informational invitation_limit placeholder instead of failing the read.
func boundInvitationRead(messages []*ingressMessage) []Invitation {
	results := make([][]Invitation, len(messages))
	for i, m := range messages {
		rows := append([]Invitation(nil), m.rows...)
		switch {
		case m.limited || len(rows) > MaxInvitationsPerRead:
			rows = []Invitation{pendingInvitation(m.id, "informational", InvitationLimit)}
		case m.pending:
			rows = append(rows, pendingInvitation(m.id, "unresolved", InvitationPendingParse))
		case m.malformed:
			rows = append(rows, pendingInvitation(m.id, "informational", InvitationInvalid))
		}
		results[i] = rows
	}
	total := 0
	for _, rows := range results {
		total += len(rows)
	}
	if total > MaxInvitationsPerRead {
		order := make([]int, len(results))
		for i := range order {
			order[i] = i
		}
		sort.SliceStable(order, func(i, j int) bool { return len(results[order[i]]) > len(results[order[j]]) })
		for _, i := range order {
			if total <= MaxInvitationsPerRead {
				break
			}
			if len(results[i]) <= 1 {
				continue
			}
			total -= len(results[i]) - 1
			results[i] = []Invitation{pendingInvitation(messages[i].id, "informational", InvitationLimit)}
		}
	}
	out := []Invitation{}
	for _, rows := range results {
		out = append(out, rows...)
	}
	return out
}

func pendingInvitation(id, state, revision string) Invitation {
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(id)))
	return Invitation{ID: InvitationID(key), Event: EventID(key), MessageID: id, UID: key, State: state, Revision: revision}
}

// Peek answers what a read would without provider work or writes (a device's call: decision 5, reads by call, network
// by submit; a reader core's handle is read-only): the stored invitations; for a message whose calendar leaves are
// stored but not ingested yet, a pending_parse placeholder (invalid_calendar when its stored bytes don't parse); for a
// message never described nor discovered, nothing. work lists the messages a full Read would do something for
// (ingest stored leaves, fetch a missing leaf or discover the message's parts, within the attempt bounds): the writer
// hands them to its loop, which runs Read and says calendarChanged{invitations}.
func (s *InvitationIngress) Peek(ctx context.Context, a identity.AccountID, ids []string) (invitations []Invitation, work []string, err error) {
	if a.IsZero() || len(ids) == 0 || len(ids) > MaxInvitationsPerRead || s.Store == nil || s.Service == nil {
		return nil, nil, ErrInvalid
	}
	markers, _ := s.Store.(InvitationDiscoveryStore)
	for _, id := range ids {
		if id == "" || len(id) > 512 {
			return nil, nil, ErrInvalid
		}
	}
	// Every message's stored invitations in one read (G5: 200 IDs, not 200 reads); a set past the store's bound of
	// one read is read message by message, as before.
	stored, batched := map[string][]Invitation{}, true
	if all, err := s.Store.Invitations(ctx, a, ids); errors.Is(err, ErrInvalid) {
		batched = false
	} else if err != nil {
		return nil, nil, err
	} else {
		for _, v := range all {
			stored[v.MessageID] = append(stored[v.MessageID], v)
		}
	}
	// Stored invitations are settled unless the store says otherwise (InvitationSettlementStore): one more read for
	// the set, and the account's identity.
	var unsettled map[string]bool
	if settlement, ok := s.Store.(InvitationSettlementStore); ok {
		current, err := settlement.InvitationIdentity(ctx, a)
		if err != nil {
			return nil, nil, err
		}
		if unsettled, err = settlement.UnsettledInvitationMessages(ctx, a, ids, current); err != nil {
			return nil, nil, err
		}
	}
	messages := make([]*ingressMessage, 0, len(ids))
	for _, id := range ids {
		m := &ingressMessage{id: id}
		messages = append(messages, m)
		rows := stored[id]
		if !batched {
			var err error
			if rows, err = s.Store.Invitations(ctx, a, []string{id}); err != nil {
				return nil, nil, err
			}
		}
		if len(rows) > 0 && !unsettled[id] {
			// Settled: the stored rows are the answer, and nothing else is read for the message.
			m.rows = rows
			continue
		}
		parts, _, err := s.Store.InvitationParts(ctx, a, id)
		if err != nil {
			return nil, nil, ErrNotFound
		}
		m.rows, m.parts = rows, parts
		if markers != nil {
			discovery, err := markers.InvitationDiscovery(ctx, a, id)
			if err != nil {
				return nil, nil, err
			}
			m.discovery = &discovery
		}
		if len(parts) == 0 && len(rows) > 0 {
			continue
		}
		if len(parts) == 0 {
			settled := m.discovery != nil && (m.discovery.State == "described" || m.discovery.State == "discovered")
			if !settled && s.Source != nil && s.mayAttempt(m.discovery) {
				work = append(work, id)
			}
			continue
		}
		missing := false
		for _, p := range parts {
			missing = missing || len(p.Bytes) == 0
		}
		if missing {
			if s.Source != nil && s.mayAttempt(m.discovery) {
				work = append(work, id)
			}
			m.pending = m.discovery == nil || m.discovery.Attempts < maxDiscoveryAttempts
			continue
		}
		if len(rows) > 0 {
			// Every leaf is stored and ingested, against another identity: the stored rows stand until the ingest.
			work = append(work, id)
			continue
		}
		// Every leaf is stored: a parse (no writes) tells a pending ingest from a leaf that never will.
		m.pending = true
		for _, p := range parts {
			parsed, e := s.Service.ParseInvitations(p.Bytes)
			agree := e == nil
			for _, v := range parsed {
				agree = agree && strings.ToUpper(p.Method) == v.Method
			}
			if !agree {
				m.pending, m.malformed = false, true
				break
			}
		}
		if m.pending {
			work = append(work, id)
		}
	}
	return boundInvitationRead(messages), work, nil
}

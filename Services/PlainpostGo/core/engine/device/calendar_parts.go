package device

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The calendar's on-demand discovery source on the device (phase 7 plan, P7-i1; decision 10): mail synced before the
// calendar-parts hook stored its leaves (before P7-i1, or before the calendar file existed) is discovered through the
// account's IMAP session (BODYSTRUCTURE only, provider.DiscoverCalendarPartsBatch), and a leaf the sync couldn't
// fetch is fetched alone. The calendar engine's loop is the only caller (InvitationIngress.Read, bounded by the
// discovery markers' attempts); each call is a checkpointed run, so a suspend or Close stops it. Leaves are mail
// content: nothing is logged.

// CalendarPartSource is the engine's on-demand discovery source (calendar.InvitationPartSource and
// InvitationBatchPartSource).
type CalendarPartSource struct{ e *Engine }

// CalendarParts answers the engine's discovery source.
func (e *Engine) CalendarParts() *CalendarPartSource { return &CalendarPartSource{e: e} }

// account is the registered account whose logical mailbox is logical (the device derives one per account).
func (s *CalendarPartSource) account(logical identity.LogicalMailboxID) (string, bool) {
	for _, id := range s.e.cfg.Accounts.IDs() {
		if logicalMailbox(id) == logical {
			return id, true
		}
	}
	return "", false
}

// FetchPart fetches one calendar leaf, read whole (within provider.MaxCalendarBytes + 1) before the session closes.
func (s *CalendarPartSource) FetchPart(ctx context.Context, logical identity.LogicalMailboxID, request provider.PartRequest) (provider.FetchedPart, error) {
	if request.Ref.Mailbox.Logical != logical || request.Ref.Mailbox.Validate() != nil {
		return nil, provider.ErrInvalid
	}
	accountID, ok := s.account(logical)
	if !ok {
		return nil, provider.ErrNotFound
	}
	run, done, err := s.e.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	var out *fetchedLeaf
	err = s.e.withSession(run, accountID, func(session provider.ProviderSession) error {
		part, err := session.FetchPart(run, request)
		if err != nil {
			return err
		}
		defer part.Close()
		payload, err := io.ReadAll(io.LimitReader(part, provider.MaxCalendarBytes+1))
		if err != nil {
			return err
		}
		out = &fetchedLeaf{Reader: bytes.NewReader(payload), descriptor: part.Descriptor(), payload: payload}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// DiscoverCalendarParts discovers one message's calendar leaves.
func (s *CalendarPartSource) DiscoverCalendarParts(ctx context.Context, ref provider.ProviderMessageRef) ([]provider.CalendarPart, error) {
	results, err := s.DiscoverCalendarPartsBatch(ctx, []provider.ProviderMessageRef{ref})
	if err != nil {
		return nil, err
	}
	return results[0], nil
}

// DiscoverCalendarPartsBatch discovers several messages of one mailbox on one session.
func (s *CalendarPartSource) DiscoverCalendarPartsBatch(ctx context.Context, refs []provider.ProviderMessageRef) ([][]provider.CalendarPart, error) {
	if len(refs) == 0 {
		return nil, provider.ErrInvalid
	}
	for _, ref := range refs {
		if ref.Mailbox != refs[0].Mailbox || ref.Mailbox.Validate() != nil {
			return nil, provider.ErrInvalid
		}
	}
	accountID, ok := s.account(refs[0].Mailbox.Logical)
	if !ok {
		return nil, provider.ErrNotFound
	}
	run, done, err := s.e.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	var out [][]provider.CalendarPart
	err = s.e.withSession(run, accountID, func(session provider.ProviderSession) error {
		var err error
		out, err = provider.DiscoverCalendarPartsBatch(run, session, refs)
		return err
	})
	if err != nil {
		return nil, err
	}
	if len(out) != len(refs) {
		return nil, provider.ErrInvalid
	}
	return out, nil
}

// fetchedLeaf is a leaf read whole, outliving its session.
type fetchedLeaf struct {
	*bytes.Reader
	descriptor provider.PartDescriptor
	payload    []byte
}

func (f *fetchedLeaf) Close() error                        { return nil }
func (f *fetchedLeaf) Descriptor() provider.PartDescriptor { return f.descriptor }
func (f *fetchedLeaf) BytesRead() uint64                   { return uint64(len(f.payload)) }
func (f *fetchedLeaf) SHA256() ([sha256.Size]byte, bool)   { return sha256.Sum256(f.payload), true }

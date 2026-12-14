package sync

import (
	"context"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// runtimePartSource is the private Task 5 adapter over the already-owned Task
// 4 command lane. It deliberately has no constructor and does not expose a
// ProviderSession: only Runtime can bind a committed attachment request to an
// active worker's SessionOwner.
type runtimePartSource struct{ runtime *Runtime }

// AttachmentPartSource returns the opaque adapter used by Sync Node assembly.
// Its concrete type remains private, so this is not a second caller API for
// provider sessions or attachment lifecycle state.
func (runtime *Runtime) AttachmentPartSource() attachment.PartSource {
	return &runtimePartSource{runtime: runtime}
}

// FetchPart accepts only the exact provider mailbox reference captured from a
// committed projection. In particular, a logical mailbox alone is not enough:
// a changed provider mailbox ID or epoch must not fetch bytes through an old
// SessionOwner.
func (source *runtimePartSource) FetchPart(ctx context.Context, logical identity.LogicalMailboxID, request provider.PartRequest) (provider.FetchedPart, error) {
	if source == nil || source.runtime == nil || ctx == nil || logical == (identity.LogicalMailboxID{}) || request.Ref.Mailbox.Logical != logical || request.Ref.Mailbox.Validate() != nil {
		return nil, provider.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	runtime := source.runtime
	runtime.mu.Lock()
	if !runtime.running || runtime.stopping || runtime.unconfigured || runtime.fatal != nil || runtime.runCtx == nil || runtime.runCtx.Err() != nil || runtime.account.IsZero() {
		runtime.mu.Unlock()
		return nil, provider.ErrUnavailable
	}
	var selected *managedWorker
	for _, worker := range runtime.workers {
		if worker == nil || worker.worker.Account != runtime.account || worker.worker.Mailbox != request.Ref.Mailbox {
			continue
		}
		if selected != nil && selected.worker.Owner != worker.worker.Owner {
			runtime.mu.Unlock()
			return nil, provider.ErrUnavailable
		}
		selected = worker
	}
	runtime.mu.Unlock()
	if selected == nil || selected.isRetired() || selected.worker.Owner == nil {
		return nil, provider.ErrInvalid
	}
	var part provider.FetchedPart
	err := selected.worker.Owner.WithSession(ctx, func(session provider.ProviderSession) error {
		var fetchErr error
		part, fetchErr = session.FetchPart(ctx, request)
		return fetchErr
	})
	if err != nil {
		return nil, err
	}
	return part, nil
}

// DiscoverCalendarParts shares the existing worker/session ownership lane.
func (source *runtimePartSource) DiscoverCalendarParts(ctx context.Context, ref provider.ProviderMessageRef) ([]provider.CalendarPart, error) {
	results, err := source.DiscoverCalendarPartsBatch(ctx, []provider.ProviderMessageRef{ref})
	if err != nil {
		return nil, err
	}
	return results[0], nil
}

// DiscoverCalendarPartsBatch discovers several messages of one mailbox through
// that mailbox's session owner in one provider connection.
func (source *runtimePartSource) DiscoverCalendarPartsBatch(ctx context.Context, refs []provider.ProviderMessageRef) ([][]provider.CalendarPart, error) {
	if len(refs) == 0 {
		return nil, provider.ErrInvalid
	}
	for _, ref := range refs {
		if ref.Mailbox != refs[0].Mailbox {
			return nil, provider.ErrInvalid
		}
	}
	ref := refs[0]
	if source == nil || source.runtime == nil || ctx == nil || ref.Mailbox.Validate() != nil {
		return nil, provider.ErrInvalid
	}
	runtime := source.runtime
	runtime.mu.Lock()
	if !runtime.running || runtime.stopping || runtime.unconfigured || runtime.fatal != nil || runtime.runCtx == nil || runtime.runCtx.Err() != nil || runtime.account.IsZero() {
		runtime.mu.Unlock()
		return nil, provider.ErrUnavailable
	}
	var selected *managedWorker
	for _, worker := range runtime.workers {
		if worker != nil && worker.worker.Account == runtime.account && worker.worker.Mailbox == ref.Mailbox {
			if selected != nil && selected.worker.Owner != worker.worker.Owner {
				runtime.mu.Unlock()
				return nil, provider.ErrUnavailable
			}
			selected = worker
		}
	}
	runtime.mu.Unlock()
	if selected == nil || selected.isRetired() || selected.worker.Owner == nil {
		return nil, provider.ErrInvalid
	}
	var parts [][]provider.CalendarPart
	err := selected.worker.Owner.WithSession(ctx, func(session provider.ProviderSession) error {
		var e error
		parts, e = provider.DiscoverCalendarPartsBatch(ctx, session, refs)
		return e
	})
	return parts, err
}

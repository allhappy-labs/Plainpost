package ffi

import (
	"context"
	"encoding/json"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The release hosts' store writes (P6-f, phase 6 plan, decision 6). JournalIntent, ApplyMirrorBatch and
// QueuedChange are DEBUG-only; the ops a release host still writes go through these three kinds, each a subset of
// its parent's op union: AccountStoreWrite (journal family), HostMirrorWrite (mirror family) and HostQueuedWrite
// (queued family). They run in applyNodeStore with the parent's transaction, role and refusal rules and answer the
// parent's result; local writes, call- and submit-able.

func init() {
	registerSubmit(submitSpec{Kind: api.AccountStoreWriteKind, Has: func(r api.Request) bool { return r.AccountStoreWrite != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			journalOps := make([]api.JournalOp, len(request.AccountStoreWrite.Ops))
			for index, op := range request.AccountStoreWrite.Ops {
				journalOps[index] = accountStoreJournalOp(op)
			}
			return c.applyNodeStore(ctx, sqlite.FamilyJournal, marshalers(journalOps), journalOps)
		},
	})
	registerSubmit(submitSpec{Kind: api.HostMirrorWriteKind, Has: func(r api.Request) bool { return r.HostMirrorWrite != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			return c.applyNodeStore(ctx, sqlite.FamilyMirror, marshalers(request.HostMirrorWrite.Ops), nil)
		},
	})
	registerSubmit(submitSpec{Kind: api.HostQueuedWriteKind, Has: func(r api.Request) bool { return r.HostQueuedWrite != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			return c.applyNodeStore(ctx, sqlite.FamilyQueued, marshalers(request.HostQueuedWrite.Ops), nil)
		},
	})

	registerBounds("accountStoreWrite", func(r api.Request, b *bounds) {
		w := r.AccountStoreWrite
		if w == nil {
			return
		}
		b.items("ops", len(w.Ops), api.AccountStoreWriteOpsMinItems, api.AccountStoreWriteOpsMaxItems)
		for _, op := range w.Ops {
			b.journalOp(accountStoreJournalOp(op))
		}
	})
	registerBounds("hostMirrorWrite", func(r api.Request, b *bounds) {
		w := r.HostMirrorWrite
		if w == nil {
			return
		}
		b.items("ops", len(w.Ops), api.HostMirrorWriteOpsMinItems, api.HostMirrorWriteOpsMaxItems)
		for _, op := range w.Ops {
			b.mirrorOp(api.MirrorOp{
				RecordDesiredSeen:        op.RecordDesiredSeen,
				WithdrawSeenIntent:       op.WithdrawSeenIntent,
				HideForNodeBulkJob:       op.HideForNodeBulkJob,
				MarkNodeBulkJobScheduled: op.MarkNodeBulkJobScheduled,
				ReleaseNodeBulkJob:       op.ReleaseNodeBulkJob,
			})
		}
	})
	registerBounds("hostQueuedWrite", func(r api.Request, b *bounds) {
		if w := r.HostQueuedWrite; w != nil {
			b.items("ops", len(w.Ops), api.HostQueuedWriteOpsMinItems, api.HostQueuedWriteOpsMaxItems)
		}
	})
}

// accountStoreJournalOp is an AccountStoreWrite op as the JournalIntent op it is.
func accountStoreJournalOp(op api.AccountStoreOp) api.JournalOp {
	return api.JournalOp{
		CacheAccountSetup:          op.CacheAccountSetup,
		SaveSyncPreferences:        op.SaveSyncPreferences,
		SaveMailboxSyncPreference:  op.SaveMailboxSyncPreference,
		PurgeAccountMail:           op.PurgeAccountMail,
		AdoptImplicitDirectSources: op.AdoptImplicitDirectSources,
	}
}

func marshalers[T json.Marshaler](ops []T) []json.Marshaler {
	out := make([]json.Marshaler, len(ops))
	for index, op := range ops {
		out[index] = op
	}
	return out
}

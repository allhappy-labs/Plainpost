package ffi

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The store's sources and its change log (P4-e1): MailSources, ChangesSince, and TrimChanges on the writer;
// ChangeSetSince, the log reduced to what changed by ID, and DebugSeedChanges, its vectors' seeding (client-runtime B1).

func init() {
	registerRead(readSpec{
		Kind:        api.MailSourcesKind,
		Uncancelled: always,
		Has:         func(r api.Request) bool { return r.MailSources != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, _ api.Request) (api.Result, error) {
			rows, err := db.MailSources(ctx)
			if err != nil {
				return api.Result{}, err
			}
			sources := make([]api.MailSourceRow, len(rows))
			for i, row := range rows {
				sources[i] = api.MailSourceRow{AccountID: row.AccountID, Source: row.Kind, Mode: row.Mode, NodeID: row.NodeID,
					LogicalMailboxID: row.LogicalMailboxID, ProviderIdentity: row.ProviderIdentity, Generation: row.Generation}
			}
			return api.Result{MailSourcesResult: &api.MailSourcesResult{Sources: sources}}, nil
		},
	})
	registerRead(readSpec{
		Kind:        api.ChangesSinceKind,
		Uncancelled: func(r api.Request) bool { return r.ChangesSince.Limit <= uncancelledItems },
		Has:         func(r api.Request) bool { return r.ChangesSince != nil },
		Validate: func(r api.Request) error {
			c := r.ChangesSince
			if c.Seq < api.ChangesSinceSeqMinimum {
				return fmt.Errorf("seq %d is below %d", c.Seq, api.ChangesSinceSeqMinimum)
			}
			if c.Limit < api.ChangesSinceLimitMinimum || c.Limit > api.ChangesSinceLimitMaximum {
				return fmt.Errorf("limit %d is outside %d…%d", c.Limit, api.ChangesSinceLimitMinimum, api.ChangesSinceLimitMaximum)
			}
			return nil
		},
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			rows, err := db.ChangesSince(ctx, r.ChangesSince.Seq, int(r.ChangesSince.Limit))
			if err != nil {
				return api.Result{}, err
			}
			changes := make([]api.CoreChange, len(rows))
			for i, row := range rows {
				changes[i] = api.CoreChange{Seq: row.Seq, Change: row.Kind, Ids: nonNil(row.IDs), Created: row.Created}
				if detail := row.Detail; detail != nil {
					changes[i].Detail = &api.CoreChangeDetail{Message: detail.Message, From: detail.From, To: detail.To}
				}
				if source := row.Source; source != nil {
					changes[i].Source = &api.CoreSourceChange{Account: source.Account, From: source.From, To: source.To,
						Generation: source.Generation, EndDirectWork: source.EndDirectWork}
				}
				// Client-runtime B1: the accounts and threads it touched (absent: none), and overflow only when set.
				changes[i].AccountIDs, changes[i].ThreadIDs = row.AccountIDs, row.ThreadIDs
				if row.Overflow {
					overflow := true
					changes[i].Overflow = &overflow
				}
			}
			return api.Result{ChangesSinceResult: &api.ChangesSinceResult{Changes: changes, Epoch: db.Epoch()}}, nil
		},
	})
	registerRead(readSpec{
		Kind: api.ChangeSetSinceKind,
		// A keyset page, then key lookups the set caps at ChangeSetIDsBound messages and threads: uncancelled for
		// up to uncancelledChangeSetEntries entries.
		Uncancelled: func(r api.Request) bool { return r.ChangeSetSince.Limit <= uncancelledChangeSetEntries },
		Has:         func(r api.Request) bool { return r.ChangeSetSince != nil },
		Validate: func(r api.Request) error {
			c := r.ChangeSetSince
			if c.Seq < api.ChangeSetSinceSeqMinimum {
				return fmt.Errorf("seq %d is below %d", c.Seq, api.ChangeSetSinceSeqMinimum)
			}
			if c.Limit < api.ChangeSetSinceLimitMinimum || c.Limit > api.ChangeSetSinceLimitMaximum {
				return fmt.Errorf("limit %d is outside %d…%d", c.Limit, api.ChangeSetSinceLimitMinimum, api.ChangeSetSinceLimitMaximum)
			}
			return nil
		},
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			set, err := db.ChangeSetSince(ctx, r.ChangeSetSince.Seq, int(r.ChangeSetSince.Limit))
			if err != nil {
				return api.Result{}, err
			}
			return api.Result{ChangeSetSinceResult: changeSetResult(set, db.Epoch())}, nil
		},
	})
	registerRead(readSpec{
		Kind: api.TrimChangesKind,
		Has:  func(r api.Request) bool { return r.TrimChanges != nil },
		Validate: func(r api.Request) error {
			if r.TrimChanges.BelowSeq < api.TrimChangesBelowSeqMinimum {
				return fmt.Errorf("belowSeq %d is below %d", r.TrimChanges.BelowSeq, api.TrimChangesBelowSeqMinimum)
			}
			return nil
		},
		WriterAnswer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			deleted, err := db.TrimChanges(ctx, r.TrimChanges.BelowSeq)
			if err != nil {
				return api.Result{}, err
			}
			return api.Result{TrimChangesResult: &api.TrimChangesResult{Deleted: deleted}}, nil
		},
	})
}

// uncancelledChangeSetEntries is the most entries a ChangeSetSince call reads on a context Close doesn't cancel.
const uncancelledChangeSetEntries = 100

// changeSetResult is set on the wire: every list present (empty when nothing), the times only with entries.
func changeSetResult(set store.ChangeSet, epoch string) *api.ChangeSetSinceResult {
	result := &api.ChangeSetSinceResult{Epoch: epoch, ThroughSeq: set.ThroughSeq, More: set.More, Reset: set.Reset,
		Unnamed: make([]api.ChangeScope, len(set.Unnamed)), Accounts: nonNil(set.Accounts),
		Conversations: make([]api.ChangedConversation, len(set.Conversations)),
		Messages:      make([]api.ChangedMessage, len(set.Messages)),
		Drafts:        nonNil(set.Drafts), Labels: nonNil(set.Labels), Intents: nonNil(set.Intents), Kinds: nonNil(set.Kinds)}
	for i, scope := range set.Unnamed {
		result.Unnamed[i] = api.ChangeScope(scope)
	}
	action := func(removed bool) api.ChangeAction {
		if removed {
			return api.ChangeActionRemove
		}
		return api.ChangeActionUpsert
	}
	for i, c := range set.Conversations {
		result.Conversations[i] = api.ChangedConversation{ThreadID: c.ThreadID, AccountID: optional(c.AccountID), Change: action(c.Removed)}
	}
	for i, m := range set.Messages {
		result.Messages[i] = api.ChangedMessage{MessageID: m.MessageID, AccountID: optional(m.AccountID),
			ThreadID: optional(m.ThreadID), Change: action(m.Removed)}
	}
	if set.Entries > 0 {
		oldest, newest := set.OldestCreated, set.NewestCreated
		result.OldestCreated, result.NewestCreated = &oldest, &newest
	}
	return result
}

// optional is value as an optional member: absent when empty.
func optional(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

// DebugSeedChanges (debugHooks only; writer only): seeds the change log for calls-changes.json.
func init() {
	registerBounds("debugSeedChanges", func(request api.Request, b *bounds) {
		s := request.DebugSeedChanges
		if s == nil {
			return
		}
		b.items("messages", len(s.Messages), 0, api.DebugSeedChangesMessagesMaxItems)
		for _, m := range s.Messages {
			b.text("messages[].id", m.ID, api.DebugSeedMessageIDMinLength, api.DebugSeedMessageIDMaxLength)
			b.text("messages[].accountID", m.AccountID, api.DebugSeedMessageAccountIDMinLength, api.DebugSeedMessageAccountIDMaxLength)
			b.optionalText("messages[].threadID", m.ThreadID, api.DebugSeedMessageThreadIDMinLength, api.DebugSeedMessageThreadIDMaxLength)
		}
		b.items("changes", len(s.Changes), 0, api.DebugSeedChangesChangesMaxItems)
		for _, c := range s.Changes {
			b.text("changes[].change", c.Change, api.DebugSeedChangeChangeMinLength, api.DebugSeedChangeChangeMaxLength)
			b.items("changes[].ids", len(c.Ids), 0, api.DebugSeedChangeIdsMaxItems)
			for _, id := range c.Ids {
				b.text("changes[].ids[]", id, api.DebugSeedChangeIdsItemMinLength, api.DebugSeedChangeIdsItemMaxLength)
			}
			b.optionalText("changes[].idPrefix", c.IDPrefix, api.DebugSeedChangeIDPrefixMinLength, api.DebugSeedChangeIDPrefixMaxLength)
			b.optionalNumber("changes[].idCount", c.IDCount, api.DebugSeedChangeIDCountMinimum, api.DebugSeedChangeIDCountMaximum)
			if c.Created != nil && *c.Created < api.DebugSeedChangeCreatedMinimum {
				b.problems = append(b.problems, fmt.Errorf("changes[].created %v is below %v", *c.Created, api.DebugSeedChangeCreatedMinimum))
			}
		}
	})
	registerSubmit(submitSpec{Kind: api.DebugSeedChangesKind, Has: func(r api.Request) bool { return r.DebugSeedChanges != nil },
		DebugOnly: true,
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			defer c.useStore()()
			if c.config.Role != api.CoreRoleWriter || c.sync.store == nil {
				return errorResponse(api.CoreErrorCodeForbidden, "DebugSeedChanges needs the writer core")
			}
			if ctx == nil {
				ctx = c.ctx
			}
			messages, changes, err := seedChanges(*request.DebugSeedChanges)
			if err != nil {
				return errorResponse(api.CoreErrorCodeInvalidRequest, err.Error())
			}
			last, err := c.sync.store.SeedChanges(ctx, messages, changes)
			if err != nil {
				return readFailure(ctx, err)
			}
			return okResponse(api.Result{DebugSeedChangesResult: &api.DebugSeedChangesResult{LastSeq: last}})
		},
	})
}

// seedChanges is a DebugSeedChanges request as the store's seeds: a change names ids or idCount generated ones.
func seedChanges(r api.DebugSeedChanges) ([]sqlite.SeedMessage, []sqlite.SeedChange, error) {
	messages := make([]sqlite.SeedMessage, len(r.Messages))
	for i, m := range r.Messages {
		messages[i] = sqlite.SeedMessage{ID: m.ID, AccountID: m.AccountID}
		if m.ThreadID != nil {
			messages[i].ThreadID = *m.ThreadID
		}
		if m.IsDeleted != nil {
			messages[i].Deleted = *m.IsDeleted
		}
	}
	changes := make([]sqlite.SeedChange, len(r.Changes))
	for i, c := range r.Changes {
		ids := c.Ids
		switch {
		case (c.IDPrefix == nil) != (c.IDCount == nil):
			return nil, nil, errors.New("a seeded change's idPrefix and idCount go together")
		case c.IDCount != nil && len(c.Ids) > 0:
			return nil, nil, errors.New("a seeded change names ids or idCount, not both")
		case c.IDCount != nil:
			ids = make([]string, *c.IDCount)
			for n := range ids {
				ids[n] = fmt.Sprintf("%s%d", *c.IDPrefix, n+1)
			}
		}
		changes[i] = sqlite.SeedChange{Kind: c.Change, IDs: ids, Created: float64(time.Now().UnixNano()) / 1e9}
		if c.Created != nil {
			changes[i].Created = *c.Created
		}
		if d := c.Detail; d != nil {
			changes[i].Detail = &store.ChangeDetail{Message: d.Message, From: d.From, To: d.To}
		}
	}
	return messages, changes, nil
}

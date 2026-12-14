package actions

import (
	"context"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/mailactionsv1"
)

// The availability reasons ActionCatalog gives.
const (
	// UnavailableNoTrashFolder: mail.trash on a Direct account whose synced folders have no \Trash folder (the router
	// refuses its delete: noTrashFolder).
	UnavailableNoTrashFolder = "no_trash_folder"
	// UnavailableNoJunkFolder: mail.spam on a Direct account whose synced folders have no Junk folder
	// (SpamDestination refuses it).
	UnavailableNoJunkFolder = "no_junk_folder"
)

// CatalogEntries is mail-actions-v1's catalogue on the wire, entry for entry and in its order.
func CatalogEntries() []api.ActionCatalogEntry {
	catalog := mailactionsv1.Catalog()
	out := make([]api.ActionCatalogEntry, 0, len(catalog))
	for _, entry := range catalog {
		wire := api.ActionCatalogEntry{ID: entry.ID, ToolName: entry.ToolName, Capability: api.ActionCapability(entry.Capability),
			Effect:         api.ActionCatalogEntryEffect(entry.Effect),
			Targets:        api.ActionCatalogEntryTargets{Kind: api.ActionCatalogEntryTargetsKind(entry.Targets.Kind), Max: entry.Targets.Max},
			Confirm:        api.ActionCatalogEntryConfirm(entry.Confirm),
			Undo:           api.ActionCatalogEntryUndo{Kind: api.ActionCatalogEntryUndoKind(entry.Undo.Kind), WindowSeconds: entry.Undo.WindowSeconds},
			ReadsUntrusted: entry.ReadsUntrusted}
		for _, qualifier := range entry.Qualifiers {
			wire.Qualifiers = append(wire.Qualifiers, api.ActionCatalogEntryQualifiersItem(qualifier))
		}
		out = append(out, wire)
	}
	return out
}

// CatalogStore is what ActionCatalog reads (*sqlite.DB, a reader's or the writer's).
type CatalogStore interface {
	AccountMailSourceOf(ctx context.Context, accountID string) (sqlite.AccountMailSource, error)
	HasSpecialUseFolder(ctx context.Context, accountID, use string) (bool, error)
	CachedMailboxes(ctx context.Context, accountID string) ([]sqlite.CachedMailbox, error)
}

// Catalog answers ActionCatalog: the catalogue, and each asked account's route and the actions it can't perform. It
// only reads, so a reader core answers it.
func Catalog(ctx context.Context, store CatalogStore, accountIDs []string) (api.ActionCatalogResult, error) {
	result := api.ActionCatalogResult{Entries: CatalogEntries(), Accounts: []api.ActionAccountAvailability{}}
	for _, account := range accountIDs {
		availability, err := availability(ctx, store, account)
		if err != nil {
			return api.ActionCatalogResult{}, err
		}
		result.Accounts = append(result.Accounts, availability)
	}
	return result, nil
}

func availability(ctx context.Context, store CatalogStore, account string) (api.ActionAccountAvailability, error) {
	out := api.ActionAccountAvailability{AccountID: account, Route: api.ActionAccountAvailabilityRouteDirect,
		Unavailable: []api.ActionAccountAvailabilityUnavailableItem{}}
	source, err := store.AccountMailSourceOf(ctx, account)
	if err != nil {
		return out, err
	}
	switch {
	case source.IsNodeMode():
		out.Route = api.ActionAccountAvailabilityRouteNode
		return out, nil
	case source.IsNodeBacked():
		out.Route = api.ActionAccountAvailabilityRouteFallback
		return out, nil
	}
	mailboxes, err := store.CachedMailboxes(ctx, account)
	if err != nil {
		return out, err
	}
	roles := device.RolesFrom(mailboxes)
	if !roles.Listed {
		return out, nil
	}
	hasTrash, err := store.HasSpecialUseFolder(ctx, account, `\Trash`)
	if err != nil {
		return out, err
	}
	if !hasTrash {
		out.Unavailable = append(out.Unavailable, api.ActionAccountAvailabilityUnavailableItem{ActionID: mailactionsv1.TrashKind,
			Reason: UnavailableNoTrashFolder})
	}
	if roles.Junk == "" {
		out.Unavailable = append(out.Unavailable, api.ActionAccountAvailabilityUnavailableItem{ActionID: mailactionsv1.SpamKind,
			Reason: UnavailableNoJunkFolder})
	}
	return out, nil
}

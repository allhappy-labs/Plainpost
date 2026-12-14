package ffi

import "github.com/allhappy-labs/plainpost/services/core/api"

// The sync-state requests' schema bounds (P5-r5).

func init() {
	registerBounds("syncPreferences", func(r api.Request, b *bounds) {
		if s := r.SyncPreferences; s != nil {
			b.atMost("accountID", s.AccountID, api.SyncPreferencesAccountIDMaxLength)
		}
	})
	registerBounds("syncStatus", func(r api.Request, b *bounds) {
		if s := r.SyncStatus; s != nil {
			stringsBounds(b, "accountIDs", s.AccountIDs, api.SyncStatusAccountIDsMaxItems,
				api.SyncStatusAccountIDsItemMaxLength)
		}
	})
}

package ffi

import "github.com/allhappy-labs/plainpost/services/core/api"

// The user-record requests' schema bounds (P6-u1). The kind and identifier patterns are checked by the handlers
// (wire.ValidRecordKind, wire.ValidRecordIdentifier).

func init() {
	registerBounds("userRecordChanges", func(r api.Request, b *bounds) {
		u := r.UserRecordChanges
		if u == nil {
			return
		}
		b.items("kinds", len(u.Kinds), 0, api.UserRecordChangesKindsMaxItems)
		for _, kind := range u.Kinds {
			b.text("kinds[]", kind, api.UserRecordChangesKindsItemMinLength, api.UserRecordChangesKindsItemMaxLength)
		}
		b.optionalNumber("limit", u.Limit, api.UserRecordChangesLimitMinimum, api.UserRecordChangesLimitMaximum)
	})
	registerBounds("ackUserRecords", func(r api.Request, b *bounds) {
		a := r.AckUserRecords
		if a == nil {
			return
		}
		b.items("acks", len(a.Acks), api.AckUserRecordsAcksMinItems, api.AckUserRecordsAcksMaxItems)
		for _, ack := range a.Acks {
			b.text("acks[].recordKind", ack.RecordKind, api.UserRecordAckRecordKindMinLength, api.UserRecordAckRecordKindMaxLength)
			b.number("acks[].through", ack.Through, api.UserRecordAckThroughMinimum, 1<<62)
			b.items("acks[].retainedOperationIDs", len(ack.RetainedOperationIDs), 0, api.UserRecordAckRetainedOperationIDsMaxItems)
			for _, id := range ack.RetainedOperationIDs {
				b.text("acks[].retainedOperationIDs[]", id, 1, 128)
			}
		}
	})
	registerBounds("putUserRecord", func(r api.Request, b *bounds) {
		p := r.PutUserRecord
		if p == nil {
			return
		}
		b.text("recordKind", p.RecordKind, api.PutUserRecordRecordKindMinLength, api.PutUserRecordRecordKindMaxLength)
		b.text("recordID", p.RecordID, api.PutUserRecordRecordIDMinLength, api.PutUserRecordRecordIDMaxLength)
		b.text("operationID", p.OperationID, api.PutUserRecordOperationIDMinLength, api.PutUserRecordOperationIDMaxLength)
		b.text("payloadJSON", p.PayloadJSON, api.PutUserRecordPayloadJSONMinLength, api.PutUserRecordPayloadJSONMaxLength)
		b.optionalText("accountID", p.AccountID, api.PutUserRecordAccountIDMinLength, api.PutUserRecordAccountIDMaxLength)
	})
	registerBounds("deleteUserRecord", func(r api.Request, b *bounds) {
		d := r.DeleteUserRecord
		if d == nil {
			return
		}
		b.text("recordKind", d.RecordKind, api.DeleteUserRecordRecordKindMinLength, api.DeleteUserRecordRecordKindMaxLength)
		b.text("recordID", d.RecordID, api.DeleteUserRecordRecordIDMinLength, api.DeleteUserRecordRecordIDMaxLength)
		b.text("operationID", d.OperationID, api.DeleteUserRecordOperationIDMinLength, api.DeleteUserRecordOperationIDMaxLength)
		b.optionalText("accountID", d.AccountID, api.DeleteUserRecordAccountIDMinLength, api.DeleteUserRecordAccountIDMaxLength)
	})
	registerBounds("setUserRecordKinds", func(r api.Request, b *bounds) {
		s := r.SetUserRecordKinds
		if s == nil {
			return
		}
		b.items("kinds", len(s.Kinds), api.SetUserRecordKindsKindsMinItems, api.SetUserRecordKindsKindsMaxItems)
		for _, k := range s.Kinds {
			b.text("kinds[].recordKind", k.RecordKind, api.UserRecordKindSettingRecordKindMinLength, api.UserRecordKindSettingRecordKindMaxLength)
		}
	})
	registerBounds("importUserRecordSyncState", func(r api.Request, b *bounds) {
		s := r.ImportUserRecordSyncState
		if s == nil {
			return
		}
		if s.LastNodeID != nil {
			b.text("lastNodeID", *s.LastNodeID, api.ImportUserRecordSyncStateLastNodeIDMinLength, api.ImportUserRecordSyncStateLastNodeIDMaxLength)
		}
		b.items("nodes", len(s.Nodes), 0, api.ImportUserRecordSyncStateNodesMaxItems)
		for _, n := range s.Nodes {
			b.text("nodes[].nodeID", n.NodeID, api.UserRecordSyncNodeStateNodeIDMinLength, api.UserRecordSyncNodeStateNodeIDMaxLength)
			b.number("nodes[].cursor", n.Cursor, api.UserRecordSyncNodeStateCursorMinimum, 1<<62)
			b.items("nodes[].uploaded", len(n.Uploaded), 0, api.UserRecordSyncNodeStateUploadedMaxItems)
			for _, kind := range n.Uploaded {
				b.text("nodes[].uploaded[]", kind, api.UserRecordSyncNodeStateUploadedItemMinLength, api.UserRecordSyncNodeStateUploadedItemMaxLength)
			}
			b.items("nodes[].inactive", len(n.Inactive), 0, api.UserRecordSyncNodeStateInactiveMaxItems)
			for _, kind := range n.Inactive {
				b.text("nodes[].inactive[]", kind, api.UserRecordSyncNodeStateInactiveItemMinLength, api.UserRecordSyncNodeStateInactiveItemMaxLength)
			}
		}
	})
	registerBounds("userRecordSync", func(r api.Request, b *bounds) {
		if s := r.UserRecordSync; s != nil {
			b.text("nodeAccountID", s.NodeAccountID, api.UserRecordSyncNodeAccountIDMinLength, api.UserRecordSyncNodeAccountIDMaxLength)
		}
	})
}

package ffi

import (
	"context"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The UserRecordChanges read (P6-u1; phase 6 plan, decision 14): the host kinds' inbox, what Swift's consumers must
// hear in order (pulled records, resets, first-upload requests, acknowledgements). Call or submit, reader or writer,
// never network; AckUserRecords (submit_userrecords.go) removes what the host handled.

const userRecordChangesDefaultLimit = 200

func init() {
	registerRead(readSpec{
		Kind: api.UserRecordChangesKind,
		Has:  func(r api.Request) bool { return r.UserRecordChanges != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			limit := userRecordChangesDefaultLimit
			if r.UserRecordChanges.Limit != nil {
				limit = int(*r.UserRecordChanges.Limit)
			}
			entries, more, err := db.HostUserRecordEntries(ctx, r.UserRecordChanges.Kinds, limit)
			if err != nil {
				return api.Result{}, err
			}
			out := &api.UserRecordChangesResult{Entries: make([]api.UserRecordEntry, len(entries)), More: more}
			for i, e := range entries {
				out.Entries[i] = apiUserRecordEntry(e)
			}
			return api.Result{UserRecordChangesResult: out}, nil
		},
	})
}

func apiUserRecordEntry(e sqlite.HostUserRecordEntry) api.UserRecordEntry {
	out := api.UserRecordEntry{Seq: e.Seq, RecordKind: e.Kind, Entry: api.UserRecordEntryEntry(e.Entry)}
	switch e.Entry {
	case sqlite.UserRecordEntryRecord:
		id, revision, deleted := e.RecordID, e.Revision, e.Deleted
		out.RecordID, out.Revision, out.Deleted = &id, &revision, &deleted
		if !deleted {
			// Records are JSON by contract; bytes that aren't UTF-8 have them replaced (no consumer reads such a record).
			payload := strings.ToValidUTF8(string(e.Payload), "�")
			out.PayloadJSON = &payload
		}
	case sqlite.UserRecordEntryAcknowledged:
		out.OperationIDs = nonNil(e.OperationIDs)
	}
	if e.NodeID != "" {
		node := e.NodeID
		out.NodeID = &node
	}
	return out
}

package ffi

import (
	"context"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The Jobs read (P6-j): the local job runner's jobs, by due time then ID, on the read connections of a reader or a
// writer (the Mac app reads what the service's runner did).

func init() {
	registerRead(readSpec{
		Kind:        api.JobsKind,
		Uncancelled: always,
		Has:         func(r api.Request) bool { return r.Jobs != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			j := r.Jobs
			filter := sqlite.JobFilter{AccountID: deref(j.AccountID)}
			for _, state := range j.States {
				filter.States = append(filter.States, string(state))
			}
			if j.Limit != nil {
				filter.Limit = int(*j.Limit)
			}
			rows, err := db.Jobs(ctx, filter)
			if err != nil {
				return api.Result{}, err
			}
			out := make([]api.CoreJob, len(rows))
			for i, row := range rows {
				out[i] = coreJob(row)
			}
			return api.Result{JobsResult: &api.JobsResult{Jobs: out}}, nil
		},
	})
}

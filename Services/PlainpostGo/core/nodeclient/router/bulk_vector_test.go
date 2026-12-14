package router_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// router-v1's bulk intent ops (#46; bulk_intent.go), read through TestVectorRouter:
//
//	performBulk {ref, intent, messages, folder?, undoWindowSeconds?} -> {job: <ref>, outcomes: {<message>: outcome}} or
//	  {error} (notBulk: the per-message path takes it). Each message's row is the intent <ref>/<message>; with
//	  undoWindowSeconds (0 included) the batch makes one undo entry named <ref>.
//	nodeRunBulkJobs {failed?, skipped?} -> {ran} (the scripted Node runs its scheduled bulk_mail jobs: each message
//	  done unless failed or skipped names it, by ref)
//	bulkJobs -> {jobs: [{job, state, rows}]} (the core's bulk jobs, oldest first; rows: how many rows each holds)
var bulkOps = map[string][]string{
	"performBulk": {"ref", "intent", "messages", "folder", "undoWindowSeconds"}, "nodeRunBulkJobs": {"failed", "skipped"}, "bulkJobs": {},
}

type bulkStepArgs struct {
	Ref      string   `json:"ref"`
	Intent   string   `json:"intent"`
	Messages []string `json:"messages"`
	Folder   *string  `json:"folder"`
	Window   *int64   `json:"undoWindowSeconds"`
	Failed   []string `json:"failed"`
	Skipped  []string `json:"skipped"`
}

func (w *world) bulkStep(op string, raw json.RawMessage) (any, error) {
	var s bulkStepArgs
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	switch op {
	case "performBulk":
		ids := make([]string, 0, len(s.Messages))
		refOf := map[string]string{}
		for _, ref := range s.Messages {
			id, err := w.message(ref)
			if err != nil {
				return nil, err
			}
			ids = append(ids, id)
			refOf[id] = ref
		}
		account, err := w.db.AccountOfMessage(w.ctx, ids[0])
		if err != nil {
			return nil, err
		}
		options := router.IntentOptions{}
		if s.Window != nil {
			options.UndoWindow, options.Undo = time.Duration(*s.Window)*time.Second, true
		}
		bulk, err := w.router.PerformBulkIntent(w.ctx, router.BulkIntent{Account: account, Kind: sqlite.MailIntentKind(s.Intent), MessageIDs: ids,
			Folder: s.Folder, JobID: "bk-" + s.Ref, Options: options})
		if err != nil {
			return errorJSON(err), nil
		}
		outcomes := map[string]any{}
		for _, id := range ids {
			d := bulk.Dispatches[id]
			w.remember(s.Ref+"/"+refOf[id], d.OperationID)
			outcomes[refOf[id]] = string(d.Outcome)
		}
		if bulk.UndoEntryID != "" {
			w.mu.Lock()
			w.undo[s.Ref] = bulk.UndoEntryID
			w.mu.Unlock()
		}
		return map[string]any{"job": s.Ref, "outcomes": outcomes}, nil
	case "nodeRunBulkJobs":
		failed, skipped := map[string]bool{}, map[string]bool{}
		for _, ref := range s.Failed {
			failed["node-"+ref] = true
		}
		for _, ref := range s.Skipped {
			skipped["node-"+ref] = true
		}
		return map[string]any{"ran": w.node.RunBulkJobs(failed, skipped)}, nil
	case "bulkJobs":
		jobs := []any{}
		for _, account := range w.accounts {
			listed, err := w.db.BulkMailJobs(w.ctx, account, sqlite.BulkJobPending, sqlite.BulkJobDispatching, sqlite.BulkJobSubmitted,
				sqlite.BulkJobDone, sqlite.BulkJobFailed, sqlite.BulkJobCancelled, sqlite.BulkJobDissolved)
			if err != nil {
				return nil, err
			}
			for _, job := range listed {
				members, err := w.db.BulkMailJobMembers(w.ctx, job.JobID)
				if err != nil {
					return nil, err
				}
				name := strings.TrimPrefix(job.JobID, "bk-")
				if _, made := w.undo[name]; !made && !w.bulkRef(name) {
					// A job the router made itself (an Undo's inverse): named by its kind.
					name = "inverse:" + string(job.Kind)
				}
				jobs = append(jobs, map[string]any{"job": name, "state": string(job.State), "rows": len(members)})
			}
		}
		return map[string]any{"jobs": jobs}, nil
	}
	return nil, fmt.Errorf("unknown bulk op %q", op)
}

// bulkRef: a performBulk named ref (its rows are <ref>/<message>).
func (w *world) bulkRef(ref string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	for name := range w.intents {
		if strings.HasPrefix(name, ref+"/") {
			return true
		}
	}
	return false
}

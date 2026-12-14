package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// The routed scheduling's store (core-account-registry design §3, CR-7): the Node feature lists FeatureAvailability
// and the scheduling router read, and a device job's new due time (UpdateScheduledMail).
//
// A Node's features live in core_store_meta under a client key per Node: the writer stores them whenever it reads
// the Node's capabilities (the mirror's pass reads them), and every core reads them, the Mac app's reader included.
// They are a cache: a schema bump or a reset drops them, and the next capability read writes them again; until then
// FeatureAvailability answers connecting. No schema change: the meta table is a key-value store for such values.

const nodeFeaturesMetaPrefix = clientMetaPrefix + "node-features."

func nodeFeaturesKey(nodeID string) string { return nodeFeaturesMetaPrefix + strings.ToLower(nodeID) }

// NodeFeatures is the feature list the core last read from nodeID's capabilities (sorted); ok is false when it has
// read none.
func (d *DB) NodeFeatures(ctx context.Context, nodeID string) (features []string, ok bool, err error) {
	if nodeID == "" {
		return nil, false, nil
	}
	raw, ok, err := d.ClientMetaValue(ctx, nodeFeaturesKey(nodeID))
	if err != nil || !ok {
		return nil, false, err
	}
	if err := json.Unmarshal([]byte(raw), &features); err != nil {
		// A value this build can't read is as good as none: the next capability read replaces it.
		return nil, false, nil
	}
	if features == nil {
		features = []string{}
	}
	return features, true, nil
}

// SetNodeFeatures stores nodeID's feature list (sorted, without duplicates); changed is false when it was stored
// already.
func (d *DB) SetNodeFeatures(ctx context.Context, nodeID string, features []string) (changed bool, err error) {
	if nodeID == "" {
		return false, fmt.Errorf("core store: node features need a node ID")
	}
	list := slices.Clone(features)
	slices.Sort(list)
	list = slices.Compact(list)
	if list == nil {
		list = []string{}
	}
	if have, ok, err := d.NodeFeatures(ctx, nodeID); err == nil && ok && slices.Equal(have, list) {
		return false, nil
	}
	raw, err := json.Marshal(list)
	if err != nil {
		return false, err
	}
	return true, d.SetClientMetaValue(ctx, nodeFeaturesKey(nodeID), string(raw))
}

// RescheduleJob moves accountID's job id to due (its run time too) while it is scheduled, as the Node changes only a
// job its worker hasn't claimed (schedule.JobChangeable). A job waiting to retry after an attempt that failed before
// the server took it is scheduled too (#110, as an edit takes it, #106): the new time replaces its backoff (run_at is
// due) and its attempt count stays, so a send that keeps failing still fails after the runner's MaxAttempts; the
// earlier attempt's reservation of the same content stays. A directSendLater whose pinned content's intent is past
// reserved may have gone out (heldSendIntent) and is not moved. changed is false when the job is past that point;
// job is the row as it is then. No such job of the account is ErrJobNotFound. The caller checks the new time first
// (the runner's Reschedule). A parked follow-up (FollowUpPayload.Due) moved this way is a pending reminder again: its
// due mark goes (Remind Again, #96).
func (d *DB) RescheduleJob(ctx context.Context, id, accountID string, due time.Time) (job Job, changed bool, err error) {
	err = d.Update(ctx, func(tx *sql.Tx) error {
		stored, found, err := loadJob(ctx, tx, id)
		switch {
		case err != nil:
			return err
		case !found || stored.AccountID != accountID:
			return ErrJobNotFound
		case stored.State != JobScheduled:
			job = stored
			return nil
		}
		if stored.Kind == JobKindDirectSendLater && stored.Attempts > 0 {
			var p UndoSendPayload
			if err := json.Unmarshal(stored.Payload, &p); err != nil {
				return err
			}
			intent, err := heldSendIntent(ctx, tx, p)
			if err != nil {
				return err
			}
			if intent != "" && intent != SendReserved {
				job = stored
				return nil
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE core_jobs SET due_at = ?, run_at = ? WHERE id = ? AND state = 'scheduled'`,
			TimeSeconds(due), TimeSeconds(due), id); err != nil {
			return err
		}
		if stored.Kind == JobKindDirectFollowUp {
			if p, err := DecodeFollowUpPayload(stored.Payload); err == nil && p.Due {
				p.Due = false
				raw, err := json.Marshal(p)
				if err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `UPDATE core_jobs SET payload_json = ? WHERE id = ?`, string(raw), id); err != nil {
					return err
				}
			}
		}
		job, _, err = loadJob(ctx, tx, id)
		changed = true
		return err
	})
	return job, changed, err
}

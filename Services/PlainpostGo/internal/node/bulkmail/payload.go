// Package bulkmail runs a device's large mail change on the Sync Node: Get Me To Zero's sweep
// (settings, not IDs) and a large multi-select's Done, Trash, Move or Spam. The device schedules
// one bulk_mail job, due now, and moves on; the handler queues one Node action per message,
// waits for them, and finishes once a provider sync shows the moves (spec 2026-11-03).
package bulkmail

import (
	"bytes"
	"encoding/json"
	"errors"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	policy "github.com/allhappy-labs/plainpost/services/core/policy/schedule"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
)

const (
	// Kind is the scheduler job kind.
	Kind = scheduler.KindBulkMail
	// ActionSource is the ingest action source of every move a job queues; the source ref is
	// the job ID. The ingest bulk worker claims these moves alone and batches them.
	ActionSource = ingest.BulkMailSource

	// The payload's actions are the core's (core/policy/schedule).
	ActionArchive = policy.BulkActionArchive
	ActionDelete  = policy.BulkActionDelete
	ActionMove    = policy.BulkActionMove
	// Mark read and mark unread (#46) queue a read-state change per message instead of a move:
	// no sweep, no destination.
	ActionMarkRead   = policy.BulkActionMarkRead
	ActionMarkUnread = policy.BulkActionMarkUnread

	// MaxMessages bounds the IDs one payload names (and the outcomes one job read lists).
	MaxMessages = policy.BulkMaxMessages
)

var errInvalidPayload = errors.New("bulk mail payload is invalid")

// Sweep is Get Me To Zero's selection: the Inbox conversations whose newest Inbox message
// arrived before Cutoff, without those with unread mail (KeepUnread) or a starred message
// (KeepStarred).
type Sweep struct {
	Cutoff      time.Time
	KeepUnread  bool
	KeepStarred bool
}

// Payload is a bulk_mail job's client-signed payload: an action and exactly one target.
type Payload struct {
	Action          string
	DestinationPath string // move only: a mailbox path the Node published
	Sweep           *Sweep // archive only
	MessageIDs      []string
}

type sweepWire struct {
	Cutoff      *string `json:"cutoff"`
	KeepUnread  *bool   `json:"keep_unread"`
	KeepStarred *bool   `json:"keep_starred"`
}

type payloadWire struct {
	Action          string     `json:"action"`
	DestinationPath *string    `json:"destination_path"`
	Sweep           *sweepWire `json:"sweep"`
	MessageIDs      *[]string  `json:"message_ids"`
}

// ParsePayload reads and validates a payload: a known action, a destination exactly for a
// move, and exactly one target (a sweep only with archive; 1…MaxMessages unique, valid message IDs).
func ParsePayload(raw []byte) (Payload, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var wire payloadWire
	if err := decoder.Decode(&wire); err != nil || decoder.More() {
		return Payload{}, errInvalidPayload
	}
	payload := Payload{Action: wire.Action}
	switch wire.Action {
	case ActionArchive, ActionDelete, ActionMarkRead, ActionMarkUnread:
		if wire.DestinationPath != nil {
			return Payload{}, errInvalidPayload
		}
	case ActionMove:
		if wire.DestinationPath == nil || *wire.DestinationPath == "" || len(*wire.DestinationPath) > 512 {
			return Payload{}, errInvalidPayload
		}
		payload.DestinationPath = *wire.DestinationPath
	default:
		return Payload{}, errInvalidPayload
	}
	if (wire.Sweep == nil) == (wire.MessageIDs == nil) {
		return Payload{}, errInvalidPayload
	}
	if wire.Sweep != nil {
		sweep := wire.Sweep
		if wire.Action != ActionArchive || sweep.Cutoff == nil || sweep.KeepUnread == nil || sweep.KeepStarred == nil {
			return Payload{}, errInvalidPayload
		}
		cutoff, err := time.Parse(time.RFC3339, *sweep.Cutoff)
		if err != nil || cutoff.UTC().Format(time.RFC3339) != *sweep.Cutoff {
			return Payload{}, errInvalidPayload
		}
		payload.Sweep = &Sweep{Cutoff: cutoff.UTC(), KeepUnread: *sweep.KeepUnread, KeepStarred: *sweep.KeepStarred}
		return payload, nil
	}
	ids := *wire.MessageIDs
	if len(ids) == 0 || len(ids) > MaxMessages {
		return Payload{}, errInvalidPayload
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" || mail.MessageID(id).Validate() != nil || seen[id] {
			return Payload{}, errInvalidPayload
		}
		seen[id] = true
	}
	payload.MessageIDs = append([]string(nil), ids...)
	return payload, nil
}

package nodeclient

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// Kind is a client failure: the Swift NodeCalendarError's cases (NodeCalendarModels.swift), plus invalidRequest for
// a request the client refuses to send.
type Kind string

const (
	// Unsupported: the capability probe answered 404 or 501, the Node needs an update.
	Unsupported Kind = "unsupported"
	// Conflict: a 409 without a refining code.
	Conflict Kind = "conflict"
	// Unavailable: nothing usable came back (a 5xx on a read, the Node unreachable, the lane refused).
	Unavailable Kind = "unavailable"
	// Unauthorized: 401/403, or the Node rejected the session's signature.
	Unauthorized Kind = "unauthorized"
	// InvalidResponse: an answer the codec or the client's checks refuse.
	InvalidResponse Kind = "invalidResponse"
	// DeliveryUncertain: the request may have reached the Node and its answer was lost (or a command's 5xx).
	DeliveryUncertain Kind = "deliveryUncertain"
	// UnknownOperation: the Node says the account never admitted an operation.
	UnknownOperation Kind = "unknownOperation"
	// TargetCalendarRequired: a response must name its destination calendar (409 target_calendar_required).
	TargetCalendarRequired Kind = "targetCalendarRequired"
	// SnapshotChanged: a window's events changed between pages (409 snapshot_changed).
	SnapshotChanged Kind = "snapshotChanged"
	// CalendarIndexPending: a calendar is still on its first sync; nothing was admitted (409 calendar_index_pending).
	CalendarIndexPending Kind = "calendarIndexPending"
	// InvalidRequest: the client refused to send the request (core-only; Swift threw invalidResponse).
	InvalidRequest Kind = "invalidRequest"
)

// Problem is a Node calendar failure.
type Problem struct {
	Kind    Kind
	Message string
	// Err is the cause, when one is known.
	Err error
}

func (p *Problem) Error() string {
	if p.Message != "" {
		return "node calendar: " + string(p.Kind) + ": " + p.Message
	}
	return "node calendar: " + string(p.Kind)
}

func (p *Problem) Unwrap() error { return p.Err }

func problem(kind Kind, format string, args ...any) *Problem {
	return &Problem{Kind: kind, Message: fmt.Sprintf(format, args...)}
}

// KindOf is err's Kind; "" when it isn't a *Problem.
func KindOf(err error) Kind {
	var p *Problem
	if errors.As(err, &p) {
		return p.Kind
	}
	return ""
}

// Category is node-calendar-v1's problem category for a kind, and Code its bounded refinement ("" for none), as the
// core API's calendar_failed carries them.
func (k Kind) Category() string {
	switch k {
	case Conflict, TargetCalendarRequired, SnapshotChanged, CalendarIndexPending:
		return "conflict"
	case Unauthorized:
		return "unauthorized"
	case UnknownOperation:
		return "not_found"
	case InvalidRequest:
		return "invalid_request"
	}
	return "unavailable"
}

// Code is the problem code a kind refines its category with.
func (k Kind) Code() string {
	switch k {
	case TargetCalendarRequired:
		return "target_calendar_required"
	case SnapshotChanged:
		return "snapshot_changed"
	case CalendarIndexPending:
		return "calendar_index_pending"
	}
	return ""
}

// statusProblem maps a native status before any result decoding (Swift NodeCalendarCodec.validateStatus): 2xx is
// nil; a capability probe's 404/501 is unsupported; 401/403 unauthorized; a 409 is a conflict, refined by a bounded
// problem code; a 5xx unavailable; anything else an invalid response.
func statusProblem(status int, body []byte, capability bool) error {
	switch {
	case status >= 200 && status <= 299:
		return nil
	case capability && (status == 404 || status == 501):
		return problem(Unsupported, "the Node answered %d to the capability probe: it needs an update", status)
	case status == 401 || status == 403:
		return problem(Unauthorized, "the Node answered %d", status)
	case status == 409:
		var refined struct {
			Code string `json:"code"`
		}
		if json.NewDecoder(bytes.NewReader(body)).Decode(&refined) == nil {
			switch refined.Code {
			case "target_calendar_required":
				return problem(TargetCalendarRequired, "the response must name its destination calendar")
			case "snapshot_changed":
				return problem(SnapshotChanged, "the window changed between pages")
			case "calendar_index_pending":
				return problem(CalendarIndexPending, "a calendar is still on its first sync")
			}
		}
		return problem(Conflict, "the Node answered 409")
	case status >= 500 && status <= 599:
		return problem(Unavailable, "the Node answered %d", status)
	}
	return problem(InvalidResponse, "the Node answered %d", status)
}

package userrecords

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire/mailmode"
)

// Transport is the Node's user-record routes (NodeUserRecordTransport). Scope "" and zero options are the member
// records, last arrival wins: today's requests, which every Node takes. A scope or an expected revision goes only to a
// Node that lists wire.FeatureUserRecordsCAS; a write whose expected revision isn't the record's answers a
// *RevisionConflictError.
type Transport interface {
	Changes(ctx context.Context, scope string, since uint64, limit int) (wire.UserRecordChanges, error)
	Put(ctx context.Context, kind, recordID, operationID string, payload []byte, options wire.UserRecordWriteOptions) (wire.UserRecordResult, error)
	Delete(ctx context.Context, kind, recordID, operationID string, options wire.UserRecordWriteOptions) (wire.UserRecordResult, error)
}

// The answers the sync acts on (NodeSyncClientError's cases it catches).
var (
	// ErrUnsupported: the Node answered 404 (notFound): it predates user records.
	ErrUnsupported = errors.New("userrecords: the Node has no user records")
	// ErrStaleCursor: a cursor the Node doesn't know (problem stale_cursor); start over from 0.
	ErrStaleCursor = errors.New("userrecords: stale cursor")
	// ErrRefused: the Node will never take this change as sent (problem invalid_request, or a conflict without a
	// reason).
	ErrRefused = errors.New("userrecords: refused")
	// ErrRevisionConflict: a write's expected revision wasn't the record's (409 user-record-conflict). The error is a
	// *RevisionConflictError carrying the record as the Node holds it.
	ErrRevisionConflict = errors.New("userrecords: revision conflict")
)

// RevisionConflictError is the Node's conflict answer: Current is the record it holds (a tombstone included), nil
// when it holds none. errors.Is(err, ErrRevisionConflict) matches it.
type RevisionConflictError struct {
	Current *wire.UserRecord
}

func (e *RevisionConflictError) Error() string {
	if e.Current == nil {
		return "userrecords: revision conflict: the Node holds no such record"
	}
	return fmt.Sprintf("userrecords: revision conflict: the Node holds revision %d", e.Current.Revision)
}

func (e *RevisionConflictError) Is(target error) bool { return target == ErrRevisionConflict }

// refused reports whether a push error drops the change: the Node refused it, or it can never be written or read
// (NodeSyncError.invalidValue: a payload over 64 KiB, an answer that doesn't read).
func refused(err error) bool { return errors.Is(err, ErrRefused) || errors.Is(err, wire.ErrInvalid) }

// SessionTransport sends the routes on a signed session (NodeSyncClient's userRecordChanges, putUserRecord and
// deleteUserRecord over the lane).
type SessionTransport struct {
	Session nodeclient.Session
}

func (t SessionTransport) Changes(ctx context.Context, scope string, since uint64, limit int) (wire.UserRecordChanges, error) {
	body, err := wire.EncodeUserRecordChangesRequest(scope, since, limit)
	if err != nil {
		return wire.UserRecordChanges{}, err
	}
	answer, err := t.send(ctx, http.MethodPost, wire.UserRecordChangesPath, body)
	if err != nil {
		return wire.UserRecordChanges{}, err
	}
	return wire.ReadUserRecordChanges(answer)
}

func (t SessionTransport) Put(ctx context.Context, kind, recordID, operationID string, payload []byte, options wire.UserRecordWriteOptions) (wire.UserRecordResult, error) {
	body, err := wire.EncodeUserRecordPutRequest(operationID, payload, options)
	if err != nil {
		return wire.UserRecordResult{}, err
	}
	return t.write(ctx, http.MethodPut, kind, recordID, body)
}

func (t SessionTransport) Delete(ctx context.Context, kind, recordID, operationID string, options wire.UserRecordWriteOptions) (wire.UserRecordResult, error) {
	body, err := wire.EncodeUserRecordDeleteRequest(operationID, options)
	if err != nil {
		return wire.UserRecordResult{}, err
	}
	return t.write(ctx, http.MethodDelete, kind, recordID, body)
}

func (t SessionTransport) write(ctx context.Context, method, kind, recordID string, body []byte) (wire.UserRecordResult, error) {
	path, err := wire.UserRecordPath(kind, recordID)
	if err != nil {
		return wire.UserRecordResult{}, err
	}
	answer, err := t.send(ctx, method, path, body)
	if err != nil {
		return wire.UserRecordResult{}, err
	}
	return wire.ReadUserRecordResult(answer)
}

func (t SessionTransport) send(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	response, err := t.Session.Send(ctx, nodeclient.Request{Method: method, Path: path, Body: body})
	if err != nil {
		return nil, err
	}
	if response.Status >= 200 && response.Status <= 299 {
		return response.Body, nil
	}
	return nil, classify(response.Status, response.Body)
}

// classify is NodeSyncClient.map for the cases the sync tells apart: 404 is notFound whatever the body; a 409
// user-record-conflict is a revision conflict; a problem says stale_cursor, invalid_request or conflict (without a
// reason: a conflict that names one is not a refusal); anything else fails the pass.
func classify(status int, body []byte) error {
	if status == http.StatusNotFound {
		return ErrUnsupported
	}
	if status == http.StatusConflict {
		if conflict, err := wire.ReadUserRecordConflict(body); err == nil {
			return &RevisionConflictError{Current: conflict.Current}
		}
	}
	problem, err := mailmode.ReadProblemV1(body)
	if err != nil {
		if status == http.StatusConflict {
			return ErrRefused
		}
		return fmt.Errorf("userrecords: the Node answered %d", status)
	}
	switch problem.Category {
	case mailmode.ProblemStaleCursor:
		return ErrStaleCursor
	case mailmode.ProblemInvalidRequest:
		return ErrRefused
	case mailmode.ProblemConflict:
		if problem.Reason == "" {
			return ErrRefused
		}
	case mailmode.ProblemUnknown:
		// A category a newer Node added: its status code still says what kind of failure it is.
		if status == http.StatusConflict {
			return ErrRefused
		}
	}
	return fmt.Errorf("userrecords: the Node answered %d %s", status, problem.Category)
}

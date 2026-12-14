package postgres

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
)

// TestClientSequenceRepositoryMiddlewareDisposition keeps database ambiguity
// distinct from a deterministic replay verdict at the production boundary.
func TestClientSequenceRepositoryMiddlewareDisposition(t *testing.T) {
	principal := liveSequencePrincipal(t, 7, "00000000-0000-4000-8000-000000000101", "00000000-0000-4000-8000-000000000102", "00000000-0000-4000-8000-000000000103")
	digest := sha256.Sum256([]byte("canonical request"))
	execFailure := errors.New("private network error")
	queryFailure := errors.New("private read error")
	lostResult := errors.New("commit completed but private result was lost")
	serialization := &pgconn.PgError{Code: "40001", Message: "private serialization detail"}

	for _, test := range []struct {
		name          string
		newStore      func() *scriptedSequenceStore
		context       context.Context
		wantStatus    int
		wantType      string
		wantError     error
		unavailable   bool
		wantCommitted bool
		wantLast      string
	}{
		{
			name: "exec error is unavailable",
			newStore: func() *scriptedSequenceStore {
				return &scriptedSequenceStore{exec: []sequenceExec{{err: execFailure}}}
			},
			context:     context.Background(),
			wantStatus:  http.StatusServiceUnavailable,
			wantType:    "node-sequence-unavailable",
			wantError:   execFailure,
			unavailable: true,
		},
		{
			name: "serialization is unavailable",
			newStore: func() *scriptedSequenceStore {
				return &scriptedSequenceStore{exec: []sequenceExec{{err: serialization}}}
			},
			context:     context.Background(),
			wantStatus:  http.StatusServiceUnavailable,
			wantType:    "node-sequence-unavailable",
			wantError:   serialization,
			unavailable: true,
		},
		{
			name: "canceled context is unavailable",
			newStore: func() *scriptedSequenceStore {
				return &scriptedSequenceStore{exec: []sequenceExec{{err: context.Canceled}}}
			},
			context:     canceledContext(),
			wantStatus:  http.StatusServiceUnavailable,
			wantType:    "node-sequence-unavailable",
			wantError:   context.Canceled,
			unavailable: true,
		},
		{
			name: "query result error is unavailable",
			newStore: func() *scriptedSequenceStore {
				return &scriptedSequenceStore{exec: []sequenceExec{{tag: pgconn.NewCommandTag("INSERT 0 0")}}, row: scriptedRow{err: queryFailure}}
			},
			context:     context.Background(),
			wantStatus:  http.StatusServiceUnavailable,
			wantType:    "node-sequence-unavailable",
			wantError:   queryFailure,
			unavailable: true,
		},
		{
			name: "committed result loss is unavailable",
			newStore: func() *scriptedSequenceStore {
				return &scriptedSequenceStore{exec: []sequenceExec{{committed: true, err: lostResult}}}
			},
			context:       context.Background(),
			wantStatus:    http.StatusServiceUnavailable,
			wantType:      "node-sequence-unavailable",
			wantError:     lostResult,
			unavailable:   true,
			wantCommitted: true,
		},
		{
			name: "deterministic mismatch is rejected",
			newStore: func() *scriptedSequenceStore {
				return &scriptedSequenceStore{exec: []sequenceExec{{tag: pgconn.NewCommandTag("INSERT 0 0")}}, row: scriptedRow{sequence: 1, digest: sha256.Sum256([]byte("different request"))}}
			},
			context:    context.Background(),
			wantStatus: http.StatusConflict,
			wantType:   "node-sequence-rejected",
			wantError:  sessionauth.ErrSequenceRejected,
			wantLast:   "1",
		},
		{
			name: "a sequence below the last is rejected naming the last",
			newStore: func() *scriptedSequenceStore {
				return &scriptedSequenceStore{exec: []sequenceExec{{tag: pgconn.NewCommandTag("INSERT 0 0")}}, row: scriptedRow{sequence: 152, digest: sha256.Sum256([]byte("request 152"))}}
			},
			context:    context.Background(),
			wantStatus: http.StatusConflict,
			wantType:   "node-sequence-rejected",
			wantError:  sessionauth.ErrSequenceRejected,
			wantLast:   "152",
		},
		{
			name: "exact duplicate is consumed",
			newStore: func() *scriptedSequenceStore {
				return &scriptedSequenceStore{exec: []sequenceExec{{tag: pgconn.NewCommandTag("INSERT 0 0")}}, row: scriptedRow{sequence: 1, digest: digest}}
			},
			context:    context.Background(),
			wantStatus: http.StatusConflict,
			wantType:   "node-sequence-consumed",
			wantError:  sessionauth.ErrSequenceAlreadyConsumed,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := test.newStore()
			repository := &Repository{sequenceStore: store}
			err := repository.Consume(test.context, principal, 1, digest)
			if !errors.Is(err, test.wantError) {
				t.Fatalf("Consume() error = %v, want errors.Is(_, %v)", err, test.wantError)
			}
			if errors.Is(err, sessionauth.ErrSequenceUnavailable) != test.unavailable {
				t.Fatalf("Consume() unavailable classification = %v, want %t", err, test.unavailable)
			}
			if errors.Is(err, sessionauth.ErrSequenceRejected) != (test.wantError == sessionauth.ErrSequenceRejected) {
				t.Fatalf("Consume() deterministic rejection classification = %v", err)
			}
			if store.committed != test.wantCommitted {
				t.Fatalf("store committed=%t, want %t", store.committed, test.wantCommitted)
			}

			store = test.newStore()
			repository = &Repository{sequenceStore: store}
			dispatched := false
			handler := sessionauth.Middleware(sequenceVerifier{principal: principal, digest: digest}, repository)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { dispatched = true }))
			response := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, "https://node.example/v1/messages", nil).WithContext(test.context)
			handler.ServeHTTP(response, request)
			wantBody := fmt.Sprintf(`{"type":"urn:plainpost:%s","status":%d}`+"\n", test.wantType, test.wantStatus)
			if dispatched || response.Code != test.wantStatus || response.Body.String() != wantBody || strings.Contains(response.Body.String(), "private") {
				t.Fatalf("dispatched=%t status=%d body=%q", dispatched, response.Code, response.Body.String())
			}
			if got := response.Header().Get(sessionauth.LastSequenceHeader); got != test.wantLast {
				t.Fatalf("last sequence header = %q, want %q", got, test.wantLast)
			}
		})
	}
}

// Consume is one INSERT-or-advance command: the row is written only for a
// sequence above the recorded one (or for the first request of a stream at
// any sequence), so no second statement can race it.
func TestClientSequenceRepositoryAcceptsAnyHigherSequenceInOneCommand(t *testing.T) {
	principal := liveSequencePrincipal(t, 7, "00000000-0000-4000-8000-000000000121", "00000000-0000-4000-8000-000000000122", "00000000-0000-4000-8000-000000000123")
	digest := sha256.Sum256([]byte("request 153"))
	for _, tag := range []string{"INSERT 0 1"} {
		store := &scriptedSequenceStore{exec: []sequenceExec{{tag: pgconn.NewCommandTag(tag)}}, row: scriptedRow{err: errors.New("unexpected read")}}
		if err := (&Repository{sequenceStore: store}).Consume(context.Background(), principal, 153, digest); err != nil {
			t.Fatalf("Consume(%s) = %v", tag, err)
		}
		if len(store.exec) != 0 || len(store.statements) != 1 || !strings.Contains(store.statements[0], "ON CONFLICT") || !strings.Contains(store.statements[0], "last_sequence < EXCLUDED.last_sequence") {
			t.Fatalf("statements = %q", store.statements)
		}
	}
}

func TestClientSequenceRepositoryReconcileReadsExactConsumedDigestWithoutMutation(t *testing.T) {
	principal := liveSequencePrincipal(t, 7, "00000000-0000-4000-8000-000000000111", "00000000-0000-4000-8000-000000000112", "00000000-0000-4000-8000-000000000113")
	digest := sha256.Sum256([]byte("canonical stale request"))
	for _, test := range []struct {
		name string
		row  scriptedRow
		want error
	}{
		{name: "exact consumed", row: scriptedRow{sequence: 3, digest: digest}, want: sessionauth.ErrSequenceAlreadyConsumed},
		{name: "different digest", row: scriptedRow{sequence: 3, digest: sha256.Sum256([]byte("different request"))}, want: sessionauth.ErrSequenceRejected},
		{name: "unconsumed", row: scriptedRow{err: pgx.ErrNoRows}, want: sessionauth.ErrSequenceRejected},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := &scriptedSequenceStore{row: test.row}
			err := (&Repository{sequenceStore: store}).Reconcile(context.Background(), principal, 3, digest)
			if !errors.Is(err, test.want) || len(store.exec) != 0 || store.committed {
				t.Fatalf("Reconcile() error=%v exec=%d committed=%t", err, len(store.exec), store.committed)
			}
		})
	}
}

func canceledContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

type sequenceVerifier struct {
	principal sessionauth.Principal
	digest    [sha256.Size]byte
}

func (verifier sequenceVerifier) Verify(*http.Request, []byte) (sessionauth.Principal, uint64, [sha256.Size]byte, error) {
	return verifier.principal, 1, verifier.digest, nil
}

type sequenceExec struct {
	tag       pgconn.CommandTag
	err       error
	committed bool
}

type scriptedSequenceStore struct {
	statements []string
	exec       []sequenceExec
	row        pgx.Row
	committed  bool
}

func (store *scriptedSequenceStore) Exec(_ context.Context, statement string, _ ...any) (pgconn.CommandTag, error) {
	store.statements = append(store.statements, statement)
	if len(store.exec) == 0 {
		return pgconn.CommandTag{}, errors.New("unexpected sequence command")
	}
	result := store.exec[0]
	store.exec = store.exec[1:]
	store.committed = store.committed || result.committed
	return result.tag, result.err
}

func (store *scriptedSequenceStore) QueryRow(context.Context, string, ...any) pgx.Row {
	return store.row
}

type scriptedRow struct {
	sequence uint64
	digest   [sha256.Size]byte
	err      error
}

func (row scriptedRow) Scan(destinations ...any) error {
	if row.err != nil {
		return row.err
	}
	*destinations[0].(*uint64) = row.sequence
	*destinations[1].(*[]byte) = append([]byte(nil), row.digest[:]...)
	return nil
}

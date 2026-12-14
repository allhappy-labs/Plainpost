package scheduler

import (
	"context"
	"errors"
	"testing"
)

type noticeStore struct {
	pending []FailureNotice
	settled []string
	observe map[string]error
}

func (s *noticeStore) PendingFailureNotices(context.Context, int) ([]FailureNotice, error) {
	return s.pending, nil
}

func (s *noticeStore) SettleFailureNotice(ctx context.Context, notice FailureNotice, observe func(context.Context, Tx) error) error {
	if observe != nil {
		if err := observe(ctx, nil); err != nil {
			return err
		}
	}
	s.settled = append(s.settled, notice.Job.ID)
	return nil
}

type observingHandler struct {
	kind string
	fail map[string]error
	seen []string
}

func (h *observingHandler) Kind() string { return h.kind }
func (h *observingHandler) Run(context.Context, Job, Outcome) error {
	panic("a settled failure never runs")
}
func (h *observingHandler) OnFailed(_ context.Context, _ Tx, job Job, reason string) error {
	h.seen = append(h.seen, job.ID+":"+reason)
	return h.fail[job.ID]
}

func TestSettleFailureNoticesCallsOnFailedAndSkipsATroubledOne(t *testing.T) {
	handler := &observingHandler{kind: KindScheduledSend, fail: map[string]error{"bad": errors.New("sealing unavailable")}}
	registry := NewRegistry()
	registry.Register(handler)
	store := &noticeStore{pending: []FailureNotice{
		{Job: Job{ID: "bad", Kind: KindScheduledSend}, Reason: "r"},
		{Job: Job{ID: "good", Kind: KindScheduledSend}, Reason: "r"},
		{Job: Job{ID: "no-handler", Kind: "unknown_kind"}, Reason: "r"},
	}}
	if err := SettleFailureNotices(context.Background(), store, registry); err == nil {
		t.Fatal("the troubled notice's error is reported")
	}
	if len(handler.seen) != 2 || handler.seen[1] != "good:r" {
		t.Fatalf("OnFailed saw %v", handler.seen)
	}
	if len(store.settled) != 2 || store.settled[0] != "good" || store.settled[1] != "no-handler" {
		t.Fatalf("settled %v", store.settled)
	}
}

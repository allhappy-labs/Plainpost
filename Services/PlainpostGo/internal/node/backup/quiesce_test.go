package backup

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

func TestQuiescerGroupReleasesInReverseOrderAndOnce(t *testing.T) {
	var events []string
	group, err := NewQuiescerGroup(recordQuiescer{events: &events, name: "runtime"}, recordQuiescer{events: &events, name: "attachments"})
	if err != nil {
		t.Fatal(err)
	}
	release, err := group.Quiesce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	release()
	release()
	if want := []string{"acquire-runtime", "acquire-attachments", "release-attachments", "release-runtime"}; !reflect.DeepEqual(events, want) {
		t.Fatalf("events=%v want=%v", events, want)
	}
}

func TestQuiescerGroupRollsBackOnLaterFailure(t *testing.T) {
	var events []string
	boom := errors.New("attachments unavailable")
	group, err := NewQuiescerGroup(recordQuiescer{events: &events, name: "runtime"}, recordQuiescer{events: &events, name: "attachments", err: boom})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := group.Quiesce(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("Quiesce=%v want boom", err)
	}
	if want := []string{"acquire-runtime", "acquire-attachments", "release-runtime"}; !reflect.DeepEqual(events, want) {
		t.Fatalf("events=%v want=%v", events, want)
	}
}

func TestQuiescerGroupRollsBackOnInvalidLease(t *testing.T) {
	var events []string
	group, err := NewQuiescerGroup(recordQuiescer{events: &events, name: "runtime"}, recordQuiescer{events: &events, name: "attachments", nilRelease: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := group.Quiesce(context.Background()); err == nil {
		t.Fatal("Quiesce accepted nil lease")
	}
	if want := []string{"acquire-runtime", "acquire-attachments", "release-runtime"}; !reflect.DeepEqual(events, want) {
		t.Fatalf("events=%v want=%v", events, want)
	}
}

type recordQuiescer struct {
	events     *[]string
	name       string
	err        error
	nilRelease bool
}

func (q recordQuiescer) Quiesce(context.Context) (func(), error) {
	*q.events = append(*q.events, "acquire-"+q.name)
	if q.err != nil {
		return nil, q.err
	}
	if q.nilRelease {
		return nil, nil
	}
	return func() { *q.events = append(*q.events, "release-"+q.name) }, nil
}

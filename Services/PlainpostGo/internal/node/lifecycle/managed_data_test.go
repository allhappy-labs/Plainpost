package lifecycle

import (
	"context"
	"testing"
)

func TestManagedDataRequiresAndReplaysCompleteStopAndPurgeContract(t *testing.T) {
	stops := 0
	purges := 0
	managed, err := NewManagedData(func(context.Context) error {
		stops++
		return nil
	}, func(context.Context) ([32]byte, error) {
		purges++
		return [32]byte{7}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := managed.Stop(context.Background()); err != nil {
		t.Fatalf("first Stop() = %v", err)
	}
	if err := managed.Stop(context.Background()); err != nil {
		t.Fatalf("second Stop() = %v", err)
	}
	if stops != 1 {
		t.Fatalf("Stop calls = %d, want one", stops)
	}
	if digest, err := managed.Purge(context.Background()); err != nil || digest != [32]byte{7} {
		t.Fatalf("Purge() = %x/%v, want complete purge result", digest, err)
	}
	if purges != 1 {
		t.Fatalf("Purge calls = %d, want one", purges)
	}
}

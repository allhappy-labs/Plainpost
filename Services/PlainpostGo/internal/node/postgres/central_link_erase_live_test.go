package postgres

import (
	"context"
	"testing"
)

// The Central link's durable erase fence: an erase counts once it is past
// "prepared" (writers stopped), and stays after the purge.
func TestLiveEraseUnderwayFencesTheCentralLink(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	if underway, err := repository.EraseUnderway(ctx); err != nil || underway {
		t.Fatalf("no erase journal = %v %v", underway, err)
	}
	zero := make([]byte, 32)
	if _, err := repository.pool.Exec(ctx, `INSERT INTO node_erase_journal(version,target_handle,deletion_generation,phase,repository_digest,result_digest,outer_result_digest,authentication_tag) VALUES(1,$1,1,'prepared',$2,$2,$2,$1)`, []byte("0123456789abcdef0123456789abcdef"), zero); err != nil {
		t.Fatal(err)
	}
	if underway, err := repository.EraseUnderway(ctx); err != nil || underway {
		t.Fatalf("a prepared erase = %v %v, want not underway (it may still fail)", underway, err)
	}
	if _, err := repository.pool.Exec(ctx, `UPDATE node_erase_journal SET phase='writers_stopped'`); err != nil {
		t.Fatal(err)
	}
	if underway, err := repository.EraseUnderway(ctx); err != nil || !underway {
		t.Fatalf("writers stopped = %v %v, want underway", underway, err)
	}
}

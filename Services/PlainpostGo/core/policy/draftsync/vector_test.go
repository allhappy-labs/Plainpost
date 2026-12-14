package draftsync

import (
	"reflect"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The Go reader of Protocol/draft-sync-v1. Swift reads the outcome through core-api-v1.

func TestVectorDraftSync(t *testing.T) {
	result := contracttest.Run(t, "draft-sync-v1", "decision-v1.json", func(t *testing.T, c contracttest.Case) {
		var in struct {
			Base     int64 `json:"base"`
			Revision int64 `json:"revision"`
			Copies   []struct {
				UID            int64   `json:"uid"`
				RevisionHeader *string `json:"revisionHeader"`
			} `json:"copies"`
		}
		c.DecodeInput(t, &in)
		var expect struct {
			Action         Action  `json:"action"`
			Current        int64   `json:"current"`
			AppendRevision int64   `json:"appendRevision"`
			Replaces       int64   `json:"replaces"`
			ConflictCopies []int64 `json:"conflictCopies"`
		}
		c.DecodeExpect(t, &expect)
		copies := make([]Copy, len(in.Copies))
		for i, c := range in.Copies {
			copies[i].UID = c.UID
			if c.RevisionHeader != nil {
				copies[i].Revision = ParseRevision(*c.RevisionHeader)
			}
		}
		got := Decide(copies, in.Base, in.Revision)
		if len(got.ConflictCopies) == 0 {
			got.ConflictCopies = []int64{}
		}
		if len(expect.ConflictCopies) == 0 {
			expect.ConflictCopies = []int64{}
		}
		want := Decision{Action: expect.Action, Current: expect.Current, AppendRevision: expect.AppendRevision,
			Replaces: expect.Replaces, ConflictCopies: expect.ConflictCopies}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("decision %+v, want %+v", got, want)
		}
		// Every save that goes up is above what any other writer can be based on.
		if got.Action != Conflict {
			for _, c := range copies {
				if got.AppendRevision <= c.Revision {
					t.Fatalf("append revision %d is not above copy %d's %d", got.AppendRevision, c.UID, c.Revision)
				}
			}
		}
	})
	if result.Ran == 0 {
		t.Fatal("no draft-sync-v1 case ran")
	}
}

func TestParseRevision(t *testing.T) {
	for value, want := range map[string]int64{"": 0, "0": 0, "1": 1, " 42\t": 42, "+1": 0, "1.0": 0, "٣": 0,
		"9223372036854775807": 9223372036854775807, "9223372036854775808": 0, "00012": 12} {
		if got := ParseRevision(value); got != want {
			t.Errorf("ParseRevision(%q) = %d, want %d", value, got, want)
		}
	}
}

// The Go reader of Protocol/draft-sync-v1's node-base-v1: a Node draft save's expected revision.
func TestVectorNodeSaveBase(t *testing.T) {
	result := contracttest.Run(t, "draft-sync-v1", "node-base-v1.json", func(t *testing.T, c contracttest.Case) {
		var in struct {
			Base             int64  `json:"base"`
			NodeRevision     *int64 `json:"nodeRevision"`
			RedoesLostCreate bool   `json:"redoesLostCreate"`
		}
		c.DecodeInput(t, &in)
		var expect struct {
			Action           NodeSaveAction `json:"action"`
			ExpectedRevision int64          `json:"expectedRevision"`
			Current          int64          `json:"current"`
			ReadsNode        bool           `json:"readsNode"`
		}
		c.DecodeExpect(t, &expect)
		if got := NodeSaveReadsNode(in.Base); got != expect.ReadsNode {
			t.Fatalf("reads the Node %v, want %v", got, expect.ReadsNode)
		}
		var node NodeDraft
		if in.NodeRevision != nil {
			node = NodeDraft{Held: true, Revision: *in.NodeRevision}
		}
		got := NodeSaveBase(in.Base, node, in.RedoesLostCreate)
		want := NodeSave{Action: expect.Action, ExpectedRevision: expect.ExpectedRevision, Current: expect.Current}
		if got != want {
			t.Fatalf("node save %+v, want %+v", got, want)
		}
	})
	if result.Ran == 0 {
		t.Fatal("no node-base-v1 case ran")
	}
}

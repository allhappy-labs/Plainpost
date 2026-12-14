//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package acceptance

// The core's user-record sync against the real Node (P6-u1): core/nodeclient/userrecords' engine over two core files
// (a Mac's and a phone's), through the lane and HTTPS client P6-t brought up against the Node's own client stack
// (nodeClientWorld: httpserver.NewClient, sessionauth over Postgres, clientapi over the runtime service and its
// Postgres user-record repository). The mail kinds go through the definition tables; a host kind through its inbox.

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/userrecords"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/allhappy-labs/plainpost/services/core/policy/triage"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

const acceptanceRule = `{"actions":["moveToJunk"],"conditions":[{"field":"from","id":"cond_1","operator":"domainIs","value":"spam.example"}],"createdAt":"2026-10-01T09:00:00Z","id":"rule_block_1","isEnabled":true,"kind":"mail_rule.v1","labelIDs":[],"name":"Block spam.example","scope":{"type":"allAccounts"},"updatedAt":"2026-10-01T09:00:00Z"}`

const acceptanceSplit = `{"alsoShowInImportant":false,"id":"newsletters","kind":"inbox_split.v1","position":2,"source":{"categories":["finance","newsletter"],"type":"category"},"title":"Newsletters","updatedAt":"2027-01-15T08:00:00Z"}`

type recordDevice struct {
	db     *sqlite.DB
	engine *userrecords.Engine
}

func newRecordDevice(t *testing.T, w *nodeClientWorld) recordDevice {
	t.Helper()
	db, err := sqlite.Open(context.Background(), t.TempDir(), store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	engine := userrecords.New(userrecords.Config{State: userrecords.StoreState{Store: db}, Clock: w.clock,
		Consumers: func(ctx context.Context, target userrecords.Target) ([]userrecords.Consumer, error) {
			return userrecords.StoreConsumers(ctx, db, sqlite.UserRecordNode{ID: target.NodeID, Personal: target.Personal})
		}})
	return recordDevice{db: db, engine: engine}
}

func (d recordDevice) sync(t *testing.T, w *nodeClientWorld) userrecords.Report {
	t.Helper()
	report := d.engine.Sync(w.ctx, userrecords.Target{NodeID: w.node.principal.NodeID.String(), Transport: userrecords.SessionTransport{Session: w.session},
		Personal: true, Audience: userrecords.AudiencePersonal})
	if report.Failed || report.Unsupported || len(report.FailedKinds) > 0 {
		t.Fatalf("sync %+v", report)
	}
	return report
}

func (d recordDevice) write(t *testing.T, ops ...sqlite.DefinitionOp) {
	t.Helper()
	if _, _, err := d.db.ApplyDefinitionOps(context.Background(), ops); err != nil {
		t.Fatal(err)
	}
}

func (d recordDevice) rules(t *testing.T) []rules.Rule {
	t.Helper()
	defs, err := d.db.ReadDefinitions(context.Background(), []string{sqlite.DefinitionMailRules})
	if err != nil {
		t.Fatal(err)
	}
	return defs.MailRules
}

func TestUserRecordSyncAgainstALiveNode(t *testing.T) {
	w := newNodeClientWorld(t)
	mac, phone := newRecordDevice(t, w), newRecordDevice(t, w)
	rule, err := rules.DecodeRecord([]byte(acceptanceRule))
	if err != nil {
		t.Fatal(err)
	}
	split, updatedAt, err := triage.DecodeSplitRecord([]byte(acceptanceSplit))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("a rule and a split made on the Mac reach the phone", func(t *testing.T) {
		mac.write(t, sqlite.DefinitionOp{PutRule: &rule}, sqlite.DefinitionOp{PutSplit: &sqlite.StoredSplit{Split: split, UpdatedAt: updatedAt}})
		if report := mac.sync(t, w); report.Pushed != 2 {
			t.Fatalf("pushed %d", report.Pushed)
		}
		phone.sync(t, w)
		got := phone.rules(t)
		if len(got) != 1 || got[0].Name != "Block spam.example" {
			t.Fatalf("the phone has %+v", got)
		}
		defs, _ := phone.db.ReadDefinitions(context.Background(), []string{sqlite.DefinitionInboxSplits})
		if len(defs.InboxSplits) != 1 || defs.InboxSplits[0].Split.ID != "newsletters" {
			t.Fatalf("the phone has %+v", defs.InboxSplits)
		}
	})

	t.Run("a delete on the phone travels as a tombstone", func(t *testing.T) {
		phone.write(t, sqlite.DefinitionOp{DeleteRule: "rule_block_1"})
		phone.sync(t, w)
		mac.engine.RequestSync()
		mac.sync(t, w)
		if got := mac.rules(t); len(got) != 0 {
			t.Fatalf("the Mac kept %+v", got)
		}
	})

	t.Run("a cursor the Node never issued starts over", func(t *testing.T) {
		if err := mac.db.SaveUserRecordSyncState(context.Background(),
			[]byte(`{"lastNode":"`+w.node.principal.NodeID.String()+`","nodes":{"`+w.node.principal.NodeID.String()+`":{"cursor":1000000,"uploaded":["inbox_split.v1","mail_rule.v1"]}}}`)); err != nil {
			t.Fatal(err)
		}
		mac.engine.RequestSync()
		mac.sync(t, w) // stale_cursor from the Node: reset, pulled from 0, the first upload again (nothing the Node lacks)
		raw, _ := mac.db.LoadUserRecordSyncState(context.Background())
		var state userrecords.State
		if err := json.Unmarshal(raw, &state); err != nil {
			t.Fatal(err)
		}
		cursor := state.Nodes[w.node.principal.NodeID.String()].Cursor
		if cursor == 0 || cursor >= 1000000 || len(mac.rules(t)) != 0 {
			t.Fatalf("cursor %d rules %+v: the Node's stale_cursor didn't start the sync over", cursor, mac.rules(t))
		}
	})

	t.Run("a Node-authored kind is refused for good", func(t *testing.T) {
		transport := userrecords.SessionTransport{Session: w.session}
		_, err := transport.Put(w.ctx, rules.StatusRecordKind, "rule_block_1", "op-status", []byte(`{"v":1}`), wire.UserRecordWriteOptions{})
		if !errors.Is(err, userrecords.ErrRefused) {
			t.Fatalf("err %v, want refused", err)
		}
		// A payload over 64 KiB can never be sent.
		if _, err := transport.Put(w.ctx, rules.RecordKind, "big", "op-big", make([]byte, wire.MaxUserRecordPayloadBytes+1), wire.UserRecordWriteOptions{}); !errors.Is(err, wire.ErrInvalid) {
			t.Fatalf("err %v", err)
		}
	})

	t.Run("a host kind goes through its inbox", func(t *testing.T) {
		for _, d := range []recordDevice{mac, phone} {
			if _, err := d.db.SetUserRecordKinds(context.Background(), []sqlite.UserRecordKindSetting{{Kind: "template.v1", Active: true}}); err != nil {
				t.Fatal(err)
			}
		}
		if err := mac.db.PutHostUserRecordChange(context.Background(), "template.v1", "t1", "op-t1", []byte(`{"v":"mac"}`), ""); err != nil {
			t.Fatal(err)
		}
		mac.engine.RequestSync()
		if report := mac.sync(t, w); len(report.WaitingKinds) != 1 {
			t.Fatalf("report %+v", report)
		}
		answerInitialUpload(t, mac)
		mac.engine.RequestSync()
		mac.sync(t, w)
		phone.engine.RequestSync()
		phone.sync(t, w)
		entries, _, err := phone.db.HostUserRecordEntries(context.Background(), []string{"template.v1"}, 100)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, e := range entries {
			found = found || (e.Entry == sqlite.UserRecordEntryRecord && e.RecordID == "t1" && string(e.Payload) == `{"v":"mac"}`)
		}
		if !found {
			t.Fatalf("the phone's inbox %+v", entries)
		}
	})

	if !w.listener.allHTTP2() {
		t.Fatal("a request didn't use HTTP/2")
	}
}

// answerInitialUpload is the host's half: it reads its inbox through the first-upload request and acknowledges it.
func answerInitialUpload(t *testing.T, d recordDevice) {
	t.Helper()
	entries, _, err := d.db.HostUserRecordEntries(context.Background(), []string{"template.v1"}, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Entry == sqlite.UserRecordEntryInitialUpload {
			if _, err := d.db.AckHostUserRecordEntries(context.Background(), "template.v1", e.Seq); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatalf("no first-upload request in %+v", entries)
}

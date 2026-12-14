package userrecords

import (
	"bytes"
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// P6-u4: Swift's own sync state (UserDefaultsNodeUserRecordSyncState) merged into the core's once, so the switch to
// the core's engine neither uploads a host kind again nor forgets a kind Swift had found inactive; and the host's
// restart (its re-pull once an account comes back).

func isHost(kind string) bool { return !sqlite.IsCoreUserRecordKind(kind) }

func TestMergeImport(t *testing.T) {
	state := State{LastNode: "core-node", Nodes: map[string]*NodeState{
		"core-node": {Cursor: 9, Uploaded: []string{"mail_rule.v1"}},
	}}
	imported := State{LastNode: "swift-node", Nodes: map[string]*NodeState{
		"CORE-NODE":  {Cursor: 4, Uploaded: []string{"template.v1", "mail_rule.v1"}, Inactive: []string{"writing_style.v1"}},
		"other-node": {Cursor: 7, Uploaded: []string{"signature.v1"}},
		"rules-only": {Cursor: 3, Uploaded: []string{"mail_rule.v1"}},
	}}
	MergeImport(&state, imported, isHost)
	want := State{LastNode: "core-node", Nodes: map[string]*NodeState{
		// The lower cursor, the host's kinds joined; Swift's mail_rule.v1 is the core's own business.
		"core-node": {Cursor: 4, Uploaded: []string{"mail_rule.v1", "template.v1"}, Inactive: []string{"writing_style.v1"}},
		// A node the core never synced with takes Swift's cursor.
		"other-node": {Cursor: 7, Uploaded: []string{"signature.v1"}},
	}}
	if !reflect.DeepEqual(state, want) {
		got, _ := json.Marshal(state)
		t.Fatalf("merged %s", got)
	}
	// Again: nothing changes.
	again := State{LastNode: state.LastNode, Nodes: map[string]*NodeState{}}
	for k, v := range state.Nodes {
		c := *v
		again.Nodes[k] = &c
	}
	MergeImport(&again, imported, isHost)
	if !reflect.DeepEqual(again, want) {
		t.Fatal("a second merge changed the state")
	}
	// The host's last Node only fills an empty one.
	empty := State{}
	MergeImport(&empty, State{LastNode: "Swift-Node"}, isHost)
	if empty.LastNode != "swift-node" || empty.Nodes != nil {
		t.Fatalf("merged %+v", empty)
	}
}

func hostEntryKinds(t *testing.T, d device, kind string) []string {
	t.Helper()
	entries, _, err := d.db.HostUserRecordEntries(ctx, []string{kind}, 100)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Entry+":"+e.RecordID)
	}
	return out
}

// A kind Swift had uploaded to this Node isn't asked of the host again, and the records the core's own passes skipped
// while the kind was Swift's (after Swift's cursor) reach it.
func TestAnImportedHostKindIsNotUploadedAgain(t *testing.T) {
	server := newFakeServer()
	first, err := server.putAsOther(ctx, "template.v1", "seen-by-swift", "op-1", payload("one"))
	if err != nil {
		t.Fatal(err)
	}
	d := openDevice(t)
	// The core's own kinds synced with this Node before the switch: its cursor is past the template.
	d.engine.Sync(ctx, target(server))
	if _, err := server.putAsOther(ctx, "template.v1", "after-swift", "op-2", payload("two")); err != nil {
		t.Fatal(err)
	}
	d.engine.RequestSync()
	d.engine.Sync(ctx, target(server))
	merged, err := d.engine.ImportState(ctx, State{LastNode: node, Nodes: map[string]*NodeState{
		node: {Cursor: uint64(first.Revision), Uploaded: []string{"template.v1"}},
	}}, isHost)
	if err != nil || !merged {
		t.Fatalf("merged %v, %v", merged, err)
	}
	if _, err := d.db.SetUserRecordKinds(ctx, []sqlite.UserRecordKindSetting{{Kind: "template.v1", Active: true}}); err != nil {
		t.Fatal(err)
	}
	report := d.engine.SyncIfDue(ctx, target(server))
	if report.Failed || len(report.WaitingKinds) > 0 || len(report.FailedKinds) > 0 {
		t.Fatalf("report %+v", report)
	}
	if got := hostEntryKinds(t, d, "template.v1"); !slices.Equal(got, []string{"record:after-swift"}) {
		t.Fatalf("entries %v: only the record Swift never pulled, no reset, no first-upload request", got)
	}
}

// Without the import the same switch starts the kind as new: everything from 0 and a first-upload request (safe, but
// what the import spares).
func TestWithoutTheImportAHostKindStartsAsNew(t *testing.T) {
	server := newFakeServer()
	if _, err := server.putAsOther(ctx, "template.v1", "seen-by-swift", "op-1", payload("one")); err != nil {
		t.Fatal(err)
	}
	d := openDevice(t)
	d.engine.Sync(ctx, target(server))
	if _, err := d.db.SetUserRecordKinds(ctx, []sqlite.UserRecordKindSetting{{Kind: "template.v1", Active: true}}); err != nil {
		t.Fatal(err)
	}
	d.engine.RequestSync()
	d.engine.Sync(ctx, target(server))
	if got := hostEntryKinds(t, d, "template.v1"); !slices.Equal(got, []string{"record:seen-by-swift", "initialUpload:"}) {
		t.Fatalf("entries %v", got)
	}
}

// A kind Swift had found inactive for this Node starts over when it is active (Swift's activation path): reset,
// pulled from 0, asked for its first upload.
func TestAnImportedInactiveKindStartsOverWhenActive(t *testing.T) {
	server := newFakeServer()
	if _, err := server.putAsOther(ctx, "template.v1", "theirs", "op-1", payload("one")); err != nil {
		t.Fatal(err)
	}
	d := openDevice(t)
	d.engine.Sync(ctx, target(server))
	if merged, err := d.engine.ImportState(ctx, State{LastNode: node, Nodes: map[string]*NodeState{
		node: {Cursor: 1, Inactive: []string{"template.v1"}},
	}}, isHost); err != nil || !merged {
		t.Fatalf("merged %v, %v", merged, err)
	}
	if _, err := d.db.SetUserRecordKinds(ctx, []sqlite.UserRecordKindSetting{{Kind: "template.v1", Active: true}}); err != nil {
		t.Fatal(err)
	}
	d.engine.Sync(ctx, target(server))
	if got := hostEntryKinds(t, d, "template.v1"); !slices.Equal(got, []string{"reset:", "record:theirs", "initialUpload:"}) {
		t.Fatalf("entries %v", got)
	}
}

// The import never races a pass: while one runs it changes nothing and says so (the host sends it again).
func TestTheImportWaitsForARunningPass(t *testing.T) {
	d := openDevice(t)
	d.engine.mu.Lock()
	d.engine.running = true
	d.engine.mu.Unlock()
	imported := State{LastNode: node, Nodes: map[string]*NodeState{node: {Cursor: 3, Uploaded: []string{"template.v1"}}}}
	if merged, err := d.engine.ImportState(ctx, imported, isHost); err != nil || merged {
		t.Fatalf("merged %v, %v during a pass", merged, err)
	}
	if raw, _ := d.db.LoadUserRecordSyncState(ctx); raw != nil {
		t.Fatalf("state written during a pass: %s", raw)
	}
	d.engine.mu.Lock()
	d.engine.running = false
	d.engine.mu.Unlock()
	if merged, err := d.engine.ImportState(ctx, imported, isHost); err != nil || !merged {
		t.Fatalf("merged %v, %v", merged, err)
	}
	if s, _ := (StoreState{Store: d.db}).LoadState(ctx); s.LastNode != node || s.Nodes[node].Cursor != 3 {
		t.Fatalf("state %+v", s)
	}
}

// The host's restart (SetUserRecordKinds' restart: Swift's re-pull once an account comes back whose labels were
// deleted) reads the kind as inactive for one pass, then starts it over.
func TestARestartStartsAHostKindOver(t *testing.T) {
	server := newFakeServer()
	if _, err := server.putAsOther(ctx, "mail_label.v1", "theirs", "op-1", payload("one")); err != nil {
		t.Fatal(err)
	}
	d := openDevice(t)
	d.exec(t, `INSERT INTO account_mail_sources (account_id, kind, generation, mode_changed_at) VALUES ('acc', 'direct', 1, 0)`)
	if _, err := d.db.SetUserRecordKinds(ctx, []sqlite.UserRecordKindSetting{{Kind: "mail_label.v1", Active: true}}); err != nil {
		t.Fatal(err)
	}
	d.engine.Sync(ctx, target(server))
	entries, _, _ := d.db.HostUserRecordEntries(ctx, nil, 100)
	if _, err := d.db.AckHostUserRecordEntries(ctx, "mail_label.v1", entries[len(entries)-1].Seq); err != nil {
		t.Fatal(err)
	}
	d.engine.RequestSync()
	d.engine.Sync(ctx, target(server)) // the first upload is done
	if got := hostEntryKinds(t, d, "mail_label.v1"); len(got) != 0 {
		t.Fatalf("entries %v", got)
	}
	changed, err := d.db.SetUserRecordKinds(ctx, []sqlite.UserRecordKindSetting{{Kind: "mail_label.v1", Active: true, Restart: true}})
	if err != nil || !slices.Equal(changed, []bool{true}) {
		t.Fatalf("changed %v, %v", changed, err)
	}
	d.engine.RequestSync()
	d.engine.Sync(ctx, target(server)) // inactive once
	if got := hostEntryKinds(t, d, "mail_label.v1"); len(got) != 0 {
		t.Fatalf("entries %v", got)
	}
	d.engine.RequestSync()
	d.engine.Sync(ctx, target(server)) // started over
	if got := hostEntryKinds(t, d, "mail_label.v1"); !slices.Equal(got, []string{"reset:", "record:theirs", "initialUpload:"}) {
		t.Fatalf("entries %v", got)
	}
	d.engine.RequestSync()
	d.engine.Sync(ctx, target(server)) // once
	if got := hostEntryKinds(t, d, "mail_label.v1"); len(got) != 3 {
		t.Fatalf("entries %v", got)
	}
}

// A host change for a record whose newer Node copy the host hasn't read yet waits: the host sees the other device's
// edit before its own change goes (Swift's pass applied a pull before it pushed), and may queue it again over it.
func TestAHostChangeWaitsWhileThePulledRecordIsUnread(t *testing.T) {
	server := newFakeServer()
	d := openDevice(t)
	if _, err := d.db.SetUserRecordKinds(ctx, []sqlite.UserRecordKindSetting{{Kind: "template.v1", Active: true}}); err != nil {
		t.Fatal(err)
	}
	d.engine.Sync(ctx, target(server))
	entries, _, _ := d.db.HostUserRecordEntries(ctx, nil, 100)
	if _, err := d.db.AckHostUserRecordEntries(ctx, "template.v1", entries[len(entries)-1].Seq); err != nil {
		t.Fatal(err)
	}
	// Another device edits the record; this device's change of it is already queued.
	if _, err := server.putAsOther(ctx, "template.v1", "tpl", "op-theirs", payload("theirs")); err != nil {
		t.Fatal(err)
	}
	if err := d.db.PutHostUserRecordChange(ctx, "template.v1", "tpl", "op-mine", payload("mine"), ""); err != nil {
		t.Fatal(err)
	}
	d.engine.RequestSync()
	d.engine.Sync(ctx, target(server))
	if r, _ := server.record("template.v1", "tpl"); !bytes.Equal(r.Payload, payload("theirs")) {
		t.Fatalf("the Node has %s: this device's change went before it read theirs", r.Payload)
	}
	if got := hostEntryKinds(t, d, "template.v1"); !slices.Equal(got, []string{"record:tpl"}) {
		t.Fatalf("entries %v", got)
	}
	// The host reads it and queues its change over it (merged): now it goes.
	entries, _, _ = d.db.HostUserRecordEntries(ctx, nil, 100)
	if err := d.db.PutHostUserRecordChange(ctx, "template.v1", "tpl", "op-merged", payload("merged"), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := d.db.AckHostUserRecordEntries(ctx, "template.v1", entries[len(entries)-1].Seq); err != nil {
		t.Fatal(err)
	}
	d.engine.RequestSync()
	d.engine.Sync(ctx, target(server))
	if r, _ := server.record("template.v1", "tpl"); !bytes.Equal(r.Payload, payload("merged")) {
		t.Fatalf("the Node has %s", r.Payload)
	}
}

// A host kind's waiting change doesn't go in the pass that asks for its first upload: the host answers first (it may
// queue the same record again), then the change goes once.
func TestAHostKindsChangesWaitForItsFirstUploadAnswer(t *testing.T) {
	server := newFakeServer()
	d := openDevice(t)
	if _, err := d.db.SetUserRecordKinds(ctx, []sqlite.UserRecordKindSetting{{Kind: "template.v1", Active: true}}); err != nil {
		t.Fatal(err)
	}
	if err := d.db.PutHostUserRecordChange(ctx, "template.v1", "mine", "op-1", payload("mine"), ""); err != nil {
		t.Fatal(err)
	}
	report := d.engine.Sync(ctx, target(server))
	if report.Pushed != 0 || !slices.Equal(report.WaitingKinds, []string{"template.v1"}) {
		t.Fatalf("report %+v", report)
	}
	entries, _, _ := d.db.HostUserRecordEntries(ctx, nil, 100)
	// The answer queues the same record (same operation): nothing new.
	if err := d.db.PutHostUserRecordChange(ctx, "template.v1", "mine", "op-1", payload("mine"), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := d.db.AckHostUserRecordEntries(ctx, "template.v1", entries[len(entries)-1].Seq); err != nil {
		t.Fatal(err)
	}
	d.engine.RequestSync()
	if report := d.engine.Sync(ctx, target(server)); report.Pushed != 1 {
		t.Fatalf("report %+v", report)
	}
}

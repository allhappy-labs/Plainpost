package accounttrust

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/policy/convobjects"
	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust/trusttest"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/convobject"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/userrecord"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const departureConversationKey = "cv1_cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd"

// departureWorld is a team account on PostgreSQL whose trust store applies
// person changes through the repository, as the Node wires it; c has a second
// device, c2.
type departureWorld struct {
	*localWorld
	database   *liveDatabase
	repository *nodepostgres.Repository
	logical    identity.LogicalMailboxID
	c2         trusttest.Device
}

func newDepartureWorld(t *testing.T) *departureWorld {
	t.Helper()
	ctx := context.Background()
	database := newLiveDatabase(t)
	repository, err := nodepostgres.Open(ctx, database.url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(repository.Close)
	repository.SetContentSealer(contentseal.New(testContentKeys, repository.TenantOf))
	secretStore := database.secretStore(t, liveKeySet(5))
	d := &departureWorld{database: database, repository: repository}
	d.localWorld = newLocalWorldWithStore(t, false, func(w *localWorld) LocalStore {
		store, err := NewPostgresStore(secretStore, w.accountID, w.node.NodeID)
		if err != nil {
			t.Fatal(err)
		}
		store.SetPersonEffects(func(ctx context.Context, tx pgx.Tx, change PersonChange) error {
			_, err := repository.ApplyPersonChange(ctx, tx, w.accountID, departurePrincipals(change.Present), departurePrincipals(change.Departed))
			return err
		})
		return store
	})
	if err := repository.EnsureAccount(ctx, d.accountID); err != nil {
		t.Fatal(err)
	}
	copy(d.logical[:], "departed-member-logical-mailbox!")
	if err := repository.EnsureProviderMailbox(ctx, d.accountID, d.logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	d.seedGenesis()
	d.join(d.a, d.c, "Pixel")
	d.join(d.a, d.d, "iPad")
	d.c2 = trusttest.NewDevice(d.c.PersonID, "macos", account.RoleMember)
	d.join(d.c, d.c2, "Mac")
	return d
}

func departurePrincipals(persons []account.PersonID) []string {
	ids := make([]string, 0, len(persons))
	for _, person := range persons {
		ids = append(ids, convobject.Person(person))
	}
	return ids
}

func (d *departureWorld) person(device trusttest.Device) string {
	return convobject.Person(device.PersonID)
}

// object writes one conversation object of kind by device's person.
func (d *departureWorld) object(device trusttest.Device, operation, kind string, visibility convobjects.Visibility, objectID string) (convobjects.WriteResult, error) {
	person := d.person(device)
	scope := identity.EncodeLogicalMailboxID(d.logical)
	if objectID == "" {
		objectID = convobjects.SingleObjectID(scope, kind, person, departureConversationKey)
	}
	payload := []byte(`{}`)
	switch kind {
	case "comment":
		payload = []byte(`{"bodyMarkdown":"Looks good","mentions":[]}`)
	case "snooze":
		payload = []byte(`{"until":"2026-11-21T09:00:00Z","mode":"standard","jobID":"job-1"}`)
	}
	return d.repository.ApplyConversationObjectWrite(context.Background(), d.accountID, convobject.Write{OperationID: operation, Writer: person, Device: device.ID,
		At: time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC), Object: convobjects.Write{ObjectID: objectID, Scope: scope, ConversationKey: departureConversationKey,
			Keys: []string{departureConversationKey}, ObjectKind: kind, Owner: person, Visibility: visibility, BaseRevision: "0", Actor: json.RawMessage(`{}`), Payload: payload}})
}

// record writes a member record by device (person "" is a Node-authored write).
func (d *departureWorld) record(device trusttest.Device, person, operation, recordID string) (userrecord.Record, error) {
	return d.repository.ApplyUserRecordWrite(context.Background(), d.accountID, userrecord.Write{OperationID: operation, Kind: userrecord.KindTemplate, RecordID: recordID,
		Payload: []byte(`{"name":"` + recordID + `"}`), Device: device.ID, Person: person})
}

// objects is what principal reads of the scope from the start.
func (d *departureWorld) objects(principal string) []convobjects.Object {
	d.t.Helper()
	page, err := d.repository.ConversationObjectChanges(context.Background(), d.accountID, principal, convobjects.ChangesRequest{Scope: identity.EncodeLogicalMailboxID(d.logical), Limit: 100})
	if err != nil {
		d.t.Fatal(err)
	}
	return page.Objects
}

func (d *departureWorld) records() map[string]userrecord.Record {
	d.t.Helper()
	page, err := d.repository.UserRecordChanges(context.Background(), d.accountID, 0, 100)
	if err != nil {
		d.t.Fatal(err)
	}
	byID := map[string]userrecord.Record{}
	for _, record := range page.Records {
		byID[record.RecordID] = record
	}
	return byID
}

func (d *departureWorld) count(query string, args ...any) int {
	d.t.Helper()
	var n int
	if err := d.database.pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		d.t.Fatal(err)
	}
	return n
}

func objectKinds(objects []convobjects.Object) map[string]convobjects.Object {
	byKind := map[string]convobjects.Object{}
	for _, object := range objects {
		byKind[object.ObjectKind+"/"+object.Owner] = object
	}
	return byKind
}

// TestLiveDepartedMemberLosesPrivateDataAndKeepsTeamItems: removing one of a
// person's two devices changes nothing; removing the last one, in the head's
// transaction, deletes their owner-only objects, tombstones the member records
// they wrote and keeps their scope-visible comment under their person ID; a
// write admitted before the departure is refused; the departure applied again
// removes nothing more; a re-admitted person sees none of the old private data.
func TestLiveDepartedMemberLosesPrivateDataAndKeepsTeamItems(t *testing.T) {
	d := newDepartureWorld(t)
	ctx := context.Background()
	pc, pd := d.person(d.c), d.person(d.d)
	if _, err := d.object(d.c, "c-pin", "pin", convobjects.VisibilityOwner, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := d.object(d.c2, "c-snooze", "snooze", convobjects.VisibilityOwner, ""); err != nil {
		t.Fatal(err)
	}
	comment, err := d.object(d.c, "c-comment", "comment", convobjects.VisibilityScope, "a.3f1c6a52-6f0e-4b7a-9d2e-1a2b3c4d5e6f")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.object(d.d, "d-pin", "pin", convobjects.VisibilityOwner, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := d.record(d.c, pc, "c-template", "c-template"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.record(d.d, pd, "d-template", "d-template"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.record(d.nodeDev, "", "node-template", "node-template"); err != nil {
		t.Fatal(err)
	}

	// c2 stays: c's person is still in the chain, and nothing goes.
	if _, err := d.submit(d.a, trusttest.Change{Kind: account.TransitionV2Revocation, Remove: []identity.DeviceID{d.c.ID}}); err != nil {
		t.Fatal(err)
	}
	if got := objectKinds(d.objects(pc)); len(got) != 3 {
		t.Fatalf("after removing one of two devices, c reads %v", got)
	}
	if records := d.records(); records["c-template"].Deleted {
		t.Fatal("c's record went while c2 remains")
	}
	if n := d.count("SELECT count(*) FROM node_departed_persons"); n != 0 {
		t.Fatalf("departed persons = %d", n)
	}
	before := d.records()

	// c2 goes: c's last record leaves the chain.
	if _, err := d.submit(d.c2, trusttest.Change{Kind: account.TransitionV2Revocation, Remove: []identity.DeviceID{d.c2.ID}}); err != nil {
		t.Fatal(err)
	}
	got := objectKinds(d.objects(pc))
	if len(got) != 1 {
		t.Fatalf("c reads %v after departing; want only the scope-visible comment", got)
	}
	kept, ok := got["comment/"+pc]
	if !ok || kept.Owner != pc || kept.Revision != strconv.FormatUint(comment.Revision, 10) || kept.Deleted || len(kept.Payload) == 0 {
		t.Fatalf("comment = %+v; want it kept, owned by c's person (former member)", kept)
	}
	if _, ok := objectKinds(d.objects(pd))["pin/"+pd]; !ok {
		t.Fatal("d's pin went with c")
	}
	if n := d.count("SELECT count(*) FROM node_conversation_objects WHERE owner=$1 AND visibility='owner'", pc); n != 0 {
		t.Fatalf("c's owner-only objects left = %d", n)
	}
	if n := d.count("SELECT count(*) FROM node_conversation_object_operations WHERE writer=$1", pc); n != 0 {
		t.Fatalf("c's operations left = %d", n)
	}
	after := d.records()
	if record := after["c-template"]; !record.Deleted || record.Payload != nil || record.Revision <= before["c-template"].Revision {
		t.Fatalf("c's record = %+v; want a new tombstone", record)
	}
	for _, id := range []string{"d-template", "node-template"} {
		if after[id].Deleted || after[id].Revision != before[id].Revision {
			t.Fatalf("%s = %+v, before %+v", id, after[id], before[id])
		}
	}
	if n := d.count("SELECT count(*) FROM node_departed_persons WHERE person=$1", pc); n != 1 {
		t.Fatalf("departed rows for c = %d", n)
	}

	// A request admitted against the older head writes nothing for c.
	if _, err := d.object(d.c2, "late-pin", "pin", convobjects.VisibilityOwner, ""); !errors.Is(err, convobject.ErrUnauthorized) {
		t.Fatalf("late conversation-object write = %v", err)
	}
	if _, err := d.record(d.c2, pc, "late-template", "late-template"); !errors.Is(err, userrecord.ErrDeparted) {
		t.Fatalf("late record write = %v", err)
	}

	// Applying the departure again removes nothing more.
	tx, err := d.database.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	again, err := d.repository.ApplyPersonChange(ctx, tx, d.accountID, []string{d.person(d.a), pd}, []string{pc})
	if err != nil || again != (nodepostgres.DepartureResult{}) {
		t.Fatalf("re-run = %+v, %v", again, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if rerun := d.records(); rerun["c-template"].Revision != after["c-template"].Revision {
		t.Fatalf("re-run moved the tombstone: %+v", rerun["c-template"])
	}

	// The admin admits a new device for c's person: c is back, with none of
	// the old private data, and may write again.
	c3 := trusttest.NewDevice(d.c.PersonID, "ios", account.RoleMember)
	d.join(d.a, c3, "iPhone")
	if n := d.count("SELECT count(*) FROM node_departed_persons"); n != 0 {
		t.Fatalf("departed rows after re-admission = %d", n)
	}
	for key := range objectKinds(d.objects(pc)) {
		if key != "comment/"+pc {
			t.Fatalf("re-admitted c reads %s", key)
		}
	}
	if record := d.records()["c-template"]; !record.Deleted || record.Payload != nil {
		t.Fatalf("re-admitted c reads its old record %+v", record)
	}
	if _, err := d.object(c3, "c3-pin", "pin", convobjects.VisibilityOwner, ""); err != nil {
		t.Fatalf("re-admitted write = %v", err)
	}
}

// TestLiveDepartureRollsBackWithItsHead: when the person effects fail, the
// head stays and so does the departing person's data.
func TestLiveDepartureRollsBackWithItsHead(t *testing.T) {
	d := newDepartureWorld(t)
	pc := d.person(d.c)
	if _, err := d.object(d.c, "c-pin", "pin", convobjects.VisibilityOwner, ""); err != nil {
		t.Fatal(err)
	}
	store := d.store.(*PostgresStore)
	store.SetPersonEffects(func(ctx context.Context, tx pgx.Tx, change PersonChange) error {
		if _, err := d.repository.ApplyPersonChange(ctx, tx, d.accountID, departurePrincipals(change.Present), departurePrincipals(change.Departed)); err != nil {
			return err
		}
		return errors.New("refused after the deletes")
	})
	before, _ := d.head()
	if _, err := d.submit(d.a, trusttest.Change{Kind: account.TransitionV2Revocation, Remove: []identity.DeviceID{d.c.ID, d.c2.ID}}); err == nil {
		t.Fatal("the write succeeded")
	}
	if after, _ := d.head(); after.Revision != before.Revision {
		t.Fatalf("head moved to %d", after.Revision)
	}
	if n := d.count("SELECT count(*) FROM node_conversation_objects WHERE owner=$1", pc); n != 1 {
		t.Fatalf("c's objects = %d; want the pin kept", n)
	}
	if n := d.count("SELECT count(*) FROM node_departed_persons"); n != 0 {
		t.Fatalf("departed rows = %d", n)
	}
}

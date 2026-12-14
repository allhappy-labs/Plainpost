package userrecord

import (
	"crypto/sha256"
	"errors"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func device(t *testing.T) identity.DeviceID {
	t.Helper()
	id, err := identity.ParseDeviceID("20000000-0000-4000-8000-000000000802")
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestWriteValidation(t *testing.T) {
	ok := Write{OperationID: "op-1", Kind: KindMailRule, RecordID: "rule-1", Payload: []byte(`{"name":"x"}`), Device: device(t)}
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid write: %v", err)
	}
	tombstone := ok
	tombstone.Payload = nil
	if err := tombstone.Validate(); err != nil || !tombstone.Deleting() {
		t.Fatalf("delete: %v", err)
	}
	for name, mutate := range map[string]func(*Write){
		"bad kind":      func(w *Write) { w.Kind = "Rules" },
		"bad record id": func(w *Write) { w.RecordID = "a/b" },
		"empty op id":   func(w *Write) { w.OperationID = "" },
		"not json":      func(w *Write) { w.Payload = []byte("nope") },
		"json array":    func(w *Write) { w.Payload = []byte("[]") },
		"too large":     func(w *Write) { w.Payload = []byte(`{"x":"` + strings.Repeat("a", MaxPayloadBytes) + `"}`) },
		"zero device":   func(w *Write) { w.Device = identity.DeviceID{} },
		"unknown scope": func(w *Write) { w.Scope = "team" },
		"revision past BIGINT": func(w *Write) {
			past := MaxRevision + 1
			w.ExpectedRevision = &past
		},
	} {
		write := ok
		mutate(&write)
		if err := write.Validate(); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
}

func TestEveryPlannedKindIsValid(t *testing.T) {
	for _, kind := range []string{KindMailRule, KindMailRuleApply, KindMailRuleStatus, KindTemplate, "future_thing.v12"} {
		if !ValidKind(kind) {
			t.Fatalf("%s rejected", kind)
		}
	}
}

func TestDigestSeparatesPutFromDelete(t *testing.T) {
	put := Write{OperationID: "op", Kind: KindTemplate, RecordID: "t", Payload: []byte(`{}`), Device: device(t)}
	del := put
	del.Payload = nil
	if put.Digest() == del.Digest() {
		t.Fatal("a put and a delete under one operation ID must not replay as each other")
	}
}

func TestOnlyRuleStatusIsNodeAuthored(t *testing.T) {
	if !NodeAuthored(KindMailRuleStatus) {
		t.Fatal("rule status must be Node-authored")
	}
	for _, kind := range []string{KindMailRule, KindMailRuleApply, KindTemplate, "future_thing.v12"} {
		if NodeAuthored(kind) {
			t.Fatalf("%s must stay device-writable", kind)
		}
	}
	// Validation alone does not gate authorship: the Node itself writes this kind.
	node := Write{OperationID: "op-1", Kind: KindMailRuleStatus, RecordID: "rule-1", Payload: []byte(`{}`), Device: device(t)}
	if err := node.Validate(); err != nil {
		t.Fatalf("node write of status kind rejected by Validate: %v", err)
	}
}

func TestReminderRecordKinds(t *testing.T) {
	if !ValidKind(KindReminderReturn) || !ValidKind(KindReminderSeen) {
		t.Fatal("not valid kinds")
	}
	if !NodeAuthored(KindReminderReturn) {
		t.Fatal("a device must not write a return")
	}
	if NodeAuthored(KindReminderSeen) {
		t.Fatal("devices write what they saw")
	}
	if !ValidKind(KindAutoDone) || NodeAuthored(KindAutoDone) {
		t.Fatal("auto_done.v1 is a device's record")
	}
}

func TestScopeAndExpectedRevision(t *testing.T) {
	zero, seven := uint64(0), uint64(7)
	base := Write{OperationID: "op", Kind: KindTemplate, RecordID: "t", Payload: []byte(`{}`), Device: device(t)}
	for _, scope := range []string{"", ScopeMember, ScopeTenant} {
		write := base
		write.Scope, write.ExpectedRevision = scope, &zero
		if err := write.Validate(); err != nil {
			t.Fatalf("scope %q: %v", scope, err)
		}
	}
	if !base.Expects(0) || !base.Expects(9) {
		t.Fatal("a write without an expected revision is last arrival wins")
	}
	expecting := base
	expecting.ExpectedRevision = &seven
	if !expecting.Expects(7) || expecting.Expects(0) || expecting.Expects(8) {
		t.Fatal("an expected revision matches only itself")
	}
	if tenant := (Write{Scope: ScopeTenant}); !tenant.Tenant() || (Write{Scope: ScopeMember}).Tenant() || base.Tenant() {
		t.Fatal("Tenant")
	}
	var err error = &RevisionConflict{}
	if !errors.Is(err, ErrRevisionConflict) || errors.Is(err, ErrConflict) {
		t.Fatal("a revision conflict is not an operation-ID conflict")
	}
}

// A write without the new members keeps its v1 digest (an operation stored before user_records_cas.v1 still
// replays); the scope and the expected revision each bind the operation ID to one request.
func TestDigestBindsScopeAndExpectedRevision(t *testing.T) {
	put := Write{OperationID: "op", Kind: KindTemplate, RecordID: "t", Payload: []byte(`{}`), Device: device(t)}
	v1 := put.Digest()
	if want := sha256.Sum256([]byte("Plainpost.NodeUserRecordWrite.v1\x00template.v1\x00t\x00P{}")); v1 != want {
		t.Fatal("the v1 digest changed: stored operations would no longer replay")
	}
	member := put
	member.Scope = ScopeMember
	if member.Digest() != v1 {
		t.Fatal("an explicit member scope is the default scope")
	}
	zero, one := uint64(0), uint64(1)
	seen := map[[32]byte]string{v1: "v1"}
	for name, w := range map[string]Write{
		"tenant":            {Scope: ScopeTenant},
		"expected 0":        {ExpectedRevision: &zero},
		"expected 1":        {ExpectedRevision: &one},
		"tenant expected 0": {Scope: ScopeTenant, ExpectedRevision: &zero},
	} {
		write := put
		write.Scope, write.ExpectedRevision = w.Scope, w.ExpectedRevision
		digest := write.Digest()
		if other, ok := seen[digest]; ok {
			t.Fatalf("%s and %s share a digest", name, other)
		}
		seen[digest] = name
	}
}

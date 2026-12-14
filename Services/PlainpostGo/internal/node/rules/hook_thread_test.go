package rules

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// The Node-only half of the rules tests: the ingest hook and the multi-mode tenant gate. Rule
// decoding and evaluation, and their vectors, are tested with the code in core/policy/rules.

// threadRecord is a Mute rule: a thread condition on the root's Message-ID.
func threadRecord(operator, value string) []byte {
	return []byte(fmt.Sprintf(`{"kind":"mail_rule.v1","id":"mute","name":"Muted: Plans","isEnabled":true,"scope":{"type":"allAccounts"},"conditions":[{"id":"c","field":"thread","operator":%q,"value":%q}],"actions":["skipInbox","suppressNotification"],"labelIDs":[],"createdAt":"2026-10-16T12:00:00Z","updatedAt":"2026-10-16T12:00:00Z"}`, operator, value))
}

// nodeTenantGate is one Node-only nodeTenantGates case of Protocol/mail-rules-v1 (Swift has no
// tenant lifecycle).
type nodeTenantGate struct {
	Name                string `json:"name"`
	SingleMode          bool   `json:"singleMode"`
	Lifecycle           string `json:"lifecycle"`
	LifecycleUnreadable bool   `json:"lifecycleUnreadable"`
	Expect              struct {
		RulesRun bool `json:"rulesRun"`
		Fails    bool `json:"fails"`
	} `json:"expect"`
}

func nodeTenantGateVectors(t *testing.T) []nodeTenantGate {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "Protocol", "mail-rules-v1", "fixtures", "rules-v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct {
		Kind            string           `json:"kind"`
		SchemaVersion   int              `json:"schemaVersion"`
		NodeTenantGates []nodeTenantGate `json:"nodeTenantGates"`
	}
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	if vectors.Kind != "mail-rules-v1.vectors" || vectors.SchemaVersion != 1 {
		t.Fatalf("unexpected vector file %q v%d", vectors.Kind, vectors.SchemaVersion)
	}
	return vectors.NodeTenantGates
}

// The ingest hook hands a rule the message's thread headers, so a reply from someone
// new in a muted conversation skips the Inbox.
func TestHookMatchesThreadRulesByMessageHeaders(t *testing.T) {
	store := &fakeHookStore{identity: "me@work.example", records: [][]byte{threadRecord("threadIs", "root@x.com")}}
	messages := []ingest.InboundMessage{
		{AccountID: testAccount, MailboxID: testLogical, MessageID: "m-reply", RFCMessageID: "<r1@z.com>", InReplyTo: []string{"<root@x.com>"}, From: "new@y.com", InInbox: true},
		{AccountID: testAccount, MailboxID: testLogical, MessageID: "m-other", RFCMessageID: "<o@z.com>", References: []string{"<o0@z.com>"}, From: "new@y.com", InInbox: true},
	}
	effects, err := (Hook{Store: store}).OnInbound(context.Background(), nil, messages)
	if err != nil {
		t.Fatal(err)
	}
	if !effects.SuppressNotification["m-reply"] || effects.SuppressNotification["m-other"] {
		t.Fatalf("SuppressNotification = %v; want only m-reply", effects.SuppressNotification)
	}
	for _, row := range store.inserted {
		if row.MessageID != "m-reply" {
			t.Fatalf("unexpected row %#v", row)
		}
	}
	if len(store.inserted) == 0 {
		t.Fatal("the reply in the muted thread got no skipInbox row")
	}
}

// The multi-mode ingest hook's lifecycle gate: rules.RunsForLifecycle decides, and the hook
// runs (or skips, or fails) a Mute rule on a reply in its thread accordingly.
func TestNodeTenantGateVectors(t *testing.T) {
	gates := nodeTenantGateVectors(t)
	if len(gates) == 0 {
		t.Fatal("no nodeTenantGates vectors")
	}
	for _, vector := range gates {
		var active func(context.Context) (bool, error)
		switch {
		case vector.SingleMode:
		case vector.LifecycleUnreadable:
			active = func(context.Context) (bool, error) { return false, errors.New("directory down") }
		default:
			lifecycle := tenant.Lifecycle(vector.Lifecycle)
			if !lifecycle.Valid() {
				t.Fatalf("%s: unknown lifecycle %q", vector.Name, vector.Lifecycle)
			}
			if got := RunsForLifecycle(lifecycle); got != vector.Expect.RulesRun {
				t.Errorf("%s: RunsForLifecycle(%q) = %t, want %t", vector.Name, lifecycle, got, vector.Expect.RulesRun)
			}
			active = func(context.Context) (bool, error) { return RunsForLifecycle(lifecycle), nil }
		}
		store := &fakeHookStore{identity: "me@work.example", records: [][]byte{threadRecord("threadIs", "root@x.com")}}
		messages := []ingest.InboundMessage{{AccountID: testAccount, MailboxID: testLogical, MessageID: "m", RFCMessageID: "<r@z.com>", InReplyTo: []string{"<root@x.com>"}, From: "new@y.com", InInbox: true}}
		effects, err := (Hook{Store: store, Active: active}).OnInbound(context.Background(), nil, messages)
		if vector.Expect.Fails {
			if err == nil {
				t.Errorf("%s: the hook let the batch commit", vector.Name)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", vector.Name, err)
		}
		ran := effects.SuppressNotification["m"] && len(store.inserted) > 0
		if ran != vector.Expect.RulesRun || (!ran && (len(store.inserted) != 0 || len(store.asked) != 0)) {
			t.Errorf("%s: rules ran = %t (effects %v, inserted %v, asked %v), want %t", vector.Name, ran, effects.SuppressNotification, store.inserted, store.asked, vector.Expect.RulesRun)
		}
	}
}

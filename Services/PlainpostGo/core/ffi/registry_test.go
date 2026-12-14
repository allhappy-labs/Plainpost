package ffi

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// P5-r0a: the read and bounds registries. Every read kind P4-e1 shipped is registered, each registered kind's Has
// recognises a request of its kind built from the schema (and no other kind's does), and a kind registered twice
// panics.
func TestReadRegistry(t *testing.T) {
	raw, err := os.ReadFile("../../../../Protocol/core-api-v1/core-api.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Defs map[string]map[string]any `json:"$defs"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	w := boundsWalker{defs: schema.Defs}
	var registered []string
	for _, spec := range readSpecs {
		registered = append(registered, spec.Kind)
		def := w.defs[strings.ToLower(spec.Kind[:1])+spec.Kind[1:]]
		if def == nil {
			t.Errorf("%s: no schema definition", spec.Kind)
			continue
		}
		data, err := json.Marshal(map[string]any{"request": w.instance(def)})
		if err != nil {
			t.Fatal(err)
		}
		var envelope api.RequestEnvelope
		if err := json.Unmarshal(data, &envelope); err != nil {
			t.Fatalf("%s: decode: %v", spec.Kind, err)
		}
		if got := readKind(envelope.Request); got != spec.Kind {
			t.Errorf("readKind(a %s) = %q", spec.Kind, got)
		}
		for _, other := range readSpecs {
			if other != spec && other.Has(envelope.Request) {
				t.Errorf("%s's Has accepts a %s", other.Kind, spec.Kind)
			}
		}
	}
	for _, kind := range []string{"MailboxPage", "MailboxCount", "UnreadCounts", "FolderUnreadCounts", "ThreadDetail",
		"MessageAccount", "ReadThread", "MessageAttachments", "Mailboxes", "MailSources", "ChangesSince", "TrimChanges"} {
		if !slices.Contains(registered, kind) {
			t.Errorf("%s isn't registered", kind)
		}
	}
	if readKind(api.Request{Ping: &api.Ping{}}) != "" {
		t.Error("Ping is a read kind")
	}
}

func TestRegistriesRefuseDuplicates(t *testing.T) {
	unsealRegistries(t) // so each case panics for its own reason, not the seal
	mustPanic := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s didn't panic", name)
			}
		}()
		fn()
	}
	existing := *readSpecs[0]
	mustPanic("a read kind registered twice", func() { registerRead(existing) })
	mustPanic("a read kind without Answer", func() {
		registerRead(readSpec{Kind: "NotAKind", Has: func(api.Request) bool { return false }})
	})
	mustPanic("bounds without a kind", func() { registerBounds("", func(api.Request, *bounds) {}) })
	if len(readSpecsByKind) != len(readSpecs) {
		t.Fatalf("a refused registration changed the registry: %d kinds, %d specs", len(readSpecsByKind), len(readSpecs))
	}
}

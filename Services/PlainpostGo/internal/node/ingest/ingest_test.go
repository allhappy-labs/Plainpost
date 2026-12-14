package ingest

import (
	"context"
	"testing"
)

type namedHook struct{ name string }

func (h namedHook) Name() string { return h.name }
func (h namedHook) OnInbound(context.Context, Tx, []InboundMessage) (Effects, error) {
	return Effects{}, nil
}

func TestRegistryKeepsOrderAndRejectsDuplicates(t *testing.T) {
	registry := NewRegistry()
	registry.Register(namedHook{"rules"})
	registry.Register(namedHook{"follow_up"})
	if hooks := registry.Hooks(); len(hooks) != 2 || hooks[0].Name() != "rules" {
		t.Fatalf("hooks = %v", hooks)
	}
	defer func() {
		if recover() == nil {
			t.Fatal("duplicate hook registered")
		}
	}()
	registry.Register(namedHook{"rules"})
}

package enrollment

import (
	"context"
	"strings"
	"sync"
	"testing"
)

type memoryInstallationState struct {
	mu              sync.Mutex
	state           InstallationState
	commits         int
	initializations int
	reads           int
}

func (store *memoryInstallationState) LoadOrInitialize(context.Context) (InstallationState, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.initializations++
	return cloneState(store.state), nil
}

func (store *memoryInstallationState) Load(context.Context) (InstallationState, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.reads++
	return cloneState(store.state), nil
}

func (store *memoryInstallationState) BindBootstrap(_ context.Context, revision uint64, binding BootstrapState) (InstallationState, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	next, changed, err := bindBootstrapInstallationState(store.state, revision, binding)
	if err != nil {
		return InstallationState{}, err
	}
	if changed {
		store.state = next
	}
	return cloneState(store.state), nil
}

func cloneState(value InstallationState) InstallationState {
	result := value
	result.Active = cloneActive(value.Active)
	result.Bootstrap = cloneBootstrap(value.Bootstrap)
	return result
}

func TestCanonicalEndpointRejectsNonTailscaleAndAmbiguousForms(t *testing.T) {
	for _, endpoint := range []string{
		"https://NODE.tailnet.ts.net:8443", "https://node.tailnet.ts.net.:8443", "https://node.tailnet.ts.net:0",
		"https://127.0.0.1:8443", "https://node.tailnet.ts.net:8443/path", "https://node.tailnet.ts.net:8443?x=y",
		"https://user@node.tailnet.ts.net:8443", "http://node.tailnet.ts.net:8443",
		"https://.ts.net:8443", "https://a..tailnet.ts.net:8443", "https://bad_name.tailnet.ts.net:8443",
		"https://-node.tailnet.ts.net:8443", "https://node-.tailnet.ts.net:8443", "https://nø​de.tailnet.ts.net:8443",
		"https://" + strings.Repeat("a", 64) + ".tailnet.ts.net:8443",
		"https://" + strings.Repeat("a.", 125) + "ts.net:8443",
	} {
		if _, err := CanonicalEndpoint(endpoint); err == nil {
			t.Fatalf("CanonicalEndpoint(%q) accepted", endpoint)
		}
	}
}

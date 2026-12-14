package ffi

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

func registrySchema(t *testing.T) boundsWalker {
	t.Helper()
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
	return boundsWalker{defs: schema.Defs}
}

// Together with TestVectorCoreAPICalls (the table over calls.json and every calls-*.json),
// this catches omitted/mis-keyed handlers even for kinds that have no call fixture yet.
func TestRequestRegistry(t *testing.T) {
	w := registrySchema(t)
	seen := map[string]bool{}
	for _, variant := range w.defs["request"]["oneOf"].([]any) {
		def := w.defs[strings.TrimPrefix(variant.(map[string]any)["$ref"].(string), "#/$defs/")]
		instance := w.instance(def)
		kind := instance.(map[string]any)["kind"].(string)
		t.Run(kind, func(t *testing.T) {
			raw, err := json.Marshal(instance)
			if err != nil {
				t.Fatal(err)
			}
			var request api.Request
			if err := json.Unmarshal(raw, &request); err != nil {
				t.Fatal(err)
			}
			var matches []string
			for _, spec := range submitSpecs {
				if spec.Has(request) {
					matches = append(matches, spec.Kind)
				}
			}
			for _, spec := range readSpecs {
				if spec.Has(request) {
					matches = append(matches, spec.Kind)
				}
			}
			if !reflect.DeepEqual(matches, []string{kind}) {
				t.Fatalf("registered handlers = %v, want exactly %s", matches, kind)
			}
			if spec := submitSpecsByKind[kind]; spec != nil && submitKind(request) != kind {
				t.Fatalf("submitKind = %q, want %s", submitKind(request), kind)
			}
			seen[kind] = true
		})
	}
	if len(seen) != len(submitSpecsByKind)+len(readSpecsByKind) {
		t.Fatalf("%d schema kinds, %d submit and %d read registrations", len(seen), len(submitSpecsByKind), len(readSpecsByKind))
	}
}

func TestHostRequestRegistry(t *testing.T) {
	w := registrySchema(t)
	variants := w.defs["hostRequest"]["oneOf"].([]any)
	if len(variants) != len(hostRequestsByKind) {
		t.Fatalf("%d host kinds, %d registrations", len(variants), len(hostRequestsByKind))
	}
	for _, variant := range variants {
		name := strings.TrimPrefix(variant.(map[string]any)["$ref"].(string), "#/$defs/")
		instance := w.instance(w.defs[name])
		kind := instance.(map[string]any)["kind"].(string)
		t.Run(kind, func(t *testing.T) {
			raw, _ := json.Marshal(instance)
			var request api.HostRequest
			if err := json.Unmarshal(raw, &request); err != nil {
				t.Fatal(err)
			}
			spec := hostRequestsByKind[hostRequestKind(request)]
			if spec == nil || spec.Kind != kind {
				t.Fatalf("hostRequestKind = %q, want %s", hostRequestKind(request), kind)
			}
			for _, other := range hostRequests {
				if other != spec && other.Has(request) {
					t.Fatalf("%s also matches %s", other.Kind, kind)
				}
			}
			for _, resultVariant := range w.defs["hostResult"]["oneOf"].([]any) {
				resultDef := strings.TrimPrefix(resultVariant.(map[string]any)["$ref"].(string), "#/$defs/")
				data, _ := json.Marshal(w.instance(w.defs[resultDef]))
				var result api.HostResult
				if err := json.Unmarshal(data, &result); err != nil {
					t.Fatal(err)
				}
				if spec.HasResult(result) != (resultDef == name+"Result") {
					t.Errorf("%s accepts %s = %v", kind, resultDef, spec.HasResult(result))
				}
			}
			// Exercise the registered reply contract through the real host token path too.
			handle, _ := openCore(t, nil, Host{})
			c := lookup(handle)
			resultRaw, _ := json.Marshal(w.instance(w.defs[name+"Result"]))
			c.host.Request = func(_ []byte, token uint64) {
				HostReply(handle, token, append(append([]byte(`{"ok":true,"result":`), resultRaw...), '}'))
			}
			if _, err := c.askHost(request); err != nil {
				t.Fatal(err)
			}
			c.host.Request = func(_ []byte, token uint64) {
				HostReply(handle, token, []byte(`{"ok":true,"result":{"kind":"DebugEchoResult","text":"wrong"}}`))
			}
			if kind == api.HostDebugEchoKind {
				c.host.Request = func(_ []byte, token uint64) { HostReply(handle, token, []byte(`{"ok":true}`)) }
			}
			_, err := c.askHost(request)
			var known coreErr
			if !errors.As(err, &known) || known.code != api.CoreErrorCodeHostFailed || known.message != "the host answered "+kind+" without a "+kind+"Result" {
				t.Fatalf("wrong result: %v", err)
			}
		})
	}
}

func TestLifecycleAndRunForParticipants(t *testing.T) {
	// No tests in this package run in parallel. Restore init-only registries after each test.
	unsealRegistries(t)
	oldHooks, oldRuns := lifecycleHooks, runForParticipants
	t.Cleanup(func() { lifecycleHooks, runForParticipants = oldHooks, oldRuns })
	if oldHooks[0].Name != "sync" || oldRuns[0].Name != "sync" {
		t.Fatal("sync must register first")
	}
	lifecycleHooks = append([]lifecycleHook(nil), oldHooks...)
	runForParticipants = append([]runForParticipant(nil), oldRuns...)
	var order []string
	var syncedState int32
	lifecycleHooks[0].Notify = func(c *core, state int32) func() {
		wait := oldHooks[0].Notify(c, state) // run the real sync Suspend/Resume
		syncedState = state
		order = append(order, "sync lifecycle")
		return wait
	}
	waitStarted, releaseWait := make(chan struct{}), make(chan struct{})
	registerLifecycleHook(lifecycleHook{Name: "fake", Notify: func(c *core, state int32) func() {
		if syncedState != state || order[len(order)-1] != "sync lifecycle" {
			t.Error("second participant notified before sync")
		}
		order = append(order, "fake lifecycle")
		if state == LifecycleTerminating {
			return func() { close(waitStarted); <-releaseWait }
		}
		return nil
	}})
	var syncDeadline time.Time
	runForParticipants[0].Run = func(c *core, ctx context.Context, deadline time.Time) error {
		err := oldRuns[0].Run(c, ctx, deadline) // run the real sync window
		syncDeadline = deadline
		order = append(order, "sync RunFor")
		return err
	}
	registerRunForParticipant(runForParticipant{Name: "fake", Run: func(c *core, ctx context.Context, deadline time.Time) error {
		if !deadline.Equal(syncDeadline) || order[len(order)-1] != "sync RunFor" || ctx == nil {
			t.Error("second participant didn't run after sync with the same deadline/context")
		}
		order = append(order, "fake RunFor")
		return nil
	}})
	w := newAccountWorld(t, nil)
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseWait) }) }
	t.Cleanup(release)
	for _, state := range []int32{LifecycleSuspending, LifecycleForeground, LifecycleBackground, LifecycleTerminating} {
		Lifecycle(w.handle, state)
	}
	Lifecycle(w.handle, 99) // unknown states must not notify hooks
	<-waitStarted           // Lifecycle returned while the hook's wait is still blocked
	w.ok(w.submit(`{"kind":"RunFor","deadlineMs":1000}`))
	want := []string{"sync lifecycle", "fake lifecycle", "sync lifecycle", "fake lifecycle", "sync lifecycle", "fake lifecycle", "sync lifecycle", "fake lifecycle", "sync RunFor", "fake RunFor"}
	if !reflect.DeepEqual(order, want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
	closed := make(chan struct{})
	go func() { Close(w.handle); close(closed) }()
	select {
	case <-closed:
		t.Error("Close didn't wait for the lifecycle hook")
	case <-time.After(20 * time.Millisecond):
	}
	release()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close didn't finish after the lifecycle wait")
	}
}

func TestNewRegistriesRejectInvalidRegistrations(t *testing.T) {
	unsealRegistries(t) // so each case panics for its own reason, not the seal
	for name, register := range map[string]func(){
		"duplicate submit":    func() { registerSubmit(*submitSpecs[0]) },
		"empty submit":        func() { registerSubmit(submitSpec{}) },
		"duplicate host":      func() { registerHostRequest(*hostRequests[0]) },
		"empty host":          func() { registerHostRequest(hostRequestSpec{}) },
		"duplicate lifecycle": func() { registerLifecycleHook(lifecycleHooks[0]) },
		"empty lifecycle":     func() { registerLifecycleHook(lifecycleHook{}) },
		"duplicate RunFor":    func() { registerRunForParticipant(runForParticipants[0]) },
		"empty RunFor":        func() { registerRunForParticipant(runForParticipant{}) },
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("invalid registration didn't panic")
				}
			}()
			register()
		})
	}
}

func TestRunForParticipantsKeepFirstErrorAndCancellation(t *testing.T) {
	unsealRegistries(t)
	old := runForParticipants
	t.Cleanup(func() { runForParticipants = old })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	deadline := time.Now().Add(time.Second)
	first, second := errors.New("first"), errors.New("second")
	var visited []string
	runForParticipants = nil
	registerRunForParticipant(runForParticipant{Name: "first", Run: func(_ *core, got context.Context, until time.Time) error {
		if got != ctx || !until.Equal(deadline) {
			t.Error("first participant got a different context or deadline")
		}
		visited = append(visited, "first")
		cancel()
		return first
	}})
	registerRunForParticipant(runForParticipant{Name: "second", Run: func(_ *core, got context.Context, until time.Time) error {
		if got != ctx || !until.Equal(deadline) || got.Err() != context.Canceled {
			t.Error("second participant didn't get the shared deadline and cancellation")
		}
		visited = append(visited, "second")
		return second
	}})
	if err := new(core).runFor(ctx, deadline); err != first || !reflect.DeepEqual(visited, []string{"first", "second"}) {
		t.Fatalf("RunFor returned %v after %v", err, visited)
	}
}

// A Concurrent participant runs for the whole window alongside the ordered ones (P6-j: the jobs loop doesn't wait
// for sync), and runFor waits for it; the first error is still by registration order.
func TestRunForConcurrentParticipantRunsAlongside(t *testing.T) {
	unsealRegistries(t)
	old := runForParticipants
	t.Cleanup(func() { runForParticipants = old })
	runForParticipants = nil
	started := make(chan struct{})
	finished := false
	registerRunForParticipant(runForParticipant{Name: "ordered", Run: func(*core, context.Context, time.Time) error {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Error("the concurrent participant didn't start while the ordered one ran")
		}
		return errors.New("ordered")
	}})
	registerRunForParticipant(runForParticipant{Name: "alongside", Concurrent: true, Run: func(*core, context.Context, time.Time) error {
		close(started)
		time.Sleep(20 * time.Millisecond)
		finished = true
		return errors.New("alongside")
	}})
	if err := new(core).runFor(context.Background(), time.Now().Add(time.Second)); err == nil || err.Error() != "ordered" || !finished {
		t.Fatalf("runFor = %v, finished %v", err, finished)
	}
}

// unsealRegistries lets a test register after an earlier test's Open sealed the registries, and reseals them
// afterwards. No tests in this package run in parallel.
func unsealRegistries(t *testing.T) {
	t.Helper()
	was := registriesSealed.Swap(false)
	t.Cleanup(func() { registriesSealed.Store(was) })
}

// panicMessage runs register and returns its panic value as a string ("" when it didn't panic).
func panicMessage(register func()) (message string) {
	defer func() {
		if r := recover(); r != nil {
			message, _ = r.(string)
			if message == "" {
				message = "non-string panic"
			}
		}
	}()
	register()
	return ""
}

// P6-a0 review: registries are sealed by the first Open, so a late registration panics instead of racing the
// lock-free reads of every open core.
func TestRegistriesSealOnFirstOpen(t *testing.T) {
	unsealRegistries(t)
	oldSubmits, oldSubmitIndex := submitSpecs, submitSpecsByKind
	oldHosts, oldHostIndex := hostRequests, hostRequestsByKind
	oldReads, oldReadIndex := readSpecs, readSpecsByKind
	oldHooks, oldRuns, oldBounds := lifecycleHooks, runForParticipants, boundsChecks
	t.Cleanup(func() {
		submitSpecs, submitSpecsByKind = oldSubmits, oldSubmitIndex
		hostRequests, hostRequestsByKind = oldHosts, oldHostIndex
		readSpecs, readSpecsByKind = oldReads, oldReadIndex
		lifecycleHooks, runForParticipants, boundsChecks = oldHooks, oldRuns, oldBounds
	})
	submitSpecsByKind = maps.Clone(oldSubmitIndex)
	hostRequestsByKind = maps.Clone(oldHostIndex)
	readSpecsByKind = maps.Clone(oldReadIndex)
	lifecycleHooks = slices.Clone(oldHooks)
	runForParticipants = slices.Clone(oldRuns)
	boundsChecks = slices.Clone(oldBounds)
	never := func(api.Request) bool { return false }
	registrations := map[string]func(){
		"registerSubmit": func() {
			registerSubmit(submitSpec{Kind: "LateSubmit", Has: never,
				Answer: func(*core, context.Context, api.Request, bool) api.ResponseEnvelope { return api.ResponseEnvelope{} }})
		},
		"registerHostRequest": func() {
			registerHostRequest(hostRequestSpec{Kind: "LateHost", Has: func(api.HostRequest) bool { return false },
				HasResult: func(api.HostResult) bool { return false }})
		},
		"registerRead": func() {
			registerRead(readSpec{Kind: "LateRead", Has: never, Direct: oldReads[0].Direct, Answer: oldReads[0].Answer,
				AnswerFiles: oldReads[0].AnswerFiles, WriterAnswer: oldReads[0].WriterAnswer})
		},
		"registerBounds": func() { registerBounds("lateBounds", func(api.Request, *bounds) {}) },
		"registerLifecycleHook": func() {
			registerLifecycleHook(lifecycleHook{Name: "late", Notify: func(*core, int32) func() { return nil }})
		},
		"registerRunForParticipant": func() {
			registerRunForParticipant(runForParticipant{Name: "late",
				Run: func(*core, context.Context, time.Time) error { return nil }})
		},
	}
	// Before any Open these registrations are valid: unsealed, they succeed.
	for name, register := range registrations {
		if message := panicMessage(register); message != "" {
			t.Fatalf("%s before Open panicked: %s", name, message)
		}
	}
	if handle := Open([]byte(`{}`), Host{}); handle > 0 {
		Close(handle)
	}
	if !registriesSealed.Load() {
		t.Fatal("Open didn't seal the registries")
	}
	for name, register := range registrations {
		if message := panicMessage(register); !strings.Contains(message, name+": registries are sealed") {
			t.Errorf("%s after Open: panic = %q, want the sealed refusal", name, message)
		}
	}
}

// P6-a0 review: a kind is either a read or a submit, never both, whichever registers first.
func TestSubmitAndReadKindsAreDisjoint(t *testing.T) {
	unsealRegistries(t)
	if len(readSpecs) == 0 || len(submitSpecs) == 0 {
		t.Fatal("expected registered read and submit kinds")
	}
	read, submit := *readSpecs[0], *submitSpecs[0]
	if message := panicMessage(func() { registerSubmit(submitSpec{Kind: read.Kind, Has: read.Has, Answer: submit.Answer}) }); !strings.Contains(message, "registerSubmit: "+read.Kind+" is already a read kind") {
		t.Errorf("submit reusing read kind %s: panic = %q", read.Kind, message)
	}
	readAsSubmit := read
	readAsSubmit.Kind = submit.Kind
	if message := panicMessage(func() { registerRead(readAsSubmit) }); !strings.Contains(message, "registerRead: "+submit.Kind+" is already a submit kind") {
		t.Errorf("read reusing submit kind %s: panic = %q", submit.Kind, message)
	}
	if submitSpecsByKind[read.Kind] != nil || readSpecsByKind[submit.Kind] != nil {
		t.Fatal("a refused registration changed a registry")
	}
	for kind := range submitSpecsByKind {
		if readSpecsByKind[kind] != nil {
			t.Errorf("%s is registered as both a read and a submit", kind)
		}
	}
}

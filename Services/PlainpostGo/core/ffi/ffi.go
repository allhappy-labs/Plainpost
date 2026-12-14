// Package ffi is the mail core's C ABI logic in plain Go (Spec A, A2): handles, request
// dispatch, submitted requests answered by CallResult events, host requests and their
// replies, lifecycle, and panic recovery. It has no cgo: core/cmd/libplainpostcore is the
// only package that exports C symbols, and it is a thin wrapper over this package, so the
// whole ABI is tested here with plain `go test`.
//
// Messages are JSON typed by Protocol/core-api-v1 (generated into core/api). Every entry
// point recovers a panic into an error result (or, where there's no result, nothing) plus a
// CoreFault event that carries the Go stack.
package ffi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/bootstrapkeys"
	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/internal/safego"
)

// APIVersion is the core-api-v1 version this core speaks: Config.apiVersion must equal it.
const APIVersion = api.ConfigAPIVersionMaximum

// Open's failure results (a handle is always > 0).
const (
	OpenInvalidConfig      int64 = -1
	OpenAPIVersionMismatch int64 = -2
	OpenDataDirUnusable    int64 = -3
	// OpenStoreUnusable: a writer's store can't be opened: another writer holds it, it is busy, or it couldn't
	// be moved aside or created (R4 go-core 9, M4). Config.resetStore is the way out a host can offer.
	OpenStoreUnusable int64 = -4
	OpenPanic         int64 = -99
)

// Lifecycle states (pp_core_lifecycle).
const (
	LifecycleForeground  int32 = 0
	LifecycleBackground  int32 = 1
	LifecycleSuspending  int32 = 2
	LifecycleTerminating int32 = 3
)

// CrashFileName is the file under Config.dataDir that receives the Go runtime's own
// traceback of a fatal error (debug.SetCrashOutput, Spec A9). The host reads it on the next
// launch: the OS crash report stops at Go's stack switch. A reader core has its own file,
// because on the Mac the app's reader and the service's writer share a data directory, and an
// opener with Config.crashFileTag (a third party on an app's directory: the Mac's plainpost CLI)
// has its own too (core-crash-<tag>.txt), so it never truncates or collects the app's (FFI-3).
func CrashFileName(role api.CoreRole, tag string) string {
	switch {
	case tag != "":
		return "core-crash-" + tag + ".txt"
	case role == api.CoreRoleReader:
		return "core-crash-reader.txt"
	}
	return "core-crash.txt"
}

// crashFileTagPattern is Config.crashFileTag's form; "reader" and "previous" would name another opener's file.
var crashFileTagPattern = regexp.MustCompile(`^[a-z][a-z0-9]{0,15}$`)

// openTailHook runs at the end of a successful Open, before it returns the handle (tests: a panic there).
var openTailHook func()

const (
	defaultMemoryLimit = 150 << 20
	defaultHostTimeout = 10 * time.Second
)

// Host is how the core reaches its host. Both functions are called on Go-owned goroutines and
// must not block: the bytes are valid only during the call, so the host copies them.
type Host struct {
	// Event receives one eventEnvelope.
	Event func(event []byte)
	// Request receives one hostRequest; the host answers it once with HostReply(token, …).
	Request func(request []byte, token uint64)
}

type core struct {
	config      api.Config
	host        Host
	hostTimeout time.Duration
	ctx         context.Context
	cancel      context.CancelFunc

	// stateMu guards closed and every inflight.Add: an entry point enters (checks closed and
	// Adds) under it, and Close sets closed under it, so once Close holds the lock no new work
	// starts, and inflight.Wait sees every entry that did.
	stateMu  sync.Mutex
	closed   bool
	inflight sync.WaitGroup // entry points running, submitted requests, background GC

	gcRunning atomic.Bool // a lifecycle GC is under way; another background doesn't start a second

	emitMu sync.Mutex // orders events: seq is assigned and delivered under it
	seq    int64

	repliesMu sync.Mutex
	replies   map[uint64]chan []byte
	nextToken atomic.Uint64

	provider providerDeps
	fixtures smtpFixtures // DebugStartSMTPFixture servers
	http     httpFixtures // DebugStartHTTPFixture servers
	// accounts is the device's registered accounts and their credentials (RegisterAccount, decision 12).
	accounts *accounts.Engine
	// sync is the core's store and, on a writer, the device sync engine (P4-c).
	sync syncDeps
	// jobs is the core's wake group and its local job runner's loop (P6-j, submit_jobs.go).
	jobs jobsDeps
	// autoDone is the wake group's Auto Done loop (auto_done.go).
	autoDone autoDoneState
	// reminders is the wake group's RemindersChanged coalescer (reminders_changed.go).
	reminders remindersState
	// sendAndDone is the wake group's Send & Done loop (send_and_done.go).
	sendAndDone sendAndDoneState

	// submits are the submitted requests still running, by callID: CancelSubmit cancels one.
	submitsMu sync.Mutex
	submits   map[uint64]*submitted

	// actionClock is DebugActionClock's time for the action executor and the agent grants (nil: the wall clock).
	actionClock atomic.Pointer[time.Time]
}

// submitted is one running submit's cancel.
type submitted struct{ cancel context.CancelFunc }

var (
	handles    sync.Map // int64 → *core
	nextHandle atomic.Int64
)

// Open starts a core from a Config and returns its handle (> 0), or one of the Open* codes.
//
// A panic past the core's making tears down whatever had started (its engine and goroutines, the store and its
// writer lock, the directory's registration, the providers), each step guarded, before Open answers OpenPanic: a
// retry finds the store free. The host still keeps its callback context alive on OpenPanic (a guarded step that
// failed may leave a goroutine that reaches it); on every other failure nothing that can call the host is left.
func Open(raw []byte, host Host) (handle int64) {
	var c *core
	defer func() {
		if r := recover(); r != nil {
			emitFault(host, "pp_core_open", r, "")
			if c != nil {
				c.shutdown(true)
				if handle > 0 {
					handles.Delete(handle)
				}
			}
			handle = OpenPanic
		}
	}()
	sealRegistries()
	var config api.Config
	if err := json.Unmarshal(raw, &config); err != nil || config.DataDir == "" || !config.Role.Known() {
		return OpenInvalidConfig
	}
	if validateConfig(config) != nil {
		return OpenInvalidConfig
	}
	if config.APIVersion != APIVersion {
		return OpenAPIVersionMismatch
	}
	if info, err := os.Stat(config.DataDir); err != nil || !info.IsDir() {
		return OpenDataDirUnusable
	}
	configureRuntime(config)
	prepareTmpDir(config.DataDir, config.Role, time.Now())
	ctx, cancel := context.WithCancel(context.Background())
	c = &core{config: config, host: host, hostTimeout: defaultHostTimeout, ctx: ctx, cancel: cancel,
		replies: map[uint64]chan []byte{}, provider: newProviderDeps(), submits: map[uint64]*submitted{}}
	c.jobs.deviceJobs = configDeviceJobs(config)     // CR-7: the runner's, the switcher's and the router's device jobs
	c.ctx = safego.WithFault(ctx, c.backgroundFault) // FFI-1: work started from the core's context reports its panics
	if config.DebugHooks != nil && *config.DebugHooks {
		c.http.install(&c.provider)
	}
	c.accounts = c.newAccounts()
	if config.HostTimeoutMs != nil {
		c.hostTimeout = time.Duration(*config.HostTimeoutMs) * time.Millisecond
	}
	c.joinDir() // before the store: a writer moving the file meanwhile makes this reader let go of it (dirCores)
	if err := c.openStore(); err != nil {
		emitLog(host, api.LogEventLevelError, "open: "+err.Error())
		c.shutdown(true) // nothing that can reach the host outlives the failed open
		return OpenStoreUnusable
	}
	c.loadAccounts() // CR-3: the writer's accounts come from its store
	handle = nextHandle.Add(1)
	handles.Store(handle, c)
	c.announceStore()
	c.resumeAccountDeletions() // CR-5: a deletion a crash interrupted finishes in the background
	if openTailHook != nil {
		openTailHook()
	}
	return handle
}

// configureRuntime applies the process-wide Go runtime settings (Spec A9). They're per
// process, not per handle: the last open wins, which is fine because a process opens one
// core (tests open several with the same settings).
func configureRuntime(config api.Config) {
	limit := int64(defaultMemoryLimit)
	if config.MemoryLimitBytes != nil && *config.MemoryLimitBytes > 0 {
		limit = *config.MemoryLimitBytes
	}
	debug.SetMemoryLimit(limit)
	// GOTRACEBACK=crash: a fatal error aborts with SIGABRT, so the OS still writes a crash
	// report, and the traceback names every goroutine.
	debug.SetTraceback("crash")
	file, err := os.OpenFile(filepath.Join(config.DataDir, CrashFileName(config.Role, deref(config.CrashFileTag))), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err == nil {
		_ = debug.SetCrashOutput(file, debug.CrashOptions{})
		_ = file.Close() // SetCrashOutput keeps its own duplicate of the descriptor
	}
}

// validateConfig enforces the schema's bounds that the generated decoder doesn't (Minimum,
// Maximum, MaxLength): a host timeout in milliseconds that overflows time.Duration, or a
// negative memory limit, is an invalid config, not a surprise later.
func validateConfig(config api.Config) error {
	if len(config.DataDir) > api.ConfigDataDirMaxLength {
		return fmt.Errorf("dataDir is over %d bytes", api.ConfigDataDirMaxLength)
	}
	if clients := config.OauthClients; clients != nil {
		for _, client := range []*api.OAuthClient{clients.Google, clients.Microsoft} {
			if client == nil {
				continue
			}
			if n := len([]rune(client.ClientID)); n < api.OAuthClientClientIDMinLength || n > api.OAuthClientClientIDMaxLength {
				return fmt.Errorf("an oauthClients clientID is outside %d…%d characters", api.OAuthClientClientIDMinLength, api.OAuthClientClientIDMaxLength)
			}
			if s := client.ClientSecret; s != nil {
				if n := len([]rune(*s)); n < api.OAuthClientClientSecretMinLength || n > api.OAuthClientClientSecretMaxLength {
					return fmt.Errorf("an oauthClients clientSecret is outside %d…%d characters", api.OAuthClientClientSecretMinLength, api.OAuthClientClientSecretMaxLength)
				}
			}
		}
	}
	if v := config.MemoryLimitBytes; v != nil && *v < api.ConfigMemoryLimitBytesMinimum {
		return fmt.Errorf("memoryLimitBytes %d is below %d", *v, api.ConfigMemoryLimitBytesMinimum)
	}
	if v := config.MaxReplyBytes; v != nil && (*v < api.ConfigMaxReplyBytesMinimum || *v > api.ConfigMaxReplyBytesMaximum) {
		return fmt.Errorf("maxReplyBytes %d is outside %d…%d", *v, api.ConfigMaxReplyBytesMinimum, api.ConfigMaxReplyBytesMaximum)
	}
	if v := config.HostTimeoutMs; v != nil && (*v < api.ConfigHostTimeoutMsMinimum || *v > api.ConfigHostTimeoutMsMaximum) {
		return fmt.Errorf("hostTimeoutMs %d is outside %d…%d", *v, api.ConfigHostTimeoutMsMinimum, api.ConfigHostTimeoutMsMaximum)
	}
	if v := config.NewMailWindowSeconds; v != nil && (*v < api.ConfigNewMailWindowSecondsMinimum || *v > api.ConfigNewMailWindowSecondsMaximum) {
		return fmt.Errorf("newMailWindowSeconds %d is outside %d…%d", *v, api.ConfigNewMailWindowSecondsMinimum, api.ConfigNewMailWindowSecondsMaximum)
	}
	if v := config.CrashFileTag; v != nil && (!crashFileTagPattern.MatchString(*v) || *v == "reader" || *v == "previous") {
		return fmt.Errorf("crashFileTag %q isn't 1–16 lowercase letters and digits, or names another opener's file", *v)
	}
	if v := config.ChannelActor; v != nil {
		if err := recordableActor(*v); err != nil {
			return fmt.Errorf("channelActor: %w", err)
		}
	}
	if len(config.DeviceJobs) > api.ConfigDeviceJobsMaxItems {
		return fmt.Errorf("deviceJobs has over %d kinds", api.ConfigDeviceJobsMaxItems)
	}
	if v := config.CentralOrigin; v != nil && (len(*v) < api.ConfigCentralOriginMinLength || len(*v) > api.ConfigCentralOriginMaxLength || !bootstrapkeys.ValidOrigin(*v)) {
		return fmt.Errorf("centralOrigin %q isn't a canonical https origin", *v)
	}
	return nil
}

// validateRequest enforces the request envelope's bounds the generated decoder doesn't.
func validateRequest(envelope api.RequestEnvelope) error {
	if v := envelope.TraceID; v != nil && len([]rune(*v)) > api.RequestEnvelopeTraceIDMaxLength {
		return fmt.Errorf("traceID is over %d characters", api.RequestEnvelopeTraceIDMaxLength)
	}
	request := envelope.Request
	if r := request.DebugFatalError; r != nil && r.DelayMs != nil &&
		(*r.DelayMs < api.DebugFatalErrorDelayMsMinimum || *r.DelayMs > api.DebugFatalErrorDelayMsMaximum) {
		return fmt.Errorf("delayMs %d is outside %d…%d", *r.DelayMs, api.DebugFatalErrorDelayMsMinimum, api.DebugFatalErrorDelayMsMaximum)
	}
	if r := request.DebugHostEcho; r != nil && len([]rune(r.Text)) > api.DebugHostEchoTextMaxLength {
		return fmt.Errorf("text is over %d characters", api.DebugHostEchoTextMaxLength)
	}
	if r := request.RunFor; r != nil && (r.DeadlineMs < api.RunForDeadlineMsMinimum || r.DeadlineMs > api.RunForDeadlineMsMaximum) {
		return fmt.Errorf("deadlineMs %d is outside %d…%d", r.DeadlineMs, api.RunForDeadlineMsMinimum, api.RunForDeadlineMsMaximum)
	}
	if r := request.Checkpoint; r != nil && (r.WaitMs < api.CheckpointWaitMsMinimum || r.WaitMs > api.CheckpointWaitMsMaximum) {
		return fmt.Errorf("waitMs %d is outside %d…%d", r.WaitMs, api.CheckpointWaitMsMinimum, api.CheckpointWaitMsMaximum)
	}
	if err := validateStoreRequest(request); err != nil {
		return err
	}
	return validateNetworkRequest(request)
}

func lookup(handle int64) *core {
	value, ok := handles.Load(handle)
	if !ok {
		return nil
	}
	return value.(*core)
}

// enter finds an open core and counts one unit of work on it, which the caller ends with
// c.inflight.Done(). It's nil for an unknown handle or a core Close has begun closing.
func enter(handle int64) *core {
	c := lookup(handle)
	if c == nil {
		return nil
	}
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	if c.closed {
		return nil
	}
	c.inflight.Add(1)
	return c
}

// closing is whether Close has begun on c.
func (c *core) closing() bool {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	return c.closed
}

// Call answers one bounded request synchronously with a responseEnvelope. It never waits on
// the network or the host.
func Call(handle int64, raw []byte) (out []byte) {
	c := enter(handle)
	if c == nil {
		return failure(api.CoreErrorCodeClosed, "no open core has this handle")
	}
	defer c.inflight.Done()
	traceID := ""
	defer func() {
		if r := recover(); r != nil {
			c.fault("pp_core_call", r, traceID)
			out = failure(api.CoreErrorCodePanic, fmt.Sprintf("panic: %v", r))
		}
	}()
	envelope, err := decodeRequest(raw)
	if err != nil {
		return failure(api.CoreErrorCodeInvalidRequest, err.Error())
	}
	if err := validateRequest(envelope); err != nil {
		return failure(api.CoreErrorCodeInvalidRequest, err.Error())
	}
	traceID = deref(envelope.TraceID)
	return c.boundedReply(envelope.Request, c.storeCorruptResponse(c.dispatch(nil, envelope, false)), traceID)
}

// Submit runs one request on its own goroutine and answers with a CallResult event carrying
// callID. A request submitted to an unknown or closed handle has nowhere to answer and is
// dropped.
func Submit(handle int64, callID uint64, raw []byte) {
	c := enter(handle)
	if c == nil {
		return
	}
	started := false
	defer func() { // the goroutine owns the entry once it starts; until then this does
		if r := recover(); r != nil {
			c.fault("pp_core_submit", r, "")
			c.emit(callResult(callID, errorResponse(api.CoreErrorCodePanic, fmt.Sprintf("panic: %v", r))))
		}
		if !started {
			c.inflight.Done()
		}
	}()
	request := append([]byte(nil), raw...)
	// The request's context is registered before Submit returns, so a CancelSubmit the host sends
	// after pp_core_submit returned always finds it.
	ctx, cancel := context.WithCancel(c.ctx)
	entry := c.registerSubmit(callID, cancel)
	started = true
	go func() {
		defer c.inflight.Done()
		defer c.unregisterSubmit(callID, entry)
		traceID := ""
		defer func() {
			if r := recover(); r != nil {
				c.fault("pp_core_submit", r, traceID)
				c.emit(callResult(callID, errorResponse(api.CoreErrorCodePanic, fmt.Sprintf("panic: %v", r))))
			}
		}()
		envelope, err := decodeRequest(request)
		if err == nil {
			err = validateRequest(envelope)
		}
		if err != nil {
			c.emit(callResult(callID, errorResponse(api.CoreErrorCodeInvalidRequest, err.Error())))
			return
		}
		traceID = deref(envelope.TraceID)
		c.emitCallResult(callID, envelope.Request, c.dispatch(ctx, envelope, true), traceID)
	}()
}

func (c *core) registerSubmit(callID uint64, cancel context.CancelFunc) *submitted {
	entry := &submitted{cancel: cancel}
	c.submitsMu.Lock()
	defer c.submitsMu.Unlock()
	c.submits[callID] = entry // a host reusing a running callID cancels only the newer one
	return entry
}

func (c *core) unregisterSubmit(callID uint64, entry *submitted) {
	entry.cancel()
	c.submitsMu.Lock()
	defer c.submitsMu.Unlock()
	if c.submits[callID] == entry {
		delete(c.submits, callID)
	}
}

// cancelSubmit cancels a running submit's context; an unknown or finished callID is a no-op.
func (c *core) cancelSubmit(callID uint64) {
	c.submitsMu.Lock()
	entry := c.submits[callID]
	c.submitsMu.Unlock()
	if entry != nil {
		entry.cancel()
	}
}

// SubmitPanicked answers a submit whose export panicked before Submit could: a CoreFault and
// a panic CallResult, so the host's waiting call ends. It does nothing for a closed core.
func SubmitPanicked(handle int64, callID uint64, site string, value any) {
	c := enter(handle)
	if c == nil {
		return
	}
	defer c.inflight.Done()
	defer func() { _ = recover() }()
	c.fault(site, value, "")
	c.emit(callResult(callID, errorResponse(api.CoreErrorCodePanic, fmt.Sprintf("panic: %v", value))))
}

// HostReply delivers the host's hostResponse to the request that reply token names. A token
// nothing waits for any more (it timed out, or was answered) is ignored.
func HostReply(handle int64, token uint64, raw []byte) {
	c := enter(handle)
	if c == nil {
		return
	}
	defer c.inflight.Done()
	defer func() {
		if r := recover(); r != nil {
			c.fault("pp_core_host_reply", r, "")
		}
	}()
	c.repliesMu.Lock()
	reply, ok := c.replies[token]
	delete(c.replies, token)
	c.repliesMu.Unlock()
	if ok {
		reply <- append([]byte(nil), raw...) // buffered: never blocks
	}
}

// Lifecycle tells the registered engines the app's state, in registration order (sync first).
// Background returns freed heap to the OS (Spec A9); suspending and terminating also signal
// each engine to stop. Each change is logged. Checkpoint is the host's waited sync checkpoint.
//
// It returns at once: the GC runs on a Go goroutine (one at a time; a background while one
// runs doesn't start another), so the host may call it from its main thread. Close waits for
// a running GC.
func Lifecycle(handle int64, state int32) {
	c := enter(handle)
	if c == nil {
		return
	}
	defer c.inflight.Done()
	defer func() {
		if r := recover(); r != nil {
			c.fault("pp_core_lifecycle", r, "")
		}
	}()
	var name string
	switch state {
	case LifecycleForeground:
		name = "foreground"
	case LifecycleBackground:
		name = "background"
	case LifecycleSuspending:
		name = "suspending"
	case LifecycleTerminating:
		name = "terminating"
	default:
		c.log(api.LogEventLevelWarning, fmt.Sprintf("lifecycle: unknown state %d", state), "")
		return
	}
	c.log(api.LogEventLevelDebug, "lifecycle: "+name, "")
	for _, hook := range lifecycleHooks {
		if wait := hook.Notify(c, state); wait != nil {
			c.inflight.Add(1) // under the entry above, as the GC's below
			go func() {
				defer c.inflight.Done()
				defer func() {
					if r := recover(); r != nil {
						c.fault("pp_core_lifecycle", r, "")
					}
				}()
				wait()
			}()
		}
	}
	if state != LifecycleForeground && c.gcRunning.CompareAndSwap(false, true) {
		c.inflight.Add(1) // under the entry above, so the count isn't zero: Close can't be waiting on zero
		go func() {
			defer c.inflight.Done()
			defer c.gcRunning.Store(false)
			defer func() {
				if r := recover(); r != nil {
					c.fault("pp_core_lifecycle", r, "")
				}
			}()
			runtime.GC()
			debug.FreeOSMemory()
		}()
	}
}

// Close stops a core: it refuses new work at once (Call answers closed; Submit, HostReply and
// Lifecycle do nothing), pending host requests fail with closed, then Close waits for every
// entry point still running and every submitted request to answer. No event follows Close's
// return, including when Close races Submit or another Close.
func Close(handle int64) {
	c := lookup(handle)
	if c == nil {
		return
	}
	c.shutdown(false)
	// The handle leaves the table only now, so a second Close racing this one still finds the
	// core and waits too, instead of returning while events are still being delivered.
	handles.Delete(handle)
}

// shutdown is Close's work: refuse new work, cancel, wait for every entry point and submit, then stop the store
// and its engine, the fixtures, the providers and the Node store. Open runs it guarded on a core it couldn't
// finish opening (FFI-4): each step then recovers its own panic (reported as a fault), so one failing step
// doesn't keep the others, and the store's writer lock, from being let go.
func (c *core) shutdown(guarded bool) {
	step := func(run func()) {
		if guarded {
			defer func() {
				if r := recover(); r != nil {
					emitFault(c.host, "pp_core_open teardown", r, "")
				}
			}()
		}
		run()
	}
	step(func() {
		c.stateMu.Lock()
		c.closed = true
		c.stateMu.Unlock()
	})
	// After closed is set nothing Adds to inflight, so waiting here (from any Close) is sound.
	step(c.cancel)
	step(c.inflight.Wait)
	step(c.leaveDir)
	step(c.closeStore)
	step(c.stopSMTPFixtures)
	step(c.http.stopAll)
	step(c.provider.close)
	step(c.closeNodeStore) // P4-e2
}

func decodeRequest(raw []byte) (api.RequestEnvelope, error) {
	var envelope api.RequestEnvelope
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return api.RequestEnvelope{}, fmt.Errorf("not a core-api-v1 request: %w", err)
	}
	return envelope, nil
}

// dispatch answers one request. submitted is whether it came through Submit, the only entry
// point that may wait on the host or the network; ctx is the submit's (nil for a call).
func (c *core) dispatch(ctx context.Context, envelope api.RequestEnvelope, submitted bool) api.ResponseEnvelope {
	request := envelope.Request
	if kind := submitKind(request); kind != "" {
		spec := submitSpecsByKind[kind]
		if spec.DebugOnly && (c.config.DebugHooks == nil || !*c.config.DebugHooks) {
			return errorResponse(api.CoreErrorCodeDebugDisabled, "debug requests need Config.debugHooks")
		}
		if mutation, ok := mutationKinds[kind]; ok {
			return c.runMutation(ctx, envelope, mutation, func(ctx context.Context) api.ResponseEnvelope {
				return spec.Answer(c, ctx, request, submitted)
			})
		}
		return spec.Answer(c, ctx, request, submitted)
	}
	if kind := readKind(request); kind != "" {
		return c.dispatchReads(ctx, request, kind)
	}
	return errorResponse(api.CoreErrorCodeInvalidRequest, "the request names no kind this core handles")
}

// The small, domain-independent requests register here; domain files add their own specs.
func init() {
	registerSubmit(submitSpec{Kind: api.CancelSubmitKind, Has: func(r api.Request) bool { return r.CancelSubmit != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			c.cancelSubmit(uint64(request.CancelSubmit.CallID))
			return okResponse(api.Result{Accepted: &api.Accepted{}})
		},
	})
	registerSubmit(submitSpec{Kind: api.PingKind, Has: func(r api.Request) bool { return r.Ping != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			return okResponse(api.Result{Pong: &api.Pong{APIVersion: APIVersion, Role: c.config.Role}})
		},
	})
	registerSubmit(submitSpec{Kind: api.EvaluateRulesKind, Has: func(r api.Request) bool { return r.EvaluateRules != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			result, err := evaluateRules(*request.EvaluateRules)
			if err != nil {
				return errorResponse(api.CoreErrorCodeInvalidRequest, err.Error())
			}
			return okResponse(api.Result{EvaluateRulesResult: &result})
		},
	})
	registerSubmit(submitSpec{Kind: api.RegisterAccountKind, Has: func(r api.Request) bool { return r.RegisterAccount != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			defer c.accountsChanged()
			return c.registerAccount(*request.RegisterAccount)
		},
	})
	registerSubmit(submitSpec{Kind: api.RemoveAccountKind, Has: func(r api.Request) bool { return r.RemoveAccount != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			if ctx == nil {
				ctx = c.ctx
			}
			defer c.accountsChanged()
			return c.removeAccount(ctx, *request.RemoveAccount, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.DebugStartSMTPFixtureKind, Has: func(r api.Request) bool { return r.DebugStartSMTPFixture != nil },
		DebugOnly: true,
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			return c.startSMTPFixture(*request.DebugStartSMTPFixture)
		},
	})
	registerSubmit(submitSpec{Kind: api.DebugSMTPFixtureReportKind, Has: func(r api.Request) bool { return r.DebugSMTPFixtureReport != nil },
		DebugOnly: true,
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			return c.reportSMTPFixture(*request.DebugSMTPFixtureReport)
		},
	})
	registerSubmit(submitSpec{Kind: api.DebugStartHTTPFixtureKind, Has: func(r api.Request) bool { return r.DebugStartHTTPFixture != nil },
		DebugOnly: true,
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			return c.startHTTPFixture(*request.DebugStartHTTPFixture)
		},
	})
	registerSubmit(submitSpec{Kind: api.DebugHTTPFixtureReportKind, Has: func(r api.Request) bool { return r.DebugHTTPFixtureReport != nil },
		DebugOnly: true,
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			return c.reportHTTPFixture(*request.DebugHTTPFixtureReport)
		},
	})
	registerSubmit(submitSpec{Kind: api.DebugStartIMAPFixtureKind, Has: func(r api.Request) bool { return r.DebugStartIMAPFixture != nil },
		DebugOnly: true,
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			return c.startIMAPFixture(*request.DebugStartIMAPFixture)
		},
	})
	registerSubmit(submitSpec{Kind: api.DebugTrustCertificateKind, Has: func(r api.Request) bool { return r.DebugTrustCertificate != nil },
		DebugOnly: true,
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			return c.trustCertificate(*request.DebugTrustCertificate)
		},
	})
	registerSubmit(submitSpec{Kind: api.DebugDetectProviderScriptedKind, Has: func(r api.Request) bool { return r.DebugDetectProviderScripted != nil },
		DebugOnly: true,
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			if !submitted {
				return errorResponse(api.CoreErrorCodeUnsupportedRequest, "DebugDetectProviderScripted waits on its world's timing: submit only")
			}
			return c.detectProviderScripted(ctx, *request.DebugDetectProviderScripted)
		},
	})
	registerSubmit(submitSpec{Kind: api.DebugPanicKind, Has: func(r api.Request) bool { return r.DebugPanic != nil },
		DebugOnly: true,
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			debugPanic()
			return errorResponse(api.CoreErrorCodeInvalidRequest, "the request names no kind this core handles")
		},
	})
	registerSubmit(submitSpec{Kind: api.DebugFatalErrorKind, Has: func(r api.Request) bool { return r.DebugFatalError != nil },
		DebugOnly: true,
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			delay := 50 * time.Millisecond
			if request.DebugFatalError.DelayMs != nil {
				delay = time.Duration(*request.DebugFatalError.DelayMs) * time.Millisecond
			}
			go debugFatalError(nil, delay)
			return okResponse(api.Result{Accepted: &api.Accepted{}})
		},
	})
	registerSubmit(submitSpec{Kind: api.DebugHostEchoKind, Has: func(r api.Request) bool { return r.DebugHostEcho != nil },
		DebugOnly: true,
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			if !submitted {
				return errorResponse(api.CoreErrorCodeUnsupportedRequest, "a host round trip is submit only: pp_core_call never waits on the host")
			}
			response, err := c.askHost(api.HostRequest{HostDebugEcho: &api.HostDebugEcho{Text: request.DebugHostEcho.Text}})
			if err != nil {
				return errorResponseFrom(err)
			}
			if response.Result == nil || response.Result.HostDebugEchoResult == nil {
				return errorResponse(api.CoreErrorCodeHostFailed, "the host answered DebugEcho without a DebugEchoResult")
			}
			return okResponse(api.Result{DebugHostEchoResult: &api.DebugHostEchoResult{Text: response.Result.HostDebugEchoResult.Text}})
		},
	})
}

// coreErr is an error with its core-api-v1 code.
type coreErr struct {
	code    api.CoreErrorCode
	message string
}

func (e coreErr) Error() string { return e.message }

func errorResponseFrom(err error) api.ResponseEnvelope {
	var known coreErr
	if errors.As(err, &known) {
		return errorResponse(known.code, known.message)
	}
	return errorResponse(api.CoreErrorCodeInternal, err.Error())
}

// askHost sends one host request and waits for its reply, the host timeout, or Close.
func (c *core) askHost(request api.HostRequest) (api.HostResponse, error) {
	return c.askHostContext(c.ctx, request)
}

// askHostContext is askHost that also ends when ctx does (a submit's CancelSubmit or timeout).
func (c *core) askHostContext(ctx context.Context, request api.HostRequest) (api.HostResponse, error) {
	if ctx == nil {
		ctx = c.ctx
	}
	raw, err := json.Marshal(request)
	if err != nil {
		return api.HostResponse{}, err
	}
	spec := hostRequestsByKind[hostRequestKind(request)]
	if spec == nil {
		return api.HostResponse{}, coreErr{api.CoreErrorCodeHostFailed, "the host request kind isn't registered"}
	}
	if c.host.Request == nil {
		return api.HostResponse{}, coreErr{api.CoreErrorCodeHostFailed, "the host registered no host-request callback"}
	}
	token := c.nextToken.Add(1)
	reply := make(chan []byte, 1)
	c.repliesMu.Lock()
	c.replies[token] = reply
	c.repliesMu.Unlock()
	forget := func() {
		c.repliesMu.Lock()
		delete(c.replies, token)
		c.repliesMu.Unlock()
	}
	c.host.Request(raw, token)
	timer := time.NewTimer(c.hostTimeout)
	defer timer.Stop()
	select {
	case answer := <-reply:
		var response api.HostResponse
		if err := json.Unmarshal(answer, &response); err != nil {
			return api.HostResponse{}, coreErr{api.CoreErrorCodeHostFailed, "the host's reply isn't a hostResponse: " + err.Error()}
		}
		if !response.Ok {
			if response.Error != nil && response.Error.Code == api.CoreErrorCodeHostTimeout {
				return api.HostResponse{}, coreErr{api.CoreErrorCodeHostTimeout, response.Error.Message}
			}
			message := "the host answered an error"
			if response.Error != nil {
				message = response.Error.Message
			}
			return api.HostResponse{}, coreErr{api.CoreErrorCodeHostFailed, message}
		}
		if response.Result == nil || !spec.HasResult(*response.Result) {
			return api.HostResponse{}, coreErr{api.CoreErrorCodeHostFailed,
				"the host answered " + spec.Kind + " without a " + spec.Kind + "Result"}
		}
		return response, nil
	case <-timer.C:
		forget()
		return api.HostResponse{}, coreErr{api.CoreErrorCodeHostTimeout, fmt.Sprintf("the host didn't answer within %v", c.hostTimeout)}
	case <-c.ctx.Done():
		forget()
		return api.HostResponse{}, coreErr{api.CoreErrorCodeClosed, "the core closed while waiting for the host"}
	case <-ctx.Done():
		forget()
		// A submit's context derives from the core's, so Close ends both: report it as closed whichever case won.
		if c.ctx.Err() != nil {
			return api.HostResponse{}, coreErr{api.CoreErrorCodeClosed, "the core closed while waiting for the host"}
		}
		return api.HostResponse{}, ctx.Err()
	}
}

// debugPanic panics the way a nil-map bug does, for the panic → CoreFault tests.
//
//go:noinline
func debugPanic() {
	var nilMap map[string]int
	nilMap["core-debug-panic"] = 1
}

type debugNode struct{ value int }

// debugFatalError dereferences nil on its own goroutine with no recover: an unrecovered panic,
// which with traceback=crash aborts the process (SIGABRT) and writes core-crash.txt.
//
//go:noinline
func debugFatalError(node *debugNode, delay time.Duration) {
	time.Sleep(delay)
	node.value = 42
}

func okResponse(result api.Result) api.ResponseEnvelope {
	return api.ResponseEnvelope{Ok: true, Result: &result}
}

func errorResponse(code api.CoreErrorCode, message string) api.ResponseEnvelope {
	return api.ResponseEnvelope{Ok: false, Error: &api.CoreError{Code: code, Message: message}}
}

func encodeResponse(response api.ResponseEnvelope) []byte {
	if response.Ok && response.Error == nil && response.Result != nil && response.Result.SearchResult != nil &&
		searchPageEncodable(response.Result.SearchResult) {
		return encodeSearchResponse(response.Result.SearchResult)
	}
	if response.Ok && response.Error == nil && response.Result != nil && response.Result.CalendarWindowResult != nil {
		return encodeCalendarWindowResponse(response.Result.CalendarWindowResult)
	}
	if response.Ok && response.Error == nil && response.Result != nil && response.Result.CalendarInvitationsResult != nil {
		return encodeCalendarInvitationsResponse(response.Result.CalendarInvitationsResult)
	}
	out, err := json.Marshal(response)
	if err != nil {
		return failure(api.CoreErrorCodeInternal, "encoding the response: "+err.Error())
	}
	return out
}

// failure is an error responseEnvelope built without the generated encoder, so it can't fail.
func failure(code api.CoreErrorCode, message string) []byte {
	text, _ := json.Marshal(message)
	return []byte(fmt.Sprintf(`{"ok":false,"error":{"code":%q,"message":%s}}`, string(code), text))
}

func callResult(callID uint64, response api.ResponseEnvelope) api.CoreEvent {
	return api.CoreEvent{CallResult: &api.CallResult{CallID: int64(callID), Response: response}}
}

// emitCallResult is emit(callResult(callID, response)), with the response encoded once (encodeResponse) rather
// than re-validated inside the event's MarshalJSON layers (P5-S2c); the bytes are json.Marshal's. A response over
// the reply bound is answered as reply_too_large (boundedReply), as pp_core_call answers it.
func (c *core) emitCallResult(callID uint64, request api.Request, response api.ResponseEnvelope, traceID string) {
	response = c.storeCorruptResponse(response)        // STO-5 (store_corrupt.go), before emitMu: it may log
	body := c.boundedReply(request, response, traceID) // before emitMu too: it may log
	c.emitMu.Lock()
	defer c.emitMu.Unlock()
	c.seq++
	if c.host.Event == nil {
		return
	}
	raw := callResultEventBody(c.seq, callID, body)
	func() {
		defer func() { _ = recover() }() // a failing host callback must not take the core down
		c.host.Event(raw)
	}()
}

func (c *core) emit(event api.CoreEvent) {
	c.emitMu.Lock()
	defer c.emitMu.Unlock()
	c.seq++
	deliver(c.host, api.EventEnvelope{Seq: c.seq, Event: event})
}

func (c *core) log(level api.LogEventLevel, message, traceID string) {
	event := api.LogEvent{Level: level, Message: message}
	if traceID != "" {
		event.TraceID = &traceID
	}
	c.emit(api.CoreEvent{LogEvent: &event})
}

func (c *core) fault(site string, value any, traceID string) {
	c.emit(api.CoreEvent{CoreFault: faultEvent(site, value, traceID)})
}

func faultEvent(site string, value any, traceID string) *api.CoreFault {
	fault := &api.CoreFault{Site: site, Message: fmt.Sprint(value), Stack: string(debug.Stack())}
	if traceID != "" {
		fault.TraceID = &traceID
	}
	return fault
}

// emitFault reports a panic from before a handle exists (Open), as event 1 of no handle.
func emitFault(host Host, site string, value any, traceID string) {
	deliver(host, api.EventEnvelope{Seq: 1, Event: api.CoreEvent{CoreFault: faultEvent(site, value, traceID)}})
}

// emitLog reports why Open failed, before a handle exists, as event 1 of no handle.
func emitLog(host Host, level api.LogEventLevel, message string) {
	deliver(host, api.EventEnvelope{Seq: 1, Event: api.CoreEvent{LogEvent: &api.LogEvent{Level: level, Message: message}}})
}

func deliver(host Host, envelope api.EventEnvelope) {
	if host.Event == nil {
		return
	}
	defer func() { _ = recover() }() // a failing host callback must not take the core down
	raw, err := json.Marshal(envelope)
	if err == nil {
		host.Event(raw)
	}
}

func deref(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

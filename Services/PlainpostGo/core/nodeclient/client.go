package nodeclient

import (
	"context"
	"errors"
	"sync"
)

// Config is the shell's differences as config (phase 6 plan, decision 4; core-api-v1 NodeClientConfig). Both apps run
// the same client; only these fields differ.
type Config struct {
	// NodeAccountID is custody's Node account: the key of every NodeSession host request, and of the client among
	// the core's clients (one per live membership, #76).
	NodeAccountID string
	// NodeID is the membership's Node (lower-case): the client's supervisor, mirror and router sessions serve the
	// accounts whose source names it.
	NodeID string
	// Membership is the Plainpost account this device is a member of ("": none).
	Membership string
	// Audience is the membership's trust audience: "personal" or "team" ("": personal). The user-record sync sends a
	// team membership's Node only the records of its own accounts (#76).
	Audience string
	// Policy is the supervisor's reachability policy: "production" (the Mac) or "device" (the iPhone).
	Policy string
	// ForegroundOnly: the client runs only while the host holds it (the iPhone); stopped, a RunFor window or a push
	// wake still gets one mirror pass.
	ForegroundOnly bool
	// MirrorWindow: each account's mirror keeps its recent-message limit unless complete history is on (the iPhone).
	MirrorWindow bool
	// ApprovedDelivery runs the approved-send reconcile after each supervisor cycle (the Mac only; decision 5).
	ApprovedDelivery bool
}

// Parts is one start's running pieces (the writer core's: the mirror loop, the supervisor, the router's attached
// clients, the switcher's Node side). A Parts runs from Start to Stop once; every start builds new ones, because
// neither the loop nor the supervisor can start again once stopped.
type Parts interface {
	Start(ctx context.Context)
	// Stop ends what Start started and waits for it.
	Stop()
}

// ClientOptions builds a Client.
type ClientOptions struct {
	// Build makes one start's parts for config. Required.
	Build func(config Config) (Parts, error)
	// Changed is told after each start and stop of the parts (running is the new state). It runs outside the
	// client's locks and must not call back into the client synchronously.
	Changed func(running bool)
}

// ErrClientClosed: the client was closed (its writer core is closing).
var ErrClientClosed = errors.New("nodeclient: the client is closed")

// Client is the writer core's Node client (decision 1; nodeclient.Client): it owns one start's Parts at a time and
// runs them while the host holds the client (NodeClientStart until NodeClientStop) and nothing suspends it. A
// suspension (the lifecycle's suspend, a store swap) stops the parts and keeps the hold; once every suspension is
// lifted the client starts again with the same config. The config of the last start is kept after a stop, so a
// stopped foreground-only client can still answer a RunFor window's or a push wake's mirror pass.
//
// Restart recovery is not the client's: the intent router runs it once per writer-core process (router-v1), so a
// client started and stopped many times in one process never runs it again.
type Client struct {
	options ClientOptions
	ctx     context.Context

	// op serialises Start, Stop, Suspend, Resume and Close (each may wait for parts to stop).
	op sync.Mutex

	mu        sync.Mutex
	config    *Config
	held      bool
	suspended map[string]bool
	parts     Parts
	// partsStarted is closed once parts.Start returned: a suspension that takes the parts meanwhile waits for it
	// before it stops them.
	partsStarted chan struct{}
	// stopping counts suspensions' parts still stopping; stopped (on mu) is signalled as each ends.
	stopping   int
	stopped    *sync.Cond
	closed     bool
	vaultOpen  bool
	lockdown   bool
	generation uint64
}

// NewClient is a stopped client whose parts run on ctx (the writer core's: its values, such as the tenant, reach the
// parts; Stop, not ctx, ends them).
func NewClient(ctx context.Context, options ClientOptions) *Client {
	if options.Build == nil {
		panic("nodeclient.NewClient: Build is required")
	}
	c := &Client{options: options, ctx: context.WithoutCancel(ctx), suspended: map[string]bool{}, vaultOpen: true}
	c.stopped = sync.NewCond(&c.mu)
	return c
}

// Start holds the client with config and starts its parts unless something suspends it. started is false when the
// client already held this exact config (nothing changes); another config stops the running parts first.
func (c *Client) Start(config Config) (started bool, err error) {
	c.op.Lock()
	defer c.op.Unlock()
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return false, ErrClientClosed
	}
	if c.held && c.config != nil && *c.config == config {
		c.mu.Unlock()
		return false, nil
	}
	old := c.parts
	c.parts, c.partsStarted = nil, nil
	stored := config
	c.config, c.held = &stored, true
	c.mu.Unlock()
	if old != nil {
		old.Stop()
		c.changed(false)
	}
	return true, c.runLocked()
}

// Stop releases the hold and stops the parts. stopped is false when the client wasn't held.
func (c *Client) Stop() (stopped bool) {
	c.op.Lock()
	defer c.op.Unlock()
	c.mu.Lock()
	wasHeld := c.held
	c.held = false
	parts := c.parts
	c.parts, c.partsStarted = nil, nil
	c.mu.Unlock()
	if parts != nil {
		parts.Stop()
		c.changed(false)
	}
	return wasHeld
}

// Suspend stops the parts for reason (a no-op for a reason already suspending), keeps the hold, and waits for the
// parts to stop.
func (c *Client) Suspend(reason string) { c.BeginSuspend(reason)() }

// BeginSuspend marks reason's suspension at once (no new start runs until it is lifted) and answers the wait for the
// parts to stop, for a caller that must return before they have (the lifecycle's suspend). A start after the matching
// Resume waits for that stop first, so two starts' parts never run side by side.
func (c *Client) BeginSuspend(reason string) (wait func()) {
	c.mu.Lock()
	c.suspended[reason] = true
	parts, started := c.parts, c.partsStarted
	c.parts, c.partsStarted = nil, nil
	if parts != nil {
		c.stopping++
	}
	c.mu.Unlock()
	return func() {
		if parts == nil {
			return
		}
		defer func() {
			c.mu.Lock()
			c.stopping--
			c.stopped.Broadcast()
			c.mu.Unlock()
		}()
		<-started // a start still in parts.Start: stop what it started, after it did
		parts.Stop()
		c.changed(false)
	}
}

// Resume lifts reason's suspension; with none left and the client held, the parts start again.
func (c *Client) Resume(reason string) error {
	c.EndSuspend(reason)
	return c.Run()
}

// Close stops the parts for good: Start answers ErrClientClosed afterwards.
func (c *Client) Close() {
	c.op.Lock()
	defer c.op.Unlock()
	c.mu.Lock()
	c.closed, c.held = true, false
	parts := c.parts
	c.parts, c.partsStarted = nil, nil
	c.mu.Unlock()
	if parts != nil {
		parts.Stop()
		c.changed(false)
	}
}

// runLocked builds and starts the parts when the client is held, not suspended and not running (op held). A
// suspension that lands while Build runs (BeginSuspend takes no op) wins: the built parts are dropped unstarted, so
// Build must start nothing.
func (c *Client) runLocked() error {
	c.mu.Lock()
	for c.stopping > 0 { // a suspension's parts still stopping: two starts' parts never run side by side
		c.stopped.Wait()
	}
	if !c.mayRunLocked() {
		c.mu.Unlock()
		return nil
	}
	config := *c.config
	c.mu.Unlock()
	parts, err := c.options.Build(config)
	if err != nil {
		return err
	}
	started := make(chan struct{})
	c.mu.Lock()
	if !c.mayRunLocked() {
		c.mu.Unlock()
		return nil
	}
	c.parts, c.partsStarted = parts, started
	c.generation++
	c.mu.Unlock()
	parts.Start(c.ctx)
	close(started)
	c.changed(true)
	return nil
}

// mayRunLocked: held, not closed, not suspended, not running (mu held).
func (c *Client) mayRunLocked() bool {
	return !c.closed && c.held && len(c.suspended) == 0 && c.parts == nil && c.config != nil
}

func (c *Client) changed(running bool) {
	if c.options.Changed != nil {
		c.options.Changed(running)
	}
}

// Running reports whether the parts run now.
func (c *Client) Running() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.parts != nil
}

// Held reports whether the host holds the client (NodeClientStart without a later NodeClientStop).
func (c *Client) Held() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.held
}

// Starts counts how often the parts were built and started (tests).
func (c *Client) Starts() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.generation
}

// Parts is the running parts, nil while stopped.
func (c *Client) Parts() Parts {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.parts
}

// Config is the config of the last start, kept after a stop; false before any start.
func (c *Client) Config() (Config, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.config == nil {
		return Config{}, false
	}
	return *c.config, true
}

// SetVaultOpen is NodeClientSetVaultOpen: intents are dispatched only while the vault is open and no lockdown runs.
// It is kept across starts; the default before any call is open.
func (c *Client) SetVaultOpen(open, lockdown bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.vaultOpen, c.lockdown = open, lockdown
}

// MayDispatch is decision 4's mayDispatch.
func (c *Client) MayDispatch() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.vaultOpen && !c.lockdown
}

// EndSuspend lifts reason's suspension without starting the parts (Run starts them).
func (c *Client) EndSuspend(reason string) {
	c.mu.Lock()
	delete(c.suspended, reason)
	c.mu.Unlock()
}

// Run starts the parts when the client is held and nothing suspends it.
func (c *Client) Run() error {
	c.op.Lock()
	defer c.op.Unlock()
	return c.runLocked()
}

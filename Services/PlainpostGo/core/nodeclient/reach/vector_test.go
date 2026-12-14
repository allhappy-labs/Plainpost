package reach

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/router"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// TestVectorReachability reads node-client-v1's reachability-v1 (P6-fb): the hysteresis traces, both policies'
// constants, the source-flip refusals (the 2026-10-23 cc2b0097c cases and the r1 deliveryJobsUnresolved and
// deletionPending ones) and the supervisor scenarios, each named by its case ID in the test output. A scenario runs
// the Go supervisor over the real core store, a scripted HTTPS Node (nodetest) and a step-driven clock, as the Swift
// reader runs NodeReachabilitySupervisorHarness, with the real intent router (P6-r1), its send paths (P6-r2)
// included: sendHeld holds a send's first mutation on the wire and the Node still decides it once released.
func TestVectorReachability(t *testing.T) {
	result := contracttest.Run(t, "node-client-v1", "reachability-v1.json", func(t *testing.T, c contracttest.Case) {
		var head struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal(c.Input, &head); err != nil {
			t.Fatal(err)
		}
		var got any
		switch head.Kind {
		case "constants":
			var in struct {
				Kind string `json:"kind"`
			}
			c.DecodeInput(t, &in)
			got = map[string]any{"production": policyJSON(Production), "device": policyJSON(Device)}
		case "hysteresis":
			got = runHysteresisCase(t, c)
		case "flip":
			got = runFlipCase(t, c)
		case "scenario":
			got = runScenarioCase(t, c)
		default:
			t.Fatalf("[%s] unknown kind %q", c.ID, head.Kind)
		}
		compareJSON(t, c, got)
	})
	if result.Ran == 0 {
		t.Fatal("no reachability-v1 case ran")
	}
}

// compareJSON compares got's JSON with the case's expect, as values.
func compareJSON(t *testing.T, c contracttest.Case, got any) {
	t.Helper()
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var have, want any
	if err := json.Unmarshal(encoded, &have); err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(bytes.NewReader(c.Expect))
	if err := decoder.Decode(&want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(have, want) {
		t.Fatalf("[%s]\n got: %s\nwant: %s", c.ID, encoded, c.Expect)
	}
}

func policyJSON(p Policy) map[string]int64 {
	ms := func(d time.Duration) int64 { return d.Milliseconds() }
	return map[string]int64{
		"unhealthyWindowMs": ms(p.UnhealthyWindow), "healthyWindowMs": ms(p.HealthyWindow), "probeIntervalMs": ms(p.ProbeInterval),
		"probeTimeoutMs": ms(p.ProbeTimeout), "flapMemoryMs": ms(p.FlapMemory), "maximumHealthyWindowMs": ms(p.MaximumHealthyWindow),
		"settleIntervalMs": ms(p.SettleInterval), "firstReturnWindowMs": ms(p.FirstReturnWindow),
	}
}

// parsePolicy reads "production", "device" or an object of …Ms fields (firstReturnWindowMs optional).
func parsePolicy(t *testing.T, raw json.RawMessage) Policy {
	t.Helper()
	if len(raw) == 0 {
		return Production
	}
	var name string
	if json.Unmarshal(raw, &name) == nil {
		switch name {
		case "production":
			return Production
		case "device":
			return Device
		}
		t.Fatalf("unknown policy %q", name)
	}
	var custom struct {
		Unhealthy   int64  `json:"unhealthyWindowMs"`
		Healthy     int64  `json:"healthyWindowMs"`
		Interval    int64  `json:"probeIntervalMs"`
		Timeout     int64  `json:"probeTimeoutMs"`
		FlapMemory  int64  `json:"flapMemoryMs"`
		Maximum     int64  `json:"maximumHealthyWindowMs"`
		Settle      int64  `json:"settleIntervalMs"`
		FirstReturn *int64 `json:"firstReturnWindowMs"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&custom); err != nil {
		t.Fatalf("policy: %v", err)
	}
	ms := func(v int64) time.Duration { return time.Duration(v) * time.Millisecond }
	var first *time.Duration
	if custom.FirstReturn != nil {
		d := ms(*custom.FirstReturn)
		first = &d
	}
	return NewPolicy(ms(custom.Unhealthy), ms(custom.Healthy), ms(custom.Interval), ms(custom.Timeout), ms(custom.FlapMemory),
		ms(custom.Maximum), ms(custom.Settle), first)
}

func runHysteresisCase(t *testing.T, c contracttest.Case) any {
	var in struct {
		Kind         string          `json:"kind"`
		Policy       json.RawMessage `json:"policy"`
		Mode         Mode            `json:"mode"`
		Observations []struct {
			AtMs    int64 `json:"atMs"`
			Healthy bool  `json:"healthy"`
		} `json:"observations"`
	}
	c.DecodeInput(t, &in)
	if in.Mode != ModeNode && in.Mode != ModeFallback {
		t.Fatalf("unknown mode %q", in.Mode)
	}
	h := NewHysteresis(parsePolicy(t, in.Policy), in.Mode)
	origin := time.Unix(1000, 0)
	results := []any{}
	for _, observation := range in.Observations {
		if mode, flipped := h.Observe(observation.Healthy, origin.Add(time.Duration(observation.AtMs)*time.Millisecond)); flipped {
			results = append(results, string(mode))
		} else {
			results = append(results, nil)
		}
	}
	return map[string]any{"results": results, "mode": string(h.Mode()), "requiredHealthyWindowMs": h.RequiredHealthyWindow().Milliseconds()}
}

// vectorFacts are a flip's or a facts step's facts: the host's and the core's own.
type vectorFacts struct {
	DeliveryJobsUnresolved bool `json:"deliveryJobsUnresolved"`
	JobsUnresolved         bool `json:"jobsUnresolved"`
	DeletionPending        bool `json:"deletionPending"`
	DirectSendUnresolved   bool `json:"directSendUnresolved"`
	NodeSendUnresolved     bool `json:"nodeSendUnresolved"`
}

// seed seeds facts for account index as the Swift reader does: an approved-delivery job for a delivery fact (it
// is an unresolved job too), a shared Smart Inbox job for jobsUnresolved alone, a deletion intent, and the core's
// direct or Node send rows.
func (h *harness) seed(facts *vectorFacts, index int) {
	h.t.Helper()
	if facts == nil {
		return
	}
	if facts.DeliveryJobsUnresolved && !facts.JobsUnresolved {
		h.t.Fatal("an unresolved delivery job is an unresolved job too")
	}
	if facts.DeliveryJobsUnresolved {
		h.insertJob("approved-delivery", "running", index)
	} else if facts.JobsUnresolved {
		h.insertJob("ai-operation", "running", -1)
	}
	if facts.DeletionPending {
		h.setDeletionPending(index)
	}
	if facts.DirectSendUnresolved {
		h.seedDirectSendUnresolved(index)
	}
	if facts.NodeSendUnresolved {
		h.seedNodeSendUnresolved(index)
	}
}

// runFlipCase is one source write of account 0 from `from` to `to` with the facts seeded, read right before it as
// the supervisor reads them.
func runFlipCase(t *testing.T, c contracttest.Case) any {
	var in struct {
		Kind  string       `json:"kind"`
		From  string       `json:"from"`
		To    string       `json:"to"`
		Facts *vectorFacts `json:"facts"`
	}
	c.DecodeInput(t, &in)
	var mode Mode
	switch in.From {
	case "direct":
	case "node", "fallback":
		mode = Mode(in.From)
	default:
		t.Fatalf("unknown source %q", in.From)
	}
	h := newHarness(t, harnessOptions{modes: []Mode{mode}})
	h.seed(in.Facts, 0)
	host, err := h.facts.NodeHostFacts(h.ctx, h.accountIDs[0])
	if err != nil {
		t.Fatal(err)
	}
	facts := sqlite.MailModeFacts{DeliveryJobsUnresolved: host.DeliveryJobsUnresolved, JobsUnresolved: host.JobsUnresolved,
		DeletionPending: host.DeletionPending}
	current := h.source(0)
	switch {
	case in.To == "direct":
		if current == nil {
			t.Fatal("a Direct account can't leave its Node")
		}
		err = h.applySource(sqlite.AccountMailSource{AccountID: current.AccountID, Kind: "direct", Generation: current.Generation + 1},
			current.Generation, facts)
	case (in.To == "node" || in.To == "fallback") && current != nil:
		_, err = h.db.ReplaceMailMode(h.ctx, *current, in.To, facts, h.clock.Now)
	case in.To == "node":
		err = h.applySource(sqlite.AccountMailSource{AccountID: h.accountIDs[0], Kind: "node_backed", Mode: ptr("node"),
			NodeID: ptr(sessionNode), LogicalMailboxID: ptr(identity.EncodeLogicalMailboxID(nodetest.AccountA)),
			ProviderIdentity: ptr("user0@example.test"), Generation: 1}, 0, facts)
	default:
		t.Fatalf("unknown flip %s → %s", in.From, in.To)
	}
	var modeAfter any
	if after := h.mode(0); after != "" {
		modeAfter = string(after)
	}
	if err != nil {
		refusal, ok := sqlite.AsRefusal(err)
		if !ok {
			t.Fatalf("flip: %v", err)
		}
		return map[string]any{"written": false, "refusal": string(refusal), "mode": modeAfter}
	}
	return map[string]any{"written": true, "mode": modeAfter}
}

type scenarioAccount struct {
	Mode    Mode   `json:"mode"`
	BoundTo string `json:"boundTo"`
}

type scenarioStep struct {
	Op                  string          `json:"op"`
	Seconds             *int64          `json:"seconds"`
	Value               *bool           `json:"value"`
	Problem             string          `json:"problem"`
	Times               *int            `json:"times"`
	Available           *bool           `json:"available"`
	Error               json.RawMessage `json:"error"`
	SinceLastResponseMs *int64          `json:"sinceLastResponseMs"`
	LaneHeldForMs       *int64          `json:"laneHeldForMs"`
	Clear               bool            `json:"clear"`
	Ms                  json.RawMessage `json:"ms"`
	Ref                 string          `json:"ref"`
	Kind                string          `json:"kind"`
	State               string          `json:"state"`
	Owner               json.RawMessage `json:"owner"`
	Account             *int            `json:"account"`
	Facts               *vectorFacts    `json:"facts"`
	Open                *bool           `json:"open"`
	Policy              json.RawMessage `json:"policy"`
	Node                string          `json:"node"`
	Intent              string          `json:"intent"`
	Message             string          `json:"message"`
}

// scenarioOps are the ops with their arguments; an unknown op or argument fails the case.
var scenarioOps = map[string][]string{
	"start": {}, "advance": {"seconds"}, "nodeHealthy": {"value"}, "nodeServesMailMode": {"value"},
	"failStatus": {"problem", "times"}, "session": {"available"}, "sessionError": {"error"},
	"laneActivity": {"sinceLastResponseMs", "laneHeldForMs", "clear"}, "probeDelay": {"ms"},
	"insertJob": {"ref", "kind", "state", "owner"}, "finishJob": {"ref"}, "facts": {"account", "facts"}, "vault": {"open"},
	"restart": {"policy"}, "reachableClient": {"node"}, "seedLocalMessage": {"ref"}, "seedMirroredMessage": {"ref"},
	"perform": {"ref", "intent", "message"}, "holdStatus": {"ref"}, "releaseStatus": {"ref"}, "sendHeld": {"ref"},
	"release": {"ref"},
}

// sendOps hold a send on the wire through the router's send paths (P6-r2).
var sendOps = map[string]bool{"sendHeld": true, "release": true}

func checkStepKeys(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil {
		t.Fatal(err)
	}
	var op string
	if err := json.Unmarshal(keys["op"], &op); err != nil {
		t.Fatalf("step without an op: %s", raw)
	}
	allowed, known := scenarioOps[op]
	if !known {
		t.Fatalf("unknown op %q", op)
	}
	for key := range keys {
		if key == "op" {
			continue
		}
		ok := false
		for _, name := range allowed {
			ok = ok || name == key
		}
		if !ok {
			t.Fatalf("op %s: unknown argument %q", op, key)
		}
	}
	return op
}

type heldSend struct {
	dispatch router.Dispatch
	err      error
}

type heldOn struct {
	gate *nodetest.Gate
	done chan heldSend
}

func runScenarioCase(t *testing.T, c contracttest.Case) any {
	var in struct {
		Kind  string `json:"kind"`
		Setup struct {
			Policy      json.RawMessage   `json:"policy"`
			Accounts    []scenarioAccount `json:"accounts"`
			MayFallBack []int             `json:"mayFallBack"`
			VaultOpen   *bool             `json:"vaultOpen"`
			Start       *bool             `json:"start"`
		} `json:"setup"`
		Steps []json.RawMessage `json:"steps"`
	}
	c.DecodeInput(t, &in)
	options := harnessOptions{policy: parsePolicy(t, in.Setup.Policy), mayFallBack: in.Setup.MayFallBack}
	for _, account := range in.Setup.Accounts {
		switch account.Mode {
		case "", ModeNode, ModeFallback:
		default:
			t.Fatalf("unknown mode %q", account.Mode)
		}
		switch account.BoundTo {
		case "", "session", "other":
		default:
			t.Fatalf("unknown node %q", account.BoundTo)
		}
		options.modes = append(options.modes, account.Mode)
		options.boundTo = append(options.boundTo, account.BoundTo)
	}
	options.vaultClosed = in.Setup.VaultOpen != nil && !*in.Setup.VaultOpen
	h := newHarness(t, options)
	if in.Setup.Start == nil || *in.Setup.Start {
		h.start()
	}
	jobs := map[string]string{}
	gates := map[string]*nodetest.Gate{}
	sends := map[string]heldOn{}
	defer func() {
		for _, gate := range gates {
			gate.Release()
		}
		for _, on := range sends {
			on.gate.Release()
			<-on.done
		}
	}()
	seen, seenDirect := 0, 0
	messages := map[string]string{} // ref → message ID
	intents := map[string]string{}  // ref → operation ID
	trace := []any{}
	for _, raw := range in.Steps {
		op := checkStepKeys(t, raw)
		var step scenarioStep
		if err := json.Unmarshal(raw, &step); err != nil {
			t.Fatal(err)
		}
		entry := map[string]any{}
		switch op {
		case "start":
			h.start()
		case "advance":
			h.advance(time.Duration(*step.Seconds) * time.Second)
		case "nodeHealthy":
			h.node.SetHealthy(*step.Value)
		case "nodeServesMailMode":
			h.node.SetServesMailMode(*step.Value)
		case "failStatus":
			times := 1
			if step.Times != nil {
				times = *step.Times
			}
			switch step.Problem {
			case "unauthorized", "unavailable":
			default:
				t.Fatalf("unknown problem %q", step.Problem)
			}
			h.failStatus(step.Problem, times)
		case "session":
			h.sessionAvailable.Store(*step.Available)
		case "sessionError":
			var name *string
			if err := json.Unmarshal(step.Error, &name); err != nil {
				t.Fatal(err)
			}
			switch {
			case name == nil:
				h.setSessionError(nil)
			case *name == "notAdmitted":
				h.setSessionError(&nodeclient.CustodyRefusal{Refusal: nodeclient.RefusalNotAdmitted})
			default:
				t.Fatalf("unknown session error %q", *name)
			}
		case "laneActivity":
			if step.Clear {
				h.setActivity(nil)
				break
			}
			activity := LaneActivity{}
			if step.SinceLastResponseMs != nil {
				activity.SinceLastResponse, activity.Answered = time.Duration(*step.SinceLastResponseMs)*time.Millisecond, true
			}
			if step.LaneHeldForMs != nil {
				activity.HeldFor, activity.Held = time.Duration(*step.LaneHeldForMs)*time.Millisecond, true
			}
			h.setActivity(&activity)
		case "probeDelay":
			var ms *int64
			if err := json.Unmarshal(step.Ms, &ms); err != nil {
				t.Fatal(err)
			}
			delay := time.Duration(0)
			if ms != nil {
				delay = time.Duration(*ms) * time.Millisecond
			}
			h.probeDelay.Store(int64(delay))
			h.probeMayHang.Store(ms != nil)
		case "insertJob":
			owner := -1
			if len(step.Owner) > 0 && string(step.Owner) != "null" {
				if err := json.Unmarshal(step.Owner, &owner); err != nil {
					t.Fatal(err)
				}
			}
			jobs[step.Ref] = h.insertJob(step.Kind, step.State, owner)
		case "finishJob":
			id, ok := jobs[step.Ref]
			if !ok {
				t.Fatalf("unknown job %q", step.Ref)
			}
			h.finishJob(id)
		case "facts":
			account := 0
			if step.Account != nil {
				account = *step.Account
			}
			h.seed(step.Facts, account)
		case "vault":
			h.setVault(*step.Open)
		case "sendHeld":
			// A send whose first mutation (its draft save) waits on the Node until release.
			// The lane replays the lost request before the next one (session.Channel's reconcile rule) and the
			// session retains a mutation's answer for the router, as the Swift transport does.
			h.lane.SetReconcile(func(request nodeclient.Request, response nodeclient.Response) {
				if request.Path == "/v1/mutations" && response.Status/100 == 2 {
					h.transport.Retain(&response)
				}
			})
			draft := h.seedDraft(step.Ref)
			gate := h.node.HoldDeciding("/v1/mutations")
			held := make(chan heldSend, 1)
			go func() {
				dispatch, err := h.router.real.SendIntent(h.ctx, draft, nil, "")
				held <- heldSend{dispatch, err}
			}()
			select {
			case <-gate.Arrived():
			case got := <-held:
				t.Fatalf("the held send never reached the Node: %+v %v", got.dispatch, got.err)
			case <-time.After(10 * time.Second):
				t.Fatal("the held send never reached the Node")
			}
			sends[step.Ref] = heldOn{gate: gate, done: held}
		case "release":
			on, ok := sends[step.Ref]
			if !ok {
				t.Fatalf("unknown held send %q", step.Ref)
			}
			delete(sends, step.Ref)
			on.gate.Release()
			var got heldSend
			select {
			case got = <-on.done:
			case <-time.After(10 * time.Second):
				t.Fatal("the released send never returned")
			}
			// The Node decides the released mutation even when its client went away (its answer is lost).
			select {
			case <-on.gate.Finished():
			case <-time.After(10 * time.Second):
				t.Fatal("the Node never decided the released send")
			}
			if got.err != nil {
				t.Fatalf("send: %v", got.err)
			}
			intents[step.Ref] = got.dispatch.OperationID
			result := map[string]any{"outcome": string(got.dispatch.Outcome), "state": string(got.dispatch.State), "route": nil}
			if got.dispatch.Route != nil {
				result["route"] = string(*got.dispatch.Route)
			}
			if got.dispatch.Detail != "" {
				result["detail"] = got.dispatch.Detail
			}
			entry["result"] = result
		case "seedLocalMessage", "seedMirroredMessage":
			messages[step.Ref] = h.seedMessage(step.Ref, op == "seedMirroredMessage")
		case "perform":
			id, ok := messages[step.Message]
			if !ok {
				t.Fatalf("unknown message %q", step.Message)
			}
			dispatch, err := h.router.real.PerformIntent(h.ctx, sqlite.MailIntentKind(step.Intent), id, nil, "")
			if err != nil {
				t.Fatalf("perform: %v", err)
			}
			intents[step.Ref] = dispatch.OperationID
			result := map[string]any{"outcome": string(dispatch.Outcome), "state": string(dispatch.State), "route": nil}
			if dispatch.Route != nil {
				result["route"] = string(*dispatch.Route)
			}
			if dispatch.Detail != "" {
				result["detail"] = dispatch.Detail
			}
			entry["result"] = result
		case "restart":
			policy := options.policy
			if len(step.Policy) > 0 {
				policy = parsePolicy(t, step.Policy)
			}
			h.restart(policy)
		case "reachableClient":
			node := sessionNode
			switch step.Node {
			case "", "session":
			case "other":
				node = otherNode
			default:
				t.Fatalf("unknown node %q", step.Node)
			}
			_, ok := h.sup.ReachableSession(h.ctx, node)
			entry["result"] = map[string]any{"client": ok}
		case "holdStatus":
			gates[step.Ref] = h.node.Hold("/v1/status")
			h.probeMayHang.Store(true)
		case "releaseStatus":
			gate, ok := gates[step.Ref]
			if !ok {
				t.Fatalf("unknown gate %q", step.Ref)
			}
			delete(gates, step.Ref)
			gate.Release()
		}
		events := h.log.all()
		entry["events"] = append([]string{}, events[seen:]...)
		seen = len(events)
		modes := make([]any, len(h.accountIDs))
		for index := range h.accountIDs {
			if mode := h.mode(index); mode != "" {
				modes[index] = string(mode)
			}
		}
		entry["modes"] = modes
		entry["status"] = string(h.sup.Status())
		entry["invalidations"] = h.invalidations.Load()
		calls := h.direct.all()
		entry["direct"] = append([]string{}, calls[seenDirect:]...)
		seenDirect = len(calls)
		if len(intents) > 0 {
			states := map[string]any{}
			for ref, operationID := range intents {
				states[ref] = h.intentState(operationID)
			}
			entry["intents"] = states
		}
		entry["nodeMutations"] = h.node.MutationCount()
		trace = append(trace, entry)
	}
	return map[string]any{"trace": trace}
}

// TestVectorReachabilityNothingPendingForGo: since P6-r2's send paths, the Go supervisor and router meet every
// case, the two that hold a send on the wire (sendHeld, release) included.
func TestVectorReachabilityNothingPendingForGo(t *testing.T) {
	vectors, err := contracttest.Load("node-client-v1", "reachability-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	sends := 0
	for _, c := range vectors.Cases {
		if c.Pending.Go != "" {
			t.Errorf("[%s] is pending for Go: %q", c.ID, c.Pending.Go)
		}
		var in struct {
			Steps []struct {
				Op string `json:"op"`
			} `json:"steps"`
		}
		_ = json.Unmarshal(c.Input, &in)
		for _, step := range in.Steps {
			if step.Op == "sendHeld" {
				sends++
			}
		}
	}
	if sends == 0 {
		t.Fatal("no case holds a send any more: the send-path cases moved")
	}
}

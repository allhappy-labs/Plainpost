package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/devicesim"
	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// injectSubjectPrefix matches the provider fake's injected mail
// (cmd/plainpost-provider-fake InjectSubjectPrefix).
const injectSubjectPrefix = "plainpost-load-inject "

// runConfig is one scenario over the provisioned population.
type runConfig struct {
	connection
	Scenario       string // "idle": devices only hold deltas long-polls; "active": the mix below too
	Tenants        int    // 0: every ready tenant
	Duration, Ramp time.Duration
	// ActionInterval is the mean gap between one device's actions (an
	// exponential distribution); Mix weighs the actions.
	ActionInterval time.Duration
	Mix            map[string]float64
	// InjectRate is new mail per second across all users, set on the
	// fake at FakeControl for the measured window.
	InjectRate  float64
	FakeControl string
	Out         string
}

// defaultMix is a reading-heavy app: lists and opens dominate, with some
// triage.
var defaultMix = map[string]float64{"unread": 3, "snapshot": 2, "open": 4, "search": 1, "mark_read": 2, "archive": 1, "bulk_move": 0.5, "status": 1}

var searchWords = []string{"invoice", "meeting", "report", "budget", "travel", "release", "contract", "security", "dinner", "roadmap"}

type report struct {
	Kind            string                    `json:"kind"`
	Scenario        string                    `json:"scenario"`
	StartedAt       time.Time                 `json:"startedAt"`
	MeasuredSeconds float64                   `json:"measuredSeconds"`
	Tenants         int                       `json:"tenants"`
	Devices         int                       `json:"devices"`
	ActionInterval  string                    `json:"actionInterval,omitempty"`
	Mix             map[string]float64        `json:"mix,omitempty"`
	InjectRate      float64                   `json:"injectRate"`
	Injected        uint64                    `json:"injected"`
	Endpoints       map[string]endpointReport `json:"endpoints"`
	Events          map[string]int64          `json:"events"`
}

// events are counters beside the latency series.
type events struct {
	deltaWakes, fastForwards, startFailures, mutationsRejected, cursorResets atomic.Int64
	// newMailSeen counts this run's injected messages a device opened (each once), to compare
	// with the injected total: the difference is mail no device saw in the window.
	newMailSeen atomic.Int64
}

func runScenario(ctx context.Context, p *population, cfg runConfig) error {
	tenants := p.ready()
	if cfg.Tenants > 0 && cfg.Tenants < len(tenants) {
		tenants = tenants[:cfg.Tenants]
	}
	if len(tenants) == 0 {
		return fmt.Errorf("no provisioned tenant is ready; run provision first")
	}
	if cfg.Scenario != "idle" && cfg.Scenario != "active" {
		return fmt.Errorf("unknown scenario %q (idle, active)", cfg.Scenario)
	}
	rec := newRecorder()
	ev := &events{}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	var drivers []*driver
	for _, t := range tenants {
		logical, err := identity.ParseLogicalMailboxID(t.Logical)
		if err != nil {
			return err
		}
		for index := range t.Devices {
			device, err := cfg.open(p.deviceDir(t, index))
			if err != nil {
				return fmt.Errorf("%s device %d: %w", t.Name, index, err)
			}
			key := strconv.Itoa(index)
			drivers = append(drivers, &driver{cfg: &cfg, rec: rec, ev: ev, device: device, tenant: t, key: key, logical: logical,
				cursor: t.Cursors[key], random: rand.New(rand.NewPCG(uint64(len(drivers)), uint64(time.Now().UnixNano())))})
		}
	}
	log.Printf("run %s: %d tenants, %d devices, ramp %s, measure %s", cfg.Scenario, len(tenants), len(drivers), cfg.Ramp, cfg.Duration)
	var wg sync.WaitGroup
	for index, d := range drivers {
		wg.Add(1)
		// Devices start spread over the ramp, so the Node is not met by
		// every first request at once; the ramp is not measured.
		delay := time.Duration(int64(cfg.Ramp) * int64(index) / int64(len(drivers)))
		go func() {
			defer wg.Done()
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
			d.run(ctx)
		}()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(cfg.Ramp + 2*time.Second):
	}
	users := make([]string, 0, len(tenants))
	for _, t := range tenants {
		users = append(users, t.IMAPUser)
	}
	started := time.Now().UTC()
	rec.since.Store(started.UnixNano())
	injectedBefore := setInjection(cfg.FakeControl, cfg.InjectRate, users)
	rec.on.Store(true)
	select {
	case <-ctx.Done():
	case <-time.After(cfg.Duration):
	}
	rec.on.Store(false)
	measured := time.Since(started)
	injectedAfter := setInjection(cfg.FakeControl, 0, nil)
	stop()
	wg.Wait()
	_ = p.update(func() {
		for _, d := range drivers {
			if d.tenant.Cursors == nil {
				d.tenant.Cursors = map[string]string{}
			}
			if d.cursor != "" {
				d.tenant.Cursors[d.key] = d.cursor
			}
		}
	})
	result := report{Kind: "plainpost-loadgen.report.v1", Scenario: cfg.Scenario, StartedAt: started, MeasuredSeconds: measured.Seconds(),
		Tenants: len(tenants), Devices: len(drivers), InjectRate: cfg.InjectRate, Endpoints: rec.report(measured),
		Events: map[string]int64{"deltaWakes": ev.deltaWakes.Load(), "sequenceFastForwards": ev.fastForwards.Load(), "deviceStartFailures": ev.startFailures.Load(), "mutationsRejected": ev.mutationsRejected.Load(), "cursorResets": ev.cursorResets.Load(), "newMailSeen": ev.newMailSeen.Load()}}
	if injectedAfter >= injectedBefore {
		result.Injected = injectedAfter - injectedBefore
	}
	if cfg.Scenario == "active" {
		result.ActionInterval, result.Mix = cfg.ActionInterval.String(), cfg.Mix
	}
	if cfg.Out != "" {
		raw, err := json.MarshalIndent(result, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(cfg.Out, append(raw, '\n'), 0o644); err != nil {
			return err
		}
	}
	fmt.Printf("scenario %s: %d tenants, %d devices, %.0fs measured, %d mails injected\n", cfg.Scenario, len(tenants), len(drivers), measured.Seconds(), result.Injected)
	writeTable(os.Stdout, result.Endpoints)
	fmt.Printf("events: %v\n", result.Events)
	return nil
}

// setInjection sets the fake's injection rate over users and answers how
// many mails it had injected; without a control URL it does nothing.
func setInjection(control string, perSecond float64, users []string) uint64 {
	if control == "" {
		return 0
	}
	client := &http.Client{Timeout: 10 * time.Second}
	var state struct {
		Injected uint64 `json:"injected"`
	}
	if response, err := client.Get(control + "/v1/inject"); err == nil {
		_ = json.NewDecoder(response.Body).Decode(&state)
		response.Body.Close()
	}
	body, _ := json.Marshal(map[string]any{"perSecond": perSecond, "users": users})
	request, _ := http.NewRequest(http.MethodPut, control+"/v1/inject", bytes.NewReader(body))
	if response, err := client.Do(request); err != nil || response.StatusCode != http.StatusNoContent {
		log.Printf("set injection rate %g: %v", perSecond, err)
	} else {
		response.Body.Close()
	}
	return state.Injected
}

// driver is one device behaving like an app: one request at a time (the
// apps' session lane), a deltas long-poll whenever it has nothing else to
// do, and in the active scenario an action now and then.
type driver struct {
	cfg     *runConfig
	rec     *recorder
	ev      *events
	device  *devicesim.Device
	tenant  *tenant
	key     string
	logical identity.LogicalMailboxID
	cursor  string
	random  *rand.Rand

	authority string
	known     []string // message IDs from the last snapshot pages
	// arrived are the injection stamps already measured: a later change to the message
	// (this device's own mark read, archive or move, which on IMAP gives the moved copy a
	// new message ID) is not its arrival again.
	arrived map[string]bool
	toInbox bool // the next bulk move's direction
}

func (d *driver) run(ctx context.Context) {
	if err := d.start(ctx); err != nil {
		if ctx.Err() == nil {
			d.ev.startFailures.Add(1)
			log.Printf("%s device %s: %v", d.tenant.Name, d.key, err)
		}
		return
	}
	next := time.Now().Add(d.gap())
	for ctx.Err() == nil {
		if d.cfg.Scenario == "idle" {
			d.deltas(ctx, clientapi.MaxDeltaWaitMilliseconds)
			continue
		}
		if remaining := time.Until(next); remaining > 50*time.Millisecond {
			d.deltas(ctx, uint32(min(remaining, time.Duration(clientapi.MaxDeltaWaitMilliseconds)*time.Millisecond)/time.Millisecond))
			continue
		}
		d.act(ctx)
		next = time.Now().Add(d.gap())
	}
}

func (d *driver) gap() time.Duration {
	return time.Duration(d.random.ExpFloat64() * float64(d.cfg.ActionInterval))
}

// start reads the delta cursor (a bootstrap read when the state has none),
// and in the active scenario the authority epoch and a first snapshot.
func (d *driver) start(ctx context.Context) error {
	if d.cursor == "" {
		if err := d.bootstrap(ctx); err != nil {
			return err
		}
	}
	if d.cfg.Scenario != "active" {
		return nil
	}
	authority, err := d.device.AuthorityEpoch(ctx, d.logical)
	if err != nil {
		return err
	}
	d.authority = authority
	d.snapshot(ctx)
	return nil
}

// bootstrap reads the delta stream from its start to a current cursor.
func (d *driver) bootstrap(ctx context.Context) error {
	d.cursor = ""
	for {
		page, _, ok := d.deltaPage(ctx, "deltas_bootstrap", clientapi.DeltaRequest{After: d.cursor, Limit: 200})
		if !ok {
			return fmt.Errorf("delta bootstrap failed")
		}
		if page.NextCursor != "" {
			d.cursor = page.NextCursor
		}
		if len(page.Changes) == 0 || page.NextCursor == "" {
			return nil
		}
	}
}

// call is one signed request, recorded under endpoint. A refused sequence
// (a lost lazy write) is moved past and not retried.
func (d *driver) call(ctx context.Context, endpoint, method, path string, body []byte) (devicesim.Response, bool) {
	return d.callWithHeader(ctx, endpoint, method, path, body, nil)
}

func (d *driver) callWithHeader(ctx context.Context, endpoint, method, path string, body []byte, header http.Header) (devicesim.Response, bool) {
	started := time.Now()
	response, err := d.device.DoWithHeader(ctx, method, path, body, header)
	elapsed := time.Since(started)
	if ctx.Err() != nil {
		return response, false
	}
	if err != nil {
		d.rec.record(endpoint, elapsed, 0)
		return response, false
	}
	if last, parseErr := strconv.ParseUint(response.Header.Get(sessionauth.LastSequenceHeader), 10, 64); parseErr == nil {
		if d.device.FastForward(last) == nil {
			d.ev.fastForwards.Add(1)
		}
	}
	d.rec.record(endpoint, elapsed, response.Status)
	return response, response.Status >= 200 && response.Status < 300
}

func (d *driver) deltaPage(ctx context.Context, endpoint string, request clientapi.DeltaRequest) (clientapi.MailDeltaPage, int, bool) {
	body, err := clientapi.EncodeDeltaRequestV1(request)
	if err != nil {
		return clientapi.MailDeltaPage{}, 0, false
	}
	response, ok := d.call(ctx, endpoint, http.MethodPost, "/v1/mail/deltas", body)
	if !ok {
		return clientapi.MailDeltaPage{}, response.Status, false
	}
	page, err := clientapi.DecodeMailDeltaPageV1(response.Body)
	return page, response.Status, err == nil
}

// deltas holds one long-poll; new mail it reports is opened as the app
// shows it, and an injected message's subject dates its arrival.
func (d *driver) deltas(ctx context.Context, wait uint32) {
	page, status, ok := d.deltaPage(ctx, "deltas_wait", clientapi.DeltaRequest{After: d.cursor, Limit: 200, WaitMilliseconds: wait})
	if status == http.StatusConflict {
		// The cursor is no longer valid (the account's mail was read
		// again from scratch): start over, as the apps do.
		d.ev.cursorResets.Add(1)
		if d.bootstrap(ctx) == nil {
			return
		}
	}
	if !ok {
		// A failed poll waits a moment, as an app backs off.
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
		return
	}
	if page.NextCursor != "" {
		d.cursor = page.NextCursor
	}
	if len(page.Changes) == 0 {
		return
	}
	d.ev.deltaWakes.Add(1)
	// The app shows new mail first: messages it does not know yet go before changes to
	// ones it does (its own mutations' echoes), so a page that carries both opens the new.
	changes := slices.Clone(page.Changes)
	slices.SortStableFunc(changes, func(a, b clientapi.Change) int {
		return d.knownRank(a) - d.knownRank(b)
	})
	opened := 0
	for _, change := range changes {
		if change.MessageID == nil || opened == 3 || change.LogicalMailboxID != d.logical {
			continue
		}
		opened++
		message, ok := d.open(ctx, "message_open_new", *change.MessageID)
		if !ok {
			continue
		}
		if stamp, found := strings.CutPrefix(message.Subject, injectSubjectPrefix); found {
			// Mail injected before the window (an earlier run's) is not
			// this run's arrival.
			// (since is 0 during the ramp: nothing is this run's arrival yet.)
			since := d.rec.since.Load()
			if nanos, err := strconv.ParseInt(stamp, 10, 64); err == nil && since != 0 && nanos >= since && !d.arrived[stamp] {
				if d.arrived == nil {
					d.arrived = map[string]bool{}
				}
				d.arrived[stamp] = true
				d.ev.newMailSeen.Add(1)
				visible := time.Since(time.Unix(0, nanos))
				d.rec.record("new_mail_visible", visible, 200)
				if visible > slowArrival {
					// Named, so a slow one can be followed in the Node's log and tables.
					log.Printf("%s device %s: slow arrival of message %q injected %s after %s", d.tenant.Name, d.key, message.ID, time.Unix(0, nanos).UTC().Format(time.RFC3339Nano), visible.Round(time.Millisecond))
				}
			}
		}
		if !slices.Contains(d.known, *change.MessageID) {
			d.known = append(d.known, *change.MessageID)
		}
	}
}

// slowArrival is the new_mail_visible beyond which the arrival is logged.
const slowArrival = 5 * time.Second

// knownRank orders a delta: 0 for a message the device has not seen, 1 otherwise.
func (d *driver) knownRank(change clientapi.Change) int {
	if change.MessageID != nil && slices.Contains(d.known, *change.MessageID) {
		return 1
	}
	return 0
}

func (d *driver) open(ctx context.Context, endpoint, id string) (clientapi.Message, bool) {
	path := "/v1/mail/messages/" + identity.EncodeLogicalMailboxID(d.logical) + "/" + base64.RawURLEncoding.EncodeToString([]byte(id))
	response, ok := d.call(ctx, endpoint, http.MethodGet, path, nil)
	if !ok {
		return clientapi.Message{}, false
	}
	result, err := clientapi.DecodeMessageResultV1(response.Body)
	return result.Message, err == nil
}

// act runs one action drawn from the mix.
func (d *driver) act(ctx context.Context) {
	total := 0.0
	for _, weight := range d.cfg.Mix {
		total += weight
	}
	pick := d.random.Float64() * total
	names := make([]string, 0, len(d.cfg.Mix))
	for name := range d.cfg.Mix {
		names = append(names, name)
	}
	slices.Sort(names)
	action := names[len(names)-1]
	for _, name := range names {
		if pick -= d.cfg.Mix[name]; pick < 0 {
			action = name
			break
		}
	}
	if len(d.known) == 0 && action != "unread" && action != "status" && action != "search" {
		action = "snapshot"
	}
	switch action {
	case "unread":
		d.call(ctx, "unread_counts", http.MethodGet, "/v1/mail/unread-counts", nil)
	case "status":
		d.call(ctx, "status", http.MethodGet, "/v1/status", nil)
	case "snapshot":
		d.snapshot(ctx)
	case "open":
		d.open(ctx, "message_open", d.known[d.random.IntN(len(d.known))])
	case "search":
		body, err := clientapi.EncodeSearchRequestV2(clientapi.SearchRequest{Limit: 25, LogicalMailboxIDs: []identity.LogicalMailboxID{d.logical}, Query: searchWords[d.random.IntN(len(searchWords))]})
		if err == nil {
			d.call(ctx, "search", http.MethodPost, "/v1/search", body)
		}
	case "mark_read":
		read := d.random.IntN(2) == 0
		d.mutate(ctx, "mark_read", clientapi.OperationVariant{Kind: "set_read", Read: &read, MessageIDs: d.pick(1)})
	case "archive":
		ids := d.pick(1)
		d.mutate(ctx, "archive", clientapi.OperationVariant{Kind: "archive", MessageIDs: ids})
		d.forget(ids)
	case "bulk_move":
		destination := "Archive"
		if d.toInbox {
			destination = "INBOX"
		}
		d.toInbox = !d.toInbox
		// A moved message has a new ID in its new mailbox (IMAP): opening the old one is a 404.
		ids := d.pick(10)
		d.mutate(ctx, "bulk_move", clientapi.OperationVariant{Kind: "move", DestinationMailboxPath: destination, MessageIDs: ids})
		d.forget(ids)
	}
}

// snapshot reads the first page (and now and then the second) of the
// account's mail, newest first, and keeps its message IDs.
func (d *driver) snapshot(ctx context.Context) {
	after := ""
	for page := 0; page < 1+d.random.IntN(2); page++ {
		body, err := clientapi.EncodeAccountSnapshotRequestV1(clientapi.AccountSnapshotRequest{After: after, Limit: 50, LogicalMailboxID: d.logical})
		if err != nil {
			return
		}
		response, ok := d.call(ctx, "snapshot", http.MethodPost, "/v1/mail/snapshot", body)
		if !ok {
			return
		}
		result, err := clientapi.DecodeSnapshotPageV1(response.Body)
		if err != nil {
			return
		}
		if page == 0 {
			d.known = d.known[:0]
		}
		for _, message := range result.Messages {
			d.known = append(d.known, message.ID)
		}
		if result.NextCursor == "" {
			return
		}
		after = result.NextCursor
	}
}

// pick is up to n distinct known message IDs, sorted as operations need.
func (d *driver) pick(n int) []string {
	chosen := map[string]bool{}
	for range n * 2 {
		if len(chosen) == n || len(chosen) == len(d.known) {
			break
		}
		chosen[d.known[d.random.IntN(len(d.known))]] = true
	}
	ids := make([]string, 0, len(chosen))
	for id := range chosen {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b string) int { return bytes.Compare([]byte(a), []byte(b)) })
	return ids
}

func (d *driver) forget(ids []string) {
	d.known = slices.DeleteFunc(d.known, func(id string) bool { return slices.Contains(ids, id) })
}

// mutate sends one signed operation, recorded as mutation:<name>, saying it
// understands a "recorded" answer as the apps do, and asks again while the
// Node answers pending (each replay recorded as mutation_replay), for up to
// ten seconds.
func (d *driver) mutate(ctx context.Context, name string, variant clientapi.OperationVariant) {
	if len(variant.MessageIDs) == 0 {
		return
	}
	body, err := d.device.MutationBody(d.logical, d.authority, variant)
	if err != nil {
		return
	}
	endpoint := "mutation:" + name
	deadline := time.Now().Add(10 * time.Second)
	for {
		response, ok := d.callWithHeader(ctx, endpoint, http.MethodPost, "/v1/mutations", body, nil)
		if !ok {
			return
		}
		result, err := clientapi.DecodeMutationResultV1(response.Body)
		if err != nil {
			return
		}
		switch result.State {
		case "pending":
			if time.Now().After(deadline) {
				return
			}
			endpoint = "mutation_replay"
			select {
			case <-ctx.Done():
				return
			case <-time.After(250 * time.Millisecond):
			}
			continue
		case "rejected":
			d.ev.mutationsRejected.Add(1)
			// A stale authority epoch is the usual cause: read it again.
			if authority, err := d.device.AuthorityEpoch(ctx, d.logical); err == nil {
				d.authority = authority
			}
		}
		return
	}
}

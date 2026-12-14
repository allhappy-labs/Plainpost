package ffi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/switcher"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The Direct↔Node switch's requests (phase 6 plan, decision 9; P6-sw; #76): AttachNodeAccount, ReleaseNodeAccounts
// and NodeSwitchDiagnosis, and the AccountsChanged event. core/nodeclient/switcher holds the behaviour; this file
// wires it to the writer core: the store (held per call, so a ResetStore waits for a running op), the core's own
// account registry and facts (CR-5: the switcher no longer asks the host for the app DB's accounts; a sign-in's
// presence is the SecretProbe host request), the NodeSwitchMoving host request, the calendar's source change
// (calendarSourceChanged, after the mail source is written) and the event.
//
// The Node sides (each live membership's trusted Node's lane: switcher.Side) are installed by their Node clients
// through setNodeSwitchSide (#76: one per membership). Without one AttachNodeAccount answers node_unavailable,
// ReleaseNodeAccounts still releases (pulling nothing back) and NodeSwitchDiagnosis reads the stored pending
// switches. The local snoozes are the core's own (switchSnoozes).

// nodeSwitchState is one core's switcher.
type nodeSwitchState struct {
	mu sync.Mutex
	sw *switcher.Switcher
}

// nodeSwitchCores maps each core to its switch state (not a core field: ffi.go is P6-a0's).
var nodeSwitchCores sync.Map // *core → *nodeSwitchState

func (c *core) nodeSwitchState() *nodeSwitchState {
	value, _ := nodeSwitchCores.LoadOrStore(c, &nodeSwitchState{})
	return value.(*nodeSwitchState)
}

// nodeSwitcher is the core's switcher, built on first use.
func (c *core) nodeSwitcher() (*switcher.Switcher, error) {
	st := c.nodeSwitchState()
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.sw == nil {
		sw, err := c.newNodeSwitcher(nil)
		if err != nil {
			return nil, err
		}
		st.sw = sw
	}
	return st.sw, nil
}

// setNodeSwitchSide installs side (a nil Sessions removes side.Key's) on the core's one switcher, and runs its loop
// while any side is installed: the loop stops for the change (a pass in flight ends first) and starts again over
// the new sides. The switcher itself lives as long as the core (SW-5): a pass, an attach and a release from before
// and after a Node client restart still run one at a time and share one pending-switch lock.
func (c *core) setNodeSwitchSide(side switcher.Side) (*switcher.Switcher, error) {
	st := c.nodeSwitchState()
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.sw == nil {
		sw, err := c.newNodeSwitcher(nil)
		if err != nil {
			c.log(api.LogEventLevelWarning, "node client: the switcher: "+err.Error(), "")
			return nil, err
		}
		st.sw = sw
	}
	st.sw.Stop()
	st.sw.SetSide(side)
	if st.sw.Sides() > 0 {
		st.sw.Start(c.ctx)
	}
	return st.sw, nil
}

// closeNodeSwitch stops the switcher's loop and forgets the core (the Node client's close calls it).
func (c *core) closeNodeSwitch() {
	value, ok := nodeSwitchCores.LoadAndDelete(c)
	if !ok {
		return
	}
	st := value.(*nodeSwitchState)
	st.mu.Lock()
	sw := st.sw
	st.sw = nil
	st.mu.Unlock()
	if sw != nil {
		sw.Stop()
	}
}

func (c *core) newNodeSwitcher(snoozes switcher.LocalSnoozes) (*switcher.Switcher, error) {
	return switcher.New(switcher.Config{
		Store:    switchStore{c},
		Facts:    storeFacts{c},
		Accounts: switchAccounts{c},
		Snoozes:  c.switchSnoozes(snoozes), // submit_snooze.go: the local snoozes unless a port was installed
		// CR-11: the Direct Send Later and follow-ups, when the platform declared them (submit_device_jobs.go).
		DeviceJobs: c.switchDeviceJobs(),
		Clock:      wallClock{},
		SourceChanged: func(ctx context.Context, account string, from, to switcher.Route) error {
			return c.switchCalendar(ctx, account, from, to)
		},
		// The give (NodeAccountMove.ensureNodeHasAccount) runs in the host, so the host says whether a move is in
		// flight; a failed request reads as moving (the pass switches on a later run).
		CanSwitch: func(ctx context.Context) bool {
			response, err := c.askHostContext(ctx, api.HostRequest{HostNodeSwitchMoving: &api.HostNodeSwitchMoving{}})
			if err != nil {
				c.log(api.LogEventLevelInfo, "node switch: moving: "+err.Error(), "")
				return false
			}
			return !response.Result.HostNodeSwitchMovingResult.Moving
		},
		Changed: func(change switcher.Change) {
			event := &api.AccountsChanged{AccountIDs: append([]string{}, change.Accounts...)}
			c.emit(api.CoreEvent{AccountsChanged: event})
			c.wakeNodeMirror(false) // P6-h0: the Go loop sees no store signal; a switched account mirrors now
		},
		Logf: func(format string, args ...any) {
			c.log(api.LogEventLevelInfo, "node switch: "+fmt.Sprintf(format, args...), "")
		},
	})
}

// switchCalendar is the calendar half of a switch: calendarSourceChanged after the mail source is written.
// Direct→Node disconnects the device calendar (P7-e1's hook); a calendar with no handler for it yet (no hook, or
// an engine that answers unavailable) has nothing to disconnect.
func (c *core) switchCalendar(ctx context.Context, account string, from, to switcher.Route) error {
	err := c.calendarSourceChanged(ctx, account, api.CalendarRoute(from), api.CalendarRoute(to))
	var problem *CalendarProblem
	if errors.As(err, &problem) && problem.Category == api.CalendarWireProblemCategoryUnavailable {
		return nil
	}
	return err
}

// switchStore is switcher.Store over the writer's store, held for each call (dispatchNodeStore's lock).
type switchStore struct{ c *core }

var errNoStore = coreErr{code: api.CoreErrorCodeStoreUnavailable, message: "the core's store isn't open"}

func (s switchStore) with(fn func(db *sqlite.DB) error) error {
	release := s.c.useStore()
	defer release()
	if s.c.sync.store == nil {
		return errNoStore
	}
	return fn(s.c.sync.store)
}

func (s switchStore) MailSources(ctx context.Context) (sources []store.MailSource, err error) {
	err = s.with(func(db *sqlite.DB) error { sources, err = db.MailSources(ctx); return err })
	return sources, err
}

func (s switchStore) ApplyOps(ctx context.Context, family sqlite.OpFamily, list []json.RawMessage, now func() time.Time) (results []json.RawMessage, err error) {
	err = s.with(func(db *sqlite.DB) error {
		if results, err = db.ApplyOps(ctx, family, list, now); err != nil {
			return err
		}
		s.c.announceSwitchSourceWrites(ctx, db, list, results)
		return nil
	})
	return results, err
}

// announceSwitchSourceWrites is announceSourceWrites for the switcher's own source writes (an attach's
// ReplaceMailSource, a release, a catalog account): each logged its sourceChanged change (P6-e), and MailboxChanged
// at the store's last change wakes the hosts' replay, which ends the account's direct work and reloads the accounts.
func (c *core) announceSwitchSourceWrites(ctx context.Context, db *sqlite.DB, list, results []json.RawMessage) {
	var accounts []string
	for index, raw := range list {
		var op struct {
			Kind      string `json:"kind"`
			AccountID string `json:"accountID"`
			Source    struct {
				AccountID string `json:"accountID"`
			} `json:"source"`
		}
		if json.Unmarshal(raw, &op) != nil {
			continue
		}
		switch op.Kind {
		case "ReplaceMailSource", "ReleaseNodeBackedAccountToDirect":
			accounts = append(accounts, op.Source.AccountID)
		case "CreateNodeBackedAccount":
			// Only an account the op created: one already bound was written by nothing (SW-P2).
			var result sqlite.CreateNodeBackedAccountResult
			if index < len(results) && json.Unmarshal(results[index], &result) == nil && result.Created {
				accounts = append(accounts, result.AccountID)
			}
		}
	}
	if len(accounts) == 0 {
		return
	}
	seq, err := db.LastChangeSeq(ctx)
	if err != nil || seq == 0 {
		return
	}
	for _, account := range accounts {
		if account != "" {
			c.emitMailboxChanged(account, "", seq)
		}
	}
}

func (s switchStore) ClientMetaValue(ctx context.Context, key string) (value string, ok bool, err error) {
	err = s.with(func(db *sqlite.DB) error { value, ok, err = db.ClientMetaValue(ctx, key); return err })
	return value, ok, err
}

func (s switchStore) SetClientMetaValue(ctx context.Context, key, value string) error {
	return s.with(func(db *sqlite.DB) error { return db.SetClientMetaValue(ctx, key, value) })
}

// switchAccounts is switcher.Accounts over the core's registry (CR-5): the accounts are core_accounts' rows, a
// sign-in here is the SecretProbe host request (S1: unreadable unless the answer was definite), a catalog account's
// row is the core's own, and a Node-only account leaves through the core's deletion.
type switchAccounts struct{ c *core }

func (a switchAccounts) LocalAccounts(ctx context.Context) ([]switcher.LocalAccount, error) {
	db, release, err := a.c.readStore(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := db.RegistryAccounts(ctx)
	release()
	if err != nil {
		return nil, err
	}
	out := make([]switcher.LocalAccount, 0, len(rows))
	for _, row := range rows {
		signIn := switcher.SignInUnreadable
		if signedIn, definite := a.c.signInHere(ctx, row); definite && signedIn {
			signIn = switcher.SignedInHere
		} else if definite {
			signIn = switcher.NotSignedInHere
		}
		out = append(out, switcher.LocalAccount{ID: row.ID, Email: row.Email, SignIn: signIn})
	}
	return out, nil
}

func (a switchAccounts) AddNodeAccount(ctx context.Context, account switcher.NewNodeAccount) error {
	row := sqlite.NodeRegistryAccount(account.AccountID, account.ProviderIdentity, account.ProviderKind == "gmail")
	return a.c.withWriterStore(func(db *sqlite.DB) error {
		_, err := db.InsertRegistryAccountIfAbsent(ctx, row, time.Now())
		return err
	})
}

func (a switchAccounts) RemoveNodeAccount(ctx context.Context, source store.MailSource) error {
	generation := source.Generation
	_, err := a.c.deleteRegistryAccount(ctx, source.AccountID, &generation, false)
	return err
}

func init() {
	registerHostRequest(hostRequestSpec{Kind: api.HostNodeSwitchMovingKind,
		Has:       func(r api.HostRequest) bool { return r.HostNodeSwitchMoving != nil },
		HasResult: func(r api.HostResult) bool { return r.HostNodeSwitchMovingResult != nil },
	})
	registerSubmit(submitSpec{Kind: api.ImportNodePendingSwitchesKind, Has: func(r api.Request) bool { return r.ImportNodePendingSwitches != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			if refused, ok := c.switchRefusal(submitted, true); ok {
				return refused
			}
			sw, err := c.nodeSwitcher()
			if err != nil {
				return errorResponseFrom(err)
			}
			in := request.ImportNodePendingSwitches
			entries := make([]switcher.ImportedPendingSwitch, 0, len(in.Entries))
			for _, entry := range in.Entries {
				imported := switcher.ImportedPendingSwitch{AccountID: entry.AccountID, RecordedAt: fromUnixSeconds(entry.RecordedAt),
					ProblemCode: entry.ProblemCode}
				if entry.FailingSince != nil {
					since := fromUnixSeconds(*entry.FailingSince)
					imported.FailingSince = &since
				}
				entries = append(entries, imported)
			}
			added, err := sw.ImportSwiftPendingSwitches(ctx, in.PlainpostAccountID, entries)
			if err != nil {
				return switchError(err)
			}
			return okResponse(api.Result{ImportNodePendingSwitchesResult: &api.ImportNodePendingSwitchesResult{Imported: int64(added)}})
		},
	})
	registerSubmit(submitSpec{Kind: api.AttachNodeAccountKind, Has: func(r api.Request) bool { return r.AttachNodeAccount != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			if refused, ok := c.switchRefusal(submitted, true); ok {
				return refused
			}
			sw, err := c.nodeSwitcher()
			if err != nil {
				return errorResponseFrom(err)
			}
			key := request.AttachNodeAccount.NodeAccountID
			if !sw.HasSide(key) {
				return errorResponse(api.CoreErrorCodeNodeUnavailable, "AttachNodeAccount: that membership's Node client isn't running")
			}
			account := request.AttachNodeAccount.AccountID
			result, err := sw.Attach(ctx, key, account)
			if errors.Is(err, switcher.ErrSessionUnavailable) && !sw.HasSide(key) {
				return errorResponse(api.CoreErrorCodeNodeUnavailable, "AttachNodeAccount: that membership's Node client stopped")
			}
			if err != nil {
				return switchError(err)
			}
			answer := &api.AttachNodeAccountResult{AccountID: account, Outcome: api.AttachNodeAccountResultOutcome(result.Outcome),
				Problem: apiSwitchProblem(result.Problem)}
			if result.Outcome == switcher.AttachMoved {
				c.emit(api.CoreEvent{AccountsChanged: &api.AccountsChanged{AccountIDs: []string{account}}})
			}
			return okResponse(api.Result{AttachNodeAccountResult: answer})
		},
	})
	registerSubmit(submitSpec{Kind: api.ReleaseNodeAccountsKind, Has: func(r api.Request) bool { return r.ReleaseNodeAccounts != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			if refused, ok := c.switchRefusal(submitted, true); ok {
				return refused
			}
			sw, err := c.nodeSwitcher()
			if err != nil {
				return errorResponseFrom(err)
			}
			nodeID := ""
			if request.ReleaseNodeAccounts.NodeID != nil {
				nodeID = strings.ToLower(*request.ReleaseNodeAccounts.NodeID)
			}
			erased := make([]string, 0, len(request.ReleaseNodeAccounts.ErasedNodeIDs))
			for _, id := range request.ReleaseNodeAccounts.ErasedNodeIDs {
				id = strings.ToLower(id)
				if nodeID != "" && id != nodeID {
					return errorResponse(api.CoreErrorCodeInvalidRequest, "ReleaseNodeAccounts: erasedNodeIDs names a Node this release doesn't release")
				}
				erased = append(erased, id)
			}
			// The released Nodes' user records first, while their accounts' sources still name them (#76); an erased
			// Node's unsent object writes go with them (owner decision 2026-11-21).
			err = c.releaseNodeUserRecords(ctx, nodeID)
			if err == nil {
				err = c.dropErasedNodeObjectWrites(ctx, erased)
			}
			switch {
			case errors.Is(err, errNoUserRecordStore):
				return errorResponse(api.CoreErrorCodeStoreUnavailable, "ReleaseNodeAccounts: the core's store isn't open")
			case err != nil:
				return errorResponse(api.CoreErrorCodeInternal, "ReleaseNodeAccounts: user records: "+err.Error())
			}
			result, err := sw.ReleaseNode(ctx, nodeID)
			if errors.Is(err, switcher.ErrSessionUnavailable) {
				return errorResponse(api.CoreErrorCodeNodeUnavailable, "ReleaseNodeAccounts: a live membership's trust can't be read now")
			}
			if err != nil {
				return switchError(err)
			}
			answer := &api.ReleaseNodeAccountsResult{Released: []api.NodeAccountRelease{}, Failed: []api.NodeAccountReleaseFailure{}}
			for id, outcome := range result.Released {
				answer.Released = append(answer.Released, api.NodeAccountRelease{AccountID: id, Outcome: api.NodeAccountReleaseOutcome(outcome)})
			}
			for id, err := range result.Failed {
				answer.Failed = append(answer.Failed, api.NodeAccountReleaseFailure{AccountID: id, Code: switcher.Code(err)})
			}
			sort.Slice(answer.Released, func(i, j int) bool { return answer.Released[i].AccountID < answer.Released[j].AccountID })
			sort.Slice(answer.Failed, func(i, j int) bool { return answer.Failed[i].AccountID < answer.Failed[j].AccountID })
			return okResponse(api.Result{ReleaseNodeAccountsResult: answer})
		},
	})
	registerSubmit(submitSpec{Kind: api.NodeSwitchDiagnosisKind, Has: func(r api.Request) bool { return r.NodeSwitchDiagnosis != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			if refused, ok := c.switchRefusal(submitted, false); ok {
				return refused
			}
			if ctx == nil {
				ctx = c.ctx
			}
			sw, err := c.nodeSwitcher()
			if err != nil {
				return errorResponseFrom(err)
			}
			diagnosis, err := sw.Diagnosis(ctx)
			if err != nil {
				return switchError(err)
			}
			answer := &api.NodeSwitchDiagnosisResult{Pending: []api.NodePendingSwitch{}, Unlisted: append([]string{}, diagnosis.Unlisted...),
				Unavailable: append([]string{}, diagnosis.Unavailable...)}
			for _, entry := range diagnosis.Pending {
				item := api.NodePendingSwitch{AccountID: entry.AccountID, State: api.NodePendingSwitchState(entry.State),
					RecordedAt: unixSeconds(entry.RecordedAt), Problem: apiSwitchProblem(entry.Problem)}
				if entry.FailingSince != nil {
					since := unixSeconds(*entry.FailingSince)
					item.FailingSince = &since
				}
				answer.Pending = append(answer.Pending, item)
			}
			return okResponse(api.Result{NodeSwitchDiagnosisResult: answer})
		},
	})
	registerBounds("attachNodeAccount", func(r api.Request, b *bounds) {
		if a := r.AttachNodeAccount; a != nil {
			b.text("accountID", a.AccountID, api.AttachNodeAccountAccountIDMinLength, api.AttachNodeAccountAccountIDMaxLength)
			b.text("nodeAccountID", a.NodeAccountID, api.AttachNodeAccountNodeAccountIDMinLength, api.AttachNodeAccountNodeAccountIDMaxLength)
		}
	})
	registerBounds("releaseNodeAccounts", func(r api.Request, b *bounds) {
		if release := r.ReleaseNodeAccounts; release != nil {
			b.optionalText("nodeID", release.NodeID, api.ReleaseNodeAccountsNodeIDMinLength, api.ReleaseNodeAccountsNodeIDMaxLength)
			b.items("erasedNodeIDs", len(release.ErasedNodeIDs), 0, api.ReleaseNodeAccountsErasedNodeIDsMaxItems)
			for _, id := range release.ErasedNodeIDs {
				b.text("erasedNodeIDs[]", id, api.ReleaseNodeAccountsErasedNodeIDsItemMinLength, api.ReleaseNodeAccountsErasedNodeIDsItemMaxLength)
			}
		}
	})
	registerBounds("importNodePendingSwitches", func(r api.Request, b *bounds) {
		if in := r.ImportNodePendingSwitches; in != nil {
			b.text("plainpostAccountID", in.PlainpostAccountID, api.ImportNodePendingSwitchesPlainpostAccountIDMinLength,
				api.ImportNodePendingSwitchesPlainpostAccountIDMaxLength)
			b.items("entries", len(in.Entries), 0, api.ImportNodePendingSwitchesEntriesMaxItems)
			for _, entry := range in.Entries {
				b.text("entries.accountID", entry.AccountID, api.ImportedNodePendingSwitchAccountIDMinLength, api.ImportedNodePendingSwitchAccountIDMaxLength)
				if entry.ProblemCode != nil {
					b.text("entries.problemCode", *entry.ProblemCode, 0, api.ImportedNodePendingSwitchProblemCodeMaxLength)
				}
			}
		}
	})
}

// switchRefusal answers the role and entry-point refusals: the switch is the writer's, and a request that may
// wait on the host or the Node is submit only.
func (c *core) switchRefusal(submitted, submitOnly bool) (api.ResponseEnvelope, bool) {
	if submitOnly && !submitted {
		return errorResponse(api.CoreErrorCodeUnsupportedRequest, "the switch waits on the host and the Node: submit only"), true
	}
	if c.config.Role != api.CoreRoleWriter {
		return errorResponse(api.CoreErrorCodeForbidden, "the Direct↔Node switch is the writer core's"), true
	}
	return api.ResponseEnvelope{}, false
}

func switchError(err error) api.ResponseEnvelope {
	var known coreErr
	if errors.As(err, &known) {
		return errorResponse(known.code, known.message)
	}
	if errors.Is(err, context.Canceled) {
		return errorResponse(api.CoreErrorCodeClosed, "the core closed during the switch")
	}
	return nodeStoreError(err)
}

func apiSwitchProblem(problem *switcher.Problem) *api.NodeSwitchProblem {
	if problem == nil {
		return nil
	}
	return &api.NodeSwitchProblem{Reason: api.NodeSwitchProblemReason(problem.Reason), Code: problem.Code, ReportCode: problem.ReportCode}
}

// wallClock is the production nodeclient.Clock.
type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now() }

func (wallClock) NewTimer(d time.Duration) nodeclient.Timer {
	return wallTimer{time.NewTimer(max(d, 0))}
}

type wallTimer struct{ timer *time.Timer }

func (t wallTimer) C() <-chan time.Time { return t.timer.C }
func (t wallTimer) Stop() bool          { return t.timer.Stop() }

func unixSeconds(t time.Time) float64 { return float64(t.UnixNano()) / 1e9 }

func fromUnixSeconds(seconds float64) time.Time {
	return time.Unix(0, int64(seconds*1e9)).UTC()
}

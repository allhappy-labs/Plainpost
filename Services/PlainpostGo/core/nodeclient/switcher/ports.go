// Package switcher is the Direct↔Node switch in the core (phase 6 plan, decision 9; P6-sw): the catalog sync
// (Swift NodeAccountCatalogSync), the pending switch (NodePendingSwitch, its store, planner and runner), the
// attach (NodeAccountSwitch.attach with NodeAttachAdmission), the release to Direct and release-all
// (SyncNodeAccountRelease), the diagnosis facts (NodeAccountSwitchDiagnosis's codes; the words stay Swift), the
// calendar half of a switch (owner decision 10), the snooze hand-off and pull-back (decision 19) and the same for
// a Direct account's Send Later and follow-ups on a device that declares them (CR-11, device_jobs.go).
//
// Every source write goes through the store's ReplaceMailSource, CreateNodeBackedAccount and
// ReleaseNodeBackedAccountToDirect ops (core/store/sqlite/node_sources.go) with the host facts read right before
// the op, so the CAS, the unresolved-work refusals, P5-h2's dropNodeProviderThreads on the way back to Direct
// and P6-th's thread-pass marker on the way in are the store's. The switcher never reads the wall clock.
package switcher

import (
	"context"
	"encoding/json"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Store is what the switcher reads and writes in the core store; *sqlite.DB is the production one.
type Store interface {
	MailSources(ctx context.Context) ([]store.MailSource, error)
	ApplyOps(ctx context.Context, family sqlite.OpFamily, list []json.RawMessage, now func() time.Time) ([]json.RawMessage, error)
	// ClientMetaValue and SetClientMetaValue keep the pending switches (core_store_meta).
	ClientMetaValue(ctx context.Context, key string) (string, bool, error)
	SetClientMetaValue(ctx context.Context, key, value string) error
}

var _ Store = (*sqlite.DB)(nil)

// Trust is the device's verified Node trust as one read (Swift: the broker's trustedNode() and currentAdmission(),
// and VerifiedNodeAttachContextLoader).
type Trust struct {
	// NodeID is the trusted Node (lower-case UUID); "" when the verified trust names none (a Direct device, or
	// this device was removed): every Node-backed account is then a former Node's (Swift's TrustedNode.none).
	NodeID string
	// Membership is the Plainpost account this device is a member of: pending switches are kept per membership,
	// so another Plainpost account doesn't inherit them.
	Membership string
	TrustEpoch uint64
	// ReadWrite is the admission.
	ReadWrite bool
}

// Sessions is one membership's Node side; that membership's Node client (P6-h0, #76) supplies it.
type Sessions interface {
	// Trust reads the verified trust now; nil (no error) only while it can't be read (just after login): nothing
	// is released or switched then. A trust that names no Node is a Trust with NodeID "", not nil; a device with
	// no Node-account membership is a Trust with Membership "". An error may be a ContextRefusal saying which
	// attach-context check refused (healable ones wait; the others stop a switch at once); any other error reads
	// as unavailable.
	Trust(ctx context.Context) (*Trust, error)
	// Session is a signed session on the trusted Node's lane for account (a local account; "" for the
	// membership's own reads: the catalog), and the Node it answers for.
	Session(ctx context.Context, account string) (nodeID string, session nodeclient.Session, err error)
}

// LocalAccount is a device account as the registry has it.
type LocalAccount struct {
	ID    string
	Email string
	// SignIn is whether this device holds the account's provider sign-in (Swift MailProviderSignIn.wasSignedInHere):
	// a release keeps a SignedInHere account, syncing directly, and REMOVES a NotSignedInHere one with its mail,
	// so NotSignedInHere comes only from a read that succeeded (a SecretProbe that answered absent, or a row with no
	// server). Anything else (SignInUnreadable, or the zero value) is never released: that release fails with
	// ErrSignInUnreadable and runs again later.
	SignIn SignIn
}

// SignIn is whether this device holds an account's provider sign-in, as the vault could read it.
type SignIn string

const (
	SignedInHere     SignIn = "signedInHere"
	NotSignedInHere  SignIn = "notSignedInHere"
	SignInUnreadable SignIn = "unreadable"
)

// NewNodeAccount is an account the catalog sync added: its registry row is written (an origin node row).
type NewNodeAccount struct {
	AccountID        string
	ProviderIdentity string
	// ProviderKind is gmail or generic: a gmail one gets Gmail's hosts (Swift MailProviderProfile.gmail).
	ProviderKind string
}

// Accounts is the device's account registry: the core's core_accounts since CR-5 (core/ffi switchAccounts; the
// NodeSwitchAccounts, NodeSwitchAddAccount and NodeSwitchRemoveAccount host requests before), with each account's
// sign-in here read through the vault's SecretProbe.
type Accounts interface {
	LocalAccounts(ctx context.Context) ([]LocalAccount, error)
	// AddNodeAccount writes the registry row of an account CreateNodeBackedAccount created (only when it has none,
	// so a retry after a crash between the two writes is safe).
	AddNodeAccount(ctx context.Context, account NewNodeAccount) error
	// RemoveNodeAccount removes an account that came only through the Node, with its mail (the core's account
	// deletion, its purge fenced at the source's generation).
	RemoveNodeAccount(ctx context.Context, source store.MailSource) error
}

// SnoozeKind is a device-local job kind (decision 19; P6-d1g's core_jobs kinds).
type SnoozeKind string

const (
	DirectSnooze SnoozeKind = "directSnooze"
	DirectRemind SnoozeKind = "directRemind"
)

// LocalSnooze is a pending device-local snooze or Remind Me job.
type LocalSnooze struct {
	// JobID is the job's ID: the Node's job ID it is handed over under, and the one it was pulled back from.
	JobID string
	Kind  SnoozeKind
	DueAt time.Time
	// Payload is the snooze-v1 payload (the bytes a Node snooze_return job carries).
	Payload []byte
}

// LocalSnoozes is the device's local snooze state (P6-d1g owns it; nil until then: nothing to hand off, and a
// pull-back leaves the Node's jobs where they are).
type LocalSnoozes interface {
	// Pending is the account's pending directSnooze and directRemind jobs.
	Pending(ctx context.Context, account string) ([]LocalSnooze, error)
	// Remove deletes a job and its local notification (handed to the Node, or a pull-back undone).
	Remove(ctx context.Context, account, jobID string) error
	// ReturnNow brings the message back to the Inbox now and fires its reminder as a local notification now,
	// then deletes the job (if it has one).
	ReturnNow(ctx context.Context, account string, snooze LocalSnooze) error
	// Adopt creates a local job from a Node job, idempotent by JobID.
	Adopt(ctx context.Context, account string, snooze LocalSnooze) error
}

// DeviceJobKind is a Direct Send Later or follow-up job on this device (core-account-registry design §3.1, CR-11;
// core_jobs kinds).
type DeviceJobKind string

const (
	DirectSendLater DeviceJobKind = "directSendLater"
	DirectFollowUp  DeviceJobKind = "directFollowUp"
)

// DeviceJob is a pending device Send Later or follow-up.
type DeviceJob struct {
	JobID   string
	Kind    DeviceJobKind
	DueAt   time.Time
	DraftID string
	// To and Subject are the Node payload's display data.
	To      []string
	Subject string
	// Alerts is a follow-up's Alert Me.
	Alerts bool
	// Sent: a follow-up's message already went out (the Node holds no draft of it, so it stays here). HeldLocally:
	// a send on this device still holds the follow-up's draft (it goes with that send).
	Sent        bool
	HeldLocally bool
	// Parked: a follow-up that came due here and waits in Follow-ups (#96). A switch ends it (HandedOff): the
	// account's Follow-ups are the Node's from then on, and it already alerted.
	Parked bool
}

// NodeDraftSave is how saving a Send Later's draft to the account's Node went.
type NodeDraftSave struct {
	// Saved: the Node filed it; Digest and Revision are the pin a scheduled_send names.
	Saved            bool
	Digest, Revision string
	// Refused: the Node won't take the draft (Message says why); else, not saved yet: try again on a later pass.
	Refused bool
	Message string
}

// AdoptedDeviceJob is a Node scheduled_send or follow_up a pull-back makes local.
type AdoptedDeviceJob struct {
	JobID   string
	Kind    DeviceJobKind
	DueAt   time.Time
	DraftID string
	// ExpectedSourceGeneration is the Direct source's generation after the release (a Send Later's fence).
	ExpectedSourceGeneration int64
	To                       []string
	Subject                  string
	Alerts                   bool
}

// DeviceJobs is the device's Direct Send Later and follow-up jobs (CR-11): installed only when the platform declared
// deviceJobs at core open (nil: nothing to hand off, and a pull-back leaves the Node's Send Later and follow-ups
// where they are, as before).
type DeviceJobs interface {
	// Pending is the account's scheduled device jobs, Send Laters first.
	Pending(ctx context.Context, account string) ([]DeviceJob, error)
	// SaveForNode saves a Send Later's draft to the account's Node (the account is Node-backed now).
	SaveForNode(ctx context.Context, account string, job DeviceJob) (NodeDraftSave, error)
	// HandedOff ends a job the Node took (a follow-up's pending alert goes).
	HandedOff(ctx context.Context, account, jobID string) error
	// NotHandedOff is a job the Node won't take: a Send Later fails (notHandedOff, the draft kept, the user told);
	// a follow-up stays on this device.
	NotHandedOff(ctx context.Context, account, jobID, message string) error
	// Adopt makes a local job of a Node job, idempotent by JobID; an error leaves the Node's job where it is.
	Adopt(ctx context.Context, account string, job AdoptedDeviceJob) error
	// Remove deletes an adopted job quietly (the Node kept it).
	Remove(ctx context.Context, account, jobID string) error
}

// Route is an account's mail route for the calendar half of a switch.
type Route string

const (
	RouteDirect Route = "direct"
	RouteNode   Route = "node"
)

// Change is what a pass, an attach or a release changed, for the host (event NodeAccountsChanged).
type Change struct {
	// Accounts whose source, listing or pending switch changed. A source write's own sourceChanged change (P6-e)
	// tells the host's replay to end an account's direct work; the switcher carries none of it.
	Accounts []string
}

// Config is the switcher's collaborators. Store, Facts, Accounts and Clock are required; without a side only the
// release and the diagnosis run.
type Config struct {
	Store    Store
	Facts    nodeclient.HostFacts
	Accounts Accounts
	// Sides are the first Node sides (SetSide installs and replaces them later).
	Sides   []Side
	Snoozes LocalSnoozes
	// DeviceJobs are the Direct Send Later and follow-ups on this device (CR-11; nil: none).
	DeviceJobs DeviceJobs
	Clock      nodeclient.Clock
	// SourceChanged is the calendar half (the core's calendarSourceChanged), called right after a source write
	// that changed the route. Its error is logged; the mail switch stands.
	SourceChanged func(ctx context.Context, account string, from, to Route) error
	// CanSwitch: false while a move is giving the Node its copy of an account (Swift ServiceNodeAccounts.moving
	// non-empty). Only a pass asks, before each switch; a move's attach switches its own account. The core's is
	// the NodeSwitchMoving host request (the give runs in the host); a failed request reads as false. nil: always.
	CanSwitch func(ctx context.Context) bool
	// Changed reports a change (nil: nothing).
	Changed func(Change)
	// Logf logs (nil: nothing). It never carries an address or account content: codes and account IDs only.
	Logf func(format string, args ...any)
	// Interval is the pass's period (default 60 s); a waiting switch is checked every RecheckInterval.
	Interval time.Duration
}

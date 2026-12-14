// Package features is the mail core's feature-availability policy (core-account-registry design, §3 and §3.1;
// issue #30): for one account and one feature, whether the feature runs on the account's Sync Node, on this device,
// or not at all, and why not. Plain data in, an answer out: the account's source, the Node's capabilities, and the
// jobs this platform can keep alive (Config.deviceJobs). Nothing here reads a store, the clock or the network.
//
// It replaces the Swift truth table SyncNodeFeatureAvailability.resolve / isDefinitelyHidden and the routing half
// of RemindMeRoute.resolve (Sources/PlainpostCore/SyncNodeFeature.swift, Sources/PlainpostUI/Scheduling/
// RemindMeRoute.swift), and adds Q4 b: a Direct account's Send Later and follow-ups run on the device where the
// platform declares it can keep the job alive (the Mac), and answer needsSync elsewhere (the iPhone).
//
// Protocol/feature-availability-v1/fixtures/availability-v1.json pins it (vector_test.go). The core's
// FeatureAvailability request and the scheduling router (CR-7) call Resolve; the Swift reader arrives with CR-8,
// when the gate asks the core.
package features

// Feature is a feature whose availability depends on the account's mode.
type Feature string

const (
	// Snooze hides a conversation until a time (the Remind Me picker's standard mode).
	Snooze Feature = "snooze"
	// Remind brings a conversation back at a time with a reminder (If no reply, Regardless).
	Remind Feature = "remind"
	// SendLater sends a message at a time.
	SendLater Feature = "sendLater"
	// FollowUp reminds the sender when nobody replied by a time.
	FollowUp Feature = "followUp"
	// Rules runs mail rules on the Node (a Direct account's rules run in the core's Direct sync pass).
	Rules Feature = "rules"
	// Templates syncs templates through the Node's user records.
	Templates Feature = "templates"
)

// All lists every known feature, in a stable order.
func All() []Feature { return []Feature{Snooze, Remind, SendLater, FollowUp, Rules, Templates} }

// Known reports whether f is one of All.
func (f Feature) Known() bool {
	for _, known := range All() {
		if f == known {
			return true
		}
	}
	return false
}

// Capability is the string a Node lists for f in its capabilities (GET /v1/capabilities `features`); "" for an
// unknown feature. Snooze and Remind share the Node's snooze worker.
func (f Feature) Capability() string {
	switch f {
	case Snooze, Remind:
		return "snooze.v1"
	case SendLater:
		return "scheduled_send.v1"
	case FollowUp:
		return "follow_up.v1"
	case Rules:
		return "rules.v1"
	case Templates:
		return "templates.v1"
	}
	return ""
}

// timed reports whether f is a time feature: without a Node, a Direct account is offered Plainpost Sync for it
// (the Needs Plainpost Sync sheet) instead of silently not having it.
func (f Feature) timed() bool { return f == Snooze || f == Remind || f == SendLater || f == FollowUp }

// DeviceJob is a job kind a platform can keep alive past its UI (core-api-v1 Config.deviceJobs, a
// forward-compatible enum): the Mac's service is a LaunchAgent, the iPhone has no writer at a due time.
type DeviceJob string

const (
	DeviceJobSendLater DeviceJob = "sendLater"
	DeviceJobFollowUp  DeviceJob = "followUp"
)

// deviceJob is the device job that runs f for a Direct account, if f needs one. Snooze and Remind run on every
// platform's job runner (phase 6 decision 19), so they need none.
func (f Feature) deviceJob() (DeviceJob, bool) {
	switch f {
	case SendLater:
		return DeviceJobSendLater, true
	case FollowUp:
		return DeviceJobFollowUp, true
	}
	return "", false
}

// SourceKind is where an account's mail comes from, as account_mail_sources says.
type SourceKind string

const (
	// SourceDirect: the device talks to the provider.
	SourceDirect SourceKind = "direct"
	// SourceNodeBacked: the account's mail is on a Sync Node.
	SourceNodeBacked SourceKind = "nodeBacked"
	// SourceUnknown: the source couldn't be read. Not the same as Direct: nothing definite follows from it.
	SourceUnknown SourceKind = "unknown"
)

// Mode is a Node-backed account's lane: following the Node, or in fallback (talking to the provider while the Node
// is unreachable).
type Mode string

const (
	ModeNode     Mode = "node"
	ModeFallback Mode = "fallback"
)

// Membership is whether this device belongs to any Sync Node (team-foundations: a device may hold several).
type Membership string

const (
	MembershipNone    Membership = "none"
	MembershipMember  Membership = "member"
	MembershipUnknown Membership = "unknown"
)

// Inputs is what one answer depends on.
type Inputs struct {
	Source SourceKind
	// Mode is read only for SourceNodeBacked.
	Mode Mode
	// NodeCapabilities is the account's Node's feature list from the lane's handshake; nil while the lane has not
	// completed one (connecting). Read only for SourceNodeBacked.
	NodeCapabilities []string
	// DeviceJobs is what the platform declared at open (Config.deviceJobs). Unknown kinds are ignored.
	DeviceJobs []DeviceJob
	// Membership decides which offer a Direct account gets for a time feature it can't run here.
	Membership Membership
}

// State is the answer's kind.
type State string

const (
	// Available: the account's Node runs it.
	Available State = "available"
	// AvailableOnDevice: this device runs it for a Direct account, and only this device (the copy says so).
	AvailableOnDevice State = "availableOnDevice"
	// Unavailable: the Node runs it but isn't reachable now; nothing is held or queued.
	Unavailable State = "unavailable"
	// Hidden: not here; Reason says why.
	Hidden State = "hidden"
)

// Reason says why an answer is Unavailable or Hidden. The shells map it to copy (RemindMeRoute's toasts and
// sheets); it is never shown as is.
type Reason string

const (
	// ReasonFallback (Unavailable): the Node-backed account is in fallback.
	ReasonFallback Reason = "fallback"
	// ReasonDirect: a Direct account, for a feature that has no device form and no Sync offer (rules, templates).
	ReasonDirect Reason = "direct"
	// ReasonNodeLacksFeature: the Node's capabilities were read and don't list the feature (the server needs an
	// update).
	ReasonNodeLacksFeature Reason = "nodeLacksFeature"
	// ReasonConnecting: Node-backed, but the lane hasn't read the Node's capabilities yet.
	ReasonConnecting Reason = "connecting"
	// ReasonAccountNotOnSync: a Direct account on a device that has a Node membership (the account was left on the
	// device).
	ReasonAccountNotOnSync Reason = "accountNotOnSync"
	// ReasonNeedsSync: a Direct account on a device with no Node membership: offer Plainpost Sync.
	ReasonNeedsSync Reason = "needsSync"
	// ReasonCheckFailed: what decides it couldn't be read (the source, or the device's memberships).
	ReasonCheckFailed Reason = "checkFailed"
)

// Answer is the availability of one feature for one account.
type Answer struct {
	State State
	// Reason is set for Unavailable and Hidden, empty otherwise.
	Reason Reason
	// Definite is set only for Hidden: true when the account certainly can't run the feature (a known Direct source
	// with no device form, or a Node whose capabilities were read and lack it), false when something wasn't read
	// yet. Only a definite hidden may move user data, such as taking a held scheduled message back.
	Definite bool
}

// Usable reports whether the feature can run now, on the Node or on this device.
func (a Answer) Usable() bool { return a.State == Available || a.State == AvailableOnDevice }

// Resolve is the availability of feature for one account.
func Resolve(feature Feature, in Inputs) Answer {
	if !feature.Known() {
		return Answer{State: Hidden, Reason: ReasonCheckFailed}
	}
	switch in.Source {
	case SourceDirect:
		return resolveDirect(feature, in)
	case SourceNodeBacked:
		return resolveNode(feature, in)
	}
	return Answer{State: Hidden, Reason: ReasonCheckFailed}
}

func resolveDirect(feature Feature, in Inputs) Answer {
	if !feature.timed() {
		return Answer{State: Hidden, Reason: ReasonDirect, Definite: true}
	}
	if job, needsJob := feature.deviceJob(); !needsJob || declares(in.DeviceJobs, job) {
		return Answer{State: AvailableOnDevice}
	}
	// A known Direct source can't run it here whatever the memberships say; they choose only the offer.
	switch in.Membership {
	case MembershipNone:
		return Answer{State: Hidden, Reason: ReasonNeedsSync, Definite: true}
	case MembershipMember:
		return Answer{State: Hidden, Reason: ReasonAccountNotOnSync, Definite: true}
	}
	return Answer{State: Hidden, Reason: ReasonCheckFailed, Definite: true}
}

func resolveNode(feature Feature, in Inputs) Answer {
	if in.NodeCapabilities == nil {
		return Answer{State: Hidden, Reason: ReasonConnecting}
	}
	if !contains(in.NodeCapabilities, feature.Capability()) {
		return Answer{State: Hidden, Reason: ReasonNodeLacksFeature, Definite: true}
	}
	if in.Mode == ModeFallback {
		return Answer{State: Unavailable, Reason: ReasonFallback}
	}
	return Answer{State: Available}
}

func declares(jobs []DeviceJob, job DeviceJob) bool {
	for _, declared := range jobs {
		if declared == job {
			return true
		}
	}
	return false
}

func contains(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}

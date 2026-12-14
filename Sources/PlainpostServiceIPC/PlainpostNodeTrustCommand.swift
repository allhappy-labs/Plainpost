import Foundation

/// A trust action on this device's Node account (the Node is the account): set one up from
/// a Server Setup file, join one with a code, add another device, remove one, erase the
/// Node, or read the page's state. On the Mac the app sends these to PlainpostService over
/// XPC: the service owns the Node session, and the Node's chain pages bind the exact signed
/// request that asked for them, so only the process holding the session can read them. On
/// the iPhone the app runs them in process. Either way the device's own key signs, and
/// every answer the Node gives is verified before it is believed.
///
/// Approving a join, removing a device and erasing the Node carry `authenticated`: the
/// app asked for Face ID, Touch ID or the passcode first. The runner refuses them without.
public enum PlainpostNodeTrustCommand: Hashable, Sendable, Codable, CustomStringConvertible {
    /// The page's state, from this device alone (no Node request).
    case state
    /// Syncs the chain with the Node now (and re-sends this device's missing changes to a
    /// Node restored from an older backup), then the state.
    case checkNow
    /// Sets up a Node account from the imported Server Setup file, whose capability ID
    /// must match: this device becomes its first device, labelled `label`. `noOperatorAdmission`
    /// records in the chain that no server may add a device.
    case setUp(capabilityID: Data, label: String, noOperatorAdmission: Bool)
    /// Finishes a setup that was sent but not installed.
    case resumeSetUp
    /// Asks to join with a scanned, pasted or opened code.
    case join(code: String, label: String)
    /// Checks the join this device asked for once.
    case pollJoin
    /// Makes and registers a new code for another device to join with.
    case createCode
    /// Waits a little for a device to ask with the code.
    case waitForJoinRequest
    /// Admits the device that asked, after local authentication.
    case approveJoin(authenticated: Bool)
    /// Forgets the code; the Node lets it expire.
    case cancelCode
    /// Removes another device, after local authentication.
    case removeDevice(deviceID: String, authenticated: Bool)
    /// An admin gives `deviceID`'s person `role` (`admin` or `member`).
    case changeRole(deviceID: String, role: String, authenticated: Bool)
    /// What a new recovery key must bind: the head's account, epoch and Node.
    case recoveryKeyBinding
    /// Adds a recovery key, after local authentication. `evidence` holds only its public
    /// half and its signature: the seed stays in the app.
    case addRecoveryKey(evidence: Data, authenticated: Bool)
    /// Removes the head's recovery key, after local authentication.
    case removeRecoveryKey(authenticated: Bool)
    /// A used recovery key made this device a member, outside this process: pick up the session.
    case recoveredDevice
    /// Erases the Sync Node (the typed confirmation too), after local authentication.
    case erase(confirmation: String, authenticated: Bool)
    /// The user saw the setup-tool notices.
    case acknowledgeNotices
    /// Version 3 (Batch 7): whether the Sync Node can send notifications through
    /// Plainpost's push service, and whether that's on. Asks the Node.
    case notificationsState
    /// Version 3: the Node's signed challenge for turning notifications on. The reply
    /// carries its exact bytes, checked against the Node's key in this device's verified
    /// list of devices.
    case linkChallenge
    /// Version 3: hands the Node Plainpost's server's answer (`result`, as it came), the
    /// server it came from, and the server key the app verified it with.
    case installLink(result: Data, origin: String, centralKeyID: String, centralKey: Data)
    /// Version 3: turns notifications off on the Node.
    case turnOffNotifications
    /// Version 3: the Node's signed order to delete its link, which the app carries to
    /// Plainpost's server after an erase the Node couldn't report there itself.
    case linkDeletionOrder
    /// Version 4 (hosted Plainpost Sync): the Node's search settings (it lists
    /// `search_settings.v1`).
    case searchSettings
    /// Version 4: stores the search default and the listed overrides; the reply carries the
    /// settings after them.
    case updateSearchSettings(PlainpostNodeSearchSettingsUpdate)
    /// Version 4: the account's data export (`node-account.data-export.v1`) as the Node sent
    /// it (it lists `data_export.v1`).
    case dataExport
    /// Version 4: a fresh erase authorization the Node signed (`erase_authorization.v1`), for
    /// the device to send with its erase request to Plainpost Sync.
    case eraseAuthorization
    /// Version 4: this device's session ends after Plainpost Sync erased its Node: the
    /// membership reads erased and the Node's accounts are released. Nothing goes to the
    /// Node, which is gone.
    case leaveErasedHostedNode
    /// Version 4: cancels a start-over the Node has scheduled (`erase_schedule.v1`). Any
    /// member device may; no Apple sign-in.
    case cancelEraseSchedule
    /// This device stops using its Node: its membership, session and journals here are
    /// forgotten and the Node's accounts are released, so the device is Direct again. The
    /// Node is never asked and keeps everything; the device can join again later.
    case stopUsing
    /// Version 5: this device's membership is gone but its own verified chain still admits it:
    /// the membership is rebuilt from that chain, after a chain sync with the Node it names.
    /// `serverAddress` only when the stored session is gone too; `accountID` the chain the person picked
    /// (or a recovery flow found). Nothing is written on the Node.
    case reconnect(serverAddress: String?, label: String, accountID: String?)
    /// Version 7 (#76): `command` for the membership whose account ID is `accountID` (the one the person chose on the
    /// page's Memberships list), never only the active one. A command that makes a membership (setup, join,
    /// recovery, Reconnect) is the device's and ignores it; one nested in another is refused.
    indirect case forMembership(accountID: String, command: PlainpostNodeTrustCommand)

    /// The command wrapped in `forMembership`, or itself.
    public var unscoped: PlainpostNodeTrustCommand {
        if case .forMembership(_, let command) = self { return command.unscoped }
        return self
    }

    /// `self` for `accountID`'s membership; nil leaves it for the active one.
    public func scoped(to accountID: String?) -> PlainpostNodeTrustCommand {
        guard let accountID else { return self }
        return .forMembership(accountID: accountID, command: unscoped)
    }

    /// The join code holds a secret, and a typed confirmation is the user's: neither is
    /// ever logged.
    public var description: String {
        switch self {
        case .state: "state"
        case .checkNow: "checkNow"
        case .setUp: "setUp(redacted)"
        case .resumeSetUp: "resumeSetUp"
        case .join: "join(redacted)"
        case .pollJoin: "pollJoin"
        case .createCode: "createCode"
        case .waitForJoinRequest: "waitForJoinRequest"
        case .approveJoin(let authenticated): "approveJoin(authenticated: \(authenticated))"
        case .cancelCode: "cancelCode"
        case .removeDevice(_, let authenticated): "removeDevice(authenticated: \(authenticated))"
        case .changeRole(_, let role, let authenticated): "changeRole(role: \(role), authenticated: \(authenticated))"
        case .erase(_, let authenticated): "erase(authenticated: \(authenticated))"
        case .recoveryKeyBinding: "recoveryKeyBinding"
        case .addRecoveryKey(_, let authenticated): "addRecoveryKey(authenticated: \(authenticated))"
        case .removeRecoveryKey(let authenticated): "removeRecoveryKey(authenticated: \(authenticated))"
        case .recoveredDevice: "recoveredDevice"
        case .acknowledgeNotices: "acknowledgeNotices"
        case .notificationsState: "notificationsState"
        case .linkChallenge: "linkChallenge"
        case .installLink: "installLink"
        case .turnOffNotifications: "turnOffNotifications"
        case .linkDeletionOrder: "linkDeletionOrder"
        case .searchSettings: "searchSettings"
        case .updateSearchSettings: "updateSearchSettings"
        case .dataExport: "dataExport"
        case .eraseAuthorization: "eraseAuthorization"
        case .leaveErasedHostedNode: "leaveErasedHostedNode"
        case .cancelEraseSchedule: "cancelEraseSchedule"
        case .stopUsing: "stopUsing"
        case .reconnect: "reconnect"
        case .forMembership(_, let command): "forMembership(\(command))"
        }
    }

    /// The wire version of the commands every service reads. A newer app's command an
    /// older service can't read fails as `operationFailed`, never as another command.
    public static let version = 1
    /// The version the notification commands go out with (Batch 7): an older service
    /// refuses them, and the app hides Notifications. Version 2 (the Batch 6 move
    /// commands) is retired: a service refuses it like any envelope it can't read.
    public static let notificationsVersion = 3
    /// The version the hosted Plainpost Sync commands go out with: an older service refuses
    /// them.
    public static let hostedVersion = 4
    /// The version Reconnect goes out with: an older service refuses it.
    public static let reconnectVersion = 5
    /// The version trust v2's role change goes out with: an older service refuses it.
    public static let rolesVersion = 6
    /// The version a command for a named membership goes out with (#76): an older service refuses it, never acts on
    /// its active membership instead.
    public static let membershipVersion = 7

    /// The envelope version this command needs.
    public var wireVersion: Int {
        switch self {
        case .notificationsState, .linkChallenge, .installLink, .turnOffNotifications, .linkDeletionOrder: Self.notificationsVersion
        case .searchSettings, .updateSearchSettings, .dataExport, .eraseAuthorization, .leaveErasedHostedNode, .cancelEraseSchedule: Self.hostedVersion
        case .reconnect: Self.reconnectVersion
        case .changeRole: Self.rolesVersion
        case .forMembership: Self.membershipVersion
        default: Self.version
        }
    }
    /// The bound on either payload on the wire.
    public static let maximumEncodedSize = 256 * 1024

    private struct Envelope: Codable {
        let version: Int
        let command: PlainpostNodeTrustCommand
    }

    public func encoded() throws -> Data {
        let data = try JSONEncoder().encode(Envelope(version: wireVersion, command: self))
        guard data.count <= Self.maximumEncodedSize else { throw PlainpostServiceClientError.operationFailed }
        return data
    }

    public static func decode(_ data: Data) throws -> PlainpostNodeTrustCommand {
        guard data.count <= maximumEncodedSize else { throw PlainpostServiceClientError.operationFailed }
        let envelope = try JSONDecoder().decode(Envelope.self, from: data)
        guard envelope.version == envelope.command.wireVersion else { throw PlainpostServiceClientError.operationFailed }
        return envelope.command
    }
}

/// What a Node-account device knows about its account, for the Sync Node page. Read from
/// this device's Keychain and its verified chain; nothing here is a secret.
public struct PlainpostNodeAccountState: Equatable, Sendable, Codable {
    public enum Membership: String, Equatable, Sendable, Codable {
        /// No Node account on this device.
        case none
        case member
        /// The verified chain removed this device.
        case removed
        /// This device erased its Sync Node.
        case erased
        /// The Keychain item exists but can't be read now.
        case unreadable
    }

    /// The last check of the Node's chain, when there was one.
    public enum Sync: Equatable, Sendable, Codable {
        case current
        /// The Node was restored from an older backup. `resent` of this device's changes
        /// were sent again; `waitingForOtherDevices` when only other devices can re-send theirs.
        case rollback(resent: Int, waitingForOtherDevices: Bool)
        /// The Node's device history couldn't be matched to this device's: it may be behind by more than this device
        /// keeps, or have another history. This device kept its own.
        case fork
        /// The Node couldn't be reached.
        case unreachable
        /// The Node answered with a problem (it isn't ready, or follows another server).
        case notReady
        /// The Node's answer couldn't be checked.
        case failed
        /// The Node no longer knows this device: it was erased and set up again, replaced,
        /// or refused this device's session. Only stopping or setting up again helps.
        case notKnown
        /// The chain goes on with a change a newer Plainpost made (a key kind this build doesn't know): update
        /// Plainpost. Never a security problem.
        case updateRequired
    }

    public struct Device: Equatable, Sendable, Codable, Identifiable {
        public let id: String
        /// The device's platform: `macos`, `ios`, or another (shown as another device).
        public let platform: String
        public let label: String?
        public let isThisDevice: Bool
        /// The UTC day (`YYYY-MM-DD`) the Node last accepted a signed request from this
        /// device, as its last Check Now read it (`device_activity.v1`). Nil when unknown: an
        /// older Node, a failed read, a device the Node never heard from, or this device. An
        /// older service leaves it out of its state, which reads as nil.
        public let lastSeenDay: String?
        /// The device's person's role: `admin` or `member` (nil from an older service).
        public let role: String?
        /// The device belongs to the same person as this device.
        public let isSamePerson: Bool?

        public init(id: String, platform: String, label: String?, isThisDevice: Bool, lastSeenDay: String? = nil, role: String? = nil, isSamePerson: Bool? = nil) {
            self.id = id
            self.platform = platform
            self.label = label
            self.isThisDevice = isThisDevice
            self.lastSeenDay = lastSeenDay
            self.role = role
            self.isSamePerson = isSamePerson
        }

        public var isAdmin: Bool { role == "admin" }
    }

    public struct Notice: Equatable, Sendable, Codable {
        public enum Kind: String, Equatable, Sendable, Codable {
            case addedBySetupTool, removedBySetupTool, addedByRecoveryKey, recoveryKeyAdded, recoveryKeyRemoved
            /// A member admitted a device for themselves (shown to admins, who can remove it).
            case addedByMember
            /// An admin changed a person's role.
            case roleChanged
        }
        public let kind: Kind
        public let deviceLabel: String?
        public let platform: String?
        /// When this device accepted the change. Never a date the other side chose.
        public let date: Date?
        /// The device that made the change (`addedByMember`, `roleChanged`).
        public let byLabel: String?
        /// The new role (`roleChanged`).
        public let role: String?
        /// The added device, which an admin may remove (`addedByMember`).
        public let deviceID: String?

        public init(kind: Kind, deviceLabel: String?, platform: String?, date: Date? = nil, byLabel: String? = nil, role: String? = nil, deviceID: String? = nil) {
            self.date = date
            self.kind = kind
            self.deviceLabel = deviceLabel
            self.platform = platform
            self.byLabel = byLabel
            self.role = role
            self.deviceID = deviceID
        }
    }

    /// One of this device's memberships (team-foundations design §2.2): a tenant, its Node, and this device in it.
    public struct MembershipSummary: Equatable, Sendable, Codable, Identifiable {
        /// The account (tenant) ID.
        public let id: String
        public let nodeID: String
        /// The Node's address, host only, for display; nil without a stored session.
        public let host: String?
        /// This device's label in that tenant.
        public let label: String
        /// The tenant's audience in its verified head: `personal` or `team` (nil without a verified head).
        public let audience: String?
        /// This device's person's role there: `admin` or `member`.
        public let role: String?
        /// The verified chain removed this device, or it erased that Node.
        public let ended: Bool
        /// The membership the rest of this state describes (devices, role, recovery key, notices): the one the
        /// command named (`forMembership`, #76), else the active one.
        public let isActive: Bool
        /// The mail addresses this device has through that Node, lowercased and sorted.
        public let addresses: [String]
        /// That Node's client status as the core persisted it (#76: one client per membership; `NodeClientStatusRow.state`:
        /// `connected`, `connectedDirectly`, `reconnectRequired`, …, `unknown` while its row is stale); nil when no
        /// account here names the Node or the status didn't read.
        public let status: String?

        public init(id: String, nodeID: String, host: String?, label: String, audience: String?, role: String?, ended: Bool, isActive: Bool, addresses: [String], status: String? = nil) {
            self.id = id
            self.nodeID = nodeID
            self.host = host
            self.label = label
            self.audience = audience
            self.role = role
            self.ended = ended
            self.isActive = isActive
            self.addresses = addresses
            self.status = status
        }
    }

    public var membership: Membership
    /// Every membership this device holds, oldest first; the page's own (`isActive`) is among them.
    public var memberships: [MembershipSummary] = []
    /// Mail addresses this device has through more than one membership's Node: one mailbox in two tenants, which no
    /// Node can see across tenants (§8), so the device warns.
    public var sharedAddresses: [String] = []
    /// This device holds a working session (false: in the chain, but needs a code to connect).
    public var hasSession: Bool
    /// The Node's address, host only, for display.
    public var host: String?
    /// The verified head's devices (the Sync Node itself isn't listed).
    public var devices: [Device]
    public var sync: Sync?
    /// A join this device asked for waits for the other device's approval.
    public var joinPending: Bool
    /// A setup was sent but not installed; `resumeSetUp` finishes it.
    public var setUpPending: Bool
    public var notices: [Notice]
    /// The head holds a recovery key. It is no device, and never in `devices`.
    public var hasRecoveryKey: Bool
    /// When this device first saw that key.
    public var recoveryKeySavedAt: Date?
    public var recoveryKeyID: String?
    /// The device that added that key has been removed since. It may be a thief's key: replace it.
    public var recoveryKeyMadeByRemovedDevice = false
    /// No membership (`membership == .none`), yet Node-backed accounts are kept here: the
    /// membership went missing without anyone choosing to leave, so nothing was released.
    /// The page says so; Stop Using lets the accounts go.
    public var membershipMissing = false
    /// When this device first found it missing: one incident, so its system alert sounds once.
    public var membershipMissingSince: Date?
    /// This device's role in its account: `admin` or `member` (nil without a verified head).
    public var role: String?
    /// Admins add other people, change roles and erase; members manage their own devices.
    public var isAdmin: Bool { role == "admin" }

    public init(
        membership: Membership = .none, hasSession: Bool = false, host: String? = nil, devices: [Device] = [],
        sync: Sync? = nil, joinPending: Bool = false, setUpPending: Bool = false, notices: [Notice] = [],
        hasRecoveryKey: Bool = false, recoveryKeySavedAt: Date? = nil
    ) {
        self.hasRecoveryKey = hasRecoveryKey
        self.recoveryKeySavedAt = recoveryKeySavedAt
        self.membership = membership
        self.hasSession = hasSession
        self.host = host
        self.devices = devices
        self.sync = sync
        self.joinPending = joinPending
        self.setUpPending = setUpPending
        self.notices = notices
    }

    public static let none = PlainpostNodeAccountState()
}

/// Why a trust action didn't happen. Plain causes the page turns into short sentences.
public enum PlainpostNodeTrustFailure: String, Equatable, Sendable, Codable {
    /// Approve, remove and erase need local authentication first.
    case notAuthenticated
    /// The code expired or was used, or the request window closed.
    case expired
    /// Not a join code.
    case invalidCode
    /// The Node refused (a wrong code, another account's code, or a change it won't take).
    case refused
    /// This device already belongs to another Sync Node.
    case alreadyMember
    /// The Node's chain doesn't admit this device.
    case notAdmitted
    /// The Node couldn't be reached.
    case unreachable
    /// The Node answered with a problem; try again later.
    case unavailable
    /// The Node's answer failed a check.
    case untrusted
    /// The Node serves no client at this app's protocol level: the person has to update Plainpost.
    case appUpdateRequired
    /// This device has no Node account (or no session) for the action.
    case notMember
    /// A device can't remove itself.
    case cannotRemoveThisDevice
    /// The Sync Node itself can't be removed.
    case cannotRemoveNode
    /// Only an admin may do this (another person's device, a role, an erase).
    case notAdmin
    /// The change would leave the account without an admin.
    case lastAdmin
    /// The server needs a newer version to take this change, or this build to read the chain.
    case updateRequired
    /// The Server Setup file isn't one that sets up a Sync Node, or isn't the imported one.
    case wrongServerSetup
    /// The Node already holds an account.
    case setUpRefused
    /// The typed confirmation doesn't match.
    case confirmationMismatch
    /// The erase is waiting for the server's operator (an external backup copy).
    case eraseNeedsOperator
    /// This device's identity isn't created yet (the app creates it first).
    case noDeviceIdentity
    /// Another action is running.
    case busy
    /// The device's name can't be used as its name on the Sync Node.
    case invalidName
    /// Batch 7, notification replies only: the Sync Node can't send notifications through
    /// Plainpost's push service (an older release).
    case notificationsUnavailable
    /// Notification replies only: the Sync Node refused Plainpost's server's answer (it is
    /// set up with another Plainpost server, or the request took too long).
    case linkRefused
    /// Reconnect: no verified chain on this device lists its own keys and a Sync Node.
    case reconnectNoChain
    /// Reconnect: the stored session is gone, so the server's address is needed.
    case reconnectNeedsAddress
    /// Reconnect: that isn't a server address.
    case reconnectWrongAddress
    /// Reconnect: the Node's verified chain removed this device.
    case reconnectRemoved
    /// Reconnect: the server refused this device's signature (it may be the wrong address).
    case reconnectNotRecognized
    /// Reconnect: the server at the address just typed refused this device's signature.
    case reconnectNotRecognizedAtAddress
    /// Reconnect: the chains here belong to another server than the kept accounts.
    case reconnectOtherServer
    /// Reconnect: several chains fit; the reply's outcome lists them.
    case reconnectChoose
}

/// A chain Reconnect can use, for the person to pick.
public struct PlainpostNodeReconnectChoice: Equatable, Sendable, Codable, Identifiable {
    public let accountID: String
    public let nodeID: String
    /// The server's address from its stored session, when that's here.
    public let host: String?
    public var id: String { accountID }

    public init(accountID: String, nodeID: String, host: String?) {
        self.accountID = accountID
        self.nodeID = nodeID
        self.host = host
    }
}

/// The Sync Node's notifications through Plainpost's push service (Batch 7), for the page.
public struct PlainpostNodeNotifications: Equatable, Sendable, Codable {
    public enum State: String, Equatable, Sendable, Codable {
        case on, off, turningOff
        /// The Node's link stopped working: turn notifications on again.
        case stopped
    }
    /// The Node can link to Plainpost's push service (it lists `central_link.v1`).
    public var available: Bool
    public var state: State
    /// What Plainpost's server includes (display only, never gates anything here).
    public var features: [String]
    public var expiresAt: Date?
    /// The Node says Plainpost's push service refused this link. No features and no date
    /// without this is a list the Node hasn't fetched yet.
    public var notEntitled: Bool

    public init(available: Bool, state: State, features: [String] = [], expiresAt: Date? = nil, notEntitled: Bool = false) {
        self.available = available
        self.state = state
        self.features = features
        self.expiresAt = expiresAt
        self.notEntitled = notEntitled
    }

    public static let unavailable = PlainpostNodeNotifications(available: false, state: .off)
}

/// A hosted Node's search settings (`node-sync.search-settings.v1`), for Settings ›
/// Plainpost Sync. Mail account IDs are base64url, as the Node writes them.
public struct PlainpostNodeSearchSettings: Hashable, Sendable, Codable {
    public struct Account: Hashable, Sendable, Codable {
        /// The logical mailbox ID, base64url.
        public let logicalMailboxID: String
        /// `inherit`, `on` or `off`.
        public let override: String
        /// The setting in force.
        public let bodyIndex: Bool
        /// Its mail is still being reindexed.
        public let rebuilding: Bool

        public init(logicalMailboxID: String, override: String, bodyIndex: Bool, rebuilding: Bool) {
            self.logicalMailboxID = logicalMailboxID
            self.override = override
            self.bodyIndex = bodyIndex
            self.rebuilding = rebuilding
        }
    }

    /// The account default.
    public let bodyIndex: Bool
    public let accounts: [Account]

    public init(bodyIndex: Bool, accounts: [Account]) {
        self.bodyIndex = bodyIndex
        self.accounts = accounts
    }
}

/// A search settings change: the default, and the overrides to change (only each one's
/// `logicalMailboxID` and `override` are read; `.inherit` clears one).
public struct PlainpostNodeSearchSettingsUpdate: Hashable, Sendable, Codable {
    public let bodyIndex: Bool
    public let overrides: [PlainpostNodeSearchSettings.Account]

    public init(bodyIndex: Bool, overrides: [PlainpostNodeSearchSettings.Account]) {
        self.bodyIndex = bodyIndex
        self.overrides = overrides
    }
}

/// The answer to a `PlainpostNodeTrustCommand`: the state after it, and what the action
/// produced. No secret but the join code this device made, for it to show.
public struct PlainpostNodeTrustReply: Equatable, Sendable, Codable {
    public struct JoinCode: Equatable, Sendable, Codable, CustomStringConvertible {
        /// The `plainpost-join:v1?...` link. It holds the code's secret: never logged.
        public let url: String
        public let expiresAt: Date

        public init(url: String, expiresAt: Date) {
            self.url = url
            self.expiresAt = expiresAt
        }

        public var description: String { "JoinCode(redacted, expiresAt: \(expiresAt))" }
    }

    public struct JoinRequest: Equatable, Sendable, Codable {
        public let deviceID: String
        public let platform: String
        public let label: String
        /// Already in the account: approving makes no change to it.
        public let existingMember: Bool

        public init(deviceID: String, platform: String, label: String, existingMember: Bool) {
            self.deviceID = deviceID
            self.platform = platform
            self.label = label
            self.existingMember = existingMember
        }
    }

    public enum Outcome: Equatable, Sendable, Codable {
        case none
        case setUp
        case joinRequested
        case joinWaiting
        case joined
        case code(JoinCode)
        case waitingForRequest
        case joinRequest(JoinRequest)
        case approved(JoinRequest)
        case removed(deviceID: String)
        /// The device's person now has `role`.
        case roleChanged(deviceID: String, role: String)
        case erased
        /// Batch 7, notification replies only.
        case notifications(PlainpostNodeNotifications)
        /// The Node's challenge result, exactly as it sent it, already checked.
        case linkChallenge(Data)
        /// The Node's deletion order and the server to carry it to.
        case linkDeletionOrder(origin: String, order: Data)
        /// Hosted Plainpost Sync: the Node's search settings.
        case searchSettings(PlainpostNodeSearchSettings)
        /// The `node-account.data-export.v1` bytes as the Node sent them.
        case dataExport(Data)
        /// The `node-account.erase-authorization.v1` Node document bytes as the Node sent them.
        case eraseAuthorization(Data)
        /// True: a scheduled erase was cancelled; false: nothing was scheduled.
        case eraseScheduleCancelled(Bool)
        /// What a new recovery key must bind.
        /// `origin` is the Node's address, for the page of a key on your own server.
        case recoveryKeyBinding(accountID: String, personID: String, role: String, nodeID: String, nodeSigningKeyDigest: Data, origin: String?)
        case recoveryKeyAdded
        case recoveryKeyRemoved
        /// This device's membership was rebuilt from its own verified chain.
        case reconnected
        /// Reconnect: more than one chain fits; the person picks one (failure `reconnectChoose`).
        case reconnectChoices([PlainpostNodeReconnectChoice])
    }

    public var state: PlainpostNodeAccountState
    public var outcome: Outcome
    public var failure: PlainpostNodeTrustFailure?

    public init(state: PlainpostNodeAccountState, outcome: Outcome = .none, failure: PlainpostNodeTrustFailure? = nil) {
        self.state = state
        self.outcome = outcome
        self.failure = failure
    }

    /// The bound on a reply on the wire: a data export (at most 7 MiB, base64 inside the
    /// reply) fits.
    public static let maximumReplySize = 12 * 1_048_576

    private struct Envelope: Codable {
        let version: Int
        let reply: PlainpostNodeTrustReply
    }

    public func encoded() throws -> Data {
        let data = try JSONEncoder().encode(Envelope(version: PlainpostNodeTrustCommand.version, reply: self))
        guard data.count <= Self.maximumReplySize else { throw PlainpostServiceClientError.operationFailed }
        return data
    }

    public static func decode(_ data: Data) throws -> PlainpostNodeTrustReply {
        guard data.count <= maximumReplySize else { throw PlainpostServiceClientError.operationFailed }
        let envelope = try JSONDecoder().decode(Envelope.self, from: data)
        guard envelope.version == PlainpostNodeTrustCommand.version else { throw PlainpostServiceClientError.operationFailed }
        return envelope.reply
    }
}

/// Runs Node-account trust actions: the service over XPC on the Mac, the in-process runner
/// on the iPhone.
public protocol PlainpostNodeTrustPerforming: Sendable {
    func performNodeTrustCommand(_ command: PlainpostNodeTrustCommand) async throws -> PlainpostNodeTrustReply
}

/// The data export holds the person's records, the erase authorization lets Central erase the
/// account and a join code lets a device join: none reaches a `Mirror`, `dump` or `print` of the
/// reply (each reads the mirror). Only their sizes, and the code's expiry, do.
extension PlainpostNodeTrustReply.Outcome: CustomReflectable {
    public var customMirror: Mirror {
        switch self {
        case .dataExport(let bytes): Mirror(self, children: ["dataExport": "redacted (\(bytes.count) bytes)"], displayStyle: .enum)
        case .eraseAuthorization(let bytes): Mirror(self, children: ["eraseAuthorization": "redacted (\(bytes.count) bytes)"], displayStyle: .enum)
        case .none: Mirror(self, children: [:], displayStyle: .enum)
        case .setUp: Mirror(self, children: [:], displayStyle: .enum)
        case .joinRequested: Mirror(self, children: [:], displayStyle: .enum)
        case .joinWaiting: Mirror(self, children: [:], displayStyle: .enum)
        case .joined: Mirror(self, children: [:], displayStyle: .enum)
        case .code(let code): Mirror(self, children: ["code": "redacted (expires \(code.expiresAt))"], displayStyle: .enum)
        case .waitingForRequest: Mirror(self, children: [:], displayStyle: .enum)
        case .joinRequest(let request): Mirror(self, children: ["joinRequest": request], displayStyle: .enum)
        case .approved(let request): Mirror(self, children: ["approved": request], displayStyle: .enum)
        case .removed(let deviceID): Mirror(self, children: ["removed": deviceID], displayStyle: .enum)
        case .roleChanged(let deviceID, let role): Mirror(self, children: ["roleChanged": deviceID, "role": role], displayStyle: .enum)
        case .erased: Mirror(self, children: [:], displayStyle: .enum)
        case .notifications(let value): Mirror(self, children: ["notifications": value], displayStyle: .enum)
        case .linkChallenge(let wire): Mirror(self, children: ["linkChallenge": wire], displayStyle: .enum)
        case .linkDeletionOrder(let origin, let order): Mirror(self, children: ["origin": origin, "order": order], displayStyle: .enum)
        case .searchSettings(let settings): Mirror(self, children: ["searchSettings": settings], displayStyle: .enum)
        case .eraseScheduleCancelled(let cancelled): Mirror(self, children: ["eraseScheduleCancelled": cancelled], displayStyle: .enum)
        case .recoveryKeyBinding: Mirror(self, children: [:], displayStyle: .enum)
        case .recoveryKeyAdded: Mirror(self, children: [:], displayStyle: .enum)
        case .recoveryKeyRemoved: Mirror(self, children: [:], displayStyle: .enum)
        case .reconnected: Mirror(self, children: [:], displayStyle: .enum)
        case .reconnectChoices(let choices): Mirror(self, children: ["reconnectChoices": choices.count], displayStyle: .enum)
        }
    }
}

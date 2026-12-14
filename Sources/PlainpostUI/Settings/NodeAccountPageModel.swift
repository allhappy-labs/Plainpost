import Combine
import Foundation
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostCore
import PlainpostNodeTransport
import PlainpostServiceIPC
import SwiftUI

/// The Sync Node page of a device whose Sync Node is its account (Batch 5), on both
/// platforms: its state, and the flows that change it (Set Up a Sync Node, Join with a Code,
/// Add a Device, Remove, Erase). It runs every action through `performer`: the service over
/// XPC on the Mac, the in-process runner on the iPhone. It never touches the Node itself.
///
/// Approving a join, removing a device and erasing the Node ask for Face ID, Touch ID or the
/// passcode here first; nothing is sent when that fails.
@MainActor
public final class NodeAccountPageModel: ObservableObject {
    /// Set Up a Sync Node, and the routing of an imported Server Setup file to it.
    public enum Activity: Equatable {
        case idle
        case working
        case failed(String)
    }

    /// Join with a Code, on the new device.
    public enum JoinFlow: Equatable {
        case idle
        /// A shared link was opened: the sheet asks before it sends anything.
        case confirming(String)
        case sending
        /// The other device hasn't approved yet.
        case waiting
        case joined
        case failed(String)
    }

    /// Add a Device, on a connected device.
    public enum AddDeviceFlow: Equatable {
        case idle
        case creating
        case showing(PlainpostNodeTrustReply.JoinCode)
        case requested(PlainpostNodeTrustReply.JoinCode, PlainpostNodeTrustReply.JoinRequest)
        case approving(PlainpostNodeTrustReply.JoinRequest)
        case approved(PlainpostNodeTrustReply.JoinRequest)
        case expired
        case failed(String)

        /// Making or showing the code, before any device asks to join.
        public var isCodeStage: Bool {
            switch self {
            case .creating, .showing, .expired, .failed: true
            case .idle, .requested, .approving, .approved: false
            }
        }
    }

    public struct Dependencies {
        public var performer: any PlainpostNodeTrustPerforming
        public var authenticator: any LocalApprovalAuthenticating
        /// The Mac app creates the device identity before a setup or a join: the service
        /// never creates one. A no-op on the iPhone, whose runner creates it in process.
        public var prepareIdentity: @MainActor () throws -> Void
        /// This device's name, as other devices will see it.
        public var deviceLabel: String
        /// The Server Setup file slot ("Set Up a Sync Node" imports into it).
        public var profileStore: any SyncNodeBootstrapProfileStoring
        /// A membership appeared or ended: the host refreshes its account root and mail.
        public var membershipChanged: @MainActor () -> Void
        /// How often a waiting join checks again.
        public var pollInterval: Duration
        /// The app's own Keychain read: this device holds a Node-account membership, or a
        /// setup or join it started. Without one the page sends nothing to the runner (on the
        /// Mac, no XPC at all): a Direct device asks nothing. A read error counts as none
        /// here (`keychainHint` answers true on one); the runner still fails closed for every action.
        public var localMembershipHint: @MainActor () -> Bool
        /// The app's own Keychain read for the setup page: with no membership here, a verified chain still lists this
        /// device's keys and a Sync Node (`NodeAccountReconnect.hasSavedChain`), so Reconnect is offered. Local, like
        /// the hint above: nothing goes to the runner for it.
        /// Runs off the main actor.
        public var reconnectHint: @Sendable () -> Bool
        /// Where the incident of a missing membership whose alert already sounded is kept, so it alerts once.
        public var defaults: UserDefaults = .standard
        /// Recovers this fresh device with a recovery key, in the app: the seed never goes to
        /// the runner. Nil where recovery isn't available (previews).
        public var recoverDevice: RecoverDevice?
        /// Keep a recovery this device sent and never saw finish: say whether one waits, finish
        /// it once the person agreed, or drop it.
        public var pendingRecovery: (@Sendable () throws -> Bool)?
        public var resumeRecovery: (@Sendable () async throws -> Bool)?
        public var cancelRecovery: (@Sendable () throws -> Void)?
        /// The system's alert for a new trust notice.
        public var securityAlert: @MainActor (String) -> Void

        public typealias RecoverDevice = @Sendable (_ key: RecoveryKey, _ origin: NodeEndpointURL, _ label: String, _ dropping: [AccountDeviceID], _ expectedNodeID: AccountDeviceID?) async throws -> Void

        public init(
            performer: any PlainpostNodeTrustPerforming,
            authenticator: any LocalApprovalAuthenticating,
            prepareIdentity: @escaping @MainActor () throws -> Void = {},
            deviceLabel: String,
            profileStore: any SyncNodeBootstrapProfileStoring,
            membershipChanged: @escaping @MainActor () -> Void = {},
            pollInterval: Duration = .seconds(2),
            localMembershipHint: @escaping @MainActor () -> Bool = { true },
            reconnectHint: @escaping @Sendable () -> Bool = { false },
            recoverDevice: RecoverDevice? = nil,
            pendingRecovery: (@Sendable () throws -> Bool)? = nil,
            resumeRecovery: (@Sendable () async throws -> Bool)? = nil,
            cancelRecovery: (@Sendable () throws -> Void)? = nil,
            securityAlert: @escaping @MainActor (String) -> Void = { PlainpostSyncSecurityAlert.post($0) }
        ) {
            self.securityAlert = securityAlert
            self.recoverDevice = recoverDevice
            self.pendingRecovery = pendingRecovery
            self.resumeRecovery = resumeRecovery
            self.cancelRecovery = cancelRecovery
            self.performer = performer
            self.authenticator = authenticator
            self.prepareIdentity = prepareIdentity
            self.deviceLabel = deviceLabel
            self.profileStore = profileStore
            self.membershipChanged = membershipChanged
            self.pollInterval = pollInterval
            self.localMembershipHint = localMembershipHint
            self.reconnectHint = reconnectHint
        }
    }

    /// The hint from this device's Keychain: a membership, a setup journal, a pending join, or
    /// a membership that went missing with Node-backed accounts kept. A read that fails is a
    /// hint too: the runner then reports `.unreadable` ("couldn't read … Try again") instead of
    /// the page offering a first-time setup over a membership it couldn't see.
    public nonisolated static func keychainHint(_ store: NodeAccountStore) -> @MainActor () -> Bool {
        {
            do {
                return try !store.loadMemberships().isEmpty || store.loadGenesisJournal() != nil || store.loadPendingJoin() != nil
                    || store.loadMissingMembership() != nil
            } catch {
                return true
            }
        }
    }

    @Published public private(set) var state: PlainpostNodeAccountState?
    @Published public private(set) var isChecking = false
    @Published public private(set) var setUp: Activity = .idle
    @Published public private(set) var join: JoinFlow = .idle
    @Published public private(set) var addDevice: AddDeviceFlow = .idle
    /// A page shows the add-a-device code itself (onboarding's Your iPhone and this Mac): the
    /// sheet opens only for the request to approve and what follows.
    @Published public var showsAddDeviceCodeInline = false
    /// The device a removal runs for, and why the last one failed.
    @Published public private(set) var removingDeviceID: String?
    @Published public private(set) var deviceMessage: String?
    @Published public private(set) var erase: Activity = .idle
    /// Erase's confirmation, and the phrase typed into it. The page presents it (not its row), so
    /// a redraw of the list never closes it.
    @Published public var isEraseConfirmationPresented = false
    @Published public var eraseConfirmationText = ""
    /// Stop Using This Server: its confirmation, and how the last one went.
    @Published public var isStopUsingConfirmationPresented = false
    @Published public private(set) var stopUsingActivity: Activity = .idle
    /// Notifications through Plainpost's push service (Batch 7).
    @Published public internal(set) var notifications: NotificationsDisplay = .hidden
    @Published public internal(set) var notificationsMessage: String?
    /// Set by every host of a Node-account page: Sign in with Apple and Plainpost's server.
    public var notificationsDriver: NotificationsDriver?
    var notificationsWorking = false
    /// The Mac's way to buy the push add-on, once it's on offer. Nil means nothing is for sale.
    var buyPushAddOn: (@MainActor () async -> Void)?
    /// The Set Up a Sync Node file picker.
    @Published public var isSetUpImporterPresented = false
    /// A Server Setup file waits for the person's answer about the setup tool.
    @Published public var serverAdditionsChoice: SyncNodeBootstrapProfile?
    /// The Join with a Code sheet on the Sync Node page.
    @Published public var isJoinPresented = false
    /// The same sheet over the window a shared link opened in.
    @Published public var isLinkJoinPresented = false

    /// The host's dependencies, its `performer` scoped to the membership the person chose (`showMembership`, #76):
    /// every command on the page and its sub-models (notifications, recovery key, Plainpost Sync) acts on that one.
    public let dependencies: Dependencies
    /// The membership the person chose on the Memberships list; nil shows the active one.
    @Published public private(set) var selectedMembershipID: String?
    private let membershipScope = NodeAccountMembershipScope()
    /// Called when the person chooses another membership (the hosts point a move at it).
    public var onSelectedMembershipChanged: (@MainActor (String?) -> Void)?
    /// The Node of the membership the page shows (#76): the chosen one's, nil while the active one shows. The hosts'
    /// Node reads for the page (its status and mail-account catalog, `PlainpostAppRuntime.showPageNode`) follow it.
    public var shownNodeID: String? {
        selectedMembershipID.flatMap { id in state?.memberships.first { $0.id == id }?.nodeID }
    }
    /// Called when `shownNodeID` changes: a membership chosen, or the chosen one gone.
    public var onShownNodeChanged: (@MainActor (String?) -> Void)?
    /// Saving, replacing and removing this account's recovery key.
    public private(set) lazy var recoveryKey = PlainpostSyncRecoveryKeyModel(page: self)
    /// Using a recovery key on this device.
    public private(set) lazy var useRecoveryKey = PlainpostSyncUseRecoveryKeyModel(page: self)
    @Published public var isUseRecoveryKeyPresented = false
    /// A recovery this device sent never finished: Finish or Cancel.
    @Published public private(set) var pendingRecoveryPrompt = false

    /// Finish: the person agreed.
    public func finishPendingRecovery() async {
        do {
            if try await dependencies.resumeRecovery?() == true { await recovered() }
        } catch {
            deviceMessage = PlainpostSyncCopy.useRecoveryKeyFailed
        }
        pendingRecoveryPrompt = (try? dependencies.pendingRecovery?()) == true
    }

    /// Cancel: the journal goes.
    public func cancelPendingRecovery() {
        try? dependencies.cancelRecovery?()
        pendingRecoveryPrompt = false
    }

    /// A used recovery key made this device a member: the runner picks up the session.
    func recovered() async {
        _ = await run(.recoveredDevice)
        dependencies.membershipChanged()
        onMembershipChanged?()
    }
    /// Called with `membershipChanged` (the host's account root follows).
    public var onMembershipChanged: (@MainActor () -> Void)?
    private var joinTask: Task<Void, Never>?
    private var addDeviceTask: Task<Void, Never>?
    private var cancelCodeTask: Task<Void, Never>?
    /// Each start and cancel of Add a Device: a code that arrives for an older one is withdrawn.
    private var addDeviceGeneration: UInt64 = 0
    /// When a waiting join stops checking: the code's expiry plus the Node's 5-minute window.
    private var joinDeadline: Date?
    /// The views that can show a link's Join sheet, newest last; only the newest presents.
    @Published public private(set) var linkPresenters: [UUID] = []

    public init(dependencies: Dependencies) {
        var scoped = dependencies
        scoped.performer = NodeAccountScopedPerformer(base: dependencies.performer, scope: membershipScope)
        self.dependencies = scoped
    }

    deinit {
        joinTask?.cancel()
        addDeviceTask?.cancel()
    }

    // MARK: What the page shows

    /// The Node-account page shows only when this device has a Node account (or one is
    /// being set up or joined, or one went missing with its accounts kept); without one the
    /// page offers the entry points. A membership the Keychain can't read reaches here as
    /// `.unreadable` (`localMembershipHint` asks the runner on a read error too), never as
    /// the entry points: a first-time setup offered over a membership the device couldn't see
    /// hid that it was still a member.
    public static func ownsPage(_ state: PlainpostNodeAccountState?) -> Bool {
        guard let state else { return false }
        switch state.membership {
        case .member, .removed, .erased, .unreadable: return true
        case .none: return state.setUpPending || state.joinPending || state.membershipMissing
        }
    }

    public var ownsPage: Bool { Self.ownsPage(state) }

    /// The device has a working Node account.
    public var isNodeAccount: Bool { state?.membership == .member }

    /// One row of the Memberships list (shared by both apps).
    public struct MembershipRow: Equatable, Identifiable {
        public let id: String
        public let title: String
        public let detail: String
        public let isShown: Bool
        public let ended: Bool
    }

    /// The Memberships list: shown only once this device holds more than one (the page itself keeps showing one
    /// membership until team features ship, team-foundations design §4.4).
    public var membershipRows: [MembershipRow] {
        guard let memberships = state?.memberships, memberships.count > 1 else { return [] }
        return memberships.map { membership in
            var parts: [String] = []
            switch membership.audience {
            case "personal": parts.append(NodeAccountCopy.membershipPersonal)
            case "team": parts.append(NodeAccountCopy.membershipTeam)
            default: break
            }
            switch membership.role {
            case "admin": parts.append(NodeAccountCopy.membershipAdmin)
            case "member": parts.append(NodeAccountCopy.membershipMember)
            default: break
            }
            if membership.ended { parts.append(NodeAccountCopy.membershipEnded) } else if membership.isActive { parts.append(NodeAccountCopy.membershipShown) }
            if !membership.ended, let status = NodeAccountCopy.membershipStatus(membership.status) { parts.append(status) }
            parts.append(contentsOf: membership.addresses)
            return MembershipRow(
                id: membership.id, title: membership.host ?? NodeAccountCopy.membershipUnknownServer,
                detail: parts.joined(separator: " · "), isShown: membership.isActive, ended: membership.ended)
        }
    }

    /// Shows `id`'s membership on the page (#76): its devices, role, recovery key and notifications, and every action
    /// from here on acts on it. Nil shows the active one again.
    public func showMembership(_ id: String?) async {
        let next = id
        guard next != selectedMembershipID else { return }
        selectedMembershipID = next
        membershipScope.set(next)
        // What the page showed belonged to the other membership.
        cancelAddDevice()
        deviceMessage = nil
        notificationsMessage = nil
        onSelectedMembershipChanged?(next)
        await refresh()
        onShownNodeChanged?(shownNodeID)
        if state?.membership == .member, state?.hasSession == true { await checkNow() }
        await loadNotifications()
    }

    /// The warning when one mail address is in two memberships; nil when none is.
    public var sharedAddressWarning: String? {
        guard let shared = state?.sharedAddresses, !shared.isEmpty else { return nil }
        return NodeAccountCopy.sharedAddressWarning(shared)
    }

    /// Your own server no longer knows this device (erased and set up again, or replaced): the
    /// page offers only Stop Using and Set Up Again, since nothing else can work. Plainpost
    /// Sync keeps its own page.
    public func serverForgotThisDevice(_ wording: NodeWording = .current) -> Bool {
        !wording.isHosted && state?.membership == .member && state?.sync == .notKnown
    }

    /// Stop Using This Server is offered: this device has, or had, your own server.
    public func offersStopUsing(_ wording: NodeWording = .current) -> Bool {
        // A membership gone missing keeps the accounts until the person lets them go, hosted or not.
        if state?.membershipMissing == true { return true }
        guard !wording.isHosted, let membership = state?.membership else { return false }
        return membership == .member || membership == .removed || membership == .erased
    }

    /// Add a Device and Remove can succeed: connected, and the Node's device list matches
    /// this device's (not forked, not waiting for other devices to re-send).
    public var canChangeDevices: Bool {
        guard let state, state.membership == .member, state.hasSession else { return false }
        switch state.sync {
        case .fork?, .rollback(_, true)?, .notKnown?: return false
        default: return true
        }
    }

    /// A join or setup the user started, so the runner is asked even without a hint.
    private var flowActive: Bool {
        switch join {
        case .sending, .waiting, .joined: return true
        default: break
        }
        return setUp == .working
    }

    var overview: SyncNodeOverview { overview(turnOnOffered: false) }

    /// The overview where this build offers Turn on Plainpost Sync (the hosted no-Node and erased states).
    func overview(turnOnOffered: Bool) -> SyncNodeOverview {
        SyncNodeOverview(nodeAccount: .init(state: state, isChecking: isChecking, setUp: setUp, join: join, turnOnOffered: turnOnOffered, reconnecting: reconnecting == .working))
    }

    // MARK: Reconnect

    /// Reconnect This iPhone / This Mac: rebuilds a lost membership from this device's own verified chain.
    @Published public private(set) var reconnecting: Activity = .idle
    /// The server's address prompt, when the stored session is gone too.
    @Published public var isReconnectAddressPresented = false
    @Published public var reconnectAddress = ""
    /// Several chains fit: the person picks the server.
    @Published public var isReconnectPickerPresented = false
    @Published public private(set) var reconnectChoices: [PlainpostNodeReconnectChoice] = []
    /// The address last given, for a pick that follows it.
    private var lastReconnectAddress: String?
    /// This device's Keychain still holds a chain that lists it (`Dependencies.reconnectHint`), as last read.
    @Published private var savedChainHere = false

    /// The setup page offers Reconnect This iPhone / This Mac: no membership here (and none missing with its
    /// accounts kept, whose page offers it itself), yet a verified chain here still lists this device. The owner's
    /// iPhone (2026-11-18) had nothing else left to say it had a server, so it showed only Set Up and Join.
    public var offersReconnect: Bool { savedChainHere && !ownsPage }

    /// Reconnects; with `address` after the prompt asked for it, `accountID` after a pick (or a recovery flow).
    /// True when this device is a member again.
    @discardableResult
    public func reconnectThisDevice(address: String? = nil, accountID: String? = nil) async -> Bool {
        guard reconnecting != .working else { return false }
        reconnecting = .working
        if let address { lastReconnectAddress = address }
        let reply = await run(.reconnect(serverAddress: address ?? lastReconnectAddress, label: NodeAccountCopy.validLabel(dependencies.deviceLabel), accountID: accountID))
        switch reply?.failure {
        case nil where reply != nil:
            reconnecting = .idle
            reconnectAddress = ""
            lastReconnectAddress = nil
            reconnectChoices = []
            await load()
            return true
        case .reconnectChoose?:
            reconnecting = .idle
            if case .reconnectChoices(let choices)? = reply?.outcome { reconnectChoices = choices }
            isReconnectPickerPresented = !reconnectChoices.isEmpty
        case .reconnectNeedsAddress?:
            reconnecting = .idle
            isReconnectAddressPresented = true
        case let failure?:
            reconnecting = .failed(NodeAccountCopy.message(for: failure))
            if failure == .reconnectWrongAddress { isReconnectAddressPresented = true }
        default:
            reconnecting = .failed(NodeAccountCopy.message(for: .unavailable))
        }
        return false
    }

    /// The person picked a server.
    public func pickReconnect(_ choice: PlainpostNodeReconnectChoice) async {
        isReconnectPickerPresented = false
        await reconnectThisDevice(accountID: choice.accountID)
    }

    /// The prompt's Reconnect.
    public func submitReconnectAddress() async {
        isReconnectAddressPresented = false
        await reconnectThisDevice(address: reconnectAddress)
    }

    // MARK: Loading

    /// Reads the state (no Node request), then checks the Node when connected and finishes
    /// a setup or a join this device left waiting.
    public func load() async {
        await refresh()
        guard let state else { return }
        if state.setUpPending, setUp == .idle {
            await run(.resumeSetUp)
        }
        if state.joinPending, joinTask == nil, join == .idle {
            join = .waiting
            startJoinPolling()
        }
        if state.membership == .member, state.hasSession { await checkNow() }
        await loadNotifications()
        await deliverPendingLinkDeletions()
    }

    public func refresh() async {
        // Asked at launch and whenever the app comes back: a use whose answer was lost waits for the
        // person, and nothing joins this device unasked.
        pendingRecoveryPrompt = (try? dependencies.pendingRecovery?()) == true
        guard dependencies.localMembershipHint() || flowActive else {
            // Nothing in this device's Keychain: no Node account, and nothing is asked.
            if state != PlainpostNodeAccountState.none { apply(.none, wasNodeAccount: isNodeAccount) }
            await readSavedChain()
            return
        }
        let reply = await run(.state)
        if reply?.state.membership == .unreadable {
            // A Keychain read the runner couldn't make now: try once more shortly.
            Task { [weak self] in
                try? await Task.sleep(for: .seconds(5))
                await self?.run(.state)
            }
        }
        await readSavedChain()
    }

    /// Whether the setup page may offer Reconnect, read only while it shows (a member's page never asks), off the
    /// main actor: the read lists the Keychain's chains and loads each head.
    private func readSavedChain() async {
        guard !ownsPage else {
            savedChainHere = false
            return
        }
        let hint = dependencies.reconnectHint
        let saved = await Task.detached(priority: .userInitiated) { hint() }.value
        if saved != savedChainHere { savedChainHere = saved }
    }

    /// Checks the Node's chain now (Retry, Check Again, Send Again).
    public func checkNow() async {
        guard !isChecking, dependencies.localMembershipHint() else { return }
        isChecking = true
        defer { isChecking = false }
        await run(.checkNow)
    }

    public func acknowledgeNotices() async {
        await run(.acknowledgeNotices)
    }

    @discardableResult
    func run(_ command: PlainpostNodeTrustCommand) async -> PlainpostNodeTrustReply? {
        let wasNodeAccount = state.map { $0.membership == .member } ?? false
        let reply: PlainpostNodeTrustReply
        do {
            reply = try await dependencies.performer.performNodeTrustCommand(command)
        } catch {
            return nil
        }
        apply(reply.state, wasNodeAccount: wasNodeAccount)
        return reply
    }

    private func apply(_ next: PlainpostNodeAccountState, wasNodeAccount: Bool) {
        // Each new notice also gets the system's alert, once; the banner stays until it is seen.
        for notice in next.notices where !(state?.notices.contains(notice) ?? false) {
            dependencies.securityAlert(NodeAccountCopy.notice(notice))
        }
        if next.membershipMissing, shouldAlertMissing(next) {
            dependencies.securityAlert(NodeAccountCopy.membershipMissingTitle(device: NodeAccountCopy.thisDevice, wording: .current))
        }
        state = next
        // The chosen membership went (Stop Using it, a Reconnect): the page shows the active one again.
        if let selected = selectedMembershipID, !next.memberships.contains(where: { $0.id == selected }), next.membership != .unreadable {
            selectedMembershipID = nil
            membershipScope.set(nil)
            onSelectedMembershipChanged?(nil)
            onShownNodeChanged?(nil)
        }
        // Only a definite answer changes membership: an unreadable read (or a missing membership whose accounts
        // were kept) never tells the hosts this device left, which would rebuild its accounts and drop its calendar.
        guard let isMember = Self.definiteMembership(next) else { return }
        if isMember != (lastDefiniteMembership ?? wasNodeAccount) {
            dependencies.membershipChanged()
            onMembershipChanged?()
        }
        lastDefiniteMembership = isMember
    }

    static let membershipMissingAlertedKey = "plainpost.sync-node.membership-missing-alerted.v1"

    /// Once per incident (its first sighting's date), across launches; without a date (an older service), once per
    /// process.
    private func shouldAlertMissing(_ next: PlainpostNodeAccountState) -> Bool {
        guard let since = next.membershipMissingSince?.timeIntervalSince1970 else { return state?.membershipMissing != true }
        guard dependencies.defaults.object(forKey: Self.membershipMissingAlertedKey) as? Double != since else { return false }
        dependencies.defaults.set(since, forKey: Self.membershipMissingAlertedKey)
        return true
    }

    /// The last definite membership `apply` reported, so an unreadable read in between is no change.
    private var lastDefiniteMembership: Bool?

    /// Whether `state` says this device is (true) or definitely isn't (false) a Node-account member: a member,
    /// or none, removed or erased. Nil while it can't say: no state yet, an unreadable membership, or one that went
    /// missing with its Node-backed accounts kept. Both apps' hosts follow only a definite answer.
    public nonisolated static func definiteMembership(_ state: PlainpostNodeAccountState?) -> Bool? {
        guard let state else { return nil }
        switch state.membership {
        case .member: return true
        case .unreadable: return nil
        case .none: return state.membershipMissing ? nil : false
        case .removed, .erased: return false
        }
    }

    // MARK: Set Up a Sync Node (§1.3)

    public func presentSetUpImporter() {
        setUp = .idle
        isSetUpImporterPresented = true
    }

    /// The picked Server Setup file: imported into the one Server Setup slot, then set up.
    public func completeSetUpImport(_ result: Result<[URL], Error>) {
        isSetUpImporterPresented = false
        guard case .success(let urls) = result, urls.count == 1, let url = urls.first else {
            setUp = .failed(NodeAccountCopy.importFailed)
            return
        }
        let importer = SyncNodeBootstrapImportViewModel(store: dependencies.profileStore)
        importer.importFile(at: url)
        guard case .imported = importer.presentation, let profile = try? importer.loadProfile() else {
            setUp = .failed(NodeAccountCopy.importFailed)
            return
        }
        // Your own server: the person chooses whether its setup tool may add devices.
        serverAdditionsChoice = profile
    }

    /// The answer to "May your server's setup tool add devices?", then the setup.
    public func answerServerAdditions(allow: Bool) {
        guard let profile = serverAdditionsChoice else { return }
        serverAdditionsChoice = nil
        Task { await setUp(profile: profile, noOperatorAdmission: !allow) }
    }

    /// Sets up the Sync Node a Server Setup file names; only a genesis file (v3) can.
    /// `noOperatorAdmission` goes into the chain and can't change later.
    public func setUp(profile: SyncNodeBootstrapProfile, noOperatorAdmission: Bool) async {
        guard setUp != .working else { return }
        guard profile.purpose == .genesis else {
            setUp = .failed(NodeAccountCopy.message(for: .wrongServerSetup))
            return
        }
        setUp = .working
        do { try dependencies.prepareIdentity() } catch {
            setUp = .failed(NodeAccountCopy.message(for: .noDeviceIdentity))
            return
        }
        let reply = await run(.setUp(capabilityID: profile.capabilityID, label: NodeAccountCopy.validLabel(dependencies.deviceLabel), noOperatorAdmission: noOperatorAdmission))
        if let failure = reply?.failure {
            setUp = .failed(NodeAccountCopy.message(for: failure))
        } else if reply == nil {
            setUp = .failed(NodeAccountCopy.message(for: .unavailable))
        } else {
            setUp = .idle
        }
    }

    /// Finishes a setup this device sent but never saw installed (`state.setUpPending`), whatever the
    /// last attempt said: Plainpost Sync's Try Again after a lost answer, when `load()` (which resumes
    /// only from `.idle`) would not.
    public func resumeSetUp() async {
        guard setUp != .working, state?.setUpPending == true else { return }
        setUp = .working
        let reply = await run(.resumeSetUp)
        if let failure = reply?.failure {
            setUp = .failed(NodeAccountCopy.message(for: failure))
        } else if reply == nil {
            setUp = .failed(NodeAccountCopy.message(for: .unavailable))
        } else {
            setUp = .idle
        }
    }

    // MARK: Join with a Code (§2.1, §2.2)

    public func presentJoin() {
        if case .waiting = join { isJoinPresented = true; return }
        join = .idle
        isJoinPresented = true
    }

    /// A `plainpost-join:` link opened from another app (AirDrop, Messages, a scan). Nothing
    /// is sent until the user confirms in the sheet.
    @discardableResult
    public func openJoinLink(_ url: URL) -> Bool {
        guard url.scheme == "plainpost-join" else { return false }
        switch join {
        case .sending, .waiting: break // One join at a time; the sheet shows it.
        default: join = .confirming(url.absoluteString)
        }
        // The page's own Join sheet, when it is up, shows it; otherwise the newest window.
        if !isJoinPresented { isLinkJoinPresented = true }
        return true
    }

    /// Where a link's Join sheet presents: one view at a time, the newest that registered
    /// (a Settings sheet over the iPhone's mail, the Mac's frontmost window).
    func registerLinkPresenter(_ id: UUID) {
        linkPresenters.removeAll { $0 == id }
        linkPresenters.append(id)
    }

    func unregisterLinkPresenter(_ id: UUID) {
        linkPresenters.removeAll { $0 == id }
    }

    public func join(code text: String) async {
        switch join {
        case .sending, .waiting: return
        default: break
        }
        let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
        guard trimmed.hasPrefix("plainpost-join:") else {
            join = .failed(NodeAccountCopy.message(for: .invalidCode))
            return
        }
        joinDeadline = (try? NodeJoinCode.parse(trimmed)).map { $0.expiresAt.addingTimeInterval(NodeAccountLimits.pendingDeviceLifetime) }
        join = .sending
        do { try dependencies.prepareIdentity() } catch {
            join = .failed(NodeAccountCopy.message(for: .noDeviceIdentity))
            return
        }
        guard let reply = await run(.join(code: trimmed, label: NodeAccountCopy.validLabel(dependencies.deviceLabel))) else {
            join = .failed(NodeAccountCopy.joinMessage(for: .unavailable))
            return
        }
        if let failure = reply.failure {
            join = .failed(NodeAccountCopy.joinMessage(for: failure))
            return
        }
        join = .waiting
        startJoinPolling()
    }

    private func startJoinPolling() {
        joinTask?.cancel()
        let interval = dependencies.pollInterval
        let deadline = joinDeadline ?? Date().addingTimeInterval(NodeAccountLimits.maximumOfferLifetime + NodeAccountLimits.pendingDeviceLifetime)
        joinTask = Task { [weak self] in
            var backoff = interval
            while !Task.isCancelled {
                guard let self else { return }
                let reply = await self.run(.pollJoin)
                switch reply?.failure {
                case nil where reply == nil, .unreachable?, .unavailable?:
                    // A Node away for a moment: ask again, more slowly, while the code holds.
                    guard Date() < deadline else {
                        self.join = .failed(NodeAccountCopy.joinMessage(for: reply?.failure ?? .unavailable))
                        self.joinTask = nil
                        return
                    }
                    backoff = min(backoff * 2, .seconds(30))
                    try? await Task.sleep(for: backoff)
                    continue
                case let failure?:
                    self.join = .failed(NodeAccountCopy.joinMessage(for: failure))
                    self.joinTask = nil
                    return
                case nil:
                    backoff = interval
                }
                if reply?.outcome == .joined {
                    self.join = .joined
                    break
                }
                try? await Task.sleep(for: interval)
            }
            self?.joinTask = nil
        }
    }

    public func dismissJoin() {
        isJoinPresented = false
        isLinkJoinPresented = false
        switch join {
        case .waiting: break // Keeps checking; the page says so.
        default: join = .idle
        }
    }

    /// The Node's host the code names, for the confirmation.
    static func host(ofCode text: String) -> String? {
        (try? NodeJoinCode.parse(text))?.origin.url.host
    }

    // MARK: Add a Device (§2.1, §2.2 steps 4–7)

    public func startAddDevice() async {
        switch addDevice {
        case .creating, .showing, .requested, .approving: return
        default: break
        }
        // A start cancelled before it ran (the page that asked has gone) makes nothing.
        guard canChangeDevices, !Task.isCancelled else { return }
        addDeviceGeneration &+= 1
        let generation = addDeviceGeneration
        addDevice = .creating
        // A Cancel just before must reach the runner first, or it would cancel this code.
        await cancelCodeTask?.value
        guard generation == addDeviceGeneration, !Task.isCancelled else {
            if generation == addDeviceGeneration { addDevice = .idle }
            return
        }
        let reply = await run(.createCode)
        guard generation == addDeviceGeneration, !Task.isCancelled else {
            // Cancelled while the code was being made: the code that arrived is withdrawn,
            // and nothing waits on it. The withdrawal can't name a code, so while a newer
            // start is making its own it waits: that start's code replaces this one.
            if case .code? = reply?.outcome, !newerStartUnderWay(than: generation) {
                cancelCodeTask = Task { await run(.cancelCode) }
            }
            if generation == addDeviceGeneration { addDevice = .idle }
            return
        }
        guard let reply else {
            addDevice = .failed(NodeAccountCopy.message(for: .unavailable))
            return
        }
        guard case .code(let code) = reply.outcome else {
            addDevice = .failed(NodeAccountCopy.message(for: reply.failure ?? .unavailable))
            return
        }
        addDevice = .showing(code)
        addDeviceTask?.cancel()
        addDeviceTask = Task { [weak self] in await self?.waitForRequest(code) }
    }

    /// A start after `generation` holds Add a Device (making, showing or using its code).
    private func newerStartUnderWay(than generation: UInt64) -> Bool {
        guard generation != addDeviceGeneration else { return false }
        switch addDevice {
        case .creating, .showing, .requested, .approving: return true
        default: return false
        }
    }

    private func waitForRequest(_ code: PlainpostNodeTrustReply.JoinCode) async {
        while !Task.isCancelled, addDevice == .showing(code) {
            guard let reply = await run(.waitForJoinRequest) else {
                try? await Task.sleep(for: dependencies.pollInterval)
                continue
            }
            guard addDevice == .showing(code) else { return }
            switch (reply.outcome, reply.failure) {
            case (.joinRequest(let request), _):
                addDevice = .requested(code, request)
                return
            case (_, .expired?):
                addDevice = .expired
                return
            case (_, let failure?):
                addDevice = .failed(NodeAccountCopy.message(for: failure))
                return
            default:
                // Waiting: never ask again at once (a Node that answers straight away).
                try? await Task.sleep(for: dependencies.pollInterval)
                continue
            }
        }
    }

    /// The user tapped Approve on "<label> wants to join": local authentication, then the
    /// admission.
    public func approveJoin() async {
        guard case .requested(_, let request) = addDevice else { return }
        do {
            try await dependencies.authenticator.authenticate(reason: NodeAccountCopy.approveReason(label: request.label))
        } catch {
            deviceMessage = NodeAccountCopy.message(for: .notAuthenticated)
            return
        }
        deviceMessage = nil
        addDevice = .approving(request)
        guard let reply = await run(.approveJoin(authenticated: true)) else {
            addDevice = .failed(NodeAccountCopy.message(for: .unavailable))
            return
        }
        if case .approved(let approved) = reply.outcome {
            addDevice = .approved(approved)
        } else {
            addDevice = .failed(NodeAccountCopy.message(for: reply.failure ?? .unavailable))
        }
    }

    public func cancelAddDevice() {
        addDeviceTask?.cancel()
        addDeviceTask = nil
        // A code still being made is withdrawn by its start once it arrives.
        addDeviceGeneration &+= 1
        let wasShowing: Bool
        switch addDevice {
        case .showing, .requested: wasShowing = true
        default: wasShowing = false
        }
        addDevice = .idle
        deviceMessage = nil
        if wasShowing { cancelCodeTask = Task { await run(.cancelCode) } }
    }

    // MARK: Remove (§4.2)

    /// The account has more than one person: each device shows its role.
    public var showsRoles: Bool { state?.devices.contains { $0.isSamePerson == false } == true }

    /// Admins remove any device; a member only their own person's (the chain's rule, trust v2).
    public func canRemove(_ device: PlainpostNodeAccountState.Device) -> Bool {
        canChangeDevices && !device.isThisDevice && (state?.isAdmin == true || state?.role == nil || device.isSamePerson == true)
    }

    /// An admin changes another person's role.
    public func canChangeRole(of device: PlainpostNodeAccountState.Device) -> Bool {
        canChangeDevices && state?.isAdmin == true && device.isSamePerson == false && device.role != nil
    }

    /// Erase, Download my data and Back Up Now are admin only (owner decision 2026-11-20; a member's page says why).
    /// An older service names no role: as before.
    public var hasAdminActions: Bool { state?.role == nil || state?.isAdmin == true }
    public var canErase: Bool { hasAdminActions }

    public func changeRole(of device: PlainpostNodeAccountState.Device, to role: String) async {
        guard removingDeviceID == nil, canChangeRole(of: device) else { return }
        do {
            try await dependencies.authenticator.authenticate(reason: NodeAccountCopy.roleChangeReason(name: NodeAccountCopy.deviceName(device)))
        } catch {
            deviceMessage = NodeAccountCopy.message(for: .notAuthenticated)
            return
        }
        removingDeviceID = device.id
        defer { removingDeviceID = nil }
        let reply = await run(.changeRole(deviceID: device.id, role: role, authenticated: true))
        deviceMessage = (reply?.failure ?? (reply == nil ? .unavailable : nil)).map { NodeAccountCopy.message(for: $0) }
    }

    public func remove(_ device: PlainpostNodeAccountState.Device) async {
        guard removingDeviceID == nil, !device.isThisDevice, canRemove(device) else { return }
        let name = NodeAccountCopy.deviceName(device)
        do {
            try await dependencies.authenticator.authenticate(reason: NodeAccountCopy.removeReason(name: name))
        } catch {
            deviceMessage = NodeAccountCopy.message(for: .notAuthenticated)
            return
        }
        removingDeviceID = device.id
        defer { removingDeviceID = nil }
        let reply = await run(.removeDevice(deviceID: device.id, authenticated: true))
        if let failure = reply?.failure ?? (reply == nil ? .unavailable : nil) {
            deviceMessage = NodeAccountCopy.message(for: failure)
        } else {
            // A removed device may have saved its own key.
            deviceMessage = state?.hasRecoveryKey == true ? PlainpostSyncCopy.recoveryKeyReplaceAfterRemoval : nil
        }
    }

    // MARK: Stop Using

    public func presentStopUsing() {
        stopUsingActivity = .idle
        isStopUsingConfirmationPresented = true
    }

    /// This device stops using its server, here alone: the server isn't asked and keeps
    /// everything. The device is Direct again, as before any setup, and its mail accounts
    /// signed in here sync directly.
    public func stopUsingServer() async {
        guard stopUsingActivity != .working else { return }
        isStopUsingConfirmationPresented = false
        stopUsingActivity = .working
        cancelAddDevice()
        let reply = await run(.stopUsing)
        if let failure = reply?.failure ?? (reply == nil ? .unavailable : nil) {
            stopUsingActivity = .failed(NodeAccountCopy.message(for: failure))
            return
        }
        stopUsingActivity = .idle
        notifications = .hidden
        notificationsMessage = nil
        erase = .idle
        setUp = .idle
        deviceMessage = nil
    }

    // MARK: Erase (§4.5)

    public func presentErase() {
        eraseConfirmationText = ""
        isEraseConfirmationPresented = true
    }

    public func erase(confirmation: String) async {
        guard erase != .working else { return }
        guard confirmation == NodeAccountCopy.eraseConfirmation else {
            erase = .failed(NodeAccountCopy.message(for: .confirmationMismatch))
            return
        }
        do {
            try await dependencies.authenticator.authenticate(reason: NodeAccountCopy.eraseReason)
        } catch {
            erase = .failed(NodeAccountCopy.message(for: .notAuthenticated))
            return
        }
        erase = .working
        // The Node deletes its push link itself before it wipes; when Plainpost's server
        // can't be reached then, this device carries the Node's order there afterwards.
        let deletion = await prepareLinkDeletion()
        let reply = await run(.erase(confirmation: confirmation, authenticated: true))
        if let failure = reply?.failure ?? (reply == nil ? .unavailable : nil) {
            erase = .failed(NodeAccountCopy.message(for: failure))
        } else {
            if reply?.outcome == .erased { carryLinkDeletion(deletion) }
            notifications = .hidden
            erase = .idle
        }
    }
}

/// The Mac's Node-account runner: PlainpostService, over XPC.
public struct ServiceNodeTrustPerformer: PlainpostNodeTrustPerforming {
    public let client: any PlainpostServiceClientProtocol

    public init(client: any PlainpostServiceClientProtocol) {
        self.client = client
    }

    public func performNodeTrustCommand(_ command: PlainpostNodeTrustCommand) async throws -> PlainpostNodeTrustReply {
        try await client.performNodeTrustCommand(command)
    }
}

private struct NodeAccountPageKey: EnvironmentKey {
    static let defaultValue: NodeAccountPageModel? = nil
}

public extension EnvironmentValues {
    /// The app's Node-account page model, for views the host builds below its root (the
    /// iPhone's Settings host and its account chrome).
    var plainpostNodeAccountPage: NodeAccountPageModel? {
        get { self[NodeAccountPageKey.self] }
        set { self[NodeAccountPageKey.self] = newValue }
    }
}

/// Builds `content` with whether this device's Sync Node is its account (`.nodeAccount`
/// root state), following the page model as it loads.
public struct NodeAccountRootGate<Content: View>: View {
    private let model: NodeAccountPageModel?
    private let content: (Bool) -> Content

    public init(model: NodeAccountPageModel?, @ViewBuilder content: @escaping (_ isNodeAccount: Bool) -> Content) {
        self.model = model
        self.content = content
    }

    public var body: some View {
        if let model {
            Observed(model: model, content: content)
        } else {
            content(false)
        }
    }

    private struct Observed: View {
        @ObservedObject var model: NodeAccountPageModel
        let content: (Bool) -> Content
        var body: some View { content(model.isNodeAccount) }
    }
}

/// Answers every Node-account command with "isn't ready" (a host whose Node session
/// couldn't be built).
public struct UnavailableNodeTrustPerformer: PlainpostNodeTrustPerforming {
    public init() {}

    public func performNodeTrustCommand(_ command: PlainpostNodeTrustCommand) async throws -> PlainpostNodeTrustReply {
        PlainpostNodeTrustReply(state: .none, failure: command == .state ? nil : .unavailable)
    }
}

/// What runs the Node-account page's actions, named here for hosts that import only
/// PlainpostUI (the iPhone app).
public typealias NodeAccountTrustRunner = PlainpostNodeTrustPerforming

/// The membership the page's commands name (#76), read by its scoped performer off the main actor.
final class NodeAccountMembershipScope: @unchecked Sendable {
    private let lock = NSLock()
    private var accountID: String?

    func set(_ accountID: String?) { lock.withLock { self.accountID = accountID } }
    var current: String? { lock.withLock { accountID } }
}

/// The host's performer with every command scoped to the page's chosen membership (`forMembership`); with none
/// chosen, commands go as they are and act on the active one.
public struct NodeAccountScopedPerformer: PlainpostNodeTrustPerforming {
    /// The host's performer.
    public let base: any PlainpostNodeTrustPerforming
    let scope: NodeAccountMembershipScope

    public func performNodeTrustCommand(_ command: PlainpostNodeTrustCommand) async throws -> PlainpostNodeTrustReply {
        try await base.performNodeTrustCommand(command.scoped(to: scope.current))
    }
}

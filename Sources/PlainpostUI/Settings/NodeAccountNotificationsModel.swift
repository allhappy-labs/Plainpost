import AuthenticationServices
import Foundation
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostServiceIPC

/// The Sync Node page's Notifications row (Batch 7, §5). Turning them on links the Node to
/// Plainpost's push service: the runner gets the Node's challenge, the app signs in with
/// Apple (only to create the link) and asks Plainpost's server, and the runner hands the
/// server's answer to the Node. What the server includes is shown and gates nothing.
public extension NodeAccountPageModel {
    enum NotificationsDisplay: Equatable {
        /// Not offered: the Node (or the Mac's service) is too old, or this device isn't
        /// connected.
        case hidden
        /// No Plainpost server configured on this device.
        case needsServer
        case off
        case turningOn
        case on(features: [String])
        /// On, with no list from Plainpost's server yet: not known to be on or off.
        case checking
        case turningOff
        /// The Node's link stopped working: "Turn them on again".
        case stopped
    }

    /// The app's half of the link: its Plainpost server, Sign in with Apple, the server's
    /// routes and its key manifests. Built by the host.
    struct NotificationsDriver {
        /// This device's Plainpost server, nil when none is configured.
        public var configuredOrigin: @MainActor () -> URL?
        /// Sign in with Apple with this nonce; the identity token.
        public var signIn: @MainActor (Data) async throws -> String
        public var makeClient: @Sendable (URL) throws -> CentralLinkClient
        public var verify: @Sendable (CentralDocumentV1) throws -> CentralLinkVerifiedKey
        /// Deletion orders carried to the server after an erase.
        public var deletions: any CentralLinkDeletionStoring
        /// After notifications turned on (the iPhone registers its push token).
        public var turnedOn: @MainActor () async -> Void
        /// After notifications turned off (the iPhone leaves the Node path at once).
        public var turnedOff: @MainActor () async -> Void

        public init(
            configuredOrigin: @escaping @MainActor () -> URL?,
            signIn: @escaping @MainActor (Data) async throws -> String,
            makeClient: @escaping @Sendable (URL) throws -> CentralLinkClient = { try CentralLinkClient(origin: $0) },
            verify: @escaping @Sendable (CentralDocumentV1) throws -> CentralLinkVerifiedKey,
            deletions: any CentralLinkDeletionStoring = UserDefaultsCentralLinkDeletionStore(),
            turnedOn: @escaping @MainActor () async -> Void = {},
            turnedOff: @escaping @MainActor () async -> Void = {}
        ) {
            self.configuredOrigin = configuredOrigin
            self.signIn = signIn
            self.makeClient = makeClient
            self.verify = verify
            self.deletions = deletions
            self.turnedOn = turnedOn
            self.turnedOff = turnedOff
        }

        /// The production driver: Sign in with Apple and this device's manifests.
        @MainActor
        public static func production(configuredOrigin: @escaping @MainActor () -> URL?, turnedOn: @escaping @MainActor () async -> Void = {}, turnedOff: @escaping @MainActor () async -> Void = {}) -> NotificationsDriver {
            NotificationsDriver(
                configuredOrigin: configuredOrigin,
                signIn: { nonce in try await AppleStepUpSignIn.authorize(nonce: nonce).identityToken },
                verify: { document in try BootstrapKeyManifestStore.fromCore().verifyCentralDocument(document) },
                turnedOn: turnedOn,
                turnedOff: turnedOff
            )
        }
    }

    /// Asks the Node whether it can send notifications and whether they're on. Any failure
    /// to tell hides the row; nothing is guessed.
    func loadNotifications() async {
        guard let driver = notificationsDriver, state?.membership == .member, state?.hasSession == true else {
            notifications = .hidden
            return
        }
        guard !notificationsWorking else { return }
        guard let reply = try? await dependencies.performer.performNodeTrustCommand(.notificationsState),
              reply.failure == nil, case .notifications(let value) = reply.outcome, value.available
        else {
            notifications = .hidden
            return
        }
        apply(value, driver: driver)
    }

    private func apply(_ value: PlainpostNodeNotifications, driver: NotificationsDriver) {
        switch value.state {
        case .on:
            let unknown = value.features.isEmpty && value.expiresAt == nil && !value.notEntitled
            notifications = unknown ? .checking : .on(features: value.features)
        case .turningOff: notifications = .turningOff
        case .stopped: notifications = driver.configuredOrigin() == nil ? .needsServer : .stopped
        case .off: notifications = driver.configuredOrigin() == nil ? .needsServer : .off
        }
    }

    /// Turn On is offered while the Node is still deleting its old link (Central couldn't be
    /// reached): the Node takes a new link at any time, so a stuck Turn Off never blocks it.
    /// Not while this page is itself turning notifications off or on.
    var notificationsOffersTurnOnWhileTurningOff: Bool {
        notifications == .turningOff && !notificationsWorking
    }

    /// Turn On: the Node's challenge, Sign in with Apple, Plainpost's server, the Node.
    func turnOnNotifications() async {
        guard let driver = notificationsDriver, !notificationsWorking else { return }
        notificationsWorking = true
        defer { notificationsWorking = false }
        notificationsMessage = nil
        let previous = notifications
        notifications = .turningOn
        let challengeReply = try? await dependencies.performer.performNodeTrustCommand(.linkChallenge)
        guard let challengeReply, case .linkChallenge(let wire) = challengeReply.outcome, let challenge = try? CentralLinkChallengeResultV1.decode(wire) else {
            notifications = previous
            notificationsMessage = NodeAccountCopy.message(for: challengeReply?.failure ?? .unavailable)
            return
        }
        let linked: CentralLinkEnrollment.Linked
        do {
            linked = try await CentralLinkEnrollment.link(challenge: challenge, configuredOrigin: driver.configuredOrigin(), signIn: driver.signIn, makeClient: driver.makeClient, verify: driver.verify)
        } catch {
            notifications = previous
            if !Self.isCancellation(error) { notificationsMessage = NodeAccountCopy.notificationsMessage(for: error) }
            return
        }
        let reply = try? await dependencies.performer.performNodeTrustCommand(.installLink(result: linked.result.encoded, origin: linked.origin, centralKeyID: linked.key.serverKeyID, centralKey: linked.key.publicKey))
        guard let reply, reply.failure == nil, case .notifications(let value) = reply.outcome else {
            notifications = previous
            notificationsMessage = NodeAccountCopy.message(for: reply?.failure ?? .unavailable)
            return
        }
        apply(value, driver: driver)
        await driver.turnedOn()
    }

    /// Turn Off: the Node deletes the link (or retries the deletion by itself).
    func turnOffNotifications() async {
        guard let driver = notificationsDriver, !notificationsWorking else { return }
        notificationsWorking = true
        defer { notificationsWorking = false }
        notificationsMessage = nil
        let previous = notifications
        notifications = .turningOff
        let reply = try? await dependencies.performer.performNodeTrustCommand(.turnOffNotifications)
        guard let reply, reply.failure == nil, case .notifications(let value) = reply.outcome else {
            notifications = previous
            notificationsMessage = NodeAccountCopy.message(for: reply?.failure ?? .unavailable)
            return
        }
        apply(value, driver: driver)
        await driver.turnedOff()
    }

    /// Before an erase: the Node's deletion order, when it has a link. Nil when it has
    /// none, can't tell, or nothing here can carry it.
    internal func prepareLinkDeletion() async -> CentralLinkPendingDeletion? {
        guard notificationsDriver != nil,
              let reply = try? await dependencies.performer.performNodeTrustCommand(.linkDeletionOrder),
              case .linkDeletionOrder(let origin, let order) = reply.outcome
        else { return nil }
        return CentralLinkPendingDeletion(origin: origin, order: order)
    }

    /// After an erase: carries the order to Plainpost's server until it's taken.
    internal func carryLinkDeletion(_ deletion: CentralLinkPendingDeletion?) {
        guard let driver = notificationsDriver, let deletion else { return }
        driver.deletions.add(deletion)
        Task { await CentralLinkDeletionCourier.deliverPending(store: driver.deletions, makeClient: driver.makeClient) }
    }

    /// At launch: carries deletion orders an earlier erase left.
    func deliverPendingLinkDeletions() async {
        guard let driver = notificationsDriver, !driver.deletions.pending().isEmpty else { return }
        await CentralLinkDeletionCourier.deliverPending(store: driver.deletions, makeClient: driver.makeClient)
    }

    nonisolated static func isCancellation(_ error: Error) -> Bool {
        if error is CancellationError { return true }
        if let error = error as? ASAuthorizationError, error.code == .canceled { return true }
        return false
    }
}

/// What the Notifications row says for a display state, on both apps: one row titled
/// Notifications with its status (a warning colour and glyph when it stopped or can't be turned
/// on), the line under the title, the actions (the first the primary), and the section footer.
struct NodeAccountNotificationsRow: Equatable {
    enum Action: Hashable {
        case turnOn, turnOff

        var title: String {
            switch self {
            case .turnOn: NodeAccountCopy.notificationsTurnOn
            case .turnOff: NodeAccountCopy.notificationsTurnOff
            }
        }

        var role: FormButtonRole { self == .turnOn ? .primary : .secondary }

        var identifier: String {
            switch self {
            case .turnOn: "sync-node.node-account.notifications.turn-on"
            case .turnOff: "sync-node.node-account.notifications.turn-off"
            }
        }
    }

    var status: FormStatusKind
    var statusText: String
    /// What Plainpost's push service includes, under the title.
    var subtitle: String?
    var actions: [Action]
    var footer: String

    /// Nil while the row is hidden.
    init?(
        _ display: NodeAccountPageModel.NotificationsDisplay, offersTurnOnWhileTurningOff: Bool = false,
        wording: NodeWording = .current
    ) {
        footer = NodeAccountCopy.notificationsFooter(wording)
        subtitle = nil
        switch display {
        case .hidden:
            return nil
        case .needsServer:
            status = .attention
            statusText = NodeAccountCopy.notificationsOff
            actions = []
            footer = NodeAccountCopy.notificationsNeedServer
        case .off:
            status = .note
            statusText = NodeAccountCopy.notificationsOff
            actions = [.turnOn]
        case .stopped:
            status = .attention
            statusText = NodeAccountCopy.notificationsStoppedStatus
            actions = [.turnOn]
        case .turningOn:
            status = .working
            statusText = NodeAccountCopy.notificationsTurningOn
            actions = []
        case .turningOff:
            status = .working
            statusText = NodeAccountCopy.notificationsTurningOff
            actions = offersTurnOnWhileTurningOff ? [.turnOn] : []
        case .checking:
            status = .working
            statusText = NodeAccountCopy.notificationsChecking
            actions = [.turnOff]
        case .on(let features):
            let value = NodeAccountCopy.notificationsValue(features: features, wording: wording)
            status = value == NodeAccountCopy.notificationsOn ? .ok : .note
            statusText = value
            subtitle = NodeAccountCopy.included(features)
            actions = NodeAccountCopy.notificationsOffersTurnOn(features: features, wording: wording)
                ? [.turnOn, .turnOff] : [.turnOff]
        }
    }
}

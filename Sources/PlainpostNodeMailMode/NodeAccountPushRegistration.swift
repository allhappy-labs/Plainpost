import CryptoKit
import Foundation
import os
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostServiceIPC

private let nodeAccountPushLogger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "node-account-push")

/// Push for an iPhone whose Sync Node is its account (Batch 7, §5.2): the iPhone sends its
/// APNs route and its notification agreement key to its Node (`PUT
/// /v1/devices/self/push-token`), and the Node registers it with Plainpost's push service
/// under its Central link. Then the notification extension gets one context for every
/// mailbox of that Node: the Node's key from this device's verified chain, the head it
/// sent (the Node stamps this device's envelopes with it), and the agreement key.
///
/// It runs at launch and on return to the foreground (sending again only when the token,
/// the key or the verified head changed), when the APNs token changes, and after
/// notifications are turned on or off. The Node pushes only while it reports its link on:
/// once the link is off, turning off or stopped, the Node stops listing `central_link.v1`,
/// or the Node account ends, the context goes (`isActive` turns false), so the extension
/// has nothing stale to open and the app posts its own new-mail alerts again. Only a
/// definite answer from the Node clears it; an error changes nothing.
public actor NodeAccountPushRegistration {
    public enum Outcome: Equatable, Sendable {
        /// No Node-account membership, or the Node can't send notifications.
        case notApplicable
        /// iOS notifications aren't allowed on this device.
        case notAllowed
        /// The Node's link isn't on: no pushes, and no context.
        case linkOff
        /// Nothing changed since the last registration.
        case unchanged
        case registered(CentralLinkWire.PushTokenState)
        case failed
    }

    public struct Dependencies: Sendable {
        public var actions: NodeAccountTrustActions
        public var nodeAccounts: NodeAccountStore
        public var store: any NotificationRegistrationStoring
        /// Whether iOS allows notifications now (no prompt).
        public var permissionGranted: @Sendable () async -> Bool
        /// The APNs token (waits for the app delegate's callback).
        public var token: @Sendable () async throws -> Data
        public var topic: String
        public var environment: String
        /// A sign an earlier build left that a Sync Node pushed to this device (the iPhone's
        /// `Plainpost.notifications.syncNodePushedMailboxes` default): the launch's first
        /// check then tries to take the route off even without a saved context. Read and
        /// cleared once.
        public var staleRouteMarker: StaleRouteMarker?

        public init(actions: NodeAccountTrustActions, nodeAccounts: NodeAccountStore, store: any NotificationRegistrationStoring, permissionGranted: @escaping @Sendable () async -> Bool, token: @escaping @Sendable () async throws -> Data, topic: String, environment: String, staleRouteMarker: StaleRouteMarker? = nil) {
            self.actions = actions
            self.nodeAccounts = nodeAccounts
            self.store = store
            self.permissionGranted = permissionGranted
            self.token = token
            self.topic = topic
            self.environment = environment
            self.staleRouteMarker = staleRouteMarker
        }
    }

    public struct StaleRouteMarker: Sendable {
        public var isPresent: @Sendable () -> Bool
        public var clear: @Sendable () -> Void

        public init(isPresent: @escaping @Sendable () -> Bool, clear: @escaping @Sendable () -> Void) {
            self.isPresent = isPresent
            self.clear = clear
        }
    }

    private let dependencies: Dependencies
    /// What each membership's Node was last sent (by account ID): its fingerprint.
    private var lastSent: [PlainpostAccountID: Data] = [:]
    private var running = false
    /// This launch's safety-net check reached a definite answer (the route taken off, the
    /// device registered, or nothing the Node could push to): an exit after it takes the
    /// Node's route off only when this device registered one since.
    private var launchChecked = false

    public init(dependencies: Dependencies) {
        self.dependencies = dependencies
    }

    /// Whether this device's pushes come through its Node accounts (it saved a Node's context).
    public nonisolated static func isActive(store: any NotificationRegistrationStoring) -> Bool {
        !savedContexts(store).isEmpty
    }

    /// The contexts saved for the extension, one per membership whose Node pushes here (#76); empty when none or
    /// unreadable.
    nonisolated static func savedContexts(_ store: any NotificationRegistrationStoring) -> [NotificationMailboxContextRecord] {
        guard let data = (try? store.load(.nodeAccountContext)) ?? nil else { return [] }
        return (try? NotificationMailboxContextRecord.decodeNodeContexts(data)) ?? []
    }

    /// Registers this iPhone's push route with every live membership's Node that pushes (#76: each Node registers its
    /// own route, and the extension gets one context per Node, picked by the push's envelope). The outcome is the
    /// first membership's (store order), unless another registered: then that registration.
    @discardableResult
    public func reconcile(force: Bool = false) async -> Outcome {
        guard !running else { return .unchanged }
        running = true
        defer { running = false }
        let staleMarker = launchChecked ? false : (dependencies.staleRouteMarker?.isPresent() ?? false)
        let memberships: [NodeAccountMembership]
        do {
            memberships = try dependencies.nodeAccounts.loadMemberships().filter { !$0.removed && $0.platform == .ios }
        } catch {
            nodeAccountPushLogger.error("node_account_push_registration_failed error=\(String(reflecting: error), privacy: .public)")
            return .failed
        }
        guard !memberships.isEmpty else {
            if staleMarker {
                // No session left to ask the Node with: it pushes until it drops this device.
                nodeAccountPushLogger.notice("node_account_push_stale_route_unreachable reason=no-session")
            }
            do { try keepContexts(for: []) } catch { return .failed }
            finishLaunchCheck(staleMarker: staleMarker)
            return .notApplicable
        }
        // A membership that ended or went takes its context with it.
        do { try keepContexts(for: Set(memberships.map(\.accountID))) } catch { return .failed }
        var outcomes: [Outcome] = []
        var definite = true
        for membership in memberships {
            let (outcome, answered) = await reconcile(membership, force: force, staleMarker: staleMarker)
            outcomes.append(outcome)
            definite = definite && answered
        }
        if definite { finishLaunchCheck(staleMarker: staleMarker) }
        if let registered = outcomes.first(where: { if case .registered = $0 { true } else { false } }) { return registered }
        return outcomes.first ?? .notApplicable
    }

    /// One membership's registration with its own Node, and whether it reached the Node's answer (the launch's
    /// safety-net check counts as done only once every membership's did).
    private func reconcile(_ membership: NodeAccountMembership, force: Bool, staleMarker: Bool) async -> (Outcome, Bool) {
        let actions = dependencies.actions
        let accountID = membership.accountID
        do {
            guard try await actions.nodeServesCentralLink(for: accountID) else {
                // No link on the Node: it pushes nothing.
                try clearContext(accountID)
                return (.notApplicable, true)
            }
            guard await dependencies.permissionGranted() else {
                // iOS won't show the Node's alerts: it stops sending them.
                let answered = await removeRouteIfNodeMayPush(accountID, reason: "notifications-not-allowed", staleMarker: staleMarker)
                try clearContext(accountID)
                return (.notAllowed, answered)
            }
            // Only while the link is on (a definite answer).
            let reply = try await actions.performNodeTrustCommand(.forMembership(accountID: accountID.rawValue, command: .notificationsState))
            guard reply.failure == nil, case .notifications(let value) = reply.outcome else { return (.failed, false) }
            guard value.available, value.state == .on else {
                let answered = await removeRouteIfNodeMayPush(accountID, reason: "link-off", staleMarker: staleMarker)
                try clearContext(accountID)
                return (.linkOff, answered)
            }
            let agreement = try agreementKey()
            let token = try await dependencies.token()
            let policy = try previewPolicy()
            let fingerprint = Data(SHA256.hash(data: token + agreement.publicKey.x963Representation + Data(policy.rawValue.utf8) + headFingerprint(membership)))
            if !force, fingerprint == lastSent[accountID], hasContext(membership) { return (.unchanged, true) }
            let route = try CentralLinkPushRoute.apns(token: token, topic: dependencies.topic, environment: dependencies.environment)
            let result = try await actions.registerPushToken(route: route, agreementPublicKey: agreement.publicKey.x963Representation, for: accountID)
            try saveContext(result, membership: membership, agreement: agreement, policy: policy)
            lastSent[accountID] = fingerprint
            return (.registered(result.state), true)
        } catch {
            nodeAccountPushLogger.error("node_account_push_registration_failed error=\(String(reflecting: error), privacy: .public)")
            return (.failed, false)
        }
    }

    /// Takes this iPhone's push route off a membership's Node, best-effort and bounded, when the Node
    /// may still push to it: it registered one (a saved context, or a send this run), or this
    /// is the launch's first check (an earlier run may have left one: its context lost, or an
    /// older build's marker). Otherwise there is nothing on the Node to take off.
    /// True when nothing was due or the Node answered that the route is gone; false when the removal failed or timed
    /// out (the launch's check stays due).
    private func removeRouteIfNodeMayPush(_ accountID: PlainpostAccountID, reason: String, staleMarker: Bool) async -> Bool {
        let registered = Self.savedContexts(dependencies.store).contains { $0.accountID == accountID } || lastSent[accountID] != nil
        guard registered || !launchChecked || staleMarker else { return true }
        return await dependencies.actions.removePushTokenBestEffort(for: accountID, reason: reason)
    }

    /// The launch's safety-net check ran to a definite answer: later exits take the route off
    /// only when this device registered one since, and the older build's marker goes.
    private func finishLaunchCheck(staleMarker: Bool) {
        guard !launchChecked else { return }
        launchChecked = true
        if staleMarker { dependencies.staleRouteMarker?.clear() }
    }

    /// The verified head, so a trust change sends the token again.
    private func headFingerprint(_ membership: NodeAccountMembership) -> Data {
        guard let head = try? dependencies.actions.environment.credentials.loadCurrentTrustHead(for: membership.accountID) else { return Data() }
        return Data(NodeTrustCheckpointV1(head).encoded.utf8)
    }

    /// This device's notification agreement key.
    private func agreementKey() throws -> P256.KeyAgreement.PrivateKey {
        if let stored = try dependencies.store.load(.agreementPrivateKey) {
            return try P256.KeyAgreement.PrivateKey(rawRepresentation: stored)
        }
        let key = P256.KeyAgreement.PrivateKey()
        try dependencies.store.save(key.rawRepresentation, for: .agreementPrivateKey)
        return key
    }

    private func previewPolicy() throws -> NotificationPreviewPolicy {
        guard let saved = try dependencies.store.load(.previewPolicy), let value = String(data: saved, encoding: .utf8), let policy = NotificationPreviewPolicy(rawValue: value), policy != .off else { return .rich }
        return policy
    }

    /// Whether the extension holds `membership`'s context.
    private func hasContext(_ membership: NodeAccountMembership) -> Bool {
        Self.savedContexts(dependencies.store).contains { $0.accountID == membership.accountID }
    }

    private func saveContext(_ result: NodeAccountPushRegistrationResult, membership: NodeAccountMembership, agreement: P256.KeyAgreement.PrivateKey, policy: NotificationPreviewPolicy) throws {
        let record = try NotificationMailboxContextRecord(
            logicalMailboxID: NotificationMailboxContextRecord.anyMailbox,
            recipientAgreementPrivateKey: agreement.rawRepresentation,
            recipientDeviceID: result.deviceID.rawValue,
            producerDeviceID: result.nodeID.rawValue,
            producerSigningPublicKey: result.nodeSigningKey,
            assignmentGeneration: 1,
            trustEpoch: result.trustHead.epoch.value,
            trustRevision: result.trustHead.revision.value,
            trustHead: result.trustHead.commitDigest,
            policy: policy,
            accountID: result.accountID
        )
        // In membership order (the first is the oldest live one's), one per membership.
        var list = Self.savedContexts(dependencies.store).filter { $0.accountID != membership.accountID }
        list.append(record)
        let order = ((try? dependencies.nodeAccounts.loadMemberships()) ?? []).map(\.accountID)
        list.sort { (order.firstIndex(of: $0.accountID ?? membership.accountID) ?? .max) < (order.firstIndex(of: $1.accountID ?? membership.accountID) ?? .max) }
        try write(list)
    }

    /// Keeps only the contexts of `accountIDs`' memberships.
    private func keepContexts(for accountIDs: Set<PlainpostAccountID>) throws {
        lastSent = lastSent.filter { accountIDs.contains($0.key) }
        let saved = Self.savedContexts(dependencies.store)
        // A context an earlier build saved names no membership: it goes, and the next registration saves its own.
        let kept = saved.filter { $0.accountID.map(accountIDs.contains) ?? false }
        if kept.count != saved.count { try write(kept) }
    }

    /// That membership's Node no longer pushes for this device: its context goes.
    private func clearContext(_ accountID: PlainpostAccountID) throws {
        lastSent[accountID] = nil
        let saved = Self.savedContexts(dependencies.store)
        let kept = saved.filter { $0.accountID != accountID && $0.accountID != nil }
        if kept.count != saved.count { try write(kept) }
    }

    private func write(_ list: [NotificationMailboxContextRecord]) throws {
        if list.isEmpty {
            if ((try? dependencies.store.load(.nodeAccountContext)) ?? nil) != nil { try dependencies.store.delete(.nodeAccountContext) }
        } else {
            try dependencies.store.save(try NotificationMailboxContextRecord.encodeNodeContexts(list), for: .nodeAccountContext)
        }
    }
}

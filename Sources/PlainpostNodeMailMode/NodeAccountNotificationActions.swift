import Foundation
import os
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostCore
import PlainpostNodeTransport
import PlainpostServiceIPC

private let nodeAccountNotificationsLogger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "node-account-notifications")

/// A push-token registration the Node didn't take.
public enum NodeAccountPushTokenError: Error, Equatable, Sendable {
    /// The Node refused it (not an iPhone, or a malformed token).
    case refused
    /// The Node couldn't take it now.
    case unavailable
}

/// What a push-token registration sent, for the iPhone's notification extension context.
public struct NodeAccountPushRegistrationResult: Equatable, Sendable {
    public let state: CentralLinkWire.PushTokenState
    public let accountID: PlainpostAccountID
    public let deviceID: AccountDeviceID
    public let nodeID: AccountDeviceID
    public let nodeSigningKey: Data
    /// The head the device sent: the Node stamps this device's envelopes with it.
    public let trustHead: NodeTrustCheckpointV1
}

/// The Sync Node page's Notifications (Batch 7, §5): the Central link's Node half. The
/// runner asks the Node for its challenge, hands it Plainpost's server's answer, turns the
/// link off, gets the deletion order before an erase, and registers this iPhone's push
/// token. Every request is the device's own signed request on its Node session; the app
/// does Sign in with Apple and talks to Plainpost's server itself.
extension NodeAccountTrustActions {
    private func notificationReply(_ outcome: PlainpostNodeTrustReply.Outcome = .none, failure: PlainpostNodeTrustFailure? = nil) -> PlainpostNodeTrustReply {
        PlainpostNodeTrustReply(state: localState(), outcome: outcome, failure: failure)
    }

    /// The live member, its verified head and that head's Sync Node record.
    private func linkContext() throws -> (membership: NodeAccountMembership, head: AccountTrustStateV2, node: AccountTrustRecordV2) {
        guard let membership = try targetMembership(), !membership.removed else { throw NodeSessionBrokerError.noEnrolledNode }
        guard let head = try environment.credentials.loadCurrentTrustHead(for: membership.accountID), head.accountID == membership.accountID,
              head.member(membership.deviceID) != nil,
              let node = head.nodeRecord, node.deviceID == membership.nodeID, node.suite == AccountTrustV2.suiteP256
        else { throw NodeTrustClientError.untrustedResponse }
        return (membership, head, node)
    }

    /// Whether a membership's Node (`accountID`; nil: the command's target, else the active one) lists `central_link.v1`.
    public func nodeServesCentralLink(for accountID: PlainpostAccountID? = nil) async throws -> Bool {
        if let accountID, NodeAccountTrustTarget.accountID != accountID {
            return try await NodeAccountTrustTarget.$accountID.withValue(accountID) { try await self.nodeServesCentralLink(for: accountID) }
        }
        let context = try linkContext()
        let client = NodeTrustClient(sender: try await sender(for: context.membership), accountID: context.membership.accountID, nodeID: context.membership.nodeID)
        return try await client.capabilityFeatures().contains(CentralLinkCapability.node)
    }

    func notificationsState() async -> PlainpostNodeTrustReply {
        do {
            guard try await nodeServesCentralLink() else { return notificationReply(.notifications(.unavailable)) }
            let sender = try await sender(for: try linkContext().membership)
            let signed = try await sender.sendCapturingSignedRequest(method: "GET", path: "/v1/status", body: Data(), maximumResponseBytes: NodeTLSClient.maximumResponseBytes)
            guard signed.response.statusCode == 200 else { return notificationReply(failure: (500 ... 599).contains(signed.response.statusCode) ? .unavailable : .refused) }
            let status = try NodeSyncCodec.decodeStatusResult(signed.response.body)
            return notificationReply(.notifications(Self.notifications(status.centralLink)))
        } catch {
            return notificationFailure(error)
        }
    }

    static func notifications(_ link: CentralLinkStateV1?) -> PlainpostNodeNotifications {
        guard let link else { return PlainpostNodeNotifications(available: true, state: .off) }
        let state: PlainpostNodeNotifications.State
        switch link.state {
        case .on: state = .on
        case .off: state = .off
        case .turningOff: state = .turningOff
        case .stopped: state = .stopped
        }
        return PlainpostNodeNotifications(available: true, state: state, features: link.features, expiresAt: link.expiresAt, notEntitled: link.reason == "not-entitled")
    }

    func linkChallenge() async -> PlainpostNodeTrustReply {
        do {
            let context = try linkContext()
            let sender = try await sender(for: context.membership)
            let signed = try await sender.sendCapturingSignedRequest(method: "POST", path: "/v1/central/link-challenge", body: Data(), maximumResponseBytes: 64 * 1024)
            guard signed.response.statusCode == 200 else { return notificationReply(failure: Self.linkFailure(signed.response)) }
            let result = try CentralLinkChallengeResultV1.decode(signed.response.body)
            // The challenge must be this Node's, for this account, signed with the key this
            // device's verified chain holds for it, and still current.
            guard result.payload.accountID == context.membership.accountID, result.payload.nodeID == context.node.deviceID,
                  result.payload.nodeSigningPublicKey == context.node.signingKey,
                  result.payload.nodeAgreementPublicKey == context.node.agreementKey,
                  NodeAccountCrypto.verify(result.challenge, nodeSigningKey: context.node.signingKey, kind: CentralLinkKind.challenge),
                  result.payload.expiresAt > environment.now()
            else { return notificationReply(failure: .untrusted) }
            return notificationReply(.linkChallenge(result.encoded))
        } catch {
            return notificationFailure(error)
        }
    }

    func installLink(result resultWire: Data, origin: String, centralKeyID: String, centralKey: Data) async -> PlainpostNodeTrustReply {
        do {
            let context = try linkContext()
            guard CentralLinkWire.validOrigin(origin), AccountWireCodec.isKeyID(centralKeyID), centralKey.count == 65, centralKey.first == 4 else { return notificationReply(failure: .untrusted) }
            let result = try CentralLinkResultV1.decode(resultWire)
            guard result.document.accountID == context.membership.accountID, result.document.nodeID == context.node.deviceID,
                  result.document.nodeSigningKeyDigest == NodeAccountCrypto.sha256(context.node.signingKey),
                  NodeAccountCrypto.verify(publicKey: centralKey, transcript: result.link.transcript, signature: result.link.signature),
                  result.link.serverKeyID == centralKeyID
            else { return notificationReply(failure: .untrusted) }
            let body = CentralLinkWire.linkInstall(result: result, origin: origin, centralKeyID: centralKeyID, centralPublicKey: centralKey)
            let sender = try await sender(for: context.membership)
            let signed = try await sender.sendCapturingSignedRequest(method: "PUT", path: "/v1/central/link", body: body, maximumResponseBytes: 64 * 1024)
            guard signed.response.statusCode == 200 else { return notificationReply(failure: Self.linkFailure(signed.response)) }
            return notificationReply(.notifications(Self.notifications(try CentralLinkStateV1.decode(signed.response.body))))
        } catch {
            return notificationFailure(error)
        }
    }

    func turnOffNotifications() async -> PlainpostNodeTrustReply {
        do {
            let sender = try await sender(for: try linkContext().membership)
            let signed = try await sender.sendCapturingSignedRequest(method: "DELETE", path: "/v1/central/link", body: Data(), maximumResponseBytes: 64 * 1024)
            guard signed.response.statusCode == 200 else { return notificationReply(failure: Self.linkFailure(signed.response)) }
            return notificationReply(.notifications(Self.notifications(try CentralLinkStateV1.decode(signed.response.body))))
        } catch {
            return notificationFailure(error)
        }
    }

    func linkDeletionOrder() async -> PlainpostNodeTrustReply {
        do {
            let context = try linkContext()
            guard try await nodeServesCentralLink() else { return notificationReply() }
            let sender = try await sender(for: context.membership)
            let signed = try await sender.sendCapturingSignedRequest(method: "POST", path: "/v1/central/link/deletion-order", body: Data(), maximumResponseBytes: 64 * 1024)
            if signed.response.statusCode == 404 { return notificationReply() }
            guard signed.response.statusCode == 200 else { return notificationReply(failure: Self.linkFailure(signed.response)) }
            let result = try CentralLinkDeletionOrderResultV1.decode(signed.response.body)
            guard NodeAccountCrypto.verify(result.order, nodeSigningKey: context.node.signingKey, kind: CentralLinkKind.deletionOrder) else { return notificationReply(failure: .untrusted) }
            return notificationReply(.linkDeletionOrder(origin: result.origin, order: result.order.encoded))
        } catch {
            return notificationFailure(error)
        }
    }

    // MARK: Push token (iPhone only, in process)

    /// Sends this iPhone's push route (APNs) and notification agreement key to a membership's Node (`accountID`; nil:
    /// the active one), with the verified head it checks envelopes against. Each membership's Node registers its own
    /// route (#76). The Mac doesn't: it shows its own alerts.
    public func registerPushToken(route: CentralLinkPushRoute, agreementPublicKey: Data, for accountID: PlainpostAccountID? = nil) async throws -> NodeAccountPushRegistrationResult {
        if let accountID, NodeAccountTrustTarget.accountID != accountID {
            return try await NodeAccountTrustTarget.$accountID.withValue(accountID) {
                try await self.registerPushToken(route: route, agreementPublicKey: agreementPublicKey, for: accountID)
            }
        }
        let context = try linkContext()
        guard context.membership.platform == .ios else { throw NodeSessionBrokerError.notAdmitted }
        let head = NodeTrustCheckpointV1(context.head)
        let body = CentralLinkWire.pushToken(agreementPublicKey: agreementPublicKey, route: route, trustHead: head)
        let sender = try await sender(for: context.membership)
        let signed = try await sender.sendCapturingSignedRequest(method: "PUT", path: "/v1/devices/self/push-token", body: body, maximumResponseBytes: 16 * 1024)
        guard signed.response.statusCode == 200 else {
            nodeAccountNotificationsLogger.error("push_token_refused status=\(signed.response.statusCode, privacy: .public) code=\(CentralLinkWire.problemCode(signed.response.body) ?? "none", privacy: .public)")
            throw (500 ... 599).contains(signed.response.statusCode) ? NodeAccountPushTokenError.unavailable : NodeAccountPushTokenError.refused
        }
        let state = try CentralLinkWire.decodePushTokenResult(signed.response.body)
        return NodeAccountPushRegistrationResult(state: state, accountID: context.membership.accountID, deviceID: context.membership.deviceID, nodeID: context.node.deviceID, nodeSigningKey: context.node.signingKey, trustHead: head)
    }

    /// Takes this iPhone's push route off a membership's Node (`accountID`; nil: the active one), when notifications
    /// are turned off on the device.
    public func removePushToken(for accountID: PlainpostAccountID? = nil) async throws {
        if let accountID, NodeAccountTrustTarget.accountID != accountID {
            return try await NodeAccountTrustTarget.$accountID.withValue(accountID) { try await self.removePushToken(for: accountID) }
        }
        let sender = try await sender(for: try linkContext().membership)
        let signed = try await sender.sendCapturingSignedRequest(method: "DELETE", path: "/v1/devices/self/push-token", body: Data(), maximumResponseBytes: 16 * 1024)
        // The Node answers 204; 404 is a Node that had no route for it.
        guard [200, 204, 404].contains(signed.response.statusCode) else {
            nodeAccountNotificationsLogger.error("push_token_removal_refused status=\(signed.response.statusCode, privacy: .public) code=\(CentralLinkWire.problemCode(signed.response.body) ?? "none", privacy: .public)")
            throw NodeAccountPushTokenError.unavailable
        }
    }

    /// How long an exit waits for the Node to take the push route off: never longer, so a
    /// Node that is away never holds up Stop Using or turning notifications off.
    public static let pushTokenRemovalBound: Duration = .seconds(4)

    /// Takes this iPhone's push route off its Node before it stops opening the Node's pushes
    /// (Stop Using, the link or notifications turned off), so the Node stops sending alerts
    /// this iPhone can only show as "New mail is available.". Best-effort: it never throws and
    /// waits at most `bound`; a Node it can't reach keeps the route until the device is
    /// removed from the account (the Node pushes only to its head's members). True when the
    /// Node answered that the route is gone.
    @discardableResult
    public func removePushTokenBestEffort(for accountID: PlainpostAccountID? = nil, reason: String, bound: Duration = NodeAccountTrustActions.pushTokenRemovalBound) async -> Bool {
        let accountID = accountID ?? NodeAccountTrustTarget.accountID
        let removed = await NodeAccountBoundedAttempt.run(bound: bound) { try await self.removePushToken(for: accountID) }
        switch removed {
        case .finished:
            nodeAccountNotificationsLogger.notice("push_token_removed reason=\(reason, privacy: .public)")
            return true
        case .failed(let error):
            // The type and code only in public: a transport error's details can name the Node's address.
            nodeAccountNotificationsLogger.error("push_token_removal_failed reason=\(reason, privacy: .public) error=\(MailActionFailure.diagnostic(error), privacy: .public) detail=\(String(reflecting: error), privacy: .private)")
            return false
        case .timedOut:
            nodeAccountNotificationsLogger.error("push_token_removal_timed_out reason=\(reason, privacy: .public)")
            return false
        }
    }

    // MARK: Failures

    static func linkFailure(_ response: NodeHTTPResponse) -> PlainpostNodeTrustFailure {
        let code = CentralLinkWire.problemCode(response.body)
        nodeAccountNotificationsLogger.error("central_link_node_refused status=\(response.statusCode, privacy: .public) code=\(code ?? "none", privacy: .public)")
        if (500 ... 599).contains(response.statusCode) { return .unavailable }
        switch code {
        case "expired": return .expired
        case "central-mismatch", "unauthorized", "replay": return .linkRefused
        case "no-link": return .notificationsUnavailable
        default: return response.statusCode == 404 ? .notificationsUnavailable : .refused
        }
    }

    private func notificationFailure(_ error: Error) -> PlainpostNodeTrustReply {
        nodeAccountNotificationsLogger.error("node_account_notifications_failed error=\(String(reflecting: error), privacy: .public)")
        return notificationReply(failure: Self.failure(for: error))
    }
}

/// One attempt that the caller waits on for at most a bound. On time-out the attempt runs on
/// by itself (a request already sent can't be taken back); the caller moves on.
enum NodeAccountBoundedAttempt {
    enum Outcome: Sendable {
        case finished
        case failed(any Error)
        case timedOut
    }

    static func run(bound: Duration, _ work: @escaping @Sendable () async throws -> Void) async -> Outcome {
        let gate = Gate()
        return await withCheckedContinuation { (continuation: CheckedContinuation<Outcome, Never>) in
            gate.install(continuation)
            Task {
                do {
                    try await work()
                    gate.finish(.finished)
                } catch {
                    gate.finish(.failed(error))
                }
            }
            Task {
                try? await Task.sleep(for: bound)
                gate.finish(.timedOut)
            }
        }
    }

    /// Resumes the continuation once, with whichever outcome comes first.
    private final class Gate: @unchecked Sendable {
        private let lock = NSLock()
        private var continuation: CheckedContinuation<Outcome, Never>?

        func install(_ continuation: CheckedContinuation<Outcome, Never>) {
            lock.withLock { self.continuation = continuation }
        }

        func finish(_ outcome: Outcome) {
            let waiting: CheckedContinuation<Outcome, Never>? = lock.withLock {
                defer { continuation = nil }
                return continuation
            }
            waiting?.resume(returning: outcome)
        }
    }
}

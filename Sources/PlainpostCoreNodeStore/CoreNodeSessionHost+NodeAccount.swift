import Foundation
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostNodeMailMode
import PlainpostNodeTransport
import PlainpostProtocolTypes

extension CoreNodeSessionHost {
    /// The production resolver (P6-h2; both hosts): the membership of the Node account the core names, looked up by
    /// its account ID (`NodeClientConfig.nodeAccountID`) among this device's memberships in the shared Keychain. An ID
    /// this device holds no membership for, or a removed one, has no session.
    ///
    /// The admission is today's local check (`NodeAccountBrokerRuntime.check`: the verified head holds this device
    /// with its own keys); the custody is the stored session's record (`NodeAccountSession.restore`'s, without its HTTP
    /// half), kept per account, device, Node and trust epoch so the ~9 host calls of one request don't each restore it.
    /// A membership that can't be read now (a locked Keychain) throws: the core reports it as `host_failed`, never as
    /// "no session".
    public static func nodeAccount(
        runtime: NodeAccountBrokerRuntime, credentials: AccountCredentialStore, endpointStore: SyncNodeEndpointStore
    ) -> CoreNodeSessionHost {
        let cache = CustodyCache()
        return CoreNodeSessionHost { nodeAccountID in
            let membership: NodeAccountMembership
            switch runtime.readMembership(nodeAccountID: nodeAccountID) {
            case .none: return .none
            case .unreadable: throw NodeSessionBrokerError.unavailable
            case .member(let member): membership = member
            }
            guard !membership.removed, membership.accountID.rawValue == nodeAccountID else { return .none }
            let admission: Session.Admission
            do {
                admission = .readWrite(binding: try runtime.check(membership).binding ?? "")
            } catch NodeSessionBrokerError.notAdmitted {
                admission = .refused(.notAdmitted)
            } catch NodeSessionBrokerError.unavailable {
                // A Keychain read failed (identity or trust head): host_failed, never "no session".
                throw NodeSessionBrokerError.unavailable
            } catch {
                // No identity, no trusted Node or not this Node: no session to speak of.
                return .none
            }
            let key = [membership.accountID.rawValue, membership.deviceID.rawValue, membership.nodeID.rawValue,
                       membership.trustEpoch.wireValue].joined(separator: "/")
            if let custody = cache.custody(for: key) { return Session(admission: admission, custody: custody) }
            let identity: AccountDeviceIdentity?
            do { identity = try credentials.loadExistingDeviceIdentity() } catch { throw NodeSessionBrokerError.unavailable }
            guard let identity else { return Session(admission: .refused(.noSession), custody: nil) }
            let custody: NodeSessionCustody
            do {
                custody = try NodeAccountSession.restore(membership: membership, identity: identity, store: endpointStore).custody
            } catch AccountRuntimeError.secretUnavailable {
                // The stored session didn't read now (a locked or busy Keychain); a missing or damaged one is below.
                throw NodeSessionBrokerError.unavailable
            } catch {
                return Session(admission: .refused(.noSession), custody: nil)
            }
            cache.store(custody, for: key)
            return Session(admission: admission, custody: custody)
        }
    }

    /// The Node account ID the core's one client and its proxied traffic name (`NodeClientConfig.nodeAccountID`): the
    /// active membership's account ID (`NodeAccountStore.loadActiveMembership`); nil without a live one (a Direct
    /// device, only removed ones, or an unreadable read).
    public static func nodeAccountID(runtime: NodeAccountBrokerRuntime) -> String? {
        guard case .member(let membership) = runtime.readActiveMembership(), !membership.removed else { return nil }
        return membership.accountID.rawValue
    }

    /// One custody record per membership: a new key for the same account (another Node, epoch or device) replaces
    /// its record.
    private final class CustodyCache: @unchecked Sendable {
        private let lock = NSLock()
        private var entries: [String: (key: String, custody: NodeSessionCustody)] = [:]

        func custody(for key: String) -> NodeSessionCustody? {
            lock.withLock { entries[Self.account(key)].flatMap { $0.key == key ? $0.custody : nil } }
        }

        func store(_ custody: NodeSessionCustody, for key: String) {
            lock.withLock {
                if entries.count >= NodeAccountStore.maximumMemberships, entries[Self.account(key)] == nil { entries.removeAll() }
                entries[Self.account(key)] = (key, custody)
            }
        }

        private static func account(_ key: String) -> String { String(key.prefix { $0 != "/" }) }
    }
}

/// Host-internal signed traffic through the core's lane (caller `service`, P6-h2): the Mac service's account moves,
/// the Node's Google client ID, its trust actions and the trust monitor's chain sync. Replaces the broker's session
/// senders, so the core's lane stays the only sequence owner while it runs (decision 3).
public struct CoreNodeHostSender: NodeSessionRequestSending, NodeSignedRequestCapturing {
    static let responseURL = URL(string: "plainpost-core-lane:/")!

    public let host: CoreNodeClient.Host

    public init(host: CoreNodeClient.Host) {
        self.host = host
    }

    public func send(method: String, path: String, body: Data, maximumResponseBytes: Int) async throws -> NodeHTTPResponse {
        let answer = try await mapped { try await host.proxy(method: method, path: path, body: body) }
        return try response(answer, maximumResponseBytes: maximumResponseBytes)
    }

    public func sendCapturingSignedRequest(method: String, path: String, body: Data, maximumResponseBytes: Int) async throws -> NodeSignedResponse {
        let answer = try await mapped { try await host.proxy(method: method, path: path, body: body, captureDigest: true) }
        guard let encoded = answer.signedRequestDigest, let digest = Self.decodeBase64URL(encoded), digest.count == 32 else {
            throw NodeSessionError.invalidValue
        }
        return NodeSignedResponse(response: try response(answer, maximumResponseBytes: maximumResponseBytes), signedRequestDigest: digest)
    }

    public func sendCapturingSignedRequest(
        method: String, path: String, body: Data, maximumResponseBytes: Int, cancellation: NodeHTTPTransportRequestCancellation
    ) async throws -> NodeSignedResponse {
        // The core's lane yields a held long-poll to other requests itself (1 s grace).
        try await sendCapturingSignedRequest(method: method, path: path, body: body, maximumResponseBytes: maximumResponseBytes)
    }

    private func response(_ answer: CoreNodeProxyResponse, maximumResponseBytes: Int) throws -> NodeHTTPResponse {
        guard answer.body.count <= maximumResponseBytes else { throw NodeSessionError.invalidValue }
        return NodeHTTPResponse(statusCode: answer.status, url: Self.responseURL, headers: answer.headers, body: answer.body)
    }

    /// The lane's failures as the session errors the Swift clients read; the others stay typed.
    private func mapped(_ call: () async throws -> CoreNodeProxyResponse) async throws -> CoreNodeProxyResponse {
        do {
            return try await call()
        } catch let error as CoreNodeClientError {
            throw error.sessionError ?? error
        }
    }

    static func decodeBase64URL(_ value: String) -> Data? {
        var base64 = value.replacingOccurrences(of: "-", with: "+").replacingOccurrences(of: "_", with: "/")
        while base64.count % 4 != 0 { base64 += "=" }
        return Data(base64Encoded: base64)
    }
}

extension CoreNodeClientConfig {
    /// A membership's trust audience as `NodeClientStart` passes it (#76, both hosts): the policy of the verified trust
    /// head this device holds for the membership's account. Nil (personal, the core's reading of an absent audience)
    /// when no head for that account reads; a membership whose head doesn't read has no session either.
    public static func audience(
        of membership: NodeAccountMembership, credentials: AccountCredentialStore
    ) -> CoreAPIV1.NodeClientConfigAudience? {
        guard let head = (try? credentials.loadCurrentTrustHead(for: membership.accountID)) ?? nil,
              head.accountID == membership.accountID else { return nil }
        switch head.policy.audience {
        case .personal: return .personal
        case .team: return .team
        }
    }
}

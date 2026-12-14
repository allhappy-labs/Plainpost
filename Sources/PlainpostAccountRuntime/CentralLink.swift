import Foundation
import os
import PlainpostAccountProtocol

private let centralLinkLogger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "central-link")

/// Why turning notifications on (or carrying a deletion order) didn't work at Plainpost's
/// server (Batch 7).
public enum CentralLinkFailure: Error, Equatable, Sendable {
    /// No Plainpost server is configured on this device.
    case notConfigured
    /// Plainpost's server has no Central link routes (an older release): 404 or 405.
    case unsupported
    /// The Node is configured with another Plainpost server than this device.
    case centralMismatch
    /// The server refused (Apple's sign-in, an expired challenge); its problem code.
    case refused(String?)
    /// The server couldn't be reached, or answered that it's unavailable or busy; its `Retry-After`
    /// in seconds when it gave one (429, 503).
    case unreachable(retryAfter: TimeInterval?)
    /// The server's answer failed a check.
    case untrusted
}

/// Plainpost's server's Central link routes the apps call themselves: `POST /v1/links`
/// (create, with Sign in with Apple and the Node's challenge) and `POST /v1/links/delete`
/// (carry an erased Node's order). Neither needs a session; a hosted account's link may
/// carry its hosted session instead of an Apple token.
public struct CentralLinkClient: Sendable {
    public let origin: URL
    private let transport: any AccountHTTPTransport

    public init(origin: URL, transport: any AccountHTTPTransport = URLSessionAccountHTTPTransport()) throws {
        guard CentralLinkWire.validOrigin(origin.absoluteString) || CentralLinkWire.validOrigin(Self.originString(origin)) else { throw CentralLinkFailure.notConfigured }
        self.origin = origin
        self.transport = transport
    }

    /// The origin as the wires spell it: scheme and host (and port), no trailing slash.
    public static func originString(_ url: URL) -> String {
        var text = url.absoluteString
        while text.hasSuffix("/") { text.removeLast() }
        return text
    }

    public var originString: String { Self.originString(origin) }

    private func post(_ path: String, body: Data, authorization: String? = nil) async throws -> AccountHTTPResponse {
        var request = URLRequest(url: origin.appending(path: path))
        request.httpMethod = "POST"
        request.httpBody = body
        request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        if let authorization { request.setValue(authorization, forHTTPHeaderField: "Authorization") }
        request.timeoutInterval = 30
        do {
            return try await transport.send(request, maximumResponseBytes: 64 * 1024)
        } catch is CancellationError {
            throw CancellationError()
        } catch {
            centralLinkLogger.error("central_link_unreachable path=\(path, privacy: .public)")
            throw CentralLinkFailure.unreachable(retryAfter: nil)
        }
    }

    /// Creates the link and returns Central's answer once it names exactly `challenge`.
    /// The caller verifies the link document against its manifests.
    public func createLink(appleIdentityToken: String, challenge: CentralLinkChallengeResultV1) async throws -> CentralLinkResultV1 {
        let response = try await post("/v1/links", body: CentralLinkWire.linkRequest(appleIdentityToken: appleIdentityToken, challenge: challenge.challenge))
        return try Self.linkResult(response, challenge: challenge)
    }

    /// The same link for a hosted account: the hosted session names the account
    /// (`Authorization: PlainpostHosted <token>`), and no Apple token is sent. A refusal
    /// (`hosted.problem.v1` or `central.link-problem.v1`) is `.refused(code)`.
    public func createLink(hostedSessionToken: String, challenge: CentralLinkChallengeResultV1) async throws -> CentralLinkResultV1 {
        let response = try await post("/v1/links", body: CentralLinkWire.hostedLinkRequest(challenge: challenge.challenge), authorization: "PlainpostHosted \(hostedSessionToken)")
        return try Self.linkResult(response, challenge: challenge)
    }

    private static func linkResult(_ response: AccountHTTPResponse, challenge: CentralLinkChallengeResultV1) throws -> CentralLinkResultV1 {
        switch response.statusCode {
        case 200:
            guard let result = try? CentralLinkResultV1.decode(response.body), result.answers(challenge.payload) else { throw CentralLinkFailure.untrusted }
            return result
        default:
            throw failure(response)
        }
    }

    /// Carries a deletion order. True once the link is gone (deleted now, or already).
    public func deleteLink(order: NodeSignedDocumentV1) async throws -> Bool {
        let response = try await post("/v1/links/delete", body: CentralLinkWire.linkDeleteRequest(order: order))
        switch response.statusCode {
        case 200, 404, 410: return true
        default: throw Self.failure(response)
        }
    }

    static func failure(_ response: AccountHTTPResponse) -> CentralLinkFailure {
        let code = CentralLinkWire.problemCode(response.body)
        centralLinkLogger.error("central_link_refused status=\(response.statusCode, privacy: .public) code=\(code ?? "none", privacy: .public)")
        switch response.statusCode {
        case 404 where code == nil, 405: return .unsupported
        case 500 ... 599, 408, 429: return .unreachable(retryAfter: HostedSyncWire.retryAfter(response))
        default: return .refused(code)
        }
    }
}

/// Turning notifications on, the app's half (§5.1 steps 2–3): Sign in with Apple bound to
/// the Node's challenge, Plainpost's server's link, and the link document's check against
/// this device's manifests. The runner did steps 1 and 4 (the Node's challenge, and handing
/// the result to the Node).
public enum CentralLinkEnrollment {
    public struct Linked: Sendable {
        public let result: CentralLinkResultV1
        public let origin: String
        public let key: CentralLinkVerifiedKey
    }

    /// `configuredOrigin` is this device's Plainpost server, nil when none is configured.
    /// The Node's own Central, when it names one, must be that same server.
    public static func link(
        challenge: CentralLinkChallengeResultV1,
        configuredOrigin: URL?,
        signIn: (Data) async throws -> String,
        makeClient: (URL) throws -> CentralLinkClient,
        verify: (CentralDocumentV1) throws -> CentralLinkVerifiedKey
    ) async throws -> Linked {
        let client = try linkClient(challenge: challenge, configuredOrigin: configuredOrigin, makeClient: makeClient)
        let token = try await signIn(CentralLinkWire.appleNonce(challengePayload: challenge.challenge.payload))
        let result = try await client.createLink(appleIdentityToken: token, challenge: challenge)
        return try linked(result, client: client, verify: verify)
    }

    /// The same link for a hosted account, with its hosted session instead of Sign in with
    /// Apple (no Apple prompt). The same origin rule as the Apple-token path.
    public static func link(
        challenge: CentralLinkChallengeResultV1,
        configuredOrigin: URL?,
        hostedSessionToken: String,
        makeClient: (URL) throws -> CentralLinkClient,
        verify: (CentralDocumentV1) throws -> CentralLinkVerifiedKey
    ) async throws -> Linked {
        let client = try linkClient(challenge: challenge, configuredOrigin: configuredOrigin, makeClient: makeClient)
        let result = try await client.createLink(hostedSessionToken: hostedSessionToken, challenge: challenge)
        return try linked(result, client: client, verify: verify)
    }

    private static func linkClient(challenge: CentralLinkChallengeResultV1, configuredOrigin: URL?, makeClient: (URL) throws -> CentralLinkClient) throws -> CentralLinkClient {
        guard let configuredOrigin else { throw CentralLinkFailure.notConfigured }
        let client = try makeClient(configuredOrigin)
        if let nodeOrigin = challenge.centralOrigin, nodeOrigin != client.originString { throw CentralLinkFailure.centralMismatch }
        return client
    }

    private static func linked(_ result: CentralLinkResultV1, client: CentralLinkClient, verify: (CentralDocumentV1) throws -> CentralLinkVerifiedKey) throws -> Linked {
        let key: CentralLinkVerifiedKey
        do { key = try verify(result.link) } catch { throw CentralLinkFailure.untrusted }
        return Linked(result: result, origin: client.originString, key: key)
    }
}

/// Deletion orders a device carries to Plainpost's server after it erased its Sync Node
/// (§4.5): kept until the server answers that the link is gone. Not a secret: the order only
/// lets the server delete a link the erased Node held.
public protocol CentralLinkDeletionStoring: Sendable {
    func pending() -> [CentralLinkPendingDeletion]
    func add(_ deletion: CentralLinkPendingDeletion)
    func remove(_ deletion: CentralLinkPendingDeletion)
}

public struct CentralLinkPendingDeletion: Codable, Hashable, Sendable {
    public let origin: String
    /// The order's exact wire (`node.central-link-delete.v1`).
    public let order: Data

    public init(origin: String, order: Data) {
        self.origin = origin
        self.order = order
    }
}

public final class UserDefaultsCentralLinkDeletionStore: CentralLinkDeletionStoring, @unchecked Sendable {
    public static let key = "plainpost.centralLink.pendingDeletions.v1"
    private let defaults: UserDefaults
    /// One lock for every store in the process: each change reads the list and writes it back, and two stores over
    /// the same defaults (a page model rebuilt while its courier still runs) would otherwise drop each other's orders.
    private static let lock = NSLock()

    public init(defaults: UserDefaults = .standard) { self.defaults = defaults }

    public func pending() -> [CentralLinkPendingDeletion] {
        Self.lock.withLock { load() }
    }

    public func add(_ deletion: CentralLinkPendingDeletion) {
        Self.lock.withLock {
            var values = load().filter { $0 != deletion }
            values.append(deletion)
            if values.count > 8 { centralLinkLogger.error("central_link_deletions_dropped count=\(values.count - 8, privacy: .public)") }
            save(Array(values.suffix(8)))
        }
    }

    public func remove(_ deletion: CentralLinkPendingDeletion) {
        Self.lock.withLock { save(load().filter { $0 != deletion }) }
    }

    private func load() -> [CentralLinkPendingDeletion] {
        guard let data = defaults.data(forKey: Self.key) else { return [] }
        do {
            return try JSONDecoder().decode([CentralLinkPendingDeletion].self, from: data)
        } catch {
            // Nothing in it could be carried (the courier can't send an order it can't read): the next add replaces it.
            centralLinkLogger.error("central_link_deletions_unreadable")
            return []
        }
    }

    private func save(_ values: [CentralLinkPendingDeletion]) {
        if values.isEmpty { defaults.removeObject(forKey: Self.key) } else { defaults.set(try? JSONEncoder().encode(values), forKey: Self.key) }
    }
}

public enum CentralLinkDeletionCourier {
    /// Sends every pending order; each that the server answered stays done. Returns how
    /// many are still pending.
    @discardableResult
    public static func deliverPending(store: any CentralLinkDeletionStoring, makeClient: (URL) throws -> CentralLinkClient) async -> Int {
        var remaining = 0
        for deletion in store.pending() {
            guard let url = URL(string: deletion.origin), let order = try? NodeSignedDocumentV1.decode(deletion.order, maximumBytes: 16 * 1024), order.kind == CentralLinkKind.deletionOrder else {
                store.remove(deletion)
                continue
            }
            do {
                if try await makeClient(url).deleteLink(order: order) {
                    store.remove(deletion)
                    continue
                }
            } catch CentralLinkFailure.refused(let code) where code == "expired" || code == "invalid" {
                // The server won't ever take it (too old, or not an order it can check).
                store.remove(deletion)
                continue
            } catch {}
            remaining += 1
        }
        return remaining
    }
}

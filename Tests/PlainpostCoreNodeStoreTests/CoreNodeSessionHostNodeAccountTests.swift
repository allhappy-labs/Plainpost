import Foundation
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostCore
import PlainpostCoreBridge
@testable import PlainpostCoreNodeStore
import PlainpostNodeMailMode
import PlainpostNodeTransport
import PlainpostProtocolTypes
import XCTest

private extension NodeAccountBrokerRuntime.MembershipRead {
    var memberAccountID: String? { if case .member(let membership) = self { membership.accountID.rawValue } else { nil } }
}

/// The production custody resolver (P6-h2, both hosts) and the host's signed sender over the core's lane.
final class CoreNodeSessionHostNodeAccountTests: XCTestCase {
    private func runtime() throws -> (runtime: NodeAccountBrokerRuntime, credentials: AccountCredentialStore, endpointStore: SyncNodeEndpointStore, nodeAccounts: NodeAccountStore) {
        let credentials = AccountCredentialStore(
            secretStore: InMemoryAccountSecretStore(), service: "CoreNodeSessionHostNodeAccountTests.\(UUID().uuidString)",
            accessGroup: PlainpostAccountSharedKeychain.accessGroup)
        let endpointStore = try SyncNodeEndpointStore(secretStore: InMemoryAccountSecretStore(), accessGroup: PlainpostAccountSharedKeychain.accessGroup)
        let nodeAccounts = credentials.makeNodeAccountStore()
        let runtime = NodeAccountBrokerRuntime(credentials: credentials, endpointStore: endpointStore, platform: .macos, nodeAccounts: nodeAccounts)
        return (runtime, credentials, endpointStore, nodeAccounts)
    }

    private static let accountID = "6f0c1a2b-3c4d-4e5f-8a9b-0c1d2e3f4a5b"

    private func membership(removed: Bool = false) throws -> NodeAccountMembership {
        try NodeAccountMembership(
            accountID: PlainpostAccountID(Self.accountID), deviceID: AccountDeviceID("7a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"),
            platform: .macos, nodeID: AccountDeviceID("8b2c3d4e-5f6a-4b7c-9d8e-0f1a2b3c4d5e"),
            nodeSigningKeyDigest: Data(repeating: 7, count: 32), trustEpoch: AccountTrustEpoch(wire: "1"), label: "Mac", removed: removed)
    }

    private func check(_ host: CoreNodeSessionHost, _ nodeAccountID: String) throws -> CoreAPIV1.HostNodeSessionCheckResult {
        guard case .nodeSessionCheckResult(let result)? = try host.answer(.nodeSessionCheck(.init(nodeAccountID: nodeAccountID))) else {
            throw CoreNodeClientError.unexpectedResult
        }
        return result
    }

    /// No membership (a Direct device), another account's ID, or a removed device: no session, refused before any
    /// custody step; never another record.
    func testTheResolverServesOnlyTheMembershipsAccountAndOnlyWhileItIsLive() throws {
        let fixture = try runtime()
        let host = CoreNodeSessionHost.nodeAccount(runtime: fixture.runtime, credentials: fixture.credentials, endpointStore: fixture.endpointStore)
        XCTAssertNil(CoreNodeSessionHost.nodeAccountID(runtime: fixture.runtime))
        XCTAssertEqual(try check(host, Self.accountID).refusal, .noSession)

        try fixture.nodeAccounts.saveMembership(try membership())
        XCTAssertEqual(CoreNodeSessionHost.nodeAccountID(runtime: fixture.runtime), Self.accountID)
        XCTAssertEqual(try check(host, "00000000-0000-4000-8000-000000000000").refusal, .noSession, "another account's ID")
        // The membership's own ID without a device identity or a verified head: still no session to speak of.
        XCTAssertEqual(try check(host, Self.accountID).admission, .refused)

        try fixture.nodeAccounts.markRemoved(accountID: try membership().accountID, deviceID: try membership().deviceID)
        XCTAssertNil(CoreNodeSessionHost.nodeAccountID(runtime: fixture.runtime), "a removed device names no Node account")
        XCTAssertEqual(try check(host, Self.accountID).refusal, .noSession)
    }

    /// Several memberships (TF-11): the resolver looks each Node account up by its own ID, and the one client's Node
    /// account is the active (oldest live) membership's.
    func testTheResolverLooksUpEachMembershipByItsNodeAccountID() throws {
        let fixture = try runtime()
        let host = CoreNodeSessionHost.nodeAccount(runtime: fixture.runtime, credentials: fixture.credentials, endpointStore: fixture.endpointStore)
        let team = "9c3d4e5f-6a7b-4c8d-9e0f-1a2b3c4d5e6f"
        try fixture.nodeAccounts.saveMembership(try membership())
        try fixture.nodeAccounts.saveMembership(try NodeAccountMembership(
            accountID: PlainpostAccountID(team), deviceID: AccountDeviceID("0d1e2f3a-4b5c-4d6e-8f7a-8b9c0d1e2f3a"),
            platform: .macos, nodeID: AccountDeviceID("1e2f3a4b-5c6d-4e7f-8a9b-0c1d2e3f4a5b"),
            nodeSigningKeyDigest: Data(repeating: 8, count: 32), trustEpoch: AccountTrustEpoch(wire: "1"), label: "Mac"))
        XCTAssertEqual(CoreNodeSessionHost.nodeAccountID(runtime: fixture.runtime), Self.accountID, "the oldest live membership")
        // The lookup: each membership by its own Node account ID, none for another.
        XCTAssertEqual(fixture.runtime.readMembership(nodeAccountID: team).memberAccountID, team)
        XCTAssertEqual(fixture.runtime.readMembership(nodeAccountID: Self.accountID).memberAccountID, Self.accountID)
        XCTAssertEqual(fixture.runtime.readMembership(nodeAccountID: "00000000-0000-4000-8000-000000000000"), .none)
        XCTAssertEqual(try check(host, team).admission, .refused, "no identity or head here yet")

        try fixture.nodeAccounts.markRemoved(accountID: try membership().accountID, deviceID: try membership().deviceID)
        XCTAssertEqual(CoreNodeSessionHost.nodeAccountID(runtime: fixture.runtime), team, "the live one once the first ended")
        XCTAssertEqual(try check(host, Self.accountID).refusal, .noSession)
    }

    /// The host's signed traffic is the lane's (caller `service`), the trust pages' digest decoded from base64url, and
    /// the lane's failures read as the session errors the trust and move clients know.
    func testTheHostSenderAsksAsTheServiceAndDecodesTheDigest() async throws {
        let digest = Data((0..<32).map { UInt8($0) })
        let encoded = digest.base64EncodedString().replacingOccurrences(of: "+", with: "-")
            .replacingOccurrences(of: "/", with: "_").replacingOccurrences(of: "=", with: "")
        let transport = LaneTransport(digest: encoded)
        let sender = CoreNodeHostSender(host: CoreNodeClient(transport: transport, nodeAccountID: Self.accountID).host)

        let signed = try await sender.sendCapturingSignedRequest(method: "GET", path: "/v1/trust/chain", body: Data(), maximumResponseBytes: 1 << 20)
        XCTAssertEqual(signed.signedRequestDigest, digest)
        XCTAssertEqual(signed.response.statusCode, 200)
        let plain = try await sender.send(method: "GET", path: "/v1/status", body: Data(), maximumResponseBytes: 1 << 20)
        XCTAssertEqual(plain.body, Data("{}".utf8))
        let proxies = transport.requests
        XCTAssertEqual(proxies.map(\.caller), [.service, .service])
        XCTAssertEqual(proxies.map(\.captureDigest), [true, nil])
        XCTAssertEqual(proxies.map(\.nodeAccountID), [Self.accountID, Self.accountID])

        transport.fail(with: .transportFailureAfterDispatch)
        do {
            _ = try await sender.send(method: "POST", path: "/v1/mail/providers/google/authorize", body: Data(), maximumResponseBytes: 1 << 20)
            XCTFail("a lost answer answered")
        } catch let error as NodeSessionError {
            XCTAssertEqual(error, .transportFailureAfterDispatch)
        }
        transport.fail(with: nil, digest: "not-a-digest")
        do {
            _ = try await sender.sendCapturingSignedRequest(method: "GET", path: "/v1/trust/chain", body: Data(), maximumResponseBytes: 1 << 20)
            XCTFail("a page without its digest was taken")
        } catch let error as NodeSessionError {
            XCTAssertEqual(error, .invalidValue)
        }
    }
}

private final class LaneTransport: CoreNodeClientTransport, @unchecked Sendable {
    private let lock = NSLock()
    private var recorded: [CoreAPIV1.NodeProxyRequest] = []
    private var failure: CoreAPIV1.NodeFailure?
    private var digest: String

    init(digest: String) { self.digest = digest }

    var requests: [CoreAPIV1.NodeProxyRequest] { lock.withLock { recorded } }

    func fail(with failure: CoreAPIV1.NodeFailure?, digest: String? = nil) {
        lock.withLock {
            self.failure = failure
            if let digest { self.digest = digest }
        }
    }

    func submitResponse(_ request: CoreAPIV1.Request) async throws -> CoreAPIV1.ResponseEnvelope {
        guard case .nodeProxyRequest(let proxy) = request else { throw CoreNodeClientError.unexpectedResult }
        let (failure, digest) = lock.withLock { () -> (CoreAPIV1.NodeFailure?, String) in
            recorded.append(proxy)
            return (self.failure, self.digest)
        }
        if let failure { return .init(ok: false, error: .init(code: .nodeFailure, message: "lane", nodeFailure: failure)) }
        return .init(ok: true, result: .nodeProxyRequestResult(.init(
            status: 200, headers: [], body: Data("{}".utf8).base64EncodedString(),
            signedRequestDigest: proxy.captureDigest == true ? digest : nil)))
    }
}

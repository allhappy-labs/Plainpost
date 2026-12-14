import CryptoKit
import Foundation
import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime
import PlainpostNodeMailMode
import PlainpostNodeTransport
import PlainpostServiceIPC
@testable import PlainpostUI
import XCTest

/// The P2-6 gate: a fresh install on the simulator recovers against a real local Node, through
/// the app's own model and runtime, with empty stores. The Go side
/// (`TestRecoveryOnTheSimulatorAgainstALocalNode`) runs the Node, adds the key and checks the result.
/// Skipped unless that harness wrote its file.
final class RecoveryKeyLocalNodeTests: XCTestCase {
    private static let harnessFile = "/tmp/plainpost-p26-recovery-node.json"

    private struct Harness: Decodable {
        let origin: String
        let proxy: String
        let certificate: String
        let words: String
        let code: String
    }

    /// Sends to the harness's TLS proxy, trusting only its certificate. The Node sees the request as
    /// if it came to its own origin, which is what its signature binds.
    private final class PinnedTransport: NSObject, NodeHTTPTransport, URLSessionDelegate, @unchecked Sendable {
        let proxy: URL
        let certificate: Data
        private lazy var session = URLSession(configuration: .ephemeral, delegate: self, delegateQueue: nil)

        init(proxy: URL, certificate: Data) {
            self.proxy = proxy
            self.certificate = certificate
        }

        func urlSession(_ session: URLSession, didReceive challenge: URLAuthenticationChallenge) async -> (URLSession.AuthChallengeDisposition, URLCredential?) {
            guard let trust = challenge.protectionSpace.serverTrust,
                  let chain = SecTrustCopyCertificateChain(trust) as? [SecCertificate], let leaf = chain.first,
                  SecCertificateCopyData(leaf) as Data == certificate
            else { return (.cancelAuthenticationChallenge, nil) }
            return (.useCredential, URLCredential(trust: trust))
        }

        func send(_ request: URLRequest, maximumResponseBytes: Int) async throws -> NodeHTTPResponse {
            var routed = request
            var components = URLComponents(url: request.url!, resolvingAgainstBaseURL: false)!
            components.host = proxy.host
            components.port = proxy.port
            routed.url = components.url
            let (data, response) = try await session.data(for: routed)
            let http = response as! HTTPURLResponse
            var headers: [String: String] = [:]
            for (key, value) in http.allHeaderFields { headers["\(key)"] = "\(value)" }
            return NodeHTTPResponse(statusCode: http.statusCode, url: request.url!, headers: headers, body: data)
        }
    }

    private struct NoProfiles: SyncNodeBootstrapProfileStoring {
        func load() throws -> SyncNodeBootstrapProfile? { nil }
        func importProfile(_ profile: SyncNodeBootstrapProfile) throws {}
        func retire(expectedCapabilityID: Data) throws {}
    }

    private struct Performer: PlainpostNodeTrustPerforming {
        func performNodeTrustCommand(_ command: PlainpostNodeTrustCommand) async throws -> PlainpostNodeTrustReply {
            PlainpostNodeTrustReply(state: PlainpostNodeAccountState(membership: .member, hasSession: true))
        }
    }

    @MainActor
    func testAFreshDeviceRecoversAgainstALocalNode() async throws {
        guard let raw = FileManager.default.contents(atPath: Self.harnessFile) else { throw XCTSkip("needs the Go harness") }
        let harness = try JSONDecoder().decode(Harness.self, from: raw)
        let certificate = try XCTUnwrap(Data(base64Encoded: harness.certificate))
        let client = NodeTLSClient(transport: PinnedTransport(proxy: try XCTUnwrap(URL(string: harness.proxy)), certificate: certificate))
        // A fresh install: every store empty.
        let secrets = InMemoryAccountSecretStore()
        let service = "plainpost-p26-\(UUID().uuidString)"
        let credentials = AccountCredentialStore(secretStore: secrets, service: service, secureEnclaveIdentityProvider: nil, secureEnclaveIdentityResolver: nil, secureEnclaveAgreementProvider: nil, secureEnclaveAgreementResolver: nil, trustStore: AccountTrustStore(secretStore: secrets, service: service + ".trust", operationFence: InProcessFence()))
        let nodeAccounts = credentials.makeNodeAccountStore()
        let endpoints = try SyncNodeEndpointStore(secretStore: secrets, service: service + ".session")
        XCTAssertNil(try nodeAccounts.loadActiveMembership())
        let recovery = NodeAccountRecovery(credentials: credentials, nodeAccounts: nodeAccounts, endpointStore: endpoints, platform: .ios, transportClient: client)
        let page = NodeAccountPageModel(dependencies: .init(
            performer: Performer(), authenticator: NoopLocalApprovalAuthenticator(),
            prepareIdentity: { _ = try credentials.loadOrCreateDeviceIdentity() },
            deviceLabel: "Simulator iPhone", profileStore: NoProfiles(),
            recoverDevice: { key, origin, label, dropping, expected in
                _ = try await recovery.recover(key: key, origin: origin, label: label, dropping: dropping, expectedNodeID: expected)
            }
        ))
        let use = page.useRecoveryKey
        // A typo costs nothing.
        var typo = harness.words.split(separator: " ").map(String.init)
        typo[0] = typo[0] == "abandon" ? "ability" : "abandon"
        use.words = typo.joined(separator: " ")
        await use.submit()
        XCTAssertEqual(use.message, PlainpostSyncCopy.useRecoveryKeyWrongWords)
        // The real words, then the address from the page.
        use.words = harness.words
        await use.submit()
        XCTAssertEqual(use.phase, .needsAddress)
        use.address = harness.origin
        await use.submit()
        XCTAssertEqual(use.phase, .done, use.message ?? "")
        // Saved together, working, and the key gone.
        let membership = try XCTUnwrap(try nodeAccounts.loadActiveMembership())
        let head = try XCTUnwrap(try credentials.loadCurrentTrustHead(for: membership.accountID))
        XCTAssertEqual(head.members.filter { $0.kind == "recovery" }.count, 0)
        XCTAssertTrue(head.members.contains { $0.deviceID == membership.deviceID && $0.platform == "ios" })
        let identity = try XCTUnwrap(try credentials.loadExistingDeviceIdentity())
        let transport = try NodeAccountSession.restore(membership: membership, identity: identity, store: endpoints, client: client)
        let trust = NodeTrustClient(sender: transport, accountID: membership.accountID, nodeID: membership.nodeID)
        let features = try await trust.capabilityFeatures()
        XCTAssertTrue(features.contains("recovery_key.v1"))
        // The same words again: the key was used.
        let second = NodeAccountRecovery(credentials: credentials, nodeAccounts: NodeAccountStore(secretStore: InMemoryAccountSecretStore(), service: service + ".other"), endpointStore: endpoints, platform: .ios, transportClient: client)
        do {
            _ = try await second.recover(key: try RecoveryKey(words: harness.words), origin: try NodeEndpointURL(harness.origin), label: "Thief")
            XCTFail("a used key worked")
        } catch { XCTAssertEqual(error as? NodeAccountRecovery.Failure, .keyNotAccepted) }
        // The real app target compiled this model and page, and the page draws on iOS.
        let content = RecoveryKeyPageContent(words: harness.words.split(separator: " ").map(String.init), code: harness.code, address: harness.origin, hosted: false)
        let pdf = try XCTUnwrap(RecoveryKeyPrinting.pdfData(content))
        XCTAssertTrue(pdf.starts(with: Data("%PDF".utf8)))
    }
}

private final class InProcessFence: AccountOperationFencing, @unchecked Sendable {
    private let lock = NSRecursiveLock()
    func withLock<T>(accountID _: PlainpostAccountID, _ operation: () throws -> T) throws -> T {
        lock.lock(); defer { lock.unlock() }
        return try operation()
    }
}

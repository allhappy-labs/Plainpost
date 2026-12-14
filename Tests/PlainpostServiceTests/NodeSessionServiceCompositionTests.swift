import Foundation
import XCTest
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostCore
import PlainpostCoreNodeStore
import PlainpostNodeMailMode
import PlainpostProtocolTypes
@testable import PlainpostSecrets
@testable import PlainpostService
@testable import PlainpostServiceIPC
@testable import PlainpostServiceRuntime

/// The app's XPC Node session route since P6-h2: the service answers it through its writer core's lane, as the app,
/// for this Mac's Node account.
final class NodeSessionServiceCompositionTests: XCTestCase {
    // A Direct Mac (no Node account) still runs the service: Node session calls fail typed and closed, and the mail
    // XPC surface stays available.
    func testServiceStartsCleanlyWithoutANodeAccount() async throws {
        let handlers = PlainpostServiceComposition.nodeSessionHandlers(nodeClient: nil)
        let listener = PlainpostServiceListener(
            lifecycleCoordinator: PlainpostServiceLifecycleCoordinator(
                vaultSession: VaultSession(provider: UnlockedVaultKeyProvider()),
                prepareForegroundUnlock: {},
                beginVaultLockdown: {},
                confirmVaultLocked: {},
                reopenRuntimeConstruction: {}
            ),
            nodeSession: handlers
        )
        let app = listener.exportedService(for: .app)

        let request = try PlainpostNodeSessionRequest(method: "GET", path: "/v1/status", body: Data()).dto()
        let performed: (PlainpostNodeSessionResponseDTO?, PlainpostXPCErrorDTO?) = await withCheckedContinuation { continuation in
            app.performNodeSessionRequest(request) { continuation.resume(returning: ($0, $1)) }
        }
        XCTAssertNil(performed.0)
        XCTAssertEqual(performed.1.map(PlainpostServiceClientError.init(dto:)), .nodeSession(.noActiveSession))

        let status: (PlainpostVaultStatusDTO?, PlainpostXPCErrorDTO?) = await withCheckedContinuation { continuation in
            app.status { continuation.resume(returning: ($0, $1)) }
        }
        XCTAssertNotNil(status.0, "mail XPC stays available without a Node session")
        XCTAssertNil(status.1)
    }

    /// The app's request is the lane's `NodeProxyRequest`: caller `app` and the service's Node account, whatever the
    /// app could have said; the answer comes back as the Node gave it.
    func testAnAppRequestIsAnAppProxyOnTheServicesNodeAccount() async throws {
        let recorder = SubmitRecorder { request in
            guard case .nodeProxyRequest = request else { return nil }
            return .nodeProxyRequestResult(.init(status: 200, headers: [.init(name: "Content-Type", value: "application/json")],
                                                 body: Data("{\"ok\":1}".utf8).base64EncodedString()))
        }
        let response = try await PlainpostServiceComposition.appNodeRequest(
            try PlainpostNodeSessionRequest(method: "PUT", path: "/v1/notifications/policy", body: Data("{}".utf8)),
            nodeAccountID: "member-1", submit: recorder.submit)
        XCTAssertEqual(response.statusCode, 200)
        XCTAssertEqual(response.headers["Content-Type"], "application/json")
        XCTAssertEqual(response.body, Data("{\"ok\":1}".utf8))
        guard case .nodeProxyRequest(let proxy)? = recorder.requests.first else { return XCTFail() }
        XCTAssertEqual(proxy.caller, .app)
        XCTAssertEqual(proxy.nodeAccountID, "member-1")
        XCTAssertEqual(proxy.method, .put)
        XCTAssertNil(proxy.captureDigest)
    }

    /// The broker's scheduled-job pseudo-route is the core's `SubmitScheduledJobOperation` with the app's bytes.
    func testTheScheduledJobPseudoRouteIsTheCoresOperation() async throws {
        let recorder = SubmitRecorder { request in
            guard case .submitScheduledJobOperation = request else { return nil }
            return .scheduledJobOperationResult(.init(status: 409, body: Data("{\"category\":\"conflict\"}".utf8).base64EncodedString()))
        }
        let body = Data("{\"kind\":\"plainpost.app.scheduled-job-operation.v1\"}".utf8)
        let response = try await PlainpostServiceComposition.appNodeRequest(
            try PlainpostNodeSessionRequest(method: "POST", path: PlainpostServiceComposition.appScheduledJobOperationPath, body: body),
            nodeAccountID: "member-1", submit: recorder.submit)
        XCTAssertEqual(response.statusCode, 409, "a refusal the Node named is relayed as its problem")
        guard case .submitScheduledJobOperation(let operation)? = recorder.requests.first else { return XCTFail() }
        XCTAssertEqual(operation.nodeAccountID, "member-1")
        XCTAssertEqual(Data(base64Encoded: operation.body), body)
    }

    /// The lane's failures cross XPC as the typed failures the app's sender reads.
    func testLaneFailuresCrossXPCAsTypedNodeSessionFailures() {
        let cases: [(CoreAPIV1.NodeFailure, PlainpostNodeSessionFailure)] = [
            (.pathNotAllowed, .pathNotAllowed), (.notAdmitted, .notAdmitted), (.authenticationRejected, .authenticationRejected),
            (.applicationResultUncertain, .applicationResultUncertain), (.transportFailureAfterDispatch, .transportFailureAfterDispatch),
            (.nodeUnreachable, .transportFailure), (.transportFailure, .transportFailure), (.invalidValue, .invalidValue),
            (.untrustedResponse, .invalidValue), (.unavailable, .unavailable),
        ]
        for (failure, expected) in cases {
            XCTAssertEqual(PlainpostServiceComposition.nodeSessionFailure(for: CoreNodeClientError.node(failure, message: "")), expected, "\(failure)")
        }
        XCTAssertEqual(PlainpostServiceComposition.nodeSessionFailure(for: CancellationError()), .unavailable)
    }
}

private final class SubmitRecorder: @unchecked Sendable {
    private let lock = NSLock()
    private var recorded: [CoreAPIV1.Request] = []
    private let answer: @Sendable (CoreAPIV1.Request) -> CoreAPIV1.Result?
    init(answer: @escaping @Sendable (CoreAPIV1.Request) -> CoreAPIV1.Result?) { self.answer = answer }
    var requests: [CoreAPIV1.Request] { lock.withLock { recorded } }
    @Sendable func submit(_ request: CoreAPIV1.Request) async throws -> CoreAPIV1.Result {
        lock.withLock { recorded.append(request) }
        guard let result = answer(request) else { throw CoreNodeClientError.unexpectedResult }
        return result
    }
}

private struct UnlockedVaultKeyProvider: VaultKeyProvider {
    func createIfMissing() async throws {}
    func load(interactive: Bool, prompt: String?) async throws -> Data? { Data(repeating: 0x44, count: 32) }
    func countMatchingItems() async throws -> Int { 1 }
}

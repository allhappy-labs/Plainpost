import Foundation
import XCTest
@testable import PlainpostAccountRuntime
@testable import PlainpostNodeTransport
@testable import PlainpostServiceIPC
@testable import PlainpostUI

@MainActor
final class ServiceBrokeredNodeSenderTests: XCTestCase {
    func testSendRelaysTheRequestAndTheNodeResponseThroughTheService() async throws {
        let service = BrokerServiceStub()
        await service.respond(to: "/v1/status", status: 200, body: Data("node-status".utf8))
        let sender = ServiceBrokeredNodeSender(serviceClient: service)
        let response = try await sender.send(method: "GET", path: "/v1/status", body: Data(), maximumResponseBytes: 1_024)
        XCTAssertEqual(response.statusCode, 200)
        XCTAssertEqual(response.body, Data("node-status".utf8))
        XCTAssertNil(response.url.host, "the Node endpoint never reaches the app")
        let requests = await service.requests
        XCTAssertEqual(requests.map(\.path), ["/v1/status"])
        let reconciled = try await sender.reconcilePendingRequest()
        XCTAssertNil(reconciled, "the service settles retained requests; the app never receives another caller's replay")
    }

    func testResponseLargerThanTheCallerAllowanceIsRejected() async throws {
        let service = BrokerServiceStub()
        await service.respond(to: "/v1/status", status: 200, body: Data(repeating: 1, count: 2_048))
        let sender = ServiceBrokeredNodeSender(serviceClient: service)
        do {
            _ = try await sender.send(method: "GET", path: "/v1/status", body: Data(), maximumResponseBytes: 1_024)
            XCTFail("oversized response accepted")
        } catch let error as NodeSessionError { XCTAssertEqual(error, .invalidValue) }
    }

    func testServiceFailuresKeepTheNodeSessionDispatchDistinctions() async throws {
        let cases: [(PlainpostServiceClientError, String, Error)] = [
            (.nodeSession(.authenticationRejected), "GET", NodeSessionError.authenticationRejected),
            (.nodeSession(.transportFailureAfterDispatch), "POST", NodeSessionError.transportFailureAfterDispatch),
            (.nodeSession(.transportCancellationAfterDispatch), "POST", NodeSessionError.transportCancellationAfterDispatch),
            (.nodeSession(.applicationResultUncertain), "POST", NodeSessionError.applicationResultUncertain),
            (.nodeSession(.transportFailure), "POST", NodeSessionError.transportFailure),
            (.nodeSession(.invalidValue), "POST", NodeSessionError.invalidValue),
            (.nodeSession(.noEnrolledNode), "GET", PlainpostServiceClientError.nodeSession(.noEnrolledNode)),
            (.nodeSession(.pathNotAllowed), "POST", PlainpostServiceClientError.nodeSession(.pathNotAllowed)),
            // An XPC timeout may follow dispatch: only a body-free read may
            // treat it as not sent.
            (.timedOut, "POST", NodeSessionError.transportFailureAfterDispatch),
            (.serviceUnavailable, "PUT", NodeSessionError.transportFailureAfterDispatch),
            (.timedOut, "GET", NodeSessionError.transportFailure),
        ]
        for (failure, method, expected) in cases {
            let service = BrokerServiceStub()
            await service.fail(with: failure)
            let sender = ServiceBrokeredNodeSender(serviceClient: service)
            do {
                _ = try await sender.send(method: method, path: "/v1/user-records/push", body: Data(), maximumResponseBytes: 1_024)
                XCTFail("\(failure) succeeded")
            } catch {
                XCTAssertEqual(String(describing: error), String(describing: expected), "\(failure) \(method)")
            }
        }
    }

    func testConnectionVerificationRetriesUntilTheNodeIsReady() async throws {
        let service = BrokerServiceStub()
        await service.fail(with: .nodeSession(.transportFailure), times: 2)
        await service.respond(to: "/v1/status", status: 200, body: try NodeSyncCodec.encodeStatusResult(NodeSyncStatusResult(revision: "7", state: "ready")))
        let sender = ServiceBrokeredNodeSender(serviceClient: service)
        try await sender.verifyConnection(maximumAttempts: 3, delay: .zero)
        let paths = await service.requests.map(\.path)
        XCTAssertEqual(paths, ["/v1/status", "/v1/status", "/v1/status"])

        let unenrolled = BrokerServiceStub()
        await unenrolled.fail(with: .nodeSession(.noEnrolledNode))
        do {
            try await ServiceBrokeredNodeSender(serviceClient: unenrolled).verifyConnection(maximumAttempts: 5, delay: .zero)
            XCTFail("verified without a Node")
        } catch let error as PlainpostServiceClientError { XCTAssertEqual(error, .nodeSession(.noEnrolledNode)) }
        let unenrolledAttempts = await unenrolled.requests.count
        XCTAssertEqual(unenrolledAttempts, 1, "a missing session is not a readiness delay")
    }

    // Every Mac app Node session request goes through the service broker.
    func testMacAppNodeSessionTrafficUsesOnlyTheBroker() throws {
        let root = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        let account = try String(contentsOf: root.appendingPathComponent("Sources/PlainpostUI/DeviceAccountModel.swift"), encoding: .utf8)
        XCTAssertFalse(account.contains("SyncNodeSessionLocator"), "the Mac calendar authority must not discover its own Node session")
        XCTAssertFalse(account.contains("NodeSessionTransport"))
        XCTAssertTrue(account.contains("ServiceBrokeredNodeSender(serviceClient:"))
        XCTAssertTrue(account.contains("ServiceNodeTrustPerformer(client: serviceClient)"), "your server page's actions go to the service")

        let app = try String(contentsOf: root.appendingPathComponent("Sources/PlainpostApp/PlainpostApp.swift"), encoding: .utf8)
        XCTAssertFalse(app.contains("AccountCredentialStore()"), "the app passes the shared group explicitly")
        XCTAssertEqual(app.components(separatedBy: "AccountCredentialStore(accessGroup: PlainpostAccountSharedKeychain.accessGroup)").count - 1, 2)
    }
}

/// A service client that answers Node session requests from canned responses.
actor BrokerServiceStub: PlainpostServiceClientProtocol {
    private(set) var requests: [PlainpostNodeSessionRequest] = []
    private var responses: [String: (Int, Data)] = [:]
    private var failure: PlainpostServiceClientError?
    private var failuresRemaining = Int.max

    func respond(to path: String, status: Int, body: Data) { responses[path] = (status, body) }
    func fail(with error: PlainpostServiceClientError, times: Int = .max) { failure = error; failuresRemaining = times }

    nonisolated func status() async throws -> PlainpostVaultStatus { PlainpostVaultStatus(availability: .unlocked, matchingKeyItemCount: 1) }
    nonisolated func unlock(reason: String) async throws {}
    nonisolated func lock() async throws {}

    func performNodeSessionRequest(_ request: PlainpostNodeSessionRequest) async throws -> PlainpostNodeSessionResponse {
        requests.append(request)
        if let failure, failuresRemaining > 0 {
            failuresRemaining -= 1
            throw failure
        }
        guard let (status, body) = responses[request.path] else { throw PlainpostServiceClientError.nodeSession(.unavailable) }
        return try PlainpostNodeSessionResponse(statusCode: status, headers: [:], body: body)
    }
}

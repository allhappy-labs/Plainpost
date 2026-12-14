import Foundation
import XCTest
import PlainpostAccountProtocol
@testable import PlainpostNodeTransport

/// The client side of the Node's long-poll on `POST /v1/mail/deltas` (C2):
/// `waitMilliseconds` is sent only when asked for, a long-poll gives way to any
/// other request of the session, an older Node's 400 drops to no-wait for the
/// client's lifetime, and the capability is read from `/v1/capabilities`.
final class NodeSyncMailDeltasWaitTests: XCTestCase {
    private let url = URL(string: "https://node.example.ts.net:443")!

    func testWaitIsSentOnlyWhenAskedForAndIsCanonical() async throws {
        let page = try emptyPage(cursor: "c1")
        let sender = YieldRecordingSender(responses: [ok(page), ok(page)])
        let client = NodeSyncClient(sender: sender)

        _ = try await client.mailDeltas(after: "c1", limit: 1)
        _ = try await client.mailDeltas(after: "c1", limit: 1, waitMilliseconds: 25_000)

        let requests = sender.requests
        XCTAssertEqual(requests.map(\.path), ["/v1/mail/deltas", "/v1/mail/deltas"])
        XCTAssertEqual(String(decoding: requests[0].body, as: UTF8.self),
                       #"{"after":"c1","kind":"node-sync.delta-request.v1","limit":1}"#)
        XCTAssertEqual(String(decoding: requests[1].body, as: UTF8.self),
                       #"{"after":"c1","kind":"node-sync.delta-request.v1","limit":1,"waitMilliseconds":25000}"#)
        XCTAssertEqual(requests.map(\.yielding), [false, true], "only the long-poll gives way to other requests")
        let decoded = try NodeSyncMailModeCodec.decodeMailDeltaRequest(requests[1].body)
        XCTAssertEqual(decoded.request, try NodeSyncDeltaRequest(after: "c1", limit: 1))
        XCTAssertEqual(decoded.waitMilliseconds, 25_000)
        XCTAssertNil(try NodeSyncMailModeCodec.decodeMailDeltaRequest(requests[0].body).waitMilliseconds)
    }

    func testWaitIsClampedToTheContractAndZeroSendsNoField() async throws {
        let page = try emptyPage(cursor: "c1")
        let sender = YieldRecordingSender(responses: [ok(page), ok(page)])
        let client = NodeSyncClient(sender: sender)

        _ = try await client.mailDeltas(after: "c1", limit: 1, waitMilliseconds: 90_000)
        _ = try await client.mailDeltas(after: "c1", limit: 1, waitMilliseconds: 0)

        let requests = sender.requests
        XCTAssertEqual(try NodeSyncMailModeCodec.decodeMailDeltaRequest(requests[0].body).waitMilliseconds, 25_000)
        XCTAssertNil(try NodeSyncMailModeCodec.decodeMailDeltaRequest(requests[1].body).waitMilliseconds)
        XCTAssertThrowsError(try NodeSyncMailModeCodec.encodeMailDeltaRequest(
            NodeSyncDeltaRequest(after: "c1", limit: 1), waitMilliseconds: 25_001))
        XCTAssertThrowsError(try NodeSyncMailModeCodec.encodeMailDeltaRequest(
            NodeSyncDeltaRequest(after: "c1", limit: 1), waitMilliseconds: 0), "the Node refuses an explicit 0")
    }

    func testALongPollIsNeverRetriedOnItsOwn() async throws {
        let unavailable = NodeHTTPResponse(statusCode: 503, url: url, headers: [:],
                                           body: try NodeSyncCodec.encodeProblem(NodeSyncProblemResult(category: .unavailable)))
        let sender = YieldRecordingSender(responses: [unavailable, ok(try emptyPage(cursor: "c1"))])
        let client = NodeSyncClient(sender: sender)

        do {
            _ = try await client.mailDeltas(after: "c1", limit: 1, waitMilliseconds: 25_000)
            XCTFail("an unavailable Node answered a page")
        } catch {
            XCTAssertEqual(error as? NodeSyncClientError, .problem(.unavailable))
        }
        XCTAssertEqual(sender.requests.count, 1, "the loop decides when to ask again")
    }

    func testARefusedWaitFailsTheReadWithoutARetryWithoutTheField() async throws {
        // The capability check replaced the retry without the field (the version handshake): a Node that lists the
        // wait and refuses it is broken, and the read fails.
        let refused = NodeHTTPResponse(statusCode: 400, url: url, headers: [:],
                                       body: try NodeSyncCodec.encodeProblem(NodeSyncProblemResult(category: .invalidRequest)))
        let sender = YieldRecordingSender(responses: [refused, ok(try emptyPage(cursor: "c2"))])
        let client = NodeSyncClient(sender: sender)
        do {
            _ = try await client.mailDeltas(after: "c1", limit: 1, waitMilliseconds: 25_000)
            XCTFail("a refused wait answered a page")
        } catch {
            XCTAssertEqual(error as? NodeSyncClientError, .problem(.invalidRequest))
        }
        let bodies = sender.requests.map { try? NodeSyncMailModeCodec.decodeMailDeltaRequest($0.body).waitMilliseconds }
        XCTAssertEqual(bodies, [25_000])
    }

    func testCapabilityIsReadFromTheNodesFeatureList() async throws {
        let listed = try NodeSyncPlatformCodec.encodeCapabilities(NodeSyncCapabilities(features: [NodeSyncCapabilities.mailDeltasWait, "rules.v1"]))
        let unlisted = try NodeSyncPlatformCodec.encodeCapabilities(NodeSyncCapabilities(features: ["rules.v1"]))
        let missing = NodeHTTPResponse(statusCode: 404, url: url, headers: [:], body: Data())
        let unavailable = NodeHTTPResponse(statusCode: 503, url: url, headers: [:],
                                           body: try NodeSyncCodec.encodeProblem(NodeSyncProblemResult(category: .unavailable)))

        let supported = try await NodeSyncClient(sender: YieldRecordingSender(responses: [ok(listed)])).supportsMailDeltasWait()
        XCTAssertEqual(supported, true)
        let unsupported = try await NodeSyncClient(sender: YieldRecordingSender(responses: [ok(unlisted)])).supportsMailDeltasWait()
        XCTAssertEqual(unsupported, false)
        let older = try await NodeSyncClient(sender: YieldRecordingSender(responses: [missing])).supportsMailDeltasWait()
        XCTAssertEqual(older, false, "a Node without the capability route has no long-poll")
        do {
            _ = try await NodeSyncClient(sender: YieldRecordingSender(responses: [unavailable, unavailable])).supportsMailDeltasWait()
            XCTFail("an unanswered probe decided support")
        } catch {
            XCTAssertEqual(error as? NodeSyncClientError, .problem(.unavailable))
        }
    }

    func testOnlyAYieldingSenderCanLongPoll() {
        XCTAssertTrue(NodeSyncClient(sender: YieldRecordingSender(responses: [])).canLongPollMailDeltas)
        XCTAssertFalse(NodeSyncClient(sender: RecordingNodeSessionSender(responses: [])).canLongPollMailDeltas)
    }

    func testLongPollRequestCarriesATimeoutAboveItsWait() throws {
        let body = try NodeSyncMailModeCodec.encodeMailDeltaRequest(NodeSyncDeltaRequest(after: "c1", limit: 1), waitMilliseconds: 25_000)
        XCTAssertEqual(NodeTLSClient.longPollTimeout(method: "POST", path: "/v1/mail/deltas", body: body), 35)
        let short = try NodeSyncMailModeCodec.encodeMailDeltaRequest(NodeSyncDeltaRequest(after: "c1", limit: 1), waitMilliseconds: 1_500)
        XCTAssertEqual(NodeTLSClient.longPollTimeout(method: "POST", path: "/v1/mail/deltas", body: short), 11.5)
        let plain = try NodeSyncCodec.encodeDeltaRequest(NodeSyncDeltaRequest(after: "c1", limit: 1))
        XCTAssertNil(NodeTLSClient.longPollTimeout(method: "POST", path: "/v1/mail/deltas", body: plain))
        XCTAssertNil(NodeTLSClient.longPollTimeout(method: "POST", path: "/v1/deltas", body: body))
        XCTAssertNil(NodeTLSClient.longPollTimeout(method: "GET", path: "/v1/mail/deltas", body: body))
        XCTAssertGreaterThanOrEqual(URLSessionNodeHTTPTransport.longPollResourceTimeout, 35)
    }

    func testTheWireRequestOfALongPollUsesTheLongerTimeout() async throws {
        let seen = TimeoutRecorder()
        let client = NodeTLSClient(transport: TimeoutRecordingTransport(recorder: seen))
        let endpoint = try NodeEndpointURL("https://node.example.ts.net:443")
        let body = try NodeSyncMailModeCodec.encodeMailDeltaRequest(NodeSyncDeltaRequest(after: "c1", limit: 1), waitMilliseconds: 25_000)
        _ = try await client.send(NodeHTTPRequest(endpoint: endpoint, method: "POST", path: "/v1/mail/deltas", body: body))
        let plain = try NodeSyncCodec.encodeDeltaRequest(NodeSyncDeltaRequest(after: "c1", limit: 1))
        _ = try await client.send(NodeHTTPRequest(endpoint: endpoint, method: "POST", path: "/v1/mail/deltas", body: plain))
        XCTAssertEqual(seen.values.first, 35)
        XCTAssertTrue(URLSessionNodeHTTPTransport.usesLongPollSession(seen.requests[0]))
        XCTAssertFalse(URLSessionNodeHTTPTransport.usesLongPollSession(seen.requests[1]))
    }

    private func ok(_ body: Data) -> NodeHTTPResponse {
        NodeHTTPResponse(statusCode: 200, url: url, headers: [:], body: body)
    }

    private func emptyPage(cursor: String) throws -> Data {
        try NodeSyncMailModeCodec.encodeMailDeltaPage(NodeSyncMailDeltaPage(changes: [], nextCursor: cursor, revision: "1", waitingAccounts: []))
    }
}

/// Answers scripted responses and records whether each request went through the yielding path.
private final class YieldRecordingSender: NodeSessionYieldingRequestSending, @unchecked Sendable {
    struct Request { let path: String; let body: Data; let yielding: Bool }
    private let lock = NSLock()
    private var responses: [NodeHTTPResponse]
    private var recorded: [Request] = []
    init(responses: [NodeHTTPResponse]) { self.responses = responses }
    var requests: [Request] { lock.withLock { recorded } }

    func send(method: String, path: String, body: Data, maximumResponseBytes: Int) async throws -> NodeHTTPResponse {
        try next(Request(path: path, body: body, yielding: false))
    }

    func sendYielding(method: String, path: String, body: Data, maximumResponseBytes: Int,
                      cancellation: NodeHTTPTransportRequestCancellation) async throws -> NodeHTTPResponse {
        try next(Request(path: path, body: body, yielding: true))
    }

    private func next(_ request: Request) throws -> NodeHTTPResponse {
        try lock.withLock {
            recorded.append(request)
            guard !responses.isEmpty else { throw NodeSyncClientError.transport }
            return responses.removeFirst()
        }
    }
}

private final class TimeoutRecorder: @unchecked Sendable {
    private let lock = NSLock()
    private var stored: [URLRequest] = []
    func record(_ request: URLRequest) { lock.withLock { stored.append(request) } }
    var requests: [URLRequest] { lock.withLock { stored } }
    var values: [TimeInterval] { requests.map(\.timeoutInterval) }
}

private struct TimeoutRecordingTransport: NodeHTTPTransport {
    let recorder: TimeoutRecorder
    func send(_ request: URLRequest, maximumResponseBytes: Int) async throws -> NodeHTTPResponse {
        recorder.record(request)
        return NodeHTTPResponse(statusCode: 200, url: request.url!, headers: [:], body: Data())
    }
}

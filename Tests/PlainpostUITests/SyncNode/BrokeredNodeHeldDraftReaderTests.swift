import Foundation
@testable import PlainpostAccountProtocol
import PlainpostCore
@testable import PlainpostNodeMailMode
@testable import PlainpostNodeTransport
@testable import PlainpostServiceIPC
@testable import PlainpostUI
import XCTest

final class BrokeredNodeHeldDraftReaderTests: XCTestCase {
    private let account = AccountID("node-account")
    private let logical = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"

    private func source(_ mode: NodeBackedMode) -> AccountMailSource {
        let source = AccountMailSource.direct(account).nodeBacked(nodeID: "30000000-0000-4000-8000-000000000003", logicalMailboxID: logical, providerIdentity: "ada@example.com")
        return mode == .node ? source : source.withMode(.fallback)
    }

    private func heldBody(draftID: String = "drf_a", markdown: String? = "**Hi**") throws -> Data {
        let held = try NodeSyncHeldDraft(
            draftID: draftID, revision: "6", rfc5322: Data("Message-ID: <drf_a@plainpost.local>\r\n\r\nHi".utf8),
            bcc: ["hidden@x.test"], bodyMarkdown: markdown
        )
        return try NodeSyncPlatformCodec.encodeHeldDraft(held)
    }

    func testANodeBackedAccountReadsTheHeldDraftThroughTheBroker() async throws {
        let sender = HeldDraftSender(statusCode: 200, body: try heldBody())
        let node = source(.node)
        let reader = BrokeredNodeHeldDraftReader(sources: { [node] }, sender: sender)

        let held = try await reader.heldDraft(DraftID("drf_a"), accountID: account)

        XCTAssertEqual(held.draftID, DraftID("drf_a"))
        XCTAssertEqual(held.revision, "6")
        XCTAssertEqual(held.rfc5322, Data("Message-ID: <drf_a@plainpost.local>\r\n\r\nHi".utf8))
        XCTAssertEqual(held.bcc, ["hidden@x.test"])
        XCTAssertEqual(held.bodyMarkdown, "**Hi**")
        let requests = await sender.requests
        XCTAssertEqual(requests.map(\.path), ["/v1/held-drafts/read"])
        XCTAssertEqual(requests.map(\.method), ["POST"])
        let request = try NodeSyncPlatformCodec.decodeHeldDraftReadRequest(requests[0].body)
        XCTAssertEqual(request.draftID, "drf_a")
        XCTAssertEqual(request.logicalMailboxID, try NodeSyncCodec.decodeLogicalMailboxID(logical))
    }

    func testADraftWithoutASourceComesBackWithNoMarkdown() async throws {
        let node = source(.node)
        let reader = BrokeredNodeHeldDraftReader(sources: { [node] }, sender: HeldDraftSender(statusCode: 200, body: try heldBody(markdown: nil)))
        let held = try await reader.heldDraft(DraftID("drf_a"), accountID: account)
        XCTAssertNil(held.bodyMarkdown)
    }

    func testADraftTheNodeNoLongerHoldsIsRejected() async throws {
        let sender = HeldDraftSender(statusCode: 404, body: try NodeSyncCodec.encodeProblem(NodeSyncProblemResult(category: .conflict)))
        let node = source(.node)
        let reader = BrokeredNodeHeldDraftReader(sources: { [node] }, sender: sender)
        do { _ = try await reader.heldDraft(DraftID("drf_a"), accountID: account); XCTFail("a released draft was returned") } catch let error as NodeSchedulingError {
            XCTAssertEqual(error, .rejected)
        }
    }

    func testAnAnswerForAnotherDraftIsRefused() async throws {
        let node = source(.node)
        let reader = BrokeredNodeHeldDraftReader(sources: { [node] }, sender: HeldDraftSender(statusCode: 200, body: try heldBody(draftID: "drf_b")))
        do { _ = try await reader.heldDraft(DraftID("drf_a"), accountID: account); XCTFail("another draft was returned") } catch let error as NodeSchedulingError {
            XCTAssertEqual(error, .invalid)
        }
    }

    func testAnUnreachableNodeIsReportedAsUnreachable() async throws {
        let node = source(.node)
        let reader = BrokeredNodeHeldDraftReader(sources: { [node] }, sender: HeldDraftSender(statusCode: 503, body: Data()))
        do { _ = try await reader.heldDraft(DraftID("drf_a"), accountID: account); XCTFail() } catch let error as NodeSchedulingError {
            XCTAssertEqual(error, .nodeUnreachable)
        }
    }

    func testCancellationIsNotReportedAsAnUnreachableNode() async throws {
        let node = source(.node)
        let reader = BrokeredNodeHeldDraftReader(sources: { [node] }, sender: CancellingSender())
        do { _ = try await reader.heldDraft(DraftID("drf_a"), accountID: account); XCTFail() } catch is CancellationError {
        } catch { XCTFail("cancellation became \(error)") }
    }

    func testAnAnswerThatIsNotAHeldDraftIsNotCalledUnreachable() async throws {
        let node = source(.node)
        let reader = BrokeredNodeHeldDraftReader(sources: { [node] }, sender: HeldDraftSender(statusCode: 200, body: Data("{}".utf8)))
        do { _ = try await reader.heldDraft(DraftID("drf_a"), accountID: account); XCTFail() } catch let error as NodeSchedulingError {
            XCTAssertEqual(error, .invalid)
        }
    }

    func testFallbackIsRefusedAndNothingIsSent() async throws {
        let sender = HeldDraftSender(statusCode: 200, body: try heldBody())
        let fallback = source(.fallback)
        let reader = BrokeredNodeHeldDraftReader(sources: { [fallback] }, sender: sender)
        do { _ = try await reader.heldDraft(DraftID("drf_a"), accountID: account); XCTFail() } catch let error as NodeSchedulingError {
            XCTAssertEqual(error, .nodeUnreachable)
        }
        let requests = await sender.requests
        XCTAssertTrue(requests.isEmpty)
    }

    func testDirectAndUnknownAccountsAreNotNodeBacked() async throws {
        let sender = HeldDraftSender(statusCode: 200, body: try heldBody())
        let reader = BrokeredNodeHeldDraftReader(sources: { [.direct(AccountID("d"))] }, sender: sender)
        for id in ["d", "missing"] {
            do { _ = try await reader.heldDraft(DraftID("drf_a"), accountID: AccountID(id)); XCTFail() } catch let error as NodeSchedulingError {
                XCTAssertEqual(error, .notNodeBacked)
            }
        }
        let requests = await sender.requests
        XCTAssertTrue(requests.isEmpty)
    }
}

private actor HeldDraftSender: NodeSessionRequestSending {
    struct Request { let method: String; let path: String; let body: Data }
    private(set) var requests: [Request] = []
    let statusCode: Int
    let body: Data
    init(statusCode: Int, body: Data) { self.statusCode = statusCode; self.body = body }
    func send(method: String, path: String, body requestBody: Data, maximumResponseBytes: Int) async throws -> NodeHTTPResponse {
        requests.append(Request(method: method, path: path, body: requestBody))
        return NodeHTTPResponse(statusCode: statusCode, url: URL(string: "plainpost-service-broker:/")!, headers: [:], body: body)
    }
}

private struct CancellingSender: NodeSessionRequestSending {
    func send(method: String, path: String, body: Data, maximumResponseBytes: Int) async throws -> NodeHTTPResponse {
        throw CancellationError()
    }
}

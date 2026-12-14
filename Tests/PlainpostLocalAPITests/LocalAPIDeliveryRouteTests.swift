import Foundation
import XCTest
@testable import PlainpostLocalAPI
@testable import PlainpostLocalServer
import PlainpostCore

/// The browser extension's `reply.send` route: it hands the reply to its delivery service (the Mac
/// app's is the service's, whose core sends it, P4-g) and answers that service's receipt. The
/// delivery itself (RequestSend + DeliverApprovedSend, or the Node handoff) is tested on the core:
/// MacServiceWriteBoundaryTests and ServiceMailActionRoutingTests.
final class LocalAPIDeliveryRouteTests: XCTestCase {
    func testReplySendRoutePassesTheReplyToItsServiceAndAnswersItsReceipt() async throws {
        let delivery = RecordingReplyDelivery(answer: .init(requestID: "srq_1", jobID: "browser-send:k", state: .sent))
        let route = ReplySendRoute(deliveryService: delivery)
        let request = #"{"apiVersion":1,"requestID":"r1","method":"reply.send","parameters":{"draftID":"drf_browser_1","expectedHash":"h","idempotencyKey":"k"}}"#
        let data = try await route.handle(requestData: Data(request.utf8), requestID: "r1")
        let text = String(decoding: data, as: UTF8.self)
        XCTAssertTrue(text.contains("srq_1"), text)
        XCTAssertTrue(text.contains("\"sent\""), text)
        let calls = await delivery.calls
        XCTAssertEqual(calls.count, 1)
        XCTAssertEqual(calls.first?.draftID, "drf_browser_1")
        XCTAssertEqual(calls.first?.expectedHash, "h")
        XCTAssertEqual(calls.first?.idempotencyKey, "k")
    }

    func testCompletedDeliveryStatesMapTheRequestStatus() {
        XCTAssertEqual(LocalAPIDeliveryState.completedDelivery(requestStatus: .sent), .sent)
        XCTAssertEqual(LocalAPIDeliveryState.completedDelivery(requestStatus: .deliveryUncertain), .deliveryUncertain)
        XCTAssertEqual(LocalAPIDeliveryState.completedDelivery(requestStatus: .sending), .waitingForNode)
        XCTAssertEqual(LocalAPIDeliveryState.completedDelivery(requestStatus: .failed), .failed)
    }

    /// Issue #3 M5: a finished job whose request didn't read again isn't reported sent, and is never resent. A Sync
    /// Node account's may still wait for the Node, so it answers waiting (the service reads the request again); a
    /// Direct account's, or one whose account didn't read, may have been sent, which the extension shows as such.
    func testACompletedJobWhoseRequestDidntReadIsNotReportedSent() {
        XCTAssertEqual(LocalAPIDeliveryState.completedDeliveryUnread(nodeBacked: true), .waitingForNode)
        XCTAssertEqual(LocalAPIDeliveryState.completedDeliveryUnread(nodeBacked: false), .deliveryUncertain)
    }
}

private actor RecordingReplyDelivery: BrowserReplyDelivering {
    struct Call: Equatable { let draftID: String; let expectedHash: String; let idempotencyKey: String }
    private(set) var calls: [Call] = []
    let answer: LocalAPIDeliveryResult

    init(answer: LocalAPIDeliveryResult) { self.answer = answer }

    func send(draftID: String, expectedHash: String, idempotencyKey: String) async throws -> LocalAPIDeliveryResult {
        calls.append(Call(draftID: draftID, expectedHash: expectedHash, idempotencyKey: idempotencyKey))
        return answer
    }
}

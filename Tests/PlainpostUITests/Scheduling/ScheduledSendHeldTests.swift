import Foundation
import XCTest
import PlainpostCore
import PlainpostNodeTransport
@testable import PlainpostUI

/// A send a pause held: the Node fails it with its own text, and the apps must say it never left.
@MainActor
final class ScheduledSendHeldTests: XCTestCase {
    private static let reason = "Plainpost Sync was paused."

    private func job(lastError: String?) -> ScheduledMailJob {
        ScheduledMailJob(jobID: "1", dueAt: Date(timeIntervalSince1970: 1_800_000_000),
                         content: .send(ScheduledSendPayload(draftID: "drf_a", to: ["a@x.test"], subject: "S")),
                         state: "failed", lateBySeconds: nil, lastError: lastError)
    }

    func testHeldSendIsNotSent() {
        XCTAssertTrue(ScheduledSendService.notSentReasons.contains(Self.reason))
        XCTAssertEqual(ScheduledMailModel.sendOutcomes([job(lastError: Self.reason)])[DraftID("drf_a")]?.problem, .notSent(reason: Self.reason))
    }

    func testHeldSendShowsTheSpecText() throws {
        let problem = try XCTUnwrap(ScheduledMailModel.sendOutcomes([job(lastError: Self.reason)])[DraftID("drf_a")]?.problem)
        XCTAssertEqual("\(problem.title): \(problem.detail)", "Not sent: Plainpost Sync was paused.")
    }

    /// Send Now sends this device's copy. Only a pause's held send is known to still be that
    /// copy: "changed on another device" says it isn't, and the others fail again as they are.
    func testOnlyAPauseOffersSendNow() {
        for reason in ScheduledSendService.notSentReasons.subtracting([Self.reason]) {
            XCTAssertFalse(DraftSendProblem.notSent(reason: reason).offersSendNow, reason)
        }
        XCTAssertFalse(DraftSendProblem.notSent(reason: nil).offersSendNow, "the app's own failed send opens to be fixed")
    }

    func testHeldSendOffersSendNowEditDelete() {
        // Edit is the row's tap and Delete its own action, on any draft; Send Now is what a
        // held send adds, and a send that may have gone out never gets it.
        XCTAssertTrue(DraftSendProblem.notSent(reason: Self.reason).offersSendNow)
        XCTAssertFalse(DraftSendProblem.mayHaveBeenSent.offersSendNow)
    }

    /// The same text the Node writes, pinned on both sides by the shared vector.
    func testHeldSendReasonMatchesFixture() throws {
        var root = URL(fileURLWithPath: #filePath)
        for _ in 0..<4 { root.deleteLastPathComponent() }
        let text = try String(contentsOf: root.appendingPathComponent("Protocol/node-sync-v1/fixtures/platform-v1.json"), encoding: .utf8)
        XCTAssertTrue(text.contains(#"\"lastError\":\"\#(Self.reason)\""#))
    }
}

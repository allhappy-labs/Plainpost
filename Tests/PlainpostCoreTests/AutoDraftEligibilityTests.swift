import Foundation
import PlainpostCore
import XCTest

/// Which messages get an Auto Draft: every fact must hold.
final class AutoDraftEligibilityTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_800_000_000)

    private func facts(_ change: (inout AutoDraftFacts) -> Void = { _ in }) -> AutoDraftFacts {
        var facts = AutoDraftFacts(
            inbox: true, newestInThread: true, fromSelf: false, splitIsImportant: true, requiresAction: true,
            hasListUnsubscribe: false, receivedAt: now.addingTimeInterval(-3_600),
            hasUserReplyDraft: false, dismissed: false, muted: false
        )
        change(&facts)
        return facts
    }

    func testEveryFactRequired() {
        XCTAssertTrue(AutoDraftEligibility.isEligible(facts(), now: now))
    }

    func testNotInInbox() { XCTAssertFalse(AutoDraftEligibility.isEligible(facts { $0.inbox = false }, now: now)) }
    func testNotNewest() { XCTAssertFalse(AutoDraftEligibility.isEligible(facts { $0.newestInThread = false }, now: now)) }
    func testFromSelf() { XCTAssertFalse(AutoDraftEligibility.isEligible(facts { $0.fromSelf = true }, now: now)) }
    func testNotImportant() { XCTAssertFalse(AutoDraftEligibility.isEligible(facts { $0.splitIsImportant = false }, now: now)) }
    func testNoActionNeeded() { XCTAssertFalse(AutoDraftEligibility.isEligible(facts { $0.requiresAction = false }, now: now)) }
    func testListMail() { XCTAssertFalse(AutoDraftEligibility.isEligible(facts { $0.hasListUnsubscribe = true }, now: now)) }
    func testUserDraft() { XCTAssertFalse(AutoDraftEligibility.isEligible(facts { $0.hasUserReplyDraft = true }, now: now)) }
    func testDismissed() { XCTAssertFalse(AutoDraftEligibility.isEligible(facts { $0.dismissed = true }, now: now)) }
    func testMuted() { XCTAssertFalse(AutoDraftEligibility.isEligible(facts { $0.muted = true }, now: now)) }

    func testFortyEightHourWindow() {
        let edge = now.addingTimeInterval(-AutoDraftEligibility.window)
        XCTAssertTrue(AutoDraftEligibility.isEligible(facts { $0.receivedAt = edge }, now: now))
        XCTAssertFalse(AutoDraftEligibility.isEligible(facts { $0.receivedAt = edge.addingTimeInterval(-1) }, now: now))
    }

    func testReplyDecodesFromAndEncodesToItsFields() throws {
        let reply = AutoDraftReply(label: "Yes", body: "Works for me.")
        let data = try JSONEncoder().encode(reply)
        XCTAssertEqual(try JSONDecoder().decode(AutoDraftReply.self, from: data), reply)
    }
}

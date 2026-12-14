import PlainpostCoreBridge
import PlainpostTestSupport
@testable import PlainpostCore
import XCTest

/// Rules degrade when the mail core is missing or fails (`MailRuleEvaluation.degrading`): every
/// message gets "no rule matched", nothing throws, and `availability` says rules are paused.
final class MailRuleAvailabilityTests: XCTestCase {
    private let rule = MailRule(
        id: "mute", name: "Mute", isEnabled: true, scope: .allAccounts,
        conditions: [MailRuleCondition(field: .from, operator: .emailIs, value: "quiet@x.test")],
        actions: [.suppressNotification, .skipInbox], labelIDs: [],
        createdAt: Date(timeIntervalSince1970: 1_800_000_000), updatedAt: Date(timeIntervalSince1970: 1_800_000_000)
    )

    private var candidates: [MailRuleCandidateMessage] {
        [MailRuleCandidateMessage(
            message: MessageSummary(
                id: MessageID("m1"), threadID: ThreadID("t1"), from: EmailAddress("quiet@x.test"), subject: "Hi",
                preview: "", smartCategory: .personal, labels: [], isSeen: false, mailboxPath: "INBOX",
                isDeleted: false, body: ""
            ),
            accountID: AccountID("a")
        )]
    }

    override func tearDown() {
        PlainpostCoreRuntime.startForTesting()
        super.tearDown()
    }

    func testNoCoreAnswersNoMatchAndPausesRules() throws {
        MailRuleEvaluation.resetForTesting()
        XCTAssertEqual(try MailRuleEvaluation.installed.evaluate([rule], against: candidates), [.none])
        guard case .coreDidNotStart = MailRuleEvaluation.availability else {
            return XCTFail("availability = \(MailRuleEvaluation.availability)")
        }
    }

    func testAFailingCoreAnswersNoMatchUntilItAnswersAgain() throws {
        PlainpostCoreRuntime.startForTesting()
        XCTAssertEqual(MailRuleEvaluation.availability, .available)
        let changes = expectation(forNotification: MailRuleEvaluation.availabilityDidChange, object: nil)
        changes.assertForOverFulfill = false
        XCTAssertEqual(try MailRuleEvaluation.degrading(FailingRuleEvaluator()).evaluate([rule], against: candidates), [.none])
        guard case .evaluationFailed = MailRuleEvaluation.availability else {
            return XCTFail("availability = \(MailRuleEvaluation.availability)")
        }
        wait(for: [changes], timeout: 1)
        let outcomes = try MailRuleEvaluation.installed.evaluate([rule], against: candidates)
        XCTAssertEqual(outcomes.first?.actions, [.suppressNotification, .skipInbox], "the core matches the mute")
        XCTAssertEqual(MailRuleEvaluation.availability, .available)
    }

    func testACoreThatDidNotStartStaysPausedThroughLaterFailures() throws {
        MailRuleEvaluation.resetForTesting()
        MailRuleEvaluation.markCoreDidNotStart("pp_core_open -3")
        _ = try MailRuleEvaluation.degrading(FailingRuleEvaluator()).evaluate([rule], against: candidates)
        XCTAssertEqual(MailRuleEvaluation.availability, .coreDidNotStart("pp_core_open -3"))
    }

    func testNoRulesIsNotAFailure() throws {
        MailRuleEvaluation.resetForTesting(installing: FailingRuleEvaluator())
        XCTAssertEqual(try MailRuleEvaluation.installed.evaluate([], against: candidates), [.none])
        XCTAssertEqual(MailRuleEvaluation.availability, .available)
    }
}

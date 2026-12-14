import Foundation
import PlainpostCoreBridge
import PlainpostTestSupport
import XCTest
@testable import PlainpostCore
@testable import PlainpostUI
import PlainpostCoreTestSupport

/// Settings › Rules & Labels' status line, the same on the Mac and the iPhone: nothing while rules
/// run, one plain line while the mail core is missing or failing.
@MainActor
final class MailRulesStatusTests: XCTestCase {
    override func tearDown() async throws {
        PlainpostCoreRuntime.startForTesting()
        try await super.tearDown()
    }

    func testTheLineForEachAvailability() {
        XCTAssertNil(MailRulesStatus.line(for: .available))
        XCTAssertEqual(
            MailRulesStatus.line(for: .coreDidNotStart("pp_core_open -3"))?.message,
            "Rules are paused because Plainpost's mail core couldn't start. Restart Plainpost; if this keeps happening, send diagnostics."
        )
        XCTAssertEqual(MailRulesStatus.line(for: .evaluationFailed("x"))?.message, MailRulesStatus.evaluationFailedMessage)
    }

    func testTheModelFollowsTheCore() async throws {
        PlainpostCoreRuntime.startForTesting()
        let model = MailRulesStatusModel()
        XCTAssertNil(model.status, "rules run")

        // The core didn't start: as at an app launch whose core open failed.
        MailRuleEvaluation.resetForTesting()
        MailRuleEvaluation.markCoreDidNotStart("pp_core_open -3")
        try await waitUntil { model.status?.message == MailRulesStatus.coreDidNotStartMessage }

        PlainpostCoreRuntime.startForTesting()
        try await waitUntil { model.status == nil }

        // A failing evaluation pauses rules too, and the next good one clears it.
        let rule = TestMailRules.mute(.sender(address: "quiet@x.test"), now: Date())
        let candidate = MailRuleCandidateMessage(
            message: MessageSummary(
                id: MessageID("m1"), threadID: ThreadID("t1"), from: EmailAddress("quiet@x.test"), subject: "Hi",
                preview: "", smartCategory: .personal, labels: [], isSeen: false, mailboxPath: "INBOX",
                isDeleted: false, body: ""
            ),
            accountID: AccountID("a")
        )
        XCTAssertEqual(try MailRuleEvaluation.degrading(FailingRuleEvaluator()).evaluate([rule], against: [candidate]), [.none])
        try await waitUntil { model.status?.message == MailRulesStatus.evaluationFailedMessage }
        XCTAssertEqual(try MailRuleEvaluation.installed.actions(for: candidate.message, accountID: candidate.accountID, rules: [rule]),
                       TestMailRules.muteActions)
        try await waitUntil { model.status == nil }
    }

    private func waitUntil(_ condition: () -> Bool) async throws {
        for _ in 0..<200 {
            if condition() { return }
            try await Task.sleep(for: .milliseconds(10))
        }
        XCTFail("the status line didn't change")
    }
}

import Foundation
import XCTest
@testable import PlainpostCore

/// The thread condition Mute saves: a message is in the muted
/// conversation when its Message-ID, In-Reply-To or any References entry is the root's.
final class MailRulesThreadTests: XCTestCase {
    private let accountID = AccountID("acc-work")

    func testRootMessageIDMatchesItself() throws {
        XCTAssertTrue(matches(try muteRule(), message(rfcMessageID: "<root@x.com>")))
    }

    func testReplyCarryingRootInReferencesMatches() throws {
        let reply = message(
            from: "new@y.com", rfcMessageID: "<r2@y.com>", inReplyTo: "<r1@z.com>",
            references: ["<root@x.com>", "<r1@z.com>"]
        )
        XCTAssertTrue(matches(try muteRule(), reply))
    }

    /// The muted root's ID is in In-Reply-To, and the reply dropped References.
    func testReplyWithOnlyInReplyToStillMatches() throws {
        let reply = message(from: "new@y.com", rfcMessageID: "<r1@z.com>", inReplyTo: "<root@x.com>")
        XCTAssertTrue(matches(try muteRule(), reply))
        XCTAssertEqual(
            try CoreRules.evaluator.actions(for: reply, accountID: accountID, rules: [try muteRule()]),
            [.skipInbox, .suppressNotification]
        )
    }

    func testOtherThreadDoesNotMatch() throws {
        let rule = try muteRule()
        XCTAssertFalse(matches(rule, message()))
        XCTAssertFalse(matches(rule, message(
            rfcMessageID: "<other@x.com>", inReplyTo: "<o1@x.com>",
            references: ["<o1@x.com>", "<root@x.com.evil>", "<xroot@x.com>"]
        )))
    }

    func testBracketsAndCaseAreIgnored() throws {
        let rule = try muteRule(value: " <Root@X.COM> ")
        XCTAssertEqual(rule.conditions.first?.value, "root@x.com")
        XCTAssertTrue(matches(rule, message(rfcMessageID: "ROOT@x.com")))
        XCTAssertTrue(matches(rule, message(inReplyTo: " <root@X.com> ")))
        XCTAssertTrue(matches(rule, message(references: ["<a@b>", "<ROOT@X.COM>"])))
    }

    func testThreadConditionRejectsOtherOperators() {
        for op in MailRuleConditionOperator.allCases where op != .threadIs {
            XCTAssertThrowsError(try muteRule(operator: op), "\(op)") { error in
                XCTAssertEqual(error as? MailRuleValidationError, .invalidConditionOperator)
            }
        }
        for field in MailRuleConditionField.allCases where field != .thread {
            XCTAssertThrowsError(try MailRule.validated(
                name: "r", scope: .allAccounts,
                conditions: [.init(field: field, operator: .threadIs, value: "a@x.com")],
                actions: [.skipInbox]
            ), "\(field)")
        }
        for value in ["", " ", "<>", " < > "] {
            XCTAssertThrowsError(try muteRule(value: value), "value \(value)") { error in
                XCTAssertEqual(error as? MailRuleValidationError, .emptyConditionValue)
            }
        }
    }

    func testThreadRuleRoundTripsOnTheWire() throws {
        let rule = try muteRule()
        let encoded = String(decoding: try MailRuleRecordV1.encode(rule), as: UTF8.self)
        XCTAssertTrue(encoded.contains(#""field":"thread","id":"c1","operator":"threadIs","value":"root@x.com""#), encoded)
        XCTAssertEqual(try MailRuleRecordV1.decode(Data(encoded.utf8)), rule)
    }

    private func muteRule(
        operator op: MailRuleConditionOperator = .threadIs,
        value: String = "root@x.com"
    ) throws -> MailRule {
        try MailRule.validated(
            id: "mute",
            name: "Muted: Plans",
            scope: .account(accountID),
            conditions: [.init(id: "c1", field: .thread, operator: op, value: value)],
            actions: [.skipInbox, .suppressNotification],
            createdAt: Date(timeIntervalSince1970: 1_792_152_000),
            updatedAt: Date(timeIntervalSince1970: 1_792_152_000)
        )
    }

    private func matches(_ rule: MailRule, _ message: MessageSummary) -> Bool {
        (try? CoreRules.evaluator.matches(message: message, accountID: accountID, rule: rule)) ?? false
    }

    private func message(
        from: String = "a@x.com",
        rfcMessageID: String? = nil,
        inReplyTo: String? = nil,
        references: [String] = []
    ) -> MessageSummary {
        MessageSummary(
            id: MessageID("msg-thread"),
            threadID: nil,
            from: EmailAddress(from),
            subject: "Re: Plans",
            preview: "",
            smartCategory: .notification,
            labels: [],
            isSeen: false,
            mailboxPath: "INBOX",
            isDeleted: false,
            body: "",
            rfcMessageID: rfcMessageID,
            inReplyTo: inReplyTo,
            references: references
        )
    }
}

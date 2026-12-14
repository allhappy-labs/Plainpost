import Foundation
import PlainpostCore
import PlainpostCoreBridge
import XCTest

/// The mail-rules-v1 evaluation vectors (`Protocol/mail-rules-v1/fixtures/rules-v1.json`, the grandfathered
/// shape) through the evaluator the apps install: Swift's `MailRule`s, read by `MailRuleRecordV1.decode`, sent
/// over the C ABI as `EvaluateRules` and evaluated by the Go core's `core/policy/rules`. The Go reader is
/// `Services/PlainpostGo/core/policy/rules/conformance_test.go`; the record and stable-ID vectors stay in
/// `PlainpostCoreTests.MailRuleConformanceTests`.
final class MailRuleBridgeVectorTests: XCTestCase {
    private struct Vectors: Decodable {
        struct Message: Decodable {
            let from: String; let to: [String]; let cc: [String]; let subject: String
            let rfcMessageID: String?; let inReplyTo: String?; let references: [String]?
        }
        struct Expect: Decodable { let actions: [String]; let matchedRuleIDs: [String] }
        struct Evaluation: Decodable {
            let name: String; let accountID: String; let message: Message; let rules: [RawJSON]; let expect: Expect
        }
        let kind: String
        let evaluations: [Evaluation]
    }

    /// A JSON value kept as its bytes, so each record decodes through the real decoder.
    private struct RawJSON: Decodable {
        let data: Data
        init(from decoder: Decoder) throws {
            data = try JSONSerialization.data(
                withJSONObject: try decoder.singleValueContainer().decode(AnyJSON.self).value, options: [.fragmentsAllowed]
            )
        }
    }

    private struct AnyJSON: Decodable {
        let value: Any
        init(from decoder: Decoder) throws {
            let container = try decoder.singleValueContainer()
            if container.decodeNil() { value = NSNull() }
            else if let bool = try? container.decode(Bool.self) { value = bool }
            else if let number = try? container.decode(Double.self) { value = number }
            else if let string = try? container.decode(String.self) { value = string }
            else if let array = try? container.decode([AnyJSON].self) { value = array.map(\.value) }
            else { value = try container.decode([String: AnyJSON].self).mapValues(\.value) }
        }
    }

    override func setUp() {
        PlainpostCoreRuntime.startForTesting()
    }

    func testEvaluationVectorsThroughTheCore() throws {
        let url = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Protocol/mail-rules-v1/fixtures/rules-v1.json")
        let vectors = try JSONDecoder().decode(Vectors.self, from: Data(contentsOf: url))
        XCTAssertEqual(vectors.kind, "mail-rules-v1.vectors")
        XCTAssertGreaterThan(vectors.evaluations.count, 10)
        // The core's evaluator itself, not the degrading wrapper: a failing core must fail here,
        // not answer "no rule matched".
        let evaluator = try XCTUnwrap(MailRuleEvaluation.undegraded as? PlainpostCoreMailRuleEvaluator)
        // One EvaluateRules call per vector, and the same vectors again as one batch per rule set.
        for vector in vectors.evaluations {
            let rules = try vector.rules.map { try MailRuleRecordV1.decode($0.data) }
            let message = Self.message(vector.message)
            let account = AccountID(vector.accountID)
            let outcome = try evaluator.outcome(for: message, accountID: account, rules: rules)
            XCTAssertEqual(outcome.actions.map(\.rawValue).sorted(), vector.expect.actions, vector.name)
            XCTAssertEqual(outcome.matchedRuleIDs, vector.expect.matchedRuleIDs, vector.name)
            XCTAssertEqual(
                try rules.filter { try evaluator.matches(message: message, accountID: account, rule: $0) }.map(\.id).sorted(),
                vector.expect.matchedRuleIDs, vector.name
            )
        }
    }

    func testABatchAnswersEveryMessageInOrder() throws {
        let rule = try MailRule.validated(
            id: "r", name: "Receipts", scope: .allAccounts,
            conditions: [.init(field: .from, operator: .domainIs, value: "shop.example")], actions: [.skipInbox]
        )
        // More than one EvaluateRules call's worth, so the batches are stitched back in order.
        let candidates = (0..<4500).map { index in
            MailRuleCandidateMessage(
                message: Self.message(.init(
                    from: index % 3 == 0 ? "r\(index)@shop.example" : "p\(index)@friends.example",
                    to: [], cc: [], subject: "\(index)", rfcMessageID: nil, inReplyTo: nil, references: nil
                ), id: "m\(index)"),
                accountID: AccountID("acc")
            )
        }
        let outcomes = try XCTUnwrap(MailRuleEvaluation.undegraded).evaluate([rule], against: candidates)
        XCTAssertEqual(outcomes.count, candidates.count)
        for (index, outcome) in outcomes.enumerated() {
            XCTAssertEqual(outcome.actions, index % 3 == 0 ? [.skipInbox] : [], "message \(index)")
        }
    }

    func testNoRulesNeedNoCall() throws {
        let candidate = MailRuleCandidateMessage(
            message: Self.message(.init(from: "a@b.c", to: [], cc: [], subject: "", rfcMessageID: nil, inReplyTo: nil, references: nil)),
            accountID: AccountID("acc")
        )
        XCTAssertEqual(try XCTUnwrap(MailRuleEvaluation.undegraded).evaluate([], against: [candidate]), [.none])
    }

    private static func message(_ message: Vectors.Message, id: String = "vector") -> MessageSummary {
        MessageSummary(
            id: MessageID(id), threadID: nil, from: EmailAddress(message.from), subject: message.subject,
            preview: "", smartCategory: .notification, labels: [], isSeen: false, mailboxPath: "INBOX",
            isDeleted: false, body: "", rfcMessageID: message.rfcMessageID, inReplyTo: message.inReplyTo,
            references: message.references ?? [], to: message.to.map { EmailAddress($0) }, cc: message.cc.map { EmailAddress($0) }
        )
    }
}

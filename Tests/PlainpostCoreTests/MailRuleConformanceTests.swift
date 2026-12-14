import Foundation
import XCTest
@testable import PlainpostCore

final class MailRuleConformanceTests: XCTestCase {
    private struct Vectors: Decodable {
        struct StableID: Decodable { let email: String; let accountID: String }
        struct Record: Decodable { let name: String; let valid: Bool; let record: AnyJSON; let canonical: String? }
        struct Message: Decodable {
            let from: String; let to: [String]; let cc: [String]; let subject: String
            let rfcMessageID: String?; let inReplyTo: String?; let references: [String]?
        }
        struct Expect: Decodable { let actions: [String]; let matchedRuleIDs: [String] }
        struct Evaluation: Decodable { let name: String; let accountID: String; let message: Message; let rules: [AnyJSON]; let expect: Expect }
        let kind: String
        let schemaVersion: Int
        let stableAccountIDs: [StableID]
        let records: [Record]
        let evaluations: [Evaluation]
    }

    /// Any JSON value, kept as its bytes so each record decodes through the real decoder.
    private struct AnyJSON: Decodable {
        let data: Data
        init(from decoder: Decoder) throws {
            let value = try decoder.singleValueContainer().decode(JSONValue.self)
            data = try JSONEncoder().encode(value)
        }
    }

    private enum JSONValue: Codable {
        case string(String), number(Double), bool(Bool), null, array([JSONValue]), object([String: JSONValue])
        init(from decoder: Decoder) throws {
            let c = try decoder.singleValueContainer()
            if c.decodeNil() { self = .null }
            else if let v = try? c.decode(Bool.self) { self = .bool(v) }
            else if let v = try? c.decode(Double.self) { self = .number(v) }
            else if let v = try? c.decode(String.self) { self = .string(v) }
            else if let v = try? c.decode([JSONValue].self) { self = .array(v) }
            else { self = .object(try c.decode([String: JSONValue].self)) }
        }
        func encode(to encoder: Encoder) throws {
            var c = encoder.singleValueContainer()
            switch self {
            case .string(let v): try c.encode(v)
            case .number(let v): try c.encode(v)
            case .bool(let v): try c.encode(v)
            case .null: try c.encodeNil()
            case .array(let v): try c.encode(v)
            case .object(let v): try c.encode(v)
            }
        }
    }

    private func load() throws -> Vectors {
        let url = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Protocol/mail-rules-v1/fixtures/rules-v1.json")
        return try JSONDecoder().decode(Vectors.self, from: Data(contentsOf: url))
    }

    func testStableAccountIDs() throws {
        let vectors = try load()
        XCTAssertEqual(vectors.kind, "mail-rules-v1.vectors")
        for vector in vectors.stableAccountIDs {
            XCTAssertEqual(AccountID.stableAccountIDv1(email: vector.email).rawValue, vector.accountID, vector.email)
        }
    }

    func testRecordsDecodeAndReencodeCanonically() throws {
        for vector in try load().records {
            if vector.valid {
                let rule = try MailRuleRecordV1.decode(vector.record.data)
                XCTAssertEqual(String(decoding: try MailRuleRecordV1.encode(rule), as: UTF8.self), vector.canonical, vector.name)
            } else {
                XCTAssertThrowsError(try MailRuleRecordV1.decode(vector.record.data), vector.name)
            }
        }
    }

    // The evaluation vectors run through the Go core: PlainpostCoreBridgeTests.MailRuleBridgeVectorTests.

    func testApplyRequestAndNodeStatusRecords() throws {
        let apply = try MailRuleApplyRecordV1.encode(
            runID: "run-1", ruleID: "rule-1", requestedAt: Date(timeIntervalSince1970: 1_792_152_000)
        )
        XCTAssertEqual(
            String(decoding: apply, as: UTF8.self),
            #"{"kind":"mail_rule_apply.v1","requestedAt":"2026-10-16T12:00:00Z","ruleID":"rule-1","runID":"run-1"}"#
        )

        let status = Data(#"""
        {"kind":"mail_rule_status.v1","ruleID":"rule-1","applied":3,"failed":1,"skipped":0,"lastError":"",
         "noJunkFolderAccountIDs":["acc_a"],"updatedAt":"2026-10-16T12:00:00Z","futureKey":true}
        """#.utf8)
        XCTAssertEqual(try MailRuleNodeStatusV1.decode(status).applied, 3)
        XCTAssertEqual(try MailRuleNodeStatusV1.decode(status).noJunkFolderAccountIDs, ["acc_a"])
        XCTAssertThrowsError(try MailRuleNodeStatusV1.decode(Data(#"{"kind":"other.v1"}"#.utf8)))
    }
}

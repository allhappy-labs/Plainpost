import Foundation
@testable import PlainpostAccountProtocol
import PlainpostMailClassifier
import XCTest

/// The vectors the Sync Node's Go copy of the filter runs too
/// (`Services/PlainpostGo/internal/node/notification/mailfilter`): both must decide alike, or
/// the Node drops a push the phone would have shown.
final class NotificationMailFilterConformanceTests: XCTestCase {
    private struct Vectors: Decodable {
        struct Canonical: Decodable { let input: String; let output: String }
        struct Reply: Decodable { let subject: String; let output: Bool }
        struct Classify: Decodable {
            let from: String, subject: String, preview: String
            let listUnsubscribe: Bool?, precedenceBulk: Bool?, autoSubmitted: Bool?
            let category: String
        }
        struct Alert: Decodable {
            let name: String, record: String?, account: String, from: String, subject: String
            let preview: String?, listUnsubscribe: Bool?
            let alert: Bool
        }
        let kind: String
        let canonical: [Canonical]
        let replyOrForward: [Reply]
        let classify: [Classify]
        let alert: [Alert]
    }

    private func load() throws -> (vectors: Vectors, records: [String: Data]) {
        let root = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        let data = try Data(contentsOf: root.appendingPathComponent("Protocol/node-notification-v1/fixtures/mail-filter-v1.json"))
        let vectors = try JSONDecoder().decode(Vectors.self, from: data)
        let object = try XCTUnwrap(try JSONSerialization.jsonObject(with: data) as? [String: Any])
        let records = try XCTUnwrap(object["records"] as? [String: Any])
        var payloads: [String: Data] = [:]
        for (name, value) in records {
            payloads[name] = try JSONSerialization.data(withJSONObject: value, options: [.fragmentsAllowed])
        }
        return (vectors, payloads)
    }

    func testVectorsKind() throws {
        XCTAssertEqual(try load().vectors.kind, "node-notification-v1.mail-filter-vectors")
    }

    func testCanonicalVectors() throws {
        for vector in try load().vectors.canonical {
            XCTAssertEqual(NotificationMailFilter.canonical(vector.input), vector.output, vector.input)
        }
    }

    func testReplyOrForwardVectors() throws {
        for vector in try load().vectors.replyOrForward {
            XCTAssertEqual(NotificationMailFilter.isReplyOrForward(vector.subject), vector.output, vector.subject)
        }
    }

    func testClassifyVectors() throws {
        for vector in try load().vectors.classify {
            let result = SmartCategoryClassifier().classify(CategoryInput(
                from: vector.from, subject: vector.subject,
                headers: SmartCategoryClassifier.headers(
                    listUnsubscribe: vector.listUnsubscribe == true ? "yes" : nil,
                    precedence: vector.precedenceBulk == true ? "bulk" : nil,
                    autoSubmitted: vector.autoSubmitted == true ? "auto-generated" : nil
                ),
                bodyPreview: vector.preview
            ))
            XCTAssertEqual(result.category.rawValue, vector.category, "\(vector.from) / \(vector.subject)")
        }
    }

    func testAlertVectors() throws {
        let (vectors, records) = try load()
        for vector in vectors.alert {
            let record = try vector.record.map { name in
                try JSONDecoder().decodeIfValid(NotificationMailFilterRecord.self, from: XCTUnwrap(records[name], name))
            } ?? nil
            let facts = NotificationMailFilter.Facts(
                accountAddress: vector.account, fromAddress: vector.from, subject: vector.subject,
                preview: vector.preview ?? "", listUnsubscribe: vector.listUnsubscribe ?? false
            )
            XCTAssertEqual(NotificationMailFilter.shouldAlert(facts, record: record), vector.alert, vector.name)
        }
    }
}

private extension JSONDecoder {
    /// Nil for a payload that doesn't decode: the phone treats it as no record.
    func decodeIfValid<T: Decodable>(_ type: T.Type, from data: Data) -> T? {
        try? decode(type, from: data)
    }
}

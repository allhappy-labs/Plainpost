import Foundation
import PlainpostAccountProtocol
@testable import PlainpostCore
import PlainpostTestSupport
import XCTest

/// Reads Protocol/smart-inbox-rules-v1, the deterministic (non-AI) triage, through the production types:
/// - category-v1.json: `SmartCategoryClassifier`, the local rules from sender and headers. Go reads it too
///   (TestVectorSmartInboxCategory, internal/node/notification/mailfilter: `mailfilter.Classify` is its twin).
/// split-validation-v1, split-assignment-v1 and notification-record-v1 are the core's since P5-T2a, mute-v1 and
/// block-v1 since P5-T2b: their Swift readers go through the bridge (`PlainpostCoreBridgeTests.CoreSmartInboxRulesVectorTests`,
/// `PlainpostDBTests.CoreSplitAssignmentVectorTests`). The model's classification isn't a contract (Spec E, non-goals).
/// The Go twins are in Services/PlainpostGo/core/policy/triage (vector_test.go reads the same files).
final class SmartInboxRulesVectorTests: XCTestCase {
    private static let family = "smart-inbox-rules-v1"

    // MARK: category-v1

    private struct CategoryCase: Decodable {
        let from: String
        let subject: String
        let headers: [String: String]
        let bodyPreview: String
    }

    func testVectorSmartInboxCategory() throws {
        try run("category-v1.json") { vector in
            let input = try vector.decodeInput(CategoryCase.self)
            let result = SmartCategoryClassifier().classify(CategoryInput(
                from: input.from, subject: input.subject, headers: input.headers, bodyPreview: input.bodyPreview
            ))
            return .object(["category": .string(result.category.rawValue)])
        }
    }

    // MARK: Helpers

    private func run(_ file: String, _ body: (ProtocolVectorCase) throws -> ProtocolJSON) throws {
        let result = try ProtocolVectors.forEachCase(family: Self.family, file: file) { vector in
            try SwiftCapturedVectors.check(try body(vector), vector, family: Self.family, file: file)
        }
        XCTAssertGreaterThan(result.ran, 0)
    }
}

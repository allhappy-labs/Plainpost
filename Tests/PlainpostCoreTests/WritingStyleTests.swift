import Foundation
import XCTest
@testable import PlainpostCore

final class WritingStyleTests: XCTestCase {
    func testPayloadUsesTheSpecKeys() throws {
        let style = WritingStyle(
            text: "Short and warm.", origin: .learned, learnedAt: Date(timeIntervalSince1970: 10),
            sampleCount: 100, provider: "openrouter", updatedAt: Date(timeIntervalSince1970: 20)
        )
        let object = try XCTUnwrap(JSONSerialization.jsonObject(with: style.payload()) as? [String: Any])
        XCTAssertEqual(Set(object.keys), ["text", "origin", "learnedAt", "sampleCount", "provider", "updatedAt"])
        XCTAssertEqual(object["origin"] as? String, "learned")
        XCTAssertEqual(object["updatedAt"] as? Double, 20)
        XCTAssertEqual(try WritingStyle.decode(payload: style.payload()), style)
    }

    func testAnEditedStyleOmitsTheLearningFields() throws {
        let style = WritingStyle(text: "Mine.", origin: .edited, updatedAt: Date(timeIntervalSince1970: 20))
        let object = try XCTUnwrap(JSONSerialization.jsonObject(with: style.payload()) as? [String: Any])
        XCTAssertEqual(Set(object.keys), ["text", "origin", "updatedAt"])
    }

    func testValidationRejectsEmptyAndTooLongText() {
        let now = Date(timeIntervalSince1970: 0)
        XCTAssertThrowsError(try WritingStyle(text: "  \n ", origin: .edited, updatedAt: now).validated()) {
            XCTAssertEqual($0 as? WritingStyleValidationError, .empty)
        }
        XCTAssertThrowsError(try WritingStyle(text: String(repeating: "a", count: 4_001), origin: .edited, updatedAt: now).validated()) {
            XCTAssertEqual($0 as? WritingStyleValidationError, .tooLong)
        }
        XCTAssertEqual(try WritingStyle(text: " ok ", origin: .edited, updatedAt: now).validated().text, "ok")
        XCTAssertEqual(WritingStyle.recordKind, "writing_style.v1")
        XCTAssertEqual(WritingStyle.recordID, "default")
    }
}

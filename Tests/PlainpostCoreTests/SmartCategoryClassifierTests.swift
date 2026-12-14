import Foundation
import XCTest
@testable import PlainpostCore

/// The classifier's header inputs and how they rank.
final class SmartCategoryClassifierTests: XCTestCase {
    func testHeadersLeaveOutWhatTheMessageLacks() {
        XCTAssertEqual(SmartCategoryClassifier.headers(listUnsubscribe: nil, precedence: "bulk", autoSubmitted: nil), ["Precedence": "bulk"])
        XCTAssertEqual(SmartCategoryClassifier.headers(listUnsubscribe: nil, precedence: nil, autoSubmitted: nil), [:])
    }

    private func classify(from: String, subject: String = "Hello", headers: [String: String]) -> SmartCategory {
        SmartCategoryClassifier().classify(CategoryInput(from: from, subject: subject, headers: headers, bodyPreview: "")).category
    }

    /// `Auto-Submitted: no` is what a person's mail says.
    func testAutoSubmittedNoIsAPerson() {
        XCTAssertEqual(classify(from: "anna.smith@example.com", headers: ["Auto-Submitted": "no"]), .personal)
        XCTAssertEqual(classify(from: "anna.smith@example.com", headers: ["Auto-Submitted": "auto-replied"]), .notification)
    }

    /// List-Unsubscribe makes a newsletter only when nothing stronger says otherwise.
    func testListUnsubscribeDoesNotOutrankNotificationsOrReceipts() {
        let list = ["List-Unsubscribe": "<mailto:u@example.com>"]
        XCTAssertEqual(classify(from: "notifications@github.com", headers: list), .notification)
        XCTAssertEqual(classify(from: "no-reply@shop.example", headers: list), .notification)
        XCTAssertEqual(classify(from: "builds@ci.example", headers: list.merging(["Auto-Submitted": "auto-generated"]) { $1 }), .notification)
        XCTAssertEqual(classify(from: "orders@shop.example", subject: "Your receipt", headers: list), .receipt)
        XCTAssertEqual(classify(from: "weekly@news.example", headers: list), .newsletter)
        XCTAssertEqual(classify(from: "anna.smith@example.com", headers: list), .newsletter)
    }
}

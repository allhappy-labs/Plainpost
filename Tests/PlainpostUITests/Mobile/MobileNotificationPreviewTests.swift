import Foundation
@testable import PlainpostUI
import XCTest

/// The page a tapped new-mail alert opens shows what the alert said: its title is the
/// sender, its body "Subject — preview".
final class MobileNotificationPreviewTests: XCTestCase {
    private let date = Date(timeIntervalSince1970: 1_800_000_000)

    func testTheSenderIsTheTrimmedTitleAndTheSubjectIsTheBodyBeforeTheDash() {
        let preview = MobileNotificationPreview(title: "  Ada Lovelace \n", body: " Lunch on Friday  — Are you free at noon? — Ada", date: date)
        XCTAssertEqual(preview.sender, "Ada Lovelace")
        XCTAssertEqual(preview.subject, "Lunch on Friday")
        XCTAssertEqual(preview.date, date)
    }

    /// Alerts other than new mail have the subject as their subtitle and the preview as body.
    func testASubtitleIsTheSubject() {
        let preview = MobileNotificationPreview(title: "Ada", subtitle: " Lunch — Friday ", body: "Are you free at noon?", date: date)
        XCTAssertEqual(preview.subject, "Lunch — Friday")
    }

    func testABodyWithoutADashIsAllSubject() {
        let preview = MobileNotificationPreview(title: "Ada", body: "Lunch on Friday", date: date)
        XCTAssertEqual(preview.subject, "Lunch on Friday")
    }

    /// A plain hyphen is part of the subject; only the alert's spaced em dash separates it.
    func testOnlyASpacedEmDashEndsTheSubject() {
        let preview = MobileNotificationPreview(title: "Ada", body: "Q3 - plan—draft — see attached", date: date)
        XCTAssertEqual(preview.subject, "Q3 - plan—draft")
    }

    func testAnEmptySubjectIsNone() {
        XCTAssertNil(MobileNotificationPreview(title: "Ada", body: "   — the preview", date: date).subject)
        XCTAssertNil(MobileNotificationPreview(title: "Ada", body: "", date: date).subject)
    }

    /// A generic alert ("New mail") has no sender, so its body names no subject either.
    func testAGenericAlertNamesNeitherSenderNorSubject() {
        for title in [nil, "", "   "] as [String?] {
            let preview = MobileNotificationPreview(title: title, body: "You have new mail — open Plainpost", date: date)
            XCTAssertNil(preview.sender, "\(String(describing: title))")
            XCTAssertNil(preview.subject, "\(String(describing: title))")
        }
    }
}

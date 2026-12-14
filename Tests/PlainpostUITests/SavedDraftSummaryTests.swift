import XCTest
import PlainpostCore
@testable import PlainpostUI

final class SavedDraftSummaryTests: XCTestCase {
    private func draft(to: [String], subject: String, body: String) -> Draft {
        Draft(
            id: DraftID("drf_summary"),
            accountID: AccountID("acc_personal"),
            from: EmailAddress("me@example.com"),
            to: to.map { EmailAddress($0) }, cc: [], bcc: [],
            subject: subject,
            bodyPlain: body,
            createdBy: "local-user",
            aiGenerated: false,
            sourceThreadID: nil
        )
    }

    func testPreviewIsTheFirstAuthoredLineNeverAQuote() {
        let summary = SavedDraftSummary(draft(
            to: ["jeremy@example.com"],
            subject: "  Re: Kundenrückfrage ",
            body: "\n> quoted first\n\nHello. Thanks for the help.\nSecond line"
        ))
        XCTAssertEqual(summary.recipients, "jeremy@example.com")
        XCTAssertEqual(summary.subject, "Re: Kundenrückfrage")
        XCTAssertEqual(summary.preview, "Hello. Thanks for the help.")
    }

    func testEmptyDraftNamesWhatIsMissing() {
        let summary = SavedDraftSummary(draft(to: [], subject: " ", body: ""))
        XCTAssertEqual(summary.recipients, "No Recipients")
        XCTAssertEqual(summary.subject, "No Subject")
        XCTAssertEqual(summary.preview, "")
    }

    func testPreviewSkipsTheAttributionAboveAQuote() {
        let summary = SavedDraftSummary(draft(
            to: ["info@example.com"],
            subject: "Re: Appointment",
            body: "On Oct 26 at 13:47, Dermis wrote:\n> Dear patient\n> See you"
        ))
        XCTAssertEqual(summary.preview, "")
        let replied = SavedDraftSummary(draft(
            to: ["info@example.com"], subject: "Re: Appointment",
            body: "Thanks, see you then.\n\nOn Oct 26 at 13:47, Dermis wrote:\n> Dear patient"
        ))
        XCTAssertEqual(replied.preview, "Thanks, see you then.")
    }

    func testRecipientNamesUseTheDraftsDisplayNames() {
        let base = draft(to: ["jane@example.com", "bob@example.com"], subject: "Plan", body: "")
        let named = Draft(
            id: base.id, accountID: base.accountID, from: base.from, to: base.to, cc: [], bcc: [],
            subject: base.subject, bodyPlain: base.bodyPlain, createdBy: base.createdBy, aiGenerated: false,
            sourceThreadID: nil, recipientNames: ["jane@example.com": "Jane Doe"]
        )
        let summary = SavedDraftSummary(named)
        XCTAssertEqual(summary.recipients, "jane@example.com, bob@example.com")
        XCTAssertEqual(summary.recipientNames, "Jane Doe, bob@example.com")
        XCTAssertEqual(SavedDraftSummary(draft(to: [], subject: "", body: "")).recipientNames, "No Recipients")
    }
}

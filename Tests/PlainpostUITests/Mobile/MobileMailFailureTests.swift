import XCTest
import PlainpostCore
@testable import PlainpostUI

/// Ledger Task 6: each kind of failure has its own alert title.
final class MobileMailFailureTests: XCTestCase {
    func testEachKindOfFailureHasItsOwnTitle() {
        let failures: [MobileMailFailure] = [
            .messageAction("IMAP refused"), .markRead("Refused"),
            .attachment(PlainpostAttachmentFailure(title: "Couldn't open report.pdf", message: "disk full")),
        ]
        XCTAssertEqual(Set(failures.map(\.title)).count, failures.count)
    }

    func testTheMessageCarriesTheDetail() {
        XCTAssertEqual(MobileMailFailure.messageAction("IMAP refused").message, "IMAP refused")
        let attachment = MobileMailFailure.attachment(
            PlainpostAttachmentFailure(title: "Couldn't download report.pdf", message: "Check your connection and try again."))
        XCTAssertEqual(attachment.title, "Couldn't download report.pdf")
        XCTAssertEqual(attachment.message, "Check your connection and try again.")
        XCTAssertEqual(MobileMailFailure.markRead("This list was out of date.").message, "This list was out of date.")
    }

    /// The open's alert says what went wrong: the failure's own words, or a plain line for an error nothing knows,
    /// never a promise that opening it again fixes it.
    func testAReadFailureIsWordedByWhatFailed() {
        XCTAssertEqual(MailSessionLog.readFailureMessage(for: PlainpostError.validationFailed("The message was moved.")),
                       "The message was moved.")
        XCTAssertEqual(MailSessionLog.readFailureMessage(for: MailActionKnownFailure(.accountSourceChanged)),
                       MailActionFailureKind.accountSourceChanged.message)
        struct Unknown: Error {}
        XCTAssertEqual(MailSessionLog.readFailureMessage(for: Unknown()), "Plainpost couldn’t mark this message as read.")
    }
}

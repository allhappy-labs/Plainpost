import XCTest
import PlainpostCore
@testable import PlainpostUI

final class MessageDetailsTests: XCTestCase {
    private let calendar: Calendar = {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = TimeZone(identifier: "UTC")!
        return calendar
    }()
    private let locale = Locale(identifier: "en_US_POSIX")
    private let sentAt = Date(timeIntervalSince1970: 1_790_000_000)

    private func message() -> ThreadMessageModel {
        ThreadMessageModel(
            id: "m1", sender: "Maria Chen <maria@northwind.example>", senderDisplayName: "Maria Chen",
            replyTo: "team@northwind.example", dateLabel: "Yesterday at 10:00", body: .plainText("Hi"),
            sourceThreadID: nil, rfcMessageID: "<m1@northwind.example>", inReplyTo: "<m0@mine.example>",
            references: ["<m0@mine.example>"], attachments: [], to: ["me@mine.example"], cc: ["tom@x.example"]
        )
    }

    private func summary() -> MessageSummary {
        MessageSummary(
            id: MessageID("m1"), threadID: nil, from: EmailAddress("maria@northwind.example"),
            subject: "Re: Plan", preview: "Hi", smartCategory: .personal, labels: [], isSeen: true,
            mailboxPath: "Archive", isDeleted: false, sentAt: sentAt
        )
    }

    func testDetailsTakeTheStoredSubjectMailboxAndFullDate() {
        let details = MessageDetails.make(message: message(), summary: summary(), calendar: calendar, locale: locale)
        XCTAssertEqual(details.id, "m1")
        XCTAssertEqual(details.fromName, "Maria Chen")
        XCTAssertEqual(details.fromAddress, "maria@northwind.example")
        XCTAssertEqual(details.replyTo, "team@northwind.example")
        XCTAssertEqual(details.to, ["me@mine.example"])
        XCTAssertEqual(details.cc, ["tom@x.example"])
        XCTAssertEqual(details.subject, "Re: Plan")
        XCTAssertEqual(details.mailbox, "Archive")
        XCTAssertEqual(details.messageID, "<m1@northwind.example>")
        XCTAssertEqual(details.date, MailTimestampFormatter.quoteLabel(for: sentAt, calendar: calendar, locale: locale))
    }

    func testBccShowsOnlyOnTheUsersOwnMessages() {
        let stored = summary().withBcc([EmailAddress("boss@northwind.example")])
        let own = MessageDetails.make(message: message(), summary: stored, isOwn: true, calendar: calendar, locale: locale)
        let received = MessageDetails.make(message: message(), summary: stored, isOwn: false, calendar: calendar, locale: locale)
        XCTAssertEqual(own.bcc, ["boss@northwind.example"])
        XCTAssertTrue(own.headerText.contains("\nBcc: boss@northwind.example\n"))
        XCTAssertEqual(received.bcc, [], "someone else's Bcc stays private, even when a header was stored")
        XCTAssertFalse(received.headerText.contains("Bcc:"))
    }

    func testWithoutAStoredSummaryDetailsKeepTheReadersDateAndNoMailbox() {
        let details = MessageDetails.make(message: message(), summary: nil)
        XCTAssertEqual(details.date, "Yesterday at 10:00")
        XCTAssertEqual(details.subject, "")
        XCTAssertNil(details.mailbox)
    }

    func testCopyHeadersRebuildsTheStoredHeaderLines() {
        let details = MessageDetails.make(message: message(), summary: summary(), calendar: calendar, locale: locale)
        XCTAssertEqual(details.headerText, """
        From: Maria Chen <maria@northwind.example>
        Reply-To: team@northwind.example
        To: me@mine.example
        Cc: tom@x.example
        Date: \(details.date)
        Subject: Re: Plan
        Message-ID: <m1@northwind.example>
        In-Reply-To: <m0@mine.example>
        References: <m0@mine.example>
        """)
    }
}

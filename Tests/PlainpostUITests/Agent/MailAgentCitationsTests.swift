import Foundation
import ParleyCore
import PlainpostCore
@testable import PlainpostUI
import XCTest

@MainActor
final class MailAgentCitationsTests: XCTestCase {
    /// A citation is a link whose text is its bare number (the chat draws it as a disc), to
    /// its message, whatever characters the ID has.
    func testACitationLinksToItsMessage() throws {
        let id = "acct:INBOX/Sub folder:42_é"
        XCTAssertEqual(MailAgentCitations.messageID(in: MailAgentCitations.url(for: id)), id)
        let citation = MailAgentCitations.citation(3, id: id)
        XCTAssertEqual(citation, "[3](\(MailAgentCitations.url(for: id).absoluteString))")
        XCTAssertTrue(citation.hasPrefix("[3](plainpost-source:"))
        // The markdown the chat renders reads the link back to the same message.
        let link = try XCTUnwrap(try AttributedString(markdown: "Shipped \(citation).").runs.compactMap(\.link).first)
        XCTAssertEqual(MailAgentCitations.messageID(in: link), id)
        XCTAssertNil(MailAgentCitations.messageID(in: try XCTUnwrap(URL(string: "https://example.com"))))
    }

    /// Sources list the cited messages in number order; one that is gone keeps its place.
    func testSourcesAreNumberedInCitationOrder() async throws {
        let backend = FakeMailAgentBackend()
        backend.messages[MessageID("b")] = MessageSummary(
            id: MessageID("b"), threadID: ThreadID("t"), from: EmailAddress("stripe@example.com"), fromDisplayName: "Stripe",
            subject: "Your receipt", preview: "", smartCategory: .personal, labels: [], isSeen: true, mailboxPath: "INBOX",
            isDeleted: false, body: "", bodyHTML: nil, sentAt: nil)
        let sources = await MailAgentCitations.sources(["b", "gone"], backend: backend)
        let block = try XCTUnwrap(sources)
        let decoded = try JSONDecoder().decode(MailMessagesBlock.self, from: block.payload)
        XCTAssertEqual(decoded.title, "Sources")
        XCTAssertEqual(decoded.numbered, true)
        XCTAssertEqual(decoded.rows.map(\.id), ["b", "gone"])
        XCTAssertEqual(decoded.rows.map(\.subject), ["Your receipt", "No longer available"])
    }
}

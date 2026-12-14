@testable import PlainpostUI
import XCTest

/// The inline reply's one-line header: who the draft goes to, one person by full name, several by first name.
final class ComposeHeaderTitleTests: XCTestCase {
    private let reply = ComposerPresentationMode.reply(recipient: "anna@x.example", subject: "Plans")

    func testHeaderNamesOnePersonInFullAndSeveralByFirstName() {
        XCTAssertEqual(ComposeHeaderTitle.text(mode: reply, to: "Anna Li <anna@x.example>"), "Draft to Anna Li")
        XCTAssertEqual(ComposeHeaderTitle.text(mode: reply, to: "Anna Li <anna@x.example>, Ben Ito <ben@x.example>"),
                       "Draft to Anna, Ben")
        XCTAssertEqual(
            ComposeHeaderTitle.text(
                mode: reply,
                to: "Anna Li <anna@x.example>, Ben Ito <ben@x.example>, cy@x.example, Di <di@x.example>"
            ),
            "Draft to Anna, Ben +2"
        )
    }

    func testAnAddressStandsInForAnUnknownName() {
        XCTAssertEqual(ComposeHeaderTitle.text(mode: reply, to: "cy@x.example"), "Draft to cy@x.example")
    }

    func testAKnownNameIsUsedForABareAddress() {
        let title = ComposeHeaderTitle.text(mode: reply, to: "anna@x.example", name: { _ in "Anna Li" })
        XCTAssertEqual(title, "Draft to Anna Li")
    }

    func testNoRecipientsYet() {
        XCTAssertEqual(ComposeHeaderTitle.text(mode: .newMessage, to: ""), "New message")
        XCTAssertEqual(ComposeHeaderTitle.text(mode: .newMessage, to: "  ", isForward: true), "Forward")
    }

    func testANewMessageWithRecipientsNamesThem() {
        XCTAssertEqual(ComposeHeaderTitle.text(mode: .newMessage, to: "Ben Ito <ben@x.example>"), "Draft to Ben Ito")
    }

    /// r3 review: the header read as another message's sender line. "Draft" leads (semibold primary since r8, not the link accent) and
    /// the rest follows quietly; before there are recipients the whole title leads.
    func testTheHeaderSplitsDraftFromWhoItIsTo() {
        let parts = ComposeHeaderTitle.parts(mode: reply, to: "Priya Shah <priya@x.example>")
        XCTAssertEqual(parts, ComposeHeaderTitle.Parts(lead: "Draft", rest: " to Priya Shah"))
        XCTAssertEqual(parts.text, "Draft to Priya Shah")
        XCTAssertEqual(ComposeHeaderTitle.parts(mode: .newMessage, to: ""), ComposeHeaderTitle.Parts(lead: "New message", rest: ""))
        XCTAssertEqual(ComposeHeaderTitle.parts(mode: .newMessage, to: "", isForward: true).lead, "Forward")
    }

    /// r5 panel: the body's placeholder says what goes there, never an AI tip (the hint strip
    /// already shows ⌘J). One copy for the Mac reply and window and the iPhone sheet and card.
    func testPlaceholderSaysWhatToWrite() {
        XCTAssertEqual(ComposePlaceholder.text(mode: reply), "Write a reply…")
        XCTAssertEqual(ComposePlaceholder.text(mode: .newMessage), "Write a message…")
    }
}

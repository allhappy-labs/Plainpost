import XCTest
@testable import PlainpostUI

final class MailboxRowHoverActionsTests: XCTestCase {
    func testTheClockShowsOnEveryAccount() {
        XCTAssertEqual(MailboxRowHoverActions.all, [.done, .snooze, .star])
        XCTAssertEqual(MailboxRowHoverActionBar.title(.snooze, isStarred: false), "Remind Me")
    }

    func testStarTitleFollowsStarredState() {
        XCTAssertEqual(MailboxRowHoverActionBar.title(.star, isStarred: false), "Star")
        XCTAssertEqual(MailboxRowHoverActionBar.title(.star, isStarred: true), "Unstar")
    }

    /// One Star toggle that shows the state: filled amber on a starred row, never "star.slash"
    /// beside a filled star.
    func testStarGlyphShowsTheState() {
        XCTAssertEqual(MailboxRowHoverActionBar.systemImage(.star, isStarred: true), "star.fill")
        XCTAssertEqual(MailboxRowHoverActionBar.systemImage(.star, isStarred: false), "star")
        XCTAssertTrue(MailboxRowHoverActionBar.usesStarColor(.star, isStarred: true))
        XCTAssertFalse(MailboxRowHoverActionBar.usesStarColor(.star, isStarred: false))
        XCTAssertFalse(MailboxRowHoverActionBar.usesStarColor(.done, isStarred: true))
    }

    func testDoneAndStarMapToMailActions() {
        XCTAssertEqual(MailboxRowHoverActions.mailAction(for: .done, isStarred: false), .archive)
        XCTAssertEqual(MailboxRowHoverActions.mailAction(for: .star, isStarred: false), .flag)
        XCTAssertEqual(MailboxRowHoverActions.mailAction(for: .star, isStarred: true), .unflag)
        XCTAssertNil(MailboxRowHoverActions.mailAction(for: .snooze, isStarred: false))
    }

    func testLabelFocusReturnLandsOnTheFirstAction() {
        XCTAssertEqual(MailboxRowHoverActionBar.focusTarget(for: [.done, .snooze, .star]), .done)
        XCTAssertEqual(MailboxRowHoverActionBar.focusTarget(for: [.done, .star]), .done)
    }

    #if os(macOS)
    /// Done replaces Archive on the Mac: the hover bar, the header and the context menu say
    /// Done with a checkmark, under the `done` identifiers.
    func testDoneTitlesOnMac() {
        XCTAssertEqual(MailboxRowHoverActionBar.title(.done, isStarred: false), "Done")
        XCTAssertEqual(MailboxRowHoverActionBar.systemImage(.done, isStarred: false), "checkmark.circle")
        XCTAssertEqual("mailbox.row.hover.\(MailboxRowHoverAction.done.rawValue)", "mailbox.row.hover.done")
        XCTAssertEqual(ConversationActionBar.items([.done], in: .readerSample()).first?.title, "Done")
        XCTAssertEqual(ConversationActionBar.accessibilityIdentifier(for: .done), "conversation.action.done")
        XCTAssertEqual(MessageRowContextMenuAction.archive.title, "Done")
        XCTAssertEqual(MessageRowContextMenuAction.archive.systemImage, "checkmark.circle")
        XCTAssertEqual(MessageRowContextMenuAction.notDone.title, "Not done")
        XCTAssertEqual(PlainpostDestination.archive.title, "Done")
        XCTAssertEqual(PlainpostDestination.archive.systemImage, "checkmark.circle")
        XCTAssertEqual(InboxMailAction.archive.statusMessage, "Done")
    }
    #endif
}

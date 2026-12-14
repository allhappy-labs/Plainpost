import PlainpostCore
@testable import PlainpostUI
import XCTest

#if os(macOS)
@MainActor
final class AskMailReviewListTests: XCTestCase {
    private func review() -> AskMailReview {
        let rows = ["m1", "m2"].map { id in MessageRowModel(message: MessageSummary(
            id: MessageID(id), threadID: nil, from: EmailAddress("a@example.com"), subject: "S \(id)", preview: "",
            smartCategory: .personal, labels: [], isSeen: false, mailboxPath: "INBOX", isDeleted: false, body: "b")) }
        return AskMailReview(confirmationID: "c", approveTitle: "Archive", rows: rows)
    }

    func testReviewListRowsToggleAndOpen() {
        var toggled: [String] = []
        var opened: [String] = []
        let list = AskMailReviewList(review: review(), toggle: { toggled.append($0) }, open: { opened.append($0) }, back: {})
        list.toggleRow("m2")
        list.openRow("m1")
        XCTAssertEqual(toggled, ["m2"])
        XCTAssertEqual(opened, ["m1"])
    }

    /// While a review shows, the list on screen isn't the chat's scope: following it would stop
    /// the turn whose card waits.
    func testReviewSuppressesScopeFollowing() {
        XCTAssertFalse(PlainpostRootView.followsAgentScreenContext(isReviewing: true))
        XCTAssertTrue(PlainpostRootView.followsAgentScreenContext(isReviewing: false))
    }

    /// Any mailbox or folder the user chooses while reviewing ends the review, from the list or
    /// from the reader; the ones the review itself shows (where it began, a reviewed email
    /// opened) don't.
    func testOnlyTheUsersOwnNavigationCancelsTheReview() {
        let inbox = AskMailReviewReturn(destination: .smartInbox, rowsSource: nil)
        let opened = AskMailReviewReturn(destination: .allInboxes, rowsSource: nil)
        let sent = AskMailReviewReturn(destination: .sent, rowsSource: nil)
        XCTAssertTrue(PlainpostRootView.navigationCancelsReview(isReviewing: true, now: sent, expected: [inbox, opened]))
        XCTAssertFalse(PlainpostRootView.navigationCancelsReview(isReviewing: true, now: opened, expected: [inbox, opened]))
        XCTAssertFalse(PlainpostRootView.navigationCancelsReview(isReviewing: false, now: sent, expected: [inbox]))
    }

    /// A review shows in the mail list: from the reader it goes back to the list, and from
    /// Settings, the calendar or another work area it goes to All Inboxes.
    func testAReviewSwitchesToTheMailList() {
        XCTAssertEqual(PlainpostRootView.askMailReviewSwitch(workArea: .settings, isReading: false), .init(destination: .allInboxes, returnsToList: false))
        XCTAssertEqual(PlainpostRootView.askMailReviewSwitch(workArea: .calendar, isReading: false), .init(destination: .allInboxes, returnsToList: false))
        XCTAssertEqual(PlainpostRootView.askMailReviewSwitch(workArea: .mailbox, isReading: true), .init(destination: nil, returnsToList: true))
        XCTAssertEqual(PlainpostRootView.askMailReviewSwitch(workArea: .mailbox, isReading: false), .init(destination: nil, returnsToList: false))
    }

    /// A message opened from Ask Mail's list shows at once from what its row already knows,
    /// until its conversation loads.
    func testAnOpenedRowShowsAtOnce() {
        let row = review().rows[0]
        let thread = ThreadDetailModel.provisional(row)
        XCTAssertEqual(thread.subject, "S m1")
        XCTAssertEqual(thread.messages.map(\.id), ["m1"])
        XCTAssertEqual(thread.messages.first?.sender, row.sender)
    }

    /// Back in the list from a message Ask Mail showed, the chat's scope is Ask Mail's list
    /// again, not the message still selected; a message being read stays the scope.
    func testTheScopeFollowsAskMailsListOnceBackFromAMessage() {
        XCTAssertEqual(PlainpostRootView.askMailScope(isReading: false, hasConversation: true, hasShownList: true), .shownList)
        XCTAssertEqual(PlainpostRootView.askMailScope(isReading: true, hasConversation: true, hasShownList: true), .conversation)
        XCTAssertEqual(PlainpostRootView.askMailScope(isReading: false, hasConversation: true, hasShownList: false), .conversation)
        XCTAssertEqual(PlainpostRootView.askMailScope(isReading: false, hasConversation: false, hasShownList: false), .list)
    }

    /// Ask Mail's list uses the mail list's own row, without its per-row actions: no hover
    /// buttons, so nothing changes behind the review's back.
    func testAskMailRowsHaveNoQuickActions() {
        XCTAssertTrue(MailMessageListRow.resolveShowsQuickActions(hovered: true, hasQuickActionFocus: false, allowsActions: true))
        XCTAssertFalse(MailMessageListRow.resolveShowsQuickActions(hovered: true, hasQuickActionFocus: true, allowsActions: false))
    }

    /// Ask Mail's list doesn't show whether each message is read.
    func testAskMailRowsHideTheReadState() {
        XCTAssertFalse(AskMailReviewList.showsReadState)
    }
}
#endif

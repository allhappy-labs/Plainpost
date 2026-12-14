import PlainpostCore
@testable import PlainpostUI
import XCTest

/// The iPhone's Smart Inbox chips are the split tabs: Important first, no "All".
@MainActor
final class MobileSplitPillItemsTests: XCTestCase {
    private let tabs = [
        InboxSplitTab(id: .important, title: "Important", unreadCount: 3),
        InboxSplitTab(id: InboxSplitID("notifications"), title: "Notifications", unreadCount: 0),
        InboxSplitTab(id: InboxSplitID("newsletters"), title: "Newsletters", unreadCount: 12),
    ]

    func testChipsAreTheSplitTabsImportantFirst() {
        let chips = MobileSplitPillItem.items(for: tabs)
        XCTAssertEqual(chips.map(\.id), tabs.map(\.id))
        XCTAssertEqual(chips.map(\.title), ["Important", "Notifications", "Newsletters"])
        XCTAssertEqual(chips.map(\.unreadCount), [3, nil, 12], "a count shows only above 0")
        XCTAssertEqual(chips.map(\.accessibilityIdentifier),
                       ["mailbox.chip.important", "mailbox.chip.notifications", "mailbox.chip.newsletters"])
    }

    /// One segment title on both apps: the iPhone's pill and the Mac's list header.
    func testSegmentTitlesMatchOnBothApps() {
        XCTAssertEqual(MobileSplitPillItem.items(for: tabs).map(\.menuTitle), ["Important 3", "Notifications", "Newsletters 12"])
        #if os(macOS)
        let header = MailListHeaderModel.splitTabs(tabs)
        XCTAssertEqual(header.map(MailListHeader.segmentTitle), ["Important 3", "Notifications", "Newsletters 12"])
        #endif
    }

    func testSelectingChipSetsSelectedSplit() {
        let mailbox = MailboxController(
            destination: .smartInbox, selectedMessageID: nil,
            navigation: MailboxWorkspaceNavigationState(initialContext: .mailbox(destination: .smartInbox))
        )
        mailbox.supportsSplits = true
        XCTAssertEqual(mailbox.selectedSplitID, .important, "Important is selected by default")
        MobileSplitPillItem.select(InboxSplitID("newsletters"), in: mailbox)
        XCTAssertEqual(mailbox.selectedSplitID, InboxSplitID("newsletters"))
        XCTAssertEqual(mailbox.inboxSplit, InboxSplitID("newsletters"), "the Inbox reads that split")
        MobileSplitPillItem.select(InboxSplitID("newsletters"), in: mailbox)
        XCTAssertEqual(mailbox.selectedSplitID, InboxSplitID("newsletters"), "the chip shown stays chosen")
    }

    func testNoAllChip() {
        let chips = MobileSplitPillItem.items(for: tabs)
        XCTAssertFalse(chips.contains { $0.title == "All" || $0.id.rawValue == "all" })
        XCTAssertEqual(chips.count, tabs.count)
    }
}

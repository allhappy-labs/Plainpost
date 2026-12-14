import XCTest
import PlainpostCore
@_spi(DesignPreview) @testable import PlainpostUI

final class MailListHeaderTests: XCTestCase {
    func testOneTabNamesTheMailbox() {
        XCTAssertEqual(
            MailListHeaderModel.tabs(title: "Inbox", conversationCount: 162),
            [MailListHeaderTab(id: "Inbox", title: "Inbox", count: 162)]
        )
    }

    func testTabCountLabelIsOptional() {
        XCTAssertEqual(
            MailListHeaderModel.tabs(title: "Drafts", conversationCount: nil),
            [MailListHeaderTab(id: "Drafts", title: "Drafts", count: nil)]
        )
    }

    func testHeaderPresentationCarriesTheConversationCount() {
        let presentation = MailboxHeaderPresentation.make(
            title: "Inbox", availableRows: []
        )
        XCTAssertEqual(presentation.conversationCount, 0)
    }

    func testMacToolbarHasNoIdentityOrModeToggles() {
        #if os(macOS)
        for isReader in [false, true] {
            XCTAssertEqual(PlainpostRootView.mailboxToolbarLeadingItemIdentifiers(isReader: isReader), [])
        }
        #else
        XCTAssertEqual(
            PlainpostRootView.mailboxToolbarLeadingItemIdentifiers(isReader: false),
            ["mailbox_identity"]
        )
        XCTAssertEqual(PlainpostRootView.mailboxToolbarLeadingItemIdentifiers(isReader: true), [])
        #endif
    }

    func testTabsAreImportantThenSplitsWithUnreadCounts() {
        let tabs = MailListHeaderModel.splitTabs([
            InboxSplitTab(id: .important, title: "Important", unreadCount: 162),
            InboxSplitTab(id: InboxSplitID("newsletters"), title: "Newsletters", unreadCount: 149),
        ])
        XCTAssertEqual(tabs, [
            MailListHeaderTab(id: "important", title: "Important", count: 162),
            MailListHeaderTab(id: "newsletters", title: "Newsletters", count: 149),
        ])
    }

    func testTabTitleOmitsZeroCount() {
        let tabs = MailListHeaderModel.splitTabs([InboxSplitTab(id: InboxSplitID("updates"), title: "Updates", unreadCount: 0)])
        XCTAssertEqual(tabs, [MailListHeaderTab(id: "updates", title: "Updates", count: nil)])
    }

    // MARK: - Fitting the tabs

    private func item(_ natural: CGFloat) -> MailListHeaderTabFit.Item {
        MailListHeaderTabFit.Item(natural: natural)
    }

    func testTabsThatFitKeepTheirNaturalWidths() {
        let plan = MailListHeaderTabFit.plan(
            items: [item(100), item(80)], selected: 0, available: 300, spacing: 10, moreWidth: 40
        )
        XCTAssertEqual(plan.visible.map(\.index), [0, 1])
        XCTAssertEqual(plan.visible.map(\.width), [100, 80])
        XCTAssertEqual(plan.overflow, [])
    }

    /// Tabs keep their full titles: one that doesn't fit goes to More rather than truncating.
    func testTabsThatDontFitMoveToMoreWithFullTitles() {
        // 100 + 10 + 100 = 210 > 170: the second tab goes to More (100 + 10 + 40 = 150).
        let plan = MailListHeaderTabFit.plan(
            items: [item(100), item(100)], selected: 0, available: 170, spacing: 10, moreWidth: 40
        )
        XCTAssertEqual(plan.visible.map(\.index), [0])
        XCTAssertEqual(plan.visible.map(\.width), [100])
        XCTAssertEqual(plan.overflow, [1])
    }

    /// Ten splits at the narrowest window: as many as fit at full width, the rest in More.
    func testManyTabsOverflowInOrderAtFullWidth() {
        let items = [96, 108, 118, 90, 104, 82, 92, 84, 70, 72].map { item(CGFloat($0)) }
        let plan = MailListHeaderTabFit.plan(items: items, selected: 0, available: 480, spacing: 14, moreWidth: 50)
        // 96 + 14 + 108 + 14 + 118 + 14 + 90 = 454; + 14 + 50 for More = 518 > 480, so three.
        XCTAssertEqual(plan.visible.map(\.index), [0, 1, 2])
        XCTAssertEqual(plan.visible.map(\.width), [96, 108, 118])
        XCTAssertEqual(plan.overflow, [3, 4, 5, 6, 7, 8, 9])
    }

    func testTheSelectedTabIsSwappedInWhenItWouldOverflow() {
        let items = (0..<7).map { _ in item(60) }
        // Room for two plus More: 60 + 10 + 60 + 10 + 40 = 180.
        let plan = MailListHeaderTabFit.plan(items: items, selected: 5, available: 200, spacing: 10, moreWidth: 40)
        XCTAssertEqual(plan.visible.map(\.index), [0, 5])
        XCTAssertEqual(plan.visible.map(\.width), [60, 60])
        XCTAssertEqual(plan.overflow, [1, 2, 3, 4, 6])
    }

    /// Only when the selected tab alone beside More doesn't fit does its title truncate.
    func testTheSelectedTabTruncatesOnlyWhenItCantFitAloneBesideMore() {
        let items = (0..<3).map { _ in item(100) }
        let plan = MailListHeaderTabFit.plan(items: items, selected: 2, available: 90, spacing: 10, moreWidth: 40)
        XCTAssertEqual(plan.visible.map(\.index), [2])
        XCTAssertEqual(plan.overflow, [0, 1])
        XCTAssertEqual(plan.visible[0].width, 40, accuracy: 0.001, "it takes what is left beside More")
    }

    func testUnmeasuredTabsShowAsTheyAre() {
        let plan = MailListHeaderTabFit.plan(items: [item(100), item(100)], selected: nil, available: 0, spacing: 10, moreWidth: 40)
        XCTAssertEqual(plan.visible.map(\.index), [0, 1])
        XCTAssertEqual(plan.overflow, [])
    }

    #if os(macOS)
    @MainActor
    func testHeaderConstructsWithAndWithoutSplitControls() {
        let noop: () -> Void = {}
        let tabs = MailListHeaderModel.tabs(title: "Inbox", conversationCount: 3)
        _ = MailListHeader(
            tabs: tabs, selectedTabID: "Inbox", showsDrawerButton: true, statusLine: "Plainpost Sync unavailable",
            toggleDrawer: noop, selectTab: { _ in }, onNewSplit: noop, onSplitSettings: noop, onGetMeToZero: noop
        ).body
        _ = MailListHeader(tabs: tabs, selectedTabID: "Inbox", showsDrawerButton: false, toggleDrawer: noop).body
    }

    /// ⚙'s primary action opens Split Settings: Settings › Inbox.
    @MainActor
    func testGearPrimaryActionOpensSplitSettings() {
        var opened = 0
        let header = MailListHeader(
            tabs: [], selectedTabID: nil, showsDrawerButton: false, toggleDrawer: {}, onSplitSettings: { opened += 1 }
        )
        header.onSplitSettings?()
        XCTAssertEqual(opened, 1)
        XCTAssertEqual(PlainpostRootView.splitSettingsDestination, .section(.inbox))
        XCTAssertNil(MailListHeader(tabs: [], selectedTabID: nil, showsDrawerButton: false, toggleDrawer: {}).onSplitSettings,
                     "a list without split tabs has no ⚙")
    }
    #endif

    #if os(macOS)
    /// One left edge: the list header's first tab text, the date headers and the senders share
    /// the list's text inset; with ☰ showing, the tabs start past it instead.
    @MainActor func testFirstTabTextStartsOnTheSenderColumn() {
        XCTAssertEqual(MailListHeader.tabsLeadingPadding + MailHeaderMetrics.tabHorizontalPadding,
                       MacMailRowNativePainter.rowInset + MailListDateHeaderMetrics.leadingInset)
        XCTAssertEqual(MailListHeader.tabsLeadingPadding(drawerButtonLeadingPadding: nil), MailListHeader.tabsLeadingPadding)
        XCTAssertEqual(MailHeaderMetrics.listTextInset, MailSearchResultList.headerInset, "search's Refine and count too")
        let drawerPadding = MailHeaderMetrics.leadingPadding(titleBarInset: 44, besideRail: true, standard: 14)
        XCTAssertGreaterThan(MailListHeader.tabsLeadingPadding(drawerButtonLeadingPadding: drawerPadding),
                             drawerPadding + MailHeaderMetrics.controlSize, "the tabs start past ☰'s tile")
    }

    /// The row's gutter before the read dot only clears the selection bar: no dead space left of the senders.
    func testMacRowGutterIsTight() {
        XCTAssertEqual(MailboxListMetrics.leadingPadding, 10)
        XCTAssertGreaterThan(MailboxListMetrics.leadingPadding, PlainpostTokens.Shell.selectionBarWidth)
    }

    /// One leading inset after the traffic lights: the list header's first control (beside the
    /// rail, in the title bar band) starts at `firstControlX`, as every header's does.
    func testFirstHeaderControlStartsAtTheSharedInset() {
        let padding = MailHeaderMetrics.leadingPadding(titleBarInset: 32, besideRail: true, standard: 14)
        XCTAssertEqual(MailHeaderMetrics.besideRailMinX + padding, MailHeaderMetrics.firstControlX)
        XCTAssertEqual(MailHeaderMetrics.leadingPadding(titleBarInset: 0, besideRail: true, standard: 14), 14,
                       "under the band, nothing to clear")
        XCTAssertEqual(MailHeaderMetrics.leadingInset(headerMinX: 300), 14, "far from the traffic lights: the minimum")
        XCTAssertEqual(MailHeaderMetrics.leadingInset(headerMinX: 0, target: MailHeaderMetrics.firstTextX),
                       MailHeaderMetrics.firstTextX, "a header at the window's edge opening with text")
        XCTAssertGreaterThan(MailHeaderMetrics.firstTextX, MailHeaderMetrics.firstControlX)
    }
    #endif
}

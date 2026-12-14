import PlainpostCore
@_spi(DesignPreview) @testable import PlainpostUI
import SwiftUI
import XCTest

final class MailShellLayoutTests: XCTestCase {
    func testPinnedDrawerAddsDrawerWidth() {
        let l = MailShellLayout.resolve(windowWidth: 1440, drawerPinned: true, rightPanelWidth: 360)
        XCTAssertTrue(l.showsPinnedDrawer)
        XCTAssertEqual(l.sidebarWidth, 52 + 220)
    }

    func testUnpinnedDrawerLeavesOnlyTheRail() {
        let l = MailShellLayout.resolve(windowWidth: 1440, drawerPinned: false, rightPanelWidth: nil)
        XCTAssertFalse(l.showsPinnedDrawer)
        XCTAssertEqual(l.sidebarWidth, 52)
    }

    func testNarrowWindowFloatsPinnedDrawer() {
        // 900 - 52 - 220 - 360 = 268 < 360
        let l = MailShellLayout.resolve(windowWidth: 900, drawerPinned: true, rightPanelWidth: 360)
        XCTAssertFalse(l.showsPinnedDrawer)
        XCTAssertEqual(l.sidebarWidth, 52)
    }

    func testMinimumWindowKeepsPinnedDrawerWithoutRightPanel() {
        // 900 - 52 - 220 = 628 >= 360
        XCTAssertTrue(MailShellLayout.resolve(windowWidth: 900, drawerPinned: true, rightPanelWidth: nil).showsPinnedDrawer)
    }

    func testListAtExactlyMinimumWidthKeepsPinnedDrawer() {
        let width: CGFloat = 52 + 220 + 300 + 360
        XCTAssertTrue(MailShellLayout.resolve(windowWidth: width, drawerPinned: true, rightPanelWidth: 300).showsPinnedDrawer)
        XCTAssertFalse(MailShellLayout.resolve(windowWidth: width - 1, drawerPinned: true, rightPanelWidth: 300).showsPinnedDrawer)
    }

    func testDrawerShortcutTogglesThePinWhereAPinnedDrawerFits() {
        XCTAssertEqual(MailShellLayout.drawerToggleAction(windowWidth: 1440, drawerPinned: true, rightPanelWidth: nil), .togglePin)
        XCTAssertEqual(MailShellLayout.drawerToggleAction(windowWidth: 1440, drawerPinned: false, rightPanelWidth: 360), .togglePin)
    }

    func testDrawerShortcutTogglesTheOverlayInANarrowWindow() {
        XCTAssertEqual(MailShellLayout.drawerToggleAction(windowWidth: 900, drawerPinned: true, rightPanelWidth: 360), .toggleOverlay)
        XCTAssertEqual(MailShellLayout.drawerToggleAction(windowWidth: 900, drawerPinned: false, rightPanelWidth: 360), .toggleOverlay)
    }

    #if os(macOS)
    func testPinHelpExplainsAPinnedDrawerFloatingInANarrowWindow() {
        XCTAssertEqual(MailDrawer<EmptyView>.pinHelp(pinned: false, pinnedButTooNarrow: false), "Pin Folders")
        XCTAssertEqual(MailDrawer<EmptyView>.pinHelp(pinned: true, pinnedButTooNarrow: false), "Unpin Folders")
        XCTAssertTrue(MailDrawer<EmptyView>.pinHelp(pinned: true, pinnedButTooNarrow: true).contains("too narrow"))
    }
    #endif

    func testAccountShortcutIndexes() {
        XCTAssertEqual(PlainpostAppCommand.allAccounts.accountShortcutIndex, 0)
        XCTAssertEqual(PlainpostAppCommand.account1.accountShortcutIndex, 1)
        XCTAssertEqual(PlainpostAppCommand.account9.accountShortcutIndex, 9)
        XCTAssertNil(PlainpostAppCommand.compose.accountShortcutIndex)
        XCTAssertNil(PlainpostAppCommand.toggleDrawer.accountShortcutIndex)
    }

    func testShellCommandsRoundTripThroughTheirRawValues() {
        for command: PlainpostAppCommand in [.toggleDrawer, .toggleRightPanel, .allAccounts, .account5] {
            XCTAssertEqual(PlainpostAppCommand(rawValue: command.rawValue), command)
        }
        // The View menu sets the hint strip's app-wide setting itself; there is no command.
        XCTAssertNil(PlainpostAppCommand(rawValue: "toggleHintStrip"))
    }

    func testRailListsAskMailCalendarApprovalsSettings() {
        XCTAssertEqual(MailRailItem.allCases, [.ask, .mail, .calendar, .approvals, .settings])
        XCTAssertEqual(MailRailItem.allCases.map(\.accessibilityIdentifier),
                       ["shell.rail.ask", "shell.rail.mail", "shell.rail.calendar", "shell.rail.approvals", "shell.rail.settings"])
        XCTAssertEqual(MailRailItem.approvals.title, ApprovalsCopy.title)
        XCTAssertEqual(MailRailItem.approvals.systemImage, ApprovalsCopy.systemImage)
    }

    #if os(macOS)
    func testRailAlwaysShowsCalendar() {
        XCTAssertEqual(MailRail(selection: .mail, select: { _ in }).topItems, [.ask, .mail, .calendar, .approvals])
    }

    /// Agent Approvals badges its pending count on the rail; nothing pending, no badge.
    func testRailBadgesPendingApprovals() {
        XCTAssertEqual(MailRail(selection: .mail, approvalCount: 3, select: { _ in }).badge(.approvals), 3)
        XCTAssertNil(MailRail(selection: .mail, approvalCount: 3, select: { _ in }).badge(.calendar))
        XCTAssertNil(MailRail(selection: .mail, approvalCount: 0, select: { _ in }).badge(.approvals))
        XCTAssertNil(MailRail(selection: .mail, select: { _ in }).badge(.approvals))
    }

    /// While the Ask panel is open the rail keeps one selection, the work area's destination,
    /// and marks Ask as merely on (a dot; no tile, no accent glyph): one accent in the rail.
    @MainActor
    func testRailKeepsOneSelectionWhileAskIsOpen() {
        let closed = MailRail(selection: .calendar, select: { _ in })
        XCTAssertEqual(MailRailItem.allCases.filter { closed.isSelected($0) }, [.calendar])
        XCTAssertEqual(MailRailItem.allCases.filter { closed.isOn($0) }, [])
        let open = MailRail(selection: .calendar, askOpen: true, select: { _ in })
        XCTAssertEqual(MailRailItem.allCases.filter { open.isSelected($0) }, [.calendar])
        XCTAssertEqual(MailRailItem.allCases.filter { open.isOn($0) }, [.ask])
        XCTAssertEqual(MailRailItem.allCases.filter { open.isActive($0) }, [.calendar])
    }
    #endif

    func testMenuTitlesFollowTheKeyWindow() {
        XCTAssertEqual(MailShellMenuState.foldersTitle(nil), "Show Folders")
        XCTAssertEqual(MailShellMenuState.rightPanelTitle(nil), "Show Right Panel")
        let shown = MailShellMenuState(foldersShown: true, rightPanelOpen: true)
        XCTAssertEqual(MailShellMenuState.foldersTitle(shown), "Hide Folders")
        XCTAssertEqual(MailShellMenuState.rightPanelTitle(shown), "Hide Right Panel")
        let hidden = MailShellMenuState(foldersShown: false, rightPanelOpen: false)
        XCTAssertEqual(MailShellMenuState.foldersTitle(hidden), "Show Folders")
        XCTAssertEqual(MailShellMenuState.rightPanelTitle(hidden), "Show Right Panel")
    }

    #if os(macOS)
    /// Picking an account keeps the floating drawer open for a folder pick; picking a row closes it.
    func testFloatingDrawerStaysOpenWhenOnlyTheAccountScopeChanges() {
        typealias Focus = MailShellTracking.DrawerFocus
        let all = MailAccountScope.all.rawValue
        let account = MailAccountScope.account(AccountID(rawValue: "a")).rawValue
        let smart = Focus(selection: .destination(.smartInbox), scopeRawValue: all)
        // The account's pick moves the list to its inbox in the same update.
        XCTAssertFalse(MailShellTracking.closesFloatingDrawer(
            from: smart, to: Focus(selection: .destination(.allInboxes), scopeRawValue: account)))
        XCTAssertTrue(MailShellTracking.closesFloatingDrawer(
            from: smart, to: Focus(selection: .destination(.drafts), scopeRawValue: all)))
        XCTAssertTrue(MailShellTracking.closesFloatingDrawer(
            from: Focus(selection: .destination(.allInboxes), scopeRawValue: account),
            to: Focus(selection: .starred(AccountID(rawValue: "a")), scopeRawValue: account)))
    }
    #endif

    #if os(macOS)
    /// The traffic lights centre in the 44 pt band, on the headers' controls row, and end
    /// before the first header control (☰, Back) starts.
    func testTrafficLightsCentreInTheBandClearOfTheFirstControl() {
        let size = CGSize(width: 14, height: 16)
        let origins = MailWindowTrafficLightLayout.origins(count: 3, buttonSize: size, spacing: 9)
        XCTAssertEqual(origins.map(\.x), [12, 35, 58])
        let band = MailHeaderMetrics.titleBarHeight
        XCTAssertEqual(origins[0].y + size.height / 2, band / 2, "centred in the band")
        XCTAssertEqual(MailHeaderMetrics.topPadding(titleBarInset: band) + MailHeaderMetrics.controlSize / 2, band / 2,
                       "on the headers' controls row")
        XCTAssertLessThan(origins[2].x + size.width, MailHeaderMetrics.firstControlX)
    }
    #endif
}

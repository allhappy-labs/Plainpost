import SwiftUI
import XCTest
#if os(macOS)
import AppKit
#endif
@_spi(DesignPreview) @testable import PlainpostUI

final class HintStripTests: XCTestCase {
    private let reader = MailboxWorkspaceRoute.reader(messageID: "m", returnContext: .mailbox(destination: .smartInbox))
    private let list = MailboxWorkspaceRoute.list(.mailbox(destination: .smartInbox))

    /// ↩ in a conversation with no one else on it is Reply, and the footer says so.
    func testReturnHintSaysWhatItDoes() {
        XCTAssertEqual(HintStripContent.hints(for: .conversation, replyGoesToAll: true).map(\.title),
                       ["Done", "Remind", "Trash", "Reply all", "Reply", "Command"])
        XCTAssertEqual(HintStripContent.hints(for: .conversation, replyGoesToAll: false).map(\.title),
                       ["Done", "Remind", "Trash", "Reply", "Command"])
    }

    func testListAndConversationHints() {
        XCTAssertEqual(HintStripContent.hints(for: .list).map(\.keys), ["E", "H", "⌫", "!", "S", "C", "/", "⌘K"])
        XCTAssertEqual(HintStripContent.hints(for: .list).map(\.title),
                       ["Done", "Remind", "Trash", "Spam", "Star", "Compose", "Search", "Command"])
        XCTAssertEqual(HintStripContent.hints(for: .conversation).map(\.keys), ["E", "H", "⌫", "↩", "R", "⌘K"])
        XCTAssertEqual(HintStripContent.hints(for: .conversation).map(\.title),
                       ["Done", "Remind", "Trash", "Reply all", "Reply", "Command"])
    }

    /// Agent Approvals has no mail keys: its strip names what works there, not E Done and H Remind.
    func testApprovalsHintsNameItsOwnKeys() {
        XCTAssertEqual(HintStripContent.context(route: list, isCalendar: false, composeFocused: false, askFocused: false,
                                                isApprovals: true), .approvals)
        XCTAssertEqual(HintStripContent.hints(for: .approvals).map(\.keys), ["↑↓", "⌘↩", "⌘K"])
    }

    func testEveryContextHasHintsWithTitles() {
        for context in [HintContext.list, .conversation, .compose, .ask, .calendar, .calendarForm] {
            let hints = HintStripContent.hints(for: context)
            XCTAssertFalse(hints.isEmpty)
            XCTAssertTrue(hints.allSatisfy { !$0.keys.isEmpty && !$0.title.isEmpty })
        }
    }

    func testComposeRowCopiesComposeActionTitles() {
        XCTAssertEqual(HintStripContent.hints(for: .compose), [
            ShortcutHint(keys: "⌘↩", title: "Send"),
            ShortcutHint(keys: "⇧⌘↩", title: "Send & Done"),
            ShortcutHint(keys: "⌘J", title: "AI"),
            ShortcutHint(keys: "⇧⌘,", title: "Discard"),
        ])
    }

    func testComposeHintRow() {
        XCTAssertEqual(HintStripContent.hints(for: .compose, aiAvailable: false).map(\.title),
                       ["Send", "Send & Done", "Discard"], "no AI hint with AI off")
    }

    func testAskRowHints() {
        XCTAssertEqual(HintStripContent.hints(for: .ask).map(\.keys), ["↩", "⌘⌥0", "⇧⌘J"])
        XCTAssertEqual(HintStripContent.hints(for: .ask).map(\.title), ["Send", "Hide panel", "New chat"])
    }

    func testComposeFocusWinsOverRoute() {
        XCTAssertEqual(HintStripContent.context(route: reader, isCalendar: false,
                                                composeFocused: true, askFocused: true), .compose)
    }

    func testAskFocusWinsOverList() {
        XCTAssertEqual(HintStripContent.context(route: list, isCalendar: false,
                                                composeFocused: false, askFocused: true), .ask)
    }

    func testCalendarHints() {
        let hints = HintStripContent.hints(for: .calendar)
        XCTAssertEqual(hints.map(\.keys), ["C", "T", "J/K", "D/3/W/M/A", "⌘K"])
        XCTAssertEqual(hints.map(\.title), ["New event", "Today", "Next/Previous", "Views", "Command"])
    }

    /// Reminders and Scheduled are mail lists: no calendar keys, and no E or H without a conversation.
    func testRemindersAndScheduledShowListKeysWithoutConversationKeys() {
        XCTAssertEqual(HintStripContent.context(route: list, isCalendar: false, composeFocused: false, askFocused: false,
                                                isUtilityList: true), .utilityList)
        XCTAssertEqual(HintStripContent.hints(for: .utilityList).map(\.keys), ["C", "/", "⌘K"])
    }

    func testCalendarWithoutAWeekOffersNoWeekKeys() {
        XCTAssertEqual(HintStripContent.context(route: list, isCalendar: true, composeFocused: false, askFocused: false, calendarHasWeek: false), .calendarUnavailable)
        XCTAssertEqual(HintStripContent.hints(for: .calendarUnavailable).map(\.keys), ["⌘K"])
    }

    func testCalendarFormHints() {
        let hints = HintStripContent.hints(for: .calendarForm)
        XCTAssertEqual(hints.map(\.keys), ["⌘↩", "esc", "⌘K"])
        XCTAssertEqual(hints.map(\.title), ["Save event", "Cancel", "More"])
        for calendar in [true, false] {
            XCTAssertEqual(HintStripContent.context(route: list, isCalendar: calendar, composeFocused: false, askFocused: true, calendarFormOpen: true), .calendarForm)
        }
        XCTAssertEqual(HintStripContent.context(route: list, isCalendar: true, composeFocused: true, askFocused: false, calendarFormOpen: true), .compose)
    }

    func testCalendarContext() {
        XCTAssertEqual(HintStripContent.context(route: list, isCalendar: true,
                                                composeFocused: false, askFocused: false), .calendar)
    }

    func testRouteContexts() {
        XCTAssertEqual(HintStripContent.context(route: list, isCalendar: false,
                                                composeFocused: false, askFocused: false), .list)
        XCTAssertEqual(HintStripContent.context(route: reader, isCalendar: false,
                                                composeFocused: false, askFocused: false), .conversation)
    }

    func testStripAccessibilityIdentifier() throws {
        let source = try String(contentsOf: URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Sources/PlainpostUI/Shell/HintStrip.swift"), encoding: .utf8)
        XCTAssertTrue(source.contains(".accessibilityIdentifier(\"hintStrip\")"))
    }

    #if os(macOS)
    @MainActor
    func testComposeFocusPostsChangeNotification() {
        let id = UUID()
        var posts = 0
        let token = NotificationCenter.default.addObserver(
            forName: ComposeCommandRouting.focusDidChange, object: nil, queue: nil
        ) { _ in posts += 1 }
        defer { NotificationCenter.default.removeObserver(token) }
        ComposeCommandRouting.register(id) {}
        XCTAssertTrue(ComposeCommandRouting.isComposeFocused)
        ComposeCommandRouting.unregister(id)
        XCTAssertFalse(ComposeCommandRouting.isComposeFocused)
        XCTAssertEqual(posts, 2)
    }
    #endif

    func testRootShowsStripAndHandlesToggle() throws {
        let root = try String(contentsOf: URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Sources/PlainpostUI/PlainpostRootView.swift"), encoding: .utf8)
        XCTAssertTrue(root.contains("HintStripContent.visibleStorageKey"))
        XCTAssertTrue(root.contains(".safeAreaInset(edge: .bottom, spacing: 0) { hintStripInset }"))
        // The View menu sets the app-wide setting itself; the window has no command to handle.
        XCTAssertFalse(root.contains("hintStripVisible.toggle()"))
    }

    /// While conversations are selected the selection bar takes the strip's place in the list
    /// (both inset sites go through `hintStripInset`), even with the hints hidden; Esc in the
    /// list clears the selection.
    func testSelectionBarReplacesTheStripWhileASelectionExists() throws {
        let root = try String(contentsOf: URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Sources/PlainpostUI/PlainpostRootView.swift"), encoding: .utf8)
        XCTAssertEqual(root.components(separatedBy: ".safeAreaInset(edge: .bottom, spacing: 0) { hintStripInset }").count - 1, 2)
        XCTAssertTrue(root.contains("""
                if let selectionBarModel {
                    MailSelectionBar(model: selectionBarModel, perform: performSelectionBarAction, clear: mailbox.clearSelection)
                } else if hintStripVisible || hintStripStatus != nil || tutorial.line != nil {
                    HintStrip(
                        hints: hintStripVisible ? hintStripHints : [], statusLine: hintStripStatus, coach: tutorial.line,
                        onContinue: tutorial.continueTour, onEndTour: tutorial.end
                    )
                }
        """))
        XCTAssertTrue(root.contains("hintStripVisible || showsSelectionBar || hintStripStatus != nil || tutorial.line != nil"),
                      "toasts clear the bar too")
        XCTAssertTrue(root.contains("""
                    if mailKeyFocus == .list, !mailbox.selection.isEmpty {
                        mailbox.clearSelection()
                        return
                    }
                    if mailKeyFocus == .reader { mailbox.returnToList() }
        """))
        // E in the list moves the focus as part of the action, so Undo brings it back.
        XCTAssertTrue(root.contains(".archive, messageID: messageID, isMute: isMute, onUndo: onUndo, navigateAfter: selectNext"))
        let bar = try String(contentsOf: URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Sources/PlainpostUI/Shell/MailSelectionBar.swift"), encoding: .utf8)
        XCTAssertTrue(bar.contains("static let barIdentifier = \"mail.selection.bar\""))
        XCTAssertTrue(bar.contains(".accessibilityIdentifier(action.identifier)"))
        XCTAssertTrue(root.contains("""
                            mailbox.reportListRows(
                                items, isLoading: isListLoading,
                                settledEmpty: !isListLoading && items.isEmpty && !hasMore
                            )
        """), "list reports reconcile the selection, and a settled empty list clears it")
    }

    /// The status sits at the strip's trailing end; with the hints hidden (Settings › General)
    /// the strip still shows for the status alone, and VoiceOver reads it.
    func testHintStripShowsStatusWhenHintsHidden() throws {
        let root = try String(contentsOf: URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Sources/PlainpostUI/PlainpostRootView.swift"), encoding: .utf8)
        XCTAssertTrue(root.contains("bulkCommit: messageActions.shownBulkCommitStatus, activities: activity.activities"),
                      "the held status line (shownBulkCommitStatus) leads the strip")
        XCTAssertEqual(HintStrip(hints: [], statusLine: "Updating…").accessibilityText, "Updating…")
        XCTAssertEqual(
            HintStrip(hints: [ShortcutHint(keys: "E", title: "Done")], statusLine: "Updating 1,240 of 8,300").accessibilityText,
            "E Done, Updating 1,240 of 8,300"
        )
        XCTAssertEqual(HintStrip(hints: [ShortcutHint(keys: "E", title: "Done")]).accessibilityText, "E Done")
    }

    #if os(macOS)
    /// The tour's coaching line takes the hints' place, keeps the status, and shows with the
    /// hints hidden too.
    @MainActor
    func testCoachLineReplacesHintsAndShowsWhenHidden() async throws {
        let line = TutorialCoachLine(text: "Hit E to mark Done.", keys: ["E"], showsContinue: false)
        let strip = HintStrip(hints: [ShortcutHint(keys: "C", title: "Compose")], statusLine: "Updating 1,240 of 8,300", coach: line)
        XCTAssertEqual(strip.accessibilityText, "Hit E to mark Done., Updating 1,240 of 8,300")
        let hosted = AcceptanceHost(VStack { Spacer(); strip }, size: NSSize(width: 700, height: 120))
        defer { hosted.close() }
        let found = await hosted.waitFor(seconds: 4) { elements in
            elements.contains { HostedAX.identifier($0) == "hintStrip.coach" }
        }
        XCTAssertTrue(found, hosted.axDump().joined(separator: "\n"))
        let dump = hosted.axDump().joined(separator: "\n")
        XCTAssertFalse(dump.contains("Compose"), "the hints give way")
        XCTAssertTrue(dump.contains("Updating 1,240 of 8,300"), dump)

        let root = try String(contentsOf: URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Sources/PlainpostUI/PlainpostRootView.swift"), encoding: .utf8)
        XCTAssertTrue(root.contains("} else if hintStripVisible || hintStripStatus != nil || tutorial.line != nil {"),
                      "with the hints hidden the coach still shows")
    }
    #endif

    #if os(macOS)
    @MainActor
    func testHostedStripShowsTheStatusAlone() async throws {
        let hosted = AcceptanceHost(
            VStack { Spacer(); HintStrip(hints: [], statusLine: "Updating 1,240 of 8,300") },
            size: NSSize(width: 600, height: 120)
        )
        defer { hosted.close() }
        let found = await hosted.waitFor(seconds: 4) { elements in
            elements.contains { HostedAX.identifier($0) == "hintStrip" }
        }
        XCTAssertTrue(found, hosted.axDump().joined(separator: "\n"))
        XCTAssertTrue(hosted.texts(identifier: "hintStrip").contains("Updating 1,240 of 8,300"), hosted.axDump().joined(separator: "\n"))
    }
    #endif

    func testHintStripAlwaysShowsH() {
        for context in [HintContext.list, .conversation] {
            XCTAssertTrue(HintStripContent.hints(for: context).contains(ShortcutHint(keys: "H", title: "Remind")))
        }
    }

    /// The floating drawer's own keys while it is open (r8: the strip went blank under it), and
    /// it wins over every other place, since the drawer has the keys then.
    func testDrawerHintsWhileTheDrawerIsOpen() {
        XCTAssertEqual(HintStripContent.hints(for: .drawer), [
            ShortcutHint(keys: "↑↓", title: "Move"),
            ShortcutHint(keys: "↩", title: "Open"),
            ShortcutHint(keys: "Esc", title: "Close"),
        ])
        XCTAssertEqual(HintStripContent.context(route: reader, isCalendar: false, composeFocused: true, askFocused: true,
                                                searchOpen: true, drawerOpen: true), .drawer)
        XCTAssertEqual(HintStripContent.context(route: list, isCalendar: false, composeFocused: false, askFocused: false,
                                                drawerOpen: false), .list)
    }
}

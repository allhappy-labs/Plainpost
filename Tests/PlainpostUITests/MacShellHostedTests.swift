#if os(macOS)
import AppKit
import Combine
import PlainpostCore
@testable import PlainpostUI
import SwiftUI
import XCTest

/// The shell's sidebar column, hosted in a real split view: its width follows the drawer's pin.
@MainActor
final class MacShellHostedTests: XCTestCase {
    @MainActor final class Model: ObservableObject {
        @Published var pinned = true
    }

    private struct Host: View {
        @ObservedObject var model: Model
        var body: some View {
            let layout = MailShellLayout.resolve(windowWidth: 1_300, drawerPinned: model.pinned, rightPanelWidth: nil)
            NavigationSplitView {
                MailShellSidebar(
                    layout: layout,
                    rail: MailRail(selection: .mail, select: { _ in }),
                    drawer: Text("Folders")
                )
            } detail: {
                Text("Mail")
            }
        }
    }

    func testSidebarColumnWidthFollowsPinnedState() async throws {
        let model = Model()
        let host = NSHostingView(rootView: Host(model: model))
        let window = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 1_300, height: 700),
                              styleMask: [.titled, .resizable, .fullSizeContentView],
                              backing: .buffered, defer: false)
        window.isReleasedWhenClosed = false
        window.contentView = host
        window.orderFront(nil)
        defer { window.close() }
        for _ in 0..<20 { try await Task.sleep(for: .milliseconds(30)) }
        let split = try XCTUnwrap(Self.splitViews(in: host).first)
        XCTAssertEqual(split.arrangedSubviews[0].frame.width, 272, accuracy: 1, "pinned: rail and drawer")

        model.pinned = false
        for _ in 0..<20 { try await Task.sleep(for: .milliseconds(30)) }
        XCTAssertEqual(split.arrangedSubviews[0].frame.width, 52, accuracy: 1, "unpinned: only the rail")

        model.pinned = true
        for _ in 0..<20 { try await Task.sleep(for: .milliseconds(30)) }
        XCTAssertEqual(split.arrangedSubviews[0].frame.width, 272, accuracy: 1, "pinned again")
        // The rail column can't be dragged narrower or collapsed.
        let item = try XCTUnwrap((split.delegate as? NSSplitViewController)?.splitViewItems.first)
        XCTAssertEqual(item.minimumThickness, 272)
        XCTAssertEqual(item.maximumThickness, 272)
        XCTAssertFalse(item.canCollapse)

        // The system's View > Show/Hide Sidebar (toggleSidebar:, ⌃⌘S) is disabled and can't hide
        // the rail.
        let controller = try XCTUnwrap(split.delegate as? NSSplitViewController)
        let menuItem = NSMenuItem(title: "Hide Sidebar", action: #selector(NSSplitViewController.toggleSidebar(_:)), keyEquivalent: "")
        XCTAssertFalse(controller.validateUserInterfaceItem(menuItem))
        controller.toggleSidebar(nil)
        for _ in 0..<20 { try await Task.sleep(for: .milliseconds(30)) }
        XCTAssertFalse(item.isCollapsed)
        XCTAssertEqual(split.arrangedSubviews[0].frame.width, 272, accuracy: 1, "toggleSidebar leaves the rail and drawer")
    }

    /// The list header and the conversation header under the open right panel, as the window
    /// stacks them over the work area.
    private struct HeadersUnderPanel: View {
        var body: some View {
            VStack(spacing: 0) {
                MailListHeader(
                    tabs: MailListHeaderModel.splitTabs([
                        InboxSplitTab(id: .important, title: "Important", unreadCount: 162),
                        InboxSplitTab(id: InboxSplitID("newsletters"), title: "Newsletters", unreadCount: 149),
                        InboxSplitTab(id: InboxSplitID("updates"), title: "Updates", unreadCount: 0),
                    ]),
                    selectedTabID: "important", showsDrawerButton: false, toggleDrawer: {}, selectTab: { _ in },
                    onNewSplit: {}, onSplitSettings: {}
                )
                ConversationHeader(
                    subject: String(repeating: "A long subject that runs on ", count: 6),
                    categoryBadge: MailCategoryBadge(label: "Personal"),
                    bar: .macDefaults,
                    moreMenu: { Text("Reply") }, perform: { _ in }
                )
                Spacer(minLength: 0)
            }
            .askMailSidePanel(isPresented: true) { Text("Ask Mail") }
        }
    }

    /// The panel covers the trailing side of the work area; the headers' controls stay clear of it.
    func testHeaderActionsStayLeftOfTheOpenRightPanel() async throws {
        let width: CGFloat = 1_000
        let hosted = AcceptanceHost(HeadersUnderPanel(), size: NSSize(width: width, height: 500))
        defer { hosted.close() }
        let found = await hosted.waitFor(seconds: 4) { elements in
            ["conversation.action.more", "mail.listHeader.settings", "mail.listHeader.newSplit", "mail.listHeader.tab.2"].allSatisfy { id in
                elements.contains { HostedAX.identifier($0) == id }
            }
        }
        XCTAssertTrue(found, hosted.axDump().joined(separator: "\n"))
        let stored = UserDefaults.standard.object(forKey: AskMailPanelLayout.widthDefaultsKey) as? Double
        let panelWidth = AskMailPanelLayout.clamped(CGFloat(stored ?? Double(AskMailPanelLayout.defaultWidth)))
        let content = hosted.window.convertToScreen(hosted.hostingView.convert(hosted.hostingView.bounds, to: nil))
        let panelLeading = content.maxX - panelWidth
        for id in ["conversation.action.done", "conversation.action.more", "mail.listHeader.settings", "mail.listHeader.newSplit"] {
            let frame = try hosted.frame(identifier: id)
            XCTAssertGreaterThan(frame.width, 0, id)
            XCTAssertLessThanOrEqual(frame.maxX, panelLeading + 0.5, "\(id) at \(frame) is under the panel from \(panelLeading)")
        }
        // The long subject gives way; the actions keep their full size.
        let archive = try hosted.frame(identifier: "conversation.action.done")
        XCTAssertEqual(archive.width, 28, accuracy: 2)
    }

    /// Seven split tabs in the narrowest list (360 pt), the last one selected.
    private struct CrowdedHeader: View {
        var body: some View {
            VStack(spacing: 0) {
                MailListHeader(
                    tabs: MailListHeaderModel.splitTabs([
                        InboxSplitTab(id: .important, title: "Important", unreadCount: 162),
                        InboxSplitTab(id: InboxSplitID("notifications"), title: "Notifications", unreadCount: 31),
                        InboxSplitTab(id: InboxSplitID("newsletters"), title: "Newsletters", unreadCount: 149),
                        InboxSplitTab(id: InboxSplitID("updates"), title: "Updates", unreadCount: 0),
                        InboxSplitTab(id: InboxSplitID("receipts"), title: "Receipts", unreadCount: 4),
                        InboxSplitTab(id: InboxSplitID("travel"), title: "Travel", unreadCount: 2),
                        InboxSplitTab(id: InboxSplitID("social"), title: "Social", unreadCount: 12),
                    ]),
                    selectedTabID: "social", showsDrawerButton: true, toggleDrawer: {}, selectTab: { _ in },
                    onNewSplit: {}, onSplitSettings: {}
                )
                Spacer(minLength: 0)
            }
        }
    }

    /// At the narrowest list the tabs truncate, then collapse into More; none runs under + or
    /// ⚙, and the selected one stays in view.
    func testCrowdedTabsCollapseIntoMoreAtTheNarrowestList() async throws {
        let hosted = AcceptanceHost(CrowdedHeader(), size: NSSize(width: PlainpostTokens.Shell.minimumListWidth, height: 200))
        defer { hosted.close() }
        let found = await hosted.waitFor(seconds: 4) { elements in
            ["mail.listHeader.more", "mail.listHeader.tab.6", "mail.listHeader.newSplit"].allSatisfy { id in
                elements.contains { HostedAX.identifier($0) == id }
            }
        }
        XCTAssertTrue(found, hosted.axDump().joined(separator: "\n"))
        await hosted.settle()
        let plus = try hosted.frame(identifier: "mail.listHeader.newSplit")
        let gear = try hosted.frame(identifier: "mail.listHeader.settings")
        let more = try hosted.frame(identifier: "mail.listHeader.more")
        let selected = try hosted.frame(identifier: "mail.listHeader.tab.6")
        XCTAssertGreaterThan(selected.width, 20, "the selected tab is visible: \(selected)")
        XCTAssertLessThanOrEqual(more.maxX, plus.minX + 0.5, "More \(more) runs under + \(plus)")
        let tabs = (0..<7).compactMap { try? hosted.frame(identifier: "mail.listHeader.tab.\($0)") }
        XCTAssertLessThan(tabs.count, 7, "some tabs moved to More")
        for frame in tabs + [more] {
            XCTAssertLessThanOrEqual(frame.maxX, plus.minX + 0.5, "\(frame) runs under + \(plus)")
            XCTAssertLessThanOrEqual(frame.maxX, gear.minX + 0.5, "\(frame) runs under ⚙ \(gear)")
        }
        let ordered: [NSRect] = (tabs + [more]).sorted { $0.minX < $1.minX }
        for index in ordered.indices.dropLast() {
            let a = ordered[index], b = ordered[index + 1]
            XCTAssertLessThanOrEqual(a.maxX, b.minX + 0.5, "tabs overlap: \(a) and \(b)")
        }
    }

    /// An empty split says it is done, with no art; while the first sync runs the list shows
    /// skeleton rows, which VoiceOver reads as loading.
    func testEmptySplitAndSkeletonInTheList() async throws {
        let empty = AcceptanceHost(MailListEmptyState(splitTitle: "Newsletters"), size: NSSize(width: 420, height: 400))
        let found = await empty.waitFor(seconds: 4) { elements in
            elements.contains { HostedAX.identifier($0) == "mail.list.empty" }
        }
        XCTAssertTrue(found, empty.axDump().joined(separator: "\n"))
        let texts = empty.allTexts()
        XCTAssertTrue(texts.contains("You're all done"), texts.joined(separator: " | "))
        XCTAssertTrue(texts.contains("Nothing in Newsletters"), texts.joined(separator: " | "))
        empty.close()

        let skeleton = AcceptanceHost(MailListSkeletonRows(), size: NSSize(width: 420, height: 600))
        defer { skeleton.close() }
        let shows = await skeleton.waitFor(seconds: 4) { elements in
            elements.contains { HostedAX.identifier($0) == "mail.list.skeleton" }
        }
        XCTAssertTrue(shows, skeleton.axDump().joined(separator: "\n"))
        XCTAssertTrue(skeleton.texts(identifier: "mail.list.skeleton").contains("Loading mail"),
                      skeleton.axDump().joined(separator: "\n"))
    }

    static func splitViews(in view: NSView) -> [NSSplitView] {
        if let split = view as? NSSplitView { return [split] }
        return view.subviews.flatMap { splitViews(in: $0) }
    }
}
#endif

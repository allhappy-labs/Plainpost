#if os(macOS)
import AppKit
import PlainpostCore
@testable import PlainpostUI
import SwiftUI
import XCTest

/// The mail list's rows take the height of the layout the list's width calls for, including
/// after Ask Mail opens beside it and the list narrows. Rows further down are measured as they
/// scroll in.
@MainActor
final class MailboxRowHeightHostedTests: XCTestCase {
    /// The list as the Mac window hosts it: the real list column beside the sidebar of a split
    /// view, with the Ask Mail side panel opening over it.
    private struct Host: View {
        let viewModel: InboxViewModel
        @State private var inspector = false
        var body: some View {
            NavigationSplitView {
                Text("Sidebar")
            } detail: {
                // The real list column, as the Mac window shows it.
                MailMessageListColumn(
                    viewModel: viewModel, destination: .smartInbox,
                    searchQuery: "",
                    selectedMessageID: .constant(nil), mailActions: .preview(), performMessageAction: { _, _ in },
                    isLoadingMore: false, loadMore: {}, disabledMailboxSync: nil, enableMailboxSync: {}
                )
                .askMailSidePanel(isPresented: inspector) { Text("Ask Mail") }
            }
            .onAppear { DispatchQueue.main.asyncAfter(deadline: .now() + 1.0) { inspector = true } }
        }
    }

    @MainActor static func inbox(_ rows: [MessageRowModel]) -> InboxViewModel {
        let preview = InboxViewModel.designPreview()
        return InboxViewModel(chrome: preview.chrome, sidebarItems: preview.sidebarItems,
                              classicRows: rows, selectedThread: preview.selectedThread, aiIndexStatus: preview.aiIndexStatus,
                              accountIdentity: preview.accountIdentity)
    }

    func testRowsTakeTheNarrowHeightAfterAskMailOpens() async throws {
        let rows = (0..<300).map { index in
            MessageRowModel(id: "m\(index)", sender: "sender\(index)@example.com", subject: "Subject \(index)",
                            preview: "Preview \(index)", category: .personal, categoryLabel: "Personal", isUnread: true,
                            isPinned: false, dateLabel: "10:00", actions: [])
        }
        let host = NSHostingView(rootView: Host(viewModel: Self.inbox(rows)))
        let window = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 1_300, height: 700), styleMask: [.titled, .resizable],
                              backing: .buffered, defer: false)
        window.isReleasedWhenClosed = false
        window.contentView = host
        window.orderFront(nil)
        for _ in 0..<22 { try await Task.sleep(for: .milliseconds(30)) }
        let before = try XCTUnwrap(Self.tables(in: host).first)
        let clip = try XCTUnwrap(before.enclosingScrollView?.contentView)
        clip.scroll(to: NSPoint(x: 0, y: before.rect(ofRow: 22).minY))
        before.enclosingScrollView?.reflectScrolledClipView(clip)
        for _ in 0..<4 { try await Task.sleep(for: .milliseconds(30)) }
        let firstBefore = before.rows(in: before.visibleRect).location
        XCTAssertTrue((21...23).contains(firstBefore), "scrolled down before Ask Mail opens, not \(firstBefore)")
        let widthBefore = before.bounds.width
        for _ in 0..<60 { try await Task.sleep(for: .milliseconds(30)) }
        let table = try XCTUnwrap(Self.tables(in: host).first)
        // The panel covers the list; the list keeps its size, so the toolbar over it stays still.
        XCTAssertEqual(table.bounds.width, widthBefore, accuracy: 1)
        let visible = table.rows(in: table.visibleRect)
        let heights = (visible.location..<(visible.location + visible.length)).map { table.rect(ofRow: $0).height }.filter { $0 > 40 }
        let firstVisible = visible.location
        XCTAssertTrue(table === before, "the same table: making the list afresh mid-resize crashed SwiftUI")
        XCTAssertLessThan(table.bounds.width - AskMailPanelLayout.defaultWidth, MailboxListWidthClass.boundary,
                          "the rows' width calls for the narrow layout")
        XCTAssertFalse(heights.isEmpty)
        XCTAssertTrue(heights.allSatisfy { $0 >= MailboxListMetrics.narrow.fixedRowHeight }, "the rows on screen: \(heights)")
        XCTAssertTrue(abs(firstVisible - firstBefore) <= 1, "the list stays where it was scrolled to: \(firstBefore), now \(firstVisible)")
        window.close()
    }

    private struct WideHost: View {
        let viewModel: InboxViewModel
        let selected: String?
        var body: some View {
            MailMessageListColumn(
                viewModel: viewModel, destination: .smartInbox,
                searchQuery: "",
                selectedMessageID: .constant(selected), mailActions: .preview(), performMessageAction: { _, _ in },
                isLoadingMore: false, loadMore: {}, disabledMailboxSync: nil, enableMailboxSync: {}
            )
        }
    }

    private func hostWide(selected: String?) async throws -> (NSWindow, NSTableView) {
        let rows = (0..<20).map { index in
            MessageRowModel(id: "m\(index)", sender: "sender\(index)@example.com", subject: "Subject \(index)",
                            preview: "Preview \(index)", category: .personal, categoryLabel: "Personal", isUnread: true,
                            isPinned: false, dateLabel: "10:00", actions: [])
        }
        let host = NSHostingView(rootView: WideHost(viewModel: Self.inbox(rows), selected: selected))
        let window = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 1_300, height: 700), styleMask: [.titled, .resizable],
                              backing: .buffered, defer: false)
        window.isReleasedWhenClosed = false
        window.contentView = host
        window.orderFront(nil)
        for _ in 0..<20 { try await Task.sleep(for: .milliseconds(30)) }
        return (window, try XCTUnwrap(Self.tables(in: host).first))
    }

    func testWideRowsMeasureTheDenseHeight() async throws {
        let (window, table) = try await hostWide(selected: nil)
        let visible = table.rows(in: table.visibleRect)
        let heights = (visible.location..<(visible.location + visible.length)).map { table.rect(ofRow: $0).height }
        XCTAssertTrue(heights.contains { abs($0 - MailboxListMetrics.wide.fixedRowHeight) <= 1 },
                      "a wide message row is 36pt tall: \(heights)")
        window.close()
    }

    func testListHidesTheNativeSelectionHighlight() async throws {
        let (window, table) = try await hostWide(selected: "m1")
        XCTAssertEqual(table.selectionHighlightStyle, .none, "only the accent fill and bar show selection")
        window.close()
    }

    /// A row's lines fit in its fixed height in both layouts, with the longest subject and
    /// preview and the priority and action signals showing; the narrow row's three lines overflowed.
    func testRowLinesFitTheFixedRowHeight() {
        let row = MessageRowModel(
            id: "m", sender: "a.very.long.sender.address@example.com",
            subject: String(repeating: "A subject that goes on ", count: 8),
            preview: String(repeating: "A preview that goes on ", count: 12), category: .personal,
            categoryLabel: "Personal", isUnread: true, isPinned: false, dateLabel: "10:00", actions: []
        )
        let identity = MailSenderIdentity(sender: row.sender, displayName: "Ada Lovelace")
        for (widthClass, width) in [(MailboxListWidthClass.narrow, CGFloat(420)), (.wide, 1_100)] {
            let lines = MailboxRowLines(
                row: row, senderIdentity: identity, widthClass: widthClass,
                signals: SmartInboxSignalSet(priority: .high, requiresAction: true), selected: false, showsReadState: true
            )
            let host = NSHostingView(rootView: lines.frame(width: width))
            let height = host.fittingSize.height
            let rowHeight = MailboxListMetrics.resolve(widthClass).fixedRowHeight
            XCTAssertGreaterThan(height, 0, "\(widthClass)")
            XCTAssertLessThanOrEqual(height, rowHeight, "\(widthClass): the lines need \(height)pt of a \(rowHeight)pt row")
        }
    }

    static func tables(in view: NSView) -> [NSTableView] {
        (view as? NSTableView).map { [$0] } ?? view.subviews.flatMap(tables)
    }

    /// The column redraws for what it shows, not for every window update (Ask Mail opening):
    /// columns that differ only in their actions compare equal.
    func testTheColumnComparesByWhatItShows() {
        let rows = (0..<3).map { index in
            MessageRowModel(id: "m\(index)", sender: "s@example.com", subject: "S", preview: "P", category: .personal,
                            categoryLabel: "Personal", isUnread: true, isPinned: false, dateLabel: "10:00", actions: [])
        }
        let actions = InboxMailActionViewModel.preview()
        let labels = MessageLabelActions.preview()
        let focus = MailboxRowQuickActionFocusCoordinator()
        func column(_ viewModel: InboxViewModel, selected: String? = nil, loading: Bool = false,
                    onLoad: @escaping () -> Void = {}) -> MailMessageListColumn {
            MailMessageListColumn(
                viewModel: viewModel, destination: .smartInbox,
                searchQuery: "", selectedMessageID: .constant(selected), mailActions: actions, labelActions: labels,
                quickActionFocus: focus, performMessageAction: { _, _ in }, isLoadingMore: loading, loadMore: onLoad,
                disabledMailboxSync: nil, enableMailboxSync: {})
        }
        let inbox = Self.inbox(rows)
        XCTAssertEqual(column(inbox), column(inbox, onLoad: { print("another closure") }))
        XCTAssertNotEqual(column(inbox), column(Self.inbox(Array(rows.prefix(2)))))
        XCTAssertNotEqual(column(inbox), column(inbox, selected: "m1"))
        XCTAssertNotEqual(column(inbox), column(inbox, loading: true))
    }
}
#endif

#if os(macOS)
import AppKit
import PlainpostCore
import SwiftUI
import XCTest
@_spi(DesignPreview) @testable import PlainpostUI

/// The Mac's bulk path end to end in a hosted window: rows selected in the list, the bar's
/// buttons pressed, the shared executor (`MailSelectionExecutor`) deciding, and the mail
/// backend getting what the iPhone's bar sends for the same rows.
@MainActor
final class MailSelectionBulkHostedTests: XCTestCase {
    typealias AX = HostedAX

    private actor Recorder: InboxMailActionHandling {
        private(set) var calls: [String] = []
        func perform(_ action: InboxMailAction, messageID: MessageID) async throws -> InboxMailActionResult {
            try await perform(action, messageID: messageID, shownIn: nil)
        }
        func perform(_ action: InboxMailAction, messageID: MessageID, shownIn mailboxPath: String?) async throws -> InboxMailActionResult {
            calls.append("\(action) \(messageID.rawValue)")
            return InboxMailActionResult(messageID: messageID, action: action)
        }
    }

    private static let rows: [MessageRowModel] = (0..<4).map { index in
        MessageRowModel(
            id: "bulk-\(index)", sender: "Nadia Rieben", subject: "Bulk note \(index)", preview: "Note \(index)",
            category: .personal, categoryLabel: "Personal", isUnread: false, isPinned: false, dateLabel: "Jul \(index + 1)",
            sentAt: Date(timeIntervalSince1970: 1_784_000_000 - Double(index) * 3_600),
            actions: MessageRowActionModel.defaultActions(isUnread: false), threadMessageCount: 1
        )
    }

    private static func inbox() -> InboxViewModel {
        let preview = InboxViewModel.designPreview()
        return InboxViewModel(
            chrome: preview.chrome, sidebarItems: preview.sidebarItems, classicRows: rows,
            selectedThread: preview.selectedThread, aiIndexStatus: preview.aiIndexStatus, accountIdentity: preview.accountIdentity
        )
    }

    func testTheBarRunsTheSharedExecutorOnTheSelection() async throws {
        _ = NSApplication.shared.perform(
            NSSelectorFromString("accessibilitySetValue:forAttribute:"), with: NSNumber(value: true), with: "AXEnhancedUserInterface"
        )
        let recorder = Recorder()
        let session = MailSession.make(
            viewModel: Self.inbox(), inboxMailActions: InboxMailActionViewModel(handler: recorder),
            viewModelProvider: { _ in await MainActor.run { Self.inbox() } }
        )
        session.mailbox.setDestination(.allInboxes)
        let size = NSSize(width: 1_440, height: 900)
        let host = NSHostingView(rootView: PlainpostRootView(session: session, inputs: PlainpostRootView.Inputs())
            .frame(width: size.width, height: size.height))
        let window = NSWindow(contentRect: NSRect(origin: NSPoint(x: 40, y: 40), size: size),
                              styleMask: [.titled, .closable, .resizable, .fullSizeContentView], backing: .buffered, defer: false)
        window.animationBehavior = .none
        window.isReleasedWhenClosed = false
        window.contentView = host
        window.makeKeyAndOrderFront(nil)
        defer { window.orderOut(nil) }

        func element(_ identifier: String) -> NSObject? { AX.elements(window).first { AX.identifier($0) == identifier } }
        func waitUntil(_ what: String, _ condition: () async -> Bool) async throws {
            for _ in 0..<300 {
                if await condition() { return }
                try await Task.sleep(for: .milliseconds(20))
            }
            let ids = AX.elements(window).compactMap(AX.identifier).filter { !$0.isEmpty }
            XCTFail("timed out: \(what)\n\(ids.joined(separator: "\n"))")
            throw CancellationError()
        }
        func press(_ action: MailSelectionAction) async throws {
            try await waitUntil(action.identifier) { element(action.identifier) != nil }
            _ = AX.press(try XCTUnwrap(element(action.identifier)))
        }
        func select(_ ids: [String]) {
            var selection = MailSelection()
            ids.forEach { selection.toggle($0) }
            session.mailbox.selection = selection
        }

        try await waitUntil("the list's rows") { session.mailbox.scrollRuntime.orderedMessageIDs.count == Self.rows.count }
        select(["bulk-0", "bulk-1"])
        try await waitUntil("the bar") { element(MailSelectionAction.barIdentifier) != nil }
        XCTAssertNotNil(element(MailSelectionAction.countIdentifier), "the iPhone's ids")
        XCTAssertNotNil(element(MailSelectionAction.cancelIdentifier))

        // Star: neither is starred, so both get one.
        try await press(.star)
        try await waitUntil("Star") { await recorder.calls.count == 2 }
        let starred = await recorder.calls
        XCTAssertEqual(Set(starred), ["flag bulk-0", "flag bulk-1"])

        // Label: the palette over every selected conversation, not just the focused one.
        try await press(.label)
        try await waitUntil("the label palette") { session.commandSurfaces.labelCommandCenter.isPresented }
        XCTAssertEqual(session.commandSurfaces.labelCommandCenter.context?.messageIDs, ["bulk-0", "bulk-1"])
        XCTAssertEqual(session.commandSurfaces.labelCommandCenter.context?.line, "2 conversations")
        session.commandSurfaces.closeLabels(restoringFocus: false)

        // Done on both, then Trash on another: each row resolved as its swipe would be.
        try await press(.done)
        try await waitUntil("Done") { await recorder.calls.count == 4 }
        let done = await recorder.calls.dropFirst(2)
        XCTAssertEqual(Set(done), ["archive bulk-0", "archive bulk-1"])

        select(["bulk-2"])
        try await press(.trash)
        try await waitUntil("Trash") { await recorder.calls.count == 5 }
        let trashed = await recorder.calls.last
        XCTAssertEqual(trashed, "delete bulk-2")
    }
}
#endif

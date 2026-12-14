#if os(macOS)
import AppKit
import SwiftUI
import XCTest
@testable import PlainpostUI

/// The Mac reader carries the shared message menu on every message's header. The menu's
/// items aren't in the hosted accessibility tree until its NSMenu opens, so the entries are
/// pinned by `MessageMenuModelTests`; both platforms render them through `MessageActionsMenu`.
@MainActor
final class MessageActionsMenuHostedTests: XCTestCase {
    private typealias AX = HostedAX

    func testEveryMessageHeaderHasItsOwnMenu() async throws {
        let thread = InboxViewModel.designPreview().selectedThread
        XCTAssertFalse(thread.messages.isEmpty)
        let entries = MessageMenuModel.entries(for: MessageActionContext(otherRecipientCount: 2))
        let window = hostedWindow(ThreadReaderWorkspace(
            thread: thread, openComposer: {}, selectedMessageID: thread.messages.first?.id,
            messageMenu: MessageMenuProvider(entries: { _ in entries }, perform: { _, _ in })
        ))
        defer { window.orderOut(nil) }
        try await settle()

        let identifiers = Set(AX.elements(window).compactMap(AX.identifier))
        for message in thread.messages {
            XCTAssertTrue(identifiers.contains("conversation.message.menu.\(message.id)"), "no menu on \(message.id)")
        }
    }

    func testAReaderWithoutAMenuProviderShowsNoMenu() async throws {
        let thread = InboxViewModel.designPreview().selectedThread
        let window = hostedWindow(ThreadReaderWorkspace(
            thread: thread, openComposer: {}, selectedMessageID: thread.messages.first?.id
        ))
        defer { window.orderOut(nil) }
        try await settle()

        let identifiers = AX.elements(window).compactMap(AX.identifier)
        XCTAssertFalse(identifiers.contains { $0.hasPrefix("conversation.message.menu.") })
    }

    private func hostedWindow<V: View>(_ view: V) -> NSWindow {
        // SwiftUI publishes its hosted AX tree only for assistive clients.
        _ = NSApplication.shared.perform(
            NSSelectorFromString("accessibilitySetValue:forAttribute:"),
            with: NSNumber(value: true), with: "AXEnhancedUserInterface"
        )
        let host = NSHostingView(rootView: view)
        let window = NSWindow(
            contentRect: NSRect(x: 0, y: 0, width: 1_000, height: 1_400),
            styleMask: [.titled], backing: .buffered, defer: false
        )
        window.contentView = host
        window.makeKeyAndOrderFront(nil)
        host.frame = NSRect(x: 0, y: 0, width: 1_000, height: 1_400)
        host.layoutSubtreeIfNeeded()
        return window
    }

    private func settle() async throws {
        for _ in 0..<10 { try await Task.sleep(for: .milliseconds(20)) }
    }
}
#endif

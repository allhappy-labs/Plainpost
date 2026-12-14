#if os(macOS)
import AppKit
import Foundation
import PlainpostCore
import PlainpostTestSupport
import SwiftUI
import XCTest
@testable import PlainpostDB
@_spi(DesignPreview) @testable import PlainpostUI

/// The Mac window no longer observes what it doesn't draw (#47); the views that draw it do. In a hosted window: the
/// split tabs' counts follow a count change though the window doesn't re-run for it.
@MainActor
final class MacWindowObservationHostedTests: XCTestCase {
    private let account = AccountID("acc")
    private static let actor = Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser)

    private func makeStore() throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("window-observation")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.cacheAccounts([Account(
            id: account, displayName: "Me", email: EmailAddress("me@example.com"),
            imapHost: "imap.example.com", smtpHost: "smtp.example.com"
        )])
        _ = try store.commitIncomingMessage(
            MessageSummary(id: MessageID("alert"), threadID: ThreadID("thr_alert"), from: EmailAddress("noreply@x.com"),
                           subject: "Alert", preview: "", smartCategory: .notification, labels: [], isSeen: false,
                           mailboxPath: "INBOX", isDeleted: false, body: "", sentAt: Date(timeIntervalSince1970: 1)),
            metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
            accountID: account, mailboxPath: "INBOX", uidValidity: 1, uid: 1, notificationEligible: false
        )
        return store
    }

    func testSplitTabCountsFollowTheModelWithoutTheWindowObservingIt() async throws {
        _ = NSApplication.shared.perform(
            NSSelectorFromString("accessibilitySetValue:forAttribute:"), with: NSNumber(value: true), with: "AXEnhancedUserInterface"
        )
        let store = try makeStore()
        let session = MailSession.make(viewModel: .designPreview())
        session.connectSplits(store: store, didWrite: {})
        await session.splits.load(accountFilter: .all)
        session.mailbox.setDestination(.smartInbox)
        XCTAssertTrue(session.mailbox.showsSplitTabs)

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

        func tabTexts() -> [String] {
            HostedAX.elements(window)
                .filter { HostedAX.identifier($0)?.hasPrefix("mail.listHeader.tab.") == true }
                .flatMap(HostedAX.texts)
        }
        func waitUntil(_ what: String, _ condition: () -> Bool) async throws {
            for _ in 0..<300 {
                if condition() { return }
                try await Task.sleep(for: .milliseconds(20))
            }
            XCTFail("timed out: \(what)\n\(tabTexts().joined(separator: " | "))\nmodel: \(session.splits.tabs.map(\.unreadCount))")
            throw CancellationError()
        }

        try await waitUntil("the split tabs") { tabTexts().contains { $0.contains("Notifications") } }
        let unread = tabTexts()
        XCTAssertTrue(unread.contains { $0.contains("1") }, unread.joined(separator: " | "))

        // The notification read: its tab's count goes, and only the tabs observe it. (In the store, so the
        // session's own reloads read the same.)
        _ = try store.markSeen(MessageID("alert"), seen: true, actor: Self.actor)
        await session.splits.load(accountFilter: .all)
        try await waitUntil("the count gone") { tabTexts() != unread && !tabTexts().isEmpty }
        XCTAssertFalse(tabTexts().contains { $0.contains("1") }, tabTexts().joined(separator: " | "))

        // Unread again: the count is back.
        _ = try store.markSeen(MessageID("alert"), seen: false, actor: Self.actor)
        await session.splits.load(accountFilter: .all)
        try await waitUntil("the count back") { tabTexts() == unread }
    }
}
#endif

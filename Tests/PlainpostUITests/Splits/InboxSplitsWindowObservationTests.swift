import Combine
import Foundation
import PlainpostCore
import PlainpostTestSupport
@testable import PlainpostDB
@testable import PlainpostUI
import XCTest

/// The Mac window observes the splits but not their unread counts (#47): an archive changes a count, which only the
/// split tabs show, so it mustn't re-run the window; a split's title or a sender pin does.
@MainActor
final class InboxSplitsWindowObservationTests: XCTestCase {
    private let account = AccountID("acc")

    private func makeStore() throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("splits-window")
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

    func testACountChangeDoesNotPublishButATitleOrPinDoes() async throws {
        let store = try makeStore()
        let splits = InboxSplitsModel(store: store)
        await splits.load(accountFilter: .all)
        let unread = splits.tabs.filter { $0.id != .all }.map(\.unreadCount)
        XCTAssertEqual(unread.reduce(0, +), 1)

        let window = InboxSplitsWindowObservation(splits)
        var windowPublishes = 0
        var splitsPublishes = 0
        let subscriptions = [
            window.objectWillChange.sink { windowPublishes += 1 },
            splits.objectWillChange.sink { splitsPublishes += 1 },
        ]
        defer { subscriptions.forEach { $0.cancel() } }

        // The archive's overlay hides the unread conversation: its tab's count goes to 0.
        await splits.load(accountFilter: .all, overlays: ["alert": OptimisticMailboxOverlay(rowID: "alert", action: .archive)])
        XCTAssertEqual(splits.tabs.map(\.unreadCount).reduce(0, +), 0)
        XCTAssertGreaterThan(splitsPublishes, 0, "the tabs' counts changed")
        XCTAssertEqual(windowPublishes, 0, "only the split tabs draw the counts")

        // A split renamed: the window draws titles (menus, the list's placeholder, Ask Mail's context).
        var renamed = try XCTUnwrap(splits.splits.first)
        renamed.title = "Renamed"
        try splits.save(renamed)
        await splits.settled()
        XCTAssertTrue(splits.tabs.contains { $0.title == "Renamed" })
        XCTAssertGreaterThan(windowPublishes, 0)

        // A sender pinned: the window draws the pins (Move to Split's choices).
        let beforePin = windowPublishes
        try splits.setOverride(.important, for: "noreply@x.com")
        await splits.settled()
        XCTAssertGreaterThan(windowPublishes, beforePin)
    }
}

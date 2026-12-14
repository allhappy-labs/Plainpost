import Foundation
import GRDB
import XCTest
import PlainpostTestSupport
@testable import PlainpostCore
@testable import PlainpostDB
import PlainpostOperations
import PlainpostNodeSeeding

/// What the service's syncs leave in the store for the app's hint strip and first-sync
/// skeleton: a Direct account's IMAP progress (`mailbox_sync_state`), and a Sync Node
/// account's mirror bootstrap.
final class AccountSyncProgressTests: XCTestCase {
    private static let nodeID = "30000000-0000-4000-8000-000000000801"
    private static let logical = String(repeating: "A", count: 43)
    private var store: SQLiteMailStore!
    private let direct = Account(id: AccountID("acc-direct"), displayName: "D", email: EmailAddress("d@example.test"),
                                 imapHost: "imap.example.test", smtpHost: "smtp.example.test")
    private let node = Account(id: AccountID("acc-node"), displayName: "N", email: EmailAddress("n@example.test"),
                               imapHost: "imap.example.test", smtpHost: "smtp.example.test")

    override func setUpWithError() throws {
        let url = SQLiteTestFiles.databaseURL("sync-progress")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.cacheAccounts([direct, node])
        let current = try store.mailSource(accountID: node.id)
        _ = try store.replaceMailSource(
            current.nodeBacked(nodeID: Self.nodeID, logicalMailboxID: Self.logical, providerIdentity: node.email.rawValue),
            expectedGeneration: current.generation
        )
    }

    private func bootstrap(complete: Bool, everComplete: Bool) throws {
        try store.saveNodeMirrorAccountBootstrap(NodeMirrorAccountBootstrap(
            accountID: node.id, nodeID: Self.nodeID, logicalMailboxID: Self.logical, snapshotCursor: complete ? "s1" : "",
            complete: complete, reconcileState: .none, snapshotGeneration: 0, sweepPending: false, everComplete: everComplete
        ))
    }

    private func progress(_ id: AccountID, now: Date = Date()) throws -> AccountSyncProgress? {
        try store.accountSyncProgress(now: now).first { $0.accountID == id }
    }

    func testDirectFirstSyncReportsCountedProgress() throws {
        try bootstrap(complete: true, everComplete: true)
        // No INBOX state yet: the first sync hasn't reported, so it is pending.
        XCTAssertEqual(try progress(direct.id), AccountSyncProgress(accountID: direct.id, completed: nil, total: nil, isFirstSync: true))
        try store.recordMailboxSyncProgress(accountID: direct.id, mailboxPath: "INBOX", phase: "recent-import",
                                            downloaded: 1_000, estimatedTotal: 8_000, complete: false, error: nil)
        try store.recordMailboxSyncProgress(accountID: direct.id, mailboxPath: "Sent", phase: "recent-import",
                                            downloaded: 240, estimatedTotal: 300, complete: false, error: nil)
        // One mailbox's numbers (the one that moved last), never a sum of unrelated mailboxes.
        XCTAssertEqual(try progress(direct.id), AccountSyncProgress(accountID: direct.id, completed: 240, total: 300, isFirstSync: true,
                                                                    mailboxPath: "Sent", activity: .downloading))
        XCTAssertNil(try progress(node.id), "a mirrored account whose bootstrap completed isn't syncing")
    }

    func testDirectSyncThatStoppedReportingIsNotRunning() throws {
        try store.recordMailboxSyncProgress(accountID: direct.id, mailboxPath: "INBOX", phase: "recent-import",
                                            downloaded: 10, estimatedTotal: 80, complete: false, error: nil)
        XCTAssertNotNil(try progress(direct.id))
        XCTAssertNotNil(try progress(direct.id, now: Date().addingTimeInterval(9 * 60)), "a slow mailbox still counts")
        XCTAssertNil(try progress(direct.id, now: Date().addingTimeInterval(11 * 60)), "no change for 10 minutes: it stopped")
    }

    /// However long a first sync has stalled, it hasn't finished: no freshness limit here.
    func testEveryAccountFinishedFirstSyncNeedsEachAccountsBaseline() throws {
        try bootstrap(complete: false, everComplete: false)
        XCTAssertFalse(try store.everyAccountFinishedFirstSync())
        try bootstrap(complete: true, everComplete: true)
        XCTAssertFalse(try store.everyAccountFinishedFirstSync(), "no Inbox state on the Direct account yet")
        try store.recordMailboxSyncProgress(accountID: direct.id, mailboxPath: "INBOX", phase: "recent-import",
                                            downloaded: 10, estimatedTotal: 80, complete: false, error: nil)
        XCTAssertFalse(try store.everyAccountFinishedFirstSync())
        try store.recordMailboxSyncProgress(accountID: direct.id, mailboxPath: "INBOX", phase: "recent-import",
                                            downloaded: 80, estimatedTotal: 80, complete: true, error: nil)
        XCTAssertTrue(try store.everyAccountFinishedFirstSync())
    }

    /// An account whose source can't be read can't report a first sync: it doesn't hold the wait.
    func testAnUnreadableSourceCountsAsFinished() throws {
        try bootstrap(complete: true, everComplete: true)
        try store.databasePool.write { database in
            // A source row this build can't decode.
            try database.execute(sql: "PRAGMA ignore_check_constraints = ON")
            try database.execute(sql: """
                INSERT OR REPLACE INTO account_mail_sources(account_id, kind, generation, mode_changed_at)
                VALUES (?, 'unknown-kind', 0, 0)
                """, arguments: [direct.id.rawValue])
        }
        XCTAssertTrue(try store.everyAccountFinishedFirstSync())
    }

    func testDirectSyncAfterTheBaselineIsNotFirst() throws {
        try store.recordMailboxSyncProgress(accountID: direct.id, mailboxPath: "INBOX", phase: "recent-import",
                                            downloaded: 80, estimatedTotal: 80, complete: true, error: nil)
        try store.databasePool.write { try $0.execute(sql: "UPDATE mailbox_sync_state SET baseline_complete = 1") }
        XCTAssertNil(try progress(direct.id), "complete: no sync running")
        try store.recordMailboxSyncProgress(accountID: direct.id, mailboxPath: "INBOX", phase: "backfill",
                                            downloaded: 80, estimatedTotal: 400, complete: false, error: nil)
        XCTAssertEqual(try progress(direct.id), AccountSyncProgress(accountID: direct.id, completed: 80, total: 400, isFirstSync: false,
                                                                    mailboxPath: "INBOX", activity: .history))
    }

    /// "Updating…" never stays for ever: a bootstrap that reports nothing for 10 minutes drops
    /// out, so another state can show. (A first sync with no clock here is dropped by the app:
    /// `MailActivityCoordinatorTests.testServiceSyncWithoutProgressForTenMinutesDrops`.)
    func testASyncThatStopsReportingDropsAfterTenMinutes() throws {
        try bootstrap(complete: false, everComplete: false)
        let later = Date().addingTimeInterval(11 * 60)
        XCTAssertNotNil(try progress(node.id, now: Date().addingTimeInterval(9 * 60)))
        XCTAssertNil(try progress(node.id, now: later), "a mirror bootstrap with no progress for 10 minutes")
    }

    func testNodeMirrorBootstrapIsAnUncountedSync() throws {
        XCTAssertEqual(try progress(node.id), AccountSyncProgress(accountID: node.id, completed: nil, total: nil, isFirstSync: true),
                       "bound, not bootstrapped yet")
        try bootstrap(complete: false, everComplete: false)
        XCTAssertEqual(try progress(node.id), AccountSyncProgress(accountID: node.id, completed: nil, total: nil, isFirstSync: true))
        try bootstrap(complete: true, everComplete: true)
        XCTAssertNil(try progress(node.id))
        // A re-bootstrap (rebuilt Node, re-seed) syncs again but isn't the first sync.
        try bootstrap(complete: false, everComplete: true)
        XCTAssertEqual(try progress(node.id), AccountSyncProgress(accountID: node.id, completed: nil, total: nil, isFirstSync: false))
    }

    /// Past a full recent-mail window the snapshot only links mail the device already held
    /// (`NodeMailMirror.bootstrap`'s adopt-only pages), which can take thousands of messages
    /// of history: nothing new arrives, so it is not a sync, nor a first sync still running.
    func testNodeBootstrapPastAFullWindowIsNotSyncing() throws {
        try store.saveSyncPreferences(MailSyncPreferences(accountID: node.id, downloadCompleteHistory: false, recentMessageLimit: 2))
        try bootstrap(complete: false, everComplete: false)
        try linkMirrored(count: 1)
        XCTAssertNotNil(try progress(node.id), "the window still has room")
        XCTAssertFalse(try store.everyAccountFinishedFirstSync())
        try linkMirrored(count: 2)
        XCTAssertNil(try progress(node.id), "the window is full")
        try store.recordMailboxSyncProgress(accountID: direct.id, mailboxPath: "INBOX", phase: "complete",
                                            downloaded: 1, estimatedTotal: 1, complete: true, error: nil)
        XCTAssertTrue(try store.everyAccountFinishedFirstSync())
        // A complete-history download is still bringing mail in.
        try store.saveSyncPreferences(MailSyncPreferences(accountID: node.id, downloadCompleteHistory: true, recentMessageLimit: 2))
        XCTAssertNotNil(try progress(node.id))
        XCTAssertFalse(try store.everyAccountFinishedFirstSync())
    }

    private func linkMirrored(count: Int) throws {
        let scope = NodeMirrorScope(accountID: node.id, nodeID: Self.nodeID, logicalMailboxID: Self.logical)
        for index in 0..<count {
            let rfc = "<m\(index)@example.test>"
            let message = MessageSummary(
                id: MessageID(MailMessageIdentity.canonicalMessageID(accountID: node.id, rfcMessageID: rfc)),
                threadID: nil, from: EmailAddress("a@example.test"), subject: "Hi", preview: "Hi",
                smartCategory: .personal, labels: [], isSeen: false, mailboxPath: "INBOX", isDeleted: false, body: "Hi", rfcMessageID: rfc)
            _ = try store.commitMirroredMessage(
                message, metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: [rfc]),
                scope: scope, nodeMessageID: "node-\(index)",
                memberships: [MirroredMembership(key: StableMessageKey(accountID: node.id, mailboxPath: "INBOX", uidValidity: 7, uid: index + 1), flags: [])],
                notification: .establishWatermark, preserveExistingBodies: false, hydration: .complete,
                nodeAttachmentIDs: [], providerThreadID: nil, listUnsubscribe: nil
            )
        }
    }

    // A Sync Node account's "Synced …" reads the mirror's last good pass from the store, so the
    // Mac app sees what its service mirrored.
    func testNodeMirrorPassTimeIsReadPerAccount() throws {
        XCTAssertNil(try store.nodeMirrorLastPassSucceededAt(accountID: node.id))
        try bootstrap(complete: true, everComplete: true)
        XCTAssertNil(try store.nodeMirrorLastPassSucceededAt(accountID: node.id), "no pass yet")
        let first = Date(timeIntervalSince1970: 1_800_000_000)
        try store.recordNodeMirrorPassSucceeded(nodeID: Self.nodeID.uppercased(), at: first)
        XCTAssertEqual(try store.nodeMirrorLastPassSucceededAt(accountID: node.id), first)
        let later = first.addingTimeInterval(90)
        try store.recordNodeMirrorPassSucceeded(nodeID: Self.nodeID, at: later)
        XCTAssertEqual(try store.nodeMirrorLastPassSucceededAt(accountID: node.id), later)
        XCTAssertNil(try store.nodeMirrorLastPassSucceededAt(accountID: direct.id), "a Direct account has no Node pass")
    }
}

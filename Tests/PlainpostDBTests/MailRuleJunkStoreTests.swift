import Foundation
import GRDB
import XCTest
import PlainpostTestSupport
@testable import PlainpostCore
@testable import PlainpostDB
import PlainpostOperations

final class MailRuleJunkStoreTests: XCTestCase {
    func testMoveToJunkQueuesOneMoveToTheJunkFolderAndHidesTheMessageFromInbox() throws {
        let fixture = try JunkStoreFixture(junkFolder: true)

        let records = try fixture.store.enqueueMailRuleActions(
            messageID: fixture.message.id, accountID: fixture.account.id,
            actions: [.moveToJunk, .skipInbox, .suppressNotification], sourceRuleIDs: ["junk", "skip"]
        )

        // D9: one move, to Junk, never also to Archive (the core's journal carries it out).
        XCTAssertEqual(Set(records.map(\.action)), [.moveToJunk, .suppressNotification])
        XCTAssertFalse(try fixture.store.mailboxListMessageIDs(inMailboxPath: "INBOX").contains(fixture.message.id))
        XCTAssertFalse(try fixture.store.hasMailRuleAction(.skipInbox, messageID: fixture.message.id))
    }

    /// A Junk the server lists \\Noselect is stored as such, and the selectable Junk/Spam below
    /// it is the Junk folder (Protocol/folders-v1, generic-noselect-junk-parent). When the
    /// server later lists Junk selectable, the next cache writes that and Junk wins its tier.
    func testUnselectableJunkIsStoredAndNeverTheJunkFolder() throws {
        let fixture = try JunkStoreFixture(junkFolder: false)
        let account = fixture.account.id
        func cache(junkSelectable: Bool) throws {
            try fixture.store.cacheMailboxes([
                Mailbox(id: MailboxID("junk-parent"), accountID: account, name: "Junk", path: "Junk", specialUse: nil,
                        isSelectable: junkSelectable),
                Mailbox(id: MailboxID("junk-child"), accountID: account, name: "Spam", path: "Junk/Spam", specialUse: nil),
            ])
        }
        try cache(junkSelectable: false)
        XCTAssertEqual(fixture.store.mailboxes.first { $0.path == "Junk" }?.isSelectable, false)
        XCTAssertEqual(fixture.store.mailboxes.first { $0.path == "Junk/Spam" }?.isSelectable, true)
        XCTAssertEqual(fixture.store.junkMailboxPath(accountID: account), "Junk/Spam")

        try cache(junkSelectable: true)
        XCTAssertEqual(fixture.store.mailboxes.first { $0.path == "Junk" }?.isSelectable, true)
        XCTAssertEqual(fixture.store.junkMailboxPath(accountID: account), "Junk")
    }

    func testMoveToJunkWithoutJunkFolderLeavesMessageInInbox() throws {
        let fixture = try JunkStoreFixture(junkFolder: false)

        let records = try fixture.store.enqueueMailRuleActions(
            messageID: fixture.message.id, accountID: fixture.account.id,
            actions: [.moveToJunk, .suppressNotification], sourceRuleIDs: ["junk"]
        )

        XCTAssertEqual(records.map(\.action), [.suppressNotification])
        XCTAssertFalse(try fixture.store.hasMailRuleAction(.moveToJunk, messageID: fixture.message.id))
        XCTAssertTrue(try fixture.store.mailboxListMessageIDs(inMailboxPath: "INBOX").contains(fixture.message.id))
        XCTAssertTrue(fixture.store.auditEntries.contains { $0.action == "mail_rule.junk_missing" })
        XCTAssertNil(fixture.store.junkMailboxPath(accountID: fixture.account.id))
    }

    /// A message the rule junked once and the user rescued keeps its released marker when the
    /// Junk folder is gone later: the rule still doesn't apply to it again.
    func testNoJunkFolderLaterLeavesAnEarlierReleasedMarkerInPlace() throws {
        let fixture = try JunkStoreFixture(junkFolder: false)
        try fixture.store.databasePool.write { database in
            try database.execute(
                sql: """
                    INSERT INTO mail_rule_message_actions (
                        message_id, account_id, action, source_rule_ids_json, created_at, moved_uid_validity, moved_uid, released_at
                    ) VALUES (?, ?, 'moveToJunk', '["junk"]', 1, 1, 40, 2)
                    """,
                arguments: [fixture.message.id.rawValue, fixture.account.id.rawValue]
            )
        }

        let records = try fixture.store.enqueueMailRuleActions(
            messageID: fixture.message.id, accountID: fixture.account.id,
            actions: [.moveToJunk], sourceRuleIDs: ["junk"]
        )

        XCTAssertTrue(records.isEmpty)
        let released = try fixture.store.databasePool.read {
            try Double.fetchOne($0, sql: "SELECT released_at FROM mail_rule_message_actions WHERE message_id = ? AND action = 'moveToJunk'",
                                arguments: [fixture.message.id.rawValue])
        }
        XCTAssertEqual(released, 2, "the released marker stays")
        XCTAssertTrue(try fixture.store.hasMailRuleAction(.moveToJunk, messageID: fixture.message.id))
        XCTAssertTrue(try fixture.store.mailboxListMessageIDs(inMailboxPath: "INBOX").contains(fixture.message.id))
    }

    func testAUserMoveBackToTheInboxClearsASkipInboxRuleToo() throws {
        let fixture = try JunkStoreFixture(junkFolder: true)
        let actor = Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser)
        _ = try fixture.store.enqueueMailRuleActions(
            messageID: fixture.message.id, accountID: fixture.account.id,
            actions: [.skipInbox], sourceRuleIDs: ["skip"]
        )
        XCTAssertFalse(try fixture.store.mailboxListMessageIDs(inMailboxPath: "INBOX").contains(fixture.message.id))

        // A move to another folder keeps the rule's hold; a move into the Inbox ends it.
        _ = try fixture.store.moveMessage(fixture.message.id, toMailboxPath: "Archive", actor: actor)
        XCTAssertTrue(try fixture.store.hasMailRuleAction(.skipInbox, messageID: fixture.message.id))
        _ = try fixture.store.moveMessage(fixture.message.id, toMailboxPath: "INBOX", actor: actor)

        XCTAssertFalse(try fixture.store.hasActiveMailRuleHold(.skipInbox, messageID: fixture.message.id))
        XCTAssertTrue(try fixture.store.mailboxListMessageIDs(inMailboxPath: "INBOX").contains(fixture.message.id))
    }

    // MARK: - Mail synced while the rule's move is pending

    private func junk(_ fixture: JunkStoreFixture) throws {
        _ = try fixture.store.enqueueMailRuleActions(
            messageID: fixture.message.id, accountID: fixture.account.id,
            actions: [.moveToJunk], sourceRuleIDs: ["junk"]
        )
    }

    private func sync(_ fixture: JunkStoreFixture, mailbox: String, uidValidity: Int, uid: Int) throws {
        _ = try fixture.store.commitIncomingMessage(
            fixture.message,
            metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
            accountID: fixture.account.id, mailboxPath: mailbox, uidValidity: uidValidity, uid: uid,
            notificationEligible: false
        )
    }

    func testASyncWhileTheJunkMoveIsStillQueuedKeepsTheMessageHidden() throws {
        let fixture = try JunkStoreFixture(junkFolder: true)
        try junk(fixture)

        try sync(fixture, mailbox: "INBOX", uidValidity: 1, uid: 50)

        XCTAssertTrue(try fixture.store.hasActiveMailRuleHold(.moveToJunk, messageID: fixture.message.id))
        XCTAssertFalse(try fixture.store.mailboxListMessageIDs(inMailboxPath: "INBOX").contains(fixture.message.id))
    }

    func testReleasingAfterAnUnmovedHandoffShowsTheMessageAgainAndRefreshesTheList() throws {
        let fixture = try JunkStoreFixture(junkFolder: true)
        try junk(fixture)
        XCTAssertFalse(try fixture.store.mailboxListMessageIDs(inMailboxPath: "INBOX").contains(fixture.message.id))
        let signals = MailboxSignalRecorder()
        defer { signals.stop() }

        try fixture.store.releaseMailRuleHoldAfterUnmovedHandoff(
            messageID: fixture.message.id, accountID: fixture.account.id
        )

        XCTAssertFalse(try fixture.store.hasActiveMailRuleHold(.moveToJunk, messageID: fixture.message.id))
        XCTAssertTrue(try fixture.store.mailboxListMessageIDs(inMailboxPath: "INBOX").contains(fixture.message.id))
        XCTAssertGreaterThanOrEqual(signals.mailboxCount, 1)
        // The row stays as a marker, so the rule does not apply to this message again.
        let again = try fixture.store.enqueueMailRuleActions(
            messageID: fixture.message.id, accountID: fixture.account.id,
            actions: [.moveToJunk], sourceRuleIDs: ["junk"]
        )
        XCTAssertTrue(again.isEmpty)
    }

    func testReleasingAMessageNoRuleHoldsChangesNothingAndPostsNothing() throws {
        let fixture = try JunkStoreFixture(junkFolder: true)
        let signals = MailboxSignalRecorder()
        defer { signals.stop() }

        try fixture.store.releaseMailRuleHoldAfterUnmovedHandoff(
            messageID: fixture.message.id, accountID: fixture.account.id
        )

        XCTAssertEqual(signals.mailboxCount, 0)
        XCTAssertTrue(try fixture.store.mailboxListMessageIDs(inMailboxPath: "INBOX").contains(fixture.message.id))
    }

    func testAMoveToTheInboxEndsARuleHoldSoItCannotTakeTheMessageOutAgain() throws {
        let fixture = try JunkStoreFixture(junkFolder: true)
        let actor = Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser)
        try junk(fixture)

        _ = try fixture.store.moveMessage(fixture.message.id, toMailboxPath: "INBOX", actor: actor)

        XCTAssertFalse(try fixture.store.hasActiveMailRuleHold(.moveToJunk, messageID: fixture.message.id))
        XCTAssertTrue(try fixture.store.mailboxListMessageIDs(inMailboxPath: "INBOX").contains(fixture.message.id))
    }

}

private final class JunkStoreFixture {
    let store: SQLiteMailStore
    let account = Account(
        id: AccountID("acc_junk_store"), displayName: "Junk", email: EmailAddress("me@junk.example"),
        imapHost: "imap.junk.example", smtpHost: "smtp.junk.example"
    )
    let message = MessageSummary(
        id: MessageID("junk-store-message"), threadID: nil, from: EmailAddress("spam@x.com"),
        subject: "Win", preview: "Prize", smartCategory: .notification
    )
    private let url: URL

    init(junkFolder: Bool, coreStore: SQLiteMailStore.CoreStoreAttachment = .automatic) throws {
        url = SQLiteTestFiles.databaseURL("plainpost-junk-store")
        store = try SQLiteMailStore(path: url.path, coreStore: coreStore)
        try store.migrate()
        try store.cacheAccounts([account])
        var mailboxes = [
            Mailbox(id: MailboxID("inbox"), accountID: account.id, name: "Inbox", path: "INBOX", specialUse: "\\Inbox"),
            Mailbox(id: MailboxID("archive"), accountID: account.id, name: "Archive", path: "Archive", specialUse: "\\Archive"),
        ]
        if junkFolder {
            mailboxes.append(Mailbox(id: MailboxID("junk"), accountID: account.id, name: "Junk", path: "Junk", specialUse: "\\Junk"))
        }
        try store.cacheMailboxes(mailboxes)
        _ = try store.commitIncomingMessage(
            message,
            metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
            accountID: account.id, mailboxPath: "INBOX", uidValidity: 1, uid: 1, notificationEligible: false
        )
    }

    deinit {
        let auditLogURL = store.auditLogURL
        FileManager.default.removeSQLiteDatabase(at: url)
        try? FileManager.default.removeItem(at: auditLogURL)
    }
}

/// Counts `.mailbox`-scope store changes posted while it is alive.
private final class MailboxSignalRecorder: @unchecked Sendable {
    private let lock = NSLock()
    private var count = 0
    private var observer: NSObjectProtocol?
    var mailboxCount: Int { lock.withLock { count } }

    init() {
        observer = NotificationCenter.default.addObserver(
            forName: MailStoreChangeSignal.notificationName, object: nil, queue: nil
        ) { [weak self] note in
            guard MailStoreChangeSignal.scope(from: note) == .mailbox else { return }
            self?.lock.withLock { self?.count += 1 }
        }
    }

    func stop() {
        if let observer { NotificationCenter.default.removeObserver(observer) }
        observer = nil
    }
}

import Foundation
import SQLite3
import GRDB
import XCTest
import PlainpostTestSupport
@testable import PlainpostCore
@testable import PlainpostDB
@testable import PlainpostUI
import PlainpostRuntimeTestSupport
import PlainpostNodeSeeding

final class InboxProjectionRepositoryTests: XCTestCase {
    /// Starred narrows to one account only when it is given one; a projection scoped to an
    /// account answers nothing for another.
    func testStarredRowsFilterToTheGivenAccount() async throws {
        let url = SQLiteTestFiles.databaseURL("starred-account")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let accounts = ["first", "second"].map { id in
            Account(id: AccountID(id), displayName: id,
                    email: EmailAddress("\(id)@example.com"),
                    imapHost: "imap.example.com", smtpHost: "smtp.example.com")
        }
        try store.cacheAccounts(accounts)
        try store.cacheMailboxes(accounts.map { account in
            Mailbox(id: MailboxID("\(account.id.rawValue)-inbox"), accountID: account.id,
                    name: "Inbox", path: "INBOX", specialUse: nil)
        })
        for (index, account) in accounts.enumerated() {
            let message = MessageSummary(
                id: MessageID("starred-\(account.id.rawValue)"),
                threadID: ThreadID("thread-\(account.id.rawValue)"), from: account.email,
                subject: "Starred \(account.id.rawValue)", preview: "", smartCategory: .personal, labels: [],
                isSeen: true, mailboxPath: "INBOX", isDeleted: false, body: "",
                sentAt: Date(timeIntervalSince1970: Double(index + 1))
            )
            _ = try store.commitIncomingMessage(
                message, metadata: IncomingMessageSearchMetadata(
                    to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []
                ), accountID: account.id, mailboxPath: "INBOX", uidValidity: 10,
                uid: index + 1, notificationEligible: false
            )
        }
        // Through the store: its memberships are in the core's file (P4-f0).
        try await store.databasePool.write { try $0.execute(sql: "UPDATE mailbox_messages SET flags = '[\"\\\\Flagged\"]'") }

        let every = InboxProjectionRepository(source: CoreInboxProjectionSource(store: store))
        let all = try await every.starredRows(limit: 10)
        XCTAssertEqual(all.map(\.id), ["starred-second", "starred-first"])
        let first = try await every.starredRows(accountID: accounts[0].id, limit: 10)
        XCTAssertEqual(first.map(\.id), ["starred-first"])

        let scoped = InboxProjectionRepository(source: CoreInboxProjectionSource(store: store, accountID: accounts[1].id))
        let foreign = try await scoped.starredRows(accountID: accounts[0].id, limit: 10)
        XCTAssertEqual(foreign.map(\.id), [], "a projection of one account reads no other's Starred")
        let own = try await scoped.starredRows(accountID: accounts[1].id, limit: 10)
        XCTAssertEqual(own.map(\.id), ["starred-second"])
    }

    /// #97: Starred is the core's flagged list by newest: one row per conversation (its newest starred message), newest
    /// first, paged with the cursor, leaving out mail whose own folder's role is Trash or Junk as Swift judges it
    /// (`MailboxDirectoryModel.role`, the folder's special use matched ignoring Unicode case), while Archive keeps
    /// its star. A path differing from the `\Trash` folder's only in non-ASCII case is still Trash, though the core
    /// compares paths ignoring ASCII case only.
    func testStarredRowsAreNewestPerConversationOutsideTrashAndJunk() async throws {
        let url = SQLiteTestFiles.databaseURL("starred-rules")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let account = Account(id: AccountID("a"), displayName: "a", email: EmailAddress("a@example.com"),
                              imapHost: "imap.example.com", smtpHost: "smtp.example.com")
        try store.cacheAccounts([account])
        try store.cacheMailboxes([
            Mailbox(id: MailboxID("a-inbox"), accountID: account.id, name: "Inbox", path: "INBOX", specialUse: nil),
            Mailbox(id: MailboxID("a-archive"), accountID: account.id, name: "Archive", path: "Archive", specialUse: "\\Archive"),
            Mailbox(id: MailboxID("a-trash"), accountID: account.id, name: "Корзина", path: "Корзина", specialUse: "\\Trash"),
            Mailbox(id: MailboxID("a-junk"), accountID: account.id, name: "Junk", path: "Junk", specialUse: nil),
        ])
        let mail: [(id: String, thread: String, path: String, flagged: Bool)] = [
            ("old-star", "t1", "INBOX", true),
            ("archived", "t2", "Archive", true),
            ("trashed", "t3", "Корзина", true),
            ("trashed-variant", "t4", "КОРЗИНА", true),
            ("junk", "t5", "Junk", true),
            ("unstarred", "t6", "INBOX", false),
            ("new-star", "t1", "INBOX", true),
            ("newest-unstarred", "t1", "INBOX", false),
        ]
        for (index, message) in mail.enumerated() {
            _ = try store.commitIncomingMessage(
                MessageSummary(id: MessageID(message.id), threadID: ThreadID(message.thread), from: account.email,
                               subject: message.id, preview: "", smartCategory: .personal, labels: [], isSeen: true,
                               mailboxPath: message.path, isDeleted: false, body: "",
                               sentAt: Date(timeIntervalSince1970: Double(index + 1))),
                metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
                accountID: account.id, mailboxPath: message.path, uidValidity: 1, uid: index + 1, notificationEligible: false
            )
        }
        let starred = mail.filter(\.flagged).map { "'\($0.id)'" }.joined(separator: ",")
        try await store.databasePool.write {
            try $0.execute(sql: "UPDATE mailbox_messages SET flags = '[\"\\\\Flagged\"]' WHERE message_id IN (\(starred))")
        }
        let repository = InboxProjectionRepository(source: CoreInboxProjectionSource(store: store))

        let excluded = try await repository.starredExcludedPaths()
        XCTAssertEqual(excluded, [account.id: ["Junk", "КОРЗИНА", "Корзина"]])
        let rows = try await repository.starredRows(limit: 10)
        XCTAssertEqual(rows.map(\.id), ["new-star", "archived"])
        XCTAssertEqual(rows.map(\.threadMessageCount), [1, 1])

        // Paged one row at a time with the cursor: the same rows, and the older star of t1 is never listed again.
        let first = try await repository.starredRows(after: nil, limit: 1)
        XCTAssertEqual(first.rows.map(\.id), ["new-star"])
        let second = try await repository.starredRows(after: XCTUnwrap(first.next), limit: 1)
        XCTAssertEqual(second.rows.map(\.id), ["archived"])
        if let next = second.next {
            let third = try await repository.starredRows(after: next, limit: 1)
            XCTAssertEqual(third.rows, [])
        }
    }

    /// Done resolves each account's folders from its folder list: an IMAP account's `\Archive`,
    /// a Gmail account's All Mail less its Inbox, Spam and Trash and its sent-only threads. An
    /// account without an archive has no Done rows.
    func testDoneRowsResolveEachAccountsArchive() async throws {
        let url = SQLiteTestFiles.databaseURL("done-rows")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        func account(_ id: String, sent: String? = nil) -> Account {
            Account(id: AccountID(id), displayName: id, email: EmailAddress("\(id)@example.com"),
                    sentMailbox: sent, imapHost: "imap.example.com", smtpHost: "smtp.example.com")
        }
        let imap = account("imap")
        let gmail = account("gmail", sent: "[Gmail]/Sent Mail")
        let bare = account("bare")
        try store.cacheAccounts([imap, gmail, bare])
        func mailbox(_ account: Account, _ path: String, _ specialUse: String?) -> Mailbox {
            Mailbox(id: MailboxID("\(account.id.rawValue)-\(path)"), accountID: account.id,
                    name: path, path: path, specialUse: specialUse)
        }
        try store.cacheMailboxes([
            mailbox(imap, "INBOX", nil), mailbox(imap, "Archive", "\\Archive"), mailbox(imap, "Sent", "\\Sent"),
            mailbox(gmail, "INBOX", nil), mailbox(gmail, "[Gmail]/All Mail", "\\All"),
            mailbox(gmail, "[Gmail]/Sent Mail", "\\Sent"), mailbox(gmail, "[Gmail]/Spam", "\\Junk"),
            mailbox(gmail, "[Gmail]/Trash", "\\Trash"),
            mailbox(bare, "INBOX", nil), mailbox(bare, "Archive-ish", nil),
        ])
        var uid = 0
        func commit(_ id: String, _ account: Account, _ paths: [String], at: Double) throws {
            for path in paths {
                uid += 1
                _ = try store.commitIncomingMessage(
                    MessageSummary(id: MessageID(id), threadID: ThreadID("thread-\(id)"), from: account.email,
                                   subject: id, preview: "", smartCategory: .personal, labels: [], isSeen: true,
                                   mailboxPath: paths[0], isDeleted: false, body: "",
                                   sentAt: Date(timeIntervalSince1970: at)),
                    metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
                    accountID: account.id, mailboxPath: path, uidValidity: 10, uid: uid, notificationEligible: false
                )
            }
        }
        try commit("imap-done", imap, ["Archive"], at: 1)
        try commit("imap-inbox", imap, ["INBOX"], at: 2)
        try commit("gmail-done", gmail, ["[Gmail]/All Mail"], at: 3)
        try commit("gmail-inbox", gmail, ["INBOX", "[Gmail]/All Mail"], at: 4)
        try commit("gmail-spam", gmail, ["[Gmail]/Spam", "[Gmail]/All Mail"], at: 5)
        try commit("gmail-sent", gmail, ["[Gmail]/Sent Mail", "[Gmail]/All Mail"], at: 6)
        try commit("bare-other", bare, ["Archive-ish"], at: 7)

        let every = InboxProjectionRepository(source: CoreInboxProjectionSource(store: store))
        let all = try await every.doneRows(limit: 10)
        XCTAssertEqual(all.map(\.id), ["gmail-done", "imap-done"])
        let gmailOnly = try await every.doneRows(accountID: gmail.id, limit: 10)
        XCTAssertEqual(gmailOnly.map(\.id), ["gmail-done"])
        let bareOnly = try await every.doneRows(accountID: bare.id, limit: 10)
        XCTAssertEqual(bareOnly.map(\.id), [], "no archive folder: no Done")

        let scoped = InboxProjectionRepository(source: CoreInboxProjectionSource(store: store, accountID: imap.id))
        let foreign = try await scoped.doneRows(accountID: gmail.id, limit: 10)
        XCTAssertEqual(foreign.map(\.id), [], "a projection of one account reads no other's Done")
        let own = try await scoped.doneRows(limit: 10)
        XCTAssertEqual(own.map(\.id), ["imap-done"])

        // #32: Done pages with the core's cursor (one `MailboxRows` page at a time, never `MailboxPage`); each row
        // speaks for its conversation's Done message, as the list's rows did. (A write the core logs between pages
        // makes the cursor stale: `MailRowsPage` and the core's own tests cover that.)
        let meter = BridgeMeter.install(on: store)
        meter.reset()
        let first = try await every.doneRows(after: nil, limit: 1)
        XCTAssertEqual(first.rows.map(\.id), ["gmail-done"])
        let next = try XCTUnwrap(first.next)
        let second = try await every.doneRows(after: next, limit: 1)
        XCTAssertEqual(second.rows.map(\.id), ["imap-done"])
        XCTAssertNil(second.next)
        XCTAssertEqual(meter.calls["MailboxRows"], 2)
        XCTAssertNil(meter.calls["MailboxPage"])
        XCTAssertTrue((first.rows + second.rows).allSatisfy { $0.threadMessageCount == 1 })
        let donePaths = try await every.donePaths()
        XCTAssertEqual(try store.doneListMessages(paths: donePaths, limit: 10).map(\.id.rawValue),
                       (first.rows + second.rows).map(\.id), "the same rows MailboxPage's Done list answered")
        try commit("imap-later", imap, ["Archive"], at: 8)
        let reread = try await every.doneRows(limit: 10)
        XCTAssertEqual(reread.map(\.id), ["imap-later", "gmail-done", "imap-done"])
    }

    /// A Sync Node snapshot has one entry per copy and no special-use flags: Done reads the
    /// folders' roles from their names, as Starred does.
    func testDoneRowsFromANodeSnapshot() {
        func copy(_ id: String, _ thread: String, _ path: String, at: Double) -> MessageSummary {
            MessageSummary(id: MessageID(id), threadID: ThreadID(thread), from: EmailAddress("x@example.com"),
                           subject: id, preview: "", smartCategory: .personal, labels: [], isSeen: true,
                           mailboxPath: path, isDeleted: false, body: "", sentAt: Date(timeIntervalSince1970: at))
        }
        let snapshot = [
            copy("archived", "a", "[Gmail]/All Mail", at: 1),
            copy("in-inbox", "b", "[Gmail]/All Mail", at: 2), copy("in-inbox", "b", "INBOX", at: 2),
            copy("trashed", "c", "[Gmail]/All Mail", at: 3), copy("trashed", "c", "[Gmail]/Trash", at: 3),
            copy("sent-only", "d", "[Gmail]/All Mail", at: 4), copy("sent-only", "d", "[Gmail]/Sent Mail", at: 4),
            copy("received", "e", "[Gmail]/All Mail", at: 5),
            copy("reply", "e", "[Gmail]/All Mail", at: 6), copy("reply", "e", "[Gmail]/Sent Mail", at: 6),
            copy("imap", "f", "Archive", at: 7),
        ]
        XCTAssertEqual(DoneMailbox.rows(from: snapshot, limit: 10).map(\.id), ["imap", "reply", "archived"])
        XCTAssertEqual(DoneMailbox.rows(from: snapshot, limit: 1).map(\.id), ["imap"])
    }

    /// In a snapshot too, a conversation is in the Inbox or Done, never both.
    func testThreadWithAMessageStillInInboxIsNotDone() {
        func copy(_ id: String, _ thread: String, _ path: String, at: Double) -> MessageSummary {
            MessageSummary(id: MessageID(id), threadID: ThreadID(thread), from: EmailAddress("x@example.com"),
                           subject: id, preview: "", smartCategory: .personal, labels: [], isSeen: true,
                           mailboxPath: path, isDeleted: false, body: "", sentAt: Date(timeIntervalSince1970: at))
        }
        let snapshot = [
            copy("old", "talk", "[Gmail]/All Mail", at: 1),
            copy("new", "talk", "[Gmail]/All Mail", at: 2), copy("new", "talk", "INBOX", at: 2),
            copy("spam-old", "junk", "[Gmail]/All Mail", at: 3), copy("spam-new", "junk", "[Gmail]/Spam", at: 4),
            copy("done", "quiet", "[Gmail]/All Mail", at: 5),
        ]
        XCTAssertEqual(DoneMailbox.rows(from: snapshot, limit: 10).map(\.id), ["done"])
    }

    /// An account saved without a Sent folder reads as "Sent"; when it has none, its Sent-role
    /// folder (Gmail's Sent Mail) decides what is sent mail.
    func testDoneSentPathFallsBackToTheSentRoleFolder() {
        let id = AccountID("g")
        let account = Account(id: id, displayName: "G", email: EmailAddress("g@example.com"),
                              imapHost: "imap.gmail.com", smtpHost: "smtp.gmail.com")
        func folder(_ path: String, _ role: MailboxFolder.Role) -> MailboxFolder {
            MailboxFolder(id: path, accountID: id, name: path, path: path, role: role, unread: 0)
        }
        XCTAssertEqual(DoneMailbox.sentPath(of: account, folders: [folder("[Gmail]/Sent Mail", .sent)]), "[Gmail]/Sent Mail")
        XCTAssertEqual(DoneMailbox.sentPath(of: account, folders: [folder("Sent", .sent), folder("Other", .sent)]), "Sent")
        XCTAssertEqual(DoneMailbox.sentPath(of: account, folders: []), "Sent")
        let configured = Account(id: id, displayName: "G", email: EmailAddress("g@example.com"), sentMailbox: "Sent Items",
                                 imapHost: "imap.example.com", smtpHost: "smtp.example.com")
        XCTAssertEqual(DoneMailbox.sentPath(of: configured, folders: [folder("Sent Items", .sent), folder("Sent", .other)]),
                       "Sent Items")
    }

    /// The Done paths of one account, resolved as Done, Not done and the drawer resolve them.
    func testDonePathsUseTheAccountsRoleFolders() {
        let gmail = AccountID("gmail")
        let account = Account(id: gmail, displayName: "G", email: EmailAddress("g@example.com"),
                              sentMailbox: "[Gmail]/Sent Mail", imapHost: "imap.gmail.com", smtpHost: "smtp.gmail.com")
        let mailboxes = [("INBOX", nil), ("[Gmail]/All Mail", "\\All"), ("[Gmail]/Spam", "\\Junk"),
                         ("[Gmail]/Trash", "\\Trash"), ("[Gmail]/Sent Mail", "\\Sent")].map { path, use in
            Mailbox(id: MailboxID(path), accountID: gmail, name: path, path: path, specialUse: use)
        }
        let folders = MailboxDirectoryModel.sections(accounts: [account], mailboxes: mailboxes, unreadCounts: [:])
            .first?.folders ?? []
        XCTAssertEqual(
            DoneMailbox.paths(for: account, mailboxes: mailboxes, folders: folders),
            DoneMailboxPaths(accountID: gmail, archive: "[Gmail]/All Mail",
                             excluded: ["INBOX", "[Gmail]/Spam", "[Gmail]/Trash"], sent: "[Gmail]/Sent Mail")
        )
        let noArchive = mailboxes.filter { $0.path != "[Gmail]/All Mail" }
        XCTAssertNil(DoneMailbox.paths(
            for: account, mailboxes: noArchive,
            folders: MailboxDirectoryModel.sections(accounts: [account], mailboxes: noArchive, unreadCounts: [:])
                .first?.folders ?? []
        ))
    }

    func testSelectedAccountProjectionExcludesOtherInboxAndReader() async throws {
        let url = SQLiteTestFiles.databaseURL("account-inbox")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let accounts = ["first", "second"].map { id in
            Account(id: AccountID(id), displayName: id,
                    email: EmailAddress("\(id)@example.com"),
                    imapHost: "imap.example.com", smtpHost: "smtp.example.com")
        }
        try store.cacheAccounts(accounts)
        try store.cacheMailboxes(accounts.map { account in
            Mailbox(id: MailboxID("\(account.id.rawValue)-inbox"), accountID: account.id,
                    name: "Inbox", path: "INBOX", specialUse: nil)
        })
        try store.cacheThread(MailThread(
            id: ThreadID("same-thread"), accountID: accounts[0].id,
            subjectNormalized: "shared", participantEmails: [accounts[0].email]
        ))
        for (index, account) in accounts.enumerated() {
            let message = MessageSummary(
                id: MessageID("message-\(account.id.rawValue)"),
                threadID: ThreadID("same-thread"), from: account.email,
                subject: "Shared", preview: "Private \(account.id.rawValue)",
                smartCategory: .personal, labels: [], isSeen: false,
                mailboxPath: "INBOX", isDeleted: false, body: "Private body",
                sentAt: Date(timeIntervalSince1970: Double(index + 1))
            )
            _ = try store.commitIncomingMessage(
                message, metadata: IncomingMessageSearchMetadata(
                    to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []
                ), accountID: account.id, mailboxPath: "INBOX", uidValidity: 10,
                uid: index + 1, notificationEligible: false
            )
        }
        let repository = InboxProjectionRepository(source: CoreInboxProjectionSource(
            store: store, accountID: accounts[1].id
        ))

        let page = try await repository.mailboxPage(limit: 1, query: "", forceReload: false)
        let mailboxes = try await repository.mailSearchMailboxes(forceReload: false)
        let ownDetail = try await repository.threadDetail(messageID: "message-second")
        let foreignDetail = try await repository.threadDetail(messageID: "message-first")

        XCTAssertEqual(page.rows.count, 1)
        XCTAssertEqual(page.rows.first?.id, "message-second")
        XCTAssertEqual(page.totalRowCount, 1)
        XCTAssertEqual(page.accounts.map(\.id), [accounts[1].id])
        XCTAssertEqual(mailboxes.map(\.id), [MailboxID("second-inbox")])
        XCTAssertEqual(ownDetail.messages.map(\.id), ["message-second"])
        XCTAssertFalse(ownDetail.participants.contains(accounts[0].email.rawValue))
        XCTAssertTrue(foreignDetail.messages.isEmpty)
    }

    func testThreadDetailProjectionPreservesDirectAttachmentMetadata() async throws {
        let attachment = MailAttachment(
            id: "part-2", filename: "receipt.pdf", mimeType: "application/pdf",
            disposition: "attachment", byteCount: 12, contentDigest: "digest"
        )
        let sourceMessage = MessageSummary(
            id: MessageID("with-attachment"), threadID: ThreadID("attachment-thread"),
            from: EmailAddress("sender@example.com"), subject: "Receipt", preview: "Attached",
            smartCategory: .personal, labels: [], isSeen: true,
            mailboxPath: "INBOX", isDeleted: false, body: "Receipt attached", attachments: [attachment]
        )
        let source = RecordingInboxProjectionSource(
            messages: [listMessage(id: "with-attachment", threadID: "attachment-thread", sentAt: 1)],
            details: [sourceMessage]
        )
        let repository = InboxProjectionRepository(source: source)

        _ = try await repository.mailboxPage(limit: 20, query: "", forceReload: false)
        let detail = try await repository.threadDetail(messageID: "with-attachment")

        XCTAssertEqual(detail.messages.first?.attachments, [attachment])
    }

    func testSQLiteReaderProjectsPersistedDirectAttachmentWithScopedIdentity() async throws {
        let url = SQLiteTestFiles.databaseURL("direct-reader-attachment")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let account = Account(
            id: AccountID("attachment-account"), displayName: "Attachment",
            email: EmailAddress("attachment@example.com"),
            imapHost: "imap.example.com", smtpHost: "smtp.example.com"
        )
        try store.cacheAccounts([account])
        _ = try store.replaceMailSource(
            AccountMailSource(
                accountID: account.id, kind: .direct, mode: nil,
                nodeID: nil, logicalMailboxID: nil,
                providerIdentity: nil, generation: 1
            ),
            expectedGeneration: 0
        )
        let message = MessageSummary(
            id: MessageID("attachment-message"), threadID: nil,
            from: EmailAddress("sender@example.com"), subject: "Receipt",
            preview: "Attached", smartCategory: .personal
        )
        let payload = IncomingMessageAttachmentPayload(
            partPath: "2.1", filename: "receipt.pdf",
            mimeType: "application/pdf", data: Data("receipt bytes".utf8)
        )
        _ = try store.commitIncomingMessage(
            message,
            metadata: IncomingMessageSearchMetadata(
                to: [], cc: [], bcc: [],
                attachments: [.init(filename: payload.filename, mimeType: payload.mimeType)],
                messageIdentifiers: []
            ),
            attachments: [payload], accountID: account.id,
            mailboxPath: "INBOX", uidValidity: 1, uid: 1,
            notificationEligible: false
        )
        let repository = InboxProjectionRepository(source: CoreInboxProjectionSource(
            store: store, accountID: account.id
        ))

        let detail = try await repository.threadDetail(messageID: message.id.rawValue)

        let attachment = try XCTUnwrap(detail.messages.first?.attachments.first)
        XCTAssertEqual(attachment.filename, "receipt.pdf")
        XCTAssertEqual(attachment.byteCount, 13)
        XCTAssertEqual(attachment.mimeType, "application/pdf")
        XCTAssertEqual(
            DirectIncomingAttachmentID.decode(attachment.id),
            DirectIncomingAttachmentID(
                accountID: account.id, messageID: message.id,
                partPath: "2.1", sourceGeneration: 1
            )
        )
    }

    func testSentReaderDoesNotMixAccountsWithTheSameThreadID() async throws {
        let url = SQLiteTestFiles.databaseURL("sent-reader-owner")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let accounts = ["first", "second"].map { id in
            Account(id: AccountID(id), displayName: id,
                    email: EmailAddress("\(id)@example.com"),
                    imapHost: "imap.example.com", smtpHost: "smtp.example.com")
        }
        try store.cacheAccounts(accounts)
        try store.cacheThread(MailThread(
            id: ThreadID("same-thread-id"), accountID: accounts[0].id,
            subjectNormalized: "shared subject", participantEmails: [accounts[0].email]
        ))
        let actor = Actor(id: "user", kind: .user, displayName: "User", permissions: .guiUser)
        var sentIDs: [MessageID] = []
        for account in accounts {
            let draft = Draft(
                id: DraftID("draft-\(account.id.rawValue)"), accountID: account.id,
                from: account.email, to: [EmailAddress("recipient@example.com")],
                cc: [], bcc: [], subject: "Shared subject",
                bodyPlain: "Private body for \(account.id.rawValue)", createdBy: actor.id,
                aiGenerated: false, sourceThreadID: ThreadID("same-thread-id")
            )
            sentIDs.append(try store.recordDirectSentMessage(draft: draft, actor: actor).id)
        }
        let repository = InboxProjectionRepository(source: CoreInboxProjectionSource(store: store))
        _ = try await repository.mailboxPage(limit: 20, query: "", forceReload: false)

        let detail = try await repository.threadDetail(messageID: sentIDs[1].rawValue)

        XCTAssertEqual(detail.messages.map(\.id), [sentIDs[1].rawValue])
        XCTAssertFalse(detail.participants.contains("first@example.com"))
    }

    func testLegacySentReplyReaderIncludesSelectedSentCopyWithoutInbox() async throws {
        let url = SQLiteTestFiles.databaseURL("legacy-sent-reader")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let accounts = ["first", "second"].map { id in
            Account(id: AccountID(id), displayName: id,
                    email: EmailAddress("\(id)@example.com"),
                    imapHost: "imap.example.com", smtpHost: "smtp.example.com")
        }
        try store.cacheAccounts(accounts)
        let actor = Actor(id: "user", kind: .user, displayName: "User", permissions: .guiUser)
        var sentIDs: [MessageID] = []
        for account in accounts {
            let draft = Draft(
                id: DraftID("legacy-\(account.id.rawValue)"), accountID: account.id,
                from: account.email, to: [EmailAddress("recipient@example.com")],
                cc: [], bcc: [], subject: "Re: Shared subject",
                bodyPlain: "Private body for \(account.id.rawValue)", createdBy: actor.id,
                aiGenerated: false, sourceThreadID: ThreadID("thr_uid_legacy")
            )
            sentIDs.append(try store.recordDirectSentMessage(draft: draft, actor: actor).id)
        }
        let repository = InboxProjectionRepository(source: CoreInboxProjectionSource(store: store))
        _ = try await repository.mailboxPage(limit: 20, query: "", forceReload: false)

        let detail = try await repository.threadDetail(messageID: sentIDs[1].rawValue)

        XCTAssertEqual(detail.messages.map(\.id), [sentIDs[1].rawValue])
        XCTAssertFalse(detail.participants.contains("first@example.com"))
    }

    func testSidebarUnreadBadgeDoesNotDependOnLoadedPage() async throws {
        var messages: [MailboxListMessage] = []
        for index in 0..<400 {
            let isSeen = (index >= 176 && index < 200) || index >= 314
            messages.append(listMessage(
                id: "msg_\(index)",
                threadID: "thread_\(index)",
                sentAt: Double(400 - index),
                isSeen: isSeen
            ))
        }
        let source = RecordingInboxProjectionSource(messages: messages)
        let repository = InboxProjectionRepository(source: source)

        let first = try await repository.mailboxPage(limit: 200, query: "", forceReload: false)
        let second = try await repository.mailboxPage(limit: 400, query: "", forceReload: false)

        XCTAssertEqual(first.sidebarItems.first { $0.title == "Smart Inbox" }?.badge, 290)
        XCTAssertEqual(second.sidebarItems.first { $0.title == "Smart Inbox" }?.badge, 290)
        XCTAssertEqual(source.unreadCountReadCount, 1)
    }

    func testInitialMailboxPageIsBoundedAndReusesIndexWithoutReadingBodies() async throws {
        let source = RecordingInboxProjectionSource(messages: makeMessages(count: 10_000))
        let repository = InboxProjectionRepository(source: source)

        let first = try await repository.mailboxPage(limit: 200, query: "", forceReload: false)
        let second = try await repository.mailboxPage(limit: 400, query: "", forceReload: false)

        XCTAssertEqual(first.rows.count, 200)
        XCTAssertEqual(first.totalRowCount, 10_000)
        XCTAssertTrue(first.hasMoreRows)
        XCTAssertEqual(second.rows.count, 400)
        let indexBuildCount = await repository.indexBuildCount
        XCTAssertEqual(indexBuildCount, 1)
        let loadedRowCount = await repository.loadedRowCount
        XCTAssertEqual(loadedRowCount, 400)
        XCTAssertEqual(source.completeMessageReadCount, 0)
    }

    /// ST-5: "load more" reads the longer Inbox page and nothing it already has. The folder's
    /// totals are the ones already counted, and a Sent page without a cursor is all of Sent.
    func testLoadingMoreRowsRecountsNothing() async throws {
        let source = RecordingInboxProjectionSource(
            messages: makeMessages(count: 1_000), sentMessages: makeMessages(count: 50)
        )
        let repository = InboxProjectionRepository(source: source)

        let first = try await repository.mailboxPage(limit: 200, query: "", forceReload: false)
        let countsAfterFirst = source.countReadCount
        let sentReadsAfterFirst = source.sentReads
        let second = try await repository.mailboxPage(limit: 400, query: "", forceReload: false)
        let third = try await repository.mailboxPage(limit: 600, query: "", forceReload: false)

        XCTAssertEqual(first.totalRowCount, 1_000)
        XCTAssertEqual(second.rows.count, 400)
        XCTAssertEqual(third.rows.count, 600)
        XCTAssertEqual(third.totalRowCount, 1_000)
        XCTAssertEqual(third.sentRows.count, 50)
        XCTAssertFalse(third.hasMoreSentRows)
        XCTAssertEqual(source.countReadCount, countsAfterFirst, "loading more recounted the folders")
        XCTAssertEqual(source.sentReads, sentReadsAfterFirst, "loading more read Sent past its end")

        // A reload reads the mail as it is now.
        _ = try await repository.mailboxPage(limit: 600, query: "", forceReload: true)
        XCTAssertGreaterThan(source.countReadCount, countsAfterFirst)
    }

    /// B3 (#32): "load more" reads only the page after the loaded rows' cursor, and the rows it had stay as they
    /// were; a refresh reads the whole window again from page 1 in one call.
    func testLoadingMoreReadsOnlyThePageAfterTheCursor() async throws {
        let source = RecordingInboxProjectionSource(messages: makeMessages(count: 1_000))
        let repository = InboxProjectionRepository(source: source)

        let first = try await repository.mailboxPage(query: "", forceReload: false)
        let second = try await repository.mailboxPage(query: "", forceReload: false, loadingMore: true)

        XCTAssertEqual(first.rows.count, 200)
        XCTAssertEqual(second.rows.count, 400)
        XCTAssertEqual(Array(second.rows.prefix(200)), first.rows)
        XCTAssertEqual(second.rows.map(\.id), (0..<400).map { "msg_\($0)" })
        XCTAssertTrue(second.hasMoreRows)
        XCTAssertEqual(source.rowReads.map(\.limit), [200, 200])
        XCTAssertNil(source.rowReads[0].after)
        XCTAssertNotNil(source.rowReads[1].after, "the second page reads after the first page's cursor")

        // The mail changed: the window (two pages) is read again from page 1.
        let refreshed = try await repository.mailboxPage(query: "", forceReload: true)
        XCTAssertEqual(refreshed.rows.count, 400)
        XCTAssertEqual(source.rowReads.last, .init(after: nil, limit: 400))
        XCTAssertEqual(source.rowReads.count, 3)
    }

    /// Unread only (the iPhone's filter) is another list for the core (`mailboxQuery.unreadOnly`): the Inbox and Sent
    /// read again with it at the window they had, the counts beside them stay, and turning it off again goes back to
    /// the index already read for the whole list.
    func testUnreadOnlyReadsTheInboxAndSentAgainAtTheirWindow() async throws {
        let source = RecordingInboxProjectionSource(messages: makeMessages(count: 1_000))
        let repository = InboxProjectionRepository(source: source)
        _ = try await repository.mailboxPage(query: "", forceReload: false)
        _ = try await repository.mailboxPage(query: "", forceReload: false, loadingMore: true)
        XCTAssertEqual(source.rowReads.map(\.unreadOnly), [false, false])

        let unread = try await repository.mailboxPage(query: "", unreadOnly: true, forceReload: false)
        XCTAssertEqual(unread.rows.count, 400, "the filter keeps the window: the list shows the same rows, filtered")
        XCTAssertEqual(source.rowReads.last, .init(after: nil, limit: 400, unreadOnly: true))
        XCTAssertEqual(source.sentReads.last?.unreadOnly, true, "Sent is read for Unread only too")
        XCTAssertEqual(source.unreadCountReadCount, 1, "the counts don't depend on the filter")

        let reads = source.rowReads.count
        let sentReads = source.sentReads.count
        let whole = try await repository.mailboxPage(query: "", forceReload: false)
        XCTAssertEqual(whole.rows.count, 400)
        XCTAssertEqual(source.rowReads.count, reads, "the whole list's index was parked: nothing is read again")
        XCTAssertEqual(source.sentReads.count, sentReads)
        let grown = try await repository.mailboxPage(query: "", forceReload: false, loadingMore: true)
        XCTAssertEqual(grown.rows.count, 600)
        XCTAssertEqual(source.rowReads.last?.unreadOnly, false, "a page more of the whole list reads it without the filter")
    }

    /// B3 (#32): a cursor the store moved past (`stale_cursor`) reads the grown window again from page 1.
    func testStaleCursorReadsTheWindowAgainFromPageOne() async throws {
        let source = RecordingInboxProjectionSource(messages: makeMessages(count: 1_000))
        let repository = InboxProjectionRepository(source: source)

        _ = try await repository.mailboxPage(query: "", forceReload: false)
        source.makeCursorsStale()
        let grown = try await repository.mailboxPage(query: "", forceReload: false, loadingMore: true)

        XCTAssertEqual(grown.rows.map(\.id), (0..<400).map { "msg_\($0)" })
        XCTAssertEqual(source.rowReads.map(\.limit), [200, 200, 400])
        XCTAssertEqual(source.rowReads.map { $0.after == nil }, [true, false, true])
    }

    func testTheListEndsWhereTheCursorDoes() async throws {
        let source = RecordingInboxProjectionSource(messages: makeMessages(count: 250))
        let repository = InboxProjectionRepository(source: source)

        let first = try await repository.mailboxPage(query: "", forceReload: false)
        let second = try await repository.mailboxPage(query: "", forceReload: false, loadingMore: true)
        let third = try await repository.mailboxPage(query: "", forceReload: false, loadingMore: true)

        XCTAssertTrue(first.hasMoreRows)
        XCTAssertEqual(second.rows.count, 250)
        XCTAssertFalse(second.hasMoreRows)
        XCTAssertEqual(third.rows.count, 250)
        XCTAssertEqual(source.rowReads.count, 2, "past the list's end nothing is read")
    }

    func testSentProjectionRemainsVisibleWhenInboxIsEmptyAndPaginatesIndependently() async throws {
        let source = RecordingInboxProjectionSource(
            messages: [], sentMessages: makeMessages(count: 250)
        )
        let repository = InboxProjectionRepository(source: source)

        let first = try await repository.mailboxPage(limit: 200, query: "", forceReload: false)
        let second = try await repository.mailboxPage(limit: 400, query: "", forceReload: false)

        XCTAssertTrue(first.rows.isEmpty)
        XCTAssertEqual(first.sentRows.count, 200)
        XCTAssertTrue(first.hasMoreSentRows)
        XCTAssertEqual(second.sentRows.count, 250)
        XCTAssertFalse(second.hasMoreSentRows)
        XCTAssertNotEqual(first.revision, second.revision,
                          "loading the next Sent page must publish new list content")
    }

    /// #97: Sent is a cursor page that grows with the Inbox's window. "Load more" reads only the page after Sent's
    /// cursor, the rows it had stay as they were, a refresh reads the window again from page 1, and a stale cursor
    /// reads the grown window again from page 1.
    func testSentLoadsMoreOnePageAfterItsCursor() async throws {
        let source = RecordingInboxProjectionSource(messages: [], sentMessages: makeMessages(count: 450))
        let repository = InboxProjectionRepository(source: source)

        let first = try await repository.mailboxPage(query: "", forceReload: false)
        let second = try await repository.mailboxPage(query: "", forceReload: false, loadingMore: true)
        XCTAssertEqual(first.sentRows.map(\.id), (0..<200).map { "msg_\($0)" })
        XCTAssertEqual(second.sentRows.map(\.id), (0..<400).map { "msg_\($0)" })
        XCTAssertTrue(second.hasMoreSentRows)
        XCTAssertEqual(source.sentReads, [.init(after: nil, limit: 200), .init(after: "offset:200", limit: 200)])

        // The mail changed: Sent's window (two pages) is read again from page 1.
        _ = try await repository.mailboxPage(query: "", forceReload: true)
        XCTAssertEqual(source.sentReads.last, .init(after: nil, limit: 400))

        source.makeCursorsStale()
        let grown = try await repository.mailboxPage(query: "", forceReload: false, loadingMore: true)
        XCTAssertEqual(grown.sentRows.map(\.id), (0..<450).map { "msg_\($0)" })
        XCTAssertFalse(grown.hasMoreSentRows)
        XCTAssertEqual(Array(source.sentReads.suffix(2)), [.init(after: "offset:400", limit: 200), .init(after: nil, limit: 600)])
    }

    func testSelectingTabLoadsThatSplitsRows() async throws {
        let messages = makeMessages(count: 6)
        let newsletters = InboxSplitID("newsletters")
        let source = RecordingInboxProjectionSource(
            messages: messages,
            splitOf: [MessageID("msg_1"): newsletters, MessageID("msg_4"): newsletters]
        )
        let repository = InboxProjectionRepository(source: source)

        let important = try await repository.mailboxPage(limit: 200, query: "", split: .important, forceReload: false)
        let split = try await repository.mailboxPage(limit: 200, query: "", split: newsletters, forceReload: false)
        let whole = try await repository.mailboxPage(limit: 200, query: "", split: nil, forceReload: false)

        XCTAssertEqual(important.rows.map(\.id), ["msg_0", "msg_2", "msg_3", "msg_5"])
        XCTAssertEqual(split.rows.map(\.id), ["msg_1", "msg_4"])
        XCTAssertEqual(split.totalRowCount, 2)
        XCTAssertEqual(whole.rows.count, 6)
        XCTAssertEqual(source.listReadSplits, [.important, newsletters, nil])
        XCTAssertEqual(source.unreadCountReadCount, 1, "the Inbox's unread total doesn't depend on the split")
    }

    func testInboxPageBeyondFirstPageStaysInSplit() async throws {
        let messages = makeMessages(count: 600)
        let updates = InboxSplitID("updates")
        var splitOf: [MessageID: InboxSplitID] = [:]
        for message in messages.enumerated() where message.offset.isMultiple(of: 2) { splitOf[message.element.id] = updates }
        let source = RecordingInboxProjectionSource(messages: messages, splitOf: splitOf)
        let repository = InboxProjectionRepository(source: source)

        let first = try await repository.mailboxPage(limit: 200, query: "", split: updates, forceReload: false)
        let second = try await repository.mailboxPage(limit: 400, query: "", split: updates, forceReload: false)

        XCTAssertEqual(first.rows.count, 200)
        XCTAssertTrue(first.hasMoreRows)
        XCTAssertEqual(second.rows.count, 300)
        XCTAssertFalse(second.hasMoreRows)
        XCTAssertTrue(second.rows.allSatisfy { splitOf[MessageID($0.id)] == updates })
        XCTAssertEqual(source.listReadSplits, [updates, updates])
    }

    func testSelectedThreadReadsOnlyConversationMessageIDs() async throws {
        let messages = [
            listMessage(id: "new", threadID: "shared", sentAt: 20),
            listMessage(id: "old", threadID: "shared", sentAt: 10),
            listMessage(id: "other", threadID: "other", sentAt: 30),
        ]
        let source = RecordingInboxProjectionSource(messages: messages)
        let repository = InboxProjectionRepository(source: source)

        _ = try await repository.mailboxPage(limit: 200, query: "", forceReload: false)
        _ = try await repository.threadDetail(messageID: "new")

        XCTAssertEqual(Set(source.completeReadIDs.last ?? []), Set([MessageID("new"), MessageID("old")]))
    }

    func testMailSearchMailboxMetadataIsBoundedCachedAndReloadable() async throws {
        let initial = (0...MailSearchMailbox.maximumMetadataCount).map { index in
            Mailbox(
                id: MailboxID("mailbox-\(index)"),
                accountID: AccountID("account"),
                name: index == 0 ? "" : "Mailbox \(index)",
                path: "Path \(index)",
                specialUse: nil
            )
        }
        let source = RecordingInboxProjectionSource(messages: [], mailboxes: initial)
        let repository = InboxProjectionRepository(source: source)

        let first = try await repository.mailSearchMailboxes(forceReload: false)
        let cached = try await repository.mailSearchMailboxes(forceReload: false)
        source.replaceMailboxes([
            Mailbox(
                id: MailboxID("new"),
                accountID: AccountID("account"),
                name: "New mailbox",
                path: "New",
                specialUse: nil
            )
        ])
        let reloaded = try await repository.mailSearchMailboxes(forceReload: true)

        XCTAssertEqual(first.count, MailSearchMailbox.maximumMetadataCount)
        XCTAssertEqual(first.first?.displayName, "Path 0")
        XCTAssertEqual(cached, first)
        XCTAssertEqual(reloaded.map(\.id), [MailboxID("new")])
        XCTAssertEqual(source.mailboxReadLimits, [MailSearchMailbox.maximumMetadataCount, MailSearchMailbox.maximumMetadataCount])
    }

    func testMailboxDirectoryListsTheSelectedAccountsFoldersWithUnreadCounts() async throws {
        let url = SQLiteTestFiles.databaseURL("mailbox-directory")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let accounts = ["first", "second"].map { id in
            Account(id: AccountID(id), displayName: id.capitalized,
                    email: EmailAddress("\(id)@example.com"),
                    imapHost: "imap.example.com", smtpHost: "smtp.example.com")
        }
        try store.cacheAccounts(accounts)
        try store.cacheMailboxes(accounts.flatMap { account in
            [
                Mailbox(id: MailboxID("\(account.id.rawValue)-inbox"), accountID: account.id,
                        name: "INBOX", path: "INBOX", specialUse: "\\Inbox"),
                Mailbox(id: MailboxID("\(account.id.rawValue)-trash"), accountID: account.id,
                        name: "Trash", path: "Trash", specialUse: "\\Trash"),
            ]
        })
        let messages: [(String, Account, String, Bool)] = [
            ("f1", accounts[0], "INBOX", false),
            ("f2", accounts[0], "INBOX", true),
            ("s1", accounts[1], "INBOX", false),
            ("s2", accounts[1], "INBOX", false),
            ("s3", accounts[1], "Receipts", false),
        ]
        for (index, entry) in messages.enumerated() {
            _ = try store.commitIncomingMessage(
                MessageSummary(
                    id: MessageID(entry.0), threadID: ThreadID("t-\(entry.0)"), from: entry.1.email,
                    subject: "Subject", preview: "Preview", smartCategory: .personal, labels: [],
                    isSeen: entry.3, mailboxPath: entry.2, isDeleted: false,
                    sentAt: Date(timeIntervalSince1970: Double(index + 1))
                ),
                metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
                accountID: entry.1.id, mailboxPath: entry.2, uidValidity: 1, uid: index + 1,
                notificationEligible: false
            )
        }

        let all = try await InboxProjectionRepository(source: CoreInboxProjectionSource(store: store))
            .mailboxDirectory()
        let selected = try await InboxProjectionRepository(source: CoreInboxProjectionSource(
            store: store, accountID: accounts[1].id
        )).mailboxDirectory()

        XCTAssertEqual(all.map(\.title), ["First", "Second"])
        XCTAssertEqual(all.first?.folders.map(\.path), ["INBOX", "Trash"])
        XCTAssertEqual(all.first?.folders.map(\.unread), [1, 0])
        XCTAssertEqual(selected.map(\.id), [accounts[1].id])
        XCTAssertEqual(selected.first?.folders.map(\.name), ["Inbox", "Trash", "Receipts"])
        XCTAssertEqual(selected.first?.folders.map(\.role), [.inbox, .trash, .other])
        XCTAssertEqual(selected.first?.folders.map(\.unread), [2, 0, 1])
        XCTAssertEqual(
            try CoreInboxProjectionSource(store: store, accountID: accounts[1].id)
                .folderUnreadCounts(accountID: accounts[0].id),
            [:],
            "an account-scoped source never reads another account's counts"
        )
        // The paths-only read (ST-3) lists the folders the counts do, for each account the source covers.
        for account in accounts {
            XCTAssertEqual(
                try CoreInboxProjectionSource(store: store).folderPaths(accountID: account.id),
                Set(try CoreInboxProjectionSource(store: store).folderUnreadCounts(accountID: account.id).keys)
            )
        }
        XCTAssertEqual(
            try CoreInboxProjectionSource(store: store, accountID: accounts[1].id).folderPaths(accountID: accounts[0].id), [],
            "an account-scoped source never reads another account's folders"
        )
    }

    func testRecentCorrespondentsMergeTheSourcesAccountsAndSkipEveryOwnAddress() async throws {
        let url = SQLiteTestFiles.databaseURL("recent-correspondents")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let accounts = ["first", "second"].map { id in
            Account(id: AccountID(id), displayName: id.capitalized,
                    email: EmailAddress("\(id)@example.com"),
                    imapHost: "imap.example.com", smtpHost: "smtp.example.com")
        }
        try store.cacheAccounts(accounts)
        let messages: [(String, Account, String, [String], Double)] = [
            ("f1", accounts[0], "ada@example.com", ["first@example.com"], 10),
            ("f2", accounts[0], "first@example.com", ["second@example.com", "bea@example.com"], 30),
            ("s1", accounts[1], "cal@example.com", ["second@example.com"], 20),
            ("s2", accounts[1], "first@example.com", ["second@example.com"], 40),
        ]
        for (index, entry) in messages.enumerated() {
            _ = try store.commitIncomingMessage(
                MessageSummary(
                    id: MessageID(entry.0), threadID: ThreadID("t-\(entry.0)"), from: EmailAddress(entry.2),
                    subject: "Subject", preview: "Preview", smartCategory: .personal, labels: [],
                    isSeen: true, mailboxPath: "INBOX", isDeleted: false, body: "Preview",
                    sentAt: Date(timeIntervalSince1970: entry.4), to: entry.3.map { EmailAddress($0) }
                ),
                metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
                accountID: entry.1.id, mailboxPath: "INBOX", uidValidity: 1, uid: index + 1,
                notificationEligible: false
            )
        }
        let own: Set<String> = ["first@example.com", "second@example.com"]

        let all = try await InboxProjectionRepository(source: CoreInboxProjectionSource(store: store))
            .recentCorrespondents(ownAddresses: own)
        let selected = try await InboxProjectionRepository(source: CoreInboxProjectionSource(
            store: store, accountID: accounts[1].id
        )).recentCorrespondents(ownAddresses: own)

        XCTAssertEqual(all.map(\.address), ["bea@example.com", "cal@example.com", "ada@example.com"])
        XCTAssertEqual(selected.map(\.address), ["cal@example.com"])
        XCTAssertEqual(
            try CoreInboxProjectionSource(store: store, accountID: accounts[1].id)
                .recentCorrespondents(accountID: accounts[0].id, ownAddresses: own),
            [],
            "an account-scoped source never reads another account's correspondents"
        )
    }

    private func makeMessages(count: Int) -> [MailboxListMessage] {
        (0..<count).map { index in
            listMessage(id: "msg_\(index)", threadID: "thread_\(index)", sentAt: Double(count - index))
        }
    }

    private func listMessage(
        id: String,
        threadID: String,
        sentAt: Double,
        isSeen: Bool = false
    ) -> MailboxListMessage {
        MailboxListMessage(
            id: MessageID(id),
            threadID: ThreadID(threadID),
            from: EmailAddress("sender@example.com"),
            subject: "Subject \(id)",
            preview: "Preview \(id)",
            smartCategory: .personal,
            isSeen: isSeen,
            sentAt: Date(timeIntervalSince1970: sentAt)
        )
    }

    func testFolderRowsListOneAccountsFolderNewestFirst() async throws {
        let url = SQLiteTestFiles.databaseURL("folder-rows")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let account = Account(id: AccountID("a"), displayName: "A", email: EmailAddress("a@example.com"),
                              imapHost: "imap.example.com", smtpHost: "smtp.example.com")
        try store.cacheAccounts([account])
        try store.cacheMailboxes([
            Mailbox(id: MailboxID("a-inbox"), accountID: account.id, name: "Inbox", path: "INBOX", specialUse: nil),
            Mailbox(id: MailboxID("a-sent"), accountID: account.id, name: "Sent", path: "Sent", specialUse: "\\Sent"),
        ])
        for (index, (id, path)) in [("s-old", "Sent"), ("i-1", "INBOX"), ("s-new", "Sent")].enumerated() {
            _ = try store.commitIncomingMessage(
                MessageSummary(id: MessageID(id), threadID: nil, from: account.email, subject: id, preview: "",
                               smartCategory: .personal, labels: [], isSeen: true, mailboxPath: path, isDeleted: false,
                               body: "", sentAt: Date(timeIntervalSince1970: Double(index + 1))),
                metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
                accountID: account.id, mailboxPath: path, uidValidity: 1, uid: index + 1, notificationEligible: false
            )
        }
        let repository = InboxProjectionRepository(source: CoreInboxProjectionSource(store: store, accountID: account.id))

        let sent = try await repository.folderRows(accountID: account.id, path: "Sent")
        let foreign = try await repository.folderRows(accountID: AccountID("other"), path: "Sent")

        XCTAssertEqual(sent.map(\.id), ["s-new", "s-old"])
        XCTAssertEqual(foreign, [])
        // #97: a by-message row is the row of its message alone, as the list built it from `MailboxPage` before.
        XCTAssertEqual(
            sent, try store.folderListMessages(accountID: account.id, mailboxPath: "Sent", limit: 10).map(MessageRowModel.init(message:))
        )
        XCTAssertEqual(sent.map(\.threadMessageCount), [1, 1])
    }

    /// #120: an account's Inbox and its split tabs list conversations, as the All-accounts Inbox does (one row of a
    /// 7-message conversation with its count); Sent and other folders stay one row per message (#97). The iPhone's
    /// and the Mac's account-scoped Inbox read `folderRows(path: INBOX)`, or with split tabs `inboxSplitRows`.
    func testAccountInboxAndItsSplitTabsGroupConversationsWhileSentAndFoldersStayPerMessage() async throws {
        let url = SQLiteTestFiles.databaseURL("account-inbox-grouping")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let account = Account(id: AccountID("a"), displayName: "A", email: EmailAddress("a@example.com"),
                              imapHost: "imap.example.com", smtpHost: "smtp.example.com")
        try store.cacheAccounts([account])
        try store.cacheMailboxes([
            Mailbox(id: MailboxID("a-inbox"), accountID: account.id, name: "Inbox", path: "INBOX", specialUse: nil),
            Mailbox(id: MailboxID("a-sent"), accountID: account.id, name: "Sent", path: "Sent", specialUse: "\\Sent"),
            Mailbox(id: MailboxID("a-work"), accountID: account.id, name: "Work", path: "Work", specialUse: nil),
        ])
        var placed: [(id: String, thread: String, path: String)] = (1...7).map { ("long-\($0)", "long", "INBOX") }
        placed += [("solo", "solo", "INBOX"), ("sent-1", "long", "Sent"), ("sent-2", "long", "Sent"),
                   ("work-1", "work", "Work"), ("work-2", "work", "Work")]
        for (index, message) in placed.enumerated() {
            _ = try store.commitIncomingMessage(
                MessageSummary(id: MessageID(message.id), threadID: ThreadID(message.thread), from: account.email,
                               subject: message.thread, preview: "", smartCategory: .personal, labels: [], isSeen: true,
                               mailboxPath: message.path, isDeleted: false, body: "",
                               sentAt: Date(timeIntervalSince1970: Double(index + 1))),
                metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
                accountID: account.id, mailboxPath: message.path, uidValidity: 1, uid: index + 1, notificationEligible: false
            )
        }
        let repository = InboxProjectionRepository(source: CoreInboxProjectionSource(store: store, accountID: account.id))

        let inbox = try await repository.folderRows(accountID: account.id, path: "INBOX")
        XCTAssertEqual(inbox.map(\.id), ["solo", "long-7"])
        XCTAssertEqual(inbox.map(\.threadMessageCount), [1, 7])
        let lowercased = try await repository.folderRows(accountID: account.id, path: "Inbox")
        XCTAssertEqual(lowercased.map(\.id), ["solo", "long-7"])
        // Paged by one, the conversation is still one row.
        let first = try await repository.folderRows(accountID: account.id, path: "INBOX", after: nil, limit: 1)
        let second = try await repository.folderRows(accountID: account.id, path: "INBOX", after: first.next, limit: 1)
        XCTAssertEqual((first.rows + second.rows).map(\.id), ["solo", "long-7"])

        let sent = try await repository.folderRows(accountID: account.id, path: "Sent")
        let work = try await repository.folderRows(accountID: account.id, path: "Work")
        XCTAssertEqual(sent.map(\.id), ["sent-2", "sent-1"])
        XCTAssertEqual(work.map(\.id), ["work-2", "work-1"])
        let split = try await repository.inboxSplitRows(accountID: account.id, split: .important)
        // With no splits set, Important is the whole Inbox, and lists its conversations too (the iPhone's account
        // Inbox with split chips, the Mac's list under an account scope).
        XCTAssertEqual(split.map(\.id), ["solo", "long-7"])
        XCTAssertEqual(split.map(\.threadMessageCount), [1, 7])
    }

    func testDeviceSourceListsEveryDirectAndMirroredSyncNodeAccount() throws {
        let fixture = try TwoDirectAccountsFixture(testCase: self, withNodeAccount: true)
        let source = CoreInboxProjectionSource(store: try fixture.store(), scope: .deviceDirect)
        let rows = try source.mailboxRows(query: "", split: nil, unreadOnly: false, after: nil, limit: 10).rows
        XCTAssertEqual(rows.map(\.id), ["msg_node_1", "msg_first_2", "msg_second_1", "msg_first_1"])
        XCTAssertEqual(Set(try source.accounts().map(\.id)), [fixture.first.id, fixture.second.id, fixture.node!.id])
        XCTAssertEqual(try source.mailboxUnreadConversationCounts(query: "").total, 4)
        XCTAssertEqual(try source.mailboxListMessageCount(query: "", split: nil), 4)
        XCTAssertEqual(try source.folderRows(accountID: fixture.node!.id, path: "INBOX", unreadOnly: false, after: nil, limit: 10).rows.map(\.id), ["msg_node_1"])
        // The All tab reads the plain Inbox, whole and per account.
        XCTAssertEqual(try source.mailboxRows(query: "", split: .all, unreadOnly: false, after: nil, limit: 10).rows.map(\.id), rows.map(\.id))
        XCTAssertEqual(try source.mailboxListMessageCount(query: "", split: .all), 4)
        XCTAssertEqual(try source.inboxSplitRows(accountID: fixture.node!.id, split: .all, unreadOnly: false, after: nil, limit: 10).rows.map(\.id),
                       ["msg_node_1"])
        XCTAssertEqual(try source.accountID(containing: MessageID("msg_node_1")), fixture.node!.id)
    }

    /// An account in Sync Node fallback is synced by this device while its Node is away: it
    /// stays served, its mail where it was.
    func testDeviceSourceServesAnAccountInSyncNodeFallback() throws {
        let fixture = try TwoDirectAccountsFixture(testCase: self, withNodeAccount: true)
        let store = try fixture.store()
        let node = try store.mailSource(accountID: fixture.node!.id)
        _ = try store.replaceMailSource(node.withMode(.fallback), expectedGeneration: node.generation)
        let source = CoreInboxProjectionSource(store: store, scope: .deviceDirect)
        XCTAssertEqual(Set(try source.accounts().map(\.id)), [fixture.first.id, fixture.second.id, fixture.node!.id])
        XCTAssertEqual(try source.accountID(containing: MessageID("msg_node_1")), fixture.node!.id)
        let authority = try source.readAuthority().deviceDirect
        XCTAssertEqual(authority?.fallbackAccountIDs, [fixture.node!.id])
        XCTAssertEqual(authority?.directSyncAccountIDs, [fixture.first.id, fixture.second.id, fixture.node!.id])
    }

    func testDeviceDirectAuthorityChangesWhenAnAccountIsResourced() throws {
        let fixture = try TwoDirectAccountsFixture(testCase: self)
        let source = CoreInboxProjectionSource(store: try fixture.store(), scope: .deviceDirect)
        let before = try source.readAuthority()
        XCTAssertEqual(before.deviceDirect?.generations, [fixture.first.id: 1, fixture.second.id: 1])
        try fixture.switchToNode(fixture.second)
        let after = try source.readAuthority()
        XCTAssertNotEqual(before, after)
        XCTAssertEqual(after.deviceDirect?.generations, [fixture.first.id: 1, fixture.second.id: 2])
        XCTAssertEqual(after.deviceDirect?.nodeAccountIDs, [fixture.second.id])
    }

    /// The device-wide source's mailbox limit counts only served accounts' mailboxes: an
    /// account the device doesn't serve (here, one with no explicit source) never crowds them out.
    func testDeviceMailboxLimitCountsOnlyServedAccounts() throws {
        let fixture = try TwoDirectAccountsFixture(testCase: self)
        let store = try fixture.store()
        let unserved = Account(
            id: AccountID("acc_aaa_unserved"), displayName: "Unserved", email: EmailAddress("unserved@example.com"),
            imapHost: "imap.example.com", smtpHost: "smtp.example.com"
        )
        try store.cacheAccounts(store.accounts + [unserved])
        try store.cacheMailboxes((1...3).map {
            Mailbox(id: MailboxID("mb_aaa_node_\($0)"), accountID: unserved.id,
                    name: "Node \($0)", path: "Node\($0)", specialUse: nil)
        })
        let source = CoreInboxProjectionSource(store: store, scope: .deviceDirect)
        let mailboxes = try source.mailboxes(limit: 3)
        XCTAssertEqual(mailboxes.count, 3)
        XCTAssertTrue(mailboxes.allSatisfy { [fixture.first.id, fixture.second.id].contains($0.accountID) })
    }

    func testRowModelCarriesItsAccount() throws {
        let fixture = try TwoDirectAccountsFixture(testCase: self)
        let source = CoreInboxProjectionSource(store: try fixture.store(), scope: .deviceDirect)
        let row = try XCTUnwrap(try source.mailboxRows(query: "", split: nil, unreadOnly: false, after: nil, limit: 10).rows.first)
        XCTAssertEqual(row.accountID, fixture.first.id)
    }
}

private final class RecordingInboxProjectionSource: InboxProjectionSource, @unchecked Sendable {
    private let lock = NSLock()
    private let messages: [MailboxListMessage]
    private let sentMessages: [MailboxListMessage]
    private let details: [MessageSummary]
    private var reads: [[MessageID]] = []
    private var mailboxValues: [Mailbox]
    private var recordedMailboxReadLimits: [Int] = []
    private var recordedUnreadCountReads = 0
    private var recordedCountReads = 0
    private var recordedSentReads: [RowRead] = []
    private var recordedSplits: [InboxSplitID?] = []
    /// Each message's split tab; unlisted messages are Important's.
    private let splitOf: [MessageID: InboxSplitID]

    init(messages: [MailboxListMessage], sentMessages: [MailboxListMessage] = [], mailboxes: [Mailbox] = [], details: [MessageSummary] = [],
         splitOf: [MessageID: InboxSplitID] = [:]) {
        self.splitOf = splitOf
        self.messages = messages
        self.sentMessages = sentMessages
        mailboxValues = mailboxes
        self.details = details
    }

    var completeReadIDs: [[MessageID]] {
        lock.withLock { reads }
    }

    var completeMessageReadCount: Int {
        lock.withLock { reads.count }
    }

    var mailboxReadLimits: [Int] {
        lock.withLock { recordedMailboxReadLimits }
    }

    var unreadCountReadCount: Int {
        lock.withLock { recordedUnreadCountReads }
    }

    /// The split each Inbox list read asked for.
    var listReadSplits: [InboxSplitID?] {
        lock.withLock { recordedSplits }
    }

    func replaceMailboxes(_ mailboxes: [Mailbox]) {
        lock.withLock { mailboxValues = mailboxes }
    }

    func mailboxes(limit: Int) throws -> [Mailbox] {
        lock.withLock {
            recordedMailboxReadLimits.append(limit)
            return Array(mailboxValues.prefix(limit))
        }
    }

    func folderUnreadCounts(accountID: AccountID) throws -> [String: Int] {
        [:]
    }

    func folderPaths(accountID: AccountID) throws -> Set<String> {
        []
    }

    func recentCorrespondents(accountID: AccountID, ownAddresses: Set<String>) throws -> [Correspondent] {
        []
    }

    func starredCount(accountID: AccountID?, excludedPaths: [AccountID: [String]]) throws -> Int { 0 }

    /// The Inbox's rows as the core pages them (`MailboxRows`): `threadedRows` of the matching messages, `limit`
    /// rows after an offset cursor. With `staleCursors` set, any cursor answers `stale_cursor`.
    func mailboxRows(
        query: String, split: InboxSplitID?, unreadOnly: Bool, after cursor: String?, limit: Int
    ) throws -> MailRowsPage {
        let stale = lock.withLock {
            recordedSplits.append(split)
            recordedRowReads.append(RowRead(after: cursor, limit: limit, unreadOnly: unreadOnly))
            return staleCursorsValue
        }
        if stale, cursor != nil { throw CoreReadClient.ReadError.failed(code: "stale_cursor", message: "stale") }
        let rows = MessageRowModel.threadedRows(
            pinningReturnedReminders: split == .important, from: matching(query: query, split: split, limit: Int.max)
        )
        return MailRowsPage.offset(after: cursor, limit: limit) { Array(rows.prefix($0)) }
    }

    struct RowRead: Equatable {
        let after: String?
        let limit: Int
        /// The read was for Unread only (`mailboxQuery.unreadOnly`).
        var unreadOnly = false
    }

    private var recordedRowReads: [RowRead] = []
    private var staleCursorsValue = false

    /// Each `mailboxRows` read: its cursor and page size.
    var rowReads: [RowRead] {
        lock.withLock { recordedRowReads }
    }

    /// Makes every cursor stale, as a write between pages does.
    func makeCursorsStale() {
        lock.withLock { staleCursorsValue = true }
    }

    private func matching(query: String, split: InboxSplitID?, limit: Int) -> [MailboxListMessage] {
        let normalizedQuery = query.trimmingCharacters(in: .whitespacesAndNewlines)
        let matches = messages.filter { message in
            if let split, (splitOf[message.id] ?? .important) != split { return false }
            return normalizedQuery.isEmpty || [message.from.rawValue, message.subject, message.preview].contains { value in
                value.localizedCaseInsensitiveContains(normalizedQuery)
            }
        }
        return Array(matches.prefix(limit))
    }

    func mailboxListMessageCount(query: String, split: InboxSplitID?) throws -> Int {
        lock.withLock { recordedCountReads += 1 }
        return matching(query: query, split: split, limit: Int.max).count
    }

    /// Sent as the core pages it by message (`MailboxRows{list: sent, grouping: message}`): one row per message,
    /// `limit` rows after an offset cursor. With `staleCursors` set, any cursor answers `stale_cursor`.
    func sentRows(query: String, unreadOnly: Bool, after cursor: String?, limit: Int) throws -> MailRowsPage {
        let stale = lock.withLock {
            recordedSentReads.append(RowRead(after: cursor, limit: limit, unreadOnly: unreadOnly))
            return staleCursorsValue
        }
        if stale, cursor != nil { throw CoreReadClient.ReadError.failed(code: "stale_cursor", message: "stale") }
        let rows = sentMessages.filter { message in
            query.isEmpty || message.subject.localizedCaseInsensitiveContains(query)
        }.map(MessageRowModel.init(message:))
        return MailRowsPage.offset(after: cursor, limit: limit) { Array(rows.prefix($0)) }
    }

    /// How many whole-folder counts were read (the Inbox's total).
    var countReadCount: Int {
        lock.withLock { recordedCountReads }
    }

    /// Each Sent page read: its cursor and page size.
    var sentReads: [RowRead] {
        lock.withLock { recordedSentReads }
    }

    func mailboxUnreadConversationCounts(query: String) throws -> MailboxUnreadConversationCounts {
        lock.withLock { recordedUnreadCountReads += 1 }
        let rows = MessageRowModel.threadedRows(
            from: matching(query: query, split: nil, limit: Int.max)
        )
        let counts = SidebarUnreadCounts(rows: rows)
        return MailboxUnreadConversationCounts(total: counts.total)
    }

    func completeConversation(containing messageID: MessageID) throws -> [MessageSummary] {
        guard let selected = messages.first(where: { $0.id == messageID }) else { return [] }
        let matchingMessages = messages.filter { message in
            if let threadID = selected.threadID, !threadID.rawValue.hasPrefix("thr_uid_") {
                return message.threadID == threadID
            }
            return message.id == messageID
        }
        lock.withLock { reads.append(matchingMessages.map(\.id)) }
        return matchingMessages.map { message in
            if let detail = details.first(where: { $0.id == message.id }) { return detail }
            return MessageSummary(
                id: message.id,
                threadID: message.threadID,
                from: message.from,
                subject: message.subject,
                preview: message.preview,
                body: "Body \(message.id.rawValue)",
                smartCategory: message.smartCategory,
                sentAt: message.sentAt
            )
        }
    }

    func accountID(containing messageID: MessageID) throws -> AccountID? { nil }

    func thread(id: ThreadID) throws -> MailThread? { nil }
    func accounts() throws -> [Account] { [] }
    func pendingApprovalCount() throws -> Int { 0 }
}

// Legacy lookup contracts use real SQLite; no message contents are logged.
extension InboxProjectionRepositoryTests {
    func testLegacyLookupPreservesNormalizationOwnershipAndSentSelection() throws {
        let (url, store) = try task9LegacyFixture(unrelatedCount: 0, richSemantics: true)
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let source = CoreInboxProjectionSource(store: store, accountID: AccountID("a"))
        let messages = try source.completeConversation(containing: MessageID("selected"))
        XCTAssertEqual(Set(messages.map { $0.id.rawValue }), ["selected", "own-native", "own-nil", "own-legacy"])
        XCTAssertTrue(try CoreInboxProjectionSource(store: store, accountID: AccountID("b")).completeConversation(containing: MessageID("selected")).isEmpty)
        XCTAssertEqual(try source.completeConversation(containing: MessageID("upper-thread")).map { $0.id.rawValue }, ["upper-thread"])
        XCTAssertEqual(Set(try source.completeConversation(containing: MessageID("street-selected")).map { $0.id.rawValue }), ["street-selected", "street-exact"])
        XCTAssertEqual(MailThreading.normalizedSubject(" \tRe [12]: Fw:\n CAFÉ \n"), "café")
        XCTAssertEqual(MailThreading.normalizedSubject("cafe\u{301}"), "café", "Swift equality preserves canonical Unicode equivalence")
        XCTAssertNotEqual(MailThreading.normalizedSubject("STRASSE"), MailThreading.normalizedSubject("Straße"))
    }

    /// The reader opens a legacy conversation in one core request (`ThreadDetail`, whose subject lookup the Go
    /// store plans over the account's messages): no list of the Inbox's 100,000 other messages is read.
    func testLegacyLookupDoesNotMaterializeUnrelatedInboxMetadataOrBodies() throws {
        let (url, store) = try task9LegacyFixture(unrelatedCount: 100_000, richSemantics: false)
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let trace = LegacyLookupWorkTrace()
        try trace.install(store)
        defer { try? trace.uninstall(store) }
        let source = CoreInboxProjectionSource(store: store, accountID: AccountID("a"))
        let result = try source.completeConversation(containing: MessageID("legacy-new"))
        XCTAssertEqual(Set(result.map { $0.id.rawValue }), ["legacy-new", "legacy-old"])
        XCTAssertEqual(trace.coreRequests, ["ThreadDetail": 1])
        XCTAssertEqual(trace.listRows, 0)
        print("TASK9_LEGACY_WORK " + String(data: try JSONSerialization.data(withJSONObject: trace.metrics, options: [.sortedKeys]), encoding: .utf8)!)
    }

    func testLegacyLookupPreservesMembershipFreeOwnershipAndFallbackBoundary() throws {
        let (url, store) = try task9LegacyFixture(unrelatedCount: 0, richSemantics: true)
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        try store.databasePool.write { db in
            try db.execute(sql: "DELETE FROM mailbox_messages")
            try db.execute(sql: """
                INSERT INTO threads(id, account_id, subject_normalized, participant_emails)
                SELECT DISTINCT thread_id, account_id, '', '[]' FROM messages WHERE thread_id IS NOT NULL
                """)
        }
        let source = CoreInboxProjectionSource(store: store, accountID: AccountID("a"))
        let trace = LegacyLookupWorkTrace()
        try trace.install(store)
        defer { try? trace.uninstall(store) }
        let messages = try source.completeConversation(containing: MessageID("selected"))
        // The legacy owner helper uses membership, then thread ownership. A
        // canonical account column alone never grants ownership to own-nil.
        XCTAssertEqual(Set(messages.map { $0.id.rawValue }), ["selected", "own-native", "own-legacy"])
        XCTAssertTrue(try CoreInboxProjectionSource(store: store, accountID: AccountID("b")).completeConversation(containing: MessageID("selected")).isEmpty)
        print("TASK9_MEMBERSHIP_FREE_WORK " + String(data: try JSONSerialization.data(withJSONObject: trace.metrics, options: [.sortedKeys]), encoding: .utf8)!)
        try store.databasePool.write { db in
            try db.execute(sql: "INSERT INTO mailbox_messages(account_id,mailbox_path,uid_validity,uid,message_id) VALUES ('b','INBOX',1,1,'foreign')")
        }
        XCTAssertEqual(try source.completeConversation(containing: MessageID("selected")).map { $0.id.rawValue }, ["selected"], "any real membership suppresses the legacy mailbox_path fallback")
    }

}

private func task9LegacyFixture(unrelatedCount: Int, richSemantics: Bool) throws -> (URL, SQLiteMailStore) {
    let url = SQLiteTestFiles.databaseURL("legacy-lookup")
    let store = try SQLiteMailStore(path: url.path)
    try store.migrate()
    try store.cacheAccounts(["a", "b"].map { Account(id: AccountID($0), displayName: $0, email: EmailAddress("\($0)@example.test"), imapHost: "imap.example.test", smtpHost: "smtp.example.test") })
    try store.databasePool.write { db in
        if unrelatedCount > 0 {
            try db.executeAppMail(sql: """
                WITH RECURSIVE fixture(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM fixture WHERE n < \(unrelatedCount))
                INSERT INTO messages(id, account_id, from_email, subject, preview, body_text, smart_category, mailbox_path, is_seen, sent_at)
                SELECT printf('unrelated-%06d',n), 'a', 'sender@example.test', 'Unrelated ' || n, 'Preview', 'Unrelated body', 'personal', 'INBOX', 1, n FROM fixture
                """)
        }
        let entries: [(String, String, String?, String, String, String)] = richSemantics ? [
            ("selected", "a", "thr_uid_selected", " \tRe [12]: Fw:\n CAFÉ \n", "Sent", "0"),
            ("own-native", "a", "native-thread", "café", "INBOX", "0"),
            ("own-nil", "a", nil, "cafe\u{301}", "INBOX", "0"),
            ("own-legacy", "a", "thr_uid_other", " Fw: CaFÉ ", "INBOX", "0"),
            ("foreign", "b", "thr_uid_foreign", "café", "INBOX", "0"),
            ("plain-ascii", "a", nil, "Cafe", "INBOX", "0"),
            ("word-prefix", "a", nil, "Revolution: café", "INBOX", "0"),
            ("archived", "a", nil, "café", "Archive", "0"),
            ("deleted", "a", nil, "café", "INBOX", "1"),
            ("skipped", "a", nil, "café", "INBOX", "0"),
            ("upper-thread", "a", "THR_UID_1", "café", "Sent", "0"),
            ("street-selected", "a", "thr_uid_street", "Re: Straße", "Sent", "0"),
            ("street-exact", "a", nil, "STRAßE", "INBOX", "0"),
            ("street-ascii", "a", nil, "STRASSE", "INBOX", "0")
        ] : [("legacy-new", "a", "thr_uid_new", "Re: Target topic", "INBOX", "0"),
             ("legacy-old", "a", "thr_uid_old", "Target topic", "INBOX", "0")]
        for (id, owner, thread, subject, mailbox, deleted) in entries {
            try db.executeAppMail(sql: """
                INSERT INTO messages(id, account_id, thread_id, from_email, subject, preview, body_text, smart_category, mailbox_path, is_deleted)
                VALUES (?, ?, ?, 'sender@example.test', ?, 'Preview', 'Matching body', 'personal', ?, ?)
                """, arguments: [id, owner, thread, subject, mailbox, deleted])
        }
        try db.execute(sql: """
            INSERT INTO mailbox_messages(account_id, mailbox_path, uid_validity, uid, message_id)
            SELECT account_id, mailbox_path, 1, rowid, id FROM messages
            """)
        if richSemantics {
            try db.execute(sql: "INSERT INTO mail_rule_message_actions(message_id, account_id, action, source_rule_ids_json, created_at) VALUES ('skipped','a','skipInbox','[]',0)")
        }
    }
    return (url, store)
}

private final class LegacyLookupWorkTrace: @unchecked Sendable {
    private let lock = NSLock()
    private var queries: [String: Int] = [:]
    private var rows: [String: Int] = [:]
    private var requests: [String: Int] = [:]
    var coreRequests: [String: Int] { lock.withLock { requests } }
    var listRows: Int { lock.withLock { rows["list_metadata", default: 0] } }
    var metrics: [String: [String: Int]] { lock.withLock { ["queries": queries, "rows": rows] } }
    func install(_ store: SQLiteMailStore) throws {
        // The conversation comes from the store's core since P5-r2: its requests, by kind.
        RecordingCoreReader.install(on: store) { [self] kind, _ in
            lock.withLock { requests[kind, default: 0] += 1 }
        }
        _ = try store.databasePool.read { db in
            sqlite3_trace_v2(db.sqliteConnection, UInt32(SQLITE_TRACE_STMT | SQLITE_TRACE_ROW), { event, context, statement, _ in
                guard let context, let statement, let text = sqlite3_sql(OpaquePointer(statement)) else { return 0 }
                Unmanaged<LegacyLookupWorkTrace>.fromOpaque(context).takeUnretainedValue().record(String(cString: text), statement: OpaquePointer(statement), isRow: event == UInt32(SQLITE_TRACE_ROW))
                return 0
            }, Unmanaged.passUnretained(self).toOpaque())
        }
    }
    func uninstall(_ store: SQLiteMailStore) throws {
        _ = try store.databasePool.read { db in sqlite3_trace_v2(db.sqliteConnection, 0, nil, nil) }
    }
    private func record(_ sql: String, statement: OpaquePointer, isRow: Bool) {
        let query = sql.lowercased()
        guard query.contains("select") else { return }
        let category = query.contains("body_text") ? "body" : query.contains("m.preview") ? "list_metadata" : "other"
        lock.withLock {
            if isRow { rows[category, default: 0] += 1 } else { queries[category, default: 0] += 1 }
        }
    }
}

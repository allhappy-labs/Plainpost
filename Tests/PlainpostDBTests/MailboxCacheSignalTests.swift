import Foundation
import XCTest
import PlainpostCore
@testable import PlainpostDB
import PlainpostTestSupport

/// Every sync caches the account's folder list. The service's mail monitor answers an accounts
/// signal by syncing every account, so only a list that changed may post one: an unchanged
/// list posting it made each sync start the next, about every two seconds per account.
final class MailboxCacheSignalTests: XCTestCase {
    func testUnchangedFolderListPostsNoAccountsSignal() throws {
        let (store, url, account) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let folders = mailboxes(for: account)
        try store.cacheMailboxes(folders)

        let posted = try accountsSignals { try store.cacheMailboxes(folders) }

        XCTAssertEqual(posted, 0)
    }

    func testRenamedOrNewFolderPostsAnAccountsSignal() throws {
        let (store, url, account) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        var folders = mailboxes(for: account)
        try store.cacheMailboxes(folders)

        folders.append(Mailbox(id: MailboxID("\(account.id.rawValue)-receipts"), accountID: account.id, name: "Receipts", path: "Receipts", specialUse: nil))
        XCTAssertEqual(try accountsSignals { try store.cacheMailboxes(folders) }, 1)

        folders[1] = Mailbox(id: folders[1].id, accountID: account.id, name: "Sent Items", path: "Sent", specialUse: "\\Sent")
        XCTAssertEqual(try accountsSignals { try store.cacheMailboxes(folders) }, 1)
    }

    private func accountsSignals(during work: () throws -> Void) throws -> Int {
        var count = 0
        let token = NotificationCenter.default.addObserver(
            forName: MailStoreChangeSignal.notificationName, object: nil, queue: nil
        ) { notification in
            if MailStoreChangeSignal.scope(from: notification) == .accounts { count += 1 }
        }
        defer { NotificationCenter.default.removeObserver(token) }
        try work()
        return count
    }

    private func mailboxes(for account: Account) -> [Mailbox] {
        [
            Mailbox(id: MailboxID("\(account.id.rawValue)-inbox"), accountID: account.id, name: "Inbox", path: "INBOX", specialUse: nil),
            Mailbox(id: MailboxID("\(account.id.rawValue)-sent"), accountID: account.id, name: "Sent", path: "Sent", specialUse: "\\Sent"),
        ]
    }

    private func makeStore() throws -> (SQLiteMailStore, URL, Account) {
        let url = SQLiteTestFiles.databaseURL("plainpost-mailbox-signal")
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let account = Account(
            id: AccountID("acc_ada_example_com"), displayName: "Ada", email: EmailAddress("ada@example.com"),
            imapHost: "imap.example.com", smtpHost: "smtp.example.com"
        )
        try store.cacheAccounts([account])
        return (store, url, account)
    }
}

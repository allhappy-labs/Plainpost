import XCTest
@testable import PlainpostCore
@testable import PlainpostUI

/// The rule's Junk folder (Core, used by the durable job) and Mark as Spam's Junk folder
/// (the Mailboxes directory) are always the same folder.
final class JunkMailboxParityTests: XCTestCase {
    func testCoreAndDirectoryAgreeOnEveryFixture() {
        let fixtures: [[(String, String?)]] = [
            [("INBOX", "\\Inbox"), ("Spam", nil), ("Rubbish", "\\Junk")],
            [("INBOX", nil), ("[Gmail]/Spam", nil), ("[Gmail]/All Mail", "\\All"), ("[Gmail]/Trash", "\\Trash")],
            [("INBOX", nil), ("INBOX.Junk", nil)],
            [("INBOX", nil), ("Archive", nil), ("Spam reports", nil)],
            [("INBOX", nil), ("Junk", nil), ("Projects/Spam", nil)],
            [("A", "\\Junk"), ("B", "\\Junk")],
            [("Junk", "\\Trash"), ("INBOX", nil)],
            [("INBOX", nil), ("Junk E-mail", nil), ("Deleted Items", nil)],
        ]
        for (index, folders) in fixtures.enumerated() {
            let account = Account(
                id: AccountID("acc_\(index)"), displayName: "A\(index)", email: EmailAddress("a\(index)@x.example"),
                imapHost: "imap.x.example", smtpHost: "smtp.x.example"
            )
            let mailboxes = folders.map {
                Mailbox(id: MailboxID("\(index)-\($0.0)"), accountID: account.id, name: $0.0, path: $0.0, specialUse: $0.1)
            }
            let sections = MailboxDirectoryModel.sections(accounts: [account], mailboxes: mailboxes, unreadCounts: [:])
            XCTAssertEqual(
                JunkMailbox.path(in: mailboxes),
                MailboxDirectoryModel.junkMailboxPath(in: sections, forAccount: account.id),
                "fixture \(index): \(folders.map(\.0))"
            )
        }
    }
}

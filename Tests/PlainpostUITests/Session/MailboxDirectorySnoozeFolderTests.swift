import XCTest
@testable import PlainpostCore
@testable import PlainpostUI

final class MailboxDirectorySnoozeFolderTests: XCTestCase {
    private let node = Account(id: AccountID("acc_node"), displayName: "Ada", email: EmailAddress("ada@example.test"),
                               imapHost: "imap.example.test", smtpHost: "smtp.example.test")
    private let direct = Account(id: AccountID("acc_direct"), displayName: "Grace", email: EmailAddress("grace@example.test"),
                                 imapHost: "imap.example.test", smtpHost: "smtp.example.test")

    private func mailboxes(_ account: Account, paths: [String]) -> [Mailbox] {
        paths.map { Mailbox(id: MailboxID("\(account.id.rawValue)-\($0)"), accountID: account.id, name: $0, path: $0, specialUse: nil) }
    }

    private func paths(_ sections: [MailboxAccountSection], _ account: Account) -> [String] {
        sections.first { $0.id == account.id }?.folders.map(\.path) ?? []
    }

    func testTheSnoozedFolderIsHiddenFromFolderLists() {
        let folders = ["INBOX", "[Gmail]/All Mail", "Plainpost/Snoozed", "Plainpost/Receipts", "Plainpost.Snoozed"]
        let sections = MailboxDirectoryModel.sections(
            accounts: [node, direct],
            mailboxes: mailboxes(node, paths: folders) + mailboxes(direct, paths: folders),
            // A Node mirror account lists folders from its counts too.
            unreadCounts: [node.id: ["Plainpost/Snoozed": 3]],
            hidingSnoozeFolderFor: [node.id]
        )
        let shown = paths(sections, node)
        XCTAssertTrue(shown.contains("INBOX"))
        XCTAssertTrue(shown.contains("Plainpost/Receipts"), "only the Snoozed leaf is hidden")
        XCTAssertFalse(shown.contains("Plainpost/Snoozed"))
        XCTAssertTrue(shown.contains("Plainpost.Snoozed"), "only the delimiter the account's folders show")
        XCTAssertTrue(paths(sections, direct).contains("Plainpost/Snoozed"), "a Direct account's folder of that name is the user's own")
    }

    func testADotServersFolderUnderINBOXIsHidden() {
        let sections = MailboxDirectoryModel.sections(
            accounts: [node], mailboxes: mailboxes(node, paths: ["INBOX", "INBOX.Sent", "INBOX.Plainpost", "INBOX.Plainpost.Snoozed"]),
            unreadCounts: [:], hidingSnoozeFolderFor: [node.id]
        )
        XCTAssertEqual(Set(paths(sections, node)), ["INBOX", "INBOX.Sent", "INBOX.Plainpost"])
    }

    func testNothingIsHiddenWhenTheAccountShowsNoSingleDelimiter() {
        let flat = MailboxDirectoryModel.sections(
            accounts: [node], mailboxes: mailboxes(node, paths: ["INBOX", "Sent", "Plainpost-Snoozed", "Plainpost/Snoozed"]),
            unreadCounts: [:], hidingSnoozeFolderFor: [node.id]
        )
        XCTAssertEqual(Set(paths(flat, node)), ["INBOX", "Sent", "Plainpost-Snoozed", "Plainpost/Snoozed"],
                       "no other folder shows a delimiter, and Plainpost-Snoozed is never hidden")
        let both = MailboxDirectoryModel.sections(
            accounts: [node], mailboxes: mailboxes(node, paths: ["INBOX", "Projects/2026", "v1.2 notes", "Plainpost/Snoozed"]),
            unreadCounts: [:], hidingSnoozeFolderFor: [node.id]
        )
        XCTAssertTrue(paths(both, node).contains("Plainpost/Snoozed"), "two delimiters seen: can't tell, so nothing is hidden")
    }
}

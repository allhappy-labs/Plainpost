import XCTest
@testable import PlainpostCore

final class JunkMailboxTests: XCTestCase {
    private let account = AccountID("acc_junk")

    private func box(_ path: String, _ specialUse: String? = nil) -> Mailbox {
        Mailbox(id: MailboxID(path), accountID: account, name: path, path: path, specialUse: specialUse)
    }

    func testTheFlaggedJunkFolderWinsAndAMerelyNamedOneBesideItIsNotJunk() {
        XCTAssertEqual(JunkMailbox.path(in: [box("INBOX", "\\Inbox"), box("Spam"), box("Rubbish", "\\Junk")]), "Rubbish")
    }

    func testGmailSpamAndCommonNamesResolveWhenNothingIsFlagged() {
        XCTAssertEqual(JunkMailbox.path(in: [box("INBOX"), box("[Gmail]/Spam")]), "[Gmail]/Spam")
        XCTAssertEqual(JunkMailbox.path(in: [box("INBOX"), box("INBOX.Junk")]), "INBOX.Junk")
    }

    /// The Node's tiers (Protocol/folders-v1): the first flagged folder, then Junk, then Spam, then a nested name.
    func testTiersPickOneFolderTheWayTheNodeDoes() {
        XCTAssertEqual(JunkMailbox.path(in: [box("A", "\\Junk"), box("B", "\\Junk")]), "A", "the first flagged folder")
        XCTAssertEqual(JunkMailbox.path(in: [box("Spam"), box("Junk")]), "Junk")
        XCTAssertEqual(JunkMailbox.path(in: [box("Junk"), box("Projects/Spam")]), "Junk")
        XCTAssertEqual(JunkMailbox.path(in: [box("INBOX.Junk"), box("Spam")]), "Spam")
        XCTAssertTrue(JunkMailbox.isJunk(path: "Junk", specialUse: nil, accountMailboxes: [box("Junk"), box("Spam")]))
        XCTAssertFalse(JunkMailbox.isJunk(path: "Spam", specialUse: nil, accountMailboxes: [box("Junk"), box("Spam")]))
    }

    func testNothingIsGuessed() {
        XCTAssertNil(JunkMailbox.path(in: [box("INBOX"), box("Archive"), box("Spam reports")]), "no Junk-role folder")
        XCTAssertNil(JunkMailbox.path(in: [box("INBOX.Junk"), box("Projects/Spam")]), "two nested folders tie for the role")
        XCTAssertNil(JunkMailbox.path(in: [box("JUNK"), box("junk")]), "two folders named Junk tie")
        XCTAssertEqual(JunkMailbox.tiedPaths(in: [box("INBOX.Junk"), box("Projects/Spam")]), ["INBOX.Junk", "Projects/Spam"])
        XCTAssertEqual(JunkMailbox.tiedPaths(in: [box("Junk"), box("Projects/Spam")]), [])
        XCTAssertNil(JunkMailbox.path(in: [box("Junk", "\\Trash")]), "a folder flagged as something else is never Junk by name")
        XCTAssertEqual(JunkMailbox.noJunkMessage, "This account has no Junk folder")
    }
}

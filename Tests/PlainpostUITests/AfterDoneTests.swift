import XCTest
import PlainpostCore
@testable import PlainpostUI

final class AfterDoneTests: XCTestCase {
    func testNextOpensFollowingConversation() {
        XCTAssertEqual(AfterDone.target(after: "b", in: ["a", "b", "c"], preference: .next), .open("c"))
    }

    func testLastConversationOpensPrevious() {
        XCTAssertEqual(AfterDone.target(after: "c", in: ["a", "b", "c"], preference: .next), .open("b"))
    }

    func testOnlyConversationReturnsToList() {
        XCTAssertEqual(AfterDone.target(after: "a", in: ["a"], preference: .next), .list)
    }

    func testListPreferenceReturnsToList() {
        XCTAssertEqual(AfterDone.target(after: "b", in: ["a", "b", "c"], preference: .list), .list)
    }

    func testAConversationNotOnTheListReturnsToList() {
        XCTAssertEqual(AfterDone.target(after: "x", in: ["a", "b"], preference: .next), .list)
        XCTAssertEqual(AfterDone.target(after: "x", in: [], preference: .next), .list)
    }

    func testPreferenceDefaultsToNextAndIsStoredUnderItsKey() {
        XCTAssertEqual(AfterDonePreference.storageKey, "Plainpost.afterDone")
        XCTAssertEqual(AfterDonePreference(rawValue: "next"), .next)
        XCTAssertEqual(AfterDonePreference(rawValue: "list"), .list)
        XCTAssertEqual(AfterDonePreference.allCases, [.next, .list])
        XCTAssertEqual(AfterDonePreference.next.title, "Next conversation")
        XCTAssertEqual(AfterDonePreference.list.title, "Back to the list")
    }

    /// E in the list selects (doesn't open) the AfterDone row; the list preference or an
    /// emptied list leaves no selection.
    func testListSelectionFollowsTheTarget() {
        XCTAssertEqual(AfterDone.listSelection(after: "b", in: ["a", "b", "c"], preference: .next), "c")
        XCTAssertEqual(AfterDone.listSelection(after: "c", in: ["a", "b", "c"], preference: .next), "b")
        XCTAssertNil(AfterDone.listSelection(after: "a", in: ["a"], preference: .next))
        XCTAssertNil(AfterDone.listSelection(after: "b", in: ["a", "b", "c"], preference: .list))
    }

    /// Trash or Spam on the list's focused row moves the focus to its neighbour (the next row,
    /// else the previous), whatever the Done preference, never back to the first row.
    func testListNeighborIgnoresTheDonePreference() {
        XCTAssertEqual(AfterDone.listNeighbor(after: "b", in: ["a", "b", "c"]), "c")
        XCTAssertEqual(AfterDone.listNeighbor(after: "c", in: ["a", "b", "c"]), "b")
        XCTAssertNil(AfterDone.listNeighbor(after: "a", in: ["a"]))
        XCTAssertNil(AfterDone.listNeighbor(after: "z", in: ["a", "b"]))
    }

    /// Done means a copy in the archive and none in the Inbox.
    func testDoneNeedsAnArchiveCopyAndNoInboxCopy() {
        XCTAssertTrue(NotDone.isDone(copyRoles: [.archive]))
        XCTAssertFalse(NotDone.isDone(copyRoles: [.inbox]))
        XCTAssertFalse(NotDone.isDone(copyRoles: [.sent]))
        XCTAssertFalse(NotDone.isDone(copyRoles: []), "unknown: not Done, so E still acts")
    }

    /// Gmail keeps a message in INBOX in All Mail too (the archive role), and the store may name
    /// All Mail as its folder: it is not Done, so E still marks it Done.
    func testGmailInboxMessageWithAnAllMailCopyIsNotDone() {
        let allMail = MailboxDirectoryModel.role(path: "[Gmail]/All Mail", specialUse: "\\All")
        XCTAssertEqual(allMail, .archive)
        let inbox = MailboxDirectoryModel.role(path: "INBOX", specialUse: nil)
        XCTAssertFalse(NotDone.isDone(copyRoles: [allMail, inbox]))
        XCTAssertTrue(NotDone.isDone(copyRoles: [allMail]), "archived in Gmail: only All Mail")
    }

    /// Not done applies only to conversations in Done: rows of the Done view, and an open
    /// conversation that is Done. From Sent, Trash, Junk or a folder it does nothing.
    func testNotDoneAppliesOnlyToDoneConversations() {
        XCTAssertTrue(NotDone.listsDoneRows(rowsSource: .done(nil)))
        XCTAssertTrue(NotDone.listsDoneRows(rowsSource: .done(AccountID("a"))))
        let archive = MailFolderRef(accountID: AccountID("a"), path: "Archive", name: "Archive", role: .archive)
        XCTAssertTrue(NotDone.listsDoneRows(rowsSource: .folder(archive)), "the archive folder opened on its own lists Done rows too")
        let receipts = MailFolderRef(accountID: AccountID("a"), path: "Receipts", name: "Receipts")
        XCTAssertFalse(NotDone.listsDoneRows(rowsSource: .folder(receipts)))
        let inbox = MailFolderRef(accountID: AccountID("a"), path: "INBOX", name: "Inbox", role: .inbox)
        XCTAssertFalse(NotDone.listsDoneRows(rowsSource: .folder(inbox)))
        XCTAssertFalse(NotDone.listsDoneRows(rowsSource: .starred(nil)))
        XCTAssertFalse(NotDone.listsDoneRows(rowsSource: nil))
        XCTAssertTrue(NotDone.offersForOpenConversation(copyRoles: [.archive]))
        for role: MailboxFolder.Role in [.sent, .trash, .junk, .other, .inbox, .drafts] {
            XCTAssertFalse(NotDone.offersForOpenConversation(copyRoles: [role]), "\(role)")
        }
        XCTAssertFalse(NotDone.offersForOpenConversation(copyRoles: [.archive, .inbox]))
        XCTAssertFalse(NotDone.offersForOpenConversation(copyRoles: []))
    }
}

import Foundation
@testable import PlainpostCore
import PlainpostTestSupport
import XCTest

/// Reads Protocol/folders-v1: the account's mailboxes, built as the core builds them from LIST
/// (the special use is the first role attribute; `\Noselect` and `\NonExistent` make it unselectable), go through the one decider per role the apps use: `SentMailbox`
/// (the first selectable Sent folder), `TrashMailbox`, `JunkMailbox` and `ArchiveMailbox`. The Go twin is
/// Services/PlainpostGo/internal/node/provider/folders_vector_test.go.
final class FoldersVectorTests: XCTestCase {
    private struct ListedMailbox: Decodable {
        let path: String
        let flags: [String]?
    }

    private struct Input: Decodable {
        let provider: String
        let delimiter: String
        let mailboxes: [ListedMailbox]
    }

    private struct Folders: Decodable, Equatable {
        let sent: String?
        let trash: String?
        let junk: String?
        let archive: String?
    }

    /// The role attributes the core keeps as a mailbox's special use (the first one listed).
    private static let roleAttributes: Set<String> = ["\\inbox", "\\sent", "\\drafts", "\\trash", "\\junk", "\\archive", "\\all"]

    func testVectorSpecialUseFolders() throws {
        let run = try ProtocolVectors.forEachCase(family: "folders-v1", file: "special-use-v1.json") { vector in
            let input = try vector.decodeInput(Input.self)
            let accountID = AccountID("acc-folders")
            let mailboxes = input.mailboxes.map { listed in
                Mailbox(
                    id: MailboxID(listed.path), accountID: accountID,
                    name: listed.path.split(separator: Character(input.delimiter)).last.map(String.init) ?? listed.path,
                    path: listed.path,
                    specialUse: listed.flags?.first { Self.roleAttributes.contains($0.lowercased()) },
                    isSelectable: Mailbox.isSelectable(listAttributes: listed.flags ?? [])
                )
            }
            let got = Folders(
                sent: SentMailbox.path(in: mailboxes),
                trash: TrashMailbox.path(in: mailboxes),
                junk: JunkMailbox.path(in: mailboxes),
                archive: ArchiveMailbox.path(in: mailboxes)
            )
            try vector.expectEqual(got, try vector.decodeExpect(Folders.self), "folders")
            // The directory labels exactly the decided Junk folder, and nothing else.
            for mailbox in mailboxes {
                try vector.expectEqual(
                    JunkMailbox.isJunk(path: mailbox.path, specialUse: mailbox.specialUse, accountMailboxes: mailboxes),
                    mailbox.path == got.junk, "isJunk(\(mailbox.path))"
                )
            }
        }
        XCTAssertGreaterThan(run.ran, 0)
    }
}

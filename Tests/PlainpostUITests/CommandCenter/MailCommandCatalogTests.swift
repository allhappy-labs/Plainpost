import XCTest
import PlainpostCore
import PlainpostProtocolTypes
@testable import PlainpostUI

/// The one command catalogue both apps' surfaces read (agent-actions slice 9): one test, run on the Mac and on the
/// iPhone simulator.
final class MailCommandCatalogTests: XCTestCase {
    func testEveryChangeTheCorePerformsOnMessagesIsACommand() {
        let surfaced = Set(MailCommandCatalog.commands.map(\.id.rawValue))
        for entry in MailActionsV1.catalog where entry.effect == .core && entry.capability != .read && entry.targets.kind == .messages {
            XCTAssertTrue(surfaced.contains(entry.id), "\(entry.id) has no command")
        }
    }

    func testAMailCommandIsAContractActionUnlessItsSliceIsStillToCome() {
        for command in MailCommandCatalog.commands where command.id.rawValue.hasPrefix("mail.") || command.id.rawValue.hasPrefix("read.") {
            if MailCommandCatalog.pendingContractIDs.contains(command.id) {
                XCTAssertNil(command.contract, "\(command.id) is in the contract now: drop it from pendingContractIDs")
            } else {
                XCTAssertEqual(command.contract?.id, command.id.rawValue, "\(command.id) is not a contract action")
            }
        }
        for command in MailCommandCatalog.commands where command.id.rawValue.hasPrefix("ui.") {
            XCTAssertNil(command.contract, "a ui.* command is the shell's")
        }
    }

    func testIDsAreUniqueAndEveryKeyRunsOnePath() {
        XCTAssertEqual(Set(MailCommandCatalog.commands.map(\.id)).count, MailCommandCatalog.commands.count)
        // Two commands share a key only as a pair the key toggles between.
        let pairs: Set<Set<MailCommandID>> = [[.flag, .unflag], [.markRead, .markUnread], [.spam, .notSpam], [.mute, .unmute]]
        var byKey: [String: Set<MailCommandID>] = [:]
        for command in MailCommandCatalog.commands { if let key = command.key { byKey[key.display, default: []].insert(command.id) } }
        for (key, ids) in byKey where ids.count > 1 {
            XCTAssertTrue(pairs.contains(ids), "\(key) runs \(ids)")
        }
    }

    func testTriageActionsResolveToCatalogueCommands() {
        let context = { (unread: Bool, flagged: Bool, role: MailboxFolder.Role?, muted: Bool) in
            MailActionContext(
                isUnread: unread, isFlagged: flagged, allowsMutations: true, offersPermanentDelete: true, folderRole: role,
                primaryRemoval: .archive, isMuted: muted
            )
        }
        let plain = context(false, false, nil, false)
        let other = context(true, true, .junk, true)
        XCTAssertEqual(MailTriageAction.markUnread.resolve(in: plain)?.command, .markUnread)
        XCTAssertEqual(MailTriageAction.markUnread.resolve(in: other)?.command, .markRead)
        XCTAssertEqual(MailTriageAction.star.resolve(in: plain)?.command, .flag)
        XCTAssertEqual(MailTriageAction.star.resolve(in: other)?.command, .unflag)
        XCTAssertEqual(MailTriageAction.done.resolve(in: plain)?.command, .archive)
        XCTAssertEqual(MailTriageAction.done.resolve(in: context(false, false, .archive, false))?.command, .unarchive)
        XCTAssertEqual(MailTriageAction.done.resolve(in: context(false, false, .archive, false))?.title, MailTriageAction.notDoneTitle)
        XCTAssertEqual(MailTriageAction.trash.resolve(in: plain)?.command, .trash)
        XCTAssertEqual(MailTriageAction.trash.resolve(in: context(false, false, .trash, false))?.command, .erase)
        XCTAssertEqual(MailTriageAction.spam.resolve(in: plain)?.command, .spam)
        XCTAssertEqual(MailTriageAction.spam.resolve(in: other)?.command, .notSpam)
        XCTAssertEqual(MailTriageAction.mute.resolve(in: other)?.command, .unmute)
        for action in MailTriageAction.allCases {
            let resolved = action.resolve(in: plain)
            XCTAssertEqual(resolved?.title, resolved.map { MailCommandCatalog[$0.command].title }, "\(action)")
            // The mail a swipe performs is the command it names.
            if let mail = resolved?.mail { XCTAssertEqual(mail.command, resolved?.command, "\(action)") }
            XCTAssertNotNil(MailCommandCatalog[action.command].key, "\(action) has a Mac key")
        }
    }

    func testTheSelectionBarAndTheMenuNameCatalogueCommands() {
        XCTAssertEqual(MailSelectionAction.allCases.map(\.command), [.archive, .unarchive, .snooze, .flag, .labelAdd, .move, .trash])
        let starred = MailSelectionPlan(listRole: nil, rows: [.init(id: "m", accountID: nil, context: MailActionContext(
            isUnread: false, isFlagged: true, allowsMutations: true, offersPermanentDelete: false, folderRole: nil, primaryRemoval: .archive
        ))])
        XCTAssertEqual(starred.command(for: .star), .unflag)
        XCTAssertEqual(starred.title(for: .star), MailCommandCatalog[.unflag].title)
        XCTAssertEqual(MessageMenuModel.spamEntry(for: MessageActionContext(hasJunkMailbox: true)).command, .spam)
        XCTAssertEqual(MessageMenuModel.spamEntry(for: MessageActionContext(isInJunk: true)).command, .notSpam)
        XCTAssertEqual(MessageMenuModel.remindEntry(allowsMutations: true).command, .snooze)
    }
}

#if os(macOS)
final class MailCommandCatalogKeyTests: XCTestCase {
    /// The Mac's keymap and ⌘K run every keyed command by its ID.
    func testEveryKeyedCommandHasAKeyPathAndAnyCommandIDRunsIt() {
        for command in MailCommandCatalog.commands where command.key != nil {
            let key = MailKeyCommand(command: command.id)
            XCTAssertNotNil(key, "\(command.id)")
            XCTAssertEqual(CommandRegistry.action(forID: command.id.rawValue), key.map(CommandAction.key), "\(command.id)")
        }
    }
}
#endif

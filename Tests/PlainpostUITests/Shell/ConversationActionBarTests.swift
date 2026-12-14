import PlainpostCore
@testable import PlainpostUI
import XCTest

extension MailActionContext {
    /// An Inbox conversation that's read, unstarred and writable, unless said otherwise.
    static func readerSample(
        isUnread: Bool = false, isFlagged: Bool = false, allowsMutations: Bool = true,
        folderRole: MailboxFolder.Role? = nil, isMuted: Bool = false
    ) -> MailActionContext {
        MailActionContext(
            isUnread: isUnread, isFlagged: isFlagged, allowsMutations: allowsMutations, offersPermanentDelete: true,
            folderRole: folderRole, primaryRemoval: .archive, isMuted: isMuted
        )
    }
}

extension Array where Element == ConversationActionBarItem {
    /// The Mac's default bar on an Inbox conversation.
    static var macDefaults: [ConversationActionBarItem] {
        ConversationActionBar.items(MailActionLayout.mac.bar, in: .readerSample())
    }
}

/// The bar both apps draw (the iPhone's capsule, the Mac's header), the position beside the
/// Mac's arrows, the state line and Customize Actions' editing: one test for both apps.
final class ConversationActionBarTests: XCTestCase {
    func testMacDefaultsReadAsTheyDoAndNameTheirKeys() {
        let bar = [ConversationActionBarItem].macDefaults
        XCTAssertEqual(bar.map(\.title), ["Done", "Remind Me", "Trash", "Mark Unread", "Star", "Label", "Move to…"])
        XCTAssertEqual(bar.map(\.systemImage), ["checkmark", "clock", "trash", "envelope.badge", "star", "tag", "folder"])
        XCTAssertEqual(bar.map(\.keys), ["E", "H", "⌫", "U", "S", "L", "V"])
        XCTAssertEqual(bar.map(\.help).prefix(3), ["Done (E)", "Remind Me (H)", "Trash (⌫)"])
        XCTAssertEqual(bar.filter(\.isPrimary).map(\.action), [.done], "only Done stands out")
        XCTAssertTrue(bar.allSatisfy(\.isEnabled))
        XCTAssertEqual(bar.first { $0.action == .trash }?.isDestructive, true)
        XCTAssertEqual(bar.map(\.accessibilityIdentifier).first, "conversation.action.done")
    }

    func testStarredStarIsFilledInTheAccentAndReadsUnstar() {
        let star = ConversationActionBar.items([.star], in: .readerSample(isFlagged: true))[0]
        XCTAssertEqual(star.title, "Unstar")
        XCTAssertEqual(star.systemImage, "star.fill", "the bar shows the state, not star.slash")
        XCTAssertTrue(star.isActive)
        XCTAssertFalse(ConversationActionBar.items([.star], in: .readerSample())[0].isActive)
    }

    /// A Done conversation offers Not done (⇧E), which isn't the primary action.
    func testDoneConversationOffersNotDone() {
        let done = ConversationActionBar.items([.done], in: .readerSample(folderRole: .archive))[0]
        XCTAssertEqual(done.title, "Not done")
        XCTAssertEqual(done.systemImage, "tray.and.arrow.down")
        XCTAssertEqual(done.keys, "⇧E")
        XCTAssertEqual(done.help, "Not done (⇧E)")
        XCTAssertFalse(done.isPrimary)
    }

    func testStateAwareTitles() {
        let items = ConversationActionBar.items(
            [.markUnread, .spam, .mute, .trash], in: .readerSample(isUnread: true, folderRole: .trash, isMuted: true)
        )
        XCTAssertEqual(items.map(\.title), ["Mark Read", "Spam", "Unmute", "Delete Permanently"])
        XCTAssertEqual(ConversationActionBar.items([.spam], in: .readerSample(folderRole: .junk))[0].title, "Not Spam")
    }

    /// Read-only mail keeps the bar's shape: each action off, under its catalogue name.
    func testReadOnlyKeepsEveryActionOff() {
        let items = ConversationActionBar.items(MailActionLayout.iPhone.bar, in: .readerSample(allowsMutations: false))
        XCTAssertEqual(items.map(\.title), ["Mark Unread", "Remind Me", "Done", "Star"])
        XCTAssertTrue(items.allSatisfy { !$0.isEnabled })
    }

    func testHostDropsAndSwitchesOffActions() {
        let items = ConversationActionBar.items(
            MailActionLayout.iPhone.bar, in: .readerSample(),
            isOffered: { $0 != .remindMe }, isEnabled: { $0 != .done }
        )
        XCTAssertEqual(items.map(\.action), [.markUnread, .done, .star])
        XCTAssertEqual(items.map(\.isEnabled), [true, false, true])
    }

    func testGroupsAreRunsInTheBarsOrder() {
        func groups(_ actions: [MailTriageAction]) -> [[MailTriageAction]] {
            ConversationActionBar.groups(ConversationActionBar.items(actions, in: .readerSample())).map { $0.map(\.action) }
        }
        XCTAssertEqual(groups(MailActionLayout.mac.bar), [[.done, .remindMe, .trash, .markUnread], [.star, .label, .move]])
        XCTAssertEqual(groups([.star, .done, .label]), [[.star], [.done], [.label]], "the user's order wins")
        XCTAssertEqual(groups([]), [])
    }

    func testPositionCountsFromOne() {
        let ids = ["a", "b", "c"]
        XCTAssertEqual(ConversationPosition(messageID: "b", in: ids)?.text, "2 / 3")
        XCTAssertEqual(ConversationPosition(messageID: "b", in: ids)?.accessibilityLabel, "Conversation 2 of 3")
        XCTAssertNil(ConversationPosition(messageID: "z", in: ids), "not on the list (opened from search)")
        XCTAssertNil(ConversationPosition(messageID: "a", in: ["a"]), "nothing to step through")
    }

    #if os(macOS)
    /// A header click runs its key's path: the same key the tooltip and ⌥ show.
    func testHeaderActionsRunTheirKeysCommand() {
        let bar = [ConversationActionBarItem].macDefaults
        XCTAssertEqual(
            bar.map { MailKeyCommand.reader($0.action, resolvedTitle: $0.title) },
            [.done, .remind, .trash, .toggleRead, .star, .label, .move]
        )
        XCTAssertEqual(MailKeyCommand.reader(.done, resolvedTitle: MailTriageAction.notDoneTitle), .notDone)
        XCTAssertEqual(MailKeyCommand.reader(.spam, resolvedTitle: "Not Spam"), .spam)
        XCTAssertEqual(MailKeyCommand.reader(.mute, resolvedTitle: "Unmute"), .mute)
    }
    #endif

    // MARK: State line

    func testStateChipsInOrder() {
        let facts = ConversationStateFacts(
            reminderText: "Tomorrow, 9:00", folder: .init(name: "Projects", role: .other),
            labels: ["Work", "Q4"], isMuted: true
        )
        XCTAssertEqual(
            ConversationStateChip.chips(facts),
            [.reminder("Tomorrow, 9:00"), .folder(.init(name: "Projects", role: .other)), .label("Work"), .label("Q4"), .muted]
        )
        XCTAssertEqual(ConversationStateChip.chips(ConversationStateFacts()), [], "nothing to say: no line")
    }

    /// The Inbox is the usual place, so it isn't said; Done is said as Done, not as its folder.
    func testFolderChipSkipsTheInboxAndSaysDone() {
        XCTAssertEqual(ConversationStateChip.chips(.init(folder: .init(name: "Inbox", role: .inbox))), [])
        XCTAssertEqual(ConversationStateChip.chips(.init(isDone: true, folder: .init(name: "Archive", role: .archive))), [.done])
        XCTAssertEqual(ConversationStateChip.chips(.init(folder: .init(name: "All Mail", role: .archive))), [],
                       "an archive copy beside the Inbox isn't Done")
        let trash = ConversationStateChip.folder(.init(name: "Trash", role: .trash))
        XCTAssertEqual(ConversationStateChip.chips(.init(folder: .init(name: "Trash", role: .trash))), [trash])
        XCTAssertEqual(trash.systemImage, "trash")
        XCTAssertEqual(trash.accessibilityLabel, "In Trash")
    }

    func testLabelsPastThreeAreCounted() {
        let chips = ConversationStateChip.chips(.init(labels: ["A", "B", "C", "D", "E"]))
        XCTAssertEqual(chips, [.label("A"), .label("B"), .label("C"), .moreLabels(2)])
        XCTAssertEqual(chips.last?.text, "+2")
        XCTAssertEqual(chips.last?.accessibilityLabel, "2 more labels")
    }

    @MainActor
    func testChipsOpenAndRemoveWhatTheySay() {
        var log: [String] = []
        let actions = ConversationStateActions(
            changeReminder: { log.append("change") }, removeReminder: { log.append("remove") },
            move: { log.append("move") }, labels: { log.append("labels") }, unmute: { log.append("unmute") }
        )
        for chip: ConversationStateChip in [.reminder("Tomorrow"), .done, .label("Work"), .moreLabels(1), .muted] {
            actions.open(chip)
        }
        XCTAssertEqual(log, ["change", "move", "labels", "labels", "unmute"])
        log = []
        actions.remove(.reminder("Tomorrow"))
        actions.remove(.muted)
        actions.remove(.label("Work"))
        XCTAssertEqual(log, ["remove", "unmute"], "a label's ✕ isn't offered: its chip opens Labels")
        XCTAssertEqual([ConversationStateChip.reminder("x"), .muted, .done, .label("x")].map(\.isRemovable), [true, true, false, false])
    }

    // MARK: Customize Actions

    func testEditingAListKeepsItsLimitAndOrder() {
        var editing = ActionListEditing(list: [.done, .star], limit: 3)
        XCTAssertEqual(editing.addable, [.markUnread, .remindMe, .move, .label, .trash, .spam, .mute])
        editing.add(.trash)
        XCTAssertTrue(editing.isFull)
        XCTAssertEqual(editing.addable, [])
        editing.add(.mute)
        XCTAssertEqual(editing.list, [.done, .star, .trash], "a full list takes no more")
        editing.move(.trash, by: -1)
        XCTAssertEqual(editing.list, [.done, .trash, .star])
        XCTAssertFalse(editing.canMove(.done, by: -1))
        editing.move(.done, by: -1)
        XCTAssertEqual(editing.list, [.done, .trash, .star], "nothing past the top")
        XCTAssertTrue(editing.canMove(.done, by: 1))
        editing.remove(.trash)
        XCTAssertEqual(editing.list, [.done, .star])
        XCTAssertFalse(editing.isFull)
    }
}

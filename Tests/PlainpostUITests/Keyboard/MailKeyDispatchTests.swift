#if os(macOS)
import Foundation
import PlainpostCore
import XCTest
@_spi(DesignPreview) @testable import PlainpostUI
import SwiftUI

/// Where the navigation and go-to keys lead: the drawer row a G chord opens, the row J/K and
/// ⌘↑/⌘↓ move to, and the message N/P step to in the reader.
final class MailKeyDispatchTests: XCTestCase {
    private let a1 = AccountID("a1")
    private let a2 = AccountID("a2")

    private func account(_ id: AccountID, _ name: String) -> Account {
        Account(id: id, displayName: name, email: EmailAddress("\(id.rawValue)@example.com"),
                imapHost: "imap.example.com", smtpHost: "smtp.example.com")
    }

    /// Each account with the standard folders (the archive one optional) and one of its own.
    private func accounts(archive: Bool = true) -> [MailboxAccountSection] {
        let paths: [(String, String?)] = [("INBOX", "\\Inbox"), ("Drafts", "\\Drafts"), ("Sent", "\\Sent")]
            + (archive ? [("Archive", "\\Archive")] : []) + [("Junk", "\\Junk"), ("Trash", "\\Trash"), ("Receipts", nil)]
        let list = [account(a1, "Home"), account(a2, "Work")]
        return MailboxDirectoryModel.sections(
            accounts: list,
            mailboxes: list.flatMap { account in
                paths.map { path, specialUse in
                    Mailbox(id: MailboxID("\(account.id.rawValue)-\(path)"), accountID: account.id,
                            name: path, path: path, specialUse: specialUse)
                }
            },
            unreadCounts: [:]
        )
    }

    private func drawer(_ scope: MailAccountScope, smartInbox: Bool = false, archive: Bool = true) -> [MailDrawerSection] {
        MailDrawerModel.sections(scope: scope, accounts: accounts(archive: archive), unreadCounts: SidebarUnreadCounts(rows: []),
                                 showsSmartInbox: smartInbox, showsNodeMailboxes: false)
    }

    private func item(_ target: MailGoTarget, _ scope: MailAccountScope, smartInbox: Bool = false,
                      archive: Bool = true) -> MailDrawerItem? {
        MailKeyDispatch.drawerItem(for: target, scope: scope, sections: drawer(scope, smartInbox: smartInbox, archive: archive))
    }

    private func folder(_ item: MailDrawerItem?) -> MailFolderRef? {
        if case .folder(let folder)? = item { return folder }
        return nil
    }

    // MARK: Go to

    func testGoInboxUnderAllAccountsOpensUnifiedInbox() {
        XCTAssertEqual(item(.inbox, .all), .destination(.allInboxes))
        XCTAssertEqual(item(.inbox, .all, smartInbox: true), .destination(.smartInbox))
    }

    func testGoDoneUnderAccountOpensThatAccountsDone() {
        XCTAssertEqual(item(.done, .account(a1)), .done(a1))
        XCTAssertEqual(item(.done, .all), .done(nil))
        XCTAssertNil(item(.done, .account(a1), archive: false), "no archive folder: Done is unavailable")
    }

    func testGoMutedOpensMuted() {
        XCTAssertEqual(item(.muted, .all), .muted(nil))
        XCTAssertEqual(item(.muted, .account(a1)), .muted(a1))
        XCTAssertEqual(item(.muted, .account(a1), archive: false), .muted(a1), "Muted needs no archive folder")
    }

    func testGHOpensRemindersUnderEveryScope() {
        XCTAssertEqual(item(.reminders, .all), .destination(.reminders))
        XCTAssertEqual(item(.reminders, .account(a1)), .destination(.reminders))
    }

    func testGoKeysUnderAnAccountOpenItsMailboxes() {
        XCTAssertEqual(folder(item(.inbox, .account(a2)))?.path, "INBOX")
        XCTAssertEqual(folder(item(.inbox, .account(a2)))?.accountID, a2)
        XCTAssertEqual(item(.starred, .account(a2)), .starred(a2))
        XCTAssertEqual(folder(item(.drafts, .account(a2)))?.role, .drafts)
        XCTAssertEqual(folder(item(.sent, .account(a2)))?.role, .sent)
        XCTAssertEqual(folder(item(.sent, .account(a2)))?.accountID, a2)
        // All Inboxes is every account's: the scope widens to All accounts when it opens.
        XCTAssertEqual(item(.allInboxes, .account(a2)), .destination(.allInboxes))
        XCTAssertNil(item(.labelPicker, .account(a2)), "G L opens ⌘K on Go to label")
    }

    func testGoKeysUnderAllAccountsOpenTheUnifiedMailboxes() {
        XCTAssertEqual(item(.starred, .all), .starred(nil))
        XCTAssertEqual(item(.drafts, .all), .destination(.drafts))
        XCTAssertEqual(item(.sent, .all), .destination(.sent))
        XCTAssertEqual(item(.allInboxes, .all), .destination(.allInboxes))
        XCTAssertNil(item(.labelPicker, .all))
    }

    // MARK: J/K, ⌘↑/⌘↓

    func testJKClampAtEnds() {
        let ids = ["a", "b", "c"]
        XCTAssertNil(MailKeyDispatch.adjacent(.next, current: "c", orderedIDs: ids))
        XCTAssertNil(MailKeyDispatch.adjacent(.previous, current: "a", orderedIDs: ids))
        XCTAssertEqual(MailKeyDispatch.adjacent(.next, current: "a", orderedIDs: ids), "b")
        XCTAssertEqual(MailKeyDispatch.adjacent(.previous, current: "c", orderedIDs: ids), "b")
    }

    func testJKWithNoSelectionStartAtTheFirstRow() {
        XCTAssertEqual(MailKeyDispatch.adjacent(.next, current: nil, orderedIDs: ["a", "b"]), "a")
        XCTAssertEqual(MailKeyDispatch.adjacent(.previous, current: "gone", orderedIDs: ["a", "b"]), "a")
        XCTAssertNil(MailKeyDispatch.adjacent(.next, current: nil, orderedIDs: []))
    }

    func testTopAndBottomSelectTheFirstAndLastRow() {
        let ids = ["a", "b", "c"]
        XCTAssertEqual(MailKeyDispatch.adjacent(.top, current: "b", orderedIDs: ids), "a")
        XCTAssertEqual(MailKeyDispatch.adjacent(.bottom, current: "b", orderedIDs: ids), "c")
        XCTAssertNil(MailKeyDispatch.adjacent(.top, current: "a", orderedIDs: ids), "already there")
        XCTAssertNil(MailKeyDispatch.adjacent(.done, current: "a", orderedIDs: ids))
    }

    // MARK: N/P

    func testNPStepBetweenTheOpenConversationsMessages() {
        let ids = ["m1", "m2", "m3"]
        XCTAssertEqual(ReaderMessageStep.target(forward: false, from: "m3", in: ids), "m2")
        XCTAssertEqual(ReaderMessageStep.target(forward: true, from: "m1", in: ids), "m2")
        XCTAssertNil(ReaderMessageStep.target(forward: true, from: "m3", in: ids), "the last message stays")
        XCTAssertNil(ReaderMessageStep.target(forward: false, from: "m1", in: ids))
        // Without a known message, the steps start from the newest.
        XCTAssertEqual(ReaderMessageStep.target(forward: false, from: nil, in: ids), "m2")
        XCTAssertNil(ReaderMessageStep.target(forward: true, from: nil, in: ids))
    }

    // MARK: Not done in a raw archive folder

    /// Gmail's All Mail holds Inbox mail too: there a row offers Not done only while it is Done.
    func testArchiveFolderRowOffersNotDoneOnlyWhenDone() {
        let allMail = MailFolderRef(accountID: a1, path: "[Gmail]/All Mail", name: "All Mail", role: .archive)
        XCTAssertTrue(NotDone.offersForListRow(rowsSource: .folder(allMail), copyRoles: [.archive]))
        XCTAssertFalse(NotDone.offersForListRow(rowsSource: .folder(allMail), copyRoles: [.archive, .inbox]))
        XCTAssertTrue(NotDone.offersForListRow(rowsSource: .done(nil), copyRoles: [.archive]))
        XCTAssertFalse(NotDone.offersForListRow(rowsSource: .done(nil), copyRoles: [.archive, .inbox]))
        XCTAssertFalse(NotDone.offersForListRow(rowsSource: nil, copyRoles: [.archive]))
    }

    // MARK: Shortcut list

    func testShortcutListGroupsTheKeySet() {
        let groups = ShortcutListSheet.groups
        XCTAssertEqual(groups.map(\.title), ["Move", "Act", "Write", "Go to", "Other"])
        let keys = groups.flatMap(\.shortcuts).map(\.keys)
        for expected in ["J ↓", "K ↑", "N", "P", "E", "⇧E", "⇧M", "H", "⌫ #", "!", "L", "V", "X", "⇧J ⇧K", "⌘A", "Z", "C", "R", "F",
                         "G I", "G E", "G A", "G L", "/", "⌘K", "?"] {
            XCTAssertTrue(keys.contains(expected), expected)
        }
        XCTAssertEqual(groups.first { $0.title == "Act" }?.shortcuts.first { $0.keys == "⇧M" }?.title, "Mute")
        XCTAssertEqual(
            groups.first { $0.title == "Move" }?.shortcuts.first { $0.keys == "Tab ⇧Tab" }?.title, "Next/previous split"
        )
        XCTAssertTrue(keys.contains("G H"), "Reminders")
    }

    // MARK: ⇧⌘↩ Send & Done

    private func draft() -> (Draft, ComposerRestoreSnapshot) {
        let snapshot = ComposerRestoreSnapshot(
            to: "alice@example.com", cc: "", bcc: "", subject: "Re: Plans", bodyMarkdown: "Yes",
            attachments: [], presentationMode: .newMessage, replyContext: nil, includesQuotedHistory: true)
        let draft = Draft(id: DraftID("drf_send_done"), accountID: AccountID("acc_test"),
                          from: EmailAddress("me@example.com"), to: [EmailAddress("alice@example.com")],
                          cc: [], bcc: [], subject: "Re: Plans", bodyPlain: "Yes", bodyMarkdown: "Yes",
                          createdBy: "test", aiGenerated: false, sourceThreadID: nil, attachments: [])
        return (draft, snapshot)
    }

    @MainActor
    private func waitUntil(_ condition: @MainActor () -> Bool, file: StaticString = #filePath, line: UInt = #line) async {
        for _ in 0..<200 {
            if condition() { return }
            await Task.yield()
        }
        XCTFail("Condition was not met.", file: file, line: line)
    }

    /// An inline reply's ⇧⌘↩: the window it was written in shows the conversation Done at
    /// once (even when another window is key), held on the send; once the send goes out the
    /// Done is let go to commit.
    @MainActor func testSendAndDoneMarksConversationDone() async {
        let registry = MailboxWindowRegistry()
        let home = UUID(), other = UUID()
        var doneIn: [UUID: [String]] = [:]
        var gate: SendAndDoneGate?
        registry.register(id: home, isKey: { false }, markDone: { doneIn[home, default: []].append($0); gate = $1 })
        registry.register(id: other, isKey: { true }, markDone: { doneIn[other, default: []].append($0); _ = $1 })
        var sent = false
        let coordinator = UndoSendCoordinator(sender: SendAndDoneSender(), sleep: { _ in }, didSend: { _ in sent = true })
        coordinator.onSendAndDone = { registry.markDone($0, gate: $1) }
        let (draft, snapshot) = draft()

        XCTAssertTrue(coordinator.schedule(
            draft: draft, restoring: snapshot, doneTarget: SendAndDoneTarget(messageID: "msg_1", originWindowID: home)))
        XCTAssertEqual(doneIn, [home: ["msg_1"]], "Done shows the moment the send is scheduled")
        XCTAssertNil(gate?.result, "held while the send can still be undone")
        await waitUntil { sent }
        XCTAssertEqual(gate?.result, true)
    }

    /// Undoing the send takes the Done back.
    @MainActor func testUndoingTheSendTakesTheDoneBack() {
        var gates: [SendAndDoneGate] = []
        let coordinator = UndoSendCoordinator(sender: SendAndDoneSender(), sleep: { _ in try await Task.sleep(for: .seconds(60)) })
        coordinator.onSendAndDone = { gates.append($1) }
        let (draft, snapshot) = draft()

        coordinator.schedule(draft: draft, restoring: snapshot, doneTarget: SendAndDoneTarget(messageID: "msg_1", originWindowID: nil))
        XCTAssertNotNil(coordinator.undoLatestSend())
        XCTAssertEqual(gates.map(\.result), [false])
    }

    /// A coordinator released while its Send & Done is armed (its window closed) takes the
    /// Done back instead of leaving it held for ever.
    @MainActor func testReleasingTheCoordinatorTakesAnArmedDoneBack() {
        var gates: [SendAndDoneGate] = []
        var coordinator: UndoSendCoordinator? = UndoSendCoordinator(
            sender: SendAndDoneSender(), sleep: { _ in try await Task.sleep(for: .seconds(60)) })
        coordinator?.onSendAndDone = { gates.append($1) }
        let (draft, snapshot) = draft()

        coordinator?.schedule(draft: draft, restoring: snapshot, doneTarget: SendAndDoneTarget(messageID: "msg_1", originWindowID: nil))
        XCTAssertEqual(gates.map(\.result), [nil])
        coordinator = nil
        XCTAssertEqual(gates.map(\.result), [false])
    }

    /// A send that fails at the end of its Undo window takes the Done back.
    @MainActor func testAFailedSendTakesTheDoneBack() async {
        var gates: [SendAndDoneGate] = []
        let coordinator = UndoSendCoordinator(
            sender: SendAndDoneSender(), sleep: { _ in },
            validateBeforeSend: { _, _ in throw PlainpostError.permissionDenied("account changed") })
        coordinator.onSendAndDone = { gates.append($1) }
        let (draft, snapshot) = draft()

        coordinator.schedule(draft: draft, restoring: snapshot, doneTarget: SendAndDoneTarget(messageID: "msg_1", originWindowID: nil))
        await waitUntil { coordinator.hasFailedSend }
        XCTAssertEqual(gates.map(\.result), [false])
    }

    /// The restored draft sent again with plain ⌘↩ on the same coordinator marks nothing Done.
    @MainActor func testResendingAfterUndoMarksNothingDone() async {
        let sleeps = FirstSleepWaits()
        var gates: [SendAndDoneGate] = []
        var sent = false
        let coordinator = UndoSendCoordinator(
            sender: SendAndDoneSender(), sleep: { try await sleeps.sleep($0) }, didSend: { _ in sent = true })
        coordinator.onSendAndDone = { gates.append($1) }
        let (draft, snapshot) = draft()

        coordinator.schedule(draft: draft, restoring: snapshot, doneTarget: SendAndDoneTarget(messageID: "msg_1", originWindowID: nil))
        let restored = coordinator.undoLatestSend()
        XCTAssertNotNil(restored)
        XCTAssertTrue(coordinator.schedule(draft: draft, restoring: snapshot, doneTarget: nil))
        await waitUntil { sent }
        XCTAssertEqual(gates.map(\.result), [false], "only the undone Send & Done, taken back")
    }

    /// A compose window's Done goes to the key mailbox window, else the first one open; with
    /// none open it is done without a toast.
    func testSendAndDoneRoutesToAMailboxWindow() {
        let a = UUID(), b = UUID(), gone = UUID()
        XCTAssertEqual(SendAndDoneRouting.handler(origin: a, windows: [a, b], keyWindow: b), .window(a), "the inline reply's own window")
        XCTAssertEqual(SendAndDoneRouting.handler(origin: gone, windows: [a, b], keyWindow: b), .window(b), "its window closed: the key one")
        XCTAssertEqual(SendAndDoneRouting.handler(origin: nil, windows: [a, b], keyWindow: b), .window(b))
        XCTAssertEqual(SendAndDoneRouting.handler(origin: nil, windows: [a, b], keyWindow: nil), .window(a), "none key: the first")
        XCTAssertEqual(SendAndDoneRouting.handler(origin: nil, windows: [], keyWindow: nil), .withoutToast)
    }

    /// Send & Done marks the conversation a reply or forward answers; a new message just sends.
    @MainActor func testSendAndDoneTargetsTheAnsweredConversation() {
        let composer = ComposerViewModel(composer: UnavailableComposerDraftHandler())
        composer.prepareNewMessage()
        XCTAssertNil(composer.sendAndDoneMessageID)
        composer.prepareForward(
            context: ComposerForwardContext(sourceMessageID: MessageID("m_fwd"), subject: "Deck", senderName: "Maria",
                                            senderAddress: "maria@example.com", dateLabel: "Sep 26", quotedBody: "Slides"),
            attachments: [], unavailable: [])
        XCTAssertEqual(composer.sendAndDoneMessageID, "m_fwd")
        composer.prepareReply(context: ComposerReplyContext(
            sourceThreadID: nil, sourceMessageID: MessageID("m_reply"), rfcMessageID: nil, references: [],
            recipient: "maria@example.com", subject: "Plans", senderName: "Maria", dateLabel: "Sep 26", quotedBody: "Hi"))
        XCTAssertEqual(composer.sendAndDoneMessageID, "m_reply")
        composer.prepareNewMessage()
        XCTAssertNil(composer.sendAndDoneMessageID)
    }

    /// An undone send, or a popped-out forward, comes back still knowing what it forwards.
    @MainActor func testTheForwardTargetSurvivesARestore() {
        let composer = ComposerViewModel(composer: UnavailableComposerDraftHandler())
        composer.prepareForward(
            context: ComposerForwardContext(sourceMessageID: MessageID("m_fwd"), subject: "Deck", senderName: "Maria",
                                            senderAddress: "maria@example.com", dateLabel: "Sep 26", quotedBody: "Slides"),
            attachments: [], unavailable: [])
        let snapshot = composer.restorationSnapshot
        XCTAssertEqual(snapshot.forwardSourceMessageID, "m_fwd")
        let decoded = try? JSONDecoder().decode(ComposerRestoreSnapshot.self, from: JSONEncoder().encode(snapshot))
        XCTAssertEqual(decoded?.forwardSourceMessageID, "m_fwd")

        let restored = ComposerViewModel(composer: UnavailableComposerDraftHandler())
        restored.restore(from: snapshot)
        XCTAssertEqual(restored.sendAndDoneMessageID, "m_fwd")
    }

    // MARK: R/F from the list

    func testAReplyFromTheListWaitsForTheThreadThenComposes() {
        let t0 = Date(timeIntervalSince1970: 1_000)
        var pending = PendingKeyCompose(command: .reply, messageID: "m1", startedAt: t0)
        XCTAssertEqual(pending.step(openMessageID: nil, selectedMessageID: "m1", threadHasMessage: false, now: t0), .wait,
                       "still on the list, about to open")
        XCTAssertEqual(pending.step(openMessageID: "m1", selectedMessageID: "m1", threadHasMessage: false, now: t0), .wait,
                       "open, its thread loading")
        XCTAssertEqual(pending.step(openMessageID: "m1", selectedMessageID: "m1", threadHasMessage: true, now: t0), .compose)
    }

    /// Back on the list (Esc), another conversation, or a thread that never loads: the reply
    /// never starts later on its own.
    func testAStaleReplyFromTheListIsDropped() {
        let t0 = Date(timeIntervalSince1970: 1_000)
        var backToList = PendingKeyCompose(command: .reply, messageID: "m1", startedAt: t0)
        _ = backToList.step(openMessageID: "m1", selectedMessageID: "m1", threadHasMessage: false, now: t0)
        XCTAssertEqual(backToList.step(openMessageID: nil, selectedMessageID: "m1", threadHasMessage: true, now: t0), .drop)

        var elsewhere = PendingKeyCompose(command: .forward, messageID: "m1", startedAt: t0)
        XCTAssertEqual(elsewhere.step(openMessageID: "m2", selectedMessageID: "m2", threadHasMessage: false, now: t0), .drop)

        var neverLoads = PendingKeyCompose(command: .reply, messageID: "m1", startedAt: t0)
        _ = neverLoads.step(openMessageID: "m1", selectedMessageID: "m1", threadHasMessage: false, now: t0)
        XCTAssertEqual(neverLoads.step(openMessageID: "m1", selectedMessageID: "m1", threadHasMessage: true,
                                       now: t0.addingTimeInterval(PendingKeyCompose.timeout + 1)), .drop)
    }

    func testSendAndDoneIsShiftCommandReturnAndOpenInWindowMoves() {
        XCTAssertEqual(ComposeCommand.sendAndDone.shortcut?.label, "⇧⌘↩")
        XCTAssertEqual(ComposeCommand.sendAndDone.shortcut?.modifiers, [.command, .shift])
        XCTAssertEqual(ComposeCommand.popOut.shortcut?.label, "⌥⌘↩")
        XCTAssertEqual(ComposeCommand.popOut.shortcut?.modifiers, [.command, .option])
    }

    // MARK: Wiring

    func testRootViewWiresTheNavigationAndWritingKeys() throws {
        let source = try String(contentsOfFile: #filePath.replacingOccurrences(
            of: "Tests/PlainpostUITests/Keyboard/MailKeyDispatchTests.swift",
            with: "Sources/PlainpostUI/PlainpostRootView.swift"))
        let start = try XCTUnwrap(source.range(of: "private func runMailKey(_ command: MailKeyCommand)"))
        let body = String(source[start.upperBound...].prefix(9_000))
        XCTAssertTrue(body.contains("MailKeyDispatch.drawerItem(for: target"))
        XCTAssertTrue(body.contains("selectDrawerItem(item)"), "G goes through the drawer's own selection")
        XCTAssertTrue(body.contains("searchController.present(query: nil, accountScope: searchAccountScope)"))
        // A key's action on one conversation runs where the header's clicks run it too.
        let conversationStart = try XCTUnwrap(source.range(of: "private func performConversationCommand(_ command: MailKeyCommand"))
        let conversation = String(source[conversationStart.upperBound...].prefix(6_000))
        XCTAssertTrue(body.contains("performConversationCommand(command, on: messageID, inReader: mailKeyFocus == .reader)"))
        XCTAssertTrue(conversation.contains("commandSurfaces.openLabels(for: row)"))
        XCTAssertTrue(source.contains("session.requestRemindMe(\n                [MessageID(messageID)],"), "H asks the one route, on every account")
        XCTAssertTrue(body.contains("isShortcutListPresented = true"))
        XCTAssertTrue(body.contains("""
                case .back:
                    // Esc clears the list's selection first; in the reader it goes back to the list.
                    pendingKeyCompose = nil
        """), "Esc drops a reply waiting on its conversation")
        XCTAssertTrue(body.contains("""
                case .done, .remind, .star, .toggleRead, .trash, .spam, .label, .move:
                    // In the list they act on the selection; in the reader, on the open conversation.
                    if MailSelectionRouting.actsOnSelection(inList: mailKeyFocus == .list, selectionIsEmpty: mailbox.selection.isEmpty) {
                        performOnSelection(command)
                        return
                    }
        """), "in the list, with a selection, the action keys act on all of it")
        XCTAssertTrue(body.contains("mailbox.selection.toggle(focused)"), "X")
        XCTAssertTrue(body.contains("extendSelectionByKey(down: command == .extendDown)"), "⇧J/⇧K")
        XCTAssertTrue(body.contains("mailbox.selection.selectAll(mailbox.scrollRuntime.orderedMessageIDs)"), "⌘A")
        XCTAssertTrue(source.contains("""
                                commandCenter: commandCenter.isPresented, commandSurfaces: commandSurfaces.isPresented,
                                movePalette: movePalette != nil, shortcutList: isShortcutListPresented,
                                floatingDrawer: drawerOverlayPresentation.wrappedValue
        """), "the palettes, the shortcut list and the floating drawer take the keys")
        XCTAssertTrue(source.contains("hasSelection: { !mailbox.selection.isEmpty || tutorial.isActive },"),
                      "Esc in the list only with a selection, or to end the keyboard tour")
    }

    /// E in the reader opens the next conversation inside the action (`navigateAfter`), so Z
    /// reopens the one marked Done instead of leaving the user on the next.
    func testReaderDoneOpensTheNextAsPartOfTheAction() throws {
        let source = try String(contentsOfFile: #filePath.replacingOccurrences(
            of: "Tests/PlainpostUITests/Keyboard/MailKeyDispatchTests.swift",
            with: "Sources/PlainpostUI/PlainpostRootView.swift"))
        let start = try XCTUnwrap(source.range(of: "private func markDone(\n        _ messageID: String, isMute: Bool = false"))
        let end = try XCTUnwrap(source.range(of: "private func markDoneAfterSend", range: start.upperBound..<source.endIndex))
        let body = String(source[start.upperBound..<end.lowerBound])
        XCTAssertTrue(body.contains(
            "messageActions.perform(.archive, messageID: messageID, isMute: isMute, onUndo: onUndo, navigateAfter: {"
        ), "Mute's Done goes the same way, with its toast and Undo hook")
        XCTAssertFalse(body.contains("messageActions.perform(.archive, messageID: messageID)\n"),
                       "no Done whose next conversation opens outside the action")
        XCTAssertTrue(source.contains("MailKeyDispatch.keyMessageID("), "the key target goes through the listed check")
    }
}
/// The first sleep (the first send's Undo window) waits until cancelled; later ones end at once.
private final class FirstSleepWaits: @unchecked Sendable {
    private let lock = NSLock()
    private var count = 0

    func sleep(_ duration: Duration) async throws {
        let first = lock.withLock { count += 1; return count == 1 }
        if first { try await Task.sleep(for: .seconds(60)) }
    }
}

private struct SendAndDoneSender: DirectComposerSending {
    func send(draft: Draft) async throws -> DirectComposerSendResult {
        DirectComposerSendResult(messageID: "msg_sent", remoteSentCopyAppended: true)
    }
}
#endif

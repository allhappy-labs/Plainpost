import Combine
import XCTest
import PlainpostCore
import PlainpostDB
import PlainpostProtocolTypes
@testable import PlainpostUI

@MainActor
final class MessageActionControllerTests: XCTestCase {
    private final class Recorder {
        var performed: [(InboxMailAction, String)] = []
        var intents: [MailIntentRequest?] = []
        var outcome: InboxMailActionOutcome = .succeeded(.init(messageID: MessageID("x"), action: .archive))
        var failures: [String] = []
    }

    /// A controller on a store-first backend (`FakeMailIntentCore`): each action reaches the core at once with its
    /// intent, and Undo goes to the core. `sleeper` is kept for the tests that wait for the started actions.
    private func make(
        delay: MailCommitDelay, recorder: Recorder, sleeper: ControlledSleeper? = nil, core: FakeMailIntentCore? = nil,
        storeFirst: Bool = true
    )
        -> (MessageActionController, MailboxController, MailboxRefreshBus) {
        let mailbox = MailboxController(
            destination: .allInboxes,
            selectedMessageID: nil,
            navigation: MailboxWorkspaceNavigationState(initialContext: .mailbox(destination: .allInboxes))
        )
        let bus = MailboxRefreshBus()
        let core = core ?? FakeMailIntentCore()
        let controller = MessageActionController(
            mailbox: mailbox, refreshBus: bus, commitDelay: delay,
            performIntent: { action, id, _, intent in
                recorder.performed.append((action, id))
                recorder.intents.append(intent)
                guard case .succeeded(let result) = recorder.outcome else { return recorder.outcome }
                return .succeeded(core.record(action, id, intent, result: result))
            },
            intents: storeFirst ? core : nil,
            reproject: {},
            reportFailure: { recorder.failures.append($0) }
        )
        sleeper?.controller = controller
        return (controller, mailbox, bus)
    }

    /// Lets an Undo finish: the action's calls reach the core, then the ledger's request, then the rows come back.
    private func settle(_ controller: MessageActionController) async {
        await controller.waitForStartedActions()
        for _ in 0..<60 { await Task.yield() }
    }

    /// Undo after Mark as Spam leaves the message in its folder: nothing reached the server.
    /// The Mac and iPhone shells take `didCommit` for their folder rows; the session's hook stays.
    func testACommitReachesTheSessionHookAndTheViewsClosure() async {
        let mailbox = MailboxController(
            destination: .allInboxes, selectedMessageID: nil,
            navigation: MailboxWorkspaceNavigationState(initialContext: .mailbox(destination: .allInboxes))
        )
        let controller = MessageActionController(
            mailbox: mailbox, refreshBus: MailboxRefreshBus(), commitDelay: .zero,
            performInMailbox: { action, id, _ in .succeeded(.init(messageID: MessageID(id), action: action)) },
            reproject: {}, reportFailure: { _ in }
        )
        var session: [String] = []
        var view: [String] = []
        controller.sessionDidCommit = { id, _ in session.append(id) }
        controller.didCommit = { id, _ in view.append(id) }
        controller.perform(.delete, messageID: "m1")
        await controller.waitForStartedActions()
        XCTAssertEqual(session, ["m1"])
        XCTAssertEqual(view, ["m1"])
    }

    /// A threaded list's Done takes the conversation's Inbox messages, read as it starts: a
    /// reply arriving during the grace stays. The row's own message last.
    func testDoneTakesTheWholeConversationChosenAsItStarts() async {
        let recorder = Recorder()
        let sleeper = ControlledSleeper()
        let (controller, _, _) = make(delay: .seconds(4), recorder: recorder, sleeper: sleeper)
        var siblings: [MailSibling] = ["older"]
        controller.conversationSiblings = { ids, _ in
            let found = ids.contains("newest") ? ["newest": siblings] : [:]
            return Task { found }
        }
        controller.perform(.archive, messageID: "newest", scope: .threadedList)
        siblings = ["older", "reply-during-grace"]
        XCTAssertTrue(recorder.performed.isEmpty)
        await sleeper.release()
        await controller.waitForStartedActions()
        XCTAssertEqual(recorder.performed.map(\.1), ["older", "newest"])
    }

    /// Trash, Spam and Move take the whole conversation from a threaded list, fixed as they
    /// start; Undo brings it all back and nothing reaches the backend.
    func testEveryRemovalTakesTheConversation() async {
        for action in [InboxMailAction.delete, .markAsJunk(junkPath: "Junk"), .move(to: "Projects")] {
            let recorder = Recorder()
            let sleeper = ControlledSleeper()
            let (controller, _, _) = make(delay: .seconds(4), recorder: recorder, sleeper: sleeper)
            var reached: [MailConversationReach] = []
            controller.conversationSiblings = { _, reach in reached.append(reach); return Task { ["newest": ["older"]] } }
            controller.perform(action, messageID: "newest", scope: .threadedList)
            await sleeper.release()
            await controller.waitForStartedActions()
            XCTAssertEqual(recorder.performed.map(\.1), ["older", "newest"], "\(action)")
            XCTAssertEqual(recorder.performed.map(\.0), [action, action])
            XCTAssertEqual(reached.map(\.copies), [.ownMailbox], "a Mac threaded list names no folder")
        }
    }

    func testReachFollowsWhatIsShown() {
        func reach(
            _ action: InboxMailAction, _ scope: MailActionScope, shownIn path: String? = nil,
            source: FolderRowsModel.Source? = nil, notDone: Bool = false
        ) -> MailConversationReach? {
            .of(action, scope: scope, shownIn: path, rowsSource: source, isNotDone: notDone)
        }
        XCTAssertNil(reach(.delete, .message, shownIn: "Projects"), "per-message lists")
        XCTAssertNil(reach(.move(to: "INBOX"), .message, notDone: true), "Not done on an archive folder's row")
        XCTAssertEqual(reach(.archive, .threadedList), .mailbox("INBOX", requireMember: true))
        XCTAssertEqual(reach(.archive, .reader, shownIn: "Projects"), .mailbox("INBOX", requireMember: false))
        XCTAssertEqual(reach(.delete, .threadedList, shownIn: "INBOX"), .mailbox("INBOX", requireMember: true), "iPhone's Inbox")
        XCTAssertEqual(reach(.markAsJunk(junkPath: "Junk"), .reader, shownIn: "Projects"), .notOwnMail(.mailbox("Projects", requireMember: false)))
        XCTAssertEqual(reach(.markAsJunk(junkPath: "Junk"), .threadedList), .notOwnMail(.ownMailbox))
        XCTAssertEqual(reach(.markAsJunk(junkPath: "Junk"), .threadedList, source: .done(nil)), .notOwnMail(.done(includingSent: true)))
        XCTAssertEqual(reach(.delete, .reader, shownIn: "Sent"), .mailbox("Sent", requireMember: false), "Trash may take Sent")
        XCTAssertEqual(reach(.delete, .threadedList), .ownMailbox, "Mac's Inbox and Starred")
        XCTAssertEqual(reach(.delete, .reader, source: .done(nil)), .done(includingSent: true))
        XCTAssertEqual(reach(.move(to: "Projects"), .threadedList, source: .done(nil)), .done(includingSent: true))
        XCTAssertEqual(reach(.move(to: "INBOX"), .threadedList, source: .done(nil), notDone: true), .done(includingSent: false))
        XCTAssertEqual(reach(.move(to: "INBOX"), .reader, shownIn: "Archive", notDone: true), .done(includingSent: false))
        for perMessage in [InboxMailAction.deletePermanently, .flag, .unflag, .markRead, .markUnread] {
            XCTAssertNil(reach(perMessage, .reader), "\(perMessage)")
        }
    }

    /// Done from a folder's reader takes the Inbox messages: each names its own Inbox copy, not
    /// the folder it isn't in, which the backend would refuse. The row names the copy shown.
    func testASiblingNamesItsOwnCopyNotTheRows() async {
        let mailbox = MailboxController(
            destination: .allInboxes, selectedMessageID: nil,
            navigation: MailboxWorkspaceNavigationState(initialContext: .mailbox(destination: .allInboxes))
        )
        var named: [String: String?] = [:]
        let controller = MessageActionController(
            mailbox: mailbox, refreshBus: MailboxRefreshBus(), commitDelay: .zero,
            performInMailbox: { action, id, path in
                named[id] = path
                return .succeeded(.init(messageID: MessageID(id), action: action))
            },
            reproject: {}, reportFailure: { _ in }
        )
        controller.conversationSiblings = { _, reach in
            let path = reach.copies == .mailbox("INBOX", requireMember: false) ? "INBOX" : "Projects"
            return Task { ["row": [MailSibling(id: "sibling", mailboxPath: path)]] }
        }
        controller.perform(.archive, messageID: "row", shownIn: "Projects", scope: .reader)
        await controller.waitForStartedActions()
        XCTAssertEqual(named["row"], "Projects")
        XCTAssertEqual(named["sibling"], "INBOX")
        named = [:]
        _ = await controller.performBatch(.delete, messageIDs: ["row"], shownIn: "Projects", scope: .reader)
        XCTAssertEqual(named["sibling"], "Projects")
        // A list that names no folder still names each sibling's matched copy.
        named = [:]
        controller.conversationSiblings = { _, _ in Task { ["row": [MailSibling(id: "sibling", mailboxPath: "Archive")]] } }
        controller.perform(.delete, messageID: "row", scope: .threadedList)
        await controller.waitForStartedActions()
        XCTAssertEqual(named["sibling"], "Archive")
        XCTAssertEqual(named["row"], .some(nil))
        named = [:]
        _ = await controller.performBatch(.delete, messageIDs: ["row"], scope: .threadedList)
        XCTAssertEqual(named["sibling"], "Archive")
    }

    /// Each removal takes the conversation's other message along in the same `PerformAction`, on one entry with the
    /// row's title; Undo inside the window cancels both in the core, and nothing of them is left hidden.
    func testUndoOfEveryRemovalBringsItsSiblingsBack() async throws {
        for action in [InboxMailAction.delete, .markAsJunk(junkPath: "Junk"), .move(to: "Projects")] {
            let recorder = Recorder()
            let core = FakeMailIntentCore()
            let (controller, _, _) = make(delay: .seconds(4), recorder: recorder, core: core)
            controller.conversationSiblings = { _, _ in Task { ["row": ["older"]] } }
            controller.perform(action, messageID: "row", scope: .threadedList)
            await settle(controller)
            XCTAssertEqual(recorder.performed.map(\.1), ["older", "row"], "\(action)")
            XCTAssertEqual(core.performs.count, 1, "one action for the conversation")
            XCTAssertEqual(core.entries.map(\.operationIDs.count), [2], "one entry: Undo after the window inverts both")
            XCTAssertTrue(controller.undo(), "\(action)")
            await settle(controller)
            XCTAssertEqual(Set(core.cancelled), ["older", "row"], "\(action)")
            XCTAssertTrue(controller.overlayState.overlays.isEmpty, "\(action)")
            XCTAssertEqual(controller.ledger.entries.count, 1, "listed once, as the action")
        }
    }

    /// A sibling fails after another went: the one that went stays gone and the list refreshes;
    /// the failed one and the row come back.
    func testAPartialFailureKeepsWhatWentAndRefreshes() async throws {
        let mailbox = MailboxController(
            destination: .allInboxes, selectedMessageID: nil,
            navigation: MailboxWorkspaceNavigationState(initialContext: .mailbox(destination: .allInboxes))
        )
        let bus = MailboxRefreshBus()
        let before = bus.revision
        var failures: [String] = []
        let controller = MessageActionController(
            mailbox: mailbox, refreshBus: bus, commitDelay: .zero,
            performInMailbox: { action, id, _ in
                id == "fails" ? .failed(message: "No") : .succeeded(.init(messageID: MessageID(id), action: action))
            },
            reproject: {}, reportFailure: { failures.append($0) }
        )
        var committed: [String] = []
        controller.didCommit = { id, _ in committed.append(id) }
        var retire: [@MainActor () -> Void] = []
        controller.afterListRefresh = { retire.append($0) }
        controller.conversationSiblings = { _, _ in Task { ["row": ["went", "fails", "never"]] } }
        controller.perform(.delete, messageID: "row", scope: .threadedList)
        await controller.waitForStartedActions()
        XCTAssertEqual(committed, ["went"])
        XCTAssertEqual(failures, ["No"])
        XCTAssertGreaterThan(bus.revision, before, "the list reads the mail again")
        XCTAssertEqual(controller.overlayState.overlays["went"]?.hidesRow, true, "gone until that read lands")
        for id in ["row", "fails", "never"] { XCTAssertNil(controller.overlayState.overlays[id], id) }
        for run in retire { run() }
        XCTAssertNil(controller.overlayState.overlays["went"])
    }

    /// Every large removal says what it is doing, and goes as the backend's batch where it has one.
    func testLargeRemovalsShowAStatusAndUseTheBackendsBatch() async throws {
        let locale = Locale(identifier: "en_US")
        let text: (InboxMailAction, String?) -> String = {
            MessageActionController.bulkStatusText($0, isNotDone: false, folderName: $1, completed: 312, total: 1240, locale: locale)
        }
        XCTAssertEqual(text(.delete, nil), "Moving 312 of 1,240 to Trash…")
        XCTAssertEqual(text(.markAsJunk(junkPath: "Junk"), nil), "Marking 312 of 1,240 as spam…")
        XCTAssertEqual(text(.move(to: "A/Projects"), nil), "Moving 312 of 1,240 to Projects…")
        XCTAssertEqual(text(.move(to: "A/Projects"), "Work"), "Moving 312 of 1,240 to Work…")
        XCTAssertEqual(text(.archive, nil), "Marking 312 of 1,240 Done…")
        let recorder = Recorder()
        // The backend's batch is the route without a store-first one (the apps' go store first, per message).
        let (controller, _, _) = make(delay: .zero, recorder: recorder, storeFirst: false)
        let ids = (0..<60).map { "m\($0)" }
        var batched: [(InboxMailAction, Int)] = []
        var statusDuring: String?
        controller.performRemovalBatch = { action, leaving, settled in
            batched.append((action, leaving.count))
            statusDuring = controller.bulkCommitStatus
            settled(leaving)
            return Dictionary(uniqueKeysWithValues: leaving.map {
                ($0, InboxMailActionOutcome.succeeded(.init(messageID: MessageID($0), action: action)))
            })
        }
        let outcome = await controller.performBatch(.delete, messageIDs: ids, scope: .message)
        XCTAssertEqual(outcome.succeeded.count, 60)
        XCTAssertEqual(batched.map(\.1), [60])
        XCTAssertEqual(batched.first?.0, .delete)
        XCTAssertTrue(recorder.performed.isEmpty)
        XCTAssertEqual(statusDuring, "Moving 60 to Trash…")
        XCTAssertNil(controller.bulkCommitStatus)
    }

    /// A large Done that commits at once still shows its line for two seconds, on both apps'
    /// status lines (`shownBulkCommitStatus`); the line goes once the time is up.
    func testABulkCommitsStatusLineIsHeldAtLeastTwoSeconds() async throws {
        let recorder = Recorder()
        let (controller, _, _) = make(delay: .zero, recorder: recorder, storeFirst: false)
        let gate = BackendGate()
        let hold = StatusHoldRecorder()
        controller.statusHoldClock = { hold.now }
        controller.statusHoldSleep = { duration in
            await hold.wait(duration, gate: gate)
        }
        controller.performRemovalBatch = { action, leaving, settled in
            hold.now += .milliseconds(500)
            settled(leaving)
            return Dictionary(uniqueKeysWithValues: leaving.map {
                ($0, InboxMailActionOutcome.succeeded(.init(messageID: MessageID($0), action: action)))
            })
        }
        _ = await controller.performBatch(.archive, messageIDs: (0..<60).map { "m\($0)" }, scope: .message)
        XCTAssertNil(controller.bulkCommitStatus, "the commit is over")
        XCTAssertEqual(controller.shownBulkCommitStatus?.hasPrefix("Marking 60"), true, "its line stays")
        for _ in 0..<20 where hold.waited.isEmpty { await Task.yield() }
        XCTAssertEqual(hold.waited.count, 1)
        XCTAssertLessThanOrEqual(hold.waited.first ?? .zero, .seconds(2), "for what is left of two seconds")
        XCTAssertGreaterThan(hold.waited.first ?? .zero, .zero)
        gate.open()
        for _ in 0..<20 where controller.shownBulkCommitStatus != nil { await Task.yield() }
        XCTAssertNil(controller.shownBulkCommitStatus)
    }

    /// Each new line of a bulk commit is held its two seconds from when it showed: a line that
    /// changed just before the commit ended isn't cut short by the time the first one stood.
    func testEachNewBulkStatusLineRestartsItsHold() async throws {
        let recorder = Recorder()
        let (controller, _, _) = make(delay: .zero, recorder: recorder, storeFirst: false)
        let gate = BackendGate()
        let hold = StatusHoldRecorder()
        controller.statusHoldClock = { hold.now }
        controller.statusHoldSleep = { duration in
            await hold.wait(duration, gate: gate)
        }
        var lines: [String?] = []
        controller.performRemovalBatch = { action, leaving, settled in
            hold.now += .milliseconds(1500)
            settled(Array(leaving.prefix(30)))
            lines.append(controller.shownBulkCommitStatus)
            hold.now += .milliseconds(200)
            return Dictionary(uniqueKeysWithValues: leaving.map {
                ($0, InboxMailActionOutcome.succeeded(.init(messageID: MessageID($0), action: action)))
            })
        }
        _ = await controller.performBatch(.delete, messageIDs: (0..<60).map { "m\($0)" }, scope: .message)
        XCTAssertEqual(lines, ["Moving 30 of 60 to Trash…"])
        for _ in 0..<20 where hold.waited.isEmpty { await Task.yield() }
        XCTAssertEqual(hold.waited.count, 1)
        XCTAssertEqual(hold.waited.first, .milliseconds(1800), "two seconds from the new line, not from the first")
        gate.open()
        for _ in 0..<20 where controller.shownBulkCommitStatus != nil { await Task.yield() }
        XCTAssertNil(controller.shownBulkCommitStatus)
    }

    /// Ask Mail's list names messages: nothing widens from it, or from a message it opened.
    func testAskMailsListStaysPerMessage() throws {
        XCTAssertEqual(MailActionScope.ofList(showsOneFolder: false, showsAskMailList: false), .threadedList)
        XCTAssertEqual(MailActionScope.ofList(showsOneFolder: true, showsAskMailList: false), .message)
        XCTAssertEqual(MailActionScope.ofList(showsOneFolder: false, showsAskMailList: true), .message)
        XCTAssertEqual(MailActionScope.ofReader(showsAskMailList: false), .reader)
        XCTAssertEqual(MailActionScope.ofReader(showsAskMailList: true), .message)
        let root = try String(contentsOf: URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Sources/PlainpostUI/PlainpostRootView.swift"), encoding: .utf8)
        XCTAssertTrue(root.contains("session.agentChat.reviewInList != nil || session.agentChat.shownList != nil"),
                      "the list's Ask Mail review (reviewInList) or shown list makes actions per message")
        XCTAssertFalse(root.contains("scope: .reader"), "every reader action goes through readerActionScope")
    }

    /// Not done in the Done view: one Undo per selection, counting conversations, and its status
    /// line says what it is doing. Only the Done messages go back.
    func testNotDoneTakesTheConversationsDoneMessagesAndCountsConversations() async throws {
        let recorder = Recorder()
        let sleeper = ControlledSleeper()
        let (controller, _, _) = make(delay: .seconds(4), recorder: recorder, sleeper: sleeper)
        var reached: [MailConversationReach] = []
        controller.conversationSiblings = { _, reach in
            reached.append(reach)
            return Task { ["a": (0..<30).map { MailSibling(id: "a-\($0)", mailboxPath: nil) }, "b": (0..<30).map { MailSibling(id: "b-\($0)", mailboxPath: nil) }] }
        }
        let run = Task {
            await controller.performBatch(.move(to: "INBOX"), messageIDs: ["a", "b"], scope: .threadedList, isNotDone: true)
        }
        await Task.yield()
        XCTAssertEqual(reached, [.done(includingSent: false)])
        let toast = try XCTUnwrap(controller.ledger.toast)
        XCTAssertEqual(toast.model.title, "2 Not done", "the toast counts conversations")
        await sleeper.release()
        let outcome = await run.value
        XCTAssertEqual(outcome.succeeded.count, 62)
        XCTAssertNil(controller.bulkCommitStatus, "gone once it settled")
        let notDone: (Int) -> String = {
            MessageActionController.bulkStatusText(.move(to: "INBOX"), isNotDone: true, folderName: "Inbox", completed: $0, total: 1240, locale: Locale(identifier: "en_US"))
        }
        XCTAssertEqual(notDone(0), "Moving 1,240 back to the Inbox…")
        XCTAssertEqual(notDone(312), "Moving 312 of 1,240 back to the Inbox…")
    }

    func testNotDoneUndoRestoresWhatItTook() async throws {
        let recorder = Recorder()
        let core = FakeMailIntentCore()
        let (controller, _, _) = make(delay: .seconds(4), recorder: recorder, core: core)
        controller.conversationSiblings = { _, _ in Task { ["row": ["older"]] } }
        controller.perform(.move(to: "INBOX"), messageID: "row", isNotDone: true, scope: .threadedList)
        await settle(controller)
        XCTAssertEqual(controller.ledger.toast?.model.title, "Not done")
        XCTAssertTrue(controller.undo())
        await settle(controller)
        XCTAssertTrue(controller.overlayState.overlays.isEmpty)
        XCTAssertEqual(Set(core.cancelled), ["older", "row"])
    }

    /// Per-message lists (an account's Inbox, an iPhone folder): one row is one message.
    func testAPerMessageListDoesNotWiden() async {
        let recorder = Recorder()
        let (controller, _, _) = make(delay: .zero, recorder: recorder)
        var asked = 0
        controller.conversationSiblings = { _, _ in asked += 1; return Task { ["newest": ["older"], "a": ["older"]] } }
        controller.perform(.archive, messageID: "newest", shownIn: "INBOX")
        await controller.waitForStartedActions()
        _ = await controller.performBatch(.archive, messageIDs: ["a", "b"], shownIn: "INBOX")
        XCTAssertEqual(recorder.performed.map(\.1).sorted(), ["a", "b", "newest"])
        XCTAssertEqual(asked, 0)
    }

    /// The reader shows the whole conversation, on any list, even a row outside the Inbox; a
    /// threaded list's row outside the Inbox (Starred, filed in Projects) takes nothing.
    func testTheReaderWidensEverywhereAListOnlyFromTheInbox() async {
        let recorder = Recorder()
        let (controller, _, _) = make(delay: .zero, recorder: recorder)
        var requireInbox: [Bool] = []
        controller.conversationSiblings = { _, reach in
            if case let .mailbox(_, require) = reach { requireInbox.append(require) }
            return Task { [:] }
        }
        controller.perform(.archive, messageID: "x", shownIn: "Projects", scope: .reader)
        controller.perform(.archive, messageID: "y", scope: .threadedList)
        await controller.waitForStartedActions()
        XCTAssertEqual(requireInbox, [false, true])
    }

    /// Unsubscribe's Done names the sender's messages: others in those threads stay.
    func testUnsubscribesNamedMessagesAreNotWidened() async throws {
        let recorder = Recorder()
        let (controller, _, _) = make(delay: .zero, recorder: recorder)
        controller.conversationSiblings = { _, _ in Task { ["theirs": ["someone-elses"]] } }
        _ = await controller.performBatch(.archive, messageIDs: ["theirs"], shownIn: "INBOX", conversationKeys: [:])
        XCTAssertEqual(recorder.performed.map(\.1), ["theirs"])
        let root = try String(contentsOf: URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Sources/PlainpostUI/PlainpostRootView.swift"), encoding: .utf8)
        XCTAssertTrue(root.contains("messageActions.performBatch(.archive, messageIDs: ids, shownIn: \"INBOX\", conversationKeys: [:])"))
    }

    /// Acted on an older message (from search, Send & Done): the conversation's row is the newest one, and it goes
    /// too, as its own change; Undo brings both back.
    func testActingOnAnOlderMessageTakesTheConversationsRowUntilUndo() async throws {
        let recorder = Recorder()
        let core = FakeMailIntentCore()
        let (controller, _, _) = make(delay: .seconds(4), recorder: recorder, core: core)
        var listRefreshed: [@MainActor () -> Void] = []
        controller.afterListRefresh = { listRefreshed.append($0) }
        controller.conversationSiblings = { _, _ in Task { ["older": ["newest-row"]] } }
        controller.perform(.archive, messageID: "older", scope: .reader)
        await settle(controller)
        XCTAssertEqual(controller.overlayState.overlays["newest-row"]?.hidesRow, true, "hidden until the list reads the store")
        XCTAssertEqual(controller.overlayState.overlays["older"]?.hidesRow, true, "both reach the split counts")
        XCTAssertEqual(recorder.performed.map(\.1), ["newest-row", "older"])
        XCTAssertTrue(controller.undo())
        await settle(controller)
        XCTAssertNil(controller.overlayState.overlays["newest-row"])
        XCTAssertNil(controller.overlayState.overlays["older"])
        XCTAssertEqual(Set(core.cancelled), ["older", "newest-row"])
    }

    /// A conversation the core refuses comes back whole, and says so once. With the person's route its messages are
    /// one action; without it, the handler stops at the first message that fails, before the row.
    func testDoneThatFailsLeavesTheRowWhereItWas() async {
        for storeFirst in [true, false] {
            let recorder = Recorder()
            recorder.outcome = .failed(message: "No")
            let (controller, _, _) = make(delay: .zero, recorder: recorder, storeFirst: storeFirst)
            controller.conversationSiblings = { _, _ in Task { ["newest": ["older"]] } }
            controller.perform(.archive, messageID: "newest", scope: .threadedList)
            await controller.waitForStartedActions()
            XCTAssertEqual(recorder.performed.map(\.1), storeFirst ? ["older", "newest"] : ["older"])
            XCTAssertNil(controller.overlayState.overlays["newest"])
            XCTAssertNil(controller.overlayState.overlays["older"])
            XCTAssertEqual(recorder.failures, ["No"])
        }
    }

    /// Only Done widens: Star stays one message's.
    func testOnlyDoneWidens() async {
        let recorder = Recorder()
        let (controller, _, _) = make(delay: .zero, recorder: recorder)
        controller.conversationSiblings = { _, _ in Task { ["newest": ["older"]] } }
        controller.perform(.flag, messageID: "newest", scope: .threadedList)
        await controller.waitForStartedActions()
        XCTAssertEqual(recorder.performed.map(\.1), ["newest"])
    }

    /// A multi-selection on a threaded list; a sibling that fails comes back as the row, counted.
    func testBatchDoneTakesTheWholeConversations() async {
        let recorder = Recorder()
        let (controller, _, _) = make(delay: .zero, recorder: recorder)
        controller.conversationSiblings = { _, _ in Task { ["a": ["a-older"]] } }
        let outcome = await controller.performBatch(.archive, messageIDs: ["a", "b"], scope: .threadedList)
        XCTAssertEqual(Set(recorder.performed.map(\.1)), ["a", "a-older", "b"])
        XCTAssertEqual(Set(outcome.succeeded), ["a", "a-older", "b"])
    }

    func testTheShownMailboxReachesTheBackend() async {
        var shown: [String?] = []
        let mailbox = MailboxController(
            destination: .allInboxes, selectedMessageID: nil,
            navigation: MailboxWorkspaceNavigationState(initialContext: .mailbox(destination: .allInboxes))
        )
        let controller = MessageActionController(
            mailbox: mailbox, refreshBus: MailboxRefreshBus(), commitDelay: .zero,
            performInMailbox: { action, id, mailboxPath in
                shown.append(mailboxPath)
                return .succeeded(.init(messageID: MessageID(id), action: action))
            },
            reproject: {}, reportFailure: { _ in }
        )

        _ = await controller.performReturningOutcome(.delete, messageID: "m1", shownIn: "Sent")
        _ = await controller.performReturningOutcome(.archive, messageID: "m2")

        XCTAssertEqual(shown, ["Sent", nil])
    }

    /// A list action in an open account folder acts on that folder's copy of the message.
    func testAnOpenFolderIsTheShownMailboxForListActions() async {
        var shown: [String?] = []
        let mailbox = MailboxController(
            destination: .allInboxes, selectedMessageID: nil,
            navigation: MailboxWorkspaceNavigationState(initialContext: .mailbox(destination: .allInboxes))
        )
        mailbox.openFolder(MailFolderRef(accountID: AccountID("work"), path: "Sent", name: "Sent", role: .sent))
        let controller = MessageActionController(
            mailbox: mailbox, refreshBus: MailboxRefreshBus(), commitDelay: .zero,
            performInMailbox: { action, id, mailboxPath in
                shown.append(mailboxPath)
                return .succeeded(.init(messageID: MessageID(id), action: action))
            },
            reproject: {}, reportFailure: { _ in }
        )
        _ = await controller.performReturningOutcome(.delete, messageID: "m1")
        _ = await controller.performNamed(.archive, messageIDs: ["m2"], shownIn: "INBOX")
        XCTAssertEqual(shown, ["Sent", "INBOX"], "a named message acts on the copy its caller names")
    }

    /// Done in the reader opens the next conversation as part of the action, so Undo reopens
    /// the one marked Done.
    func testUndoAfterAReaderDoneReopensTheConversation() async {
        let recorder = Recorder()
        let sleeper = ControlledSleeper()
        let (controller, mailbox, _) = make(delay: .seconds(4), recorder: recorder, sleeper: sleeper)
        let context = MailboxListContext.mailbox(destination: .allInboxes)
        mailbox.openMessage("m1", from: context)
        controller.perform(.archive, messageID: "m1", navigateAfter: { mailbox.openMessage("m2", from: context) })
        XCTAssertEqual(mailbox.mailboxNavigation.route, .reader(messageID: "m2", returnContext: context))
        XCTAssertTrue(controller.undo())
        await settle(controller)
        XCTAssertEqual(mailbox.mailboxNavigation.route, .reader(messageID: "m1", returnContext: context))
        XCTAssertEqual(mailbox.selectedMessageID, "m1")
        XCTAssertEqual(recorder.performed.map(\.1), ["m1"], "the change was in the core: Undo took it back there")
    }

    /// E in the list moves the focus to the next row as part of the action, so Undo puts it
    /// back on the undone row.
    func testUndoRestoresTheFocusMovedOnByTheAction() async {
        let recorder = Recorder()
        let sleeper = ControlledSleeper()
        let (controller, mailbox, _) = make(delay: .seconds(4), recorder: recorder, sleeper: sleeper)
        mailbox.selectedMessageID = "m1"
        controller.perform(.archive, messageID: "m1", navigateAfter: { mailbox.selectedMessageID = "m2" })
        XCTAssertEqual(mailbox.selectedMessageID, "m2")
        XCTAssertTrue(controller.undo())
        await settle(controller)
        XCTAssertEqual(mailbox.selectedMessageID, "m1")
        await sleeper.release()
    }

    /// The Mac's grace period is the Undo toast's lifetime, so Undo works while the toast shows.
    func testMacDelayMatchesToastLifetime() {
        XCTAssertEqual(
            MessageActionController.macCommitDelay(voiceOverRunning: false),
            ToastTiming.dismissDelay(hasUndo: true, voiceOverRunning: false)
        )
        XCTAssertEqual(MessageActionController.macCommitDelay(voiceOverRunning: false), .seconds(8))
        XCTAssertEqual(MessageActionController.macCommitDelay(voiceOverRunning: true), .seconds(30))
    }

    /// Every Mac root factory builds its session with the Mac delay, not `.zero`.
    func testMacRootFactoriesUseTheMacDelay() throws {
        let root = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent()
            .deletingLastPathComponent().deletingLastPathComponent()
        for path in ["Sources/PlainpostUI/PlainpostAppRuntime.swift", "Sources/PlainpostUI/PlainpostRootView.swift"] {
            let source = try String(contentsOf: root.appendingPathComponent(path), encoding: .utf8)
            XCTAssertFalse(source.contains("commitDelay: .zero"), path)
            XCTAssertTrue(source.contains("MessageActionController.rootCommitDelay"), path)
        }
    }

    /// The source reader's and an answer card's action (`performNamed`): no undo window and no toast, an unrelated
    /// selection stays, and the caller shows a failure.
    func testANamedActionNeverWaitsKeepsTheSelectionAndLeavesFailuresToItsCaller() async {
        let recorder = Recorder()
        let core = FakeMailIntentCore()
        let (controller, mailbox, bus) = make(delay: .seconds(4), recorder: recorder, core: core)
        mailbox.selectedMessageID = "open"
        let outcomes = await controller.performNamed(.archive, messageIDs: ["m1"])
        guard case .succeeded? = outcomes["m1"] else { return XCTFail("\(outcomes)") }
        XCTAssertEqual(recorder.performed.count, 1)
        XCTAssertEqual(core.performs.count, 1)
        XCTAssertNil(core.performs.first?.undoWindowMs, "no window: it leaves at once")
        XCTAssertNil(core.performs.first?.undoTitle)
        XCTAssertNil(controller.ledger.toast)
        XCTAssertEqual(mailbox.selectedMessageID, "open")
        XCTAssertEqual(bus.revision, 1, "the lists read the mail again once")

        recorder.outcome = .failed(message: "IMAP refused")
        let refused = await controller.performNamed(.archive, messageIDs: ["m2"])
        XCTAssertEqual(refused["m2"], .failed(message: "IMAP refused", kind: .listOutOfDate))
        XCTAssertEqual(recorder.failures, [], "the caller reports its failures itself")
    }

    func testFailureRollsBackAndReports() async {
        let recorder = Recorder()
        recorder.outcome = .failed(message: "IMAP refused")
        let (controller, _, _) = make(delay: .zero, recorder: recorder)
        let ok = await controller.performReturningOutcome(.archive, messageID: "m1")
        XCTAssertFalse(ok)
        XCTAssertNil(controller.overlayState.overlays["m1"])
        XCTAssertEqual(recorder.failures, ["IMAP refused"])
    }

    /// On the handler's path the reload follows the failure's kind, never its text: a list out of date (or a change
    /// that may have gone through) reloads; the same words without the kind don't. A target the core refused
    /// (`PerformAction` names its failure in words only) reloads: the store has the truth.
    func testAFailureKindThatNeedsTheListReloadsIt() async {
        for (kind, reloads) in [(MailActionFailureKind.listOutOfDate, true), (.mayHaveGoneThrough, true), (.offline, false)] {
            let recorder = Recorder()
            recorder.outcome = .failed(message: "words", kind: kind)
            let (controller, _, bus) = make(delay: .zero, recorder: recorder, storeFirst: false)
            let ok = await controller.performReturningOutcome(.archive, messageID: "m1")
            XCTAssertFalse(ok)
            XCTAssertEqual(bus.revision, reloads ? 1 : 0, "\(kind)")
        }
        let recorder = Recorder()
        recorder.outcome = .failed(message: MailActionFailureKind.listOutOfDate.message)
        let (controller, _, bus) = make(delay: .zero, recorder: recorder, storeFirst: false)
        _ = await controller.performReturningOutcome(.archive, messageID: "m1")
        XCTAssertEqual(bus.revision, 0, "the text alone decides nothing")

        let person = Recorder()
        person.outcome = .failed(message: "refused", kind: .offline)
        let (personal, _, personalBus) = make(delay: .zero, recorder: person)
        _ = await personal.performReturningOutcome(.archive, messageID: "m1")
        XCTAssertEqual(personalBus.revision, 1, "the core's refusal of a target reloads the list")
        XCTAssertEqual(person.failures, ["refused"])
    }

    func testAnAwaitedBatchActionReturnsWhatTheBackendReported() async {
        let recorder = Recorder()
        recorder.outcome = .succeeded(.init(messageID: MessageID("m1"), action: .archive, mailboxPath: "[Gmail]/All Mail"))
        let (controller, _, _) = make(delay: .zero, recorder: recorder)
        let archived = await controller.performNamed(.archive, messageIDs: ["m1"])["m1"]
        guard case .succeeded(let result)? = archived else { return XCTFail("\(String(describing: archived))") }
        XCTAssertEqual(result.mailboxPath, "[Gmail]/All Mail")
        XCTAssertEqual(result.intent?.undoEntryID, nil, "a named action has no toast: no entry")
    }

    func testDidCommitReportsOnlySuccessfulCommits() async {
        let recorder = Recorder()
        let (controller, _, _) = make(delay: .zero, recorder: recorder)
        var committed: [String] = []
        controller.didCommit = { id, action in committed.append("\(action):\(id)") }

        _ = await controller.performReturningOutcome(.archive, messageID: "m1")
        _ = await controller.performReturningOutcome(.markRead, messageID: "m2")
        recorder.outcome = .failed(message: "IMAP refused")
        _ = await controller.performReturningOutcome(.delete, messageID: "m3")

        XCTAssertEqual(committed, ["archive:m1", "markRead:m2"], "a rollback never reports a commit")
        XCTAssertNil(controller.overlayState.overlays["m3"], "the rolled-back row comes back")
    }

    func testUndoAfterTheUserNavigatedKeepsTheirPlace() async {
        let recorder = Recorder()
        let sleeper = ControlledSleeper()
        let (controller, mailbox, _) = make(delay: .seconds(4), recorder: recorder, sleeper: sleeper)
        let list = MailboxListContext.mailbox(destination: .allInboxes)
        mailbox.openMessage("m1", from: list)
        controller.perform(.archive, messageID: "m1")
        mailbox.openMessage("m2", from: list)
        controller.undo()
        await settle(controller)
        XCTAssertNil(controller.overlayState.overlays["m1"], "the row comes back")
        XCTAssertEqual(mailbox.selectedMessageID, "m2", "Undo doesn't pull the user back to m1")
    }

    /// A committed action keeps its overlay until the list has read the mail again: the list's
    /// rows are from before the action, so dropping the overlay sooner shows the row again
    /// (a deleted conversation flashes back) until the reload lands.
    func testACommittedActionKeepsItsOverlayUntilTheListReadsTheMailAgain() async {
        let recorder = Recorder()
        let (controller, _, bus) = make(delay: .zero, recorder: recorder)
        var listRefreshed: [@MainActor () -> Void] = []
        controller.afterListRefresh = { listRefreshed.append($0) }

        _ = await controller.performReturningOutcome(.delete, messageID: "m1")

        XCTAssertEqual(bus.revision, 0, "the core's change signal has the list read the mail again (#47)")
        XCTAssertEqual(controller.overlayState.overlays["m1"]?.hidesRow, true, "the row stays hidden meanwhile")
        listRefreshed.forEach { $0() }
        XCTAssertNil(controller.overlayState.overlays["m1"])
    }

    /// A named action's overlays wait for the list's reload too.
    func testANamedActionKeepsItsOverlaysUntilTheListReadsTheMailAgain() async {
        let recorder = Recorder()
        let (controller, _, _) = make(delay: .zero, recorder: recorder)
        var listRefreshed: [@MainActor () -> Void] = []
        controller.afterListRefresh = { listRefreshed.append($0) }

        _ = await controller.performNamed(.archive, messageIDs: ["m1"])

        XCTAssertEqual(controller.overlayState.overlays["m1"]?.hidesRow, true)
        listRefreshed.forEach { $0() }
        XCTAssertNil(controller.overlayState.overlays["m1"])
    }

    // MARK: Store first (client-runtime A5)

    /// A removal from a mailbox reaches the core at once, journaled with its undo window and its entry's title; its
    /// toast shows for the window. Nothing waits in memory.
    func testARemovalReachesTheCoreAtOnceWithItsWindowAndTitle() async throws {
        let recorder = Recorder()
        let core = FakeMailIntentCore()
        let (controller, _, bus) = make(delay: .seconds(4), recorder: recorder, core: core)
        controller.perform(.archive, messageID: "m1")
        XCTAssertEqual(controller.overlayState.overlays["m1"]?.hidesRow, true, "the row leaves at once")
        XCTAssertEqual(controller.ledger.toast?.model.title, "Done")
        XCTAssertEqual(controller.ledger.toast?.model.lifetime, .seconds(4))
        await controller.waitForStartedActions()
        let intent = try XCTUnwrap(recorder.intents.first ?? nil)
        XCTAssertEqual(intent.undoWindow, .seconds(4))
        XCTAssertEqual(intent.undoWindowMs, 4_000)
        XCTAssertEqual(intent.undoTitle, "Done")
        XCTAssertEqual(intent.operationID, intent.operationID.lowercased(), "a canonical lowercase UUID")
        XCTAssertNotNil(UUID(uuidString: intent.operationID))
        XCTAssertEqual(core.changes.map(\.messageID), ["m1"])
        XCTAssertEqual(bus.revision, 0, "the core's change signal refreshes the lists, not a bump of its own (#47)")
        XCTAssertFalse(controller.hasUnsettledActions)
    }

    /// A store-first change waits for the core's change signal to refresh the lists, which each update the whole
    /// Mac window (#47); with no refresh by `signalFallback`, it bumps them once itself.
    func testAStoreFirstChangeRefreshesOnTheSignalOrBumpsOnceWithout() async throws {
        let (controller, mailbox, bus) = make(delay: .seconds(4), recorder: Recorder())
        controller.signalFallback = .milliseconds(30)
        controller.perform(.archive, messageID: "m1")
        await controller.waitForStartedActions()
        bus.bump()  // the change signal's refresh
        try await Task.sleep(for: .milliseconds(150))
        XCTAssertEqual(bus.revision, 1, "the signal's refresh only")

        mailbox.selectedMessageID = nil
        controller.perform(.archive, messageID: "m2")
        await controller.waitForStartedActions()
        try await Task.sleep(for: .milliseconds(150))
        XCTAssertEqual(bus.revision, 2, "no signal: one bump of its own")
    }

    /// The list's rows lose an archived one in the action's own update, and on the Mac the focus moves to the first
    /// row then too, rather than in the updates after the list reports its rows again (#47).
    func testARemovalTakesItsRowOffTheListAndFocusesInTheSameUpdate() async {
        let (controller, mailbox, _) = make(delay: .seconds(4), recorder: Recorder())
        let items = ["m1", "m2", "m3"].map { MailboxScrollItem(id: MailboxScrollID.message($0), sectionID: .mailbox) }
        mailbox.reportListRows(items, isLoading: false)
        mailbox.selectedMessageID = "m1"
        controller.perform(.archive, messageID: "m1")
        XCTAssertEqual(mailbox.currentMailboxScrollItems.map(\.id), [MailboxScrollID.message("m2"), MailboxScrollID.message("m3")])
        #if os(macOS)
        XCTAssertEqual(mailbox.selectedMessageID, "m2", "the Mac keeps a focused row")
        #else
        XCTAssertNil(mailbox.selectedMessageID)
        #endif
        var publishes = 0
        let watch = mailbox.objectWillChange.sink { publishes += 1 }
        mailbox.reportListRows(Array(items.dropFirst()), isLoading: false)
        watch.cancel()
        XCTAssertEqual(publishes, 0, "the list's report of the same rows publishes nothing")
        await controller.waitForStartedActions()
    }

    /// Undo inside the window cancels the change in the core: the reader comes back to the message, its row comes
    /// back, and Mark as Spam leaves the message where it was.
    func testUndoInsideTheWindowCancelsAndBringsTheRowAndReaderBack() async throws {
        let recorder = Recorder()
        let core = FakeMailIntentCore()
        let (controller, mailbox, _) = make(delay: .seconds(4), recorder: recorder, core: core)
        mailbox.openMessage("m1", from: .mailbox(destination: .allInboxes))
        controller.perform(.markAsJunk(junkPath: "Junk"), messageID: "m1")
        XCTAssertNil(mailbox.selectedMessageID)
        XCTAssertTrue(controller.undo())
        XCTAssertNil(controller.ledger.toast, "the toast goes at once")
        await settle(controller)
        XCTAssertEqual(core.cancelled, ["m1"])
        XCTAssertEqual(core.undoRequests, ["entry-1"], "by its entry")
        XCTAssertNil(controller.overlayState.overlays["m1"])
        XCTAssertEqual(mailbox.selectedMessageID, "m1", "the reader comes back to the message")
        XCTAssertFalse(controller.ledger.canUndo, "undone")
    }

    /// Undo puts the row back at once, as it showed and where, before the list reads the store again; the store's own
    /// row takes over once the list has it.
    func testUndoPutsTheRowBackAtOnceUntilTheListReadsTheStore() async throws {
        let recorder = Recorder()
        let core = FakeMailIntentCore()
        let (controller, _, _) = make(delay: .seconds(4), recorder: recorder, core: core)
        let row = MessageRowModel.preview(id: "m1")
        controller.shownRow = { $0 == "m1" ? RevealedMailboxRow(row: row, index: 1) : nil }
        var listRefreshed: [@MainActor () -> Void] = []
        controller.afterListRefresh = { listRefreshed.append($0) }
        controller.perform(.archive, messageID: "m1")
        await controller.waitForStartedActions()
        listRefreshed.forEach { $0() }
        listRefreshed = []
        XCTAssertTrue(controller.overlayState.revealed.isEmpty)
        XCTAssertTrue(controller.undo())
        await settle(controller)
        XCTAssertEqual(controller.overlayState.revealed["m1"], RevealedMailboxRow(row: row, index: 1))
        let base = InboxViewModel.preview(rows: [.preview(id: "a"), .preview(id: "b")])
        XCTAssertEqual(OptimisticMailboxProjection.project(base, overlays: [:], revealed: controller.overlayState.revealed)
            .classicRows.map(\.id), ["a", "m1", "b"])
        listRefreshed.forEach { $0() }
        XCTAssertTrue(controller.overlayState.revealed.isEmpty, "the list read the store, which has it")
        let listed = InboxViewModel.preview(rows: [.preview(id: "a"), .preview(id: "m1"), .preview(id: "b")])
        XCTAssertEqual(OptimisticMailboxProjection.project(listed, overlays: [:], revealed: ["m1": RevealedMailboxRow(row: row, index: 0)])
            .classicRows.map(\.id), ["a", "m1", "b"], "a listed row is never shown twice")
    }

    /// After the window the change has left: Undo (⌘Z, the toast long gone) inverts it in the core.
    func testUndoAfterTheWindowInvertsTheChange() async throws {
        let recorder = Recorder()
        let core = FakeMailIntentCore()
        let (controller, _, _) = make(delay: .seconds(4), recorder: recorder, core: core)
        controller.perform(.delete, messageID: "m1")
        await controller.waitForStartedActions()
        controller.ledger.dismissToast()
        core.windowsOpen = false
        XCTAssertTrue(controller.ledger.undoNewest(), "the entry stays open ten minutes")
        await settle(controller)
        XCTAssertEqual(core.inverted, ["m1"])
        XCTAssertEqual(core.cancelled, [])
    }

    /// A refused Undo (the entry expired) brings nothing back and says so.
    func testARefusedUndoSaysItCanNoLongerBeUndone() async throws {
        let recorder = Recorder()
        let core = FakeMailIntentCore()
        core.undoRefusal = MailCoreRefusal(code: .undoExpired, message: "expired")
        let (controller, _, _) = make(delay: .seconds(4), recorder: recorder, core: core)
        controller.perform(.archive, messageID: "m1")
        await controller.waitForStartedActions()
        XCTAssertTrue(controller.undo())
        await settle(controller)
        XCTAssertEqual(recorder.failures, [UndoLedger.expiredMessage])
        XCTAssertFalse(controller.ledger.canUndo)
    }

    /// No window (iPad, Ask Mail, a star): store first all the same, leaving at once, with no toast and no entry.
    func testWithoutAWindowAChangeLeavesAtOnceWithNoToast() async {
        let recorder = Recorder()
        let core = FakeMailIntentCore()
        let (controller, _, _) = make(delay: .zero, recorder: recorder, core: core)
        controller.perform(.archive, messageID: "m1")
        controller.perform(.flag, messageID: "m2")
        await controller.waitForStartedActions()
        XCTAssertNil(controller.ledger.toast)
        XCTAssertTrue(controller.ledger.entries.isEmpty)
        XCTAssertEqual(recorder.intents.map { $0?.undoWindow }, [.zero, .zero])
        XCTAssertEqual(recorder.intents.map { $0?.undoTitle ?? "none" }, ["none", "none"])
        // A star from a mailbox has no window either: it changes the row in place.
        let (windowed, _, _) = make(delay: .seconds(4), recorder: recorder, core: core)
        windowed.perform(.flag, messageID: "m3")
        await windowed.waitForStartedActions()
        XCTAssertNil(windowed.ledger.toast)
        XCTAssertEqual(recorder.intents.last??.undoWindow, .zero)
    }

    /// A failed removal comes back and leaves no entry on the stack.
    func testAFailedRemovalLeavesNoEntry() async {
        let recorder = Recorder()
        recorder.outcome = .failed(message: "No Trash folder")
        let (controller, mailbox, _) = make(delay: .seconds(4), recorder: recorder)
        mailbox.openMessage("m1", from: .mailbox(destination: .allInboxes))
        controller.perform(.delete, messageID: "m1")
        await controller.waitForStartedActions()
        XCTAssertNil(controller.overlayState.overlays["m1"])
        XCTAssertNil(controller.ledger.toast)
        XCTAssertTrue(controller.ledger.entries.isEmpty)
        XCTAssertEqual(recorder.failures, ["No Trash folder"])
        XCTAssertEqual(mailbox.selectedMessageID, "m1")
    }

    /// Send & Done shows at once with no toast while the send is out; once sent, it reaches the core and shows its
    /// toast; taken back (the send failed), it never reaches the core and the reader returns.
    func testAHeldDoneGoesToTheCoreOnlyOnceTheSendWentOut() async {
        for sent in [true, false] {
            let recorder = Recorder()
            let gate = SendGate()
            let (controller, mailbox, _) = make(delay: .seconds(4), recorder: recorder)
            mailbox.openMessage("m1", from: .mailbox(destination: .allInboxes))
            controller.perform(.archive, messageID: "m1", heldUntil: { await gate.wait() })
            XCTAssertEqual(controller.overlayState.overlays["m1"]?.hidesRow, true)
            XCTAssertNil(controller.ledger.toast, "no Undo while the send is out")
            for _ in 0..<20 { await Task.yield() }
            XCTAssertTrue(recorder.performed.isEmpty)
            gate.open(sent)
            await controller.waitForStartedActions()
            if sent {
                XCTAssertEqual(recorder.performed.map(\.1), ["m1"])
                XCTAssertEqual(controller.ledger.toast?.model.title, "Done")
            } else {
                XCTAssertTrue(recorder.performed.isEmpty)
                XCTAssertNil(controller.overlayState.overlays["m1"])
                XCTAssertEqual(mailbox.selectedMessageID, "m1")
                XCTAssertNil(controller.ledger.toast)
            }
        }
    }

    /// Send & Done made by the core (both apps): shown at once with no toast; once the core made it, the Done's toast
    /// shows and its Undo is the core's undo entry. The shell itself sends nothing to the backend.
    func testACoreMadeDoneCommitsWithTheCoresUndoEntry() async {
        let recorder = Recorder()
        let core = FakeMailIntentCore()
        let end = CoreEndGate()
        let (controller, mailbox, bus) = make(delay: .seconds(4), recorder: recorder, core: core)
        mailbox.openMessage("m1", from: .mailbox(destination: .allInboxes))
        controller.perform(.archive, messageID: "m1", madeByCore: { await end.wait() })
        XCTAssertEqual(controller.overlayState.overlays["m1"]?.hidesRow, true, "shown Done at once")
        XCTAssertNil(controller.ledger.toast, "no Undo while the core hasn't made it")
        end.open(.made(undoEntryID: "core-done-1"))
        await settle(controller)
        XCTAssertTrue(recorder.performed.isEmpty, "the core made it; the shell sent nothing")
        let toast = try? XCTUnwrap(controller.ledger.toast)
        XCTAssertEqual(toast?.model.title, "Done")
        XCTAssertGreaterThan(bus.revision, 0, "the lists read the core's change")
        guard let toast else { return }
        _ = await controller.ledger.undoAndWait(toast.id)
        XCTAssertEqual(core.undoRequests, ["core-done-1"], "its Undo is the core's entry")
    }

    /// The core didn't make it (the send was undone or failed): the row and the reader come back, with no toast.
    func testACoreDoneNotMadeIsTakenBack() async {
        let recorder = Recorder()
        let end = CoreEndGate()
        let (controller, mailbox, _) = make(delay: .seconds(4), recorder: recorder)
        mailbox.openMessage("m1", from: .mailbox(destination: .allInboxes))
        controller.perform(.archive, messageID: "m1", madeByCore: { await end.wait() })
        end.open(.notMade)
        await settle(controller)
        XCTAssertNil(controller.overlayState.overlays["m1"])
        XCTAssertEqual(mailbox.selectedMessageID, "m1")
        XCTAssertNil(controller.ledger.toast)
        XCTAssertTrue(controller.ledger.entries.isEmpty)
        XCTAssertTrue(recorder.performed.isEmpty)
    }

    /// Made by the core after all, but the person acted on the message meanwhile: that action stands, no Done toast
    /// shows, and the lists read the core's change.
    func testACoreDoneMadeAfterATakeOverOnlyRefreshes() async {
        let recorder = Recorder()
        let end = CoreEndGate()
        let (controller, _, bus) = make(delay: .seconds(4), recorder: recorder)
        controller.perform(.archive, messageID: "m1", madeByCore: { await end.wait() })
        controller.perform(.flag, messageID: "m1") // a newer action on the message
        for _ in 0..<20 { await Task.yield() }
        let before = bus.revision
        end.open(.made(undoEntryID: "core-done-1"))
        await settle(controller)
        XCTAssertNotEqual(controller.ledger.toast?.model.title, "Done")
        XCTAssertGreaterThan(bus.revision, before, "the lists read the core's Done")
    }

    /// The shared Send & Done (the Mac window's and the iPhone session's): the core's when it makes it, its reach the
    /// shown scope's; else the controller archives once the send went.
    func testPerformSendAndDoneTakesTheCoresPathAndSetsTheReach() async {
        let recorder = Recorder()
        let (controller, _, _) = make(delay: .seconds(4), recorder: recorder)
        let inCore = SendAndDoneGate()
        inCore.coreEnd = { .made(undoEntryID: "core-done-1") }
        controller.performSendAndDone(messageID: "m1", gate: inCore, scope: .message)
        XCTAssertEqual(inCore.reach, .message)
        inCore.resolve(sent: true)
        await settle(controller)
        XCTAssertTrue(recorder.performed.isEmpty, "the core makes it")
        XCTAssertEqual(controller.ledger.toast?.model.title, "Done")

        let held = SendAndDoneGate()
        controller.performSendAndDone(messageID: "m2", gate: held, scope: .reader)
        XCTAssertEqual(held.reach, .conversation(requireMember: false))
        held.resolve(sent: true)
        await settle(controller)
        XCTAssertEqual(recorder.performed.map(\.1), ["m2"], "without the core's Send & Done the shell archives")
        XCTAssertEqual(SendAndDoneReach.of(scope: .threadedList), .conversation(requireMember: true))
    }

    /// The Mac's window lengthens while VoiceOver runs, read as each action starts.
    func testVoiceOverLengthensTheNextActionsWindow() async {
        var voiceOver = false
        let recorder = Recorder()
        let (controller, _, _) = make(delay: .macUndoToast(voiceOverRunning: { voiceOver }), recorder: recorder)
        controller.perform(.archive, messageID: "m1")
        XCTAssertEqual(controller.ledger.toast?.model.lifetime, ToastTiming.standard)
        voiceOver = true
        controller.perform(.archive, messageID: "m2")
        XCTAssertEqual(controller.ledger.toast?.model.lifetime, ToastTiming.voiceOverWithUndo)
        await controller.waitForStartedActions()
        // The two actions run at once, so they reach the core in either order: each message keeps its own window.
        let windows = Dictionary(uniqueKeysWithValues: zip(recorder.performed.map(\.1), recorder.intents.map { $0?.undoWindow }))
        XCTAssertEqual(windows, ["m1": ToastTiming.standard, "m2": ToastTiming.voiceOverWithUndo])
    }

    /// Mute's Done says Muted, and its Undo runs the hook (the rule goes) as the change comes back.
    func testMuteDoneSaysMutedAndItsUndoRunsTheHook() async {
        let recorder = Recorder()
        let core = FakeMailIntentCore()
        let (controller, _, _) = make(delay: .seconds(4), recorder: recorder, core: core)
        var unmuted = 0
        controller.perform(.archive, messageID: "m1", isMute: true, onUndo: { unmuted += 1 })
        XCTAssertEqual(controller.ledger.toast?.model.title, "Muted")
        XCTAssertEqual(controller.ledger.toast.map { _ in recorder.intents.isEmpty }, true, "not sent yet")
        XCTAssertTrue(controller.undo())
        await settle(controller)
        XCTAssertEqual(unmuted, 1)
        XCTAssertEqual(core.cancelled, ["m1"])
    }

    /// A move's toast names the folder as the user knows it.
    func testAMovesToastNamesItsFolder() {
        let recorder = Recorder()
        let (controller, _, _) = make(delay: .seconds(4), recorder: recorder)
        controller.folderName = { _, path in path == "INBOX.Projects" ? "Projects" : nil }
        controller.perform(.move(to: "INBOX.Projects"), messageID: "m1")
        XCTAssertEqual(controller.ledger.toast?.model.title, "Moved to Projects")
    }

    /// The deadline's one wake: records what it was asked to wait, then waits until cancelled (it never comes due by
    /// itself, so a test sees exactly the wakes the model asked for).
    private final class Wakes: @unchecked Sendable {
        private let lock = NSLock()
        private var asked: [Duration] = []
        var count: Int { lock.withLock { asked.count } }
        var last: Duration? { lock.withLock { asked.last } }
        var sleep: @Sendable (Duration) async -> Void {
            { [self] duration in
                lock.withLock { asked.append(duration) }
                try? await Task.sleep(for: .seconds(3_600))
            }
        }
    }

    private final class Clock {
        var now: Date
        init(_ now: Date) { self.now = now }
    }

    /// A change waiting past its window: "Waiting to sync" once it has waited 10 s past it (the deadline's one read).
    private func waitingChange(
        _ controller: MessageActionController, _ core: FakeMailIntentCore, clock: Clock, wakes: Wakes
    ) async throws -> String {
        core.now = clock.now
        let asked = wakes.count
        controller.perform(.archive, messageID: "m\(core.changes.count + 1)")
        await controller.waitForStartedActions()
        let operationID = try XCTUnwrap(core.changes.last?.operationID)
        for _ in 0..<100 where wakes.count == asked { await Task.yield() }
        XCTAssertEqual(wakes.count, asked + 1)
        XCTAssertEqual(wakes.last, .milliseconds(Int((4 + QueuedMailChanges.quietDelay) * 1_000)), "one wake, at the deadline")
        clock.now = clock.now.addingTimeInterval(4 + QueuedMailChanges.quietDelay)
        core.intentStates[operationID] = .pending
        controller.queued.recheck()
        XCTAssertEqual(controller.queued.status, "Waiting to sync")
        return operationID
    }

    private func ended(_ operationID: String, _ state: CoreAPIV1.MailIntentState, _ outcome: CoreAPIV1.MailIntentDispatchOutcome,
                       failure: String? = nil) -> CoreChangeSignal.Event {
        .mailIntentEnded(.init(accountID: "acct", operationID: operationID, state: state.rawValue, outcome: outcome.rawValue, failure: failure))
    }

    /// #48: the core's `MailIntentEnded` clears "Waiting to sync", not a timer: no journal read follows it, and while
    /// the status shows nothing wakes again. The hint arrives as both apps hear it (`CoreChangeSignal.appCenter`: the
    /// iPhone engine's in process, the Mac service's forwarded; here a private center).
    func testTheCoresEndClearsWaitingToSyncWithNoTimerAndNoRead() async throws {
        let recorder = Recorder()
        let core = FakeMailIntentCore()
        let (controller, _, _) = make(delay: .seconds(4), recorder: recorder, core: core)
        let center = NotificationCenter()
        let operations = PassthroughSubject<Void, Never>()
        controller.queued.follow(coreChanges: center, operations: operations)
        let clock = Clock(core.now)
        controller.queued.now = { clock.now }
        let wakes = Wakes()
        controller.queued.sleep = wakes.sleep
        let operationID = try await waitingChange(controller, core, clock: clock, wakes: wakes)
        let reads = core.intentReads
        XCTAssertEqual(wakes.count, 1, "no re-read on a timer while it waits")

        // Another change's end, and an unsettled state, leave it waiting.
        CoreChangeSignal.post(ended("other", .confirmed, .confirmed), to: center)
        CoreChangeSignal.post(ended(operationID, .admitted, .waitingForNode), to: center)
        await Task.yield()
        XCTAssertEqual(controller.queued.status, "Waiting to sync")

        CoreChangeSignal.post(ended(operationID, .confirmed, .confirmed), to: center)
        for _ in 0..<20 where controller.queued.status != nil { await Task.yield() }
        XCTAssertNil(controller.queued.status)
        XCTAssertEqual(core.intentReads, reads, "the event carries the end: no read")
        XCTAssertEqual(wakes.count, 1)
        XCTAssertTrue(recorder.failures.isEmpty)
    }

    /// A change the core gave up on says so once, with the core's notice; a withdrawn or cancelled one goes quietly.
    func testAFailedEndSaysSoAndAWithdrawnOneGoesQuietly() async throws {
        let recorder = Recorder()
        let core = FakeMailIntentCore()
        let (controller, _, _) = make(delay: .seconds(4), recorder: recorder, core: core)
        let clock = Clock(core.now)
        controller.queued.now = { clock.now }
        let wakes = Wakes()
        controller.queued.sleep = wakes.sleep
        let first = try await waitingChange(controller, core, clock: clock, wakes: wakes)
        let notice = "Couldn’t move to Projects: the folder no longer exists."
        controller.queued.ended(.init(accountID: "acct", operationID: first, state: "failed", outcome: "failed", failure: notice))
        XCTAssertEqual(recorder.failures, [notice])
        XCTAssertNil(controller.queued.status)
        controller.queued.ended(.init(accountID: "acct", operationID: first, state: "failed", outcome: "failed", failure: notice))
        XCTAssertEqual(recorder.failures, [notice], "reported once")

        let second = try await waitingChange(controller, core, clock: clock, wakes: wakes)
        controller.queued.ended(.init(accountID: "acct", operationID: second, state: "failed", outcome: "withdrawn"))
        XCTAssertNil(controller.queued.status)
        let third = try await waitingChange(controller, core, clock: clock, wakes: wakes)
        controller.queued.ended(.init(accountID: "acct", operationID: third, state: "failed", outcome: "failed"))
        XCTAssertEqual(recorder.failures, [notice, QueuedMailChanges.failedMessage])
    }

    /// A Sync Node settling a change it admitted isn't a pass's end (no `MailIntentEnded`): the journal write
    /// (`.operations`) reads the rows again, and only then.
    func testAJournalWriteReadsTheRowsAgainForANodesSettle() async throws {
        let recorder = Recorder()
        let core = FakeMailIntentCore()
        let (controller, _, _) = make(delay: .seconds(4), recorder: recorder, core: core)
        let operations = PassthroughSubject<Void, Never>()
        controller.queued.follow(coreChanges: nil, operations: operations)
        let clock = Clock(core.now)
        controller.queued.now = { clock.now }
        let wakes = Wakes()
        controller.queued.sleep = wakes.sleep
        let operationID = try await waitingChange(controller, core, clock: clock, wakes: wakes)
        core.intentStates[operationID] = .admitted
        operations.send()
        XCTAssertEqual(controller.queued.status, "Waiting to sync")
        core.intentStates[operationID] = .confirmed
        operations.send()
        XCTAssertNil(controller.queued.status)
        let reads = core.intentReads
        operations.send()
        XCTAssertEqual(core.intentReads, reads, "nothing followed, nothing read")
        XCTAssertEqual(wakes.count, 1)

        // A failed row says so.
        let second = try await waitingChange(controller, core, clock: clock, wakes: wakes)
        core.intentStates[second] = .failed
        operations.send()
        XCTAssertEqual(recorder.failures, [QueuedMailChanges.failedMessage])
        XCTAssertNil(controller.queued.status)
    }

    /// A change that ended before its deadline never shows the status: the deadline's read finds it settled.
    func testAChangeSettledBeforeItsDeadlineNeverShows() async throws {
        let recorder = Recorder()
        let core = FakeMailIntentCore()
        let (controller, _, _) = make(delay: .seconds(4), recorder: recorder, core: core)
        let clock = Clock(core.now)
        controller.queued.now = { clock.now }
        let wakes = Wakes()
        controller.queued.sleep = wakes.sleep
        controller.perform(.archive, messageID: "m1")
        await controller.waitForStartedActions()
        let operationID = try XCTUnwrap(core.changes.first?.operationID)
        for _ in 0..<100 where wakes.count == 0 { await Task.yield() }
        clock.now = clock.now.addingTimeInterval(4 + QueuedMailChanges.quietDelay)
        core.intentStates[operationID] = .confirmed
        controller.queued.recheck()
        XCTAssertNil(controller.queued.status)
        XCTAssertEqual(wakes.count, 1)
    }

    func testMarkAllReadIsOneBatchWithOneRefresh() async {
        let recorder = Recorder()
        let sleeper = ControlledSleeper()
        let (controller, _, bus) = make(delay: .seconds(4), recorder: recorder, sleeper: sleeper)
        let marked = await controller.markAllRead(["a", "b", "c"])
        await sleeper.release()
        XCTAssertEqual(marked, 3)
        XCTAssertEqual(recorder.performed.map(\.0), [.markRead, .markRead, .markRead])
        XCTAssertEqual(bus.revision, 1, "one refresh for the whole batch")
        XCTAssertNil(controller.ledger.toast, "mark read has no Undo")
        XCTAssertTrue(recorder.intents.allSatisfy { $0?.undoWindow == .zero && $0?.undoTitle == nil },
                      "one PerformAction with no window and no entry")
    }
}

/// A Send & Done's send, answered when the test says.
@MainActor
final class SendGate {
    private var continuation: CheckedContinuation<Bool, Never>?
    private var answer: Bool?

    func wait() async -> Bool {
        if let answer { return answer }
        return await withCheckedContinuation { continuation = $0 }
    }

    func open(_ sent: Bool) {
        answer = sent
        continuation?.resume(returning: sent)
        continuation = nil
    }
}

/// Holds every sleep until `release()`; lets tests act inside the grace window. Deterministic:
/// a sleep that starts after `release()` returns at once, and `release()` returns only once
/// every action the controller started has settled.
@MainActor
final class ControlledSleeper {
    private var continuations: [UUID: CheckedContinuation<Void, Error>] = [:]
    private var isReleased = false
    /// Every duration a sleep was asked for.
    private(set) var requested: [Duration] = []
    /// The controller whose started actions `release()` waits for; `make` connects it.
    weak var controller: MessageActionController?
    /// Main-actor bound, so a sleep registers in the same queue the controller's tasks run on.
    /// Like `Task.sleep`, a cancelled wait ends at once (a toast going cancels its grace).
    var sleep: @Sendable (Duration) async throws -> Void {
        { @MainActor [self] duration in try await self.wait(duration) }
    }

    private func wait(_ duration: Duration) async throws {
        requested.append(duration)
        guard !isReleased else { return }
        let id = UUID()
        try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, Error>) in
                if Task.isCancelled {
                    continuation.resume(throwing: CancellationError())
                } else {
                    continuations[id] = continuation
                }
            }
        } onCancel: {
            Task { @MainActor in self.cancel(id) }
        }
    }

    private func cancel(_ id: UUID) {
        continuations.removeValue(forKey: id)?.resume(throwing: CancellationError())
    }

    func release() async {
        isReleased = true
        let pending = continuations; continuations = [:]
        pending.values.forEach { $0.resume() }
        await controller?.waitForStartedActions()
    }
}

/// The status line's clock and its waits.
@MainActor
final class StatusHoldRecorder {
    var now = ContinuousClock.now
    var waited: [Duration] = []

    func wait(_ duration: Duration, gate: BackendGate) async {
        waited.append(duration)
        await gate.wait()
    }
}

/// A backend call that waits until the test opens it.
@MainActor
final class BackendGate {
    private var continuation: CheckedContinuation<Void, Never>?
    private var isOpen = false
    var isWaiting: Bool { continuation != nil }

    func wait() async {
        guard !isOpen else { return }
        await withCheckedContinuation { continuation = $0 }
    }

    func open() {
        isOpen = true
        continuation?.resume()
        continuation = nil
    }
}

/// Most tests name only the sibling; a nil copy falls back to the row's.
extension MailSibling: ExpressibleByStringLiteral {
    public init(stringLiteral value: String) { self.init(id: value, mailboxPath: nil) }
}

/// The core's end of a Send & Done, answered when the test says.
@MainActor
final class CoreEndGate {
    private var continuation: CheckedContinuation<CoreMadeAction, Never>?
    private var answer: CoreMadeAction?

    func wait() async -> CoreMadeAction {
        if let answer { return answer }
        return await withCheckedContinuation { continuation = $0 }
    }

    func open(_ end: CoreMadeAction) {
        answer = end
        continuation?.resume(returning: end)
        continuation = nil
    }
}

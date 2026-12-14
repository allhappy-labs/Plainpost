import XCTest
import PlainpostCore
import PlainpostProtocolTypes
@testable import PlainpostUI

/// A person's mail action as one `PerformAction` (agent-actions slice 9), on both apps.
@MainActor
final class PersonMailActionsTests: XCTestCase {
    func testAnActionIsOnePerformActionAsThePersonInChunksOf500() async {
        let core = FakeMailIntentCore()
        let ids = (1...1_200).map { "m\($0)" }
        let made = await core.personActions.perform(
            .archive, messageIDs: ids, shownIn: "INBOX", surface: .shortcut, undoWindow: .seconds(4), undoTitle: "1,200 Done"
        )
        XCTAssertEqual(core.performs.map { FakeMailIntentCore.inbox($0.action).1.count }, [500, 500, 200])
        XCTAssertTrue(core.performs.allSatisfy { $0.actor == .init(origin: .human, surface: .shortcut) && $0.context.attended })
        XCTAssertTrue(core.performs.allSatisfy { $0.undoWindowMs == 4_000 && $0.undoTitle == "1,200 Done" })
        XCTAssertEqual(Set(core.performs.map(\.idempotencyKey)).count, 3, "each call its own key")
        XCTAssertEqual(made.undoEntryIDs.count, 3, "one entry per call")
        XCTAssertEqual(made.outcomes.count, 1_200)
        XCTAssertTrue(made.outcomes.values.allSatisfy { if case .succeeded = $0 { true } else { false } })
    }

    func testNotDoneIsUnarchiveAndSpamNamesNoFolder() {
        XCTAssertEqual(
            PersonMailActions.contractAction(.move(to: "INBOX"), messageIDs: ["a"], shownIn: "Archive", isNotDone: true),
            .mailUnarchive(.init(messageIDs: ["a"]))
        )
        XCTAssertEqual(
            PersonMailActions.contractAction(.markAsJunk(junkPath: "Junk"), messageIDs: ["a"], shownIn: "INBOX"),
            .mailSpam(.init(messageIDs: ["a"], shownIn: "INBOX"))
        )
        XCTAssertEqual(
            PersonMailActions.contractAction(.delete, messageIDs: ["a"], shownIn: nil), .mailTrash(.init(messageIDs: ["a"]))
        )
        XCTAssertNil(PersonMailActions.contractAction(.deletePermanently, messageIDs: ["a"], shownIn: nil), "D8: provider first")
    }

    func testAMessageWithoutAReadGenerationFailsAloneAndTheOthersCarryTheirs() async {
        let core = FakeMailIntentCore()
        let person = PersonMailActions(actions: core.mailActions, source: { id in
            if id == "unread" { throw PlainpostError.validationFailed("No list read its account.") }
            return PersonActionSource(accountID: id == "b" ? "acct-b" : "acct-a", generation: id == "b" ? 7 : 3)
        })
        let made = await person.perform(.flag, messageIDs: ["a", "unread", "b"], shownIn: nil)
        // The core checks each account's generation (#75): the Swift pre-check is gone. Each account read at one
        // generation is its own call, so a stale one is refused alone.
        XCTAssertEqual(core.performs.map(\.action), [.mailFlag(.init(messageIDs: ["a"])), .mailFlag(.init(messageIDs: ["b"]))])
        XCTAssertEqual(core.performs.map(\.expectedSources), [
            [.init(accountID: "acct-a", generation: 3)], [.init(accountID: "acct-b", generation: 7)],
        ])
        guard case .failed? = made.outcomes["unread"] else { return XCTFail("\(made.outcomes)") }
        guard case .succeeded? = made.outcomes["a"] else { return XCTFail("\(made.outcomes)") }
        guard case .succeeded? = made.outcomes["b"] else { return XCTFail("\(made.outcomes)") }
    }

    /// The iPhone reads each message at its own generation: a batch read across a Direct↔Node switch holds messages
    /// of one account read at two. Each generation goes as its own call carrying it, so the core refuses the stale
    /// messages and the others run (main's per-message check refused only those).
    func testAnAccountReadAtTwoGenerationsIsFencedPerGenerationAndOnlyTheStaleMessagesAreRefused() async {
        let core = FakeMailIntentCore()
        core.sourceGenerations = ["acct-a": 4, "acct-b": 7]
        let read: [String: PersonActionSource] = [
            "old-1": .init(accountID: "acct-a", generation: 3), "new": .init(accountID: "acct-a", generation: 4),
            "b": .init(accountID: "acct-b", generation: 7), "old-2": .init(accountID: "acct-a", generation: 3),
        ]
        let person = PersonMailActions(actions: core.mailActions, source: { read[$0] })
        let made = await person.perform(
            .archive, messageIDs: ["old-1", "new", "b", "old-2", "unknown"], shownIn: "INBOX", undoTitle: "Done"
        )

        XCTAssertEqual(core.performs.map { FakeMailIntentCore.inbox($0.action).1 }, [["old-1", "old-2"], ["new"], ["b"], ["unknown"]])
        XCTAssertEqual(core.performs.map(\.expectedSources), [
            [.init(accountID: "acct-a", generation: 3)], [.init(accountID: "acct-a", generation: 4)],
            [.init(accountID: "acct-b", generation: 7)], nil,
        ], "a message no generation is known for goes unfenced, as before")
        XCTAssertEqual(made.outcomes["old-1"]?.reloadsList, true)
        XCTAssertEqual(made.outcomes["old-2"]?.reloadsList, true)
        for id in ["new", "b", "unknown"] {
            guard case .succeeded? = made.outcomes[id] else { return XCTFail("\(id): \(String(describing: made.outcomes[id]))") }
        }
        XCTAssertEqual(made.undoEntryIDs.count, 3, "each call that ran is its own entry")
    }

    func testTheGroupsKeepTheActionsOrderAndTakeAtMost500Each() {
        let ids = (1...600).map { "m\($0)" } + ["x"]
        let sources = Dictionary(uniqueKeysWithValues: ids.map { ($0, PersonActionSource(accountID: $0 == "x" ? "b" : "a", generation: 1)) })
        let groups = PersonMailActions.calls(ids, sources: sources)
        XCTAssertEqual(groups.map(\.messageIDs.count), [500, 100, 1])
        XCTAssertEqual(groups.map(\.expectedSources), [["a": 1], ["a": 1], ["b": 1]])
        XCTAssertEqual(groups.flatMap(\.messageIDs), ids)
        XCTAssertTrue(PersonMailActions.calls([], sources: [:]).isEmpty)
    }

    func testAStaleGenerationTheCoreRefusesReloadsTheList() async {
        let core = FakeMailIntentCore()
        core.performRefusal = MailCoreRefusal(code: .storeRefused, message: "The account changed how it syncs.")
        let person = PersonMailActions(actions: core.mailActions, source: { _ in .init(accountID: "acct", generation: 1) })
        let made = await person.perform(.archive, messageIDs: ["a", "b"], shownIn: "INBOX")
        XCTAssertEqual(made.outcomes["a"]?.reloadsList, true)
        XCTAssertEqual(made.outcomes["b"]?.reloadsList, true)
    }

    func testATargetRefusalWithACodePatchesItsRowInsteadOfReloading() {
        let refused = PersonMailActions.failure(of: .init(
            id: "m", outcome: .failed, failure: "This account has no Junk folder", failureCode: .mailRefused
        ))
        XCTAssertEqual(refused, .failed(message: "This account has no Junk folder", kind: nil))
        XCTAssertFalse(refused.reloadsList)
        let moved = PersonMailActions.failure(of: .init(id: "m", outcome: .failed, failure: "moved", failureCode: .storeRefused))
        XCTAssertTrue(moved.reloadsList)
        let unreachable = PersonMailActions.failure(of: .init(id: "m", outcome: .failed, failure: "x", failureCode: .nodeUnavailable))
        XCTAssertEqual(unreachable, .failed(message: MailActionFailureKind.nodeUnreachable.message, kind: .nodeUnreachable))
        XCTAssertFalse(unreachable.reloadsList)
    }

    func testAKeyReportsSurfaceShortcutAndAButtonUI() async {
        let core = FakeMailIntentCore()
        let mailbox = MailboxController(
            destination: .allInboxes, selectedMessageID: nil,
            navigation: MailboxWorkspaceNavigationState(initialContext: .mailbox(destination: .allInboxes))
        )
        let actions = MessageActionController(
            mailbox: mailbox, refreshBus: MailboxRefreshBus(), commitDelay: .zero,
            performIntent: { action, id, _, intent in
                .succeeded(core.record(action, id, intent, result: .init(messageID: MessageID(id), action: action)))
            },
            intents: core, reproject: {}, reportFailure: { _ in }
        )
        actions.byShortcut { actions.perform(.flag, messageID: "a") }
        actions.perform(.flag, messageID: "b")
        for _ in 0..<200 where core.performs.count < 2 { try? await Task.sleep(for: .milliseconds(10)) }
        let surfaces = Dictionary(uniqueKeysWithValues: core.performs.map { (FakeMailIntentCore.inbox($0.action).1, $0.actor.surface) })
        XCTAssertEqual(surfaces, [["a"]: .shortcut, ["b"]: .ui])
        XCTAssertEqual(actions.actingSurface, .ui)
    }

    func testEachTargetsAnswerBecomesItsOutcome() {
        let result = CoreAPIV1.ActionResult(
            actionID: "x", status: .partial, verdict: .allow,
            targets: [
                .init(id: "done", outcome: .done, operationID: "op-1", mailboxPath: "Archive"),
                .init(id: "queued", outcome: .queued, operationID: "op-2"),
                .init(id: "failed", outcome: .failed, failure: "Refused by the server"),
                .init(id: "gone", outcome: .notFound),
            ],
            undo: .init(kind: .inverse, actions: [], expiresAt: 1, undoEntryID: "entry"), leavesAt: 2, untrusted: false
        )
        let outcomes = PersonMailActions.outcomes(
            of: result, action: .archive, messageIDs: ["done", "queued", "failed", "gone", "missing"]
        )
        guard case .succeeded(let done)? = outcomes["done"], case .succeeded(let queued)? = outcomes["queued"] else {
            return XCTFail("\(outcomes)")
        }
        XCTAssertEqual(done.mailboxPath, "Archive")
        XCTAssertEqual(done.intent, MailIntentReceipt(operationID: "op-1", undoEntryID: "entry", leavesAt: Date(timeIntervalSince1970: 2), settled: true))
        XCTAssertEqual(queued.intent?.settled, false)
        XCTAssertEqual(outcomes["failed"], .failed(message: "Refused by the server", kind: .listOutOfDate), "no code: an older core")
        XCTAssertEqual(outcomes["gone"], .failed(message: PersonMailActions.notFoundMessage, kind: .accountSourceChanged))
        XCTAssertEqual(outcomes["missing"], .failed(message: MailActionFailure.genericMessage))

        let denied = CoreAPIV1.ActionResult(actionID: "x", status: .denied, verdict: .deny, reason: "not_permitted", targets: [], untrusted: false)
        XCTAssertEqual(PersonMailActions.outcomes(of: denied, action: .archive, messageIDs: ["a"])["a"], .failed(message: MailActionFailure.genericMessage))
    }
}

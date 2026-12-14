import Foundation
@testable import PlainpostCoreBridge
import PlainpostDB
import PlainpostProtocolTypes
import XCTest

/// `CoreMailActions` (PlainpostDB, agent-actions slice 5) against a real writer core: the client both apps use for the
/// action contract. Messages are seeded with `DebugSeedMailbox`; nothing reaches a provider (the changes wait in their
/// undo window, or the card stops them).
final class CoreMailActionsTests: XCTestCase {
    private var directory: URL?
    private var core: PlainpostCore?

    override func tearDown() {
        core?.close()
        core = nil
        if let directory { try? FileManager.default.removeItem(at: directory) }
        directory = nil
    }

    private func seededActions(_ ids: [String]) throws -> (CoreMailActions, PlainpostCore) {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("core-mail-actions-\(UUID().uuidString)", isDirectory: true)
        self.directory = directory
        let core = try PlainpostCore(configuration: .init(dataDirectory: directory, role: .writer, debugHooks: true))
        self.core = core
        let messages = ids.map { id in
            CoreAPIV1.MailboxListMessage(
                id: id, from: "a@example.test", subject: "Hi", preview: "Hi", smartCategory: "personal", smartPriority: "normal",
                smartRequiresAction: false, labels: [], isSeen: false, isFlagged: false, mailboxPath: "INBOX", isDeleted: false,
                sentAt: 1_763_600_000, accountID: "acct")
        }
        _ = try core.coreCall(.debugSeedMailbox(.init(messages: messages)))
        return (CoreMailActions(submit: { try await core.coreSubmit($0) }, read: { try core.coreCall($0) }), core)
    }

    func testTheCatalogIsTheContractsAndNamesTheAccountsRoute() throws {
        let (actions, _) = try seededActions(["m1"])
        let catalog = try actions.catalog(accountIDs: ["acct"])
        XCTAssertEqual(catalog.entries.map(\.id), MailActionsV1.catalog.map(\.id))
        XCTAssertEqual(catalog.entries.map(\.toolName), MailActionsV1.catalog.map(\.toolName))
        XCTAssertEqual(catalog.accounts, [.init(accountID: "acct", route: .direct, unavailable: [])])
    }

    /// A person's archive goes store first under one undo entry, and its inverse puts the messages back where they were.
    func testAPersonsArchiveIsQueuedUnderOneUndoEntry() async throws {
        let (actions, core) = try seededActions(["m1", "m2"])
        let request = CoreMailActions.Request(
            .mailArchive(.init(messageIDs: ["m1", "m2"])), actor: .person(.shortcut), undoWindow: .seconds(600), undoTitle: "Archived")
        let result = try await actions.perform(request)
        XCTAssertEqual(result.status, .queued)
        XCTAssertEqual(result.verdict, .allow)
        XCTAssertEqual(result.changedMessageIDs, ["m1", "m2"])
        XCTAssertEqual(result.undo?.actions, [.mailMove(.init(messageIDs: ["m1", "m2"], destination: "INBOX", shownIn: "Archive"))])
        let entryID = try XCTUnwrap(result.undo?.undoEntryID)
        guard case .undoStackResult(let stack) = try core.coreCall(.undoStack(.init())) else { return XCTFail("no stack") }
        XCTAssertEqual(stack.entries.map(\.id), [entryID])
        XCTAssertEqual(stack.entries.first?.operationIDs, result.targets.compactMap(\.operationID))

        // The same request again (a lost answer) journals nothing new.
        let again = try await actions.perform(request)
        XCTAssertEqual(again.targets, result.targets)
        XCTAssertEqual(again.undo?.undoEntryID, entryID)
    }

    /// Ask Mail's trash comes back as a card; a token for another run approves nothing; approved, a target on an
    /// account with no Trash folder fails on its own with the text to show.
    func testAskMailsTrashAsksFirst() async throws {
        let (actions, _) = try seededActions(["m1", "m2"])
        let request = CoreMailActions.Request(
            .mailTrash(.init(messageIDs: ["m1", "m2"])), actor: .askMail(runID: "run-1"), undoWindow: .seconds(4))
        let asked = try await actions.perform(request)
        let pending = try XCTUnwrap(asked.pendingConfirmation)
        XCTAssertEqual(asked.reason, "trash")
        XCTAssertEqual(pending.card.targetCount, 2)
        XCTAssertEqual(pending.card.trash, true)
        XCTAssertTrue(asked.targets.isEmpty)

        let otherRun = CoreMailActions.Request(
            request.action, actor: .askMail(runID: "run-2"), undoWindow: .seconds(4), idempotencyKey: request.idempotencyKey)
        // Another run's answer to this card: the core refuses the token, and the client proposes the other run's
        // action again (a fresh card for it), never an error.
        let refused = try await actions.approve(otherRun, token: pending.token)
        XCTAssertEqual(refused.status, .needsConfirmation)
        XCTAssertNotEqual(refused.confirmationToken, pending.token)

        let approved = try await actions.approve(request, token: pending.token)
        XCTAssertEqual(approved.status, .failed)
        XCTAssertEqual(approved.targets.map(\.outcome), [.failed, .failed])
        XCTAssertEqual(approved.targets.first?.failure, "This account has no Trash mailbox, so the message wasn't deleted.")
        XCTAssertNil(approved.undo)
    }

    /// A card from before the core restarted: its token is the old process's, so the core answers confirmation_invalid,
    /// and the client proposes the action again for a new card instead of showing an error. The new card approves.
    func testAStaleCardAfterARestartIsProposedAgain() async throws {
        let (actions, first) = try seededActions(["m1"])
        let request = CoreMailActions.Request(
            .mailTrash(.init(messageIDs: ["m1"])), actor: .askMail(runID: "run-1"), undoWindow: .seconds(4))
        let asked = try await actions.perform(request)
        let stale = try XCTUnwrap(asked.pendingConfirmation)
        first.close()
        let directory = try XCTUnwrap(directory)
        let restarted = try PlainpostCore(configuration: .init(dataDirectory: directory, role: .writer, debugHooks: true))
        core = restarted
        let again = CoreMailActions(submit: { try await restarted.coreSubmit($0) }, read: { try restarted.coreCall($0) })
        let reproposed = try await again.approve(request, token: stale.token)
        XCTAssertEqual(reproposed.status, .needsConfirmation, "proposed again, not denied")
        let fresh = try XCTUnwrap(reproposed.pendingConfirmation)
        XCTAssertNotEqual(fresh.token, stale.token)
        XCTAssertEqual(fresh.card.trash, true)
        let approved = try await again.approve(request, token: fresh.token)
        XCTAssertNotEqual(approved.status, .denied)
        XCTAssertNotEqual(approved.status, .needsConfirmation)
    }

    /// Ask Mail's change of more than 25 messages asks; the approval runs on the person's selection alone.
    func testAskMailsBulkChangeRunsOnTheApprovedSelection() async throws {
        let ids = (1...26).map { "m\($0)" }
        let (actions, _) = try seededActions(ids)
        let request = CoreMailActions.Request(.mailFlag(.init(messageIDs: ids)), actor: .askMail(runID: "run-1"), undoWindow: .seconds(4))
        let asked = try await actions.perform(request)
        XCTAssertEqual(asked.reason, "bulk_change")
        let pending = try XCTUnwrap(asked.pendingConfirmation)
        XCTAssertEqual(pending.card.targetCount, 26)

        let outside = try await actions.approve(request, token: pending.token, selection: ["m1", "zz"])
        XCTAssertEqual(outside.reason, "selection_not_subset")

        let approved = try await actions.approve(request, token: pending.token, selection: ["m2", "m1"])
        XCTAssertEqual(approved.status, .queued)
        XCTAssertEqual(approved.changedMessageIDs, ["m1", "m2"], "the action's order, narrowed")
        XCTAssertEqual(approved.undo?.actions, [.mailUnflag(.init(messageIDs: ["m1", "m2"]))])
        XCTAssertNil(approved.confirmationToken)
    }

    /// A generation the caller read that the account moved past refuses the whole action, nothing journaled (#75); the
    /// current one (0: no source row) runs.
    func testAStaleSourceGenerationIsRefused() async throws {
        let (actions, core) = try seededActions(["m1"])
        do {
            _ = try await actions.perform(.init(
                .mailArchive(.init(messageIDs: ["m1"])), actor: .person(), undoWindow: .seconds(600), expectedSources: ["acct": 2]))
            XCTFail("a stale generation must be refused")
        } catch PlainpostCore.CoreError.failed(let code, _) {
            XCTAssertEqual(code, .storeRefused)
        }
        guard case .undoStackResult(let stack) = try core.coreCall(.undoStack(.init())) else { return XCTFail("no stack") }
        XCTAssertTrue(stack.entries.isEmpty)
        let current = try await actions.perform(.init(
            .mailArchive(.init(messageIDs: ["m1"])), actor: .person(), undoWindow: .seconds(600), expectedSources: ["acct": 0]))
        XCTAssertEqual(current.changedMessageIDs, ["m1"])
    }

    /// A queue verdict is held in the approval queue (#71): listed by `CoreActionApprovals`, and run when the person
    /// approves it there, on the selection they kept; a deny drops another; an agent can't answer one.
    func testAHeldChangeIsListedAndRunsOnThePersonsApproval() async throws {
        let (actions, core) = try seededActions(["m1", "m2"])
        let approvals = CoreActionApprovals(submit: { try await core.coreSubmit($0) }, read: { try core.coreCall($0) })
        let held = try await actions.perform(.init(
            .mailArchive(.init(messageIDs: ["m1", "m2"])), actor: .askMail(runID: "run-1"), attended: false, tainted: true,
            undoWindow: .seconds(600), undoTitle: "Ask Mail: Mark Done"))
        XCTAssertEqual(held.status, .waitingForApproval)
        XCTAssertTrue(held.changedMessageIDs.isEmpty)
        let approvalID = try XCTUnwrap(held.approvalID)
        let waiting = try approvals.approvals(states: [.waiting])
        XCTAssertEqual(waiting.map(\.approvalID), [approvalID])
        XCTAssertEqual(waiting.first?.card.targetCount, 2)

        let approved = try await approvals.answer(approvalID, approve: true, selection: ["m2"])
        XCTAssertEqual(approved.state, .approved)
        XCTAssertEqual(approved.result?.changedMessageIDs, ["m2"])
        XCTAssertEqual(try approvals.approvals(states: [.waiting]), [])

        let other = try await actions.perform(.init(
            .mailFlag(.init(messageIDs: ["m1"])), actor: .askMail(runID: "run-1"), attended: false, tainted: true))
        let denied = try await approvals.answer(try XCTUnwrap(other.approvalID), approve: false)
        XCTAssertEqual(denied.state, .denied)
        XCTAssertNil(denied.result)
    }

    /// The core's refusals reach the caller as the transport throws them; the policy's are results.
    func testRefusalsAndDenials() async throws {
        let (actions, _) = try seededActions(["m1"])
        do {
            _ = try await actions.perform(.init(.mailFlag(.init(messageIDs: ["missing"])), actor: .person()))
            XCTFail("no stored target must be refused")
        } catch PlainpostCore.CoreError.failed(let code, _) {
            XCTAssertEqual(code, .notFound)
        }
        let unattended = try await actions.perform(.init(
            .mailArchive(.init(messageIDs: ["m1"])), actor: .askMail(runID: "run-1"), attended: false, tainted: true))
        XCTAssertEqual(unattended.status, .waitingForApproval, "held in the approval queue (#71)")
        XCTAssertEqual(unattended.verdict, .queue)
        XCTAssertEqual(unattended.reason, "tainted_change")
    }
}

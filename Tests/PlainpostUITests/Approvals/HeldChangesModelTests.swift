import XCTest
import PlainpostDB
import PlainpostProtocolTypes
@testable import PlainpostUI

/// The held changes' shared model (agent-actions #71), which both apps' Agent Approvals show: what it lists and
/// counts, what a person's answer sends to the core, and how the core's answer reads.
@MainActor
final class HeldChangesModelTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_800_000_000)

    func testListsWaitingChangesNewestFirstWithTheirFacts() async {
        let core = FakeApprovalsCore()
        core.records = [
            record("apr-old", actionID: "mail.archive", count: 30, createdAt: -600, grantLabel: "Claude Desktop", reason: "bulk_change"),
            record("apr-new", actionID: "mail.trash", count: 3, createdAt: -60, surface: .agentChat, reason: "trash", trash: true),
            record("apr-move", actionID: "mail.move", count: 1, createdAt: -300, surface: .rule, reason: "unattended",
                   destination: "Archive/Receipts"),
        ]
        let model = HeldChangesModel(approvals: core.approvals, now: { self.now })

        await model.refresh()

        XCTAssertEqual(core.reads, [[.waiting, .approved]], "the queue reads what waits, and what was approved (to find one that didn't finish)")
        XCTAssertEqual(model.rows.map(\.id), ["apr-new", "apr-move", "apr-old"])
        let trash = model.rows[0]
        XCTAssertEqual(trash.requester, "Ask Mail")
        XCTAssertEqual(trash.headline, "Move 3 messages to Trash")
        XCTAssertEqual(trash.reason, "It moves mail to Trash.")
        XCTAssertTrue(trash.movesToTrash)
        XCTAssertNil(trash.destination)
        let move = model.rows[1]
        XCTAssertEqual(move.requester, "Plainpost", "the app's own runner names no grant")
        XCTAssertEqual(move.headline, "Move 1 message to “Archive/Receipts”", "without the path's parts, the destination as stored")
        XCTAssertEqual(move.reason, "The agent asked while running on its own.")
        let archive = model.rows[2]
        XCTAssertEqual(archive.requester, "Claude Desktop")
        XCTAssertEqual(archive.headline, "Mark 30 messages done")
        XCTAssertEqual(archive.messageCount, 30)
        XCTAssertEqual(archive.reason, "It changes many messages at once.")
        XCTAssertTrue(archive.statusText(now: now).hasPrefix("Expires"))
        XCTAssertTrue(model.isShown)
    }

    func testEmptyAndHiddenWithoutAStoreFirstTransport() async {
        let model = HeldChangesModel(approvals: nil)
        await model.refresh()
        XCTAssertFalse(model.isAvailable)
        XCTAssertFalse(model.isShown)
        XCTAssertEqual(model.pendingCount, 0)
        await model.approve("apr-1")
        XCTAssertNil(model.outcome(for: "apr-1"))
    }

    func testPendingCountIgnoresExpiredAndAnsweredChanges() async {
        let core = FakeApprovalsCore()
        core.records = [
            record("waiting", createdAt: -60),
            record("past-expiry", createdAt: -90_000, expiresIn: -10),
            record("denied", createdAt: -120, state: .denied),
        ]
        let model = HeldChangesModel(approvals: core.approvals, now: { self.now })
        await model.refresh()

        XCTAssertEqual(model.rows.map(\.id), ["waiting", "past-expiry"], "an answered change isn't read as waiting")
        XCTAssertEqual(model.pendingCount, 1, "a waiting change past its expiry doesn't count")
        XCTAssertEqual(HeldChangesModel.pendingCount(model.rows, now: now), 1)
        XCTAssertEqual(model.rows.first { $0.id == "past-expiry" }?.statusText(now: now), "Expired")
    }

    func testApproveSendsThePersonsAnswerAndSaysWhatItDid() async {
        let core = FakeApprovalsCore()
        core.records = [record("apr-1", actionID: "mail.archive", count: 2)]
        core.answerWith = { request, stored in
            var answered = stored
            answered.state = .approved
            answered.result = Self.result(stored.actionID, done: ["m1", "m2"])
            return answered
        }
        let model = HeldChangesModel(approvals: core.approvals, now: { self.now })
        await model.refresh()
        let readsBefore = core.reads.count

        await model.approve("apr-1")

        XCTAssertEqual(core.answers, [CoreAPIV1.AnswerActionApproval(
            approvalID: "apr-1", answer: .approve, answeredBy: .init(origin: .human, surface: .ui))])
        XCTAssertEqual(model.outcome(for: "apr-1"), ApprovalOutcome(message: "Done: marked 2 messages done.", isFailure: false))
        XCTAssertEqual(model.statusMessage, "Done: marked 2 messages done.")
        XCTAssertEqual(core.reads.count, readsBefore + 1, "an answer reads the queue again")
        XCTAssertEqual(model.rows.map(\.id), ["apr-1"], "an answered change stays listed with its outcome")
        XCTAssertEqual(model.rows.first?.state, .approved)
        XCTAssertEqual(model.pendingCount, 0)
        XCTAssertNil(model.actingID)

        model.forgetRecentActions()
        XCTAssertTrue(model.rows.isEmpty, "left, the answered change stops showing")
    }

    func testDenySendsADeclineAsThePerson() async {
        let core = FakeApprovalsCore()
        core.records = [record("apr-1")]
        let model = HeldChangesModel(approvals: core.approvals, now: { self.now })
        await model.refresh()

        await model.deny("apr-1")

        XCTAssertEqual(core.answers, [CoreAPIV1.AnswerActionApproval(
            approvalID: "apr-1", answer: .deny, answeredBy: .init(origin: .human, surface: .ui))])
        XCTAssertEqual(model.outcome(for: "apr-1")?.message, "Declined. Nothing was changed.")
        XCTAssertEqual(model.outcome(for: "apr-1")?.isFailure, false)
    }

    func testAKeyPressAnswersAsAShortcut() async {
        let core = FakeApprovalsCore()
        core.records = [record("apr-1")]
        let model = HeldChangesModel(approvals: core.approvals, now: { self.now })
        await model.approve("apr-1", by: .shortcut)
        XCTAssertEqual(core.answers.first?.answeredBy, .init(origin: .human, surface: .shortcut))
    }

    func testOutcomeWordsForRefusedExpiredAndPartialAnswers() {
        var refused = record("r", actionID: "mail.trash", state: .refused)
        refused.refusal = "grant_revoked"
        XCTAssertEqual(HeldChangeWords.outcome(refused),
                       ApprovalOutcome(message: "Not done. This agent's access was turned off after it asked.", isFailure: true))
        refused.refusal = "source_changed"
        XCTAssertEqual(HeldChangeWords.outcome(refused).message, "Not done. The messages changed after the agent asked. Ask it again.")
        refused.refusal = "no_targets"
        XCTAssertEqual(HeldChangeWords.outcome(refused).message, "Not done. Those messages aren't here any more.")
        refused.refusal = "something_new"
        XCTAssertEqual(HeldChangeWords.outcome(refused).message, "Not done. Plainpost couldn't make this change.")

        XCTAssertEqual(HeldChangeWords.outcome(record("e", state: .expired)),
                       ApprovalOutcome(message: "This request expired. Nothing was changed.", isFailure: true))

        var partial = record("p", actionID: "mail.trash", count: 3, state: .approved, trash: true)
        partial.result = Self.result("mail.trash", done: ["m1", "m2"], failed: ["m3"])
        XCTAssertEqual(HeldChangeWords.outcome(partial),
                       ApprovalOutcome(message: "Done: moved 2 messages to Trash. 1 message couldn't be changed.", isFailure: true))

        var none = record("n", count: 1, state: .approved)
        none.result = Self.result("mail.archive", done: [], failed: ["m1"])
        XCTAssertTrue(HeldChangeWords.outcome(none).isFailure)
    }

    func testAnExpiredAnswerSaysSo() async {
        let core = FakeApprovalsCore()
        core.records = [record("apr-1")]
        core.answerWith = { _, stored in
            var answered = stored
            answered.state = .expired
            return answered
        }
        let model = HeldChangesModel(approvals: core.approvals, now: { self.now })
        await model.refresh()
        await model.approve("apr-1")
        XCTAssertEqual(model.outcome(for: "apr-1")?.message, "This request expired. Nothing was changed.")
    }

    func testOneAnswerAtATime() async {
        let core = FakeApprovalsCore()
        core.records = [record("apr-1"), record("apr-2", createdAt: -30)]
        core.holdsAnswers = true
        let model = HeldChangesModel(approvals: core.approvals, now: { self.now })
        await model.refresh()

        let first = Task { await model.approve("apr-1") }
        while core.answers.isEmpty { await Task.yield() }
        XCTAssertEqual(model.actingID, "apr-1")
        XCTAssertTrue(model.isWorking)

        await model.deny("apr-2")
        XCTAssertEqual(core.answers.map(\.approvalID), ["apr-1"], "a second answer waits for the first")
        XCTAssertEqual(model.statusMessage, "Another request is being handled.")
        XCTAssertNil(model.outcome(for: "apr-2"))

        core.release()
        await first.value
        XCTAssertNil(model.actingID)
        XCTAssertEqual(model.outcome(for: "apr-1")?.isFailure, false)
    }

    func testAFailedAnswerSaysToTryAgainAndAFailedReadIsShownUntilOneSucceeds() async {
        let core = FakeApprovalsCore()
        core.records = [record("apr-1")]
        let model = HeldChangesModel(approvals: core.approvals, now: { self.now })
        core.failsAnswers = true
        await model.approve("apr-1")
        XCTAssertEqual(model.outcome(for: "apr-1"), ApprovalOutcome(message: "Couldn't approve. Try again.", isFailure: true))

        core.failsReads = true
        await model.refresh()
        XCTAssertEqual(model.refreshFailure, HeldChangesModel.refreshFailureMessage)
        core.failsReads = false
        await model.refresh()
        XCTAssertNil(model.refreshFailure)
    }

    func testThePendingTabCountsHeldChanges() {
        let tabs = MailListHeaderModel.approvalTabs(items: [], heldPending: 2)
        XCTAssertEqual(tabs.first { $0.id == ApprovalQueueFilter.pending.rawValue }?.count, 2)
        XCTAssertNil(tabs.first { $0.id == ApprovalQueueFilter.failed.rawValue }?.count)
        XCTAssertTrue(ApprovalQueueFilter.pending.listsHeldChanges)
        XCTAssertFalse(ApprovalQueueFilter.failed.listsHeldChanges)
    }

    // MARK: - What the card shows (S3)

    func testTheCardListsItsMessagesBySubjectAndSender() async throws {
        let core = FakeApprovalsCore()
        core.records = [record("apr-1", actionID: "mail.trash", count: 5, trash: true, targets: [
            target("m1", "Your receipt", name: "Shop"),
            target("m2", "  ", email: "noreply@example.com"),
            target("m3", "[Click](https://evil.example) **now**", name: ""),
            target("m4", "Fourth", name: "Four"),
            target("m5", "Fifth", name: "Five"),
        ])]
        let model = HeldChangesModel(approvals: core.approvals, now: { self.now })
        await model.refresh()

        let row = try XCTUnwrap(model.rows.first)
        XCTAssertEqual(row.targets.map(\.id), ["m1", "m2", "m3", "m4", "m5"], "in the action's order")
        guard row.targets.count == 5 else { return }
        XCTAssertEqual(row.targets[0], HeldChangeTarget(id: "m1", subject: "Your receipt", sender: "Shop"))
        XCTAssertEqual(row.targets[1].subject, "(No subject)")
        XCTAssertEqual(row.targets[1].sender, "noreply@example.com", "no name: the address")
        XCTAssertEqual(row.targets[2].subject, "[Click](https://evil.example) **now**", "third-party text stays as written")
        XCTAssertEqual(row.targets[2].sender, "sender@example.com", "an empty name: the address")
        XCTAssertEqual(row.shownTargets(all: false).map(\.id), ["m1", "m2", "m3"], "the first three, folded")
        XCTAssertEqual(row.shownTargets(all: true).count, 5)
        XCTAssertEqual(row.showAllTitle, "Show all 5")

        var few = record("apr-2", count: 2, targets: [target("m1", "One"), target("m2", "Two")])
        XCTAssertNil(HeldChangeRow(few).showAllTitle, "three or fewer: nothing folded")
        few.targets = nil
        XCTAssertTrue(HeldChangeRow(few).targets.isEmpty, "an older core names none")
    }

    func testALabelActionNamesItsLabel() {
        XCTAssertEqual(HeldChangeRow(record("l", actionID: "mail.label_add", count: 3, labelTitle: "Receipts")).headline,
                       "Label 3 messages “Receipts”")
        XCTAssertEqual(HeldChangeRow(record("l", actionID: "mail.label_add", count: 3)).headline, "Label 3 messages")
        XCTAssertEqual(HeldChangeRow(record("r", actionID: "mail.label_remove", count: 1, labelTitle: "Receipts")).headline,
                       "Remove “Receipts” from 1 message")
        XCTAssertEqual(HeldChangeRow(record("r", actionID: "mail.label_remove", count: 1)).headline,
                       "Remove a label from 1 message")
        var done = record("l", actionID: "mail.label_add", count: 2, state: .approved, labelTitle: "Receipts")
        done.result = Self.result("mail.label_add", done: ["m1", "m2"])
        XCTAssertEqual(HeldChangeWords.outcome(done).message, "Done: labelled 2 messages “Receipts”.")
    }

    func testAMoveShowsTheWholeFolderPath() {
        let nested = HeldChangeRow(record("m", actionID: "mail.move", count: 1, destination: "Archive.2024.v1.2 notes",
                                          destinationPath: ["Archive", "2024", "v1.2 notes"]))
        XCTAssertEqual(nested.destination, "Archive / 2024 / v1.2 notes")
        XCTAssertEqual(nested.headline, "Move 1 message to “Archive / 2024 / v1.2 notes”")
        XCTAssertEqual(HeldChangeRow(record("m", actionID: "mail.move", count: 2, destination: "v1.2 notes")).headline,
                       "Move 2 messages to “v1.2 notes”", "no path parts: the destination unsplit (a dot is no delimiter)")
        XCTAssertEqual(HeldChangeRow(record("m", actionID: "mail.move", count: 2, destination: "v1.2 notes",
                                            destinationPath: ["v1.2 notes"])).headline,
                       "Move 2 messages to “v1.2 notes”")
        XCTAssertEqual(HeldChangeRow(record("m", actionID: "mail.move", count: 1, destination: "INBOX",
                                            destinationPath: ["INBOX"])).destination, "Inbox")
        XCTAssertEqual(HeldChangeRow(record("m", actionID: "mail.move", count: 1, destination: "INBOX/Receipts",
                                            destinationPath: ["INBOX", "Receipts"])).destination, "Inbox / Receipts")
    }

    // MARK: - An approved change that didn't finish (S1)

    func testAnApprovedChangeThatDidntFinishStaysListedToApproveAgain() async {
        let core = FakeApprovalsCore()
        var finished = record("finished", createdAt: -30, state: .approved)
        finished.result = Self.result("mail.archive", done: ["m1", "m2"])
        core.records = [
            record("waiting", createdAt: -60),
            record("unfinished", createdAt: -120, state: .approved),
            finished,
            record("denied", createdAt: -10, state: .denied),
        ]
        let model = HeldChangesModel(approvals: core.approvals, now: { self.now })
        await model.refresh()

        XCTAssertEqual(model.rows.map(\.id), ["waiting", "unfinished"], "an approved change with its result is done")
        guard model.rows.count == 2 else { return }
        let unfinished = model.rows[1]
        XCTAssertTrue(unfinished.isUnfinished)
        XCTAssertFalse(unfinished.awaitsAnswer(now: now))
        XCTAssertEqual(unfinished.statusText(now: now), "Approved, not finished")
        XCTAssertEqual(unfinished.closedText, HeldChangeWords.unfinished)
        XCTAssertEqual(model.pendingCount, 1, "approved already: not counted as waiting")
        XCTAssertFalse(model.rows[0].isUnfinished)

        await model.approveAgain("unfinished")
        XCTAssertEqual(core.answers, [CoreAPIV1.AnswerActionApproval(
            approvalID: "unfinished", answer: .approve, answeredBy: .init(origin: .human, surface: .ui))],
            "the same answer again: the core runs it again")
        XCTAssertEqual(model.outcome(for: "unfinished"), ApprovalOutcome(message: "Done: marked 2 messages done.", isFailure: false))
        XCTAssertEqual(model.rows.first { $0.id == "unfinished" }?.isUnfinished, false)
    }

    func testAnAnswerThatComesBackApprovedWithoutAResultSaysItDidntFinish() async {
        let core = FakeApprovalsCore()
        core.records = [record("apr-1")]
        core.answerWith = { _, stored in
            var answered = stored
            answered.state = .approved
            return answered
        }
        let model = HeldChangesModel(approvals: core.approvals, now: { self.now })
        await model.refresh()
        await model.approve("apr-1")

        XCTAssertEqual(model.outcome(for: "apr-1"), ApprovalOutcome(message: HeldChangeWords.unfinished, isFailure: true))
        XCTAssertEqual(model.rows.map(\.id), ["apr-1"])
        XCTAssertEqual(model.rows.first?.isUnfinished, true)
    }

    // MARK: - Nits

    func testAnApproveTheCoreCouldntCheckSaysSoAndTheCardStays() async {
        let core = FakeApprovalsCore()
        core.records = [record("apr-1")]
        core.answerError = MailCoreRefusal(code: .storeUnavailable, message: "store unavailable")
        let model = HeldChangesModel(approvals: core.approvals, now: { self.now })
        await model.refresh()

        await model.approve("apr-1")
        XCTAssertEqual(model.outcome(for: "apr-1"),
                       ApprovalOutcome(message: "Couldn't check the client's approval. Try again.", isFailure: true))
        XCTAssertEqual(model.rows.first?.awaitsAnswer(now: now), true, "the card stays to answer again")

        core.answerError = MailCoreRefusal(code: .invalidRequest, message: "no")
        await model.approve("apr-1")
        XCTAssertEqual(model.outcome(for: "apr-1")?.message, "Couldn't approve. Try again.")
    }

    func testAnApprovedChangeOffersUndoOnItsEntry() async {
        let core = FakeApprovalsCore()
        core.records = [record("apr-1", count: 2)]
        core.answerWith = { _, stored in
            var answered = stored
            answered.state = .approved
            answered.result = Self.result(stored.actionID, done: ["m1", "m2"], undoEntryID: "entry-1")
            return answered
        }
        let model = HeldChangesModel(approvals: core.approvals, now: { self.now })
        XCTAssertFalse(model.canUndo("apr-1"))
        var undone: [String] = []
        var undoSucceeds = false
        model.undoEntry = { entryID in
            undone.append(entryID)
            return undoSucceeds
        }
        await model.refresh()
        XCTAssertFalse(model.canUndo("apr-1"), "nothing ran yet")

        await model.approve("apr-1")
        XCTAssertTrue(model.canUndo("apr-1"))

        await model.undo("apr-1")
        XCTAssertEqual(undone, ["entry-1"])
        XCTAssertEqual(model.outcome(for: "apr-1"), ApprovalOutcome(message: HeldChangeWords.undoFailed, isFailure: true))
        XCTAssertTrue(model.canUndo("apr-1"), "a failed Undo can be tried again")

        undoSucceeds = true
        await model.undo("apr-1")
        XCTAssertEqual(undone, ["entry-1", "entry-1"])
        XCTAssertEqual(model.outcome(for: "apr-1"), ApprovalOutcome(message: HeldChangeWords.undone, isFailure: false))
        XCTAssertFalse(model.canUndo("apr-1"), "undone: no second Undo")
        XCTAssertNil(model.actingID)
    }

    func testUndoIsOfferedOnlyWhileTheEntryIsOpenAndWithAWayToUndo() async {
        let core = FakeApprovalsCore()
        core.records = [record("apr-1")]
        core.answerWith = { _, stored in
            var answered = stored
            answered.state = .approved
            answered.result = Self.result(stored.actionID, done: ["m1", "m2"], undoEntryID: "entry-1",
                                          undoExpiresAt: self.now.timeIntervalSince1970 - 1)
            return answered
        }
        let model = HeldChangesModel(approvals: core.approvals, now: { self.now })
        model.undoEntry = { _ in true }
        await model.approve("apr-1")
        XCTAssertFalse(model.canUndo("apr-1"), "the entry's window is over")

        let noHook = HeldChangesModel(approvals: core.approvals, now: { self.now })
        core.records = [record("apr-2")]
        core.answerWith = { _, stored in
            var answered = stored
            answered.state = .approved
            answered.result = Self.result(stored.actionID, done: ["m1"], undoEntryID: "entry-2")
            return answered
        }
        await noHook.approve("apr-2")
        XCTAssertFalse(noHook.canUndo("apr-2"), "no undo stack to take it back on")
    }

    // MARK: - Fixtures

    private func record(
        _ id: String, actionID: String = "mail.archive", count: Int = 2, createdAt: TimeInterval = -60,
        expiresIn: TimeInterval = 86_000, state: CoreAPIV1.ActionApprovalState = .waiting, grantLabel: String? = nil,
        surface: CoreAPIV1.ActionActorSurface = .mcp, reason: String? = "unattended", trash: Bool = false,
        destination: String? = nil, destinationPath: [String]? = nil, labelTitle: String? = nil,
        targets: [CoreAPIV1.ActionApprovalTarget]? = nil
    ) -> CoreAPIV1.ActionApprovalRecord {
        let ids = (1...max(count, 1)).map { "m\($0)" }
        let action: MailActionsV1.Action = switch actionID {
        case "mail.trash": .mailTrash(.init(messageIDs: ids))
        case "mail.move": .mailMove(.init(messageIDs: ids, destination: destination ?? "Folder"))
        case "mail.label_add": .mailLabelAdd(.init(messageIDs: ids, labelID: "label-1"))
        case "mail.label_remove": .mailLabelRemove(.init(messageIDs: ids, labelID: "label-1"))
        default: .mailArchive(.init(messageIDs: ids))
        }
        return CoreAPIV1.ActionApprovalRecord(
            approvalID: id, actionID: actionID, action: action,
            actor: .init(origin: .agent, runID: "run-1", surface: surface, grantID: grantLabel == nil ? nil : "grant-1"),
            grantLabel: grantLabel, reason: reason,
            card: .init(targetCount: count, destination: trash ? "Trash" : destination, trash: trash ? true : nil),
            accountIDs: ["acct"], undoTitle: "Undo", createdAt: now.timeIntervalSince1970 + createdAt,
            expiresAt: now.timeIntervalSince1970 + expiresIn, state: state,
            targets: targets, labelTitle: labelTitle, destinationPath: destinationPath
        )
    }

    fileprivate static func result(
        _ actionID: String, done: [String], failed: [String] = [], undoEntryID: String? = nil, undoExpiresAt: Double = 1_800_000_600
    ) -> CoreAPIV1.ActionResult {
        CoreAPIV1.ActionResult(
            actionID: actionID, status: failed.isEmpty ? .done : done.isEmpty ? .failed : .partial, verdict: .allow,
            targets: done.map { .init(id: $0, outcome: .done) } + failed.map { .init(id: $0, outcome: .failed, failure: "gone") },
            undo: undoEntryID.map { .init(kind: .inverse, actions: [], expiresAt: undoExpiresAt, undoEntryID: $0) },
            untrusted: false
        )
    }

    private func target(_ id: String, _ subject: String, name: String? = nil, email: String = "sender@example.com")
        -> CoreAPIV1.ActionApprovalTarget {
        .init(messageID: id, accountID: "acct", subject: subject, fromName: name, fromEmail: email)
    }
}

/// The core's approval queue as `CoreActionApprovals` reaches it: the reads it was asked for and the answers it got.
@MainActor
private final class FakeApprovalsCore {
    var records: [CoreAPIV1.ActionApprovalRecord] = []
    /// How the core answers (default: approve → approved with every target done, deny → denied).
    var answerWith: ((CoreAPIV1.AnswerActionApproval, CoreAPIV1.ActionApprovalRecord) -> CoreAPIV1.ActionApprovalRecord)?
    var holdsAnswers = false
    var failsAnswers = false
    /// Thrown by every answer when set (a core refusal: `store_unavailable`).
    var answerError: Error?
    var failsReads = false
    private(set) var reads: [[CoreAPIV1.ActionApprovalState]?] = []
    private(set) var answers: [CoreAPIV1.AnswerActionApproval] = []
    private var held: CheckedContinuation<Void, Never>?

    struct Failure: Error {}

    func release() {
        held?.resume()
        held = nil
    }

    var approvals: CoreActionApprovals {
        CoreActionApprovals(
            submit: { request in try await self.submit(request) },
            read: { request in try MainActor.assumeIsolated { try self.read(request) } }
        )
    }

    private func read(_ request: CoreAPIV1.Request) throws -> CoreAPIV1.Result {
        guard case .actionApprovals(let list) = request else { throw Failure() }
        reads.append(list.states)
        if failsReads { throw Failure() }
        let listed = records.filter { list.states?.contains($0.state) ?? true }
        return .actionApprovalsResult(.init(approvals: listed))
    }

    private func submit(_ request: CoreAPIV1.Request) async throws -> CoreAPIV1.Result {
        guard case .answerActionApproval(let answer) = request else { throw Failure() }
        answers.append(answer)
        if holdsAnswers { await withCheckedContinuation { held = $0 } }
        if failsAnswers { throw Failure() }
        if let answerError { throw answerError }
        guard let index = records.firstIndex(where: { $0.approvalID == answer.approvalID }) else { throw Failure() }
        var answered = answerWith?(answer, records[index]) ?? records[index]
        if answerWith == nil {
            answered.state = answer.answer == .approve ? .approved : .denied
            if answer.answer == .approve {
                answered.result = HeldChangesModelTests.result(answered.actionID, done: HeldChangeWords.messageIDs(answered.action))
            }
        }
        answered.answeredBy = answer.answeredBy
        records[index] = answered
        return .actionApprovalAnswerResult(.init(approval: answered))
    }
}

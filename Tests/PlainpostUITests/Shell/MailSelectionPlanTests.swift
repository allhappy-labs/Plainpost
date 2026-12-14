import PlainpostCore
@testable import PlainpostUI
import XCTest

/// What both apps' selection bars (and the Mac's keys) do with the chosen rows, decided row by
/// row as a swipe would, and run by the one executor.
@MainActor
final class MailSelectionPlanTests: XCTestCase {
    private func row(
        _ id: String, account: String, role: MailboxFolder.Role? = nil, primary: InboxMailAction = .delete,
        permanentDelete: Bool = true, flagged: Bool = false
    ) -> MailSelectionPlan.Row {
        MailSelectionPlan.Row(id: id, accountID: AccountID(account), context: MailActionContext(
            isUnread: false, isFlagged: flagged, allowsMutations: true, offersPermanentDelete: permanentDelete,
            folderRole: role, primaryRemoval: primary
        ))
    }

    /// Gmail's primary removal is Done; its Trash still moves the mail to Trash. Each row is
    /// resolved on its own, and rows with the same action go as one batch.
    func testTrashResolvesEachRowAndGroupsByAction() {
        let plan = MailSelectionPlan(listRole: nil, rows: [
            row("gmail", account: "g", primary: .archive),
            row("imap", account: "i", primary: .delete),
        ])
        XCTAssertEqual(plan.trashBatches.map(\.action), [.delete])
        XCTAssertEqual(plan.trashBatches.first?.ids, ["gmail", "imap"])
    }

    /// Bulk actions never ask, and erasing can't be undone: a row already in Trash drops out, and
    /// the Trash folder's bar has no Trash.
    func testNoBulkPermanentDelete() {
        let starred = MailSelectionPlan(listRole: nil, rows: [
            row("inbox", account: "a"), row("trashed", account: "a", role: .trash),
        ])
        XCTAssertEqual(starred.trashBatches.first?.ids, ["inbox"])
        XCTAssertFalse(starred.trashBatches.contains { $0.action == .deletePermanently })
        let trash = MailSelectionPlan(listRole: .trash, rows: [row("t1", account: "a", role: .trash)])
        XCTAssertFalse(trash.actions.contains(.trash))
        XCTAssertTrue(trash.trashBatches.isEmpty)
    }

    /// In Done or an archive folder the bar offers Not done; elsewhere Done skips rows already Done.
    func testDoneInArchiveIsNotDone() {
        let done = MailSelectionPlan(listRole: .archive, rows: [row("d1", account: "a", role: .archive)])
        XCTAssertTrue(done.actions.contains(.notDone))
        XCTAssertFalse(done.actions.contains(.done))
        XCTAssertEqual(done.notDoneIDs, ["d1"])
        let starred = MailSelectionPlan(listRole: nil, rows: [
            row("inbox", account: "a"), row("archived", account: "a", role: .archive),
        ])
        XCTAssertTrue(starred.actions.contains(.done))
        XCTAssertEqual(starred.doneIDs, ["inbox"])
    }

    /// Labels and folders are per account: across accounts the bar has neither.
    func testLabelAndMoveOnlyWithinOneAccount() {
        let one = MailSelectionPlan(listRole: nil, rows: [row("a1", account: "a"), row("a2", account: "a")])
        XCTAssertTrue(one.actions.contains(.label) && one.actions.contains(.move))
        let two = MailSelectionPlan(listRole: nil, rows: [row("a1", account: "a"), row("b1", account: "b")])
        XCTAssertFalse(two.actions.contains(.label))
        XCTAssertFalse(two.actions.contains(.move))
    }

    /// Not done skips a row this device can't change, as Trash does.
    func testNotDoneSkipsReadOnlyRows() {
        let readOnly = MailSelectionPlan.Row(id: "ro", accountID: AccountID("a"), context: MailActionContext(
            isUnread: false, isFlagged: false, allowsMutations: false, offersPermanentDelete: true,
            folderRole: .archive, primaryRemoval: .archive
        ))
        let plan = MailSelectionPlan(listRole: .archive, rows: [row("d1", account: "a", role: .archive), readOnly])
        XCTAssertEqual(plan.notDoneIDs, ["d1"])
    }

    /// A label tap waits until every chosen conversation's labels have loaded: otherwise what it
    /// changes, and what Undo puts back, would be guessed for the rest.
    func testLabelTapsWaitForEveryConversationsLabels() {
        XCTAssertTrue(MailLabelBatch.isReady([.empty, .empty]))
        XCTAssertFalse(MailLabelBatch.isReady([.empty, .loading]))
        XCTAssertFalse(MailLabelBatch.isReady([.loadFailed, .empty]))
    }

    /// The executor runs each action as the plan resolves it, through the shell's hooks: Done
    /// skips rows already Done, Trash goes per resolved action, Not done one batch per account's
    /// Inbox (named "Inbox"), Star or Unstar over all, and Remind Me, Label and Move hand every
    /// chosen conversation to the shell.
    func testTheExecutorRunsThePlansSteps() {
        let inbox = MailSelectionPlan(listRole: nil, rows: [
            row("g1", account: "g", primary: .archive, flagged: true),
            row("i1", account: "i", flagged: true),
            row("done", account: "i", role: .archive),
            row("trashed", account: "i", role: .trash),
        ])
        XCTAssertEqual(run(.done, inbox), ["archive g1,i1,trashed"])
        XCTAssertEqual(run(.trash, inbox), ["delete g1,i1,done"], "the row in Trash isn't erased")
        XCTAssertEqual(run(.star, inbox), ["flag g1,i1,done,trashed"], "not every one is starred")
        XCTAssertEqual(run(.remindMe, inbox), ["remind g1,i1,done,trashed"])
        XCTAssertEqual(run(.label, inbox), ["label g1,i1,done,trashed"], "Label is every chosen conversation's")
        XCTAssertEqual(run(.move, inbox), ["move g1,i1,done,trashed"])

        let done = MailSelectionPlan(listRole: .archive, rows: [
            row("a1", account: "a", role: .archive), row("b1", account: "b", role: .archive), row("a2", account: "a", role: .archive),
        ])
        XCTAssertEqual(run(.notDone, done), ["move(INBOX-a) a1,a2 Inbox notDone", "move(INBOX-b) b1 Inbox notDone"])
        XCTAssertEqual(run(.done, done), [], "nothing to mark Done")

        let starred = MailSelectionPlan(listRole: nil, rows: [row("s1", account: "a", flagged: true), row("s2", account: "a", flagged: true)])
        XCTAssertEqual(run(.star, starred), ["unflag s1,s2"])
        XCTAssertEqual(run(.trash, MailSelectionPlan(listRole: nil, rows: [])), [], "nothing chosen, nothing done")
    }

    private func run(_ action: MailSelectionAction, _ plan: MailSelectionPlan) -> [String] {
        var calls: [String] = []
        MailSelectionExecutor(
            batch: { mail, ids, folderName, isNotDone in
                let name: String = switch mail {
                case .move(let path): "move(\(path))"
                default: "\(mail)"
                }
                calls.append(([name, ids.joined(separator: ",")] + [folderName, isNotDone ? "notDone" : nil].compactMap { $0 })
                    .joined(separator: " "))
            },
            remindMe: { calls.append("remind " + $0.joined(separator: ",")) },
            label: { calls.append("label " + $0.joined(separator: ",")) },
            move: { calls.append("move " + $0.joined(separator: ",")) },
            inboxPath: { "INBOX-\($0.rawValue)" }
        ).perform(action, on: plan)
        return calls
    }
}

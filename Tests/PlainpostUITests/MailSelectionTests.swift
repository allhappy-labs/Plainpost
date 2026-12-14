import XCTest
import PlainpostCore
@testable import PlainpostUI

final class MailSelectionTests: XCTestCase {
    private let rows = ["a", "b", "c", "d", "e"]

    func testToggleAndExtendFromAnchor() {
        var selection = MailSelection()
        selection.toggle("b")
        XCTAssertEqual(selection.ids, ["b"])
        XCTAssertEqual(selection.anchor, "b")
        selection.extend(to: "d", orderedIDs: rows)
        XCTAssertEqual(selection.ids, ["b", "c", "d"])
        XCTAssertEqual(selection.anchor, "b", "the anchor stays where the range started")
        selection.toggle("b")
        XCTAssertEqual(selection.ids, ["c", "d"], "toggling a selected row takes it out")
    }

    /// ⇧K after ⇧J ⇧J shrinks the range back towards the anchor, as in a list.
    func testExtendingBackShrinksTheRange() {
        var selection = MailSelection()
        selection.toggle("b")
        selection.extend(to: "c", orderedIDs: rows)
        selection.extend(to: "d", orderedIDs: rows)
        selection.extend(to: "c", orderedIDs: rows)
        XCTAssertEqual(selection.ids, ["b", "c"])
        selection.extend(to: "a", orderedIDs: rows)
        XCTAssertEqual(selection.ids, ["a", "b"], "a range can run upward from the anchor")
    }

    /// A range keeps rows ⌘-clicked outside it.
    func testExtendKeepsRowsToggledOutsideTheRange() {
        var selection = MailSelection()
        selection.toggle("e")
        selection.toggle("a")
        selection.extend(to: "b", orderedIDs: rows)
        XCTAssertEqual(selection.ids, ["a", "b", "e"])
    }

    func testExtendWithoutAnchorSelectsTheRow() {
        var selection = MailSelection()
        selection.extend(to: "c", orderedIDs: rows)
        XCTAssertEqual(selection.ids, ["c"])
        XCTAssertEqual(selection.anchor, "c")
    }

    func testSelectAllAndClear() {
        var selection = MailSelection()
        selection.selectAll(rows)
        XCTAssertEqual(selection.ids, Set(rows))
        XCTAssertEqual(selection.ordered(in: rows), rows)
        XCTAssertFalse(selection.isEmpty)
        selection.clear()
        XCTAssertEqual(selection, MailSelection())
        XCTAssertTrue(selection.isEmpty)
    }

    func testReconcileDropsRemovedRows() {
        var selection = MailSelection()
        selection.toggle("b")
        selection.extend(to: "d", orderedIDs: rows)
        selection.reconcile(with: ["a", "c", "d", "e"])
        XCTAssertEqual(selection.ids, ["c", "d"])
        XCTAssertNil(selection.anchor, "the anchor row left the list")
        selection.reconcile(with: [])
        XCTAssertTrue(selection.isEmpty)
    }

    @MainActor
    private func mailbox() -> MailboxController {
        MailboxController(
            destination: .allInboxes, selectedMessageID: nil,
            navigation: MailboxWorkspaceNavigationState(initialContext: .mailbox(destination: .allInboxes))
        )
    }

    private func items(_ ids: [String]) -> [MailboxScrollItem] { MailboxScrollItemFactory.flat(messageIDs: ids) }

    /// Rows a sync took off the list leave the selection; another list starts with none.
    @MainActor
    func testMailboxReconcilesWhenRowsChangeAndClearsOnSwitch() {
        let mailbox = mailbox()
        mailbox.reportListRows(items(rows), isLoading: false)
        mailbox.selection.selectAll(rows)
        XCTAssertEqual(mailbox.selectedMessageIDs, Set(rows))
        mailbox.reportListRows(items(["a", "b", "c"]), isLoading: false)
        XCTAssertEqual(mailbox.selectedMessageIDs, ["a", "b", "c"], "rows gone after a sync leave the selection")

        mailbox.openStarred()
        XCTAssertTrue(mailbox.selection.isEmpty, "another list starts with nothing selected")
        mailbox.selection.toggle("a")
        mailbox.setDestination(.sent)
        XCTAssertTrue(mailbox.selection.isEmpty)
    }

    /// A reload that reports no rows for a moment, or reports while still loading, says nothing
    /// about what left: rows that leave that way and come back stay selected.
    @MainActor
    func testRowsThatLeaveAndComeBackKeepTheirSelection() {
        let mailbox = mailbox()
        mailbox.reportListRows(items(rows), isLoading: false)
        mailbox.selection.selectAll(["b", "d"])
        mailbox.reportListRows([], isLoading: false)
        XCTAssertEqual(mailbox.selectedMessageIDs, ["b", "d"], "an empty report changes nothing")
        mailbox.reportListRows(items(["a"]), isLoading: true)
        XCTAssertEqual(mailbox.selectedMessageIDs, ["b", "d"], "a report while loading changes nothing")
        mailbox.reportListRows(items(rows), isLoading: false)
        XCTAssertEqual(mailbox.selectedMessageIDs, ["b", "d"])
    }

    /// Undo brings rows back before the reprojected list reports them: a report from before
    /// doesn't drop them, and once they are listed again the usual rule holds.
    @MainActor
    func testRowsAnUndoRestoredSurviveAStaleReport() {
        let mailbox = mailbox()
        var restored = MailSelection()
        restored.selectAll(["b", "c"])
        mailbox.restoreSelection(restored)
        mailbox.reportListRows(items(["a", "d"]), isLoading: false)
        XCTAssertEqual(mailbox.selectedMessageIDs, ["b", "c"])
        mailbox.listReprojected()
        mailbox.reportListRows(items(["a", "b", "c"]), isLoading: false)
        mailbox.reportListRows(items(["a", "c"]), isLoading: false)
        XCTAssertEqual(mailbox.selectedMessageIDs, ["c"], "listed again, then gone: it leaves")
    }

    /// Restored rows wait only for the first report after the Undo's reprojection: one that
    /// still doesn't list them (another device took them) drops them.
    @MainActor
    func testRestoredRowsExpireAfterTheFirstReportFollowingTheReprojection() {
        let mailbox = mailbox()
        var restored = MailSelection()
        restored.selectAll(["b", "c"])
        mailbox.restoreSelection(restored)
        mailbox.reportListRows(items(["a"]), isLoading: false)
        XCTAssertEqual(mailbox.selectedMessageIDs, ["b", "c"], "a report from before the reprojection keeps them")
        mailbox.listReprojected()
        mailbox.reportListRows(items(["a", "b"]), isLoading: true)
        XCTAssertEqual(mailbox.selectedMessageIDs, ["b", "c"], "a loading report says nothing")
        mailbox.reportListRows(items(["a", "b"]), isLoading: false)
        XCTAssertEqual(mailbox.selectedMessageIDs, ["b"], "c never came back: it leaves")
    }

    /// An empty report changes nothing, unless the list says it has settled empty (loaded,
    /// no rows, no more pages): then nothing is left to select.
    @MainActor
    func testASettledEmptyListClearsTheSelection() {
        let mailbox = mailbox()
        mailbox.reportListRows(items(rows), isLoading: false)
        mailbox.selection.selectAll(["b", "d"])
        mailbox.reportListRows([], isLoading: false, settledEmpty: false)
        XCTAssertEqual(mailbox.selectedMessageIDs, ["b", "d"])
        mailbox.reportListRows([], isLoading: false, settledEmpty: true)
        XCTAssertTrue(mailbox.selection.isEmpty)
    }

    /// Actions, the bar's count and ⌘K act only on selected rows still on the list.
    func testOrderedKeepsOnlyListedRows() {
        var selection = MailSelection()
        selection.selectAll(["a", "b", "z"])
        XCTAssertEqual(selection.ordered(in: ["b", "a", "c"]), ["b", "a"])
        XCTAssertEqual(selection.ordered(in: []), [])
    }

    /// ⇧-click and ⌘-click start from the focused row when nothing is selected.
    @MainActor
    func testClicksStartFromTheFocusedRow() {
        let ordered = ["a", "b", "c", "d", "e", "f"]
        let mailbox = mailbox()
        mailbox.selectedMessageID = "b"
        mailbox.clickSelect("f", extending: true, orderedIDs: ordered)
        XCTAssertEqual(mailbox.selectedMessageIDs, ["b", "c", "d", "e", "f"])

        mailbox.clearSelection()
        mailbox.clickSelect("c", extending: false, orderedIDs: ordered)
        XCTAssertEqual(mailbox.selectedMessageIDs, ["b", "c"])

        mailbox.clearSelection()
        mailbox.clickSelect("b", extending: false, orderedIDs: ordered)
        XCTAssertEqual(mailbox.selectedMessageIDs, ["b"], "⌘-click on the focused row selects it once")
    }

    func testModifierClicksSelectOnlyWhereTheListSelects() {
        XCTAssertEqual(MailRowClick.resolve(command: true, shift: false, selects: true), .toggle)
        XCTAssertEqual(MailRowClick.resolve(command: false, shift: true, selects: true), .extend)
        XCTAssertEqual(MailRowClick.resolve(command: false, shift: false, selects: true), .open)
        XCTAssertEqual(MailRowClick.resolve(command: true, shift: false, selects: false), .open)
    }

    /// Opening a conversation (a click, ↩) clears the selection; in the reader the keys act on
    /// the open conversation and the bar gives way to the hints.
    @MainActor
    func testTheSelectionAppliesOnlyInTheList() {
        let mailbox = mailbox()
        let context = MailboxListContext.mailbox(destination: .allInboxes)
        mailbox.selection.selectAll(["a", "b"])
        mailbox.openMessage("a", from: context)
        XCTAssertTrue(mailbox.selection.isEmpty)

        XCTAssertTrue(MailSelectionRouting.actsOnSelection(inList: true, selectionIsEmpty: false))
        XCTAssertFalse(MailSelectionRouting.actsOnSelection(inList: false, selectionIsEmpty: false))
        XCTAssertFalse(MailSelectionRouting.actsOnSelection(inList: true, selectionIsEmpty: true))
        XCTAssertTrue(MailSelectionRouting.showsBar(route: .list(context), isMailbox: true, selectionIsEmpty: false))
        XCTAssertFalse(MailSelectionRouting.showsBar(
            route: .reader(messageID: "a", returnContext: context), isMailbox: true, selectionIsEmpty: false))
        XCTAssertFalse(MailSelectionRouting.showsBar(route: .list(context), isMailbox: false, selectionIsEmpty: false))
    }

    func testDeselectKeepsTheOtherRows() {
        var selection = MailSelection()
        selection.selectAll(rows)
        selection.deselect(["a", "b"])
        XCTAssertEqual(selection.ids, ["c", "d", "e"])
    }

}

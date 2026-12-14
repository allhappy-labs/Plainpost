import XCTest
@testable import PlainpostCore
@testable import PlainpostUI

final class ScheduledRowActionsStateTests: XCTestCase {
    private func row(canEdit: Bool = true, isSending: Bool = false, isConfirmed: Bool = true) -> ScheduledSendRow {
        ScheduledSendRow(jobID: isConfirmed ? "job-1" : "unconfirmed-drf_a", accountID: AccountID("acc"), draftID: DraftID("drf_a"),
                         recipients: "Ada", subject: "Plans", dueAt: Date(timeIntervalSince1970: 1_792_400_000),
                         isSending: isSending, canEdit: canEdit, isConfirmed: isConfirmed)
    }

    func testAConfirmedRowOffersEveryAction() {
        let state = ScheduledRowActionsState(row: row())
        XCTAssertEqual(state.actions, [.edit, .changeTime, .sendNow, .cancel])
        XCTAssertTrue(state.entries.allSatisfy(\.isEnabled))
    }

    func testAnUnconfirmedRowOffersOnlyReturnToDrafts() {
        let state = ScheduledRowActionsState(row: row(canEdit: false, isConfirmed: false))
        XCTAssertEqual(state.actions, [.returnToDrafts])
        XCTAssertTrue(state.isEnabled(.returnToDrafts))
        XCTAssertFalse(state.isEnabled(.cancel))
    }

    func testAMessageThatIsSendingCannotBeMovedSentOrCancelled() {
        let state = ScheduledRowActionsState(row: row(canEdit: false, isSending: true))
        XCTAssertEqual(state.actions, [.changeTime, .sendNow, .cancel], "a running job can't be edited")
        XCTAssertFalse(state.isEnabled(.changeTime))
        XCTAssertFalse(state.isEnabled(.sendNow))
        XCTAssertFalse(state.isEnabled(.cancel))
    }
}

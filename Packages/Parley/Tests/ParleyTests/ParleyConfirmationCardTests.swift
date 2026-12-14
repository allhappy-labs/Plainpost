@testable import Parley
import ParleyCore
import XCTest

final class ParleyConfirmationCardTests: XCTestCase {
    private let card = ParleyConfirmation(id: "c", title: "Archive 17?", detail: "", approveTitle: "Archive", cancelTitle: "Cancel", isDestructive: false)

    func testAReviewCardSaysHowManyAreSelected() {
        let view = ParleyConfirmationCard(confirmation: card, state: .pending, selection: .init(selected: 15, total: 17)) { _ in }
        XCTAssertEqual(view.selectionLabel, "15 of 17 selected")
        XCTAssertTrue(view.canApprove)
    }

    func testNothingSelectedCantBeApproved() {
        let view = ParleyConfirmationCard(confirmation: card, state: .pending, selection: .init(selected: 0, total: 17)) { _ in }
        XCTAssertFalse(view.canApprove)
    }

    /// Every email under review has gone: there is nothing to approve.
    func testNoEmailsLeftSaysSo() {
        let view = ParleyConfirmationCard(confirmation: card, state: .pending, selection: .init(selected: 0, total: 0)) { _ in }
        XCTAssertEqual(view.selectionLabel, "Nothing left to change.")
        XCTAssertFalse(view.canApprove)
    }

    func testAPlainCardHasNoSelection() {
        let view = ParleyConfirmationCard(confirmation: card, state: .pending) { _ in }
        XCTAssertNil(view.selectionLabel)
        XCTAssertTrue(view.canApprove)
    }

    /// A review card's title counts the messages ticked now, not the ones first proposed.
    func testTheTitleCountsTheTickedMessages() {
        var counted = card
        counted.countedTitle = ParleyCountedTitle(one: "Delete 1 message?", other: "Delete %d messages?")
        counted.reviewMessageIDs = ["a", "b", "c", "d", "e", "f", "g"]
        XCTAssertEqual(ParleyConfirmationCard(confirmation: counted, state: .pending, selection: .init(selected: 5, total: 7)) { _ in }.title,
                       "Delete 5 messages?")
        XCTAssertEqual(ParleyConfirmationCard(confirmation: counted, state: .pending, selection: .init(selected: 1, total: 7)) { _ in }.title,
                       "Delete 1 message?")
        // Once answered, the card counts what it was approved for.
        counted.reviewMessageIDs = ["a", "b", "c", "d", "e"]
        XCTAssertEqual(ParleyConfirmationCard(confirmation: counted, state: .approved) { _ in }.title, "Delete 5 messages?")
        XCTAssertEqual(ParleyConfirmationCard(confirmation: card, state: .pending) { _ in }.title, "Archive 17?")
    }
}

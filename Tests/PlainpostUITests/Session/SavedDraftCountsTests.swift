import XCTest
import PlainpostCore
@testable import PlainpostUI

/// The drawer's Drafts and Not Sent counts and the Not Sent filter, as both apps read them.
final class SavedDraftCountsTests: XCTestCase {
    private func draft(_ id: String, account: String) -> Draft {
        Draft(id: DraftID(id), accountID: AccountID(account), from: EmailAddress("me@x.test"),
              to: [EmailAddress("ada@x.test")], cc: [], bcc: [], subject: "Plans", bodyPlain: "Hi",
              createdBy: "local-user", aiGenerated: false, sourceThreadID: nil)
    }

    func testCountsCoverTheDrawersScope() {
        let saved: [(draft: Draft, problem: DraftSendProblem?)] = [
            (draft("a1", account: "a"), nil),
            (draft("a2", account: "a"), .notSent(reason: nil)),
            (draft("b1", account: "b"), .mayHaveBeenSent),
            (draft("b2", account: "b"), nil),
            (draft("b3", account: "b"), .notSent(reason: "Refused"))
        ]
        XCTAssertEqual(SavedDraftCounts(saved, scope: .all), SavedDraftCounts(saved: 5, notSent: 3))
        XCTAssertEqual(SavedDraftCounts(saved, scope: .account(AccountID("a"))), SavedDraftCounts(saved: 2, notSent: 1))
        XCTAssertEqual(SavedDraftCounts(saved, scope: .account(AccountID("b"))), SavedDraftCounts(saved: 3, notSent: 2))
        XCTAssertEqual(SavedDraftCounts.inScope(saved, scope: .account(AccountID("a"))).map(\.draft.id.rawValue), ["a1", "a2"])
    }

    /// Not Sent sticks only while the list shows it: ⌘K Go to Drafts (a Drafts row) or any other
    /// destination shows every draft again.
    func testNotSentEndsOnAnyOtherWayToTheList() {
        var filter = SavedDraftsFilter()
        filter.select(.notSent)
        XCTAssertTrue(filter.notSentOnly)
        filter.destinationChanged(to: .drafts)
        XCTAssertTrue(filter.notSentOnly, "still Drafts, still Not Sent")
        filter.select(.destination(.drafts))
        XCTAssertFalse(filter.notSentOnly, "Go to Drafts from Not Sent lists every draft")

        filter.select(.notSent)
        filter.destinationChanged(to: .allInboxes)
        XCTAssertFalse(filter.notSentOnly)
        filter.destinationChanged(to: .drafts)
        XCTAssertFalse(filter.notSentOnly, "back to Drafts some other way isn't Not Sent")
    }
}

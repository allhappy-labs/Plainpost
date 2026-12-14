import XCTest
@testable import PlainpostCore
@testable import PlainpostUI

/// Search beside the Mac's context column (round 9): the column shows over results, its Scope
/// chip names what the search covers, and a returned reminder's mark ends the chips' slot.
final class MailSearchContextColumnTests: XCTestCase {
    func testTheColumnShowsOverResultsOnly() {
        XCTAssertTrue(MailContextColumn.searchShowsResults(.results(hasMore: false)))
        XCTAssertTrue(MailContextColumn.searchShowsResults(.results(hasMore: true)))
        // Kept results while the next search runs keep the column, so it doesn't flicker.
        XCTAssertTrue(MailContextColumn.searchShowsResults(.searching(retainingResults: true)))
        for state: MailSearchViewState in [
            .initial, .suggesting, .searching(retainingResults: false), .empty, .invalid("x"), .rebuilding, .unavailable,
        ] {
            XCTAssertFalse(MailContextColumn.searchShowsResults(state), "\(state)")
        }
        // Search with results counts as mail for the column's width rule.
        XCTAssertTrue(MailContextColumn.fits(mailShown: MailContextColumn.searchShowsResults(.results(hasMore: false)),
                                             workAreaWidth: 1388))
    }

    func testScopeChipNamesWhatTheSearchCovers() {
        let work = MailSearchAccount(id: AccountID("a"), displayName: "Work", email: "a@example.com")
        let home = MailSearchAccount(id: AccountID("b"), displayName: "Home", email: "b@example.com")
        let archive = MailSearchMailbox(id: MailboxID("archive"), accountID: AccountID("a"), displayName: "Archive")
        func title(_ accounts: [AccountID], _ mailboxes: [MailboxID]) -> String {
            MailSearchPresentation.scopeChipTitle(
                MailSearchSelectionScope(accountIDs: accounts, mailboxIDs: mailboxes),
                accounts: [work, home], mailboxes: [archive]
            )
        }
        XCTAssertEqual(title([], []), "Scope: All mail")
        XCTAssertEqual(title([AccountID("b")], []), "Scope: Home")
        XCTAssertEqual(title([], [MailboxID("archive")]), "Scope: Archive")
        XCTAssertEqual(title([AccountID("a"), AccountID("b")], []), "Scope: 2 selected")
    }

    func testReminderMarkEndsTheChipSlotOnTheMacWideRow() {
        #if os(macOS)
        XCTAssertTrue(MailboxRowReminderPlacement.inChipSlot(.wide))
        XCTAssertFalse(MailboxRowReminderPlacement.inChipSlot(.narrow))
        #else
        XCTAssertFalse(MailboxRowReminderPlacement.inChipSlot(.wide))
        #endif
    }
}

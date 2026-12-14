import Foundation
import PlainpostCore
import XCTest
@testable import PlainpostUI

/// #102: the Sync Node took a Gmail app password, but this device couldn't keep it. The move or Sign In Again stands
/// and both apps say what this device couldn't do, through the shared models the iPhone's and the Mac's hosts feed.
@MainActor
final class NodeAppPasswordNotKeptTests: XCTestCase {
    private let pat = SyncNodeAccountMoveModel.Account(id: AccountID("pat"), email: "pat@gmail.com", kind: .gmail)
    private let message = "This Mac couldn’t keep the app password for pat@gmail.com, so it can’t sync it while your server is away."

    /// The move landed (moved, or waiting for the Node) and its result says what wasn't kept here.
    func testAMoveThatWasntKeptHereLandsAndSaysWhy() async {
        for pending in [false, true] {
            let model = SyncNodeAccountMoveModel { _ in .notKeptHere(switchPending: pending, self.message, code: "vault_locked") }
            model.refresh(directAccounts: [pat])
            await model.moveOne(pat.id)
            XCTAssertEqual(model.results.map(\.outcome.landed), [pending ? .switchPending : .moved])
            XCTAssertEqual(model.results.first?.outcome.notKeptHereMessage, message)
            XCTAssertEqual(model.summaryTitle, "Moved pat@gmail.com", "it moved")
            if pending {
                XCTAssertEqual(model.pendingSwitches[pat.id], .waiting)
            } else {
                XCTAssertTrue(model.directAccounts.isEmpty, "a moved account is no longer offered")
            }
        }
        XCTAssertNil(SyncNodeAccountMoveModel.Outcome.moved.notKeptHereMessage)
        XCTAssertEqual(SyncNodeAccountMoveModel.Outcome.failed("x").landed, .failed("x"))
    }

    /// Sign In Again: the Node is signed in again, so its list is read again; the outcome keeps the words.
    func testSignInAgainThatWasntKeptHereStillReadsTheNodesList() async {
        let reads = Counter()
        let nodeAccounts = SyncNodeAccountsModel(rows: []) { await reads.bump(); return [] }
        let model = SyncNodeSignInAgainModel { _, _ in .signedInNotKeptHere(self.message, code: nil) }
        await model.signInAgain("pat@gmail.com", appPassword: "abcdefghijklmnop", nodeAccounts: nodeAccounts)
        XCTAssertEqual(model.outcome(for: "pat@gmail.com"), .signedInNotKeptHere(message, code: nil))
        XCTAssertEqual(model.outcome(for: "pat@gmail.com")?.isSignedIn, true)
        let count = await reads.value
        XCTAssertEqual(count, 1)
        XCTAssertEqual(SyncNodeSignInAgainModel.Outcome.failed("no").isSignedIn, false)
    }

    /// Plainpost Sync's checklist: the Gmail row is connected, remembered as an app-password account, and carries the
    /// words for the row's warning.
    func testTheChecklistRowIsConnectedAndCarriesTheWarning() async {
        final class Journal: PlainpostSyncJournalStoring, @unchecked Sendable {
            var value = PlainpostSyncJournal()
            func load() -> PlainpostSyncJournal { value }
            func save(_ journal: PlainpostSyncJournal) { value = journal }
        }
        let journal = Journal()
        let moves = SyncNodeAccountMoveModel { _ in .appPasswordRequired }
        moves.moveWithAppPassword = { _, _ in .notKeptHere(switchPending: false, self.message) }
        moves.refresh(directAccounts: [pat])
        let checklist = PlainpostSyncChecklistModel(moves: moves, connectCalendar: nil, journal: journal)
        await checklist.connectSelected()
        await checklist.submitAppPassword("abcd efgh ijkl mnop", for: pat.id)
        let row = checklist.rows.first { $0.id == pat.id }
        XCTAssertEqual(row?.state, .connected)
        XCTAssertEqual(row?.notKeptHere, message)
        XCTAssertEqual(journal.value.appPasswordAccounts, ["pat@gmail.com"])
        XCTAssertTrue(checklist.isSettled)
    }
}

private actor Counter {
    private(set) var value = 0
    func bump() { value += 1 }
}

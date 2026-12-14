import Foundation
@testable import PlainpostAccountProtocol
import XCTest

final class NotificationMailFilterTests: XCTestCase {
    private let record = NotificationMailFilterRecord(
        policyByAddress: ["me@example.test": .important, "quiet@example.test": .none, "loud@example.test": .all,
                          "janedoe@gmail.com": .none],
        claimingCategories: ["newsletter", "notification", "unknown"],
        pinnedImportant: ["news@list.example.test"],
        pinnedElsewhere: ["ada@example.test"]
    )

    private func facts(
        account: String = "me@example.test", from: String, subject: String = "Hello", listUnsubscribe: Bool = false
    ) -> NotificationMailFilter.Facts {
        NotificationMailFilter.Facts(accountAddress: account, fromAddress: from, subject: subject, preview: "", listUnsubscribe: listUnsubscribe)
    }

    func testNewsletterIsSilentUnderImportant() {
        XCTAssertFalse(NotificationMailFilter.shouldAlert(facts(from: "weekly@digest.example.test", listUnsubscribe: true), record: record))
    }

    func testPersonIsAlertUnderImportant() {
        XCTAssertTrue(NotificationMailFilter.shouldAlert(facts(from: "grace.hopper@example.test"), record: record))
    }

    func testPinnedSenderAlerts() {
        XCTAssertTrue(NotificationMailFilter.shouldAlert(facts(from: "News@List.example.test", listUnsubscribe: true), record: record))
    }

    func testPinnedElsewhereIsSilent() {
        XCTAssertFalse(NotificationMailFilter.shouldAlert(facts(from: "Ada <ada@example.test>"), record: record))
    }

    func testNoneIsSilent() {
        XCTAssertFalse(NotificationMailFilter.shouldAlert(facts(account: "quiet@example.test", from: "grace.hopper@example.test"), record: record))
    }

    func testAllAlerts() {
        XCTAssertTrue(NotificationMailFilter.shouldAlert(facts(account: "loud@example.test", from: "weekly@digest.example.test", listUnsubscribe: true), record: record))
    }

    /// Each account carries its own splits and pins: a category one account's split takes out
    /// of Important still alerts for another account that has no such split.
    func testCategoriesAndPinsArePerAccount() {
        let record = NotificationMailFilterRecord(accounts: [
            "work@example.test": .init(policy: .important, claimingCategories: ["newsletter"], pinnedImportant: [], pinnedElsewhere: ["ada@example.test"]),
            "home@example.test": .init(policy: .important, claimingCategories: [], pinnedImportant: [], pinnedElsewhere: []),
        ])
        let newsletter = { (account: String) in
            self.facts(account: account, from: "weekly@digest.example.test", listUnsubscribe: true)
        }
        XCTAssertFalse(NotificationMailFilter.shouldAlert(newsletter("work@example.test"), record: record))
        XCTAssertTrue(NotificationMailFilter.shouldAlert(newsletter("home@example.test"), record: record))
        XCTAssertFalse(NotificationMailFilter.shouldAlert(facts(account: "work@example.test", from: "ada@example.test"), record: record))
        XCTAssertTrue(NotificationMailFilter.shouldAlert(facts(account: "home@example.test", from: "ada@example.test"), record: record))
    }

    func testCorruptFilterRecordAlerts() throws {
        XCTAssertNil(try? JSONDecoder().decode(NotificationMailFilterRecord.self, from: Data("{\"policyByAddress\":4}".utf8)))
        XCTAssertTrue(NotificationMailFilter.shouldAlert(facts(from: "weekly@digest.example.test", listUnsubscribe: true), record: nil))
    }

    func testUnknownAccountAlerts() {
        XCTAssertTrue(NotificationMailFilter.shouldAlert(facts(account: "other@example.test", from: "weekly@digest.example.test", listUnsubscribe: true), record: record))
        // A Generic mailbox's push carries no account: it alerts.
        XCTAssertTrue(NotificationMailFilter.shouldAlert(facts(account: "", from: ""), record: record))
    }

    /// The rules call many people unknown; a split claiming unknown mail still lets it alert.
    func testUnknownCategoryAlertsUnderImportant() {
        XCTAssertTrue(NotificationMailFilter.shouldAlert(facts(from: "john1985@example.test"), record: record))
    }

    /// The Node sends the address as stored; the policy is keyed by its canonical form.
    func testAccountAddressesCompareCanonically() {
        XCTAssertFalse(NotificationMailFilter.shouldAlert(facts(account: "Jane.Doe+work@googlemail.com", from: "grace.hopper@example.test"), record: record))
        XCTAssertEqual(NotificationMailFilter.canonical("J.Doe+x@Gmail.com"), "jdoe@gmail.com")
        XCTAssertEqual(NotificationMailFilter.canonical("First.Last+tag@example.test"), "first.last+tag@example.test")
    }

    func testRecordRoundTripsThroughJSON() throws {
        XCTAssertEqual(try JSONDecoder().decode(NotificationMailFilterRecord.self, from: JSONEncoder().encode(record)), record)
    }

    /// A conversation the user wrote in is Important ahead of every split on the Mac. The push
    /// can't tell, so a reply or a forward alerts.
    func testARepliedOrForwardedSubjectAlertsUnderImportant() {
        for subject in ["Re: Weekly digest", "  RE:Weekly digest", "Fwd: digest", "fw: digest", "AW: digest", "WG: digest", "Sv: digest", "VS: digest"] {
            XCTAssertTrue(NotificationMailFilter.shouldAlert(facts(from: "weekly@digest.example.test", subject: subject, listUnsubscribe: true), record: record), subject)
        }
        XCTAssertFalse(NotificationMailFilter.shouldAlert(facts(from: "weekly@digest.example.test", subject: "Reading list", listUnsubscribe: true), record: record),
                       "a word that starts like a prefix isn't one")
    }

    /// A sender pinned to a split still decides first, as on the Mac.
    func testAPinnedElsewhereReplyStaysSilent() {
        XCTAssertFalse(NotificationMailFilter.shouldAlert(facts(from: "ada@example.test", subject: "Re: notes"), record: record))
    }
}

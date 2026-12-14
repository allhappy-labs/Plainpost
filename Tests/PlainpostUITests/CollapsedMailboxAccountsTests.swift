import PlainpostCore
@testable import PlainpostUI
import SwiftUI
import XCTest

final class CollapsedMailboxAccountsTests: XCTestCase {
    func testCollapsedAccountsSurviveARestartThroughTheAppsDefaults() {
        let suite = "CollapsedMailboxAccountsTests"
        let defaults = UserDefaults(suiteName: suite)!
        defaults.removePersistentDomain(forName: suite)
        defer { defaults.removePersistentDomain(forName: suite) }

        var collapsed = AppStorage(wrappedValue: CollapsedMailboxAccounts(), CollapsedMailboxAccounts.storageKey,
                                   store: defaults)
        collapsed.wrappedValue.toggle(AccountID("work"))
        collapsed.wrappedValue.toggle(AccountID("home"))
        collapsed.wrappedValue.toggle(AccountID("home"))

        // A fresh launch reads the same key.
        let relaunched = AppStorage(wrappedValue: CollapsedMailboxAccounts(), CollapsedMailboxAccounts.storageKey,
                                    store: defaults)
        XCTAssertTrue(relaunched.wrappedValue.contains(AccountID("work")))
        XCTAssertFalse(relaunched.wrappedValue.contains(AccountID("home")))
    }

    func testRawValueRoundTripsAndStartsExpanded() {
        var collapsed = CollapsedMailboxAccounts()
        XCTAssertEqual(collapsed.rawValue, "")
        XCTAssertFalse(CollapsedMailboxAccounts(rawValue: "").contains(AccountID("")))
        collapsed.setCollapsed(true, for: AccountID("b"))
        collapsed.setCollapsed(true, for: AccountID("a"))
        XCTAssertEqual(collapsed.rawValue, "a\nb")
        XCTAssertEqual(CollapsedMailboxAccounts(rawValue: collapsed.rawValue), collapsed)
        collapsed.setCollapsed(false, for: AccountID("a"))
        XCTAssertEqual(collapsed.ids, [AccountID("b")])
    }
}

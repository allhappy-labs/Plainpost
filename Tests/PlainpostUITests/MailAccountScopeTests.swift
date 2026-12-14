import PlainpostCore
@_spi(DesignPreview) @testable import PlainpostUI
import XCTest

/// The account the Mac drawer is scoped to, as a window restores it and the ⌃0-⌃9 shortcuts
/// choose it.
final class MailAccountScopeTests: XCTestCase {
    func testRawValueRoundTrip() {
        let id = AccountID(rawValue: "a1")
        XCTAssertEqual(MailAccountScope(rawValue: MailAccountScope.account(id).rawValue), .account(id))
        XCTAssertEqual(MailAccountScope(rawValue: "all"), .all)
        XCTAssertEqual(MailAccountScope.account(id).rawValue, "account:a1")
        XCTAssertNil(MailAccountScope(rawValue: "account:"))
        XCTAssertNil(MailAccountScope(rawValue: "nonsense"))
    }

    func testMissingAccountFallsBackToAll() {
        XCTAssertEqual(MailAccountScope.resolve(rawValue: "account:gone", accounts: [AccountID(rawValue: "a1")]), .all)
        XCTAssertEqual(MailAccountScope.resolve(rawValue: nil, accounts: [AccountID(rawValue: "a1")]), .all)
        XCTAssertEqual(MailAccountScope.resolve(rawValue: "garbage", accounts: [AccountID(rawValue: "a1")]), .all)
        XCTAssertEqual(MailAccountScope.resolve(rawValue: "account:a1", accounts: [AccountID(rawValue: "a1")]),
                       .account(AccountID(rawValue: "a1")))
    }

    func testShortcutBeyondAccountCountIsIgnored() {
        let ids = ["a", "b", "c"].map(AccountID.init(rawValue:))
        XCTAssertNil(MailAccountScope.forShortcut(7, accounts: ids))
        XCTAssertNil(MailAccountScope.forShortcut(4, accounts: ids))
        XCTAssertEqual(MailAccountScope.forShortcut(2, accounts: ids), .account(ids[1]))
        XCTAssertEqual(MailAccountScope.forShortcut(3, accounts: ids), .account(ids[2]))
        XCTAssertEqual(MailAccountScope.forShortcut(0, accounts: ids), .all)
        XCTAssertNil(MailAccountScope.forShortcut(-1, accounts: ids))
    }

    func testOnlyAnAccountScopeNamesAnAccount() {
        XCTAssertNil(MailAccountScope.all.accountID)
        XCTAssertEqual(MailAccountScope.account(AccountID("a1")).accountID, AccountID("a1"))
    }
}

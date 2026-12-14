@testable import PlainpostUI
import XCTest

/// Settings on the iPhone, in an iOS host: the Mac sidebar's order, accounts first.
final class MobileSettingsParityTests: XCTestCase {
    func testIPhoneSettingsOrder() {
        XCTAssertEqual(PlainpostSettingsGroup.accounts.sections, [], "the accounts are rows, listed first")
        XCTAssertEqual(
            PlainpostSettingsGroup.allCases.flatMap(\.sections),
            [.general, .inbox, .ai, .signatures, .snippets, .rulesLabels, .privacy, .syncNode, .calendars, .advanced]
        )
    }
}

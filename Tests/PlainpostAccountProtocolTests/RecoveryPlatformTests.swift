import Foundation
import XCTest
@testable import PlainpostAccountProtocol

final class RecoveryPlatformTests: XCTestCase {
    func testARecoveryKeysUseHasItsOwnKindAndWords() {
        XCTAssertEqual(PlainpostNotificationKind.recoveryKeyUsed.rawValue, 7)
        XCTAssertEqual(PlainpostNotificationKind.recoveryKeyUsed.wireName, "recovery_key_used")
        XCTAssertFalse(PlainpostNotificationKind.recoveryKeyUsed.genericText.contains("erase"))
        XCTAssertTrue(PlainpostNotificationKind.recoveryKeyUsed.alwaysDelivered)
        XCTAssertEqual(PlainpostNotificationKind.recoveryKeyUsed.categoryIdentifier, PlainpostNotificationKind.serviceNotice.categoryIdentifier)
    }

    func testAccountPlatformDecodesRecovery() throws {
        XCTAssertEqual(AccountPlatform(rawValue: "recovery"), .recovery)
        XCTAssertFalse(AccountPlatform.recovery.isDevice)
        XCTAssertFalse(AccountPlatform.syncNode.isDevice)
        XCTAssertTrue(AccountPlatform.macos.isDevice)
        XCTAssertTrue(AccountPlatform.ios.isDevice)
    }

}

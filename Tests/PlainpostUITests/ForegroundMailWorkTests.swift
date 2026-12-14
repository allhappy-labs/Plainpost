import XCTest
@testable import PlainpostUI

/// What runs while the app is in the foreground.
final class ForegroundMailWorkTests: XCTestCase {
    /// A phone with no mail account yet (it kept its Sync Node membership through a reinstall or a store reset) runs
    /// its Sync Node mail: that client's first pass is what brings the accounts in.
    func testTheSyncNodeMailRunsBeforeTheDeviceHasAMailAccount() {
        XCTAssertTrue(ForegroundMailWork.runsNodeMail(isActive: true, readOnly: false))
        XCTAssertFalse(ForegroundMailWork.runsDirectSync(isActive: true, hasMailAccounts: false, readOnly: false),
                       "no Direct sync without accounts")
        XCTAssertTrue(ForegroundMailWork.runsDirectSync(isActive: true, hasMailAccounts: true, readOnly: false))
    }

    /// In the background, read-only, or with sync turned off for a test, neither runs.
    func testNothingRunsInactiveReadOnlyOrSkipped() {
        XCTAssertFalse(ForegroundMailWork.runsNodeMail(isActive: false, readOnly: false))
        XCTAssertFalse(ForegroundMailWork.runsNodeMail(isActive: true, readOnly: true))
        XCTAssertFalse(ForegroundMailWork.runsNodeMail(isActive: true, readOnly: false, skipsSync: true))
        XCTAssertFalse(ForegroundMailWork.runsDirectSync(isActive: false, hasMailAccounts: true, readOnly: false))
    }
}

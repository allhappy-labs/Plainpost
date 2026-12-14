import XCTest
@testable import PlainpostCore
@testable import PlainpostUI

final class MessageRowActionSurfaceRemindTests: XCTestCase {
    func testTheMacRowMenuOffersRemindMeAfterFlag() throws {
        let actions = MessageRowActionSurface.standard.contextMenuActions
        let flag = try XCTUnwrap(actions.firstIndex(of: .flag))
        XCTAssertEqual(actions.firstIndex(of: .snooze), flag + 1)
    }

    @MainActor
    func testTheRowEntryIsTheMessageMenusEntry() throws {
        XCTAssertTrue(MessageMenuModel.remindEntry(allowsMutations: true).isEnabled, "the Mac: every account")
        XCTAssertEqual(MessageMenuModel.remindEntry(allowsMutations: false).disabledReason, MessageMenuModel.readOnlyReason)
    }
}

import XCTest
import PlainpostCore
@testable import PlainpostAccounts

/// The Mac service sends a Microsoft setup refusal as a code; the app rebuilds the error setup
/// threw, so the shared setup copy is the iPhone's.
final class MicrosoftSetupFailureTests: XCTestCase {
    func testEveryFailureRebuildsTheErrorItCameFrom() {
        for failure in MicrosoftSetupFailure.allCases {
            XCTAssertEqual(MicrosoftSetupFailure(error: failure.error), failure)
        }
    }

    func testSendingAndIMAPRefusalsStayApart() {
        XCTAssertEqual(MicrosoftSetupFailure(error: MicrosoftAccountSetupError.incompatibleMailbox(
            service: MicrosoftAccountSetupError.sendingService)), .sendingRefused)
        XCTAssertEqual(MicrosoftSetupFailure(error: MicrosoftAccountSetupError.incompatibleMailbox(service: "IMAP")), .imapRefused)
    }

    func testOtherErrorsAndCleanupStayUncarried() {
        XCTAssertNil(MicrosoftSetupFailure(error: MicrosoftAccountSetupError.cleanupFailed(accountID: AccountID("a"))))
        XCTAssertNil(MicrosoftSetupFailure(error: MicrosoftOAuthError.unavailable))
        XCTAssertNil(MicrosoftSetupFailure(error: CancellationError()))
    }
}

import XCTest
@testable import PlainpostUI

@MainActor
final class ComposeAISessionTests: XCTestCase {
    func testTheSessionsMenuWritesInItsComposerAndWaitsForTheRuntimesAI() async {
        let session = MailSession.make()
        XCTAssertTrue(session.composeAIMenu.composer === session.composer)
        session.composeAIMenu.refresh()
        XCTAssertFalse(session.composeAIMenu.isVisible, "hidden until the runtime connects AI")

        _ = await session.compose.request(.new)
        XCTAssertFalse(session.composeAIMenu.showsDraftReply, "a new message has nothing to reply to")
    }
}

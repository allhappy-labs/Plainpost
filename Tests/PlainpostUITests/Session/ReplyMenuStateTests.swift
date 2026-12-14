import XCTest
@testable import PlainpostUI

/// A conversation's Reply menu on iPhone, and the Mac's reply controls: Reply, Reply All and
/// Forward, and Draft Reply with AI, which answers the newest message sent to the user.
final class ReplyMenuStateTests: XCTestCase {
    func testHiddenWhenAIIsUnavailable() {
        let menu = ReplyMenuState(allowsMutations: true, hasThread: true, aiReplyAvailable: false, aiReplySourceMessageID: "m1")
        XCTAssertFalse(menu.showsDraftReplyWithAI)
        XCTAssertFalse(menu.allowsDraftReplyWithAI)
        XCTAssertTrue(menu.allowsReplies)
    }

    func testHiddenForReadOnlyMail() {
        let menu = ReplyMenuState(allowsMutations: false, hasThread: true, aiReplyAvailable: true, aiReplySourceMessageID: "m1")
        XCTAssertFalse(menu.allowsReplies)
        XCTAssertFalse(menu.showsDraftReplyWithAI)
    }

    func testShownButDisabledWhileTheThreadLoads() {
        let menu = ReplyMenuState(allowsMutations: true, hasThread: false, aiReplyAvailable: true, aiReplySourceMessageID: nil)
        XCTAssertTrue(menu.showsDraftReplyWithAI)
        XCTAssertFalse(menu.allowsDraftReplyWithAI)
        XCTAssertTrue(menu.allowsReplies, "Reply needs only the message ID")
    }

    func testHiddenWhenTheConversationHasNoIncomingMessage() {
        let menu = ReplyMenuState(allowsMutations: true, hasThread: true, aiReplyAvailable: true, aiReplySourceMessageID: nil)
        XCTAssertFalse(menu.showsDraftReplyWithAI)
    }

    func testEnabledWithAnIncomingMessage() {
        let menu = ReplyMenuState(allowsMutations: true, hasThread: true, aiReplyAvailable: true, aiReplySourceMessageID: "m1")
        XCTAssertTrue(menu.showsDraftReplyWithAI)
        XCTAssertTrue(menu.allowsDraftReplyWithAI)
    }
}

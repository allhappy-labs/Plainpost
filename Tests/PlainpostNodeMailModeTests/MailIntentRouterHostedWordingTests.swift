import Foundation
import XCTest
import PlainpostCore

/// The Node refusals Swift still words follow this process's wording (P1-6 fix round 1, I4).
final class MailIntentRouterHostedWordingTests: XCTestCase {
    private static func texts() -> [String] {
        [MailIntentRouterRefusal.genericMessage, MailIntentRouterRefusal.sendLaterStillSavingMessage]
    }

    func testRouterRefusalsSayPlainpostSyncToHostedUsers() {
        let previous = PlainpostNodeWording.process
        PlainpostNodeWording.process = .hosted
        defer { PlainpostNodeWording.process = previous }
        for text in Self.texts() { XCTAssertFalse(text.localizedCaseInsensitiveContains("Node"), text) }
    }

    func testSelfHostRouterRefusalsAreUnchanged() {
        XCTAssertEqual(PlainpostNodeWording.process, .selfHost)
        XCTAssertEqual(Self.texts(), [
            "Your server didn’t make this change. Try again; if it keeps happening, update your server.",
            "Your own server is still saving this message. Try again in a moment.",
        ])
    }
}

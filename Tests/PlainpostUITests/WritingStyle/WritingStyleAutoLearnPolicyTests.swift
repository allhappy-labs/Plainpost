import Foundation
import XCTest
import PlainpostCore
@testable import PlainpostUI

final class WritingStyleAutoLearnPolicyTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_000_000)

    private func state(disabled: Bool = false, attempt: Date? = nil, nodeChecked: Bool = false) -> WritingStyleState {
        WritingStyleState(autoLearnDisabled: disabled, lastAutomaticAttemptAt: attempt, nodeChecked: nodeChecked, lastFailure: nil)
    }

    private func should(
        hasStyle: Bool = false, state: WritingStyleState? = nil, isNodeUser: Bool = false,
        provider: String = "openrouter", platform: WritingStylePlatform = .mac, isRunning: Bool = false
    ) -> Bool {
        WritingStyleAutoLearnPolicy.shouldLearn(
            hasStyle: hasStyle, state: state ?? self.state(), isNodeUser: isNodeUser, providerID: provider,
            platform: platform, isRunning: isRunning, now: now
        )
    }

    func testNeverWhenAStyleExists() {
        XCTAssertFalse(should(hasStyle: true))
    }

    func testNodeUsersWaitForTheFirstPull() {
        XCTAssertFalse(should(state: state(nodeChecked: false), isNodeUser: true))
        XCTAssertTrue(should(state: state(nodeChecked: true), isNodeUser: true))
        XCTAssertTrue(should(state: state(nodeChecked: false), isNodeUser: false))
    }

    func testOpenRouterLearnsOnAnyDevice() {
        XCTAssertTrue(should(provider: "openrouter", platform: .mac))
        XCTAssertTrue(should(provider: "openrouter", platform: .iPhone))
        XCTAssertTrue(should(provider: "anthropic", platform: .iPhone))
        XCTAssertTrue(should(provider: "openai", platform: .iPhone))
    }

    func testTheMacLearnsWithAnyProvider() {
        XCTAssertTrue(should(provider: "foundation", platform: .mac))
        XCTAssertTrue(should(provider: "ollama", platform: .mac))
    }

    func testTheIPhoneOnDeviceModelNeverLearnsAutomatically() {
        XCTAssertFalse(should(provider: "foundation", platform: .iPhone))
    }

    func testAClearedStyleStopsAutomaticLearning() {
        XCTAssertFalse(should(state: state(disabled: true)))
    }

    func testAFailedRunRetriesAtMostOnceADay() {
        XCTAssertFalse(should(state: state(attempt: now.addingTimeInterval(-23 * 3_600))))
        XCTAssertTrue(should(state: state(attempt: now.addingTimeInterval(-25 * 3_600))))
    }

    func testDisabledProviderNeverLearns() {
        XCTAssertFalse(should(provider: "disabled"))
    }

    func testNotWhileARunIsActive() {
        XCTAssertFalse(should(isRunning: true))
    }
}

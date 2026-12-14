import PlainpostCore
import XCTest

final class AIProviderFailureTests: XCTestCase {
    func testEveryFailureRoundTripsThroughItsMessage() {
        for failure in AIProviderFailure.allCases {
            XCTAssertEqual(AIProviderFailure(message: failure.message), failure)
        }
        XCTAssertEqual(Set(AIProviderFailure.allCases.map(\.message)).count, AIProviderFailure.allCases.count)
    }

    func testUnrelatedTextIsNotAnAIFailure() {
        XCTAssertNil(AIProviderFailure(message: "Mail credentials are unavailable. Unlock the Keychain and retry the sync."))
        XCTAssertNil(AIProviderFailure(message: ""))
    }

    func testOnlyTransientFailuresAreRetryable() {
        let retryable = AIProviderFailure.allCases.filter { !$0.isPermanent }
        // An empty reply is often a flaky upstream; the next attempt usually answers.
        XCTAssertEqual(Set(retryable), [.rateLimited, .unreachable, .upstreamFailed, .emptyReply])
    }

    func testCodesStayClearOfMailActionRefusals() {
        let refusalCodes = Set(MailActionRefusal.allCases.map(\.rawValue))
        for failure in AIProviderFailure.allCases {
            XCTAssertFalse(refusalCodes.contains(failure.rawValue))
            XCTAssertGreaterThan(failure.rawValue, 100)
        }
    }
}

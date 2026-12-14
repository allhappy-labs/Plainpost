import PlainpostCore
import PlainpostProtocolTypes
import XCTest

/// The apps' side of feature availability (CR-8): the core decides (`FeatureAvailability`; the truth table is
/// feature-availability-v1, read through the core by `FeatureAvailabilityBridgeVectorTests`), and Swift only names
/// the features and reads the answer.
final class SyncNodeFeatureAvailabilityTests: XCTestCase {
    func testCapabilityStringsMatchTheContract() {
        XCTAssertEqual(SyncNodeFeature.rules.capability, "rules.v1")
        XCTAssertEqual(SyncNodeFeature.templates.capability, "templates.v1")
        XCTAssertEqual(SyncNodeFeature.scheduledSend.capability, "scheduled_send.v1")
        XCTAssertEqual(SyncNodeFeature.followUp.capability, "follow_up.v1")
        XCTAssertEqual(SyncNodeFeature.snooze.capability, "snooze.v1")
    }

    func testEachFeatureHasTheCoresName() {
        XCTAssertEqual(SyncNodeFeature.allCases.map(\.coreFeature), [.rules, .templates, .sendLater, .followUp, .snooze])
    }

    private func answer(_ state: String, _ reason: String? = nil, definite: Bool? = nil) -> SyncNodeFeatureAnswer {
        SyncNodeFeatureAnswer(CoreAPIV1.FeatureAnswer(
            accountID: "acc", feature: .snooze, state: .init(rawValue: state), reason: reason.map(CoreAPIV1.FeatureReason.init(rawValue:)),
            definite: definite))
    }

    func testTheCoresAnswerReadsAsTheGatesAvailability() {
        XCTAssertEqual(answer("available"), .available)
        XCTAssertEqual(answer("availableOnDevice"), .availableOnDevice)
        XCTAssertEqual(answer("unavailable", "fallback").availability, .unavailable(reason: SyncNodeFeatureAvailability.unreachableReason))
        XCTAssertEqual(answer("hidden", "nodeLacksFeature", definite: true), .hidden(.nodeLacksFeature, definite: true))
        XCTAssertEqual(answer("hidden", "connecting", definite: false), .hidden(.connecting, definite: false))
        XCTAssertEqual(answer("hidden", "needsSync", definite: true), .hidden(.needsSync, definite: true))
    }

    /// Only a hidden answer has a reason and can be definite; anything this build can't read moves nothing.
    func testOnlyAHiddenAnswerIsDefiniteAndNothingUnknownIs() {
        let available = SyncNodeFeatureAnswer(availability: .available, reason: .needsSync, definite: true)
        XCTAssertNil(available.reason)
        XCTAssertFalse(available.definite)
        XCTAssertEqual(answer("hidden"), .hidden(.checkFailed, definite: false))
        XCTAssertEqual(answer("elsewhere"), .checkFailed)
        XCTAssertFalse(answer("hidden", "solarFlare", definite: true).definite)
    }
}

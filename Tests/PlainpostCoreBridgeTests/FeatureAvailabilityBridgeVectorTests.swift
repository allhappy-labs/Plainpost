import Foundation
import PlainpostCore
@testable import PlainpostCoreBridge
import PlainpostProtocolTypes
import PlainpostTestSupport
import XCTest

/// feature-availability-v1's Swift reader, through the core (CR-8, #30): every case of `availability-v1.json` goes
/// to the core's own policy (`core/policy/features` Resolve, the one the apps' gate reaches through
/// `FeatureAvailability`) through `DebugFeatureAvailabilityVector`, on macOS and the iOS simulator, and the answer must
/// be the case's `expect`. The apps never resolve availability themselves; what this pins is that the core they link
/// answers the contract, and that each answer reads as the gate's `SyncNodeFeatureAnswer` (state, reason, definite).
final class FeatureAvailabilityBridgeVectorTests: XCTestCase {
    private static let family = "feature-availability-v1"

    private var directory: URL?

    override func tearDown() {
        if let directory { try? FileManager.default.removeItem(at: directory) }
        directory = nil
    }

    private func openCore(debugHooks: Bool = true) throws -> PlainpostCore {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("feature-availability-\(UUID().uuidString)", isDirectory: true)
        self.directory = directory
        return try PlainpostCore(configuration: .init(dataDirectory: directory, role: .reader, debugHooks: debugHooks))
    }

    private struct Expect: Decodable, Equatable {
        let state: String
        let reason: String?
        let definite: Bool?
    }

    func testEveryCaseThroughTheCore() throws {
        let core = try openCore()
        let result = try ProtocolVectors.forEachCase(family: Self.family, file: "availability-v1.json") { vector in
            let input = try String(decoding: JSONEncoder().encode(vector.input), as: UTF8.self)
            guard case .debugFeatureAvailabilityVectorResult(let answer) = try core.coreCall(.debugFeatureAvailabilityVector(.init(input: input))) else {
                throw ProtocolVectorError.failed(caseID: vector.id, underlying: "not a DebugFeatureAvailabilityVectorResult")
            }
            let got = try JSONDecoder().decode(ProtocolJSON.self, from: Data(answer.expect.utf8))
            try vector.expectEqual(got, vector.expect, "expect")

            // The same answer as the gate reads it from FeatureAvailability.
            let expect = try vector.decodeExpect(Expect.self)
            let wire = CoreAPIV1.FeatureAnswer(
                accountID: "acc", feature: .snooze, state: CoreAPIV1.FeatureState(rawValue: expect.state),
                reason: expect.reason.map(CoreAPIV1.FeatureReason.init(rawValue:)), definite: expect.definite)
            let read = SyncNodeFeatureAnswer(wire)
            switch expect.state {
            case "available": XCTAssertEqual(read, .available, vector.id)
            case "availableOnDevice": XCTAssertEqual(read, .availableOnDevice, vector.id)
            case "unavailable": XCTAssertEqual(read, .fallback, vector.id)
            default:
                XCTAssertEqual(read.availability, .hidden, vector.id)
                XCTAssertEqual(read.definite, expect.definite, vector.id)
                XCTAssertEqual(read.reason.map(Self.wireReason), expect.reason, vector.id)
            }
        }
        XCTAssertEqual(result.ran, 45)
        XCTAssertEqual(result.skipped, 0, "every case runs on Swift through the bridge")
    }

    private static func wireReason(_ reason: SyncNodeFeatureHiddenReason) -> String {
        switch reason {
        case .direct: "direct"
        case .nodeLacksFeature: "nodeLacksFeature"
        case .connecting: "connecting"
        case .accountNotOnSync: "accountNotOnSync"
        case .needsSync: "needsSync"
        case .checkFailed: "checkFailed"
        }
    }

    /// An answer this build can't read is a failed check: hidden and not definite, so nothing moves on it.
    func testAnUnknownAnswerReadsAsAFailedCheck() {
        let unknownState = CoreAPIV1.FeatureAnswer(accountID: "acc", feature: .snooze, state: .init(rawValue: "elsewhere"))
        XCTAssertEqual(SyncNodeFeatureAnswer(unknownState), .checkFailed)
        let unknownReason = CoreAPIV1.FeatureAnswer(accountID: "acc", feature: .snooze, state: .hidden,
                                                    reason: .init(rawValue: "solarFlare"), definite: true)
        XCTAssertEqual(SyncNodeFeatureAnswer(unknownReason), .checkFailed)
    }

    /// The reader's request is a debug hook: a core without them refuses it.
    func testTheVectorRequestNeedsDebugHooks() throws {
        let core = try openCore(debugHooks: false)
        XCTAssertThrowsError(try core.coreCall(.debugFeatureAvailabilityVector(.init(input: "{}"))))
    }
}

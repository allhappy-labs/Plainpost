import Foundation
import PlainpostTestSupport
import XCTest
@testable import PlainpostUI

/// Reads Protocol/hosted-session-v1/fixtures/next-step.json through the shared `HostedSignInFlow`, the table the
/// sign-in sheet (`HostedSignInModel`) and Settings › Sign-in methods (`HostedSignInMethodsModel`) follow on both
/// apps. In the gate's VECTOR_TESTS, on macOS and iOS.
final class HostedSignInNextStepVectorTests: XCTestCase {
    private struct Input: Decodable { let step: String; let answer: String; let accountCreated: Bool? }
    private struct Expect: Decodable { let step: String; let message: String? }

    func testNextStep() throws {
        let run = try ProtocolVectors.forEachCase(family: "hosted-session-v1", file: "next-step.json") { item in
            let input = try item.decodeInput(Input.self)
            let expect = try item.decodeExpect(Expect.self)
            guard let step = HostedSignInStep(rawValue: input.step) else {
                throw ProtocolVectorError.failed(caseID: item.id, underlying: "no step \(input.step)")
            }
            let next = HostedSignInFlow.next(from: step, answer: input.answer, accountCreated: input.accountCreated ?? false)
            try item.expectEqual(next.step.rawValue, expect.step, "step")
            try item.expectEqual(next.message, expect.message, "message")
        }
        XCTAssertEqual(run.skipped, 0)
        XCTAssertGreaterThanOrEqual(run.ran, 29)
    }

    func testTheStepsAreTheVectorsSteps() {
        XCTAssertEqual(HostedSignInStep.allCases.map(\.rawValue), ["choose", "code", "no-account", "offer-passkey", "done", "methods", "step-up"])
    }
}

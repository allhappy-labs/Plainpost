import Foundation
import XCTest
import PlainpostAccountRuntime
import PlainpostCore
@testable import PlainpostUI

/// The high-risk approval gate both apps' approval queue runs before a send request is approved
/// (`RuntimeApprovalQueueService.approve`): below the threshold nothing is asked; at or above it
/// the user authenticates first, and a refusal stops the approval before anything is sent.
final class ApprovalQueueAuthenticationTests: XCTestCase {
    func testALowRiskApprovalAsksNothing() async throws {
        let authenticator = RecordingApprovalAuthenticator()
        try await ApprovalQueueAuthentication.authorizeApproval(
            of: request(risk: ApprovalQueueAuthentication.riskScoreThreshold - 1), draftSubject: "Lunch",
            authenticator: authenticator)
        let reasons = await authenticator.reasons
        XCTAssertEqual(reasons, [])
    }

    func testAHighRiskApprovalAuthenticatesFirstNamingTheDraft() async throws {
        let authenticator = RecordingApprovalAuthenticator()
        try await ApprovalQueueAuthentication.authorizeApproval(
            of: request(risk: ApprovalQueueAuthentication.riskScoreThreshold), draftSubject: "Wire transfer",
            authenticator: authenticator)
        let reasons = await authenticator.reasons
        XCTAssertEqual(reasons, ["Authenticate to approve high-risk send \"Wire transfer\"."])
    }

    func testARefusedAuthenticationStopsTheApproval() async {
        let authenticator = RecordingApprovalAuthenticator(refuses: true)
        do {
            try await ApprovalQueueAuthentication.authorizeApproval(
                of: request(risk: 90), draftSubject: "Wire transfer", authenticator: authenticator)
            XCTFail("a refused authentication approved the send")
        } catch {
            XCTAssertEqual(error as? RecordingApprovalAuthenticator.Refused, .refused)
        }
    }

    func testTheItemModelFlagsWhatTheGateAsks() {
        XCTAssertFalse(ApprovalQueueAuthentication.requiresAuthentication(request(risk: 44)))
        XCTAssertTrue(ApprovalQueueAuthentication.requiresAuthentication(request(risk: 45)))
    }

    private func request(risk: Int) -> SendRequest {
        SendRequest(
            id: SendRequestID("srq_gate"), draftID: DraftID("drf_gate"), requestedBy: "agent", status: .pending,
            requestedDraftHash: "hash", riskScore: risk, riskFlags: [], reason: nil, approvedBy: nil,
            approvedDraftHash: nil, expiresAt: Date().addingTimeInterval(3_600))
    }
}

private actor RecordingApprovalAuthenticator: LocalApprovalAuthenticating {
    enum Refused: Error, Equatable { case refused }
    private(set) var reasons: [String] = []
    private let refuses: Bool

    init(refuses: Bool = false) { self.refuses = refuses }

    func authenticate(reason: String) async throws {
        reasons.append(reason)
        if refuses { throw Refused.refused }
    }
}

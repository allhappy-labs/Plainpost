import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostServiceIPC
import XCTest
@testable import PlainpostUI

#if os(macOS)
/// The Mac's send through its service (R4 M2): a send the core reports as possibly gone out reaches
/// the composer as the same uncertain state the iPhone's in-process core gives it, never as "failed".
final class ServiceSendOutcomeTests: XCTestCase {
    private func sendError(_ thrown: PlainpostServiceClientError) async -> Error? {
        let sender = PlainpostServiceDirectComposerSender(serviceClient: ThrowingServiceClient(error: thrown))
        let draft = Draft(
            id: DraftID("drf_send_outcome"), accountID: AccountID("acc_mac"), from: EmailAddress("me@example.test"),
            to: [EmailAddress("you@example.test")], cc: [], bcc: [], subject: "Hi", bodyPlain: "Hello",
            createdBy: "local-user", aiGenerated: false, sourceThreadID: nil
        )
        do {
            _ = try await sender.send(draft: draft)
            return nil
        } catch {
            return error
        }
    }

    func testAnUncertainDeliveryAndATimedOutSendAreUncertainNotFailed() async {
        for thrown in [PlainpostServiceClientError.deliveryUncertain, .timedOut] {
            let error = await sendError(thrown)
            XCTAssertEqual(error as? DirectSendIntentError, .alreadySubmitted(.uncertain), "\(thrown)")
            XCTAssertTrue(UndoSendCoordinator.leavesDeliveryUncertain(error!), "\(thrown)")
        }
    }

    func testAFailureBeforeTheServiceTookTheSendStaysAFailure() async {
        let error = await sendError(.serviceUnavailable)
        XCTAssertEqual(error as? PlainpostServiceClientError, .serviceUnavailable)
        XCTAssertFalse(UndoSendCoordinator.leavesDeliveryUncertain(error!))
    }
}

private final class ThrowingServiceClient: PlainpostServiceClientProtocol, @unchecked Sendable {
    let error: PlainpostServiceClientError
    init(error: PlainpostServiceClientError) { self.error = error }
    func status() async throws -> PlainpostVaultStatus { throw PlainpostServiceClientError.operationFailed }
    func unlock(reason: String) async throws {}
    func lock() async throws {}
    func perform(_ operation: PlainpostForegroundOperation) async throws -> PlainpostForegroundOperationResult { throw error }
}
#endif

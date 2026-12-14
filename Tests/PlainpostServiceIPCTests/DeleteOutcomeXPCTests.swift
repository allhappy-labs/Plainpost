import Foundation
import XCTest
import PlainpostCore
import PlainpostDB
@testable import PlainpostSecrets
@testable import PlainpostServiceIPC
@testable import PlainpostServiceRuntime

/// The delete left as a service operation, the apps' Delete Permanently (D8; agent-actions slice 8: a move to Trash is
/// `mail.trash` on the core channel), must succeed across the real XPC boundary: the service listener's correlation
/// check and the client's. Refusals and failures keep their reasons across it.
final class DeleteOutcomeXPCTests: XCTestCase {
    /// Erasing is the app's alone (issue #19).
    private func roundTrip(_ result: PlainpostMailActionSemanticResult) async throws -> PlainpostForegroundOperationResult {
        try await roundTrip { .delete(result) }
    }

    private func roundTrip(
        as capability: PlainpostClientCapability = .app,
        _ perform: @escaping @Sendable () throws -> PlainpostForegroundOperationResult
    ) async throws -> PlainpostForegroundOperationResult {
        let coordinator = PlainpostServiceLifecycleCoordinator(
            vaultSession: VaultSession(provider: FixedVaultKeyProvider()),
            prepareForegroundUnlock: {}, beginVaultLockdown: {}, confirmVaultLocked: {},
            reopenRuntimeConstruction: {}
        )
        let listener = PlainpostServiceListener(
            lifecycleCoordinator: coordinator,
            performForegroundOperation: { _ in try perform() }
        )
        let service = listener.exportedService(for: capability)
        let unlockError: PlainpostXPCErrorDTO? = await withCheckedContinuation { continuation in
            service.unlock(reason: "Delete outcome test") { continuation.resume(returning: $0) }
        }
        XCTAssertNil(unlockError)
        let connection = ListenerConnection(service: service)
        let client = PlainpostServiceClient(connectionFactory: { connection }, capability: capability)
        return try await client.perform(.delete(PlainpostMailActionPayload(messageID: "m1", permanent: true)))
    }

    func testDeletedPermanentlySucceedsOverXPCAndNothingElseAnswersIt() async throws {
        let erased = PlainpostMailActionSemanticResult(messageID: "m1", isDeleted: true, deleteOutcome: .deletedPermanently)
        guard case .delete(let value) = try await roundTrip(erased) else { return XCTFail("expected delete") }
        XCTAssertEqual(value.deleteOutcome, .deletedPermanently)

        for outcome in [DeleteOutcome.movedToTrash, .alreadyInTrash] {
            let other = PlainpostMailActionSemanticResult(messageID: "m1", mailboxPath: "Trash", isDeleted: false, deleteOutcome: outcome)
            do {
                _ = try await roundTrip(other)
                XCTFail("\(outcome) must not answer Delete Permanently")
            } catch {}
        }
        let node = PlainpostMailActionSemanticResult(messageID: "m1", isDeleted: true, waitingForNode: true)
        do {
            _ = try await roundTrip(node)
            XCTFail("a delete without an outcome must not answer Delete Permanently")
        } catch {}
    }

    /// The CLI and its MCP server never erase (issue #19): Plainpost Service refuses a permanent delete from the CLI
    /// before it runs, even one a caller crafted itself. A plain delete is no service operation any more (slice 8).
    func testThePermanentDeleteOfTheCLIIsRefusedBeforeItRuns() async throws {
        let ran = LockedFlag()
        let erased = PlainpostMailActionSemanticResult(messageID: "m1", isDeleted: true, deleteOutcome: .deletedPermanently)
        do {
            _ = try await roundTrip(as: .cli) { ran.set(); return .delete(erased) }
            XCTFail("the CLI must not erase")
        } catch let error as PlainpostServiceClientError {
            XCTAssertEqual(error, .clientUnauthorized)
        }
        XCTAssertFalse(ran.value, "the refusal comes before the service acts")
    }

    /// The mail operation left (the erase) is the app's alone (agent-actions slice 8; the read state retired in
    /// section 16); a move to Trash isn't a valid operation at all.
    func testOnlyTheAppMayRunTheRemainingMailOperations() {
        let operations: [PlainpostForegroundOperation] = [
            .delete(PlainpostMailActionPayload(messageID: "m1", permanent: true)),
        ]
        for operation in operations {
            for capability in PlainpostClientCapability.allCases {
                XCTAssertEqual(PlainpostServiceExport.allows(operation, for: capability), capability == .app, "\(operation.kind) \(capability)")
            }
        }
        XCTAssertThrowsError(try PlainpostForegroundOperation.delete(PlainpostMailActionPayload(messageID: "m1")).validate())
    }

    func testARefusalKeepsItsReasonAcrossXPC() async throws {
        let cases: [(String, MailActionRefusal)] = [
            (TrashDelete.noTrashMessage, .noTrash),
            (TrashDelete.permanentOutsideTrashMessage, .permanentOutsideTrash),
            ("This message is no longer in [Gmail]/Sent Mail. Refresh, then try again.", .copyNotInMailbox),
            (MailActionRefusal.noPermanentDeleteWithSyncNode.message, .noPermanentDeleteWithSyncNode),
            // A hosted Node's sending cap reaches the Mac app's send snackbar with its reason.
            (SendingLimitRefusal.sendingMessage, .sendingLimitReached),
        ]
        for (message, refusal) in cases {
            do {
                _ = try await roundTrip { throw PlainpostError.validationFailed(message) }
                XCTFail("expected a refusal")
            } catch let error as PlainpostServiceClientError {
                XCTAssertEqual(error, .mailActionRefused(refusal))
            }
        }
        do {
            _ = try await roundTrip { throw PlainpostError.validationFailed("Something else.") }
            XCTFail("expected a failure")
        } catch let error as PlainpostServiceClientError {
            XCTAssertEqual(error, .operationFailed, "other failures stay generic")
        }
    }

    func testAMicrosoftSetupFailureKeepsItsReasonAcrossXPC() async throws {
        for failure in MicrosoftSetupFailure.allCases {
            do {
                _ = try await roundTrip { throw PlainpostServiceClientError.microsoftSetupFailed(failure) }
                XCTFail("expected \(failure) to fail")
            } catch let error as PlainpostServiceClientError {
                XCTAssertEqual(error, .microsoftSetupFailed(failure))
            }
        }
    }

    /// A send that may have gone out stays uncertain across XPC (R4 M2): the core's refusal reaches the
    /// Mac app as `deliveryUncertain`, as the iPhone's in-process core gives it.
    func testAnUncertainDeliveryStaysUncertainAcrossXPC() async throws {
        for thrown: any Error in [
            DirectSendIntentError.alreadySubmitted(.uncertain), DirectSendIntentError.alreadySubmitted(.submitting),
            PlainpostServiceClientError.deliveryUncertain,
        ] {
            do {
                _ = try await roundTrip { throw thrown }
                XCTFail("expected \(thrown) to fail")
            } catch let error as PlainpostServiceClientError {
                XCTAssertEqual(error, .deliveryUncertain, "\(thrown)")
            }
        }
        // A send that was refused outright stays a failure.
        do {
            _ = try await roundTrip { throw DirectSendIntentError.draftMismatch }
            XCTFail("expected a failure")
        } catch let error as PlainpostServiceClientError {
            XCTAssertEqual(error, .operationFailed)
        }
    }

    func testAnAIProviderFailureKeepsItsReasonAcrossXPC() async throws {
        for failure in AIProviderFailure.allCases {
            do {
                _ = try await roundTrip { throw PlainpostError.validationFailed(failure.message) }
                XCTFail("expected \(failure) to fail")
            } catch let error as PlainpostServiceClientError {
                XCTAssertEqual(error, .aiProviderFailed(failure))
            }
        }
        // Refusals keep winning over AI failures, and everything else stays generic.
        do {
            _ = try await roundTrip { throw PlainpostError.validationFailed(TrashDelete.noTrashMessage) }
            XCTFail("expected a refusal")
        } catch let error as PlainpostServiceClientError {
            XCTAssertEqual(error, .mailActionRefused(.noTrash))
        }
    }

    func testAnEraseThatLeavesAnotherCopySucceedsAndSaysTheMessageRemains() async throws {
        let partial = PlainpostMailActionSemanticResult(
            messageID: "m1", mailboxPath: "Sent", isDeleted: false, deleteOutcome: .deletedPermanently
        )
        guard case .delete(let value) = try await roundTrip(partial) else { return XCTFail("expected delete") }
        XCTAssertFalse(value.isDeleted)
        XCTAssertEqual(value.mailboxPath, "Sent")
    }
}

private final class LockedFlag: @unchecked Sendable {
    private let lock = NSLock()
    private var isSet = false
    var value: Bool { lock.withLock { isSet } }
    func set() { lock.withLock { isSet = true } }
}

private struct FixedVaultKeyProvider: VaultKeyProvider {
    func createIfMissing() async throws {}
    func load(interactive: Bool, prompt: String?) async throws -> Data? { Data(repeating: 0x33, count: 32) }
    func countMatchingItems() async throws -> Int { 1 }
}

/// Hands the client the listener's exported service directly, in process.
private final class ListenerConnection: PlainpostServiceClientConnection, @unchecked Sendable {
    var interruptionHandler: (@Sendable () -> Void)?
    var invalidationHandler: (@Sendable () -> Void)?
    private let service: PlainpostServiceXPCProtocol

    init(service: PlainpostServiceXPCProtocol) { self.service = service }

    func activate() {}
    func invalidate() {}
    func remoteService(errorHandler: @escaping @Sendable (Error) -> Void) -> PlainpostServiceXPCProtocol? { service }
}

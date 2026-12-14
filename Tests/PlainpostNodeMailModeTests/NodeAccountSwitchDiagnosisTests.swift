import XCTest
import PlainpostAccountRuntime
import PlainpostCore
import PlainpostDB
import PlainpostNodeTransport
@testable import PlainpostNodeMailMode

/// Every error the switch to the Sync Node can throw has plain words, and a failure the words
/// can't explain carries a short code naming what failed.
final class NodeAccountSwitchDiagnosisTests: XCTestCase {
    private let switchErrors: [Error] = [
        NodeAttachAdmission.Refusal.sourceChanged, NodeAttachAdmission.Refusal.nodeAccountNotReady,
        NodeAttachAdmission.Refusal.providerKind, NodeAttachAdmission.Refusal.identityMismatch,
        NodeAttachAdmission.Refusal.invalidMailboxes(.duplicateRole),
        AccountRuntimeError.secretUnavailable, AccountRuntimeError.corruptSecret, AccountRuntimeError.cryptographicFailure,
        AccountRuntimeError.untrustedResponse, AccountRuntimeError.transportFailure, AccountRuntimeError.cancelled,
        NodeMailModeStoreError.generationConflict, NodeMailModeStoreError.directSendUnresolved,
        NodeMailModeStoreError.nodeSendUnresolved, NodeMailModeStoreError.operationUnresolved,
        NodeMailModeStoreError.schemaUnavailable, NodeMailModeStoreError.accountExists,
        AccountMailSourceError.invalidSource, PlainpostError.permissionDenied("Selected mail source changed."),
        CocoaError(.fileReadNoPermission), POSIXError(.EACCES), CancellationError(),
    ] + VerifiedNodeAttachContextLoader.Refusal.allCases

    func testEverySwitchErrorHasPlainWords() throws {
        for error in switchErrors {
            let message = try XCTUnwrap(NodeAccountSwitchDiagnosis.message(for: error, email: "pat@example.test"), "\(error)")
            XCTAssertFalse(message.isEmpty)
            for word in ["error", "Error", "Refusal", "untrusted", "generation", "lease", "schema", "Selected mail source"] {
                XCTAssertFalse(message.contains(word), "\(error): \(message)")
            }
            let anonymous = try XCTUnwrap(NodeAccountSwitchDiagnosis.message(for: error, email: nil))
            XCTAssertFalse(anonymous.contains("pat@example.test"))
            XCTAssertTrue(anonymous.first?.isUppercase ?? false, anonymous)
        }
        XCTAssertNil(NodeAccountSwitchDiagnosis.message(for: NodeAccountMove.Failure.passwordMissing, email: nil),
                     "the app words the move's own failures")
    }

    func testCodesNameTheFailedCheckWithoutAnAddress() {
        XCTAssertEqual(NodeAccountSwitchDiagnosis.code(for: NodeAttachAdmission.Refusal.identityMismatch), "identity_mismatch")
        XCTAssertEqual(NodeAccountSwitchDiagnosis.code(for: VerifiedNodeAttachContextLoader.Refusal.noMembership), "no_membership")
        XCTAssertEqual(NodeAccountSwitchDiagnosis.code(for: VerifiedNodeAttachContextLoader.Refusal.storedSessionMismatch),
                       "stored_session_mismatch")
        XCTAssertEqual(NodeAccountSwitchDiagnosis.code(for: AccountRuntimeError.untrustedResponse), "account_runtime.untrustedResponse")
        XCTAssertEqual(NodeAccountSwitchDiagnosis.code(for: NodeMailModeStoreError.generationConflict), "store.generationConflict")
        XCTAssertEqual(NodeAccountSwitchDiagnosis.code(for: NodeSyncClientError.problem(.unavailable, reason: .providerDNS)),
                       "node.unavailable.provider_dns")
        XCTAssertEqual(NodeAccountSwitchDiagnosis.code(for: NodeAccountMove.Failure.identityMismatch(nodeIdentity: "eve@example.test")),
                       "move.identity_mismatch")
        XCTAssertEqual(NodeAccountSwitchDiagnosis.code(for: PlainpostError.permissionDenied("pat@example.test changed")),
                       "plainpost.permission_denied")
        let codes = switchErrors.map(NodeAccountSwitchDiagnosis.code(for:))
        for code in codes {
            XCTAssertFalse(code.contains("@") || code.contains(" "), code)
        }
        let refusalCodes = VerifiedNodeAttachContextLoader.Refusal.allCases.map(\.code)
        XCTAssertEqual(Set(refusalCodes).count, refusalCodes.count)
        XCTAssertTrue(Set(refusalCodes).isDisjoint(with: [
            NodeAttachAdmission.Refusal.sourceChanged.code, NodeAttachAdmission.Refusal.identityMismatch.code,
        ]), "the loader's checks are told apart from the proposal's")
    }

    /// Only a failure the words can't explain shows its code.
    func testOnlyUnexplainedFailuresAskForAReport() {
        for error: Error in [NodeAttachAdmission.Refusal.providerKind, AccountRuntimeError.untrustedResponse,
                             NodeMailModeStoreError.schemaUnavailable, VerifiedNodeAttachContextLoader.Refusal.noTrustedNode,
                             NodeSyncClientError.invalidResponse, PlainpostError.permissionDenied("x")] {
            XCTAssertNotNil(NodeAccountSwitchDiagnosis.reportCode(for: error), "\(error)")
        }
        for error: Error in [NodeAccountMove.Failure.passwordMissing, NodeAccountMove.Failure.nodeStillSyncing,
                             NodeSessionBrokerError.noEnrolledNode, NodeSyncClientError.transport,
                             NodeMailModeStoreError.directSendUnresolved, AccountRuntimeError.secretUnavailable] {
            XCTAssertNil(NodeAccountSwitchDiagnosis.reportCode(for: error), "\(error)")
        }
    }

    /// Waiting is enough for a Node still catching up, a send still going out, a dropped
    /// connection or a locked iPhone; a refused check stops automatic retries.
    func testTransientFailuresKeepTheSwitchPending() {
        for error: Error in [NodeAttachAdmission.Refusal.nodeAccountNotReady, NodeMailModeStoreError.directSendUnresolved,
                             NodeMailModeStoreError.generationConflict, NodeSyncClientError.transport,
                             NodeSyncClientError.problem(.unavailable), NodeSessionBrokerError.unavailable,
                             AccountRuntimeError.secretUnavailable, CocoaError(.fileReadNoPermission)] {
            XCTAssertTrue(NodeAccountSwitchDiagnosis.isTransient(error), "\(error)")
        }
        for error: Error in [NodeAttachAdmission.Refusal.providerKind, NodeAttachAdmission.Refusal.invalidMailboxes(.inbox),
                             AccountRuntimeError.untrustedResponse, NodeMailModeStoreError.schemaUnavailable,
                             VerifiedNodeAttachContextLoader.Refusal.storedSessionMismatch, NodeSyncClientError.invalidResponse] {
            XCTAssertFalse(NodeAccountSwitchDiagnosis.isTransient(error), "\(error)")
        }
    }
}

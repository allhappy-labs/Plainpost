import Foundation
import XCTest
@testable import PlainpostAccountRuntime
@testable import PlainpostNodeTransport
@testable import PlainpostUI

/// Every row of the Sync Node page overview table in the 2026-10-04 settings UX spec.
/// The Sync Node page's overview and status rows.
@MainActor
final class SyncNodeOverviewTests: XCTestCase {
    private typealias Overview = SyncNodeOverview

    func testAPageWithoutANodeAccountModelExplainsWhatASyncNodeIs() {
        XCTAssertEqual(Overview.noSyncNode.state, .notSetUp)
        XCTAssertEqual(Overview.noSyncNode.title, "Not Set Up")
        XCTAssertEqual(Overview.noSyncNode.detail, [Overview.explanation])
        XCTAssertEqual(Overview.noSyncNode.actions, [])
    }

    func testEveryActionKeepsItsIdentifier() {
        XCTAssertEqual(Overview.Action.tryAgain.accessibilityIdentifier, "sync-node.overview.try-again")
        XCTAssertEqual(Overview.Action.retry.accessibilityIdentifier, "sync-node-retry")
        XCTAssertEqual(Overview.Action.setUpSyncNode.accessibilityIdentifier, "sync-node.overview.set-up")
        XCTAssertEqual(Overview.Action.joinWithCode.accessibilityIdentifier, "sync-node.overview.join-with-code")
        XCTAssertEqual(Overview.Action.connectThisDevice.accessibilityIdentifier, "sync-node.overview.connect-this-device")
        XCTAssertEqual(Overview.Action.sendAgain.accessibilityIdentifier, "sync-node.overview.send-again")
    }

    // MARK: - Last operation

    func testOperationProblemNamesTheOperation() {
        XCTAssertEqual(SyncNodeStatusText.operationProblem(.backup), "Backup didn’t finish. Try again.")
        XCTAssertEqual(SyncNodeStatusText.operationProblem(nil), "The last server action didn’t finish. Try again.")
    }

    func testLastOperationIsSetWhenAnOperationStarts() async {
        let model = SyncNodeSettingsViewModel(
            operationsController: SyncNodeOperationsController(client: OverviewFailingOperationsClient(), authenticator: OverviewApprovingAuthenticator())
        )
        XCTAssertNil(model.lastOperation)

        await model.runBackup()
        XCTAssertEqual(model.lastOperation, .backup)
        XCTAssertEqual(model.operationPhase, .uncertain)
    }

    // Back Up Now waits for a status only once one has been read.
    func testBackUpNowIsHeldOnlyForANodeKnownToBeUnreachable() {
        XCTAssertFalse(SyncNodeStatusSection.isKnownUnreachable(SyncNodeSettingsViewModel()), "before the first read")
        let unreachable = SyncNodeSettingsViewModel()
        unreachable.update(.init(
            version: "1", reachability: "Unavailable", syncLag: "Unknown", storage: "", provider: "",
            mailboxAssignments: [], backup: "unknown", endpoint: "", updateStatus: ""
        ))
        XCTAssertTrue(SyncNodeStatusSection.isKnownUnreachable(unreachable))
        let reachable = SyncNodeSettingsViewModel()
        reachable.update(.init(
            version: "1", reachability: "reachable", syncLag: "1s", storage: "", provider: "",
            mailboxAssignments: [], backup: "verified", endpoint: "", updateStatus: ""
        ))
        XCTAssertFalse(SyncNodeStatusSection.isKnownUnreachable(reachable))
    }

    /// Owner decision 2026-11-20: on-demand backup is admin only. A member's Back Up Now is off with the reason; a
    /// Node's 403 turns an admin-looking one off with the same reason, never "didn't finish".
    func testBackUpNowIsAdminOnly() async {
        let model = SyncNodeSettingsViewModel(
            operationsController: SyncNodeOperationsController(client: OverviewRefusingOperationsClient(), authenticator: OverviewApprovingAuthenticator())
        )
        XCTAssertTrue(model.canBackUp(allowedByRole: true))
        XCTAssertNil(model.backupAdminOnlyReason(allowedByRole: true))
        XCTAssertFalse(model.canBackUp(allowedByRole: false))
        XCTAssertEqual(model.backupAdminOnlyReason(allowedByRole: false), "Only an admin can back up this account. Ask an admin to do it.")

        await model.runBackup()
        XCTAssertFalse(model.canBackUp(allowedByRole: true))
        XCTAssertEqual(model.backupAdminOnlyReason(allowedByRole: true), NodeAccountCopy.backupAdminOnly)
        XCTAssertEqual(model.operationPhase, .idle, "not a failed backup: no operation problem shows")
        XCTAssertNil(model.lastOperation)
        XCTAssertNil(SyncNodeSettingsViewModel().backupAdminOnlyReason(allowedByRole: false), "no Back Up Now, no reason line")
    }

    func testWithoutAnOperationsControllerNothingStarts() async {
        let model = SyncNodeSettingsViewModel()
        await model.runBackup()
        XCTAssertNil(model.lastOperation)
    }
}

private struct OverviewFailingOperationsClient: SyncNodeOperationsClient {
    func status() async throws -> SyncNodeStatus { throw AccountRuntimeError.transportFailure }
    func backup() async throws -> SyncNodeStatus { throw AccountRuntimeError.transportFailure }
}

/// A Node that refuses this device's backup: the 403 a member gets.
private struct OverviewRefusingOperationsClient: SyncNodeOperationsClient {
    func status() async throws -> SyncNodeStatus { throw AccountRuntimeError.transportFailure }
    func backup() async throws -> SyncNodeStatus { throw NodeSyncClientError.problem(.unauthorized) }
}

private struct OverviewApprovingAuthenticator: LocalApprovalAuthenticating {
    func authenticate(reason: String) async throws {}
}

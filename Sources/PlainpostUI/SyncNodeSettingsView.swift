import SwiftUI
import PlainpostAccountRuntime
import Combine

public struct SyncNodeSettingsSnapshot: Equatable, Sendable {
    public let version: String
    public let reachability: String
    public let syncLag: String
    public let storage: String
    public let provider: String
    public let mailboxAssignments: [String]
    public let backup: String
    public let endpoint: String
    public let updateStatus: String

    public init(version: String, reachability: String, syncLag: String, storage: String, provider: String, mailboxAssignments: [String], backup: String, endpoint: String, updateStatus: String) {
        self.version = version
        self.reachability = reachability
        self.syncLag = syncLag
        self.storage = storage
        self.provider = provider
        self.mailboxAssignments = mailboxAssignments
        self.backup = backup
        self.endpoint = endpoint
        self.updateStatus = updateStatus
    }
}

public enum SyncNodeOperationPhase: Equatable, Sendable {
    case idle
    case inFlight
    case succeeded
    case failed
    case uncertain
}

/// Which Sync Node operation the page last started, so a failure can name it.
public enum SyncNodeOperationKind: Equatable, Sendable {
    case backup
}

public enum SyncNodeSettingsOperationError: Swift.Error, Equatable, Sendable {
    case operationInFlight
}

@MainActor
public final class SyncNodeSettingsViewModel: ObservableObject {
    @Published public private(set) var snapshot: SyncNodeSettingsSnapshot
    @Published public private(set) var operationPhase: SyncNodeOperationPhase = .idle
    @Published public private(set) var completedAt: String?
    @Published public private(set) var operatorActionRequired = false
    /// The operation `operationPhase` describes; set when it starts.
    @Published public private(set) var lastOperation: SyncNodeOperationKind?
    /// When this session last saw a verified backup finish. Erase and unverified backups
    /// never set it.
    @Published public private(set) var lastVerifiedBackupAt: String?
    /// False until a status has been read; a placeholder snapshot is never shown as health.
    @Published public private(set) var hasStatus: Bool
    /// The Node's capability list as last read; nil until first read (or cached).
    @Published public private(set) var nodeFeatures: Set<String>?
    /// The Node refused this device's Back Up Now as not an admin's (403): backup is admin only.
    @Published public private(set) var backupRefusedNotAdmin = false
    private let refreshAction: (@Sendable () async -> SyncNodeSettingsSnapshot)?
    private let operationsController: SyncNodeOperationsController?
    private let refreshFeaturesAction: (@Sendable () async -> [String]?)?

    public init(
        snapshot: SyncNodeSettingsSnapshot = .empty,
        refresh: (@Sendable () async -> SyncNodeSettingsSnapshot)? = nil,
        operationsController: SyncNodeOperationsController? = nil,
        refreshFeatures: (@Sendable () async -> [String]?)? = nil
    ) {
        self.snapshot = snapshot
        hasStatus = snapshot != .empty
        refreshAction = refresh
        self.operationsController = operationsController
        refreshFeaturesAction = refreshFeatures
    }

    /// Only the deliberately secret-free operational projection is exposed to
    /// diagnostics and accessibility. OAuth tokens, refresh credentials,
    /// client secrets, and one-time codes have no representation here.
    public var secretFreeDescription: String {
        [
            snapshot.version,
            snapshot.reachability,
            snapshot.syncLag,
            snapshot.storage,
            snapshot.provider,
            snapshot.mailboxAssignments.joined(separator: ", "),
            snapshot.backup,
            snapshot.endpoint,
            snapshot.updateStatus,
        ].joined(separator: " · ")
    }

    public func update(_ snapshot: SyncNodeSettingsSnapshot) {
        self.snapshot = snapshot
        hasStatus = true
    }

    public var canOperate: Bool { operationsController != nil }

    /// Back Up Now is admin only (owner decision 2026-11-20). `allowedByRole` is the page's role check
    /// (`NodeAccountPageModel.hasAdminActions`); a Node's 403 turns it off too.
    public func canBackUp(allowedByRole: Bool) -> Bool { canOperate && allowedByRole && !backupRefusedNotAdmin }

    /// The reason line under a Back Up Now a member can't use; nil when it can be used or isn't offered.
    public func backupAdminOnlyReason(allowedByRole: Bool) -> String? {
        guard canOperate, !allowedByRole || backupRefusedNotAdmin else { return nil }
        return NodeAccountCopy.backupAdminOnly
    }

    public func refresh() async {
        if let refreshAction { update(await refreshAction()) }
        await refreshFeatures()
    }

    /// Reads the Node's feature list. A failed read (nil) keeps the last known list.
    public func refreshFeatures() async {
        guard let refreshFeaturesAction, let features = await refreshFeaturesAction() else { return }
        let value = Set(features)
        nodeFeatures = value
    }

    public var upgradeReady: Bool {
        SyncNodeOperationStatus.isUpgradeReady(backup: snapshot.backup, updateStatus: snapshot.updateStatus)
    }

    public func backup() async throws {
        guard let operationsController else { return }
        guard operationPhase != .inFlight else { throw SyncNodeSettingsOperationError.operationInFlight }
        operationPhase = .inFlight
        lastOperation = .backup
        do {
            let status = try await operationsController.backup()
            snapshot = snapshot.applying(backup: status.backup, updateStatus: status.updateStatus)
            completedAt = status.completedAt
            let verified = status.backupSucceeded
            if verified, let completedAt = status.completedAt { lastVerifiedBackupAt = completedAt }
            operatorActionRequired = !verified
            // Every non-terminal response remains visibly actionable. In
            // particular recovery_required, operator_action_required, and
            // uncertain must never render as a successful operation.
            operationPhase = verified ? .succeeded : .uncertain
        } catch SyncNodeOperationsController.Error.notAdmin {
            // Not a failed backup: this device may not ask for one. The reason line says so.
            backupRefusedNotAdmin = true
            operationPhase = .idle
            lastOperation = nil
            throw SyncNodeOperationsController.Error.notAdmin
        } catch {
            operationPhase = (error as? SyncNodeOperationsController.Error).map { $0 == .uncertain } == true ? .uncertain : .failed
            throw error
        }
    }

    @MainActor
    public func runBackup() async {
        guard operationPhase != .inFlight else { return }
        do { try await backup() }
        catch let error as SyncNodeOperationsController.Error where error == .uncertain { operationPhase = .uncertain }
        catch SyncNodeOperationsController.Error.notAdmin { return }
        catch { operationPhase = .failed }
    }

}

extension SyncNodeSettingsSnapshot {
    public static let empty = SyncNodeSettingsSnapshot(
        version: "Unknown", reachability: "Unavailable", syncLag: "Unknown",
        storage: "Unknown", provider: "Unknown", mailboxAssignments: [],
        backup: "Unknown", endpoint: "Unknown", updateStatus: "Unknown"
    )

    fileprivate func applying(backup: String, updateStatus: String) -> SyncNodeSettingsSnapshot {
        SyncNodeSettingsSnapshot(version: version, reachability: reachability, syncLag: syncLag, storage: storage, provider: provider, mailboxAssignments: mailboxAssignments, backup: backup, endpoint: endpoint, updateStatus: updateStatus)
    }
}

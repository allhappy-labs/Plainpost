import Foundation
import PlainpostAccountProtocol

public struct SyncNodeProviderMailbox: Equatable, Sendable {
    public let logicalMailboxID: LogicalMailboxID?
    public let displayName: String
    public let mailboxHandle: String
    public let role: String

    public init(displayName: String, mailboxHandle: String, role: String, logicalMailboxID: LogicalMailboxID? = nil) {
        self.logicalMailboxID = logicalMailboxID
        self.displayName = displayName
        self.mailboxHandle = mailboxHandle
        self.role = role
    }
}

/// Stable AccountRuntime diagnostics vocabulary. Transport DTOs are decoded
/// and mapped inside the Node adapter; callers never depend on the wire model.
public struct SyncNodeStatus: Equatable, Sendable {
    public let revision: String
    public let state: String
    public let version: String
    public let reachability: String
    public let syncLag: String
    public let storage: String
    public let providerIdentity: String?
    public let assignments: [SyncNodeProviderMailbox]
    public let backup: String
    public let endpoint: String
    public let updateStatus: String
    public let completedAt: String?

    public init(revision: String = "0", state: String = "unavailable", version: String, reachability: String, syncLag: String, storage: String, providerIdentity: String?, assignments: [SyncNodeProviderMailbox], backup: String, endpoint: String, updateStatus: String, completedAt: String? = nil) {
        self.revision = revision; self.state = state; self.version = version; self.reachability = reachability; self.syncLag = syncLag; self.storage = storage; self.providerIdentity = providerIdentity; self.assignments = assignments; self.backup = backup; self.endpoint = endpoint; self.updateStatus = updateStatus; self.completedAt = completedAt
    }
}


/// The provider-identity fence of one Node mail authority. The first
/// identified status binds the authority's provider identity; every later
/// status must carry the same one, so a provider response can never rebind
/// the sender. Statuses that pass are handed to `onStatusRefresh`.
public final class SyncNodeProviderController: @unchecked Sendable {
    public enum Error: Swift.Error, Equatable, Sendable {
        case providerUnavailable
    }

    private let lock = NSLock()
    private var trustedProviderIdentity: String?
    private var statusRefreshCallback: (@Sendable (SyncNodeStatus) -> Void)?

    /// Installed by the owning authority to rebuild its sender/settings
    /// projection from a trusted status.
    public var onStatusRefresh: (@Sendable (SyncNodeStatus) -> Void)? {
        get { lock.lock(); defer { lock.unlock() }; return statusRefreshCallback }
        set { lock.lock(); statusRefreshCallback = newValue; lock.unlock() }
    }

    public init(trustedProviderIdentity: String? = nil) {
        if let trustedProviderIdentity, !trustedProviderIdentity.isEmpty {
            self.trustedProviderIdentity = trustedProviderIdentity
        }
    }

    /// Atomically validates and publishes a status projection. A status
    /// without an identity is only valid for an explicitly unavailable Node;
    /// an identified status must match the identity already bound here.
    func publishTrustedStatus(_ status: SyncNodeStatus) throws {
        if !(status.state == "unavailable" && status.providerIdentity == nil) {
            guard let providerIdentity = status.providerIdentity, bindTrustedProviderIdentity(providerIdentity) else {
                throw Error.providerUnavailable
            }
        }
        onStatusRefresh?(status)
    }

    private func bindTrustedProviderIdentity(_ providerIdentity: String) -> Bool {
        guard !providerIdentity.isEmpty else { return false }
        lock.lock(); defer { lock.unlock() }
        if let trustedProviderIdentity { return trustedProviderIdentity == providerIdentity }
        trustedProviderIdentity = providerIdentity
        return true
    }
}

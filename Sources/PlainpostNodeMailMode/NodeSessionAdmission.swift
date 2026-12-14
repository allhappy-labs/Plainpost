import Foundation
import PlainpostAccountProtocol
import PlainpostAccountRuntime

/// How far this device may use its Node session right now. A Node-account
/// member is admitted read-write (the Node judges every request); anything
/// else is not admitted at all (`NodeSessionBrokerError`).
public enum NodeSessionAdmission: Equatable, Sendable {
    case readWrite
}

/// The admission and the trusted-Node binding read locally before every
/// broker lane operation. A binding change (another trusted Node, epoch or
/// membership) forces the broker to resolve again.
public struct NodeSessionCheck: Equatable, Sendable {
    public let admission: NodeSessionAdmission
    public let binding: String?

    public init(admission: NodeSessionAdmission, binding: String?) {
        self.admission = admission
        self.binding = binding
    }
}

/// Which Sync Node the account trusts: none (no Node account, or this device was removed)
/// or one, by its device ID.
public enum NodeSessionTrustedNode: Equatable, Sendable {
    case none
    case node(String)

    /// Whether a Sync Node account of `nodeID` belongs to a Node the account no longer trusts.
    public func hasLeft(nodeID: String?) -> Bool {
        switch self {
        case .none: true
        case let .node(trusted): nodeID?.lowercased() != trusted.lowercased()
        }
    }
}

public enum NodeSessionAdmissionPolicy {}

/// Why a Node session can't be used (the custody resolver's and the trust actions' refusals).
public enum NodeSessionBrokerError: Error, Equatable, Sendable {
    /// No Node-account membership (a Direct device) or no device identity is readable.
    case noActiveSession
    /// The account trusts no Sync Node, or this device holds no session for it.
    case noEnrolledNode
    /// The app asked for a route only the service may use.
    case pathNotAllowed
    /// The session could not be resolved, or was invalidated under a caller.
    case unavailable
    /// The session exists but is not admitted: this device left the Node
    /// account, or the verified head doesn't hold it with its own keys.
    case notAdmitted
}

import Foundation
import PlainpostAccountProtocol

/// Who orders an account's trust changes (§6.1): the Sync Node of a Node
/// account. The device verifies everything it serves; the remote only orders
/// and relays.
public protocol TrustAuthorityRemote: Sendable {
    /// Brings `trust` to the authority's head, verifying every entry, and
    /// returns the device's head.
    func synchronize(_ trust: AccountTrustCoordinator) async throws -> AccountTrustStateV2?
    /// Has the authority order one change this device signed on its head,
    /// then installs it. Returns the device's new head.
    func submit(_ entry: NodeTrustHistoryEntryV2, into trust: AccountTrustCoordinator) async throws -> AccountTrustStateV2
}

/// The Sync Node orders the account's trust (the Node is the account).
public struct NodeTrustAuthorityRemote: TrustAuthorityRemote {
    private let sync: NodeAccountTrustSync

    public init(sync: NodeAccountTrustSync) { self.sync = sync }

    public func synchronize(_ trust: AccountTrustCoordinator) async throws -> AccountTrustStateV2? {
        _ = try await sync.synchronize()
        return try await trust.currentState()
    }

    public func submit(_ entry: NodeTrustHistoryEntryV2, into trust: AccountTrustCoordinator) async throws -> AccountTrustStateV2 {
        _ = try await sync.submit(entry)
        guard let head = try await trust.currentState() else { throw AccountRuntimeError.untrustedResponse }
        return head
    }
}

/// Removes another device from a Node account, with no Central: local authentication, a sync, the removal commit and
/// the Node's ordering. A member removes only their own person's devices, an admin anyone (the chain's rule). A device
/// can't remove itself this way, and the Node is never removed.
public struct NodeAccountDeviceRemoval: Sendable {
    public enum Failure: Error, Equatable, Sendable {
        case notAuthenticated
        case cannotRemoveThisDevice
        case cannotRemoveNode
        case notAMember
        /// A member may remove only their own person's devices.
        case notPermitted
    }

    private let trust: AccountTrustCoordinator
    private let authority: any TrustAuthorityRemote
    private let deviceID: AccountDeviceID

    public init(trust: AccountTrustCoordinator, authority: any TrustAuthorityRemote, deviceID: AccountDeviceID) {
        self.trust = trust; self.authority = authority; self.deviceID = deviceID
    }

    /// `authenticate` asks for Face ID, Touch ID or the passcode ("Remove
    /// iPhone?") and returns whether the owner confirmed.
    @discardableResult
    public func remove(_ target: AccountDeviceID, authenticate: @Sendable () async throws -> Bool) async throws -> AccountTrustStateV2 {
        guard target != deviceID else { throw Failure.cannotRemoveThisDevice }
        guard try await authenticate() else { throw Failure.notAuthenticated }
        for attempt in 0 ..< 2 {
            guard let head = try await authority.synchronize(trust) else { throw AccountRuntimeError.untrustedResponse }
            guard let member = head.member(target) else { throw Failure.notAMember }
            guard member.kind != AccountTrustV2.kindNode else { throw Failure.cannotRemoveNode }
            guard let own = head.member(deviceID), own.authority == .admin || (own.authority == .member && own.personID == member.personID) else { throw Failure.notPermitted }
            let candidate = try await trust.makeRemovalCandidate(target)
            do {
                return try await authority.submit(candidate, into: trust)
            } catch NodeTrustClientError.staleParent where attempt == 0 {
                continue
            }
        }
        throw NodeTrustClientError.refused(.staleParent)
    }
}

/// Changes a person's role on a Node account: an admin only, keeping at least one admin (the chain's rule), after
/// local authentication.
public struct NodeAccountRoleChange: Sendable {
    public enum Failure: Error, Equatable, Sendable {
        case notAuthenticated
        case notAdmin
        case notAMember
        /// The change would leave the account without an admin.
        case lastAdmin
    }

    private let trust: AccountTrustCoordinator
    private let authority: any TrustAuthorityRemote
    private let deviceID: AccountDeviceID

    public init(trust: AccountTrustCoordinator, authority: any TrustAuthorityRemote, deviceID: AccountDeviceID) {
        self.trust = trust; self.authority = authority; self.deviceID = deviceID
    }

    /// Gives `target`'s person `role` (`admin` or `member`).
    @discardableResult
    public func change(_ target: AccountDeviceID, to role: String, authenticate: @Sendable () async throws -> Bool) async throws -> AccountTrustStateV2 {
        guard try await authenticate() else { throw Failure.notAuthenticated }
        for attempt in 0 ..< 2 {
            guard let head = try await authority.synchronize(trust) else { throw AccountRuntimeError.untrustedResponse }
            guard head.member(deviceID)?.authority == .admin else { throw Failure.notAdmin }
            guard let member = head.member(target), !member.personID.isZero else { throw Failure.notAMember }
            let admins = Set(head.members.filter { $0.role == AccountTrustV2.roleAdmin && $0.kind != AccountTrustV2.kindNode }.map(\.personID))
            guard role == AccountTrustV2.roleAdmin || admins.subtracting([member.personID]).isEmpty == false else { throw Failure.lastAdmin }
            let candidate = try await trust.makeRoleChange(person: member.personID, role: role)
            do {
                return try await authority.submit(candidate, into: trust)
            } catch NodeTrustClientError.staleParent where attempt == 0 {
                continue
            }
        }
        throw NodeTrustClientError.refused(.staleParent)
    }
}

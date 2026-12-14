import Foundation
import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime

/// The per-membership reads of the active membership, for tests of one-membership devices.
extension NodeAccountStore {
    func activeNotices() throws -> [NodeAccountTrustNotice] {
        guard let membership = try loadActiveMembership() else { return [] }
        return try loadNotices(accountID: membership.accountID)
    }

    func acknowledgeActiveNotices(_ notices: [NodeAccountTrustNotice]) throws {
        guard let membership = try loadActiveMembership() else { return }
        try acknowledgeNotices(notices, accountID: membership.accountID)
    }

    func activeRecoveryKeySeen(_ key: AccountDeviceID) throws -> Date? {
        guard let membership = try loadActiveMembership() else { return nil }
        return try recoveryKeySeen(key, accountID: membership.accountID)
    }

    func activeEndReason() throws -> EndReason? {
        guard let membership = try loadActiveMembership() else { return nil }
        return try loadEndReason(accountID: membership.accountID)
    }
}

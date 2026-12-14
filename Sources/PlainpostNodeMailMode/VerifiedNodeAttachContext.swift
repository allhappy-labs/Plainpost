import Foundation
import PlainpostAccountProtocol
import PlainpostAccountRuntime

/// What a Direct account's switch to its Sync Node copy is bound to: this device's Node
/// account, its Node and trust epoch, all checked against the verified trust head. No
/// provider credential, endpoint or private key leaves the stores.
public struct VerifiedNodeAttachContext: Sendable {
    public let accountID: PlainpostAccountID
    public let nodeID: AccountDeviceID
    public let trustEpoch: AccountTrustEpoch
}

public enum VerifiedNodeAttachContextLoader {
    /// Which check refused the attach context. Every case is a refusal; the case only says
    /// which check failed, so a failed switch can be reported and diagnosed.
    public enum Refusal: Error, Equatable, Sendable, CaseIterable {
        /// This device holds no current Node-account membership.
        case noMembership
        /// No device identity on this device.
        case noDeviceIdentity
        /// No current trust commit for the membership's account.
        case noTrustCommit
        /// The verified head doesn't hold the membership's Node with its pinned key, or
        /// doesn't hold this device with its own keys.
        case noTrustedNode
        /// The device's stored Node session isn't this membership's, or can't be read.
        case storedSessionMismatch

        /// A short, stable code a user can report; never an address or a secret.
        public var code: String {
            switch self {
            case .noMembership: "no_membership"
            case .noDeviceIdentity: "no_device_identity"
            case .noTrustCommit: "no_trust_commit"
            case .noTrustedNode: "no_trusted_node"
            case .storedSessionMismatch: "stored_session_mismatch"
            }
        }
    }

    /// Requires a current Node-account membership, a verified trust head that holds its
    /// Node and this device, and the membership's own stored session. Callers must still
    /// check the provider-account identity and switch the source with the durable
    /// operation fence and generation CAS. A locked Keychain throws `secretUnavailable`
    /// (try again later), never a refusal.
    public static func load(
        credentials: AccountCredentialStore,
        endpointStore: SyncNodeEndpointStore,
        platform: AccountPlatform = .current
    ) async throws -> VerifiedNodeAttachContext {
        let membership: NodeAccountMembership
        do {
            guard let current = try credentials.makeNodeAccountStore().loadActiveMembership(), !current.removed, current.platform == platform else { throw Refusal.noMembership }
            membership = current
        } catch let error as Refusal {
            throw error
        } catch AccountRuntimeError.secretUnavailable {
            throw AccountRuntimeError.secretUnavailable
        } catch {
            throw Refusal.noMembership
        }
        guard let identity = try credentials.loadExistingDeviceIdentity() else { throw Refusal.noDeviceIdentity }
        let trust = try credentials.makeTrustCoordinator(
            accountID: membership.accountID, deviceID: membership.deviceID, platform: membership.platform, identity: identity
        )
        guard let commit = try await trust.currentState(), commit.accountID == membership.accountID else { throw Refusal.noTrustCommit }
        do {
            _ = try NodeSessionAdmissionPolicy.nodeAccountAdmission(membership: membership, head: commit, publicBundle: identity.publicBundle)
        } catch {
            throw Refusal.noTrustedNode
        }
        do {
            let stored = try endpointStore.loadReference(accountID: membership.accountID, nodeID: membership.nodeID, trustEpoch: membership.trustEpoch).session
            guard membership.accepts(stored) else { throw Refusal.storedSessionMismatch }
        } catch let error as Refusal {
            throw error
        } catch AccountRuntimeError.secretUnavailable {
            // The keychain is locked or busy: not a refusal, try again later.
            throw AccountRuntimeError.secretUnavailable
        } catch {
            throw Refusal.storedSessionMismatch
        }
        return VerifiedNodeAttachContext(accountID: membership.accountID, nodeID: membership.nodeID, trustEpoch: commit.epoch)
    }
}

extension AccountPlatform {
    /// This device's platform, for the trust checks a switch makes.
    public static var current: AccountPlatform {
        #if os(macOS)
        .macos
        #else
        .ios
        #endif
    }
}

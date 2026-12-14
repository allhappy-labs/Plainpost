import CryptoKit
import Foundation

// Trust v2 chain verification (Protocol/account-v1/trust-transcript.md, "Trust v2"). Every verifier runs the same
// checks in the same order and reports the first that fails, so the shared vectors can name the reason. The Go twin is
// Services/PlainpostGo/protocol/trust/v2_verify.go.

/// Why a v2 verifier refused a state, in the order it checks.
public enum AccountTrustV2Reason: String, Hashable, Sendable {
    case malformed, version, cap, checkpoint, link
    case refusedTransition = "refused-transition"
    case policy, unauthorized, signature
    case transitionMismatch = "transition-mismatch"
    case consistency
}

public struct AccountTrustV2Rejection: Error, Hashable, Sendable {
    public let reason: AccountTrustV2Reason
    public let detail: String
    public init(_ reason: AccountTrustV2Reason, _ detail: String) { self.reason = reason; self.detail = detail }
}

/// What an accepted transition did.
public enum AccountTrustActV2: String, Hashable, Sendable {
    case genesis
    case admissionOwnPerson = "admission-own-person"
    case admissionNewPerson = "admission-new-person"
    case admissionOtherPerson = "admission-other-person"
    case operatorAdmission = "operator-admission"
    case removalOwnPerson = "removal-own-person"
    case removalOtherPerson = "removal-other-person"
    case operatorRemoval = "operator-removal"
    case recovery
    case roleChange = "role-change"
}

/// What admins are shown for a change no admin signed: a member's self-admission, a member's recovery use or an operator
/// admission (the added record; an admin undoes it with an ordinary revocation of `deviceID`), and an operator removal
/// (one per removed record). The activity entry itself is the Node's (TF-13).
public struct AccountTrustAdminNoticeV2: Hashable, Sendable {
    public let act: AccountTrustActV2
    public let revision: PositiveUInt64
    public let commitDigest: Data
    public let signerDeviceID: AccountDeviceID
    public let deviceID: AccountDeviceID
    public let personID: AccountPersonID
    public let kind: String
    public let platform: String
}

public struct AccountVerifiedTrustStateV2: Hashable, Sendable {
    public let state: AccountTrustStateV2
    public let commitDigest: Data
    public let act: AccountTrustActV2
    public let notices: [AccountTrustAdminNoticeV2]
}

/// What a member may do on this verifier.
public enum AccountTrustAuthorityV2: String, Hashable, Sendable {
    case admin, member, recovery, node, none

    /// A record of a kind, role or key suite this verifier does not know is kept and may do nothing. A suite added later
    /// is decided here too, never by the decoder or the transition checks: a record of it whose keys fail that suite's
    /// checks, or equal another record's key, is `.none` (trust-transcript.md, Suites).
    public init(_ record: AccountTrustRecordV2) {
        let known = record.role == AccountTrustV2.roleAdmin || record.role == AccountTrustV2.roleMember
        guard record.suite == AccountTrustV2.suiteP256 else { self = .none; return }
        switch record.kind {
        case AccountTrustV2.kindNode: self = .node
        case AccountTrustV2.kindDevice where known: self = record.role == AccountTrustV2.roleAdmin ? .admin : .member
        case AccountTrustV2.kindRecovery where known: self = .recovery
        default: self = .none
        }
    }
}

/// A v2 chain, verified state by state from genesis or from a checkpoint.
///
/// States reach it only from `AccountTrustCodecV2.decodeState` (the types have no public initialiser), so every state it
/// verifies has passed the decoder's shape checks.
public struct AccountTrustChainV2: Sendable {
    public private(set) var head: AccountTrustStateV2?
    public private(set) var headDigest = Data()

    /// The chain's policy, which every state signs; nil before a genesis or checkpoint.
    public var policy: AccountTrustPolicyV2? { head?.policy }

    public init() {}

    /// Continues from a stored checkpoint and its head state, which is trusted once its digest, coordinates and signed
    /// policy match the checkpoint.
    public init(checkpoint: AccountTrustCheckpointV2, head: AccountTrustStateV2) throws {
        let digest = AccountTrustTranscriptV2.commitDigest(head)
        guard digest == checkpoint.commitDigest, head.accountID == checkpoint.accountID, head.epoch == checkpoint.epoch, head.revision == checkpoint.revision,
              head.policy == checkpoint.policy else {
            throw AccountTrustV2Rejection(.checkpoint, "head does not match the checkpoint")
        }
        self.head = head
        headDigest = digest
    }

    public var checkpoint: AccountTrustCheckpointV2? {
        guard let head, let policy else { return nil }
        return AccountTrustCheckpointV2(accountID: head.accountID, epoch: head.epoch, revision: head.revision, commitDigest: headDigest, policy: policy)
    }

    /// Verifies `next` against the head and makes it the head. A refusal leaves the chain as it was.
    @discardableResult
    public mutating func append(_ next: AccountTrustStateV2) throws -> AccountVerifiedTrustStateV2 {
        let verified: AccountVerifiedTrustStateV2
        if let head {
            verified = try Self.verifySuccessor(head: head, headDigest: headDigest, next: next)
        } else {
            verified = try Self.verifyGenesis(next)
        }
        head = verified.state
        headDigest = verified.commitDigest
        return verified
    }

    // MARK: Genesis

    static func verifyGenesis(_ state: AccountTrustStateV2) throws -> AccountVerifiedTrustStateV2 {
        guard state.transition.kind == AccountTrustV2.genesis, state.epoch.value == 1, state.revision.value == 1, state.previousCommitDigest == nil else {
            throw AccountTrustV2Rejection(.link, "a chain starts with a genesis at epoch 1, revision 1")
        }
        guard let signer = state.member(state.signerDeviceID), AccountTrustAuthorityV2(signer) == .admin else {
            throw AccountTrustV2Rejection(.unauthorized, "genesis is signed by its admin device, of a suite this verifier knows")
        }
        guard verify(signer, AccountTrustTranscriptV2.state(state), state.signature) else { throw AccountTrustV2Rejection(.signature, "genesis state signature") }
        guard state.members.count == 2, state.transition.priorRecordDigests.isEmpty, state.transition.targetDeviceIDs == sortedIDs(state.members) else {
            throw AccountTrustV2Rejection(.transitionMismatch, "genesis is its admin device and the Node")
        }
        var nodes = 0
        for member in state.members {
            if member.kind == AccountTrustV2.kindNode { nodes += 1 } else if member.deviceID != signer.deviceID {
                throw AccountTrustV2Rejection(.transitionMismatch, "genesis is its admin device and the Node")
            }
            guard member.revision == state.revision, member.signerDeviceID == signer.deviceID else {
                throw AccountTrustV2Rejection(.transitionMismatch, "genesis records are signed by its admin device")
            }
        }
        guard nodes == 1 else { throw AccountTrustV2Rejection(.transitionMismatch, "genesis is its admin device and the Node") }
        guard !sharesAKey(state.members[0], state.members[1]) else { throw AccountTrustV2Rejection(.transitionMismatch, "the admin device and the Node share a key") }
        for member in state.members where !verify(signer, AccountTrustTranscriptV2.record(member), member.signature) {
            throw AccountTrustV2Rejection(.signature, "genesis record signature")
        }
        try checkResult(policy: state.policy, members: state.members)
        return AccountVerifiedTrustStateV2(state: state, commitDigest: AccountTrustTranscriptV2.commitDigest(state), act: .genesis, notices: [])
    }

    // MARK: Successors

    /// Throws `.link` unless `next` follows this chain's head: the same account, epoch and policy (the policy is the
    /// chain's for its life; policy-amendment is reserved), the next revision, and the head's commit digest as its
    /// previous one. A chain without a head has nothing to link to and passes. The Go twin is `linkV2`.
    public func checkLink(_ next: AccountTrustStateV2) throws {
        guard let head else { return }
        try Self.checkLink(head: head, headDigest: headDigest, next: next)
    }

    static func checkLink(head: AccountTrustStateV2, headDigest: Data, next: AccountTrustStateV2) throws {
        guard next.accountID == head.accountID, next.epoch == head.epoch, next.revision.value == head.revision.value &+ 1, next.previousCommitDigest == headDigest,
              next.policy == head.policy else {
            throw AccountTrustV2Rejection(.link, "successor does not follow the head")
        }
    }

    static func verifySuccessor(head: AccountTrustStateV2, headDigest: Data, next: AccountTrustStateV2) throws -> AccountVerifiedTrustStateV2 {
        try checkLink(head: head, headDigest: headDigest, next: next)
        let policy = head.policy
        let kind = next.transition.kind
        guard [AccountTrustV2.admission, AccountTrustV2.revocation, AccountTrustV2.suspension, AccountTrustV2.recovery, AccountTrustV2.roleChange].contains(kind) else {
            throw AccountTrustV2Rejection(.refusedTransition, "transition \(kind) is refused")
        }
        guard let signer = head.member(next.signerDeviceID) else { throw AccountTrustV2Rejection(.unauthorized, "signer is no member of the head") }
        let authority = AccountTrustAuthorityV2(signer)
        switch authority {
        case .node:
            if policy.noOperatorAdmission { throw AccountTrustV2Rejection(.policy, "the chain refuses operator changes") }
            guard [AccountTrustV2.admission, AccountTrustV2.revocation, AccountTrustV2.suspension].contains(kind) else {
                throw AccountTrustV2Rejection(.unauthorized, "the Node may only admit and remove")
            }
        case .recovery:
            guard kind == AccountTrustV2.recovery else { throw AccountTrustV2Rejection(.unauthorized, "a recovery key signs only its own use") }
        case .admin, .member:
            guard kind != AccountTrustV2.recovery else { throw AccountTrustV2Rejection(.unauthorized, "only a recovery key signs a recovery") }
        case .none:
            throw AccountTrustV2Rejection(.unauthorized, "signer has no authority on this verifier")
        }
        guard verify(signer, AccountTrustTranscriptV2.state(next), next.signature) else { throw AccountTrustV2Rejection(.signature, "state signature") }

        // The member changes match the transition.
        var removed: [AccountTrustRecordV2] = [], added: [AccountTrustRecordV2] = [], changed: [AccountTrustRecordV2] = []
        var previous: [AccountDeviceID: AccountTrustRecordV2] = [:]
        let headByID = Dictionary(uniqueKeysWithValues: head.members.map { ($0.deviceID, $0) })
        let nextByID = Dictionary(uniqueKeysWithValues: next.members.map { ($0.deviceID, $0) })
        for prior in head.members {
            if let current = nextByID[prior.deviceID] {
                if AccountTrustTranscriptV2.signedRecord(prior) != AccountTrustTranscriptV2.signedRecord(current) {
                    changed.append(current)
                    previous[prior.deviceID] = prior
                }
            } else {
                removed.append(prior)
                previous[prior.deviceID] = prior
            }
        }
        for current in next.members where headByID[current.deviceID] == nil { added.append(current) }
        let touched: [AccountTrustRecordV2]
        switch kind {
        case AccountTrustV2.admission:
            guard added.count == 1, removed.isEmpty, changed.isEmpty else { throw AccountTrustV2Rejection(.transitionMismatch, "an admission adds one member") }
            touched = added
        case AccountTrustV2.revocation, AccountTrustV2.suspension:
            guard !removed.isEmpty, added.isEmpty, changed.isEmpty, kind != AccountTrustV2.suspension || removed.count == 1 else {
                throw AccountTrustV2Rejection(.transitionMismatch, "a removal only removes")
            }
            touched = removed
        case AccountTrustV2.recovery:
            guard !removed.isEmpty, added.count == 1, changed.isEmpty else { throw AccountTrustV2Rejection(.transitionMismatch, "a recovery removes its key and adds one device") }
            touched = removed
        default:
            guard !changed.isEmpty, added.isEmpty, removed.isEmpty else { throw AccountTrustV2Rejection(.transitionMismatch, "a role change only re-signs") }
            touched = changed
        }
        guard next.transition.targetDeviceIDs == sortedIDs(touched) else { throw AccountTrustV2Rejection(.transitionMismatch, "targets are not the members the transition changes") }
        let priors = kind == AccountTrustV2.admission ? [] : touched.compactMap { previous[$0.deviceID] }
        guard next.transition.priorRecordDigests.count == priors.count,
              zip(next.transition.priorRecordDigests, priors).allSatisfy({ $0.deviceID == $1.deviceID && $0.recordDigest == AccountTrustTranscriptV2.recordDigest($1) }) else {
            throw AccountTrustV2Rejection(.transitionMismatch, "prior record digests")
        }

        // New and re-signed records: this revision, this signer, and their own keys; then their signatures.
        let fresh = kind == AccountTrustV2.roleChange ? changed : added
        for record in fresh {
            guard record.revision == next.revision, record.signerDeviceID == signer.deviceID else {
                throw AccountTrustV2Rejection(.transitionMismatch, "a new or re-signed record is signed by the state's signer at its revision")
            }
            if kind == AccountTrustV2.roleChange {
                let prior = previous[record.deviceID]!
                guard prior.personID == record.personID, prior.kind == record.kind, prior.platform == record.platform, prior.suite == record.suite,
                      prior.signingKey == record.signingKey, prior.agreementKey == record.agreementKey, prior.role != record.role, record.kind != AccountTrustV2.kindNode else {
                    throw AccountTrustV2Rejection(.transitionMismatch, "a role change changes the role alone")
                }
                continue
            }
            guard record.kind != AccountTrustV2.kindNode else { throw AccountTrustV2Rejection(.transitionMismatch, "the Node is fixed for the chain's life") }
            for prior in head.members where sharesAKey(prior, record) {
                throw AccountTrustV2Rejection(.transitionMismatch, "a new member reuses a member's key")
            }
        }
        for record in fresh where !verify(signer, AccountTrustTranscriptV2.record(record), record.signature) {
            throw AccountTrustV2Rejection(.signature, "record signature")
        }

        // Who may do this.
        let commitDigest = AccountTrustTranscriptV2.commitDigest(next)
        let act: AccountTrustActV2
        var noticed: [AccountTrustRecordV2] = []
        switch kind {
        case AccountTrustV2.admission:
            let new = added[0]
            let existing = personExists(head.members, new.personID)
            switch authority {
            case .member:
                guard new.personID == signer.personID, new.role == signer.role else {
                    throw AccountTrustV2Rejection(.unauthorized, "a member admits only their own person's devices, with their role")
                }
            case .node:
                guard new.kind == AccountTrustV2.kindDevice else { throw AccountTrustV2Rejection(.unauthorized, "the Node admits only devices") }
                guard existing || new.role == AccountTrustV2.roleMember else { throw AccountTrustV2Rejection(.unauthorized, "the Node admits a new person only as a member") }
            default: break
            }
            if authority == .node { act = .operatorAdmission } else if !existing { act = .admissionNewPerson } else if new.personID == signer.personID { act = .admissionOwnPerson } else { act = .admissionOtherPerson }
            if authority != .admin { noticed = [new] }
        case AccountTrustV2.revocation, AccountTrustV2.suspension:
            var own = true
            for target in removed {
                guard target.kind != AccountTrustV2.kindNode else { throw AccountTrustV2Rejection(.unauthorized, "the Node cannot be removed") }
                if target.personID != signer.personID || authority == .node {
                    own = false
                    if authority == .member { throw AccountTrustV2Rejection(.unauthorized, "a member removes only their own person's devices") }
                }
            }
            act = authority == .node ? .operatorRemoval : own ? .removalOwnPerson : .removalOtherPerson
            if authority == .node { noticed = removed }
        case AccountTrustV2.recovery:
            let new = added[0]
            guard removed.contains(where: { $0.deviceID == signer.deviceID }), new.kind == AccountTrustV2.kindDevice else {
                throw AccountTrustV2Rejection(.transitionMismatch, "a recovery removes its own key and adds one device")
            }
            guard new.personID == signer.personID else { throw AccountTrustV2Rejection(.unauthorized, "a recovery adds a device for its own person") }
            guard new.role == signer.role else { throw AccountTrustV2Rejection(.unauthorized, "a recovery adds a device with its key's role") }
            guard removed.count <= 2 else { throw AccountTrustV2Rejection(.unauthorized, "a recovery removes at most one device beside its key") }
            for target in removed where target.deviceID != signer.deviceID {
                guard target.personID == signer.personID, deviceLike(target), personDevices(head.members, signer.personID) == AccountTrustV2.maximumDevicesPerPerson else {
                    throw AccountTrustV2Rejection(.unauthorized, "a recovery replaces one of its person's devices only at the cap")
                }
            }
            act = .recovery
            if signer.role != AccountTrustV2.roleAdmin { noticed = [new] }
        default:
            guard authority == .admin else { throw AccountTrustV2Rejection(.unauthorized, "only an admin changes a role") }
            let person = changed[0].personID
            guard changed.allSatisfy({ $0.personID == person }), !person.isZero else { throw AccountTrustV2Rejection(.transitionMismatch, "a role change re-signs one person") }
            guard head.members.allSatisfy({ $0.personID != person || previous[$0.deviceID] != nil }) else {
                throw AccountTrustV2Rejection(.transitionMismatch, "a role change re-signs every record of its person")
            }
            act = .roleChange
        }
        try checkResult(policy: policy, members: next.members)
        let notices = noticed.map {
            AccountTrustAdminNoticeV2(act: act, revision: next.revision, commitDigest: commitDigest, signerDeviceID: signer.deviceID, deviceID: $0.deviceID, personID: $0.personID, kind: $0.kind, platform: $0.platform)
        }
        return AccountVerifiedTrustStateV2(state: next, commitDigest: commitDigest, act: act, notices: notices)
    }

    // MARK: Caps and consistency

    /// Only the Node record has the zero person (the decoder refuses it on any other kind), so every other record counts
    /// against its person.
    static func checkResult(policy: AccountTrustPolicyV2, members: [AccountTrustRecordV2]) throws {
        var nodes = 0
        var devices: [AccountPersonID: Int] = [:], recoveries: [AccountPersonID: Int] = [:]
        for member in members {
            if member.kind == AccountTrustV2.kindNode { nodes += 1 } else if member.kind == AccountTrustV2.kindRecovery { recoveries[member.personID, default: 0] += 1 } else {
                devices[member.personID, default: 0] += 1
            }
        }
        guard nodes == AccountTrustV2.nodesPerState else { throw AccountTrustV2Rejection(.cap, "a state has exactly one Node and at most 512 members") }
        guard devices.values.allSatisfy({ $0 <= AccountTrustV2.maximumDevicesPerPerson }) else { throw AccountTrustV2Rejection(.cap, "a person has at most 10 devices") }
        guard recoveries.values.allSatisfy({ $0 <= AccountTrustV2.maximumRecoveryKeysPerPerson }) else { throw AccountTrustV2Rejection(.cap, "a person has at most one recovery key") }
        var roles: [AccountPersonID: String] = [:]
        var admins = 0
        for member in members where member.kind != AccountTrustV2.kindNode {
            if let role = roles[member.personID], role != member.role { throw AccountTrustV2Rejection(.consistency, "every record of a person carries the same role") }
            roles[member.personID] = member.role
            if member.role == AccountTrustV2.roleAdmin, member.kind == AccountTrustV2.kindDevice || member.kind == AccountTrustV2.kindRecovery { admins += 1 }
        }
        guard admins > 0 else { throw AccountTrustV2Rejection(.consistency, "no state leaves zero admins") }
        guard policy.audience != .personal || roles.count == 1 else { throw AccountTrustV2Rejection(.consistency, "a personal chain has one person") }
    }

    // MARK: Helpers

    static func deviceLike(_ record: AccountTrustRecordV2) -> Bool { record.kind != AccountTrustV2.kindNode && record.kind != AccountTrustV2.kindRecovery }

    static func personDevices(_ members: [AccountTrustRecordV2], _ person: AccountPersonID) -> Int {
        members.filter { $0.personID == person && deviceLike($0) }.count
    }

    static func personExists(_ members: [AccountTrustRecordV2], _ person: AccountPersonID) -> Bool {
        !person.isZero && members.contains { $0.personID == person }
    }

    /// Compares the keys of two p256-v1 records. A record of any other suite is never compared, even by a verifier that
    /// knows its suite: such a collision costs that record its authority, never the state its acceptance.
    static func sharesAKey(_ left: AccountTrustRecordV2, _ right: AccountTrustRecordV2) -> Bool {
        guard left.suite == AccountTrustV2.suiteP256, right.suite == AccountTrustV2.suiteP256 else { return false }
        let leftKeys = [left.signingKey, left.agreementKey]
        return leftKeys.contains(right.signingKey) || leftKeys.contains(right.agreementKey)
    }

    static func sortedIDs(_ members: [AccountTrustRecordV2]) -> [AccountDeviceID] {
        members.map(\.deviceID).sorted(by: AccountTrustCodecV2.precedes)
    }

    /// ECDSA P-256 over SHA-256 of the transcript, by the signer's record signing key; low-S only.
    static func verify(_ signer: AccountTrustRecordV2, _ transcript: Data, _ signature: Data) -> Bool {
        guard (try? AccountWireCodec.validateLowSSignature(signature)) != nil,
              let key = try? P256.Signing.PublicKey(x963Representation: signer.signingKey),
              let parsed = try? P256.Signing.ECDSASignature(rawRepresentation: signature) else { return false }
        return key.isValidSignature(parsed, for: transcript)
    }
}

import CryptoKit
import Foundation
import PlainpostAccountProtocol

/// A verified successor this device installed, with what the chain made of it (its act and admin notices).
public struct AccountTrustAcceptedV2: Sendable {
    public let entry: NodeTrustHistoryEntryV2
    public let verified: AccountVerifiedTrustStateV2
}

/// A change signed by a member of a key suite this build does not know: a newer Plainpost made it. It is never
/// tampering: the person is told to update (trust-transcript.md, Suites).
public struct AccountTrustUpdateRequired: Error, Equatable, Sendable {
    public let revision: UInt64
}

/// Who a join admits: the approver's own person with the approver's role (any member), or a new person with a role
/// (an admin only).
public enum NodeJoinAdmission: Equatable, Sendable {
    case ownPerson
    case newPerson(role: String)
}

/// Device-local coordinator for a Node account's signed trust chain (trust v2). The Sync Node orders and relays
/// changes; every state is believed only after `AccountTrustChainV2` verified it from this device's own checkpoint (or
/// from genesis) and its evidence passed the rules below.
public actor AccountTrustCoordinator {
    private let accountID: PlainpostAccountID
    private let deviceID: AccountDeviceID
    private let platform: AccountPlatform
    private let deviceIdentity: AccountDeviceIdentity
    private let trustStore: AccountTrustStore
    private let now: @Sendable () -> Date
    private let random: @Sendable (Int) throws -> Data
    private var storeState: AccountTrustStoreState?

    public init(
        accountID: PlainpostAccountID,
        deviceID: AccountDeviceID,
        platform: AccountPlatform,
        deviceIdentity: AccountDeviceIdentity,
        trustStore: AccountTrustStore,
        now: @escaping @Sendable () -> Date = Date.init,
        random: @escaping @Sendable (Int) throws -> Data = AccountRandom.secure
    ) throws {
        guard platform.isDevice else { throw AccountProtocolError.invalidTransition }
        self.accountID = accountID
        self.deviceID = deviceID
        self.platform = platform
        self.deviceIdentity = deviceIdentity
        self.trustStore = trustStore
        self.now = now
        self.random = random
        storeState = try trustStore.loadState(for: accountID)
    }

    private var sign: AccountTrustBuilderV2.Sign { { [deviceIdentity] in try deviceIdentity.signature(for: $0) } }

    // MARK: Reading

    /// The verified head entry, nil before this device holds the chain.
    public func currentHead() throws -> NodeTrustHistoryEntryV2? {
        try trustStore.withAccountFence(for: accountID) {
            try reconcilePersistedState()
            return storeState?.head
        }
    }

    /// The verified head state.
    public func currentState() throws -> AccountTrustStateV2? { try currentHead()?.state }

    /// The device-local checkpoint this device resumes from.
    public func checkpoint() throws -> AccountTrustCheckpointV2? {
        try trustStore.withAccountFence(for: accountID) {
            try reconcilePersistedState()
            return storeState?.checkpoint
        }
    }

    /// The latest verified entries this device keeps, oldest first, ending at the head.
    public func recentHistory() throws -> [NodeTrustHistoryEntryV2] {
        try trustStore.withAccountFence(for: accountID) {
            try reconcilePersistedState()
            return storeState?.recent ?? []
        }
    }

    /// Runs `body` over the kept entries inside the account's fence, so what it derives and writes can't race an
    /// install, here or in the other process.
    func withInstalledHistory<T>(_ body: ([NodeTrustHistoryEntryV2]) throws -> T) throws -> T {
        try trustStore.withAccountFence(for: accountID) {
            try reconcilePersistedState()
            return try body(storeState?.recent ?? [])
        }
    }

    /// This device's own record in the head.
    public func ownRecord() throws -> AccountTrustRecordV2? { try currentState()?.member(deviceID) }

    // MARK: Accepting

    /// Verifies `entries` as successors of this device's head (or, holding none, as a chain from genesis) and installs
    /// them. An entry this device already holds is skipped; one that conflicts with it is `equivocation`.
    @discardableResult
    public func acceptHistory(_ entries: [NodeTrustHistoryEntryV2]) throws -> [AccountTrustAcceptedV2] {
        try trustStore.withAccountFence(for: accountID) {
            try reconcilePersistedState()
            var chain: AccountTrustChainV2
            if let storeState {
                chain = try AccountTrustChainV2(checkpoint: storeState.checkpoint, head: storeState.head.state)
            } else {
                chain = AccountTrustChainV2()
            }
            var accepted: [AccountTrustAcceptedV2] = []
            for entry in entries {
                guard entry.state.accountID == accountID else { throw AccountProtocolError.invalidTransition }
                if let head = chain.head, entry.state.revision <= head.revision {
                    // Already held: the same commit at the same position, or one the window remembers.
                    let held = (storeState?.recent ?? []) + accepted.map(\.entry)
                    if let same = held.first(where: { $0.state.revision == entry.state.revision }) {
                        guard same.commitDigest == entry.commitDigest else { throw AccountProtocolError.equivocation }
                        continue
                    }
                    guard entry.state.revision != head.revision else { throw AccountProtocolError.equivocation }
                    throw AccountProtocolError.rollback
                }
                let verified = try Self.append(entry, to: &chain)
                accepted.append(AccountTrustAcceptedV2(entry: entry, verified: verified))
            }
            guard !accepted.isEmpty, let checkpoint = chain.checkpoint else { return [] }
            storeState = try trustStore.install(accepted.map(\.entry), checkpoint: checkpoint, expected: storeState)
            return accepted
        }
    }

    /// A chain verifier that continues from this device's head (or from genesis), with the checkpoint it starts from
    /// (nil from genesis): a caller that must read a whole chain before it keeps any of it (a join, a recovery)
    /// verifies page by page with `append`, then installs with `installVerified(_:from:tail:)`.
    func chainFromHead() throws -> (chain: AccountTrustChainV2, start: AccountTrustCheckpointV2?) {
        try trustStore.withAccountFence(for: accountID) {
            try reconcilePersistedState()
            guard let storeState else { return (AccountTrustChainV2(), nil) }
            return (try AccountTrustChainV2(checkpoint: storeState.checkpoint, head: storeState.head.state), storeState.checkpoint)
        }
    }

    /// Installs `chain`, which the caller verified entry by entry with `append` from `start` (`chainFromHead()`);
    /// `tail` is its latest entries, ending at its head.
    ///
    /// The store may have moved since `start`: the other process (the Mac service's trust sync) installs what the Node
    /// serves it while a join or recovery pages. Then `chain` is kept only if it continues the store's current head: a
    /// store at or past its head must hold that same head, and a store behind it must be the predecessor of the first
    /// `tail` entry after it (which `tail` is re-verified from). Anything else is `equivocation`: two histories from one
    /// start, or one this device can no longer match because `tail` doesn't reach back to the store's head.
    func installVerified(_ chain: AccountTrustChainV2, from start: AccountTrustCheckpointV2?, tail: [NodeTrustHistoryEntryV2]) throws {
        try trustStore.withAccountFence(for: accountID) {
            try reconcilePersistedState()
            guard let last = tail.last, let head = chain.head, let checkpoint = chain.checkpoint, last.state == head, head.accountID == accountID else { throw AccountProtocolError.invalidTransition }
            guard let current = storeState else {
                // Holding nothing, the store can only have started from nothing too.
                guard start == nil else { throw AccountRuntimeError.corruptSecret }
                storeState = try trustStore.install(AccountTrustStore.window(tail), checkpoint: checkpoint, expected: nil)
                return
            }
            if current.checkpoint == start {
                guard head.revision > current.head.state.revision else { return }
                storeState = try trustStore.install(AccountTrustStore.window(tail), checkpoint: checkpoint, expected: current)
                return
            }
            let stored = current.head.state.revision.value
            if stored >= head.revision.value {
                guard current.recent.first(where: { $0.state.revision == head.revision })?.commitDigest == chain.headDigest else {
                    throw AccountProtocolError.equivocation
                }
                return
            }
            let rest = tail.filter { $0.state.revision.value > stored }
            guard let first = rest.first, first.state.revision.value == stored + 1, first.state.previousCommitDigest == current.head.commitDigest else {
                throw AccountProtocolError.equivocation
            }
            var resumed = try AccountTrustChainV2(checkpoint: current.checkpoint, head: current.head.state)
            for entry in rest { _ = try Self.append(entry, to: &resumed) }
            guard resumed.headDigest == chain.headDigest, let resumedCheckpoint = resumed.checkpoint else { throw AccountProtocolError.equivocation }
            storeState = try trustStore.install(rest, checkpoint: resumedCheckpoint, expected: current)
        }
    }

    /// Appends one entry: the chain's verdict, then the Node-account evidence rules. A signer of a suite this build
    /// does not know is `AccountTrustUpdateRequired`, but only for an entry that links to the head: an unlinked one is
    /// the chain's `.link` rejection first, whoever it names as signer (the Node's order, `ValidateNodeSuccessorV2`;
    /// trust-v2.json, node-append cases).
    static func append(_ entry: NodeTrustHistoryEntryV2, to chain: inout AccountTrustChainV2) throws -> AccountVerifiedTrustStateV2 {
        let head = chain.head
        try chain.checkLink(entry.state)
        if let head, let signer = head.member(entry.state.signerDeviceID), signer.suite != AccountTrustV2.suiteP256 {
            throw AccountTrustUpdateRequired(revision: entry.state.revision.value)
        }
        var next = chain
        let verified = try next.append(entry.state)
        try NodeAccountEvidenceRules.check(entry, head: head)
        chain = next
        return verified
    }

    private func reconcilePersistedState() throws {
        guard let persisted = try trustStore.loadState(for: accountID) else {
            if storeState != nil { throw AccountRuntimeError.corruptSecret }
            return
        }
        if storeState?.headValue != persisted.headValue { storeState = persisted }
    }

    private func requireHead() throws -> AccountTrustStateV2 {
        try reconcilePersistedState()
        guard let head = storeState?.head.state else { throw AccountProtocolError.invalidTransition }
        return head
    }

    /// This device's record in `head`, with authority to sign there.
    private func signer(in head: AccountTrustStateV2) throws -> AccountTrustRecordV2 {
        guard let own = head.member(deviceID), own.publicBundle == deviceIdentity.publicBundle, own.authority == .admin || own.authority == .member else {
            throw AccountProtocolError.invalidTransition
        }
        return own
    }

    /// Checks a candidate as every device will: from `head`, by the chain and the evidence rules.
    private static func verifyCandidate(_ entry: NodeTrustHistoryEntryV2, head: AccountTrustStateV2?) throws {
        var chain = AccountTrustChainV2()
        if let head { chain = try AccountTrustChainV2(checkpoint: AccountTrustCheckpointV2(accountID: head.accountID, epoch: head.epoch, revision: head.revision, commitDigest: head.commitDigest, policy: head.policy), head: head) }
        _ = try append(entry, to: &chain)
    }

    private func randomUUID() throws -> String {
        let bytes = try random(16)
        return try NodeAccountCrypto.uuidV4(bytes)
    }

    // MARK: Genesis

    /// The account's genesis from a verified v3 presentation (`purpose` genesis): this device as the first admin, a new
    /// person, the Node, and the chain's policy (`personal` for the owner's own account). Nothing is installed: the
    /// caller sends it to the Node and then accepts it with `acceptHistory`, which verifies it like any other history.
    public func makeNodeGenesis(presentation: NodeAccountPresentationV1, audience: AccountTrustAudienceV2 = .personal, noOperatorAdmission: Bool) throws -> NodeTrustHistoryEntryV2 {
        try trustStore.withAccountFence(for: accountID) {
            try reconcilePersistedState()
            guard storeState == nil, presentation.purpose == NodeAccountPresentationV1.purposeGenesis, presentation.nodeDeviceID != deviceID else { throw AccountProtocolError.invalidTransition }
            guard NodeAccountCrypto.verify(publicKey: presentation.signingPublicKey, transcript: presentation.transcript, signature: presentation.presentationSignature) else { throw AccountProtocolError.invalidSignature }
            let evidence = NodeTrustEvidenceV2.genesis(try NodeGenesisEvidenceV2(accountID: accountID, presentation: presentation))
            let epoch = AccountTrustEpoch(rawValue: try PositiveUInt64(1))
            let one = try PositiveUInt64(1)
            let person = try AccountPersonID(randomUUID())
            let owner = try AccountTrustBuilderV2.record(
                accountID: accountID, epoch: epoch, revision: one, deviceID: deviceID, personID: person, kind: AccountTrustV2.kindDevice,
                platform: platform.rawValue, role: AccountTrustV2.roleAdmin, bundle: deviceIdentity.publicBundle, signerDeviceID: deviceID, sign: sign
            )
            let node = try AccountTrustBuilderV2.record(
                accountID: accountID, epoch: epoch, revision: one, deviceID: presentation.nodeDeviceID, personID: .zero, kind: AccountTrustV2.kindNode,
                platform: "", role: "", bundle: AccountPublicKeyBundle(signingKey: presentation.signingPublicKey, agreementKey: presentation.agreementPublicKey),
                signerDeviceID: deviceID, sign: sign
            )
            let state = try AccountTrustBuilderV2.genesis(
                accountID: accountID, policy: AccountTrustPolicyV2(audience: audience, noOperatorAdmission: noOperatorAdmission),
                members: [owner, node], signerDeviceID: deviceID, evidenceDigest: evidence.digest, sign: sign
            )
            let entry = try NodeTrustHistoryEntryV2(state: state, evidence: evidence)
            try Self.verifyCandidate(entry, head: nil)
            return entry
        }
    }

    // MARK: Removal and role change

    /// A signed removal of `targets` on the head, without changing local trust. The caller has the Node order it and
    /// installs it only from the verified history the Node returns. Who may remove whom is the chain's rule: a member
    /// removes only their own person's devices, an admin anyone.
    public func makeRemovalCandidate(_ targets: [AccountDeviceID], suspended: Bool = false) throws -> NodeTrustHistoryEntryV2 {
        try trustStore.withAccountFence(for: accountID) {
            let head = try requireHead()
            _ = try signer(in: head)
            guard !targets.isEmpty, !suspended || targets.count == 1, targets.allSatisfy({ head.member($0) != nil && head.member($0)?.kind != AccountTrustV2.kindNode }) else {
                throw AccountProtocolError.invalidTransition
            }
            let state = try AccountTrustBuilderV2.successor(
                of: head, kind: suspended ? AccountTrustV2.suspension : AccountTrustV2.revocation, members: head.members.filter { !targets.contains($0.deviceID) },
                targets: targets, priorOf: targets, evidenceDigest: nil, signerDeviceID: deviceID, sign: sign
            )
            let entry = try NodeTrustHistoryEntryV2(state: state, evidence: nil)
            try Self.verifyCandidate(entry, head: head)
            return entry
        }
    }

    public func makeRemovalCandidate(_ target: AccountDeviceID, suspended: Bool = false) throws -> NodeTrustHistoryEntryV2 {
        try makeRemovalCandidate([target], suspended: suspended)
    }

    /// Changes `person`'s role: every record of the person re-signed with `role`. Only an admin may, and no change leaves
    /// the chain without an admin.
    public func makeRoleChange(person: AccountPersonID, role: String) throws -> NodeTrustHistoryEntryV2 {
        try trustStore.withAccountFence(for: accountID) {
            let head = try requireHead()
            guard try signer(in: head).authority == .admin, role == AccountTrustV2.roleAdmin || role == AccountTrustV2.roleMember else { throw AccountProtocolError.invalidTransition }
            let records = head.records(of: person)
            guard !person.isZero, !records.isEmpty, records.contains(where: { $0.role != role }) else { throw AccountProtocolError.invalidTransition }
            let revision = try AccountTrustBuilderV2.nextRevision(head.revision)
            let changed = try records.map { try AccountTrustBuilderV2.resigned($0, revision: revision, role: role, signerDeviceID: deviceID, sign: sign) }
            let state = try AccountTrustBuilderV2.successor(
                of: head, kind: AccountTrustV2.roleChange, members: head.members.filter { $0.personID != person } + changed,
                targets: records.map(\.deviceID), priorOf: records.map(\.deviceID), evidenceDigest: nil, signerDeviceID: deviceID, sign: sign
            )
            let entry = try NodeTrustHistoryEntryV2(state: state, evidence: nil)
            try Self.verifyCandidate(entry, head: head)
            return entry
        }
    }

    // MARK: Joins

    /// A join code for the Node this device trusts: a fresh offer, signed by this device, valid for `lifetime` (at
    /// most ten minutes). Any admin or member may show one.
    public func makeNodeJoinOffer(lifetime: TimeInterval = NodeAccountLimits.maximumOfferLifetime) throws -> NodeJoinOfferCandidate {
        try trustStore.withAccountFence(for: accountID) {
            let head = try requireHead()
            _ = try signer(in: head)
            guard lifetime > 0, lifetime <= NodeAccountLimits.maximumOfferLifetime, let node = head.nodeRecord else { throw AccountProtocolError.invalidTransition }
            let secret = try random(32)
            guard secret.count == 32, !secret.allSatisfy({ $0 == 0 }) else { throw AccountRuntimeError.cryptographicFailure }
            let macKey = NodeAccountCrypto.macKey(secret: secret)
            let created = NodeAccountTime.truncated(now())
            let unsigned = try NodeJoinOfferV1(
                offerID: NodeJoinOfferID(randomUUID()), accountID: accountID, nodeID: node.deviceID, creatorDeviceID: deviceID,
                macKeyDigest: NodeAccountTranscript.macKeyDigest(macKey), createdAt: created, expiresAt: created.addingTimeInterval(lifetime.rounded(.down)),
                signature: Data(repeating: 1, count: 64)
            )
            let offer = try unsigned.signed(deviceIdentity.signature(for: NodeAccountTranscript.joinOffer(unsigned)))
            return NodeJoinOfferCandidate(offer: offer, secret: secret, macKey: macKey)
        }
    }

    /// Checks a relayed join request without building anything, so the approver can show who asks before asking for
    /// local authentication.
    public func checkNodeJoinRequest(for offer: NodeJoinOfferCandidate, requestWire: Data, pendingWire: Data, requestMAC: Data) throws -> NodeJoinRequestCheck {
        try trustStore.withAccountFence(for: accountID) { try checkNodeJoinRequestUnfenced(for: offer, requestWire: requestWire, pendingWire: pendingWire, requestMAC: requestMAC) }
    }

    private func checkNodeJoinRequestUnfenced(for offer: NodeJoinOfferCandidate, requestWire: Data, pendingWire: Data, requestMAC: Data) throws -> NodeJoinRequestCheck {
        let head = try requireHead()
        let request = try NodeJoinRequestV2.decode(requestWire)
        let pending = try NodeJoinPendingV2.decode(pendingWire)
        guard NodeAccountCrypto.constantTimeEqual(NodeAccountCrypto.requestMAC(macKey: offer.macKey, request: request), requestMAC),
              NodeAccountTranscript.macKeyDigest(offer.macKey) == offer.offer.macKeyDigest,
              offer.offer.creatorDeviceID == deviceID, request.accountID == accountID,
              (try? NodeJoinEvidenceV2(offer: offer.offer, request: request, pending: pending)) != nil,
              pending.receivedAt >= offer.offer.createdAt.addingTimeInterval(-NodeAccountLimits.clockSkew), pending.receivedAt < offer.offer.expiresAt,
              // The Node judges the window with its own clock; this device only refuses a request that is plainly stale.
              now() < pending.expiresAt.addingTimeInterval(NodeAccountLimits.clockSkew)
        else { throw AccountProtocolError.invalidTrustHandshake }
        _ = try signer(in: head)
        guard head.nodeRecord?.deviceID == offer.offer.nodeID else { throw AccountProtocolError.invalidTransition }
        var existingMember = false
        for member in head.members where member.suite == AccountTrustV2.suiteP256 {
            let sameDevice = member.deviceID == request.deviceID
            let keys = [member.signingKey, member.agreementKey]
            let sameKey = keys.contains(request.publicBundle.signingKey) || keys.contains(request.publicBundle.agreementKey)
            // A member's ID with other keys, or a member's keys under another ID, is never a join.
            guard sameDevice == sameKey, !sameDevice || (member.kind == AccountTrustV2.kindDevice && member.platform == request.platform && member.publicBundle == request.publicBundle) else {
                throw AccountProtocolError.invalidTrustHandshake
            }
            existingMember = existingMember || sameDevice
        }
        return NodeJoinRequestCheck(request: request, pending: pending, existingMember: existingMember)
    }

    /// Checks the relayed request and builds its admission, after the user confirmed with local authentication. A
    /// member admits for their own person with their role; an admin may admit a new person (`admission`). A device
    /// already in the head with the same keys needs no commit.
    public func makeNodeJoinApproval(
        for offer: NodeJoinOfferCandidate, requestWire: Data, pendingWire: Data, requestMAC: Data, admission: NodeJoinAdmission = .ownPerson, authenticationConfirmed: Bool
    ) throws -> NodeJoinApprovalCandidate {
        try trustStore.withAccountFence(for: accountID) {
            let checked = try checkNodeJoinRequestUnfenced(for: offer, requestWire: requestWire, pendingWire: pendingWire, requestMAC: requestMAC)
            guard authenticationConfirmed else { throw AccountProtocolError.invalidTrustHandshake }
            if checked.existingMember { return NodeJoinApprovalCandidate(request: checked.request, entry: nil) }
            let head = try requireHead()
            let own = try signer(in: head)
            let person: AccountPersonID, role: String
            switch admission {
            case .ownPerson:
                person = own.personID; role = own.role
            case .newPerson(let newRole):
                guard own.authority == .admin, newRole == AccountTrustV2.roleAdmin || newRole == AccountTrustV2.roleMember else { throw AccountProtocolError.invalidTransition }
                person = try AccountPersonID(randomUUID()); role = newRole
            }
            let evidence = NodeTrustEvidenceV2.join(try NodeJoinEvidenceV2(offer: offer.offer, request: checked.request, pending: checked.pending))
            let admitted = try AccountTrustBuilderV2.record(
                accountID: accountID, epoch: head.epoch, revision: try AccountTrustBuilderV2.nextRevision(head.revision), deviceID: checked.request.deviceID,
                personID: person, kind: AccountTrustV2.kindDevice, platform: checked.request.platform, role: role, bundle: checked.request.publicBundle,
                signerDeviceID: deviceID, sign: sign
            )
            let state = try AccountTrustBuilderV2.successor(
                of: head, kind: AccountTrustV2.admission, members: head.members + [admitted], targets: [admitted.deviceID], priorOf: [],
                evidenceDigest: evidence.digest, signerDeviceID: deviceID, sign: sign
            )
            let entry = try NodeTrustHistoryEntryV2(state: state, evidence: evidence)
            try Self.verifyCandidate(entry, head: head)
            return NodeJoinApprovalCandidate(request: checked.request, entry: entry)
        }
    }

    // MARK: Recovery keys

    /// The evidence a new recovery key signs for this device's person and role, bound to the head's Node.
    public func recoveryMemberDraft(recoveryDeviceID: AccountDeviceID, publicBundle: AccountPublicKeyBundle) throws -> RecoveryMemberEvidenceV2 {
        try trustStore.withAccountFence(for: accountID) {
            let head = try requireHead()
            let own = try signer(in: head)
            guard let node = head.nodeRecord else { throw AccountProtocolError.invalidTransition }
            return try RecoveryMemberEvidenceV2(
                accountID: accountID, deviceID: recoveryDeviceID, personID: own.personID, role: own.role, nodeID: node.deviceID,
                nodeSigningKeyDigest: NodeAccountCrypto.sha256(node.signingKey), publicBundle: publicBundle, issuedAt: now(), selfSignature: Data(repeating: 1, count: 64)
            )
        }
    }

    /// Adds a recovery key to the head, after the user confirmed with local authentication. `evidence` is the key's
    /// signed evidence (`RecoveryKey.memberEvidence`): only its public half and signature reach here, so on the Mac the
    /// seed never leaves the app. Nothing is installed: the caller has the Node order it.
    public func makeRecoveryMemberAdmission(evidence: RecoveryMemberEvidenceV2, authenticationConfirmed: Bool) throws -> NodeTrustHistoryEntryV2 {
        try trustStore.withAccountFence(for: accountID) {
            guard authenticationConfirmed else { throw AccountProtocolError.invalidTrustHandshake }
            let head = try requireHead()
            _ = try signer(in: head)
            guard evidence.accountID == accountID, head.recoveryKey(of: evidence.personID) == nil,
                  AccountP256Signature.verify(publicKey: evidence.publicBundle.signingKey, transcript: evidence.transcript, signature: evidence.selfSignature)
            else { throw AccountProtocolError.invalidTransition }
            let wrapped = NodeTrustEvidenceV2.recoveryMember(evidence)
            let record = try AccountTrustBuilderV2.record(
                accountID: accountID, epoch: head.epoch, revision: try AccountTrustBuilderV2.nextRevision(head.revision), deviceID: evidence.deviceID,
                personID: evidence.personID, kind: AccountTrustV2.kindRecovery, platform: "", role: evidence.role, bundle: evidence.publicBundle,
                signerDeviceID: deviceID, sign: sign
            )
            let state = try AccountTrustBuilderV2.successor(
                of: head, kind: AccountTrustV2.admission, members: head.members + [record], targets: [record.deviceID], priorOf: [],
                evidenceDigest: wrapped.digest, signerDeviceID: deviceID, sign: sign
            )
            let entry = try NodeTrustHistoryEntryV2(state: state, evidence: wrapped)
            try Self.verifyCandidate(entry, head: head)
            return entry
        }
    }

    /// `makeRecoveryMemberAdmission(evidence:)` for a caller holding the key's identity.
    func makeRecoveryMemberAdmission(recoveryDeviceID: AccountDeviceID, recovery: AccountDeviceIdentity, authenticationConfirmed: Bool) throws -> NodeTrustHistoryEntryV2 {
        let draft = try recoveryMemberDraft(recoveryDeviceID: recoveryDeviceID, publicBundle: recovery.publicBundle)
        let evidence = try draft.signed(recovery.signature(for: draft.transcript))
        return try makeRecoveryMemberAdmission(evidence: evidence, authenticationConfirmed: authenticationConfirmed)
    }

    /// Uses a recovery key on this new device: the key signs the state that takes it out of `head`, with the
    /// `dropping` device the user named (only at the person's cap), and adds this device for the key's person with the
    /// key's role. `head` was verified by the caller. `recovery` holds the key's private keys only for this call.
    /// Nothing is installed: the caller has the Node order it, then accepts it.
    public func makeRecoveryUse(head: AccountTrustStateV2, recoveryDeviceID: AccountDeviceID, recovery: AccountDeviceIdentity, dropping: [AccountDeviceID] = []) throws -> NodeTrustHistoryEntryV2 {
        try trustStore.withAccountFence(for: accountID) {
            try reconcilePersistedState()
            guard head.accountID == accountID, let key = head.member(recoveryDeviceID), key.kind == AccountTrustV2.kindRecovery,
                  key.publicBundle == recovery.publicBundle, !dropping.contains(recoveryDeviceID), head.member(deviceID) == nil, dropping.count <= 1
            else { throw AccountProtocolError.invalidTransition }
            let targets = [recoveryDeviceID] + dropping
            let evidence = NodeTrustEvidenceV2.recoveryUse(try RecoveryUseEvidenceV2(accountID: accountID, recoveryDeviceID: recoveryDeviceID, newDeviceID: deviceID, issuedAt: now()))
            let keySign: AccountTrustBuilderV2.Sign = { try recovery.signature(for: $0) }
            let added = try AccountTrustBuilderV2.record(
                accountID: accountID, epoch: head.epoch, revision: try AccountTrustBuilderV2.nextRevision(head.revision), deviceID: deviceID, personID: key.personID,
                kind: AccountTrustV2.kindDevice, platform: platform.rawValue, role: key.role, bundle: deviceIdentity.publicBundle, signerDeviceID: recoveryDeviceID, sign: keySign
            )
            let state = try AccountTrustBuilderV2.successor(
                of: head, kind: AccountTrustV2.recovery, members: head.members.filter { !targets.contains($0.deviceID) } + [added], targets: targets, priorOf: targets,
                evidenceDigest: evidence.digest, signerDeviceID: recoveryDeviceID, sign: keySign
            )
            let entry = try NodeTrustHistoryEntryV2(state: state, evidence: evidence)
            try Self.verifyCandidate(entry, head: head)
            return entry
        }
    }

    // MARK: Notices

    /// The notices among `accepted` for a device that is `viewer`: every device hears of the setup tool's changes and
    /// of recovery keys (a security warning); admins also hear of every change no admin signed (Q1 c). A device isn't
    /// told of what it did itself.
    public static func notices(in accepted: [AccountTrustAcceptedV2], before predecessor: AccountTrustStateV2?, labels: [AccountDeviceID: String] = [:], viewer: AccountDeviceID?, now: Date = Date()) -> [NodeAccountTrustNotice] {
        var previous = predecessor
        var result: [NodeAccountTrustNotice] = []
        for item in accepted {
            defer { previous = item.entry.state }
            let state = item.entry.state, revision = state.revision.value
            guard state.signerDeviceID != viewer else { continue }
            let viewerIsAdmin = viewer.flatMap { (previous ?? state).member($0) ?? state.member($0) }?.authority == .admin
            switch item.verified.act {
            case .operatorAdmission:
                for notice in item.verified.notices {
                    result.append(.addedBySetupTool(deviceID: notice.deviceID, platform: notice.platform, label: labels[notice.deviceID] ?? item.joinLabel, revision: revision))
                }
            case .operatorRemoval:
                for notice in item.verified.notices { result.append(.removedBySetupTool(deviceID: notice.deviceID, revision: revision)) }
            case .recovery:
                if let added = state.members.first(where: { previous?.member($0.deviceID) == nil }) {
                    result.append(.addedByRecoveryKey(deviceID: added.deviceID, platform: added.platform, label: labels[added.deviceID], revision: revision, date: now))
                }
            case .admissionOwnPerson, .admissionNewPerson, .admissionOtherPerson:
                if case .recoveryMember(let member)? = item.entry.evidence {
                    result.append(.recoveryKeyAdded(deviceID: member.deviceID, signerDeviceID: state.signerDeviceID, signerLabel: labels[state.signerDeviceID], revision: revision, date: now))
                } else if viewerIsAdmin, let notice = item.verified.notices.first {
                    result.append(.addedByMember(deviceID: notice.deviceID, platform: notice.platform, label: labels[notice.deviceID] ?? item.joinLabel, signerDeviceID: notice.signerDeviceID, signerLabel: labels[notice.signerDeviceID], revision: revision))
                }
            case .removalOwnPerson, .removalOtherPerson:
                for target in state.transition.targetDeviceIDs where previous?.member(target)?.kind == AccountTrustV2.kindRecovery {
                    result.append(.recoveryKeyRemoved(deviceID: target, signerDeviceID: state.signerDeviceID, signerLabel: labels[state.signerDeviceID], revision: revision, date: now))
                }
            case .roleChange:
                if let target = state.transition.targetDeviceIDs.first, let record = state.member(target) {
                    let concernsViewer = viewer.map { state.member($0)?.personID == record.personID } ?? false
                    if concernsViewer || viewerIsAdmin {
                        result.append(.roleChanged(personID: record.personID.rawValue, role: record.role, signerDeviceID: state.signerDeviceID, signerLabel: labels[state.signerDeviceID], revision: revision))
                    }
                }
            case .genesis:
                break
            }
        }
        return result
    }
}

extension AccountTrustAcceptedV2 {
    /// The label a join's request carried, for a device the Node hasn't labelled yet.
    var joinLabel: String? {
        if case .join(let join)? = entry.evidence { return join.request.label }
        return nil
    }
}

// MARK: - Candidates and notices

/// A join code this device shows: the signed offer to register with the Node, and the secret only the code carries.
public struct NodeJoinOfferCandidate: Sendable {
    public let offer: NodeJoinOfferV1
    public let secret: Data
    /// HKDF(secret, "Plainpost.Join.MAC.v1"): what the Node holds.
    public let macKey: Data
}

/// A join request whose device signature, code MAC and Node record verified.
public struct NodeJoinRequestCheck: Sendable {
    public let request: NodeJoinRequestV2
    public let pending: NodeJoinPendingV2
    /// Already in the head with the same keys: no commit is needed.
    public let existingMember: Bool
}

/// A verified join request the approver can admit after local authentication.
public struct NodeJoinApprovalCandidate: Sendable {
    public let request: NodeJoinRequestV2
    /// The admission to send to the Node; nil when the device is already a member with the same keys, which needs no
    /// commit.
    public let entry: NodeTrustHistoryEntryV2?
}

/// A change a device shows when it first sees it: the setup tool's (the Node signed it), a recovery key's, and, for
/// admins, a change no admin signed (Q1 c). `platform` is the record's v2 platform ("" for a recovery key).
public enum NodeAccountTrustNotice: Hashable, Sendable, Codable {
    case addedBySetupTool(deviceID: AccountDeviceID, platform: String, label: String?, revision: UInt64)
    case removedBySetupTool(deviceID: AccountDeviceID, revision: UInt64)
    /// A recovery key added this device. No delay stands between a key's use and the device: this notice, at once on
    /// every other device, is the owner's warning. `date` is when this device accepted it.
    case addedByRecoveryKey(deviceID: AccountDeviceID, platform: String, label: String?, revision: UInt64, date: Date)
    /// A device added a recovery key.
    case recoveryKeyAdded(deviceID: AccountDeviceID, signerDeviceID: AccountDeviceID, signerLabel: String?, revision: UInt64, date: Date)
    /// A device removed a recovery key.
    case recoveryKeyRemoved(deviceID: AccountDeviceID, signerDeviceID: AccountDeviceID, signerLabel: String?, revision: UInt64, date: Date)
    /// A member admitted a device for their own person (admins only; an admin can undo it by removing the device).
    case addedByMember(deviceID: AccountDeviceID, platform: String, label: String?, signerDeviceID: AccountDeviceID, signerLabel: String?, revision: UInt64)
    /// An admin changed a person's role (shown to that person's devices and to admins).
    case roleChanged(personID: String, role: String, signerDeviceID: AccountDeviceID, signerLabel: String?, revision: UInt64)
}

// MARK: - The Node-account evidence rules

/// What a device checks of a v2 entry's evidence beyond the chain itself (`trust.ValidateNodeGenesisV2` and
/// `ValidateNodeSuccessorV2` without the Node's own offers, pending records and clock, which only the Node holds).
enum NodeAccountEvidenceRules {
    static func check(_ entry: NodeTrustHistoryEntryV2, head: AccountTrustStateV2?) throws {
        let state = entry.state
        guard let head else {
            // A genesis: the Node record is the presenting Node, with the presented keys.
            guard case .genesis(let genesis)? = entry.evidence, let node = state.nodeRecord, node.suite == AccountTrustV2.suiteP256,
                  genesis.accountID == state.accountID, genesis.nodeID == node.deviceID, genesis.signingKey == node.signingKey,
                  genesis.agreementKey == node.agreementKey, genesis.presentationVerifies
            else { throw AccountProtocolError.invalidTransition }
            return
        }
        guard let signer = head.member(state.signerDeviceID), !state.transition.targetDeviceIDs.contains(where: { head.member($0)?.kind == AccountTrustV2.kindNode }) else {
            throw AccountProtocolError.invalidTransition
        }
        switch (state.transition.kind, entry.evidence) {
        case (AccountTrustV2.admission, .join(let join)?):
            let offer = join.offer, request = join.request
            guard let node = head.nodeRecord, offer.nodeID == node.deviceID, offer.accountID == state.accountID, offer.creatorDeviceID == signer.deviceID,
                  AccountP256Signature.verify(publicKey: signer.signingKey, transcript: NodeAccountTranscript.joinOffer(offer), signature: offer.signature),
                  state.transition.targetDeviceIDs == [request.deviceID], let added = state.member(request.deviceID),
                  added.kind == AccountTrustV2.kindDevice, added.suite == AccountTrustV2.suiteP256, added.platform == request.platform,
                  added.publicBundle == request.publicBundle,
                  join.pending.receivedAt >= offer.createdAt.addingTimeInterval(-NodeAccountLimits.clockSkew), join.pending.receivedAt < offer.expiresAt
            else { throw AccountProtocolError.invalidTransition }
        case (AccountTrustV2.admission, .recoveryMember(let member)?):
            guard signer.kind == AccountTrustV2.kindDevice, let node = head.nodeRecord, member.accountID == state.accountID, member.nodeID == node.deviceID,
                  member.nodeSigningKeyDigest == NodeAccountCrypto.sha256(node.signingKey), state.transition.targetDeviceIDs == [member.deviceID],
                  let added = state.member(member.deviceID), added.kind == AccountTrustV2.kindRecovery, added.suite == AccountTrustV2.suiteP256,
                  added.personID == member.personID, added.role == member.role, added.publicBundle == member.publicBundle
            else { throw AccountProtocolError.invalidTransition }
        case (AccountTrustV2.revocation, .operatorRemoval(let removal)?):
            guard signer.kind == AccountTrustV2.kindNode, removal.accountID == state.accountID, removal.nodeID == signer.deviceID,
                  state.transition.targetDeviceIDs == [removal.targetDeviceID], head.member(removal.targetDeviceID)?.kind == AccountTrustV2.kindDevice
            else { throw AccountProtocolError.invalidTransition }
        case (AccountTrustV2.revocation, nil), (AccountTrustV2.suspension, nil):
            guard signer.kind != AccountTrustV2.kindNode else { throw AccountProtocolError.invalidTransition }
        case (AccountTrustV2.roleChange, nil):
            break
        case (AccountTrustV2.recovery, .recoveryUse(let use)?):
            guard use.accountID == state.accountID, use.recoveryDeviceID == state.signerDeviceID, !state.transition.targetDeviceIDs.contains(use.newDeviceID),
                  state.member(use.newDeviceID) != nil
            else { throw AccountProtocolError.invalidTransition }
        default:
            throw AccountProtocolError.invalidTransition
        }
    }
}

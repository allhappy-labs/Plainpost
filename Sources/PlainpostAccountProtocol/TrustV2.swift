import CryptoKit
import Foundation
import PlainpostProtocolTypes

// Trust v2 (Protocol/account-v1/trust-transcript.md, "Trust v2"): a record names a person, a kind, an open platform
// and a role; a state has no group key, so the commit is the signed state alone. It lives beside v1 until the runtime
// switches to it. The Go twin is Services/PlainpostGo/protocol/account/trust_v2.go and protocol/trust/v2_codec.go;
// both read Protocol/account-v1/fixtures/trust-v2.json.

/// A person inside one tenant, as its canonical lowercase UUID. The Node record carries the all-zero ID.
public struct AccountPersonID: Hashable, Sendable {
    public static let zero = AccountPersonID(validated: "00000000-0000-0000-0000-000000000000")
    public let rawValue: String
    private init(validated: String) { rawValue = validated }
    public init(_ wire: String) throws {
        guard wire.count == 36, UUID(uuidString: wire)?.uuidString.lowercased() == wire else { throw AccountProtocolError.invalidIdentifier }
        rawValue = wire
    }
    public var isZero: Bool { self == Self.zero }
}

/// The values a v2 verifier knows. A record of another kind, role or key suite is kept and has no authority; the keys of
/// another suite are never parsed.
public enum AccountTrustV2 {
    public static let kindDevice = "device"
    public static let kindNode = "node"
    public static let kindRecovery = "recovery"
    public static let roleAdmin = "admin"
    public static let roleMember = "member"
    public static let suiteP256 = "p256-v1"

    public static let genesis = "genesis"
    public static let admission = "admission"
    public static let revocation = "revocation"
    public static let suspension = "suspension"
    public static let recovery = "recovery"
    public static let roleChange = "role-change"
    /// Reserved: refused until specified.
    public static let rekey = "rekey", policyAmendment = "policy-amendment", nodeMove = "node-move"

    public static let stateKind = "account.trust-state.v2"
    public static let checkpointKind = "account.trust-checkpoint.v2"
    static let v1Kinds: Set<String> = ["account.trust-state-commit.v1", "account.trust-history-entry.v1"]

    /// The signed ceilings (Q2: 512 members).
    public static let maximumMembers = AccountV1Schema.trustStateV2MembersMaxItems
    public static let maximumDevicesPerPerson = AccountV1Schema.trustLimitsV2DevicesPerPersonValue
    public static let maximumRecoveryKeysPerPerson = AccountV1Schema.trustLimitsV2RecoveryKeysPerPersonValue
    public static let nodesPerState = AccountV1Schema.trustLimitsV2NodesPerStateValue
    public static let maximumStateWireBytes = AccountV1Schema.trustLimitsV2StateWireMaxBytesValue
    /// The longest key of a suite the verifier does not know.
    public static let maximumSuiteKeyBytes = AccountV1Schema.trustLimitsV2SuiteKeyMaxBytesValue
}

public enum AccountTrustAudienceV2: String, Hashable, Sendable { case personal, team }

/// Fixed at genesis for the chain's life. Every state carries and signs it, so a successor or checkpoint cannot change it
/// unsigned.
public struct AccountTrustPolicyV2: Hashable, Sendable {
    public let audience: AccountTrustAudienceV2
    public let noOperatorAdmission: Bool
    public init(audience: AccountTrustAudienceV2, noOperatorAdmission: Bool) { self.audience = audience; self.noOperatorAdmission = noOperatorAdmission }
}

public struct AccountTrustRecordV2: Hashable, Sendable {
    public let accountID: PlainpostAccountID
    public let epoch: AccountTrustEpoch
    public let revision: PositiveUInt64
    public let deviceID: AccountDeviceID
    public let personID: AccountPersonID
    public let kind: String
    public let platform: String
    public let role: String
    public let suite: String
    public let signingKey: Data
    public let agreementKey: Data
    public let signerDeviceID: AccountDeviceID
    public let signature: Data
}

public struct AccountTrustTransitionV2: Hashable, Sendable {
    public let kind: String
    public let targetDeviceIDs: [AccountDeviceID]
    public let priorRecordDigests: [AccountPriorRecordDigest]
    public let evidenceDigest: Data?
}

/// A complete v2 state, and its own commit.
public struct AccountTrustStateV2: Hashable, Sendable {
    public let accountID: PlainpostAccountID
    public let epoch: AccountTrustEpoch
    public let revision: PositiveUInt64
    public let previousCommitDigest: Data?
    public let transition: AccountTrustTransitionV2
    public let policy: AccountTrustPolicyV2
    public let members: [AccountTrustRecordV2]
    public let signerDeviceID: AccountDeviceID
    public let signature: Data

    public func member(_ id: AccountDeviceID) -> AccountTrustRecordV2? { members.first { $0.deviceID == id } }
}

/// A verified head a device resumes from, with the chain's policy, which the head signs. It is device-local: a verifier
/// never accepts one from a peer or the Node.
public struct AccountTrustCheckpointV2: Hashable, Sendable {
    public let accountID: PlainpostAccountID
    public let epoch: AccountTrustEpoch
    public let revision: PositiveUInt64
    public let commitDigest: Data
    public let policy: AccountTrustPolicyV2
    public init(accountID: PlainpostAccountID, epoch: AccountTrustEpoch, revision: PositiveUInt64, commitDigest: Data, policy: AccountTrustPolicyV2) {
        self.accountID = accountID; self.epoch = epoch; self.revision = revision; self.commitDigest = commitDigest; self.policy = policy
    }
}

public enum AccountTrustTranscriptV2 {
    private static func uuid(_ value: String) -> Data { AccountTranscript.uuid(value) }

    public static func record(_ value: AccountTrustRecordV2) -> Data {
        AccountTranscript.parts([
            Data("Plainpost.DeviceTrustRecord.v2".utf8), AccountTranscript.u16(2), uuid(value.accountID.rawValue), AccountTranscript.u64(value.epoch.value),
            AccountTranscript.u64(value.revision.value), uuid(value.deviceID.rawValue), uuid(value.personID.rawValue), Data(value.kind.utf8),
            Data(value.platform.utf8), Data(value.role.utf8), Data(value.suite.utf8), value.signingKey, value.agreementKey, uuid(value.signerDeviceID.rawValue),
        ])
    }

    public static func signedRecord(_ value: AccountTrustRecordV2) -> Data { record(value) + AccountTranscript.part(value.signature) }

    public static func recordDigest(_ value: AccountTrustRecordV2) -> Data { Data(SHA256.hash(data: signedRecord(value))) }

    public static func policy(_ value: AccountTrustPolicyV2) -> Data {
        AccountTranscript.parts([Data("Plainpost.TrustPolicy.v2".utf8), Data(value.audience.rawValue.utf8), AccountTranscript.u16(value.noOperatorAdmission ? 1 : 0)])
    }

    public static func transition(_ value: AccountTrustTransitionV2) -> Data {
        var values = [Data(value.kind.utf8), AccountTranscript.u16(UInt16(value.targetDeviceIDs.count))]
        values += value.targetDeviceIDs.map { uuid($0.rawValue) }
        values.append(AccountTranscript.u16(UInt16(value.priorRecordDigests.count)))
        value.priorRecordDigests.forEach { values += [uuid($0.deviceID.rawValue), $0.recordDigest] }
        values.append(value.evidenceDigest ?? Data())
        return AccountTranscript.parts(values)
    }

    public static func state(_ value: AccountTrustStateV2) -> Data {
        var values = [
            Data("Plainpost.TrustState.v2".utf8), AccountTranscript.u16(2), uuid(value.accountID.rawValue), AccountTranscript.u64(value.epoch.value),
            AccountTranscript.u64(value.revision.value), value.previousCommitDigest ?? Data(), transition(value.transition), policy(value.policy),
            AccountTranscript.u16(UInt16(value.members.count)),
        ]
        values += value.members.map(signedRecord)
        values.append(uuid(value.signerDeviceID.rawValue))
        return AccountTranscript.parts(values)
    }

    public static func signedState(_ value: AccountTrustStateV2) -> Data { state(value) + AccountTranscript.part(value.signature) }

    /// The v2 commit digest: SHA-256 of the signed state. It is the chain link, the checkpoint and the CAS identity.
    public static func commitDigest(_ value: AccountTrustStateV2) -> Data { Data(SHA256.hash(data: signedState(value))) }
}

/// The account.trust-state.v2 and account.trust-checkpoint.v2 wires: canonical JSON, keys sorted, no whitespace. A
/// decoder rebuilds the canonical bytes and compares, so an unknown, duplicate or differently cased key, a
/// non-canonical value or any whitespace is refused. Refusals are `AccountTrustV2Rejection`s.
public enum AccountTrustCodecV2 {
    private static let stateFields = ["accountID", "epoch", "kind", "members", "policy", "previousCommitDigest", "revision", "signature", "signerDeviceID", "transition"]
    private static let recordFields = ["accountID", "agreementKey", "deviceID", "epoch", "kind", "personID", "platform", "revision", "role", "signature", "signerDeviceID", "signingKey", "suite"]
    private static let transitionFields = ["evidenceDigest", "kind", "priorRecordDigests", "targetDeviceIDs"]
    private static let policyFields = ["audience", "noOperatorAdmission"]
    private static let checkpointFields = ["accountID", "commitDigest", "epoch", "kind", "policy", "revision"]

    // MARK: Encoding

    public static func encodeState(_ value: AccountTrustStateV2) -> Data {
        Data(stateJSON(value).utf8)
    }

    public static func encodeRecord(_ value: AccountTrustRecordV2) -> Data { Data(recordJSON(value).utf8) }

    private static func stateJSON(_ value: AccountTrustStateV2) -> String {
        NodeAccountJSON.object([
            ("accountID", NodeAccountJSON.string(value.accountID.rawValue)),
            ("epoch", NodeAccountJSON.string(value.epoch.wireValue)),
            ("kind", NodeAccountJSON.string(AccountTrustV2.stateKind)),
            ("members", "[" + value.members.map(recordJSON).joined(separator: ",") + "]"),
            ("policy", policyJSON(value.policy)),
            ("previousCommitDigest", value.previousCommitDigest.map(NodeAccountJSON.base64URL) ?? "null"),
            ("revision", NodeAccountJSON.string(value.revision.wireValue)),
            ("signature", NodeAccountJSON.base64URL(value.signature)),
            ("signerDeviceID", NodeAccountJSON.string(value.signerDeviceID.rawValue)),
            ("transition", NodeAccountJSON.object([
                ("evidenceDigest", value.transition.evidenceDigest.map(NodeAccountJSON.base64URL) ?? "null"),
                ("kind", NodeAccountJSON.string(value.transition.kind)),
                ("priorRecordDigests", "[" + value.transition.priorRecordDigests.map {
                    NodeAccountJSON.object([("deviceID", NodeAccountJSON.string($0.deviceID.rawValue)), ("recordDigest", NodeAccountJSON.base64URL($0.recordDigest))])
                }.joined(separator: ",") + "]"),
                ("targetDeviceIDs", "[" + value.transition.targetDeviceIDs.map { NodeAccountJSON.string($0.rawValue) }.joined(separator: ",") + "]"),
            ])),
        ])
    }

    private static func recordJSON(_ value: AccountTrustRecordV2) -> String {
        NodeAccountJSON.object([
            ("accountID", NodeAccountJSON.string(value.accountID.rawValue)),
            ("agreementKey", NodeAccountJSON.base64URL(value.agreementKey)),
            ("deviceID", NodeAccountJSON.string(value.deviceID.rawValue)),
            ("epoch", NodeAccountJSON.string(value.epoch.wireValue)),
            ("kind", NodeAccountJSON.string(value.kind)),
            ("personID", NodeAccountJSON.string(value.personID.rawValue)),
            ("platform", NodeAccountJSON.string(value.platform)),
            ("revision", NodeAccountJSON.string(value.revision.wireValue)),
            ("role", NodeAccountJSON.string(value.role)),
            ("signature", NodeAccountJSON.base64URL(value.signature)),
            ("signerDeviceID", NodeAccountJSON.string(value.signerDeviceID.rawValue)),
            ("signingKey", NodeAccountJSON.base64URL(value.signingKey)),
            ("suite", NodeAccountJSON.string(value.suite)),
        ])
    }

    private static func policyJSON(_ value: AccountTrustPolicyV2) -> String {
        NodeAccountJSON.object([("audience", NodeAccountJSON.string(value.audience.rawValue)), ("noOperatorAdmission", NodeAccountJSON.bool(value.noOperatorAdmission))])
    }

    public static func encodeCheckpoint(_ value: AccountTrustCheckpointV2) -> Data {
        NodeAccountJSON.data([
            ("accountID", NodeAccountJSON.string(value.accountID.rawValue)),
            ("commitDigest", NodeAccountJSON.base64URL(value.commitDigest)),
            ("epoch", NodeAccountJSON.string(value.epoch.wireValue)),
            ("kind", NodeAccountJSON.string(AccountTrustV2.checkpointKind)),
            ("policy", policyJSON(value.policy)),
            ("revision", NodeAccountJSON.string(value.revision.wireValue)),
        ])
    }

    // MARK: Decoding

    /// Reads one canonical v2 state. Refusals, in the spec's order: cap for more bytes than a state may have; malformed
    /// for a document that is not one strict JSON object; version for a v1 kind; malformed for any other kind; cap for
    /// more than 512 members; malformed for anything else (the field set included).
    public static func decodeState(_ data: Data) throws -> AccountTrustStateV2 {
        guard data.count <= AccountTrustV2.maximumStateWireBytes else { throw AccountTrustV2Rejection(.cap, "state document is too long") }
        // Keys are compared by their exact scalars, as Go's scanner compares them.
        let root: NodeAccountRawJSON.Object
        do { root = try NodeAccountRawJSON.object(data) } catch { throw AccountTrustV2Rejection(.malformed, "state document is not one JSON object") }
        let kind = root["kind"].flatMap { try? string($0) } ?? ""
        guard !AccountTrustV2.v1Kinds.contains(kind) else { throw AccountTrustV2Rejection(.version, "a v1 trust document") }
        guard kind == AccountTrustV2.stateKind else { throw AccountTrustV2Rejection(.malformed, "state kind") }
        // Counted before any member is read, and before the field set is checked.
        let memberDocuments: [Data]
        do { memberDocuments = try NodeAccountRawJSON.elements(root["members"] ?? Data(), maximumCount: AccountTrustV2.maximumMembers) } catch AccountProtocolError.oversized {
            throw AccountTrustV2Rejection(.cap, "more than 512 members")
        } catch { throw AccountTrustV2Rejection(.malformed, "members") }
        guard root.hasExactly(stateFields) else { throw AccountTrustV2Rejection(.malformed, "state fields") }
        let state: AccountTrustStateV2
        do { state = try decodeState(try root.dictionary(), memberDocuments: memberDocuments) } catch { throw AccountTrustV2Rejection(.malformed, "state is invalid") }
        guard encodeState(state) == data else { throw AccountTrustV2Rejection(.malformed, "state is not canonical") }
        return state
    }

    private static func decodeState(_ root: [String: Data], memberDocuments: [Data]) throws -> AccountTrustStateV2 {
        let accountID = try nonZeroAccount(try field(root, "accountID"))
        let epoch = try AccountTrustEpoch(wire: try string(try field(root, "epoch")))
        let revision = try PositiveUInt64(wire: try string(try field(root, "revision")))
        let previous = try optionalBytes(try field(root, "previousCommitDigest"), count: 32)
        let policy = try decodePolicy(try field(root, "policy"))
        let transition = try decodeTransition(try field(root, "transition"))
        guard (transition.kind == AccountTrustV2.genesis) == (previous == nil), !memberDocuments.isEmpty else { throw AccountProtocolError.malformedWire }
        var members: [AccountTrustRecordV2] = []
        for document in memberDocuments {
            let record = try decodeRecord(document)
            guard record.accountID == accountID, record.epoch == epoch, record.revision <= revision else { throw AccountProtocolError.malformedWire }
            if let last = members.last, !AccountTrustCodecV2.precedes(last.deviceID, record.deviceID) { throw AccountProtocolError.malformedWire }
            members.append(record)
        }
        return AccountTrustStateV2(
            accountID: accountID, epoch: epoch, revision: revision, previousCommitDigest: previous, transition: transition, policy: policy, members: members,
            signerDeviceID: try nonZeroDevice(try field(root, "signerDeviceID")), signature: try bytes(try field(root, "signature"), count: 64)
        )
    }

    /// Reads one record object (its fields only; the enclosing state checks the rest).
    public static func decodeRecord(_ data: Data) throws -> AccountTrustRecordV2 {
        let fields = try NodeAccountRawJSON.exact(data, recordFields)
        let kind = try string(try field(fields, "kind")), platform = try string(try field(fields, "platform")), role = try string(try field(fields, "role"))
        let suite = try string(try field(fields, "suite"))
        let personID = try AccountPersonID(try string(try field(fields, "personID")))
        guard validName(kind), platform.isEmpty || validName(platform), role.isEmpty || validName(role), validSuite(suite) else { throw AccountProtocolError.malformedWire }
        switch kind {
        case AccountTrustV2.kindDevice: guard !platform.isEmpty, !role.isEmpty, !personID.isZero else { throw AccountProtocolError.malformedWire }
        case AccountTrustV2.kindNode: guard platform.isEmpty, role.isEmpty, personID.isZero else { throw AccountProtocolError.malformedWire }
        case AccountTrustV2.kindRecovery: guard platform.isEmpty, !role.isEmpty, !personID.isZero else { throw AccountProtocolError.malformedWire }
        // Only the Node record carries the zero person.
        default: guard !personID.isZero else { throw AccountProtocolError.malformedWire }
        }
        let signingKey: Data, agreementKey: Data
        if suite == AccountTrustV2.suiteP256 {
            signingKey = try bytes(try field(fields, "signingKey"), count: 65)
            agreementKey = try bytes(try field(fields, "agreementKey"), count: 65)
            guard validPoint(signingKey), validPoint(agreementKey), signingKey != agreementKey else { throw AccountProtocolError.invalidPublicKey }
        } else {
            // A suite this verifier does not know: its keys are opaque bytes, never parsed; the record has no authority here.
            signingKey = try opaqueKey(try field(fields, "signingKey"))
            agreementKey = try opaqueKey(try field(fields, "agreementKey"))
        }
        return AccountTrustRecordV2(
            accountID: try nonZeroAccount(try field(fields, "accountID")), epoch: try AccountTrustEpoch(wire: try string(try field(fields, "epoch"))),
            revision: try PositiveUInt64(wire: try string(try field(fields, "revision"))), deviceID: try nonZeroDevice(try field(fields, "deviceID")),
            personID: personID, kind: kind, platform: platform, role: role, suite: suite, signingKey: signingKey, agreementKey: agreementKey,
            signerDeviceID: try nonZeroDevice(try field(fields, "signerDeviceID")), signature: try bytes(try field(fields, "signature"), count: 64)
        )
    }

    private static func decodeTransition(_ data: Data) throws -> AccountTrustTransitionV2 {
        let fields = try NodeAccountRawJSON.exact(data, transitionFields)
        let kind = try string(try field(fields, "kind"))
        guard validTransitionKind(kind) else { throw AccountProtocolError.malformedWire }
        let targets = try NodeAccountRawJSON.elements(try field(fields, "targetDeviceIDs"), maximumCount: AccountTrustV2.maximumMembers).map(nonZeroDevice)
        guard !targets.isEmpty, zip(targets, targets.dropFirst()).allSatisfy({ precedes($0, $1) }) else { throw AccountProtocolError.malformedWire }
        let priors = try NodeAccountRawJSON.elements(try field(fields, "priorRecordDigests"), maximumCount: AccountTrustV2.maximumMembers).map { document -> AccountPriorRecordDigest in
            let prior = try NodeAccountRawJSON.exact(document, ["deviceID", "recordDigest"])
            return try AccountPriorRecordDigest(deviceID: try nonZeroDevice(try field(prior, "deviceID")), recordDigest: try bytes(try field(prior, "recordDigest"), count: 32))
        }
        guard zip(priors, priors.dropFirst()).allSatisfy({ precedes($0.deviceID, $1.deviceID) }) else { throw AccountProtocolError.malformedWire }
        return AccountTrustTransitionV2(kind: kind, targetDeviceIDs: targets, priorRecordDigests: priors, evidenceDigest: try optionalBytes(try field(fields, "evidenceDigest"), count: 32))
    }

    private static func decodePolicy(_ data: Data) throws -> AccountTrustPolicyV2 {
        let fields = try NodeAccountRawJSON.exact(data, policyFields)
        guard let audience = AccountTrustAudienceV2(rawValue: try string(try field(fields, "audience"))) else { throw AccountProtocolError.malformedWire }
        return AccountTrustPolicyV2(audience: audience, noOperatorAdmission: try NodeAccountRawJSON.bool(try field(fields, "noOperatorAdmission")))
    }

    public static func decodeCheckpoint(_ data: Data) throws -> AccountTrustCheckpointV2 {
        let checkpoint: AccountTrustCheckpointV2
        do {
            let fields = try NodeAccountRawJSON.exact(data, checkpointFields)
            guard try string(try field(fields, "kind")) == AccountTrustV2.checkpointKind else { throw AccountProtocolError.malformedWire }
            checkpoint = AccountTrustCheckpointV2(
                accountID: try nonZeroAccount(try field(fields, "accountID")), epoch: try AccountTrustEpoch(wire: try string(try field(fields, "epoch"))),
                revision: try PositiveUInt64(wire: try string(try field(fields, "revision"))), commitDigest: try bytes(try field(fields, "commitDigest"), count: 32),
                policy: try decodePolicy(try field(fields, "policy"))
            )
        } catch { throw AccountTrustV2Rejection(.malformed, "checkpoint is not a v2 checkpoint") }
        guard encodeCheckpoint(checkpoint) == data else { throw AccountTrustV2Rejection(.malformed, "checkpoint is not canonical") }
        return checkpoint
    }

    // MARK: Primitives

    /// Raw device-ID byte order (the canonical lowercase spelling sorts the same way).
    static func precedes(_ left: AccountDeviceID, _ right: AccountDeviceID) -> Bool {
        AccountTranscript.uuid(left.rawValue).lexicographicallyPrecedes(AccountTranscript.uuid(right.rawValue))
    }

    /// ^[a-z][a-z0-9_]{0,15}$: a record kind, platform or role.
    static func validName(_ value: String) -> Bool {
        let bytes = Array(value.utf8)
        guard !bytes.isEmpty, bytes.count <= 16, (97 ... 122).contains(bytes[0]) else { return false }
        return bytes.dropFirst().allSatisfy { (97 ... 122).contains($0) || (48 ... 57).contains($0) || $0 == 95 }
    }

    /// ^[a-z][a-z0-9-]{0,15}$: a record's key suite.
    static func validSuite(_ value: String) -> Bool { validHyphenName(value, maximum: 16) }

    /// ^[a-z][a-z0-9-]{0,31}$.
    static func validTransitionKind(_ value: String) -> Bool { validHyphenName(value, maximum: 32) }

    /// ^[a-z][a-z0-9-]{0,maximum-1}$.
    private static func validHyphenName(_ value: String, maximum: Int) -> Bool {
        let bytes = Array(value.utf8)
        guard !bytes.isEmpty, bytes.count <= maximum, (97 ... 122).contains(bytes[0]) else { return false }
        return bytes.dropFirst().allSatisfy { (97 ... 122).contains($0) || (48 ... 57).contains($0) || $0 == 45 }
    }

    static func validPoint(_ value: Data) -> Bool {
        guard value.count == 65, value.first == 0x04 else { return false }
        return (try? P256.Signing.PublicKey(x963Representation: value)) != nil
    }

    private static func field(_ fields: [String: Data], _ name: String) throws -> Data {
        guard let value = fields[name] else { throw AccountProtocolError.malformedWire }
        return value
    }

    private static func string(_ data: Data) throws -> String { try NodeAccountRawJSON.string(data) }

    private static func nonZeroAccount(_ data: Data) throws -> PlainpostAccountID {
        let value = try PlainpostAccountID(try string(data))
        guard value.rawValue != AccountPersonID.zero.rawValue else { throw AccountProtocolError.invalidIdentifier }
        return value
    }

    private static func nonZeroDevice(_ data: Data) throws -> AccountDeviceID {
        let value = try AccountDeviceID(try string(data))
        guard value.rawValue != AccountPersonID.zero.rawValue else { throw AccountProtocolError.invalidIdentifier }
        return value
    }

    /// A key of a suite the verifier does not know: 1 to `maximumSuiteKeyBytes` bytes of canonical base64url.
    private static func opaqueKey(_ data: Data) throws -> Data {
        let text = try string(data)
        guard !text.isEmpty, text.utf8.count <= (AccountTrustV2.maximumSuiteKeyBytes * 4 + 2) / 3 else { throw AccountProtocolError.malformedWire }
        let decoded = try AccountWireCodec.decodeBase64URL(text)
        guard !decoded.isEmpty, decoded.count <= AccountTrustV2.maximumSuiteKeyBytes else { throw AccountProtocolError.malformedWire }
        return decoded
    }

    private static func bytes(_ data: Data, count: Int) throws -> Data { try AccountWireCodec.decodeBase64URL(try string(data), exactBytes: count) }

    private static func optionalBytes(_ data: Data, count: Int) throws -> Data? { data == Data("null".utf8) ? nil : try bytes(data, count: count) }
}

// MARK: - Building signed v2 states (the runtime's side)

extension AccountTrustRecordV2 {
    /// The record's keys as a P-256 bundle, for a `p256-v1` record; nil for a suite this verifier does not know.
    public var publicBundle: AccountPublicKeyBundle? {
        guard suite == AccountTrustV2.suiteP256 else { return nil }
        return try? AccountPublicKeyBundle(signingKey: signingKey, agreementKey: agreementKey)
    }

    /// What this verifier lets the record do.
    public var authority: AccountTrustAuthorityV2 { AccountTrustAuthorityV2(self) }

    /// The record as one of the platforms this app names; nil for a device of a platform it does not know (shown as
    /// "Other device") or a record of an unknown kind.
    public var knownPlatform: AccountPlatform? {
        switch kind {
        case AccountTrustV2.kindNode: .syncNode
        case AccountTrustV2.kindRecovery: .recovery
        case AccountTrustV2.kindDevice: AccountPlatform(rawValue: platform).flatMap { $0.isDevice ? $0 : nil }
        default: nil
        }
    }

    public var isAdmin: Bool { role == AccountTrustV2.roleAdmin }
}

extension AccountTrustStateV2 {
    /// The chain's one Node record.
    public var nodeRecord: AccountTrustRecordV2? { members.first { $0.kind == AccountTrustV2.kindNode } }

    /// The records of one person, in device-ID order.
    public func records(of person: AccountPersonID) -> [AccountTrustRecordV2] { members.filter { $0.personID == person } }

    /// The person's recovery key, if they have one.
    public func recoveryKey(of person: AccountPersonID) -> AccountTrustRecordV2? {
        members.first { $0.personID == person && $0.kind == AccountTrustV2.kindRecovery }
    }

    /// The state's position, as the Node names it.
    public var commitDigest: Data { AccountTrustTranscriptV2.commitDigest(self) }
}

/// Builds signed v2 records and states. A state is signed, encoded and decoded again, so what a builder returns has
/// passed the decoder's shape checks, as every state a verifier sees must have.
public enum AccountTrustBuilderV2 {
    public typealias Sign = (Data) throws -> Data

    public static func record(
        accountID: PlainpostAccountID, epoch: AccountTrustEpoch, revision: PositiveUInt64, deviceID: AccountDeviceID, personID: AccountPersonID,
        kind: String, platform: String, role: String, bundle: AccountPublicKeyBundle, signerDeviceID: AccountDeviceID, sign: Sign
    ) throws -> AccountTrustRecordV2 {
        let unsigned = AccountTrustRecordV2(
            accountID: accountID, epoch: epoch, revision: revision, deviceID: deviceID, personID: personID, kind: kind, platform: platform, role: role,
            suite: AccountTrustV2.suiteP256, signingKey: bundle.signingKey, agreementKey: bundle.agreementKey, signerDeviceID: signerDeviceID, signature: Data(count: 64)
        )
        return try resigned(unsigned, revision: revision, role: role, signerDeviceID: signerDeviceID, sign: sign)
    }

    /// `record` at `revision` with `role`, signed by `signerDeviceID` (a role change re-signs every record of a person).
    public static func resigned(_ record: AccountTrustRecordV2, revision: PositiveUInt64, role: String, signerDeviceID: AccountDeviceID, sign: Sign) throws -> AccountTrustRecordV2 {
        let unsigned = AccountTrustRecordV2(
            accountID: record.accountID, epoch: record.epoch, revision: revision, deviceID: record.deviceID, personID: record.personID, kind: record.kind,
            platform: record.platform, role: role, suite: record.suite, signingKey: record.signingKey, agreementKey: record.agreementKey,
            signerDeviceID: signerDeviceID, signature: Data(count: 64)
        )
        let signature = try sign(AccountTrustTranscriptV2.record(unsigned))
        return AccountTrustRecordV2(
            accountID: unsigned.accountID, epoch: unsigned.epoch, revision: unsigned.revision, deviceID: unsigned.deviceID, personID: unsigned.personID,
            kind: unsigned.kind, platform: unsigned.platform, role: unsigned.role, suite: unsigned.suite, signingKey: unsigned.signingKey,
            agreementKey: unsigned.agreementKey, signerDeviceID: unsigned.signerDeviceID, signature: try AccountWireCodec.normalizedLowSSignature(signature)
        )
    }

    /// A genesis: the admin device and the Node, both targets.
    public static func genesis(accountID: PlainpostAccountID, policy: AccountTrustPolicyV2, members: [AccountTrustRecordV2], signerDeviceID: AccountDeviceID, evidenceDigest: Data?, sign: Sign) throws -> AccountTrustStateV2 {
        let epoch = AccountTrustEpoch(rawValue: try PositiveUInt64(1))
        return try state(
            accountID: accountID, epoch: epoch, revision: try PositiveUInt64(1), previousCommitDigest: nil, kind: AccountTrustV2.genesis,
            targets: members.map(\.deviceID), priors: [], evidenceDigest: evidenceDigest, policy: policy, members: members, signerDeviceID: signerDeviceID, sign: sign
        )
    }

    /// `head`'s successor: `kind`, with `members` (sorted here), naming `targets` and the head records of `priorOf`.
    public static func successor(
        of head: AccountTrustStateV2, kind: String, members: [AccountTrustRecordV2], targets: [AccountDeviceID], priorOf: [AccountDeviceID],
        evidenceDigest: Data?, signerDeviceID: AccountDeviceID, sign: Sign
    ) throws -> AccountTrustStateV2 {
        let priors = try priorOf.map { id -> AccountPriorRecordDigest in
            guard let record = head.member(id) else { throw AccountProtocolError.invalidTransition }
            return try AccountPriorRecordDigest(deviceID: id, recordDigest: AccountTrustTranscriptV2.recordDigest(record))
        }
        return try state(
            accountID: head.accountID, epoch: head.epoch, revision: try nextRevision(head.revision), previousCommitDigest: head.commitDigest, kind: kind,
            targets: targets, priors: priors, evidenceDigest: evidenceDigest, policy: head.policy, members: members, signerDeviceID: signerDeviceID, sign: sign
        )
    }

    public static func nextRevision(_ revision: PositiveUInt64) throws -> PositiveUInt64 {
        let (next, overflow) = revision.value.addingReportingOverflow(1)
        guard !overflow else { throw AccountProtocolError.nonCanonicalValue }
        return try PositiveUInt64(next)
    }

    private static func state(
        accountID: PlainpostAccountID, epoch: AccountTrustEpoch, revision: PositiveUInt64, previousCommitDigest: Data?, kind: String,
        targets: [AccountDeviceID], priors: [AccountPriorRecordDigest], evidenceDigest: Data?, policy: AccountTrustPolicyV2,
        members: [AccountTrustRecordV2], signerDeviceID: AccountDeviceID, sign: Sign
    ) throws -> AccountTrustStateV2 {
        let transition = AccountTrustTransitionV2(
            kind: kind, targetDeviceIDs: targets.sorted(by: AccountTrustCodecV2.precedes),
            priorRecordDigests: priors.sorted { AccountTrustCodecV2.precedes($0.deviceID, $1.deviceID) }, evidenceDigest: evidenceDigest
        )
        let unsigned = AccountTrustStateV2(
            accountID: accountID, epoch: epoch, revision: revision, previousCommitDigest: previousCommitDigest, transition: transition, policy: policy,
            members: members.sorted { AccountTrustCodecV2.precedes($0.deviceID, $1.deviceID) }, signerDeviceID: signerDeviceID, signature: Data(count: 64)
        )
        let signature = try AccountWireCodec.normalizedLowSSignature(try sign(AccountTrustTranscriptV2.state(unsigned)))
        let signed = AccountTrustStateV2(
            accountID: unsigned.accountID, epoch: unsigned.epoch, revision: unsigned.revision, previousCommitDigest: unsigned.previousCommitDigest,
            transition: unsigned.transition, policy: unsigned.policy, members: unsigned.members, signerDeviceID: unsigned.signerDeviceID, signature: signature
        )
        return try AccountTrustCodecV2.decodeState(AccountTrustCodecV2.encodeState(signed))
    }
}

/// Low-S P-256 ECDSA over SHA-256 of a transcript, as every v2 document is signed.
public enum AccountP256Signature {
    public static func verify(publicKey: Data, transcript: Data, signature: Data) -> Bool {
        guard (try? AccountWireCodec.validateLowSSignature(signature)) != nil,
              let key = try? P256.Signing.PublicKey(x963Representation: publicKey),
              let parsed = try? P256.Signing.ECDSASignature(rawRepresentation: signature) else { return false }
        return key.isValidSignature(parsed, for: transcript)
    }
}

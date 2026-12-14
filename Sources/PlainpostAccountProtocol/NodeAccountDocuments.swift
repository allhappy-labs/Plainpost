import CryptoKit
import Foundation

// The Sync Node's trust v2 documents (Protocol/account-v1/trust-transcript.md, "Trust v2 on the Sync Node"): the
// history entry a Node stores and serves, the evidence a transition's evidenceDigest names, the join documents, the
// Node-signed answers and the route bodies. The Go twin is Services/PlainpostGo/protocol/trust/node_v2.go and
// internal/node/accounttrust; both read Protocol/account-v1/fixtures/node-account-v2.json. Every document is canonical
// JSON (keys in byte order, no whitespace, base64url without padding, times YYYY-MM-DDTHH:MM:SSZ); a decoder re-encodes
// and compares, and a document of another kind is refused.

/// The limits and clock rules the Node applies (`trust.MaxNodeJoinOfferLifetime`, `NodePendingDeviceLifetime`,
/// `NodeJoinClockSkew`, `MaxNodeDeviceLabelBytes`, the chain page bounds).
public enum NodeAccountLimits {
    public static let maximumOfferLifetime: TimeInterval = 600
    public static let pendingDeviceLifetime: TimeInterval = 300
    public static let clockSkew: TimeInterval = 300
    public static let maximumLabelBytes = 128
    /// At most this many entries in one chain page.
    public static let chainPageEntries = 32
    /// At most this many bytes of entries in one chain page (beyond its first entry).
    public static let chainPageEntryBytes = 4 << 20
    /// A chain page's own bound: 4 MiB of entries plus labels and framing, inside a client's 8 MiB response bound.
    public static let maximumChainPageBytes = 8 << 20
    public static let maximumOfferWaitMilliseconds = 25_000
    /// Every join and evidence document (`maxNodeDocumentBytes`).
    public static let maximumDocumentBytes = 8192
    /// A history entry: the longest state and its evidence (`MaxHistoryEntryV2Bytes`).
    public static let maximumEntryBytes = AccountTrustV2.maximumStateWireBytes + 2 * maximumDocumentBytes
    /// A commit or recovery request: the signed session's body bound.
    public static let maximumCommitRequestBytes = 1 << 20

    /// `trust.ValidNodeDeviceLabel`: 1 to 128 bytes of UTF-8, no control characters.
    public static func validLabel(_ value: String) -> Bool {
        guard !value.isEmpty, value.utf8.count <= maximumLabelBytes else { return false }
        return value.unicodeScalars.allSatisfy { scalar in
            !(scalar.value < 0x20 || scalar.value == 0x7f || (scalar.value >= 0x80 && scalar.value < 0xa0))
        }
    }
}

/// Transcripts the Node and devices sign or MAC. Each mirrors its Go counterpart byte for byte.
public enum NodeAccountTranscript {
    public static func joinOffer(_ value: NodeJoinOfferV1) -> Data {
        AccountTranscript.parts([
            Data("Plainpost.NodeJoinOffer.v1".utf8), AccountTranscript.u16(1),
            AccountTranscript.uuid(value.offerID.rawValue), AccountTranscript.uuid(value.accountID.rawValue),
            AccountTranscript.uuid(value.nodeID.rawValue), AccountTranscript.uuid(value.creatorDeviceID.rawValue),
            value.macKeyDigest, Data(NodeAccountTime.string(value.createdAt).utf8), Data(NodeAccountTime.string(value.expiresAt).utf8),
        ])
    }

    /// What the joining device signs and MACs (operation `node-join.request.verify`).
    public static func joinRequest(_ value: NodeJoinRequestV2) -> Data {
        AccountTranscript.parts([
            Data("Plainpost.NodeJoinRequest.v2".utf8), AccountTranscript.u16(2),
            AccountTranscript.uuid(value.offerID.rawValue), AccountTranscript.uuid(value.accountID.rawValue),
            AccountTranscript.uuid(value.nodeID.rawValue), AccountTranscript.uuid(value.deviceID.rawValue),
            Data(value.platform.utf8), value.publicBundle.signingKey, value.publicBundle.agreementKey,
            Data(value.label.utf8), Data(NodeAccountTime.string(value.issuedAt).utf8),
        ])
    }

    /// SHA-256 of the signed request transcript: what the Node's pending record binds.
    public static func joinRequestDigest(_ value: NodeJoinRequestV2) -> Data {
        Data(SHA256.hash(data: AccountTranscript.parts([joinRequest(value), value.signature])))
    }

    /// What `account.node-join-offer.v1` binds as `macKeyDigest`.
    public static func macKeyDigest(_ macKey: Data) -> Data {
        Data(SHA256.hash(data: AccountTranscript.parts([Data("Plainpost.Join.MACKey.v1".utf8), macKey])))
    }

    /// What a joining device signs to read its own join status.
    public static func joinStatus(offerID: NodeJoinOfferID, deviceID: AccountDeviceID, issuedAt: Date) -> Data {
        AccountTranscript.parts([
            Data("Plainpost.NodeJoinStatus.v1".utf8), AccountTranscript.u16(1),
            AccountTranscript.uuid(offerID.rawValue), AccountTranscript.uuid(deviceID.rawValue),
            Data(NodeAccountTime.string(issuedAt).utf8),
        ])
    }

    /// What the Node signs for every document it serves.
    public static func document(kind: String, payload: Data) -> Data {
        AccountTranscript.parts([Data("Plainpost.NodeDocument.v1".utf8), AccountTranscript.u16(1), Data(kind.utf8), payload])
    }

    /// What a Node signs when it presents its keys to a Server Setup file's holder.
    public static func presentation(capabilityID: Data, nodeID: AccountDeviceID, signingKey: Data, agreementKey: Data, noiseKey: Data, origin: String, purpose: String) -> Data {
        AccountTranscript.parts([
            Data("Plainpost.SyncNodePresentation.v1".utf8), AccountTranscript.u16(1),
            capabilityID, AccountTranscript.uuid(nodeID.rawValue), signingKey, agreementKey, noiseKey,
            Data(origin.utf8), Data(purpose.utf8),
        ])
    }

    /// What a recovery key signs when it is added (operation `recovery.member.verify`).
    public static func recoveryMember(_ value: RecoveryMemberEvidenceV2) -> Data {
        AccountTranscript.parts([
            Data("Plainpost.RecoveryMember.v2".utf8), AccountTranscript.u16(2),
            AccountTranscript.uuid(value.accountID.rawValue), AccountTranscript.uuid(value.deviceID.rawValue),
            AccountTranscript.uuid(value.personID.rawValue), Data(value.role.utf8),
            AccountTranscript.uuid(value.nodeID.rawValue), value.nodeSigningKeyDigest,
            value.publicBundle.signingKey, value.publicBundle.agreementKey, Data(NodeAccountTime.string(value.issuedAt).utf8),
        ])
    }
}

/// Reading one canonical Node document: exactly its fields, its own kind, at most its bound.
enum NodeDocumentFields {
    static func read(_ data: Data, _ names: [String], kind: String, maximumBytes: Int = NodeAccountLimits.maximumDocumentBytes) throws -> [String: Data] {
        guard !data.isEmpty, data.count <= maximumBytes else { throw AccountProtocolError.oversized }
        let fields = try NodeAccountRawJSON.exact(data, names)
        guard try string(fields, "kind") == kind else { throw AccountProtocolError.malformedWire }
        return fields
    }

    static func string(_ fields: [String: Data], _ name: String) throws -> String {
        guard let value = fields[name] else { throw AccountProtocolError.malformedWire }
        return try NodeAccountRawJSON.string(value)
    }

    static func bytes(_ fields: [String: Data], _ name: String, _ count: Int) throws -> Data {
        try AccountWireCodec.decodeBase64URL(try string(fields, name), exactBytes: count)
    }

    static func time(_ fields: [String: Data], _ name: String) throws -> Date {
        let text = try string(fields, name)
        let date = try NodeAccountTime.parse(text)
        guard NodeAccountTime.string(date) == text else { throw AccountProtocolError.nonCanonicalValue }
        return date
    }

    static func device(_ fields: [String: Data], _ name: String) throws -> AccountDeviceID {
        let value = try AccountDeviceID(try string(fields, name))
        guard value.rawValue != AccountPersonID.zero.rawValue else { throw AccountProtocolError.invalidIdentifier }
        return value
    }

    static func account(_ fields: [String: Data], _ name: String) throws -> PlainpostAccountID {
        let value = try PlainpostAccountID(try string(fields, name))
        guard value.rawValue != AccountPersonID.zero.rawValue else { throw AccountProtocolError.invalidIdentifier }
        return value
    }

    static func offer(_ fields: [String: Data], _ name: String) throws -> NodeJoinOfferID {
        let value = try NodeJoinOfferID(try string(fields, name))
        guard value.rawValue != AccountPersonID.zero.rawValue else { throw AccountProtocolError.invalidIdentifier }
        return value
    }

    static func bundle(_ data: Data) throws -> AccountPublicKeyBundle {
        let fields = try NodeAccountRawJSON.exact(data, ["agreementKey", "signingKey"])
        return try AccountPublicKeyBundle(signingKey: bytes(fields, "signingKey", 65), agreementKey: bytes(fields, "agreementKey", 65))
    }

    static func bundleJSON(_ value: AccountPublicKeyBundle) -> String {
        NodeAccountJSON.object([("agreementKey", NodeAccountJSON.base64URL(value.agreementKey)), ("signingKey", NodeAccountJSON.base64URL(value.signingKey))])
    }
}

/// `account.node-join-offer.v1`: a join code registered with the Node, signed by its creator (a member device, or the
/// Node for the setup tool).
public struct NodeJoinOfferV1: Hashable, Sendable {
    public static let kind = "account.node-join-offer.v1"
    public let offerID: NodeJoinOfferID
    public let accountID: PlainpostAccountID
    public let nodeID: AccountDeviceID
    public let creatorDeviceID: AccountDeviceID
    public let macKeyDigest: Data
    public let createdAt: Date
    public let expiresAt: Date
    public let signature: Data
    /// The exact canonical bytes.
    public let wire: Data

    public init(offerID: NodeJoinOfferID, accountID: PlainpostAccountID, nodeID: AccountDeviceID, creatorDeviceID: AccountDeviceID, macKeyDigest: Data, createdAt: Date, expiresAt: Date, signature: Data) throws {
        let created = NodeAccountTime.truncated(createdAt), expires = NodeAccountTime.truncated(expiresAt)
        guard macKeyDigest.count == 32, created < expires, expires.timeIntervalSince(created) <= NodeAccountLimits.maximumOfferLifetime, signature.count == 64 else { throw AccountProtocolError.malformedWire }
        self.offerID = offerID; self.accountID = accountID; self.nodeID = nodeID; self.creatorDeviceID = creatorDeviceID
        self.macKeyDigest = macKeyDigest; self.createdAt = created; self.expiresAt = expires; self.signature = signature
        wire = NodeAccountJSON.data([
            ("accountID", NodeAccountJSON.string(accountID.rawValue)),
            ("createdAt", NodeAccountJSON.string(NodeAccountTime.string(created))),
            ("creatorDeviceID", NodeAccountJSON.string(creatorDeviceID.rawValue)),
            ("expiresAt", NodeAccountJSON.string(NodeAccountTime.string(expires))),
            ("kind", NodeAccountJSON.string(Self.kind)),
            ("macKeyDigest", NodeAccountJSON.base64URL(macKeyDigest)),
            ("nodeID", NodeAccountJSON.string(nodeID.rawValue)),
            ("offerID", NodeAccountJSON.string(offerID.rawValue)),
            ("signature", NodeAccountJSON.base64URL(signature)),
        ])
    }

    /// The same offer with another signature.
    public func signed(_ signature: Data) throws -> NodeJoinOfferV1 {
        try NodeJoinOfferV1(offerID: offerID, accountID: accountID, nodeID: nodeID, creatorDeviceID: creatorDeviceID, macKeyDigest: macKeyDigest, createdAt: createdAt, expiresAt: expiresAt, signature: signature)
    }

    /// Accepts only the canonical offer. The signature is checked by the caller against the creator's key in the chain.
    public static func decode(_ data: Data) throws -> NodeJoinOfferV1 {
        let fields = try NodeDocumentFields.read(data, ["accountID", "createdAt", "creatorDeviceID", "expiresAt", "kind", "macKeyDigest", "nodeID", "offerID", "signature"], kind: kind)
        let value = try NodeJoinOfferV1(
            offerID: NodeDocumentFields.offer(fields, "offerID"), accountID: NodeDocumentFields.account(fields, "accountID"),
            nodeID: NodeDocumentFields.device(fields, "nodeID"), creatorDeviceID: NodeDocumentFields.device(fields, "creatorDeviceID"),
            macKeyDigest: NodeDocumentFields.bytes(fields, "macKeyDigest", 32), createdAt: NodeDocumentFields.time(fields, "createdAt"),
            expiresAt: NodeDocumentFields.time(fields, "expiresAt"), signature: NodeDocumentFields.bytes(fields, "signature", 64)
        )
        guard value.wire == data else { throw AccountProtocolError.nonCanonicalValue }
        return value
    }
}

/// `account.node-join-request.v2`: the joining device's request, any v2 device platform and `p256-v1` keys, signed with
/// its own new signing key and MACed with the code's key.
public struct NodeJoinRequestV2: Hashable, Sendable {
    public static let kind = "account.node-join-request.v2"
    public let offerID: NodeJoinOfferID
    public let accountID: PlainpostAccountID
    public let nodeID: AccountDeviceID
    public let deviceID: AccountDeviceID
    public let platform: String
    public let publicBundle: AccountPublicKeyBundle
    public let label: String
    public let issuedAt: Date
    public let signature: Data
    public let wire: Data

    public init(offerID: NodeJoinOfferID, accountID: PlainpostAccountID, nodeID: AccountDeviceID, deviceID: AccountDeviceID, platform: String, publicBundle: AccountPublicKeyBundle, label: String, issuedAt: Date, signature: Data) throws {
        guard deviceID != nodeID, AccountTrustCodecV2.validName(platform), NodeAccountLimits.validLabel(label), signature.count == 64 else { throw AccountProtocolError.malformedWire }
        let issued = NodeAccountTime.truncated(issuedAt)
        self.offerID = offerID; self.accountID = accountID; self.nodeID = nodeID; self.deviceID = deviceID; self.platform = platform
        self.publicBundle = publicBundle; self.label = label; self.issuedAt = issued; self.signature = signature
        wire = NodeAccountJSON.data([
            ("accountID", NodeAccountJSON.string(accountID.rawValue)),
            ("deviceID", NodeAccountJSON.string(deviceID.rawValue)),
            ("issuedAt", NodeAccountJSON.string(NodeAccountTime.string(issued))),
            ("kind", NodeAccountJSON.string(Self.kind)),
            ("label", NodeAccountJSON.string(label)),
            ("nodeID", NodeAccountJSON.string(nodeID.rawValue)),
            ("offerID", NodeAccountJSON.string(offerID.rawValue)),
            ("platform", NodeAccountJSON.string(platform)),
            ("publicBundle", NodeDocumentFields.bundleJSON(publicBundle)),
            ("signature", NodeAccountJSON.base64URL(signature)),
        ])
    }

    public func signed(_ signature: Data) throws -> NodeJoinRequestV2 {
        try NodeJoinRequestV2(offerID: offerID, accountID: accountID, nodeID: nodeID, deviceID: deviceID, platform: platform, publicBundle: publicBundle, label: label, issuedAt: issuedAt, signature: signature)
    }

    /// The device's own signature over the request verifies.
    public var signatureVerifies: Bool { AccountP256Signature.verify(publicKey: publicBundle.signingKey, transcript: NodeAccountTranscript.joinRequest(self), signature: signature) }

    /// Accepts only the canonical request whose device signature verifies.
    public static func decode(_ data: Data) throws -> NodeJoinRequestV2 {
        let fields = try NodeDocumentFields.read(data, ["accountID", "deviceID", "issuedAt", "kind", "label", "nodeID", "offerID", "platform", "publicBundle", "signature"], kind: kind)
        let value = try NodeJoinRequestV2(
            offerID: NodeDocumentFields.offer(fields, "offerID"), accountID: NodeDocumentFields.account(fields, "accountID"),
            nodeID: NodeDocumentFields.device(fields, "nodeID"), deviceID: NodeDocumentFields.device(fields, "deviceID"),
            platform: NodeDocumentFields.string(fields, "platform"), publicBundle: NodeDocumentFields.bundle(fields["publicBundle"]!),
            label: NodeDocumentFields.string(fields, "label"), issuedAt: NodeDocumentFields.time(fields, "issuedAt"),
            signature: NodeDocumentFields.bytes(fields, "signature", 64)
        )
        guard value.wire == data else { throw AccountProtocolError.nonCanonicalValue }
        guard value.signatureVerifies else { throw AccountProtocolError.invalidSignature }
        return value
    }
}

/// `account.node-join-pending.v2`: the Node's record of a verified join request. `receivedAt` is the Node's clock when
/// it took the request, `expiresAt` five minutes later.
public struct NodeJoinPendingV2: Hashable, Sendable {
    public static let kind = "account.node-join-pending.v2"
    public let offerID: NodeJoinOfferID
    public let accountID: PlainpostAccountID
    public let deviceID: AccountDeviceID
    public let requestDigest: Data
    public let receivedAt: Date
    public let expiresAt: Date
    public let wire: Data

    public init(offerID: NodeJoinOfferID, accountID: PlainpostAccountID, deviceID: AccountDeviceID, requestDigest: Data, receivedAt: Date, expiresAt: Date) throws {
        let received = NodeAccountTime.truncated(receivedAt), expires = NodeAccountTime.truncated(expiresAt)
        guard requestDigest.count == 32, received < expires, expires.timeIntervalSince(received) <= NodeAccountLimits.pendingDeviceLifetime else { throw AccountProtocolError.malformedWire }
        self.offerID = offerID; self.accountID = accountID; self.deviceID = deviceID; self.requestDigest = requestDigest
        self.receivedAt = received; self.expiresAt = expires
        wire = NodeAccountJSON.data([
            ("accountID", NodeAccountJSON.string(accountID.rawValue)),
            ("deviceID", NodeAccountJSON.string(deviceID.rawValue)),
            ("expiresAt", NodeAccountJSON.string(NodeAccountTime.string(expires))),
            ("kind", NodeAccountJSON.string(Self.kind)),
            ("offerID", NodeAccountJSON.string(offerID.rawValue)),
            ("receivedAt", NodeAccountJSON.string(NodeAccountTime.string(received))),
            ("requestDigest", NodeAccountJSON.base64URL(requestDigest)),
        ])
    }

    public static func decode(_ data: Data) throws -> NodeJoinPendingV2 {
        let fields = try NodeDocumentFields.read(data, ["accountID", "deviceID", "expiresAt", "kind", "offerID", "receivedAt", "requestDigest"], kind: kind)
        let value = try NodeJoinPendingV2(
            offerID: NodeDocumentFields.offer(fields, "offerID"), accountID: NodeDocumentFields.account(fields, "accountID"),
            deviceID: NodeDocumentFields.device(fields, "deviceID"), requestDigest: NodeDocumentFields.bytes(fields, "requestDigest", 32),
            receivedAt: NodeDocumentFields.time(fields, "receivedAt"), expiresAt: NodeDocumentFields.time(fields, "expiresAt")
        )
        guard value.wire == data else { throw AccountProtocolError.nonCanonicalValue }
        return value
    }

    /// SHA-256 of the record's wire: what the Node's join receipt binds as `pendingDigest`.
    public var digest: Data { Data(SHA256.hash(data: wire)) }
}

/// `account.node-join-evidence.v2`: the evidence of a join admission, device-approved or operator: the offer, the
/// device's request and the Node's pending record, which name one offer, account, Node and device.
public struct NodeJoinEvidenceV2: Hashable, Sendable {
    public static let kind = "account.node-join-evidence.v2"
    public let offer: NodeJoinOfferV1
    public let request: NodeJoinRequestV2
    public let pending: NodeJoinPendingV2
    public let wire: Data

    public init(offer: NodeJoinOfferV1, request: NodeJoinRequestV2, pending: NodeJoinPendingV2) throws {
        guard request.offerID == offer.offerID, request.accountID == offer.accountID, request.nodeID == offer.nodeID,
              pending.offerID == offer.offerID, pending.accountID == offer.accountID, pending.deviceID == request.deviceID,
              pending.requestDigest == NodeAccountTranscript.joinRequestDigest(request)
        else { throw AccountProtocolError.invalidTrustHandshake }
        self.offer = offer; self.request = request; self.pending = pending
        wire = Data("{\"kind\":".utf8) + Data(NodeAccountJSON.string(Self.kind).utf8) + Data(",\"offer\":".utf8) + offer.wire
            + Data(",\"pending\":".utf8) + pending.wire + Data(",\"request\":".utf8) + request.wire + Data("}".utf8)
    }

    public static func decode(_ data: Data) throws -> NodeJoinEvidenceV2 {
        let fields = try NodeDocumentFields.read(data, ["kind", "offer", "pending", "request"], kind: kind, maximumBytes: 3 * NodeAccountLimits.maximumDocumentBytes)
        let value = try NodeJoinEvidenceV2(offer: NodeJoinOfferV1.decode(fields["offer"]!), request: NodeJoinRequestV2.decode(fields["request"]!), pending: NodeJoinPendingV2.decode(fields["pending"]!))
        guard value.wire == data else { throw AccountProtocolError.nonCanonicalValue }
        return value
    }
}

/// `account.node-genesis-evidence.v2`: binds a genesis to the Node it was made for and the single-use setup capability:
/// the Node's presentation of its keys, signed with its signing key (purpose `genesis`).
public struct NodeGenesisEvidenceV2: Hashable, Sendable {
    public static let kind = "account.node-genesis-evidence.v2"
    public let accountID: PlainpostAccountID
    public let nodeID: AccountDeviceID
    public let signingKey: Data
    public let agreementKey: Data
    public let noiseStaticPublicKey: Data
    public let capabilityID: Data
    public let canonicalOrigin: String
    public let presentationSignature: Data
    public let wire: Data

    public init(accountID: PlainpostAccountID, nodeID: AccountDeviceID, signingKey: Data, agreementKey: Data, noiseStaticPublicKey: Data, capabilityID: Data, canonicalOrigin: String, presentationSignature: Data) throws {
        _ = try AccountPublicKeyBundle(signingKey: signingKey, agreementKey: agreementKey)
        guard noiseStaticPublicKey.count == 32, capabilityID.count == 16, !capabilityID.allSatisfy({ $0 == 0 }),
              !canonicalOrigin.isEmpty, canonicalOrigin.utf8.count <= 512, presentationSignature.count == 64
        else { throw AccountProtocolError.malformedWire }
        self.accountID = accountID; self.nodeID = nodeID; self.signingKey = signingKey; self.agreementKey = agreementKey
        self.noiseStaticPublicKey = noiseStaticPublicKey; self.capabilityID = capabilityID; self.canonicalOrigin = canonicalOrigin
        self.presentationSignature = presentationSignature
        wire = NodeAccountJSON.data([
            ("accountID", NodeAccountJSON.string(accountID.rawValue)),
            ("agreementKey", NodeAccountJSON.base64URL(agreementKey)),
            ("canonicalOrigin", NodeAccountJSON.string(canonicalOrigin)),
            ("capabilityID", NodeAccountJSON.base64URL(capabilityID)),
            ("kind", NodeAccountJSON.string(Self.kind)),
            ("nodeID", NodeAccountJSON.string(nodeID.rawValue)),
            ("noiseStaticPublicKey", NodeAccountJSON.base64URL(noiseStaticPublicKey)),
            ("presentationSignature", NodeAccountJSON.base64URL(presentationSignature)),
            ("signingKey", NodeAccountJSON.base64URL(signingKey)),
        ])
    }

    /// The evidence of a genesis made from `presentation`.
    public init(accountID: PlainpostAccountID, presentation: NodeAccountPresentationV1) throws {
        try self.init(
            accountID: accountID, nodeID: presentation.nodeDeviceID, signingKey: presentation.signingPublicKey, agreementKey: presentation.agreementPublicKey,
            noiseStaticPublicKey: presentation.noiseStaticPublicKey, capabilityID: presentation.capabilityID, canonicalOrigin: presentation.canonicalOrigin,
            presentationSignature: presentation.presentationSignature
        )
    }

    /// The Node's presentation verifies under its own signing key.
    public var presentationVerifies: Bool {
        AccountP256Signature.verify(
            publicKey: signingKey,
            transcript: NodeAccountTranscript.presentation(capabilityID: capabilityID, nodeID: nodeID, signingKey: signingKey, agreementKey: agreementKey, noiseKey: noiseStaticPublicKey, origin: canonicalOrigin, purpose: NodeAccountPresentationV1.purposeGenesis),
            signature: presentationSignature
        )
    }

    public static func decode(_ data: Data) throws -> NodeGenesisEvidenceV2 {
        let fields = try NodeDocumentFields.read(data, ["accountID", "agreementKey", "canonicalOrigin", "capabilityID", "kind", "nodeID", "noiseStaticPublicKey", "presentationSignature", "signingKey"], kind: kind)
        let value = try NodeGenesisEvidenceV2(
            accountID: NodeDocumentFields.account(fields, "accountID"), nodeID: NodeDocumentFields.device(fields, "nodeID"),
            signingKey: NodeDocumentFields.bytes(fields, "signingKey", 65), agreementKey: NodeDocumentFields.bytes(fields, "agreementKey", 65),
            noiseStaticPublicKey: NodeDocumentFields.bytes(fields, "noiseStaticPublicKey", 32), capabilityID: NodeDocumentFields.bytes(fields, "capabilityID", 16),
            canonicalOrigin: NodeDocumentFields.string(fields, "canonicalOrigin"), presentationSignature: NodeDocumentFields.bytes(fields, "presentationSignature", 64)
        )
        guard value.wire == data else { throw AccountProtocolError.nonCanonicalValue }
        return value
    }
}

/// `account.node-operator-removal-evidence.v2`: a removal the Node's setup tool signs.
public struct NodeOperatorRemovalEvidenceV2: Hashable, Sendable {
    public static let kind = "account.node-operator-removal-evidence.v2"
    public let accountID: PlainpostAccountID
    public let nodeID: AccountDeviceID
    public let targetDeviceID: AccountDeviceID
    public let issuedAt: Date
    public let wire: Data

    public init(accountID: PlainpostAccountID, nodeID: AccountDeviceID, targetDeviceID: AccountDeviceID, issuedAt: Date) throws {
        guard targetDeviceID != nodeID else { throw AccountProtocolError.malformedWire }
        let issued = NodeAccountTime.truncated(issuedAt)
        self.accountID = accountID; self.nodeID = nodeID; self.targetDeviceID = targetDeviceID; self.issuedAt = issued
        wire = NodeAccountJSON.data([
            ("accountID", NodeAccountJSON.string(accountID.rawValue)),
            ("issuedAt", NodeAccountJSON.string(NodeAccountTime.string(issued))),
            ("kind", NodeAccountJSON.string(Self.kind)),
            ("nodeID", NodeAccountJSON.string(nodeID.rawValue)),
            ("targetDeviceID", NodeAccountJSON.string(targetDeviceID.rawValue)),
        ])
    }

    public static func decode(_ data: Data) throws -> NodeOperatorRemovalEvidenceV2 {
        let fields = try NodeDocumentFields.read(data, ["accountID", "issuedAt", "kind", "nodeID", "targetDeviceID"], kind: kind)
        let value = try NodeOperatorRemovalEvidenceV2(
            accountID: NodeDocumentFields.account(fields, "accountID"), nodeID: NodeDocumentFields.device(fields, "nodeID"),
            targetDeviceID: NodeDocumentFields.device(fields, "targetDeviceID"), issuedAt: NodeDocumentFields.time(fields, "issuedAt")
        )
        guard value.wire == data else { throw AccountProtocolError.nonCanonicalValue }
        return value
    }
}

/// `account.recovery-member-evidence.v2`: adding a recovery key. The key signs its own binding to this account, this
/// Node, its person and role. That signature is what a words-only device trusts the chain by.
public struct RecoveryMemberEvidenceV2: Hashable, Sendable {
    public static let kind = "account.recovery-member-evidence.v2"
    public let accountID: PlainpostAccountID
    public let deviceID: AccountDeviceID
    public let personID: AccountPersonID
    public let role: String
    public let nodeID: AccountDeviceID
    public let nodeSigningKeyDigest: Data
    public let publicBundle: AccountPublicKeyBundle
    /// When the key was made: what every device's Settings shows.
    public let issuedAt: Date
    public let selfSignature: Data
    public let wire: Data

    public init(accountID: PlainpostAccountID, deviceID: AccountDeviceID, personID: AccountPersonID, role: String, nodeID: AccountDeviceID, nodeSigningKeyDigest: Data, publicBundle: AccountPublicKeyBundle, issuedAt: Date, selfSignature: Data) throws {
        guard nodeSigningKeyDigest.count == 32, selfSignature.count == 64, !personID.isZero, deviceID != nodeID,
              role == AccountTrustV2.roleAdmin || role == AccountTrustV2.roleMember
        else { throw AccountProtocolError.malformedWire }
        let issued = NodeAccountTime.truncated(issuedAt)
        self.accountID = accountID; self.deviceID = deviceID; self.personID = personID; self.role = role; self.nodeID = nodeID
        self.nodeSigningKeyDigest = nodeSigningKeyDigest; self.publicBundle = publicBundle; self.issuedAt = issued; self.selfSignature = selfSignature
        wire = NodeAccountJSON.data([
            ("accountID", NodeAccountJSON.string(accountID.rawValue)),
            ("deviceID", NodeAccountJSON.string(deviceID.rawValue)),
            ("issuedAt", NodeAccountJSON.string(NodeAccountTime.string(issued))),
            ("kind", NodeAccountJSON.string(Self.kind)),
            ("nodeID", NodeAccountJSON.string(nodeID.rawValue)),
            ("nodeSigningKeyDigest", NodeAccountJSON.base64URL(nodeSigningKeyDigest)),
            ("personID", NodeAccountJSON.string(personID.rawValue)),
            ("publicBundle", NodeDocumentFields.bundleJSON(publicBundle)),
            ("role", NodeAccountJSON.string(role)),
            ("selfSignature", NodeAccountJSON.base64URL(selfSignature)),
        ])
    }

    /// What the key signs.
    public var transcript: Data { NodeAccountTranscript.recoveryMember(self) }

    public func signed(_ signature: Data) throws -> RecoveryMemberEvidenceV2 {
        try RecoveryMemberEvidenceV2(accountID: accountID, deviceID: deviceID, personID: personID, role: role, nodeID: nodeID, nodeSigningKeyDigest: nodeSigningKeyDigest, publicBundle: publicBundle, issuedAt: issuedAt, selfSignature: signature)
    }

    /// Accepts only canonical evidence whose self-signature verifies.
    public static func decode(_ data: Data) throws -> RecoveryMemberEvidenceV2 {
        let fields = try NodeDocumentFields.read(data, ["accountID", "deviceID", "issuedAt", "kind", "nodeID", "nodeSigningKeyDigest", "personID", "publicBundle", "role", "selfSignature"], kind: kind)
        let value = try RecoveryMemberEvidenceV2(
            accountID: NodeDocumentFields.account(fields, "accountID"), deviceID: NodeDocumentFields.device(fields, "deviceID"),
            personID: AccountPersonID(NodeDocumentFields.string(fields, "personID")), role: NodeDocumentFields.string(fields, "role"),
            nodeID: NodeDocumentFields.device(fields, "nodeID"), nodeSigningKeyDigest: NodeDocumentFields.bytes(fields, "nodeSigningKeyDigest", 32),
            publicBundle: NodeDocumentFields.bundle(fields["publicBundle"]!), issuedAt: NodeDocumentFields.time(fields, "issuedAt"),
            selfSignature: NodeDocumentFields.bytes(fields, "selfSignature", 64)
        )
        guard value.wire == data else { throw AccountProtocolError.nonCanonicalValue }
        guard AccountP256Signature.verify(publicKey: value.publicBundle.signingKey, transcript: value.transcript, signature: value.selfSignature) else { throw AccountProtocolError.invalidSignature }
        return value
    }
}

/// `account.recovery-use-evidence.v2`: the evidence of a recovery use. The key signs the state itself; the evidence adds
/// when the use was made, which the state signature then covers.
public struct RecoveryUseEvidenceV2: Hashable, Sendable {
    public static let kind = "account.recovery-use-evidence.v2"
    public let accountID: PlainpostAccountID
    public let recoveryDeviceID: AccountDeviceID
    public let newDeviceID: AccountDeviceID
    public let issuedAt: Date
    public let wire: Data

    public init(accountID: PlainpostAccountID, recoveryDeviceID: AccountDeviceID, newDeviceID: AccountDeviceID, issuedAt: Date) throws {
        guard recoveryDeviceID != newDeviceID else { throw AccountProtocolError.malformedWire }
        let issued = NodeAccountTime.truncated(issuedAt)
        self.accountID = accountID; self.recoveryDeviceID = recoveryDeviceID; self.newDeviceID = newDeviceID; self.issuedAt = issued
        wire = NodeAccountJSON.data([
            ("accountID", NodeAccountJSON.string(accountID.rawValue)),
            ("issuedAt", NodeAccountJSON.string(NodeAccountTime.string(issued))),
            ("kind", NodeAccountJSON.string(Self.kind)),
            ("newDeviceID", NodeAccountJSON.string(newDeviceID.rawValue)),
            ("recoveryDeviceID", NodeAccountJSON.string(recoveryDeviceID.rawValue)),
        ])
    }

    public static func decode(_ data: Data) throws -> RecoveryUseEvidenceV2 {
        let fields = try NodeDocumentFields.read(data, ["accountID", "issuedAt", "kind", "newDeviceID", "recoveryDeviceID"], kind: kind)
        let value = try RecoveryUseEvidenceV2(
            accountID: NodeDocumentFields.account(fields, "accountID"), recoveryDeviceID: NodeDocumentFields.device(fields, "recoveryDeviceID"),
            newDeviceID: NodeDocumentFields.device(fields, "newDeviceID"), issuedAt: NodeDocumentFields.time(fields, "issuedAt")
        )
        guard value.wire == data else { throw AccountProtocolError.nonCanonicalValue }
        return value
    }
}

/// The evidence a v2 transition's `evidenceDigest` names, by its kind.
public enum NodeTrustEvidenceV2: Hashable, Sendable {
    case genesis(NodeGenesisEvidenceV2)
    /// A device-approved join or the setup tool's (the offer's creator tells which).
    case join(NodeJoinEvidenceV2)
    case operatorRemoval(NodeOperatorRemovalEvidenceV2)
    case recoveryMember(RecoveryMemberEvidenceV2)
    case recoveryUse(RecoveryUseEvidenceV2)

    public var wire: Data {
        switch self {
        case .genesis(let value): value.wire
        case .join(let value): value.wire
        case .operatorRemoval(let value): value.wire
        case .recoveryMember(let value): value.wire
        case .recoveryUse(let value): value.wire
        }
    }

    /// SHA-256 of the evidence's exact bytes: the transition's `evidenceDigest`.
    public var digest: Data { Data(SHA256.hash(data: wire)) }

    public static func decode(_ data: Data) throws -> NodeTrustEvidenceV2 {
        guard !data.isEmpty, data.count <= 3 * NodeAccountLimits.maximumDocumentBytes else { throw AccountProtocolError.oversized }
        guard let kindValue = try NodeAccountRawJSON.object(data)["kind"] else { throw AccountProtocolError.malformedWire }
        switch try NodeAccountRawJSON.string(kindValue) {
        case NodeGenesisEvidenceV2.kind: return .genesis(try NodeGenesisEvidenceV2.decode(data))
        case NodeJoinEvidenceV2.kind: return .join(try NodeJoinEvidenceV2.decode(data))
        case NodeOperatorRemovalEvidenceV2.kind: return .operatorRemoval(try NodeOperatorRemovalEvidenceV2.decode(data))
        case RecoveryMemberEvidenceV2.kind: return .recoveryMember(try RecoveryMemberEvidenceV2.decode(data))
        case RecoveryUseEvidenceV2.kind: return .recoveryUse(try RecoveryUseEvidenceV2.decode(data))
        default: throw AccountProtocolError.malformedWire
        }
    }
}

/// `account.trust-history-entry.v2`: one v2 state with the evidence its transition names, both as exact bytes. Evidence
/// is present exactly when the transition names an evidenceDigest, which is SHA-256 of the evidence's bytes.
public struct NodeTrustHistoryEntryV2: Hashable, Sendable {
    public static let kind = "account.trust-history-entry.v2"
    public let state: AccountTrustStateV2
    public let evidence: NodeTrustEvidenceV2?
    public let wire: Data

    public init(state: AccountTrustStateV2, evidence: NodeTrustEvidenceV2?) throws {
        guard (evidence == nil) == (state.transition.evidenceDigest == nil), evidence.map({ $0.digest == state.transition.evidenceDigest }) ?? true else {
            throw AccountProtocolError.invalidTransition
        }
        self.state = state
        self.evidence = evidence
        wire = Data("{\"evidence\":".utf8) + (evidence?.wire ?? Data("null".utf8)) + Data(",\"kind\":".utf8) + Data(NodeAccountJSON.string(Self.kind).utf8)
            + Data(",\"state\":".utf8) + AccountTrustCodecV2.encodeState(state) + Data("}".utf8)
    }

    public var commitDigest: Data { state.commitDigest }
    public var checkpoint: NodeTrustCheckpointV1 { NodeTrustCheckpointV1(state) }

    public static func decode(_ data: Data) throws -> NodeTrustHistoryEntryV2 {
        guard !data.isEmpty, data.count <= NodeAccountLimits.maximumEntryBytes else { throw AccountProtocolError.oversized }
        let fields = try NodeAccountRawJSON.exact(data, ["evidence", "kind", "state"])
        guard try NodeAccountRawJSON.string(fields["kind"]!) == kind else { throw AccountProtocolError.malformedWire }
        let state = try AccountTrustCodecV2.decodeState(fields["state"]!)
        let evidenceWire = fields["evidence"]!
        let evidence = evidenceWire == Data("null".utf8) ? nil : try NodeTrustEvidenceV2.decode(evidenceWire)
        let value = try NodeTrustHistoryEntryV2(state: state, evidence: evidence)
        guard value.wire == data else { throw AccountProtocolError.nonCanonicalValue }
        return value
    }
}

/// `sync-node.node-presentation.v1`: what a v3 Server Setup file fetches from `POST /v1/bootstrap/enrollment-presentation`.
/// The file pins the signing key's digest; the device checks it and the Node's signature.
public struct NodeAccountPresentationV1: Hashable, Sendable {
    public static let kind = "sync-node.node-presentation.v1"
    public static let purposeGenesis = "genesis"
    public static let purposeReplace = "replace"
    public let agreementPublicKey: Data
    public let canonicalOrigin: String
    public let capabilityID: Data
    public let nodeDeviceID: AccountDeviceID
    public let noiseStaticPublicKey: Data
    public let presentationSignature: Data
    public let purpose: String
    public let signingPublicKey: Data

    public init(agreementPublicKey: Data, canonicalOrigin: String, capabilityID: Data, nodeDeviceID: AccountDeviceID, noiseStaticPublicKey: Data, presentationSignature: Data, purpose: String, signingPublicKey: Data) throws {
        guard AccountP256SEC1Validator.isValidUncompressedPoint(signingPublicKey),
              AccountP256SEC1Validator.isValidUncompressedPoint(agreementPublicKey),
              signingPublicKey != agreementPublicKey,
              noiseStaticPublicKey.count == 32, capabilityID.count == 16, presentationSignature.count == 64,
              !canonicalOrigin.isEmpty, canonicalOrigin.utf8.count <= 512,
              purpose == Self.purposeGenesis || purpose == Self.purposeReplace
        else { throw AccountProtocolError.malformedWire }
        self.agreementPublicKey = agreementPublicKey; self.canonicalOrigin = canonicalOrigin; self.capabilityID = capabilityID
        self.nodeDeviceID = nodeDeviceID; self.noiseStaticPublicKey = noiseStaticPublicKey; self.presentationSignature = presentationSignature
        self.purpose = purpose; self.signingPublicKey = signingPublicKey
    }

    public var transcript: Data {
        NodeAccountTranscript.presentation(capabilityID: capabilityID, nodeID: nodeDeviceID, signingKey: signingPublicKey, agreementKey: agreementPublicKey, noiseKey: noiseStaticPublicKey, origin: canonicalOrigin, purpose: purpose)
    }

    public var encoded: Data {
        NodeAccountJSON.data([
            ("agreementPublicKey", NodeAccountJSON.base64URL(agreementPublicKey)),
            ("canonicalOrigin", NodeAccountJSON.string(canonicalOrigin)),
            ("capabilityID", NodeAccountJSON.base64URL(capabilityID)),
            ("kind", NodeAccountJSON.string(Self.kind)),
            ("nodeDeviceID", NodeAccountJSON.string(nodeDeviceID.rawValue)),
            ("noiseStaticPublicKey", NodeAccountJSON.base64URL(noiseStaticPublicKey)),
            ("presentationSignature", NodeAccountJSON.base64URL(presentationSignature)),
            ("purpose", NodeAccountJSON.string(purpose)),
            ("signingPublicKey", NodeAccountJSON.base64URL(signingPublicKey)),
        ]) + Data([0x0a])
    }

    /// Accepts the canonical document with its single terminal newline.
    public static func decode(_ data: Data) throws -> NodeAccountPresentationV1 {
        guard data.count <= 1024, data.last == 0x0a else { throw AccountProtocolError.malformedWire }
        let fields = try NodeAccountRawJSON.exact(Data(data.dropLast()), ["agreementPublicKey", "canonicalOrigin", "capabilityID", "kind", "nodeDeviceID", "noiseStaticPublicKey", "presentationSignature", "purpose", "signingPublicKey"])
        guard try NodeAccountRawJSON.string(fields["kind"]!) == kind else { throw AccountProtocolError.malformedWire }
        let value = try NodeAccountPresentationV1(
            agreementPublicKey: NodeDocumentFields.bytes(fields, "agreementPublicKey", 65), canonicalOrigin: NodeDocumentFields.string(fields, "canonicalOrigin"),
            capabilityID: NodeDocumentFields.bytes(fields, "capabilityID", 16), nodeDeviceID: AccountDeviceID(NodeDocumentFields.string(fields, "nodeDeviceID")),
            noiseStaticPublicKey: NodeDocumentFields.bytes(fields, "noiseStaticPublicKey", 32), presentationSignature: NodeDocumentFields.bytes(fields, "presentationSignature", 64),
            purpose: NodeDocumentFields.string(fields, "purpose"), signingPublicKey: NodeDocumentFields.bytes(fields, "signingPublicKey", 65)
        )
        guard value.encoded == data else { throw AccountProtocolError.nonCanonicalValue }
        return value
    }
}

/// `{commitDigest, epoch, revision}`: a trust head as the Node writes it.
public struct NodeTrustCheckpointV1: Hashable, Sendable {
    public let epoch: AccountTrustEpoch
    public let revision: PositiveUInt64
    public let commitDigest: Data

    public init(epoch: AccountTrustEpoch, revision: PositiveUInt64, commitDigest: Data) throws {
        guard commitDigest.count == 32 else { throw AccountProtocolError.malformedWire }
        self.epoch = epoch; self.revision = revision; self.commitDigest = commitDigest
    }

    public init(_ state: AccountTrustStateV2) {
        epoch = state.epoch; revision = state.revision; commitDigest = state.commitDigest
    }

    public var encoded: String {
        NodeAccountJSON.object([
            ("commitDigest", NodeAccountJSON.base64URL(commitDigest)),
            ("epoch", NodeAccountJSON.string(epoch.wireValue)),
            ("revision", NodeAccountJSON.string(revision.wireValue)),
        ])
    }

    public static func decode(_ data: Data) throws -> NodeTrustCheckpointV1 {
        let fields = try NodeAccountRawJSON.exact(data, ["commitDigest", "epoch", "revision"])
        return try NodeTrustCheckpointV1(
            epoch: AccountTrustEpoch(wire: NodeAccountRawJSON.string(fields["epoch"]!)),
            revision: PositiveUInt64(wire: NodeAccountRawJSON.string(fields["revision"]!)),
            commitDigest: AccountWireCodec.decodeBase64URL(NodeAccountRawJSON.string(fields["commitDigest"]!), exactBytes: 32)
        )
    }
}

/// `{"kind","payload","signature"}`: a document the Node signs over `Plainpost.NodeDocument.v1`, the kind and the exact
/// payload bytes.
public struct NodeSignedDocumentV1: Hashable, Sendable {
    public let kind: String
    public let payload: Data
    public let signature: Data

    public init(kind: String, payload: Data, signature: Data) throws {
        guard !kind.isEmpty, signature.count == 64 else { throw AccountProtocolError.malformedWire }
        self.kind = kind; self.payload = payload; self.signature = signature
    }

    public var transcript: Data { NodeAccountTranscript.document(kind: kind, payload: payload) }

    public var encoded: Data {
        NodeAccountJSON.data([
            ("kind", NodeAccountJSON.string(kind)),
            ("payload", NodeAccountJSON.base64URL(payload)),
            ("signature", NodeAccountJSON.base64URL(signature)),
        ])
    }

    public static func decode(_ data: Data, maximumBytes: Int = 24 * 1024 * 1024) throws -> NodeSignedDocumentV1 {
        let fields = try NodeAccountRawJSON.exact(data, ["kind", "payload", "signature"], maximumBytes: maximumBytes)
        let payloadText = try NodeAccountRawJSON.string(fields["payload"]!)
        let payload = payloadText.isEmpty ? Data() : try AccountWireCodec.decodeBase64URL(payloadText)
        return try NodeSignedDocumentV1(
            kind: NodeAccountRawJSON.string(fields["kind"]!),
            payload: payload,
            signature: AccountWireCodec.decodeBase64URL(NodeAccountRawJSON.string(fields["signature"]!), exactBytes: 64)
        )
    }

    /// The Node's signature verifies under `nodeSigningKey`, for a document of `kind`.
    public func verifies(nodeSigningKey: Data, kind expected: String) -> Bool {
        kind == expected && AccountP256Signature.verify(publicKey: nodeSigningKey, transcript: transcript, signature: signature)
    }
}

/// `node.trust-chain-page.v2`: up to 32 history entries, and up to 4 MiB of them (always at least one), after a
/// position, the head, member labels, whether more follows, and the digest of the signed request it answers.
public struct NodeTrustChainPageV2: Sendable {
    public static let kind = "node.trust-chain-page.v2"
    public let accountID: PlainpostAccountID
    public let nodeID: AccountDeviceID
    public let entries: [NodeTrustHistoryEntryV2]
    public let head: NodeTrustCheckpointV1
    public let labels: [AccountDeviceID: String]
    public let more: Bool
    /// This Node was restored and no member device has confirmed its head since.
    public let recoveryHold: Bool
    public let requestDigest: Data

    public static func decode(_ payload: Data) throws -> NodeTrustChainPageV2 {
        let fields = try NodeAccountRawJSON.exact(payload, ["accountID", "entries", "head", "labels", "more", "nodeID", "recoveryHold", "requestDigest"], maximumBytes: NodeAccountLimits.maximumChainPageBytes)
        let entries = try NodeAccountRawJSON.elements(fields["entries"]!, maximumCount: NodeAccountLimits.chainPageEntries).map(NodeTrustHistoryEntryV2.decode)
        var labels: [AccountDeviceID: String] = [:]
        for (key, value) in try NodeAccountRawJSON.members(fields["labels"]!) {
            let label = try NodeAccountRawJSON.string(value)
            guard NodeAccountLimits.validLabel(label) else { throw AccountProtocolError.malformedWire }
            labels[try AccountDeviceID(key)] = label
        }
        let more = try NodeAccountRawJSON.bool(fields["more"]!)
        // More follows only after a page with something on it.
        guard !more || !entries.isEmpty else { throw AccountProtocolError.malformedWire }
        return NodeTrustChainPageV2(
            accountID: try PlainpostAccountID(NodeAccountRawJSON.string(fields["accountID"]!)),
            nodeID: try AccountDeviceID(NodeAccountRawJSON.string(fields["nodeID"]!)),
            entries: entries,
            head: try NodeTrustCheckpointV1.decode(fields["head"]!),
            labels: labels,
            more: more,
            recoveryHold: try NodeAccountRawJSON.bool(fields["recoveryHold"]!),
            requestDigest: try AccountWireCodec.decodeBase64URL(NodeAccountRawJSON.string(fields["requestDigest"]!), exactBytes: 32)
        )
    }
}

/// `node.join-receipt.v2`: the Node's signed record of a pending join; `pendingDigest` is SHA-256 of the pending
/// record's wire.
public struct NodeJoinReceiptV2: Hashable, Sendable {
    public static let kind = "node.join-receipt.v2"
    public let accountID: PlainpostAccountID
    public let deviceID: AccountDeviceID
    public let existingMember: Bool
    public let expiresAt: Date
    public let nodeID: AccountDeviceID
    public let offerID: NodeJoinOfferID
    public let pendingDigest: Data

    public static func decode(_ payload: Data) throws -> NodeJoinReceiptV2 {
        let fields = try NodeAccountRawJSON.exact(payload, ["accountID", "deviceID", "existingMember", "expiresAt", "nodeID", "offerID", "pendingDigest"])
        return NodeJoinReceiptV2(
            accountID: try PlainpostAccountID(NodeAccountRawJSON.string(fields["accountID"]!)),
            deviceID: try AccountDeviceID(NodeAccountRawJSON.string(fields["deviceID"]!)),
            existingMember: try NodeAccountRawJSON.bool(fields["existingMember"]!),
            expiresAt: try NodeAccountTime.parse(NodeAccountRawJSON.string(fields["expiresAt"]!)),
            nodeID: try AccountDeviceID(NodeAccountRawJSON.string(fields["nodeID"]!)),
            offerID: try NodeJoinOfferID(NodeAccountRawJSON.string(fields["offerID"]!)),
            pendingDigest: try AccountWireCodec.decodeBase64URL(NodeAccountRawJSON.string(fields["pendingDigest"]!), exactBytes: 32)
        )
    }
}

/// `node.join-status.v1`: a joining device's view of its request.
public struct NodeJoinStatusV1: Hashable, Sendable {
    public static let kind = "node.join-status.v1"
    public enum State: String, Sendable { case pending, admitted, expired }
    public let accountID: PlainpostAccountID
    public let deviceID: AccountDeviceID
    public let head: NodeTrustCheckpointV1
    public let nodeID: AccountDeviceID
    public let offerID: NodeJoinOfferID
    public let state: State

    public static func decode(_ payload: Data) throws -> NodeJoinStatusV1 {
        let fields = try NodeAccountRawJSON.exact(payload, ["accountID", "deviceID", "head", "nodeID", "offerID", "state"])
        guard let state = State(rawValue: try NodeAccountRawJSON.string(fields["state"]!)) else { throw AccountProtocolError.malformedWire }
        return NodeJoinStatusV1(
            accountID: try PlainpostAccountID(NodeAccountRawJSON.string(fields["accountID"]!)),
            deviceID: try AccountDeviceID(NodeAccountRawJSON.string(fields["deviceID"]!)),
            head: try NodeTrustCheckpointV1.decode(fields["head"]!),
            nodeID: try AccountDeviceID(NodeAccountRawJSON.string(fields["nodeID"]!)),
            offerID: try NodeJoinOfferID(NodeAccountRawJSON.string(fields["offerID"]!)),
            state: state
        )
    }
}

/// `node.descriptor.v1`: the Node's signed endpoint list.
public struct NodeDescriptorV1: Hashable, Sendable {
    public static let kind = "node.descriptor.v1"
    public let accountID: PlainpostAccountID
    public let endpoints: [String]
    public let head: NodeTrustCheckpointV1
    public let issuedAt: Date
    public let nodeID: AccountDeviceID
    public let signingKey: Data

    public static func decode(_ payload: Data) throws -> NodeDescriptorV1 {
        let fields = try NodeAccountRawJSON.exact(payload, ["accountID", "endpoints", "head", "issuedAt", "nodeID", "signingKey"])
        return NodeDescriptorV1(
            accountID: try PlainpostAccountID(NodeAccountRawJSON.string(fields["accountID"]!)),
            endpoints: try NodeAccountRawJSON.elements(fields["endpoints"]!, maximumCount: 16).map(NodeAccountRawJSON.string),
            head: try NodeTrustCheckpointV1.decode(fields["head"]!),
            issuedAt: try NodeAccountTime.parse(NodeAccountRawJSON.string(fields["issuedAt"]!)),
            nodeID: try AccountDeviceID(NodeAccountRawJSON.string(fields["nodeID"]!)),
            signingKey: try AccountWireCodec.decodeBase64URL(NodeAccountRawJSON.string(fields["signingKey"]!), exactBytes: 65)
        )
    }
}

/// `node.join-offer-state.v2`: the approver's long-poll answer for its offer.
public struct NodeJoinOfferStateV2: Hashable, Sendable {
    public static let kind = "node.join-offer-state.v2"
    public enum State: String, Sendable { case waiting, requested, used, expired }
    public let offerID: NodeJoinOfferID
    public let state: State
    /// Present once a device asked: the request's exact bytes, the Node's exact pending record and the request's MAC.
    public let requestWire: Data?
    public let pendingWire: Data?
    public let requestMAC: Data?

    public static func decode(_ data: Data) throws -> NodeJoinOfferStateV2 {
        let fields = try NodeAccountRawJSON.members(data, maximumBytes: 64 * 1024)
        let keys = Set(fields.keys)
        let pendingKeys: Set<String> = ["pending", "request", "requestMAC"]
        guard keys == ["kind", "offerID", "state"] || keys == Set(["kind", "offerID", "state"]).union(pendingKeys),
              try NodeAccountRawJSON.string(fields["kind"]!) == kind,
              let state = State(rawValue: try NodeAccountRawJSON.string(fields["state"]!))
        else { throw AccountProtocolError.malformedWire }
        return NodeJoinOfferStateV2(
            offerID: try NodeJoinOfferID(NodeAccountRawJSON.string(fields["offerID"]!)),
            state: state,
            requestWire: fields["request"],
            pendingWire: fields["pending"],
            requestMAC: try fields["requestMAC"].map { try AccountWireCodec.decodeBase64URL(NodeAccountRawJSON.string($0), exactBytes: 32) }
        )
    }
}

/// `node.trust-problem.v1`: every trust route failure.
public struct NodeTrustProblemV1: Sendable {
    public enum Code: String, Sendable {
        case invalid, notSigner = "not-signer", notFound = "not-found", staleParent = "stale-parent"
        case refused, nodeTarget = "node-target"
        case recoveryRefused = "recovery-refused", deviceRemoved = "device-removed", unavailable
        /// The change is signed under a key suite the Node does not know: a newer client made it, and the Node needs
        /// updating.
        case updateRequired = "update-required"
    }
    public let code: Code
    /// The head a stale change must be rebuilt on.
    public let head: NodeTrustCheckpointV1?
    /// For device-removed: a Node-signed chain page.
    public let page: NodeSignedDocumentV1?

    public static func decode(_ data: Data) throws -> NodeTrustProblemV1 {
        let fields = try NodeAccountRawJSON.members(data, maximumBytes: 24 * 1024 * 1024)
        guard Set(fields.keys).isSubset(of: ["code", "head", "kind", "page"]),
              let kind = fields["kind"], try NodeAccountRawJSON.string(kind) == "node.trust-problem.v1",
              let codeValue = fields["code"], let code = Code(rawValue: try NodeAccountRawJSON.string(codeValue))
        else { throw AccountProtocolError.malformedWire }
        return NodeTrustProblemV1(code: code, head: try fields["head"].map(NodeTrustCheckpointV1.decode), page: try fields["page"].map { try NodeSignedDocumentV1.decode($0) })
    }
}

/// Request and result bodies of the Node's trust routes.
public enum NodeTrustWire {
    /// `POST /v1/trust/commits`: `node.trust-commit-request.v2`.
    public static func commitRequest(parent: NodeTrustCheckpointV1, entry: NodeTrustHistoryEntryV2) -> Data {
        Data("{\"entry\":".utf8) + entry.wire + Data(",\"kind\":\"node.trust-commit-request.v2\",\"parent\":".utf8) + Data(parent.encoded.utf8) + Data("}".utf8)
    }

    /// `POST /v1/recovery/use`: `node.recovery-use-request.v2`.
    public static func recoveryUseRequest(parent: NodeTrustCheckpointV1, entry: NodeTrustHistoryEntryV2, label: String) throws -> Data {
        guard NodeAccountLimits.validLabel(label) else { throw AccountProtocolError.malformedWire }
        return Data("{\"entry\":".utf8) + entry.wire + Data(",\"kind\":\"node.recovery-use-request.v2\",\"label\":".utf8) + Data(NodeAccountJSON.string(label).utf8)
            + Data(",\"parent\":".utf8) + Data(parent.encoded.utf8) + Data("}".utf8)
    }

    /// `node.trust-commit-result.v1`: the head after the change.
    public static func decodeCommitResult(_ data: Data) throws -> NodeTrustCheckpointV1 {
        let fields = try NodeAccountRawJSON.exact(data, ["head", "kind"])
        guard try NodeAccountRawJSON.string(fields["kind"]!) == "node.trust-commit-result.v1" else { throw AccountProtocolError.malformedWire }
        return try NodeTrustCheckpointV1.decode(fields["head"]!)
    }

    /// `POST /v1/trust/join-offers`.
    public static func offerRegistration(offer: NodeJoinOfferV1, macKey: Data) -> Data {
        Data("{\"kind\":\"node.join-offer-registration.v1\",\"macKey\":".utf8) + Data(NodeAccountJSON.base64URL(macKey).utf8) + Data(",\"offer\":".utf8) + offer.wire + Data("}".utf8)
    }

    /// `node.join-offer-registered.v1`.
    public static func decodeOfferRegistered(_ data: Data) throws -> (offerID: NodeJoinOfferID, expiresAt: Date) {
        let fields = try NodeAccountRawJSON.exact(data, ["expiresAt", "kind", "offerID"])
        guard try NodeAccountRawJSON.string(fields["kind"]!) == "node.join-offer-registered.v1" else { throw AccountProtocolError.malformedWire }
        return (try NodeJoinOfferID(NodeAccountRawJSON.string(fields["offerID"]!)), try NodeAccountTime.parse(NodeAccountRawJSON.string(fields["expiresAt"]!)))
    }

    /// `POST /v1/trust/recovery-confirm`.
    public static func recoveryConfirmRequest(head: NodeTrustCheckpointV1) -> Data {
        Data("{\"head\":".utf8) + Data(head.encoded.utf8) + Data(",\"kind\":\"node.recovery-confirm-request.v1\"}".utf8)
    }

    /// `POST /v1/join/requests`.
    public static func joinSubmission(request: NodeJoinRequestV2, mac: Data) -> Data {
        Data("{\"kind\":\"node.join-request-submission.v1\",\"mac\":".utf8) + Data(NodeAccountJSON.base64URL(mac).utf8) + Data(",\"request\":".utf8) + request.wire + Data("}".utf8)
    }

    /// `POST /v1/bootstrap/genesis`: `node.genesis-request.v2`, the genesis entry and this device's label.
    public static func genesisRequest(entry: NodeTrustHistoryEntryV2, label: String) throws -> Data {
        guard NodeAccountLimits.validLabel(label) else { throw AccountProtocolError.malformedWire }
        return Data("{\"entry\":".utf8) + entry.wire + Data(",\"kind\":\"node.genesis-request.v2\",\"label\":".utf8) + Data(NodeAccountJSON.string(label).utf8) + Data("}".utf8)
    }

    /// The genesis entry and label a `node.genesis-request.v2` body carries.
    public static func decodeGenesisRequest(_ data: Data) throws -> (entry: NodeTrustHistoryEntryV2, label: String) {
        let fields = try NodeAccountRawJSON.exact(data, ["entry", "kind", "label"])
        guard try NodeAccountRawJSON.string(fields["kind"]!) == "node.genesis-request.v2" else { throw AccountProtocolError.malformedWire }
        return (try NodeTrustHistoryEntryV2.decode(fields["entry"]!), try NodeAccountRawJSON.string(fields["label"]!))
    }

    /// `node.genesis-result.v1`.
    public static func decodeGenesisResult(_ data: Data) throws -> (accountID: PlainpostAccountID, nodeID: AccountDeviceID, head: NodeTrustCheckpointV1) {
        let fields = try NodeAccountRawJSON.exact(data, ["accountID", "head", "kind", "nodeID"])
        guard try NodeAccountRawJSON.string(fields["kind"]!) == "node.genesis-result.v1" else { throw AccountProtocolError.malformedWire }
        return (try PlainpostAccountID(NodeAccountRawJSON.string(fields["accountID"]!)), try AccountDeviceID(NodeAccountRawJSON.string(fields["nodeID"]!)), try NodeTrustCheckpointV1.decode(fields["head"]!))
    }
}

import CryptoKit
import Foundation

// Wires of the Central link (design §5, Batch 7): the optional add-on that joins a Node
// account to an identity at Plainpost's server, so the Node can send push. The Go
// package `protocol/linkwire` is the source of truth for every byte here
// (`Protocol/account-v1/fixtures/central-link-v1.json`). Go writes these objects with its
// HTML escaping off; every string here is base64url, a UUID, a time, a kind or an origin,
// so the two spellings are the same.

public enum CentralLinkCapability {
    /// Listed in the Node's `/v1/capabilities` when it serves the Central link routes.
    public static let node = "central_link.v1"
    /// The entitlement Central grants for push.
    public static let push = "push"
}

/// The kinds of the Central link wires.
public enum CentralLinkKind {
    public static let challenge = "node.central-link-challenge.v1"
    public static let challengeResult = "node.central-link-challenge-result.v1"
    public static let deletionOrder = "node.central-link-delete.v1"
    public static let deletionOrderResult = "node.central-link-deletion-order.v1"
    public static let linkDocument = "central.link.v1"
    public static let entitlements = "central.link-entitlements.v1"
    public static let linkRequest = "central.link-request.v1"
    /// A link request whose account is a hosted session's (`Authorization: PlainpostHosted`).
    public static let hostedLinkRequest = "hosted.link-request.v1"
    public static let linkResult = "central.link-result.v1"
    public static let linkDeleteRequest = "central.link-delete-request.v1"
    public static let linkInstall = "node.central-link-install.v1"
    public static let linkState = "node.central-link-state.v1"
    public static let pushToken = "node.push-token.v1"
    public static let pushTokenResult = "node.push-token-result.v1"
}

/// The push service a route goes through (Go `linkwire.Transport`). Every push route names
/// one, so a non-Apple client registers later by a new value, not a new wire
/// (team-foundations design §4.3, owner decision D11). The route is a request the Node
/// decodes, so the set is closed: APNs is served, `fcm` and `wns` are reserved names a
/// route can't use yet, and any other name is refused.
public enum CentralLinkTransport: String, CaseIterable, Sendable {
    case apns
    case fcm
    case wns

    /// Whether a route on this transport is accepted today.
    public var isServed: Bool { self == .apns }
}

/// A device's push route as `node.push-token.v1` carries it: the transport, its token, and
/// for APNs the topic and environment. Building one checks it as the Node's decoder does
/// (`linkwire.validRoute`), so the app never sends a route the Node refuses.
public struct CentralLinkPushRoute: Hashable, Sendable {
    /// `linkwire.MaxAPNsTokenBytes`.
    public static let maximumAPNsTokenBytes = 128

    public let transport: CentralLinkTransport
    public let token: Data
    public let topic: String?
    public let environment: String?

    /// An APNs route: the device token, the app's topic, and `production` or `sandbox`.
    public static func apns(token: Data, topic: String, environment: String) throws -> CentralLinkPushRoute {
        try CentralLinkPushRoute(transport: CentralLinkTransport.apns.rawValue, token: token, topic: topic, environment: environment)
    }

    /// A route from its wire members; throws for an unknown or reserved transport, or an
    /// APNs route that isn't well formed.
    public init(transport: String, token: Data, topic: String?, environment: String?) throws {
        guard let known = CentralLinkTransport(rawValue: transport), known.isServed else { throw AccountProtocolError.malformedWire }
        switch known {
        case .apns:
            guard !token.isEmpty, token.count <= Self.maximumAPNsTokenBytes,
                  let topic, Self.validTopic(topic),
                  let environment, environment == "production" || environment == "sandbox"
            else { throw AccountProtocolError.malformedWire }
        case .fcm, .wns:
            throw AccountProtocolError.malformedWire
        }
        self.transport = known
        self.token = token
        self.topic = topic
        self.environment = environment
    }

    /// 1 to 255 bytes of ASCII letters, digits, `.`, `-` and `_`, as Go's `validTopic`.
    static func validTopic(_ topic: String) -> Bool {
        guard !topic.isEmpty, topic.utf8.count <= 255 else { return false }
        return topic.unicodeScalars.allSatisfy { ("a" ... "z").contains($0) || ("A" ... "Z").contains($0) || ("0" ... "9").contains($0) || ".-_".unicodeScalars.contains($0) }
    }
}

/// `node.central-link-challenge.v1`'s payload: the Node asks Central to link its key for
/// its account, once, before `expiresAt`.
public struct CentralLinkChallengeV1: Hashable, Sendable {
    public let accountID: PlainpostAccountID
    public let expiresAt: Date
    public let nodeAgreementPublicKey: Data
    public let nodeID: AccountDeviceID
    public let nodeSigningPublicKey: Data
    public let nonce: Data

    public var encoded: Data {
        NodeAccountJSON.data([
            ("accountID", NodeAccountJSON.string(accountID.rawValue)),
            ("expiresAt", NodeAccountJSON.string(NodeAccountTime.string(expiresAt))),
            ("nodeAgreementPublicKey", NodeAccountJSON.base64URL(nodeAgreementPublicKey)),
            ("nodeID", NodeAccountJSON.string(nodeID.rawValue)),
            ("nodeSigningPublicKey", NodeAccountJSON.base64URL(nodeSigningPublicKey)),
            ("nonce", NodeAccountJSON.base64URL(nonce)),
        ])
    }

    public static func decode(_ payload: Data) throws -> CentralLinkChallengeV1 {
        let fields = try NodeAccountRawJSON.exact(payload, ["accountID", "expiresAt", "nodeAgreementPublicKey", "nodeID", "nodeSigningPublicKey", "nonce"], maximumBytes: 16 * 1024)
        let value = CentralLinkChallengeV1(
            accountID: try PlainpostAccountID(NodeAccountRawJSON.string(fields["accountID"]!)),
            expiresAt: try NodeAccountTime.parse(NodeAccountRawJSON.string(fields["expiresAt"]!)),
            nodeAgreementPublicKey: try AccountWireCodec.decodeBase64URL(NodeAccountRawJSON.string(fields["nodeAgreementPublicKey"]!), exactBytes: 65),
            nodeID: try AccountDeviceID(NodeAccountRawJSON.string(fields["nodeID"]!)),
            nodeSigningPublicKey: try AccountWireCodec.decodeBase64URL(NodeAccountRawJSON.string(fields["nodeSigningPublicKey"]!), exactBytes: 65),
            nonce: try AccountWireCodec.decodeBase64URL(NodeAccountRawJSON.string(fields["nonce"]!), exactBytes: 32)
        )
        guard value.encoded == payload else { throw AccountProtocolError.nonCanonicalValue }
        return value
    }
}

/// `node.central-link-challenge-result.v1`: the Node's signed challenge, and the Central
/// origin the device must link at when the Node is configured with one.
public struct CentralLinkChallengeResultV1: Hashable, Sendable {
    public let centralOrigin: String?
    public let challenge: NodeSignedDocumentV1
    public let payload: CentralLinkChallengeV1

    public static func decode(_ data: Data) throws -> CentralLinkChallengeResultV1 {
        let members = try NodeAccountRawJSON.members(data, maximumBytes: 16 * 1024)
        let expected: Set<String> = members["centralOrigin"] == nil ? ["challenge", "kind"] : ["centralOrigin", "challenge", "kind"]
        guard Set(members.keys) == expected, try NodeAccountRawJSON.string(members["kind"]!) == CentralLinkKind.challengeResult else { throw AccountProtocolError.malformedWire }
        let origin = try members["centralOrigin"].map(NodeAccountRawJSON.string)
        guard origin.map(CentralLinkWire.validOrigin) ?? true else { throw AccountProtocolError.malformedWire }
        let challenge = try NodeSignedDocumentV1.decode(members["challenge"]!, maximumBytes: 16 * 1024)
        guard challenge.kind == CentralLinkKind.challenge, challenge.encoded == members["challenge"]! else { throw AccountProtocolError.nonCanonicalValue }
        let value = CentralLinkChallengeResultV1(centralOrigin: origin, challenge: challenge, payload: try CentralLinkChallengeV1.decode(challenge.payload))
        guard value.encoded == data else { throw AccountProtocolError.nonCanonicalValue }
        return value
    }

    public var encoded: Data {
        var members: [(String, String)] = []
        if let centralOrigin { members.append(("centralOrigin", NodeAccountJSON.string(centralOrigin))) }
        members.append(("challenge", NodeAccountJSON.raw(challenge.encoded)))
        members.append(("kind", NodeAccountJSON.string(CentralLinkKind.challengeResult)))
        return NodeAccountJSON.data(members)
    }
}

/// `{"issuedAt","kind","payload","serverKeyID","signature"}`: a document Central signs with
/// its trust-pagination key (operation `central.document.verify`).
public struct CentralDocumentV1: Hashable, Sendable {
    public let issuedAt: Date
    public let kind: String
    public let payload: Data
    public let serverKeyID: String
    public let signature: Data

    public init(issuedAt: Date, kind: String, payload: Data, serverKeyID: String, signature: Data) throws {
        guard !kind.isEmpty, !payload.isEmpty, AccountWireCodec.isKeyID(serverKeyID), signature.count == 64 else { throw AccountProtocolError.malformedWire }
        self.issuedAt = NodeAccountTime.truncated(issuedAt); self.kind = kind; self.payload = payload; self.serverKeyID = serverKeyID; self.signature = signature
    }

    /// `"Plainpost.CentralDocument.v1"`, u16 1, kind, payload, issuedAt, serverKeyID.
    public var transcript: Data {
        AccountTranscript.parts([
            Data("Plainpost.CentralDocument.v1".utf8), AccountTranscript.u16(1), Data(kind.utf8), payload,
            Data(NodeAccountTime.string(issuedAt).utf8), Data(serverKeyID.utf8),
        ])
    }

    public var encoded: Data {
        NodeAccountJSON.data([
            ("issuedAt", NodeAccountJSON.string(NodeAccountTime.string(issuedAt))),
            ("kind", NodeAccountJSON.string(kind)),
            ("payload", NodeAccountJSON.base64URL(payload)),
            ("serverKeyID", NodeAccountJSON.string(serverKeyID)),
            ("signature", NodeAccountJSON.base64URL(signature)),
        ])
    }

    public static func decode(_ data: Data, kind: String) throws -> CentralDocumentV1 {
        let fields = try NodeAccountRawJSON.exact(data, ["issuedAt", "kind", "payload", "serverKeyID", "signature"], maximumBytes: 16 * 1024)
        guard try NodeAccountRawJSON.string(fields["kind"]!) == kind else { throw AccountProtocolError.malformedWire }
        let value = try CentralDocumentV1(
            issuedAt: NodeAccountTime.parse(NodeAccountRawJSON.string(fields["issuedAt"]!)),
            kind: kind,
            payload: AccountWireCodec.decodeBase64URL(NodeAccountRawJSON.string(fields["payload"]!)),
            serverKeyID: NodeAccountRawJSON.string(fields["serverKeyID"]!),
            signature: AccountWireCodec.decodeBase64URL(NodeAccountRawJSON.string(fields["signature"]!), exactBytes: 64)
        )
        guard value.encoded == data else { throw AccountProtocolError.nonCanonicalValue }
        return value
    }
}

/// `central.link.v1`'s payload: Central linked the Node's key for the account.
public struct CentralLinkDocumentV1: Hashable, Sendable {
    public let accountID: PlainpostAccountID
    /// The Node challenge it answered; nil for a link Central mapped from the Node's
    /// existing installation (`mapped`).
    public let challengeNonce: Data?
    public let linkID: String
    public let mapped: Bool
    public let nodeID: AccountDeviceID
    public let nodeSigningKeyDigest: Data

    public static func decode(_ payload: Data) throws -> CentralLinkDocumentV1 {
        let members = try NodeAccountRawJSON.members(payload, maximumBytes: 4 * 1024)
        var expected: Set<String> = ["accountID", "linkID", "nodeID", "nodeSigningKeyDigest"]
        if members["challengeNonce"] != nil { expected.insert("challengeNonce") }
        if members["mapped"] != nil { expected.insert("mapped") }
        guard Set(members.keys) == expected else { throw AccountProtocolError.malformedWire }
        let link = try NodeAccountRawJSON.string(members["linkID"]!)
        _ = try AccountDeviceID(link)
        let value = CentralLinkDocumentV1(
            accountID: try PlainpostAccountID(NodeAccountRawJSON.string(members["accountID"]!)),
            challengeNonce: try members["challengeNonce"].map { try AccountWireCodec.decodeBase64URL(NodeAccountRawJSON.string($0), exactBytes: 32) },
            linkID: link,
            mapped: try members["mapped"].map(NodeAccountRawJSON.bool) ?? false,
            nodeID: try AccountDeviceID(NodeAccountRawJSON.string(members["nodeID"]!)),
            nodeSigningKeyDigest: try AccountWireCodec.decodeBase64URL(NodeAccountRawJSON.string(members["nodeSigningKeyDigest"]!), exactBytes: 32)
        )
        guard (value.challengeNonce == nil) == value.mapped, value.encoded == payload else { throw AccountProtocolError.nonCanonicalValue }
        return value
    }

    public var encoded: Data {
        var members: [(String, String)] = [("accountID", NodeAccountJSON.string(accountID.rawValue))]
        if let challengeNonce { members.append(("challengeNonce", NodeAccountJSON.base64URL(challengeNonce))) }
        members.append(("linkID", NodeAccountJSON.string(linkID)))
        if mapped { members.append(("mapped", "true")) }
        members.append(("nodeID", NodeAccountJSON.string(nodeID.rawValue)))
        members.append(("nodeSigningKeyDigest", NodeAccountJSON.base64URL(nodeSigningKeyDigest)))
        return NodeAccountJSON.data(members)
    }
}

/// `central.link-entitlements.v1`'s payload. Apps only display it: it gates only services
/// Central or Plainpost runs, never anything a device or the Node does by itself.
public struct CentralLinkEntitlementsV1: Hashable, Sendable {
    public let expiresAt: Date
    public let features: [String]
    public let linkID: String
    public let nodeID: AccountDeviceID

    public static func decode(_ payload: Data) throws -> CentralLinkEntitlementsV1 {
        let fields = try NodeAccountRawJSON.exact(payload, ["expiresAt", "features", "linkID", "nodeID"], maximumBytes: 8 * 1024)
        let features = try NodeAccountRawJSON.elements(fields["features"]!, maximumCount: 32).map(NodeAccountRawJSON.string)
        let link = try NodeAccountRawJSON.string(fields["linkID"]!)
        _ = try AccountDeviceID(link)
        let value = CentralLinkEntitlementsV1(
            expiresAt: try NodeAccountTime.parse(NodeAccountRawJSON.string(fields["expiresAt"]!)),
            features: features, linkID: link,
            nodeID: try AccountDeviceID(NodeAccountRawJSON.string(fields["nodeID"]!))
        )
        guard CentralLinkWire.validFeatures(features), value.encoded == payload else { throw AccountProtocolError.nonCanonicalValue }
        return value
    }

    public var encoded: Data {
        NodeAccountJSON.data([
            ("expiresAt", NodeAccountJSON.string(NodeAccountTime.string(expiresAt))),
            ("features", "[" + features.map(NodeAccountJSON.string).joined(separator: ",") + "]"),
            ("linkID", NodeAccountJSON.string(linkID)),
            ("nodeID", NodeAccountJSON.string(nodeID.rawValue)),
        ])
    }
}

/// `central.link-result.v1`: Central's link document and the link credential sealed to the
/// Node's agreement key. The device can't open the credential; it hands it on unchanged.
public struct CentralLinkResultV1: Hashable, Sendable {
    public let link: CentralDocumentV1
    public let document: CentralLinkDocumentV1
    /// The `sealedCredential` object's exact bytes.
    public let sealedCredential: Data

    public static func decode(_ data: Data) throws -> CentralLinkResultV1 {
        let fields = try NodeAccountRawJSON.exact(data, ["kind", "link", "sealedCredential"], maximumBytes: 16 * 1024)
        guard try NodeAccountRawJSON.string(fields["kind"]!) == CentralLinkKind.linkResult else { throw AccountProtocolError.malformedWire }
        let link = try CentralDocumentV1.decode(fields["link"]!, kind: CentralLinkKind.linkDocument)
        let sealed = fields["sealedCredential"]!
        let sealedFields = try NodeAccountRawJSON.exact(sealed, ["ciphertext", "credentialExpiresAt", "ephemeralPublicKey", "nonce"])
        let canonicalSealed = NodeAccountJSON.data([
            ("ciphertext", NodeAccountJSON.base64URL(try AccountWireCodec.decodeBase64URL(NodeAccountRawJSON.string(sealedFields["ciphertext"]!), exactBytes: 48))),
            ("credentialExpiresAt", NodeAccountJSON.string(NodeAccountTime.string(try NodeAccountTime.parse(NodeAccountRawJSON.string(sealedFields["credentialExpiresAt"]!))))),
            ("ephemeralPublicKey", NodeAccountJSON.base64URL(try AccountWireCodec.decodeBase64URL(NodeAccountRawJSON.string(sealedFields["ephemeralPublicKey"]!), exactBytes: 65))),
            ("nonce", NodeAccountJSON.base64URL(try AccountWireCodec.decodeBase64URL(NodeAccountRawJSON.string(sealedFields["nonce"]!), exactBytes: 12))),
        ])
        guard canonicalSealed == sealed else { throw AccountProtocolError.nonCanonicalValue }
        let value = CentralLinkResultV1(link: link, document: try CentralLinkDocumentV1.decode(link.payload), sealedCredential: sealed)
        guard value.encoded == data else { throw AccountProtocolError.nonCanonicalValue }
        return value
    }

    public var encoded: Data {
        NodeAccountJSON.data([
            ("kind", NodeAccountJSON.string(CentralLinkKind.linkResult)),
            ("link", NodeAccountJSON.raw(link.encoded)),
            ("sealedCredential", NodeAccountJSON.raw(sealedCredential)),
        ])
    }

    /// Whether Central's link answers exactly this challenge: the account, the Node, its
    /// signing key and the challenge's nonce.
    public func answers(_ challenge: CentralLinkChallengeV1) -> Bool {
        document.accountID == challenge.accountID && document.nodeID == challenge.nodeID && !document.mapped
            && document.challengeNonce == challenge.nonce
            && document.nodeSigningKeyDigest == Data(SHA256.hash(data: challenge.nodeSigningPublicKey))
    }
}

/// The Node's report of its link: `node.central-link-state.v1` (with kind) or `/v1/status`'s
/// `centralLink` member (without). Apps only display the features.
///
/// Read tolerantly: it is display-only and a newer Node may report more. A state this app
/// doesn't know reads as `stopped` (the link can't send: "Turn them on again"), and members
/// it doesn't know (a `reason`) are ignored; `reason` is kept when it is a string.
public struct CentralLinkStateV1: Hashable, Sendable, Codable {
    public enum State: String, Hashable, Sendable, Codable {
        case on
        case off
        case turningOff = "turning-off"
        /// The Node's link stopped working (Plainpost's push service refused it for good):
        /// the user turns notifications on again.
        case stopped

        /// The one mapping from the wire: anything unknown is `stopped`.
        public static func reading(_ value: String) -> State { State(rawValue: value) ?? .stopped }
    }

    public let state: State
    public let features: [String]
    public let expiresAt: Date?
    /// The Node's reason for `stopped`, when it gives one (display/log only).
    public let reason: String?

    public init(state: State, features: [String], expiresAt: Date?, reason: String? = nil) {
        self.state = state; self.features = features; self.expiresAt = expiresAt.map(NodeAccountTime.truncated); self.reason = reason
    }

    public static func decode(_ data: Data) throws -> CentralLinkStateV1 { try decode(data, kind: CentralLinkKind.linkState) }
    public static func decodeStatusObject(_ data: Data) throws -> CentralLinkStateV1 { try decode(data, kind: nil) }

    private static func decode(_ data: Data, kind: String?) throws -> CentralLinkStateV1 {
        let members = try NodeAccountRawJSON.members(data, maximumBytes: 4 * 1024)
        guard let stateMember = members["state"], let featuresMember = members["features"] else { throw AccountProtocolError.malformedWire }
        if let kind {
            guard let kindMember = members["kind"], try NodeAccountRawJSON.string(kindMember) == kind else { throw AccountProtocolError.malformedWire }
        } else if members["kind"] != nil {
            throw AccountProtocolError.malformedWire
        }
        let state = State.reading(try NodeAccountRawJSON.string(stateMember))
        let features = try NodeAccountRawJSON.elements(featuresMember, maximumCount: 32).map(NodeAccountRawJSON.string)
        guard CentralLinkWire.validFeatures(features) else { throw AccountProtocolError.malformedWire }
        let reason = members["reason"].flatMap { try? NodeAccountRawJSON.string($0) }
        return CentralLinkStateV1(state: state, features: features, expiresAt: try members["expiresAt"].map { try NodeAccountTime.parse(NodeAccountRawJSON.string($0)) }, reason: reason)
    }

    public func encoded(kind: String? = CentralLinkKind.linkState) -> Data {
        var members: [(String, String)] = []
        if let expiresAt { members.append(("expiresAt", NodeAccountJSON.string(NodeAccountTime.string(expiresAt)))) }
        members.append(("features", "[" + features.map(NodeAccountJSON.string).joined(separator: ",") + "]"))
        if let kind { members.append(("kind", NodeAccountJSON.string(kind))) }
        if let reason { members.append(("reason", NodeAccountJSON.string(reason))) }
        members.append(("state", NodeAccountJSON.string(state.rawValue)))
        return NodeAccountJSON.data(members)
    }
}

/// `node.central-link-deletion-order.v1`: the Node's signed order to delete its link, and
/// the Central origin to carry it to after an erase.
public struct CentralLinkDeletionOrderResultV1: Hashable, Sendable {
    public let order: NodeSignedDocumentV1
    public let origin: String

    public static func decode(_ data: Data) throws -> CentralLinkDeletionOrderResultV1 {
        let fields = try NodeAccountRawJSON.exact(data, ["kind", "order", "origin"], maximumBytes: 16 * 1024)
        guard try NodeAccountRawJSON.string(fields["kind"]!) == CentralLinkKind.deletionOrderResult else { throw AccountProtocolError.malformedWire }
        let order = try NodeSignedDocumentV1.decode(fields["order"]!, maximumBytes: 16 * 1024)
        let origin = try NodeAccountRawJSON.string(fields["origin"]!)
        guard order.kind == CentralLinkKind.deletionOrder, CentralLinkWire.validOrigin(origin) else { throw AccountProtocolError.malformedWire }
        let value = CentralLinkDeletionOrderResultV1(order: order, origin: origin)
        guard value.encoded == data else { throw AccountProtocolError.nonCanonicalValue }
        return value
    }

    public var encoded: Data {
        NodeAccountJSON.data([
            ("kind", NodeAccountJSON.string(CentralLinkKind.deletionOrderResult)),
            ("order", NodeAccountJSON.raw(order.encoded)),
            ("origin", NodeAccountJSON.string(origin)),
        ])
    }
}

/// Request bodies and small answers.
public enum CentralLinkWire {
    /// The Sign in with Apple nonce for a challenge: the token's nonce claim must be
    /// base64url of it, so one Apple token is good for one challenge.
    public static func appleNonce(challengePayload: Data) -> Data {
        Data(SHA256.hash(data: AccountTranscript.parts([Data("Plainpost.CentralLink.AppleNonce.v1".utf8), AccountTranscript.u16(1), challengePayload])))
    }

    /// `POST /v1/links` at Central.
    public static func linkRequest(appleIdentityToken: String, challenge: NodeSignedDocumentV1) -> Data {
        NodeAccountJSON.data([
            ("appleIdentityToken", NodeAccountJSON.string(appleIdentityToken)),
            ("challenge", NodeAccountJSON.raw(challenge.encoded)),
            ("kind", NodeAccountJSON.string(CentralLinkKind.linkRequest)),
        ])
    }

    /// `POST /v1/links` at Central with a hosted session: the session (in the
    /// `Authorization` header) names the account instead of an Apple token.
    public static func hostedLinkRequest(challenge: NodeSignedDocumentV1) -> Data {
        NodeAccountJSON.data([
            ("challenge", NodeAccountJSON.raw(challenge.encoded)),
            ("kind", NodeAccountJSON.string(CentralLinkKind.hostedLinkRequest)),
        ])
    }

    /// `PUT /v1/central/link` at the Node: Central's answer as it came, the origin it came
    /// from, and the Central key the device verified the link document with.
    public static func linkInstall(result: CentralLinkResultV1, origin: String, centralKeyID: String, centralPublicKey: Data) -> Data {
        NodeAccountJSON.data([
            ("centralKey", NodeAccountJSON.object([
                ("publicKey", NodeAccountJSON.base64URL(centralPublicKey)),
                ("serverKeyID", NodeAccountJSON.string(centralKeyID)),
            ])),
            ("kind", NodeAccountJSON.string(CentralLinkKind.linkInstall)),
            ("link", NodeAccountJSON.raw(result.link.encoded)),
            ("origin", NodeAccountJSON.string(origin)),
            ("sealedCredential", NodeAccountJSON.raw(result.sealedCredential)),
        ])
    }

    /// `PUT /v1/devices/self/push-token` at the Node: the device's route, its notification
    /// agreement key and the head it checks envelopes against. Topic and environment are
    /// written only when the route has them (APNs).
    public static func pushToken(agreementPublicKey: Data, route: CentralLinkPushRoute, trustHead: NodeTrustCheckpointV1) -> Data {
        var members: [(String, String)] = [("agreementPublicKey", NodeAccountJSON.base64URL(agreementPublicKey))]
        if let environment = route.environment { members.append(("environment", NodeAccountJSON.string(environment))) }
        members.append(("kind", NodeAccountJSON.string(CentralLinkKind.pushToken)))
        members.append(("token", NodeAccountJSON.base64URL(route.token)))
        if let topic = route.topic { members.append(("topic", NodeAccountJSON.string(topic))) }
        members.append(("transport", NodeAccountJSON.string(route.transport.rawValue)))
        members.append(("trustHead", trustHead.encoded))
        return NodeAccountJSON.data(members)
    }

    public enum PushTokenState: String, Sendable { case registered, waiting }

    public static func decodePushTokenResult(_ data: Data) throws -> PushTokenState {
        let fields = try NodeAccountRawJSON.exact(data, ["kind", "state"], maximumBytes: 1024)
        guard try NodeAccountRawJSON.string(fields["kind"]!) == CentralLinkKind.pushTokenResult,
              let state = PushTokenState(rawValue: try NodeAccountRawJSON.string(fields["state"]!))
        else { throw AccountProtocolError.malformedWire }
        guard NodeAccountJSON.data([("kind", NodeAccountJSON.string(CentralLinkKind.pushTokenResult)), ("state", NodeAccountJSON.string(state.rawValue))]) == data else { throw AccountProtocolError.nonCanonicalValue }
        return state
    }

    /// `POST /v1/links/delete` at Central: the Node's order, carried by a device after an
    /// erase.
    public static func linkDeleteRequest(order: NodeSignedDocumentV1) -> Data {
        NodeAccountJSON.data([
            ("kind", NodeAccountJSON.string(CentralLinkKind.linkDeleteRequest)),
            ("order", NodeAccountJSON.raw(order.encoded)),
        ])
    }

    /// The `code` of a `central.link-problem.v1`, `hosted.problem.v1` or
    /// `node.central-link-problem.v1` body.
    public static func problemCode(_ data: Data) -> String? {
        guard let fields = try? NodeAccountRawJSON.members(data, maximumBytes: 4 * 1024), let code = fields["code"] else { return nil }
        return try? NodeAccountRawJSON.string(code)
    }

    /// An https origin with no path, query, fragment or user, as Go's `ValidOrigin`.
    public static func validOrigin(_ origin: String) -> Bool {
        guard origin.utf8.count >= "https://a".utf8.count, origin.utf8.count <= 2048, origin.hasPrefix("https://") else { return false }
        return origin.dropFirst(8).unicodeScalars.allSatisfy { scalar in
            !"/?#@".unicodeScalars.contains(scalar) && scalar.value > 0x20 && scalar.value <= 0x7e
        }
    }

    static func validFeatures(_ features: [String]) -> Bool {
        guard features.count <= 32 else { return false }
        for (index, feature) in features.enumerated() {
            guard !feature.isEmpty, feature.utf8.count <= 64,
                  feature.unicodeScalars.allSatisfy({ ("a" ... "z").contains($0) || ("0" ... "9").contains($0) || "_-.".unicodeScalars.contains($0) }),
                  index == 0 || features[index - 1] < feature
            else { return false }
        }
        return true
    }
}

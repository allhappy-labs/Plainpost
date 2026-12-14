import CryptoKit
import Foundation

/// A Local API request signed by the browser extension's native host under its grant (agent-actions design, section
/// 16; owner decision 2026-11-21, option A). The native host re-encodes each frame the extension sends as its
/// canonical JSON (RFC 8785, `AgentRequestSigning.canonicalJSON`), so no duplicate member or other encoding survives to
/// be read one way when signed and another when run, and adds an `authorization` member: the grant's ID, the sequence,
/// `issuedAt` and a P-256 signature over the `Plainpost.LocalAPIRequest.v1` transcript. The transcript is
/// `AgentRequestSigning`'s framing under this domain, with the Local API method (`mail.open`) as the kind and the
/// SHA-256 of the canonical frame without `authorization` as the body digest, so a Local API signature never passes
/// as a core request's (`Plainpost.CoreAgentRequest.v1`) or the reverse. The Mac app's Local API server checks it
/// against the grant the core keeps (`LocalAPIGrantGate`, PlainpostLocalServer) and hands the route the canonical
/// frame it checked.
public enum LocalAPIRequestSigning {
    public static let domain = "Plainpost.LocalAPIRequest.v1"
    /// The frame's member that carries the signature.
    public static let member = "authorization"

    public struct Authorization: Codable, Equatable, Sendable {
        public let grantID: String
        public let sequence: Int
        /// RFC 3339 UTC in whole seconds (`AgentRequestSigning.issuedAtString`).
        public let issuedAt: String
        /// r ‖ s, 64 bytes, unpadded base64url.
        public let signature: String

        public init(grantID: String, sequence: Int, issuedAt: String, signature: String) {
            self.grantID = grantID
            self.sequence = sequence
            self.issuedAt = issuedAt
            self.signature = signature
        }
    }

    public enum Failure: Error, Equatable, Sendable {
        /// Not a JSON object, a member the canonical form doesn't take, or no `method` string.
        case frame
        case grantID
        case sequence
    }

    /// A frame taken apart: its method, its canonical bytes without `authorization`, and the authorization it carried.
    public struct Parts: Sendable {
        public let method: String
        public let body: Data
        public let authorization: Authorization?
    }

    /// `frame`'s method, canonical body and authorization (nil when it carries none, or one that isn't an
    /// authorization: a gated method is then refused as unsigned, and the body never carries it).
    public static func parts(of frame: Data) throws -> Parts {
        guard var object = (try? JSONSerialization.jsonObject(with: frame)) as? [String: Any],
              let method = object["method"] as? String else { throw Failure.frame }
        var authorization: Authorization?
        if let raw = object.removeValue(forKey: member), JSONSerialization.isValidJSONObject(raw),
           let data = try? JSONSerialization.data(withJSONObject: raw) {
            authorization = try? JSONDecoder().decode(Authorization.self, from: data)
        }
        let body: Data
        do {
            body = try AgentRequestSigning.canonicalJSON(JSONSerialization.data(withJSONObject: object))
        } catch {
            throw Failure.frame
        }
        return Parts(method: method, body: body, authorization: authorization)
    }

    /// The transcript of a request for `method` with canonical `body`, under `grantID` at `sequence` and `issuedAt`.
    public static func transcript(method: String, body: Data, grantID: String, sequence: Int, issuedAt: String) throws -> Data {
        guard let grantBytes = AgentRequestSigning.uuidBytes(grantID) else { throw Failure.grantID }
        guard (1...AgentRequestSigning.maximumSequence).contains(sequence) else { throw Failure.sequence }
        return AgentRequestSigning.transcript(
            domain: domain, grantID: grantBytes, sequence: UInt64(sequence), kind: method,
            bodySHA256: Data(SHA256.hash(data: body)), issuedAt: issuedAt)
    }

    /// `frame` as the native host forwards it: canonical, any `authorization` the extension put in it replaced by the
    /// grant's, signed with `sign` at `sequence` and `issuedAt`.
    public static func signed(
        _ frame: Data, grantID: String, sequence: Int, issuedAt: Date,
        sign: (Data) throws -> P256.Signing.ECDSASignature
    ) throws -> Data {
        let parts = try parts(of: frame)
        let issuedAtText = AgentRequestSigning.issuedAtString(issuedAt)
        let signature = try sign(transcript(method: parts.method, body: parts.body, grantID: grantID,
                                            sequence: sequence, issuedAt: issuedAtText))
        let authorization = Authorization(grantID: grantID, sequence: sequence, issuedAt: issuedAtText,
                                          signature: Base64URL.encode(signature.rawRepresentation))
        return try withAuthorization(parts.body, authorization)
    }

    /// The canonical `body` with `authorization` added (members sorted, as the rest are).
    static func withAuthorization(_ body: Data, _ authorization: Authorization) throws -> Data {
        guard var object = try JSONSerialization.jsonObject(with: body) as? [String: Any] else { throw Failure.frame }
        object[member] = try JSONSerialization.jsonObject(with: JSONEncoder().encode(authorization))
        return try AgentRequestSigning.canonicalJSON(JSONSerialization.data(withJSONObject: object))
    }

    /// `frame` canonical and without any `authorization` (forwarded unsigned when the host has no key to sign with).
    public static func unsigned(_ frame: Data) throws -> Data {
        try parts(of: frame).body
    }

    /// Whether `authorization`'s signature over `parts` is `agentKey`'s (SEC1 uncompressed, unpadded base64url).
    public static func isValid(_ parts: Parts, authorization: Authorization, agentKey: String) -> Bool {
        guard let raw = Base64URL.decode(agentKey), let key = try? P256.Signing.PublicKey(x963Representation: raw),
              let signatureBytes = Base64URL.decode(authorization.signature),
              let signature = try? P256.Signing.ECDSASignature(rawRepresentation: signatureBytes),
              let transcript = try? transcript(method: parts.method, body: parts.body, grantID: authorization.grantID,
                                               sequence: authorization.sequence, issuedAt: authorization.issuedAt)
        else { return false }
        return key.isValidSignature(signature, for: transcript)
    }

    /// `issuedAt` as a date; nil when it isn't RFC 3339 UTC in whole seconds.
    public static func date(_ issuedAt: String) -> Date? {
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime]
        formatter.timeZone = TimeZone(identifier: "UTC")
        guard let date = formatter.date(from: issuedAt), AgentRequestSigning.issuedAtString(date) == issuedAt else {
            return nil
        }
        return date
    }
}

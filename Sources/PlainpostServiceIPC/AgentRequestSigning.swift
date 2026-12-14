import CryptoKit
import Foundation
import PlainpostProtocolTypes

/// An outside agent's signed `PerformAction` (agent-actions slice 7; design section 8, owner decision 2026-11-21;
/// `Protocol/core-api-v1/README.md`, "Agent grants"). The request names its grant and carries a P-256 signature over
/// the `Plainpost.CoreAgentRequest.v1` transcript: node-session-v1's framing (a four-byte big-endian length, then the
/// bytes) of the domain, the version (two bytes, 1), the grant ID's 16 bytes, the sequence (eight bytes), the kind, the
/// SHA-256 of the request's canonical JSON without `signature` (RFC 8785), and `issuedAt`. The core
/// (`core/agentgrants`) checks the same bytes; `fixtures/agent-requests.json` pins them for both.
public enum AgentRequestSigning {
    public static let domain = "Plainpost.CoreAgentRequest.v1"
    public static let version: UInt16 = 1
    /// The largest sequence the wire carries (JSON's exact integers).
    public static let maximumSequence = 9_007_199_254_740_991

    public enum Failure: Error, Equatable, Sendable {
        /// A grant ID that isn't a canonical lowercase UUID.
        case grantID
        /// A sequence outside 1…2^53 - 1.
        case sequence
        /// A body the canonical form doesn't take: a non-integer or out-of-range number, or bytes that aren't JSON.
        case body
        case key
    }

    /// `request` with `grantID` and its signature at `sequence` and `issuedAt` (whole seconds, UTC) under `key`. A
    /// grant or an approval in `request` stays: the core refuses both from an outside agent, and the service's
    /// admission refuses them first.
    public static func signed(
        _ request: CoreAPIV1.PerformAction, grantID: String, sequence: Int, issuedAt: Date,
        key: P256.Signing.PrivateKey
    ) throws -> CoreAPIV1.PerformAction {
        try signed(request, grantID: grantID, sequence: sequence, issuedAt: issuedAt, sign: { try key.signature(for: $0) })
    }

    /// The same, signing with `sign` (P-256 ECDSA over SHA-256 of the bytes it is given): a Secure Enclave key's.
    public static func signed(
        _ request: CoreAPIV1.PerformAction, grantID: String, sequence: Int, issuedAt: Date,
        sign: (Data) throws -> P256.Signing.ECDSASignature
    ) throws -> CoreAPIV1.PerformAction {
        var unsigned = request
        unsigned.grantID = grantID
        unsigned.signature = nil
        let issuedAtText = issuedAtString(issuedAt)
        let transcript = try transcript(of: unsigned, sequence: sequence, issuedAt: issuedAtText)
        let signature = try sign(transcript)
        unsigned.signature = .init(sequence: sequence, issuedAt: issuedAtText,
                                   value: Base64URL.encode(signature.rawRepresentation))
        return unsigned
    }

    /// The transcript of `request` (its `grantID` set, its `signature` ignored) at `sequence` and `issuedAt`.
    public static func transcript(of request: CoreAPIV1.PerformAction, sequence: Int, issuedAt: String) throws -> Data {
        guard let grantID = request.grantID, let grantBytes = uuidBytes(grantID) else { throw Failure.grantID }
        guard (1...maximumSequence).contains(sequence) else { throw Failure.sequence }
        let digest = Data(SHA256.hash(data: try signedBody(request)))
        return transcript(grantID: grantBytes, sequence: UInt64(sequence), kind: CoreAPIV1.PerformAction.kind,
                          bodySHA256: digest, issuedAt: issuedAt)
    }

    /// The canonical JSON the body digest covers: `request` as the wire carries it, without `signature`. Absent
    /// members are left out (the generated encoder never writes `null`).
    public static func signedBody(_ request: CoreAPIV1.PerformAction) throws -> Data {
        var unsigned = request
        unsigned.signature = nil
        return try canonicalJSON(JSONEncoder().encode(unsigned))
    }

    /// The transcript's bytes, each field length-prefixed, under `domain` (this type's, or the Local API's own,
    /// `LocalAPIRequestSigning.domain`, so a signature under one never passes as the other).
    public static func transcript(
        domain: String = AgentRequestSigning.domain, grantID: Data, sequence: UInt64, kind: String, bodySHA256: Data, issuedAt: String
    ) -> Data {
        var out = Data()
        func field(_ bytes: Data) {
            withUnsafeBytes(of: UInt32(bytes.count).bigEndian) { out.append(contentsOf: $0) }
            out.append(bytes)
        }
        field(Data(domain.utf8))
        field(withUnsafeBytes(of: version.bigEndian) { Data($0) })
        field(grantID)
        field(withUnsafeBytes(of: sequence.bigEndian) { Data($0) })
        field(Data(kind.utf8))
        field(bodySHA256)
        field(Data(issuedAt.utf8))
        return out
    }

    /// RFC 3339 UTC in whole seconds, as the core writes it (2026-11-21T10:00:00Z).
    public static func issuedAtString(_ date: Date) -> String {
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime]
        formatter.timeZone = TimeZone(identifier: "UTC")
        return formatter.string(from: Date(timeIntervalSince1970: date.timeIntervalSince1970.rounded(.down)))
    }

    /// RFC 8785 for the JSON the core signs: members sorted by UTF-16 code units, no whitespace, only JSON's required
    /// escapes (`\u00xx` lowercase), integers only within ±(2^53 - 1).
    public static func canonicalJSON(_ json: Data) throws -> Data {
        let value: Any
        do {
            value = try JSONSerialization.jsonObject(with: json, options: [.fragmentsAllowed])
        } catch {
            throw Failure.body
        }
        var out = ""
        try write(value, into: &out)
        return Data(out.utf8)
    }

    private static func write(_ value: Any, into out: inout String) throws {
        switch value {
        case is NSNull:
            out += "null"
        case let number as NSNumber:
            if CFGetTypeID(number) == CFBooleanGetTypeID() {
                out += number.boolValue ? "true" : "false"
                return
            }
            // Integers only: a fraction or an exponent the core's canonical form never writes.
            switch String(cString: number.objCType) {
            case "C", "S", "I", "L", "Q":
                guard number.uint64Value <= UInt64(maximumSequence) else { throw Failure.body }
                out += String(number.uint64Value)
            case "c", "s", "i", "l", "q":
                let integer = number.int64Value
                guard (-Int64(maximumSequence)...Int64(maximumSequence)).contains(integer) else { throw Failure.body }
                out += String(integer)
            default:
                throw Failure.body
            }
        case let string as String:
            writeString(string, into: &out)
        case let array as [Any]:
            out += "["
            for (index, element) in array.enumerated() {
                if index > 0 { out += "," }
                try write(element, into: &out)
            }
            out += "]"
        case let object as [String: Any]:
            out += "{"
            let keys = object.keys.sorted { Array($0.utf16).lexicographicallyPrecedes(Array($1.utf16)) }
            for (index, key) in keys.enumerated() {
                if index > 0 { out += "," }
                writeString(key, into: &out)
                out += ":"
                try write(object[key]!, into: &out)
            }
            out += "}"
        default:
            throw Failure.body
        }
    }

    private static func writeString(_ string: String, into out: inout String) {
        out += "\""
        for scalar in string.unicodeScalars {
            switch scalar {
            case "\"": out += "\\\""
            case "\\": out += "\\\\"
            case "\u{08}": out += "\\b"
            case "\u{0C}": out += "\\f"
            case "\n": out += "\\n"
            case "\r": out += "\\r"
            case "\t": out += "\\t"
            default:
                if scalar.value < 0x20 {
                    out += String(format: "\\u%04x", scalar.value)
                } else {
                    out.unicodeScalars.append(scalar)
                }
            }
        }
        out += "\""
    }

    /// A canonical lowercase UUID's 16 bytes.
    static func uuidBytes(_ text: String) -> Data? {
        guard text.count == 36, text == text.lowercased(), let uuid = UUID(uuidString: text),
              uuid.uuidString.lowercased() == text else { return nil }
        return withUnsafeBytes(of: uuid.uuid) { Data($0) }
    }
}

/// Which kind of outside client holds a grant: an MCP client of the CLI (agent-actions slice 7) or the browser
/// extension's native host on the Local API (the Local API grant, design section 16). Each has its own pairing-code
/// prefix and its own idempotency-key name space, so a grant's kind is read from its ID and key alone
/// (`AgentGrantIdentity.kind(of:)`), with no core-api member for it.
public enum AgentClientKind: String, Sendable, Equatable, CaseIterable {
    case mcp
    case browser

    /// The prefix of the pairing code the client shows.
    public var pairingPrefix: String {
        switch self {
        case .mcp: "plainpost-mcp-client:"
        case .browser: "plainpost-browser-client:"
        }
    }

    /// The name the app's idempotency key for the client's grant is derived under.
    var idempotencyNamespace: String {
        switch self {
        case .mcp: "plainpost.mcp-client"
        case .browser: "plainpost.browser-client"
        }
    }

    /// What Settings calls a client of this kind.
    public var title: String {
        switch self {
        case .mcp: "MCP client"
        case .browser: "Browser extension"
        }
    }
}

/// How an outside client's grant is named (agent-actions slice 7). The app issues a client's grant under an idempotency
/// key derived from the client's public key and kind, and the core derives the grant ID from that key
/// (`agentgrants.GrantIDFor`, as operation IDs are derived), so the client knows its grant ID from its own key without
/// asking. A key is one grant: once it is revoked or ends, the client pairs again with a new key.
public enum AgentGrantIdentity {
    /// The UUID-shaped ID the core derives from `seed` (`router.OperationIDDerivedFrom`): SHA-256's first 16 bytes
    /// with version 5 and the RFC 4122 variant set.
    public static func derivedID(_ seed: String) -> String {
        var bytes = Array(SHA256.hash(data: Data(seed.utf8)).prefix(16))
        bytes[6] = bytes[6] & 0x0f | 0x50
        bytes[8] = bytes[8] & 0x3f | 0x80
        let hex = bytes.map { String(format: "%02x", $0) }.joined()
        let parts = [hex.prefix(8), hex.dropFirst(8).prefix(4), hex.dropFirst(12).prefix(4),
                     hex.dropFirst(16).prefix(4), hex.dropFirst(20)]
        return parts.joined(separator: "-")
    }

    /// The grant ID `IssueAgentGrant` answers for `idempotencyKey`.
    public static func grantID(idempotencyKey: String) -> String {
        derivedID("plainpost.agent-grant\u{0}" + idempotencyKey)
    }

    /// The idempotency key the app issues a `kind` client's grant under: one per agent key.
    public static func idempotencyKey(agentKey: String, kind: AgentClientKind = .mcp) -> String {
        derivedID(kind.idempotencyNamespace + "\u{0}" + agentKey)
    }

    /// The grant a `kind` client with `agentKey` holds once the person approves it.
    public static func grantID(agentKey: String, kind: AgentClientKind = .mcp) -> String {
        grantID(idempotencyKey: idempotencyKey(agentKey: agentKey, kind: kind))
    }

    /// The kind of client `grant` was issued to, read from its ID and key; nil for a grant this app didn't issue
    /// through a pairing code (none today).
    public static func kind(of grant: CoreAPIV1.AgentGrant) -> AgentClientKind? {
        AgentClientKind.allCases.first { grantID(agentKey: grant.agentKey, kind: $0) == grant.grantID }
    }

    /// The key's short fingerprint the CLI prints and Settings shows, for the person to compare: the first 10 bytes of
    /// SHA-256 of its 65 bytes, as five groups of four hex digits.
    public static func fingerprint(agentKey: String) -> String? {
        guard let raw = Base64URL.decode(agentKey), raw.count == 65 else { return nil }
        let hex = SHA256.hash(data: raw).prefix(10).map { String(format: "%02X", $0) }.joined()
        return stride(from: 0, to: hex.count, by: 4).map { offset -> String in
            let start = hex.index(hex.startIndex, offsetBy: offset)
            return String(hex[start..<hex.index(start, offsetBy: 4)])
        }.joined(separator: " ")
    }
}

/// What `plainpost mcp pair` prints (or the browser extension shows, for its native host) and Settings takes to approve
/// a client: its kind, name and public key, so the person carries the key from the terminal or the browser to the app
/// themselves (nothing is left pending on disk).
public struct AgentClientPairingCode: Sendable, Equatable {
    /// An MCP client's prefix (`AgentClientKind.mcp`).
    public static let prefix = AgentClientKind.mcp.pairingPrefix
    public static let maximumClientNameLength = 128

    /// `name` as one POSIX shell word, for a command printed with it (security review N2): always single-quoted, each
    /// `'` written `'\''`, so no name runs as anything but the `--client` argument it is.
    public static func shellQuoted(_ name: String) -> String {
        "'" + name.replacingOccurrences(of: "'", with: #"'\''"#) + "'"
    }

    public let kind: AgentClientKind
    public let clientName: String
    /// SEC1 uncompressed P-256 public key, unpadded base64url (core-api's `agentKey`).
    public let agentKey: String

    public init?(clientName: String, agentKey: String, kind: AgentClientKind = .mcp) {
        let name = clientName.trimmingCharacters(in: .whitespacesAndNewlines)
        guard Self.isValidClientName(name), let raw = Base64URL.decode(agentKey), raw.count == 65,
              Base64URL.encode(raw) == agentKey,
              (try? P256.Signing.PublicKey(x963Representation: raw)) != nil else { return nil }
        self.kind = kind
        self.clientName = name
        self.agentKey = agentKey
    }

    /// A client name: 1…128 characters, no control characters.
    public static func isValidClientName(_ name: String) -> Bool {
        !name.isEmpty && name.count <= maximumClientNameLength
            && !name.unicodeScalars.contains { CharacterSet.controlCharacters.contains($0) }
    }

    /// The kind's prefix (`plainpost-mcp-client:`, `plainpost-browser-client:`) and unpadded base64url of
    /// `{"agentKey":…,"clientName":…}`.
    public var text: String {
        let object = ["clientName": clientName, "agentKey": agentKey]
        let data = (try? JSONSerialization.data(withJSONObject: object, options: [.sortedKeys])) ?? Data()
        return kind.pairingPrefix + Base64URL.encode(data)
    }

    /// Parses a pasted code of either kind (surrounding whitespace ignored); nil for anything else.
    public init?(text: String) {
        let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
        guard let kind = AgentClientKind.allCases.first(where: { trimmed.hasPrefix($0.pairingPrefix) }),
              let data = Base64URL.decode(String(trimmed.dropFirst(kind.pairingPrefix.count))),
              let object = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
              object.count == 2,
              let name = object["clientName"] as? String, let key = object["agentKey"] as? String else { return nil }
        self.init(clientName: name, agentKey: key, kind: kind)
    }

    public var fingerprint: String { AgentGrantIdentity.fingerprint(agentKey: agentKey) ?? "" }
    public var grantID: String { AgentGrantIdentity.grantID(agentKey: agentKey, kind: kind) }
}

/// Unpadded base64url (RFC 4648 section 5), as the grant's keys and signatures are written.
public enum Base64URL {
    public static func encode(_ data: Data) -> String {
        data.base64EncodedString()
            .replacingOccurrences(of: "+", with: "-")
            .replacingOccurrences(of: "/", with: "_")
            .replacingOccurrences(of: "=", with: "")
    }

    public static func decode(_ text: String) -> Data? {
        guard !text.contains("="), !text.contains("+"), !text.contains("/") else { return nil }
        var base64 = text.replacingOccurrences(of: "-", with: "+").replacingOccurrences(of: "_", with: "/")
        while base64.count % 4 != 0 { base64 += "=" }
        guard let data = Data(base64Encoded: base64), encode(data) == text else { return nil }
        return data
    }
}

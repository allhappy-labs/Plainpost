import Foundation
import PlainpostProtocolTypes

public enum AccountWireCodec {
    public static let maxBodyBytes = 64 * 1024
    public static let maxEncryptedRecordBodyBytes = 90 * 1024
    public static let maxRecordInventoryBodyBytes = 2 * 1024 * 1024
    public static let maxTrustStatePageBodyBytes = 16 * 1024 * 1024
    public static let maxEncryptedRecordPageBodyBytes = 4 * 1024 * 1024
    private static let lowSHalfOrder = Data(hex: "7FFFFFFF800000007FFFFFFFFFFFFFFFDE737D56D38BCF4279DCE5617E3192A8")!
    private static let p256Order = Data(hex: "FFFFFFFF00000000FFFFFFFFFFFFFFFFBCE6FAADA7179E84F3B9CAC2FC632551")!

    public static func validateUniqueJSONKeys(_ data: Data) throws { guard data.count <= maxBodyBytes, String(data: data, encoding: .utf8) != nil else { throw AccountProtocolError.oversized }; try DuplicateJSONKeyScanner.validate(data) }
    public static func validateUniqueJSONKeys(_ data: Data, maximumBytes: Int, arrayLimits: [String: Int] = [:]) throws {
        guard maximumBytes > 0, data.count <= maximumBytes, String(data: data, encoding: .utf8) != nil else { throw AccountProtocolError.oversized }
        try DuplicateJSONKeyScanner.validate(data, arrayLimits: arrayLimits)
    }

    public static func decodeBase64URL(_ value: String, exactBytes: Int? = nil) throws -> Data {
        guard !value.isEmpty, !value.contains("="), value.utf8.allSatisfy({ ($0 >= 65 && $0 <= 90) || ($0 >= 97 && $0 <= 122) || ($0 >= 48 && $0 <= 57) || $0 == 45 || $0 == 95 }) else { throw AccountProtocolError.nonCanonicalValue }
        let padded = value.replacingOccurrences(of: "-", with: "+").replacingOccurrences(of: "_", with: "/") + String(repeating: "=", count: (4 - value.count % 4) % 4)
        guard let decoded = Data(base64Encoded: padded), encodeBase64URL(decoded) == value, exactBytes.map({ decoded.count == $0 }) ?? true else { throw AccountProtocolError.nonCanonicalValue }
        return decoded
    }

    public static func encodeBase64URL(_ value: Data) -> String { value.base64EncodedString().replacingOccurrences(of: "+", with: "-").replacingOccurrences(of: "/", with: "_").replacingOccurrences(of: "=", with: "") }

    public static func parseTimestamp(_ value: String) -> Date? {
        guard value.utf8.count == 20, value.utf8.enumerated().allSatisfy({ index, byte in
            [4, 7].contains(index) ? byte == 45 : [10].contains(index) ? byte == 84 : [13, 16].contains(index) ? byte == 58 : index == 19 ? byte == 90 : byte >= 48 && byte <= 57
        }) else { return nil }
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime]
        guard let result = formatter.date(from: value) else { return nil }
        return formatter.string(from: result) == value ? result : nil
    }

    public static func isKeyID(_ value: String) -> Bool { value.utf8.count >= AccountV1Schema.keyIDMinLength && value.utf8.count <= AccountV1Schema.keyIDMaxLength && value.utf8.allSatisfy { ($0 >= 65 && $0 <= 90) || ($0 >= 97 && $0 <= 122) || ($0 >= 48 && $0 <= 57) || $0 == 46 || $0 == 95 || $0 == 45 } }

    public static func validateLowSSignature(_ value: Data) throws {
        guard value.count == 64 else { throw AccountProtocolError.invalidSignature }
        let r = Data(value.prefix(32)), s = Data(value.suffix(32))
        guard !r.allSatisfy({ $0 == 0 }), !s.allSatisfy({ $0 == 0 }), r.lexicographicallyPrecedes(p256Order), s.lexicographicallyPrecedes(p256Order), s.lexicographicallyPrecedes(lowSHalfOrder) || s == lowSHalfOrder else { throw AccountProtocolError.invalidSignature }
    }

    public static func normalizedLowSSignature(_ value: Data) throws -> Data {
        guard value.count == 64 else { throw AccountProtocolError.invalidSignature }
        let s = Data(value.suffix(32))
        guard s.lexicographicallyPrecedes(p256Order) else { throw AccountProtocolError.invalidSignature }
        var result = value
        if lowSHalfOrder.lexicographicallyPrecedes(s) {
            var normalized = Array(p256Order)
            let source = Array(s)
            var borrow = 0
            for index in stride(from: 31, through: 0, by: -1) {
                let difference = Int(normalized[index]) - Int(source[index]) - borrow
                normalized[index] = UInt8(difference < 0 ? difference + 256 : difference)
                borrow = difference < 0 ? 1 : 0
            }
            result = Data(value.prefix(32)) + Data(normalized)
        }
        try validateLowSSignature(result)
        return result
    }

    public static func decodeManifest(_ data: Data) throws -> AccountBootstrapManifest {
        try decodeManifest(try object(data, fields: manifestFields, optional: ["previousManifestDigest"]))
    }
    private static func decodeManifest(_ root: [String: Any]) throws -> AccountBootstrapManifest {
        guard try string(root, "kind") == "central.bootstrap-key-manifest.v1" else { throw AccountProtocolError.malformedWire }
        let keys = try array(root, "keys").map { item -> AccountBootstrapKey in
            let key = try object(item, fields: ["keyID", "purpose", "publicKey", "notBefore", "expiresAt", "status"])
            return try AccountBootstrapKey(keyID: try string(key, "keyID"), purpose: try accountKeyPurpose(try string(key, "purpose")), publicKey: try decodeBase64URL(try string(key, "publicKey"), exactBytes: 65), notBefore: try string(key, "notBefore"), expiresAt: try string(key, "expiresAt"), status: try accountKeyStatus(try string(key, "status")))
        }
        let previous: Data? = root["previousManifestDigest"] is NSNull || root["previousManifestDigest"] == nil ? nil : try decodeBase64URL(try string(root, "previousManifestDigest"), exactBytes: 32)
        let signature = try decodeBase64URL(try string(root, "rootSignature"), exactBytes: 64)
        try validateLowSSignature(signature)
        return try AccountBootstrapManifest(rootKeyID: try string(root, "rootKeyID"), manifestVersion: try PositiveUInt64(wire: try string(root, "manifestVersion")), notBefore: try string(root, "notBefore"), expiresAt: try string(root, "expiresAt"), previousManifestDigest: previous, keys: keys, rootSignature: signature)
    }

    /// The root authority tool writes this resource for Central to serve.
    public static func decodeManifestResponse(_ data: Data) throws -> AccountBootstrapManifestResponse {
        let root = try object(data, fields: ["kind", "current", "overlap"])
        guard try string(root, "kind") == "central.bootstrap-key-manifest-response.v1" else { throw AccountProtocolError.malformedWire }
        let current = try decodeManifest(try object(root, "current", fields: manifestFields, optional: ["previousManifestDigest"]))
        let overlap = try array(root, "overlap")
        guard overlap.count <= AccountV1Schema.centralBootstrapKeyManifestResponseV1OverlapMaxItems else { throw AccountProtocolError.oversized }
        return try AccountBootstrapManifestResponse(current: current, overlap: try overlap.map { try decodeManifest(try object($0, fields: manifestFields, optional: ["previousManifestDigest"])) })
    }
    public static func encodeManifestResponse(_ value: AccountBootstrapManifestResponse) throws -> Data {
        for manifest in value.all { try validateLowSSignature(manifest.rootSignature) }
        return try JSONSerialization.data(
            withJSONObject: [
                "kind": "central.bootstrap-key-manifest-response.v1",
                "current": encodeManifestObject(value.current),
                "overlap": value.overlap.map(encodeManifestObject),
            ],
            options: [.sortedKeys, .withoutEscapingSlashes]
        )
    }
    public static func encodeManifest(_ value: AccountBootstrapManifest) throws -> Data {
        try JSONSerialization.data(withJSONObject: encodeManifestObject(value), options: [.sortedKeys, .withoutEscapingSlashes])
    }

    private static func tokenExpiry(_ token: String) -> Date? { let parts = token.split(separator: "."); guard parts.count == 3, let payload = try? decodeBase64URL(String(parts[1])), let root = try? JSONSerialization.jsonObject(with: payload) as? [String: Any], let value = root["exp"] as? NSNumber else { return nil }; return Date(timeIntervalSince1970: value.doubleValue / 1_000_000_000) }

    private static let challengeFields = ["kind", "challengeID", "challengeNonce", "exchangeRequestDigest", "accountID", "deviceID", "mode", "platform", "publicBundle", "createdAt", "expiresAt", "serverKeyID", "serverSignature"]
    private static let manifestFields = ["kind", "rootKeyID", "manifestVersion", "notBefore", "expiresAt", "keys", "rootSignature"]
    private static let recoveryAuthorizationFields = ["kind", "authorizationID", "accountID", "epoch", "deviceID", "platform", "publicBundle", "priorCommitDigest", "exchangeRequestDigest", "issuedAt", "expiresAt", "serverKeyID", "serverSignature"]
    private static let trustOfferFields = ["accountID", "existingDeviceID", "pendingDeviceID", "existingPublicBundle", "pendingPublicBundle", "existingNonce", "createdAtUnixMilliseconds", "expiresAtUnixMilliseconds"]

    private static let nodeOperationBindingFields = ["accountID", "trustEpoch", "claimID", "nodeDeviceID", "centralAudience", "action", "replacedNodeID", "replacementRevocationDigest", "admissionEvidenceDigest", "issuanceDigest"]
    private static let nodeOperationBindingV2Fields = nodeOperationBindingFields + ["cleanupCapabilityDigest"]

    private static func accountKeyPurpose(_ value: String) throws -> AccountKeyPurpose { guard let result = AccountKeyPurpose(rawValue: value) else { throw AccountProtocolError.malformedWire }; return result }
    private static func accountKeyStatus(_ value: String) throws -> AccountKeyStatus { guard let result = AccountKeyStatus(rawValue: value) else { throw AccountProtocolError.malformedWire }; return result }
    private static func object(
        _ data: Data,
        fields: [String],
        optional: [String] = [],
        maximumBytes: Int = maxBodyBytes,
        scannerArrayLimits: [String: Int] = [:]
    ) throws -> [String: Any] {
        guard data.count <= maximumBytes, String(data: data, encoding: .utf8) != nil else { throw AccountProtocolError.oversized }
        try DuplicateJSONKeyScanner.validate(data, arrayLimits: scannerArrayLimits)
        guard let object = try JSONSerialization.jsonObject(with: data, options: []) as? [String: Any] else { throw AccountProtocolError.malformedWire }
        return try closed(object, fields: fields, optional: optional)
    }
    private static func object(_ root: [String: Any], _ key: String, fields: [String], optional: [String] = []) throws -> [String: Any] { guard let raw = root[key] as? [String: Any] else { throw AccountProtocolError.malformedWire }; return try closed(raw, fields: fields, optional: optional) }
    private static func object(_ value: Any, fields: [String] = [], optional: [String] = []) throws -> [String: Any] { guard let root = value as? [String: Any] else { throw AccountProtocolError.malformedWire }; return fields.isEmpty ? root : try closed(root, fields: fields, optional: optional) }
    private static func closed(_ root: [String: Any], fields: [String], optional: [String]) throws -> [String: Any] { let expected = Set(fields + optional); guard root.keys.allSatisfy(expected.contains), root.keys.count == Set(root.keys).count, fields.allSatisfy({ root[$0] != nil }) else { throw AccountProtocolError.malformedWire }; return root }
    private static func string(_ root: [String: Any], _ key: String, maximumBytes: Int = 16_384) throws -> String { guard let value = root[key] as? String, value.lengthOfBytes(using: .utf8) <= maximumBytes else { throw AccountProtocolError.malformedWire }; return value }
    private static func array(_ root: [String: Any], _ key: String, maximumCount: Int = 32) throws -> [Any] { guard let value = root[key] as? [Any], value.count <= maximumCount else { throw AccountProtocolError.malformedWire }; return value }
    private static func boolean(_ root: [String: Any], _ key: String) throws -> Bool { guard let value = root[key] as? Bool else { throw AccountProtocolError.malformedWire }; return value }
    private static func encodeManifestObject(_ value: AccountBootstrapManifest) -> [String: Any] { ["kind": "central.bootstrap-key-manifest.v1", "rootKeyID": value.rootKeyID, "manifestVersion": value.manifestVersion.wireValue, "notBefore": value.notBefore, "expiresAt": value.expiresAt, "previousManifestDigest": value.previousManifestDigest.map(encodeBase64URL) ?? NSNull(), "keys": value.keys.map { key in ["keyID": key.keyID, "purpose": key.purpose.rawValue, "publicKey": encodeBase64URL(key.publicKey), "notBefore": key.notBefore, "expiresAt": key.expiresAt, "status": key.status.rawValue] }, "rootSignature": encodeBase64URL(value.rootSignature)] }
}

private enum DuplicateJSONKeyScanner {
    static func validate(_ data: Data, arrayLimits: [String: Int] = [:]) throws {
        var parser = Parser(bytes: Array(data), arrayLimits: arrayLimits)
        try parser.value(depth: 0, path: [])
        try parser.space()
        guard parser.position == parser.bytes.count else { throw AccountProtocolError.malformedWire }
    }
    private struct Parser {
        let bytes: [UInt8]
        let arrayLimits: [String: Int]
        var position = 0
        mutating func space() throws { while position < bytes.count && [9, 10, 13, 32].contains(bytes[position]) { position += 1 } }
        mutating func value(depth: Int, path: [String]) throws { guard depth < 32 else { throw AccountProtocolError.oversized }; try space(); guard position < bytes.count else { throw AccountProtocolError.malformedWire }; switch bytes[position] { case 123: try object(depth: depth + 1, path: path); case 91: try array(depth: depth + 1, path: path); case 34: _ = try string(); case 116: try literal("true"); case 102: try literal("false"); case 110: try literal("null"); case 45, 48...57: try number(); default: throw AccountProtocolError.malformedWire } }
        mutating func object(depth: Int, path: [String]) throws { position += 1; try space(); var keys = Set<String>(); if position < bytes.count && bytes[position] == 125 { position += 1; return }; while true { try space(); let key = try string(); guard keys.insert(key).inserted else { throw AccountProtocolError.malformedWire }; try space(); guard consume(58) else { throw AccountProtocolError.malformedWire }; try value(depth: depth, path: path + [key]); try space(); if consume(125) { return }; guard consume(44) else { throw AccountProtocolError.malformedWire } } }
        mutating func array(depth: Int, path: [String]) throws { position += 1; try space(); if position < bytes.count && bytes[position] == 93 { position += 1; return }; let limit = arrayLimits[path.joined(separator: ".")] ?? 64; var count = 0; while true { count += 1; guard count <= limit else { throw AccountProtocolError.oversized }; try value(depth: depth, path: path + ["[]"]); try space(); if consume(93) { return }; guard consume(44) else { throw AccountProtocolError.malformedWire } } }
        mutating func string() throws -> String { guard consume(34) else { throw AccountProtocolError.malformedWire }; let start = position - 1; var escaped = false; while position < bytes.count { let byte = bytes[position]; position += 1; if escaped { guard [34, 92, 47, 98, 102, 110, 114, 116, 117].contains(byte) else { throw AccountProtocolError.malformedWire }; if byte == 117 { guard position + 4 <= bytes.count, bytes[position..<position + 4].allSatisfy({ (48...57).contains($0) || (65...70).contains($0) || (97...102).contains($0) }) else { throw AccountProtocolError.malformedWire }; position += 4 }; escaped = false; continue }; if byte == 92 { escaped = true; continue }; if byte == 34 { let raw = Data(bytes[start..<position]); guard let string = try JSONSerialization.jsonObject(with: raw, options: [.fragmentsAllowed]) as? String else { throw AccountProtocolError.malformedWire }; return string }; guard byte >= 32 else { throw AccountProtocolError.malformedWire } }; throw AccountProtocolError.malformedWire }
        mutating func literal(_ value: String) throws { let value = Array(value.utf8); guard position + value.count <= bytes.count, Array(bytes[position..<position + value.count]) == value else { throw AccountProtocolError.malformedWire }; position += value.count }
        mutating func number() throws { if consume(45) {} ; guard position < bytes.count else { throw AccountProtocolError.malformedWire }; if bytes[position] == 48 { position += 1 } else { guard (49...57).contains(bytes[position]) else { throw AccountProtocolError.malformedWire }; while position < bytes.count && (48...57).contains(bytes[position]) { position += 1 } }; if consume(46) { guard position < bytes.count && (48...57).contains(bytes[position]) else { throw AccountProtocolError.malformedWire }; while position < bytes.count && (48...57).contains(bytes[position]) { position += 1 } }; if position < bytes.count && [69, 101].contains(bytes[position]) { position += 1; _ = consume(43) || consume(45); guard position < bytes.count && (48...57).contains(bytes[position]) else { throw AccountProtocolError.malformedWire }; while position < bytes.count && (48...57).contains(bytes[position]) { position += 1 } } }
        mutating func consume(_ value: UInt8) -> Bool { guard position < bytes.count && bytes[position] == value else { return false }; position += 1; return true }
    }
}

private extension Data {
    init?(hex: String) { guard hex.count.isMultiple(of: 2) else { return nil }; var result = Data(); var index = hex.startIndex; while index < hex.endIndex { let next = hex.index(index, offsetBy: 2); guard let value = UInt8(hex[index..<next], radix: 16) else { return nil }; result.append(value); index = next }; self = result }
}

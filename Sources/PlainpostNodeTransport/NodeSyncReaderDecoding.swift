import Foundation

/// Forward-compatible reading of the Node's read-only answers.
///
/// The node-sync-v1 codecs are strict: a decoder re-encodes what it read and requires the
/// exact bytes back, so an unknown member is rejected. That is right for the families whose
/// bytes are signed or replayed (a signed operation, a mutation request, a notification
/// recipient request) and for the mail content and cursor pages the mirror stores. It is
/// wrong for the few answers a newer Sync Node grows on purpose: a status, a capability
/// list, a problem, a mutation receipt, the account list, the search settings, the device
/// activity. Rejecting those turns a Node update into an app that can't read its Node at all.
///
/// A relaxed family is read here instead. Its bytes must still be canonical JSON (sorted
/// keys, no duplicates, no extra whitespace), every member this reader knows must be present
/// and well formed exactly as the strict codec requires, and only members whose names it
/// doesn't know are set aside. (A new member that reuses a name the family already uses
/// elsewhere is not set aside, so it is still rejected.) Each relaxed family maps its open string values (a problem category, an account
/// or mutation state) to an explicit unknown value rather than failing.
///
/// Relaxed: `node-sync.problem.v1`, `node-sync.status-result.v1`,
/// `node-sync.mutation-result.v1`, `node-sync.capabilities.v1`,
/// `node-sync.mail-capabilities.v1`, `node-sync.google-provider-capabilities.v1`,
/// `node-sync.mail-accounts-result.v1`, `node-sync.provider-import-result.v1`,
/// `node-sync.search-settings.v1` and `node-sync.device-activity.v1`.
/// Everything else stays strict (see `Protocol/node-sync-v1/errors.md`).
enum NodeSyncReaderDecoding {
    /// Decodes `data` as `Value`, setting aside members `Value` doesn't know.
    /// - Parameters:
    ///   - knownNames: every member name the family's wire types use, at any depth.
    ///   - validText: the family's string rule, applied to every string and key.
    static func decode<Value: Codable>(
        _ data: Data,
        knownNames: Set<String>,
        validText: (String) -> Bool,
        canonical: (Value) throws -> Data
    ) throws -> Value {
        guard data.count <= NodeSyncLimits.maximumCanonicalFamilyBytes,
              String(data: data, encoding: .utf8) != nil,
              let object = try? JSONSerialization.jsonObject(with: data),
              let original = JSONValue(object, validText: validText),
              let value = try? JSONDecoder().decode(Value.self, from: data) else {
            throw NodeSyncError.invalidValue
        }
        // Nothing new: exactly the strict codec's bytes.
        if try canonical(value) == data { return value }
        // Something this reader doesn't know. The bytes must still be canonical, and with the
        // unknown members set aside they must be exactly what this reader would write.
        let written = try canonical(value)
        guard try canonicalBytes(original) == data,
              let known = (try? JSONSerialization.jsonObject(with: written)).flatMap({ JSONValue($0, validText: { _ in true }) }),
              original.settingAside(unknownTo: knownNames) == known else {
            throw NodeSyncError.invalidValue
        }
        return value
    }

    /// `data` with the items of its `array` member whose `kind` is not in `knownKinds` left out, or
    /// nil when there is nothing to leave out or `data` cannot be read that way: it must be canonical
    /// JSON, and every item an object that names a kind (a lower-case name).
    ///
    /// A delta page is read strictly, except for this (issue #22, `errors.md` "Unknown change
    /// kinds"): a newer Node may send a change kind this app does not know, beside what the app needs
    /// and never in place of it. The page's cursor is the Node's, so the app moves past a change it
    /// cannot apply instead of failing on the same page for ever.
    static func leavingOutUnknownKinds(_ data: Data, in array: String, knownKinds: Set<String>, validText: (String) -> Bool) -> Data? {
        guard data.count <= NodeSyncLimits.maximumCanonicalFamilyBytes,
              let object = try? JSONSerialization.jsonObject(with: data),
              let original = JSONValue(object, validText: validText),
              (try? canonicalBytes(original)) == data,
              case var .object(members) = original, case let .array(items)? = members[array] else { return nil }
        var kept: [JSONValue] = []
        for item in items {
            guard case let .object(change) = item, case let .string(kind)? = change["kind"], validKind(kind) else { return nil }
            if knownKinds.contains(kind) { kept.append(item) }
        }
        guard kept.count < items.count else { return nil }
        members[array] = .array(kept)
        return try? canonicalBytes(.object(members))
    }

    /// A kind is a lower-case name: a letter, then up to 63 letters, digits and underscores.
    private static func validKind(_ kind: String) -> Bool {
        let scalars = kind.unicodeScalars
        guard (1...64).contains(scalars.count), let first = scalars.first, ("a"..."z").contains(first) else { return false }
        return scalars.allSatisfy { ("a"..."z").contains($0) || ("0"..."9").contains($0) || $0 == "_" }
    }

    /// The canonical form of a parsed value, written by the same encoder the codecs use.
    private static func canonicalBytes(_ value: JSONValue) throws -> Data {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys, .withoutEscapingSlashes]
        let text = String(decoding: try encoder.encode(value), as: UTF8.self)
            .replacingOccurrences(of: "\u{2028}", with: "\\u2028")
            .replacingOccurrences(of: "\u{2029}", with: "\\u2029")
        return Data(text.utf8)
    }
}

/// A parsed JSON value, so a Node answer can be compared member by member.
enum JSONValue: Equatable, Encodable {
    case null
    case bool(Bool)
    case integer(Int64)
    case number(Double)
    case string(String)
    case array([JSONValue])
    case object([String: JSONValue])

    init?(_ value: Any, validText: (String) -> Bool) {
        switch value {
        case is NSNull:
            self = .null
        case let text as String:
            guard validText(text) else { return nil }
            self = .string(text)
        case let number as NSNumber:
            if CFGetTypeID(number) == CFBooleanGetTypeID() {
                self = .bool(number.boolValue)
            } else if CFNumberIsFloatType(number) {
                self = .number(number.doubleValue)
            } else {
                self = .integer(number.int64Value)
            }
        case let values as [Any]:
            var items: [JSONValue] = []
            for item in values {
                guard let parsed = JSONValue(item, validText: validText) else { return nil }
                items.append(parsed)
            }
            self = .array(items)
        case let values as [String: Any]:
            var members: [String: JSONValue] = [:]
            for (key, item) in values {
                guard validText(key), let parsed = JSONValue(item, validText: validText) else { return nil }
                members[key] = parsed
            }
            self = .object(members)
        default:
            return nil
        }
    }

    /// This value with every object member whose name isn't in `names` set aside, recursively.
    func settingAside(unknownTo names: Set<String>) -> JSONValue {
        switch self {
        case let .object(members):
            var kept: [String: JSONValue] = [:]
            for (key, value) in members where names.contains(key) {
                kept[key] = value.settingAside(unknownTo: names)
            }
            return .object(kept)
        case let .array(items):
            return .array(items.map { $0.settingAside(unknownTo: names) })
        default:
            return self
        }
    }

    func encode(to encoder: Encoder) throws {
        var container = encoder.singleValueContainer()
        switch self {
        case .null: try container.encodeNil()
        case let .bool(value): try container.encode(value)
        case let .integer(value): try container.encode(value)
        case let .number(value): try container.encode(value)
        case let .string(value): try container.encode(value)
        case let .array(values): try container.encode(values)
        case let .object(values): try container.encode(values)
        }
    }
}

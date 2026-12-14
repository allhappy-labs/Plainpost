import Foundation

// Wire objects of an account whose trust a Sync Node orders (the Node is the
// account). The Go Node is the source of truth for every byte here:
// `protocol/trust/node_v2.go` and
// `internal/node/accounttrust`. Go writes these objects with encoding/json,
// so field order is the struct's declaration order (alphabetical for every
// object here) and strings use Go's escaping,
// which also escapes `<`, `>`, `&`, U+2028 and U+2029. Decoders rebuild the
// exact bytes and compare, as the Go decoders do.

/// Go-compatible JSON writing for the Node-account wires.
public enum NodeAccountJSON {
    /// One JSON string exactly as Go's encoding/json writes it.
    public static func string(_ value: String) -> String {
        var result = "\""
        for scalar in value.unicodeScalars {
            switch scalar {
            case "\"": result += "\\\""
            case "\\": result += "\\\\"
            case "\n": result += "\\n"
            case "\r": result += "\\r"
            case "\t": result += "\\t"
            case "\u{08}": result += "\\b"
            case "\u{0C}": result += "\\f"
            case "<": result += "\\u003c"
            case ">": result += "\\u003e"
            case "&": result += "\\u0026"
            case "\u{2028}": result += "\\u2028"
            case "\u{2029}": result += "\\u2029"
            default:
                if scalar.value < 0x20 {
                    result += String(format: "\\u%04x", scalar.value)
                } else {
                    result.unicodeScalars.append(scalar)
                }
            }
        }
        return result + "\""
    }

    /// An object with members in exactly the given order. Values are already
    /// encoded JSON.
    public static func object(_ members: [(String, String)]) -> String {
        "{" + members.map { string($0.0) + ":" + $0.1 }.joined(separator: ",") + "}"
    }

    public static func data(_ members: [(String, String)]) -> Data { Data(object(members).utf8) }

    public static func bool(_ value: Bool) -> String { value ? "true" : "false" }

    public static func base64URL(_ value: Data) -> String { string(AccountWireCodec.encodeBase64URL(value)) }

    public static func raw(_ value: Data) -> String { String(decoding: value, as: UTF8.self) }
}

/// Splits one JSON object into the exact bytes of each member value, so a
/// signed or hashed member can be kept byte for byte. Duplicate keys,
/// trailing data and malformed JSON are refused.
///
/// Two keys are the same key when their Unicode scalars are the same after
/// unescaping (equal UTF-8 bytes), as Go compares them; never by canonical
/// equivalence, which Swift's `String ==` uses (`"é"` and `"e\u{301}"` are two
/// keys). Strings are unescaped here, not by Foundation, so every grammar rule
/// below is this scanner's own and matches `protocol/trust/v2_codec.go`.
public enum NodeAccountRawJSON {
    /// One JSON object's members in document order, looked up by exact key.
    public struct Object: Sendable {
        public let members: [(key: String, value: Data)]
        private let index: [[UInt8]: Int]

        init(_ members: [(key: String, value: Data)], index: [[UInt8]: Int]) {
            self.members = members
            self.index = index
        }

        /// The value of the member whose key has exactly `key`'s scalars.
        public subscript(key: String) -> Data? { index[Array(key.utf8)].map { members[$0].value } }

        public var count: Int { members.count }

        /// True when the keys are exactly `fields` (no other, none missing).
        public func hasExactly(_ fields: [String]) -> Bool {
            members.count == fields.count && Set(fields.map { Array($0.utf8) }).count == fields.count && fields.allSatisfy { index[Array($0.utf8)] != nil }
        }

        /// The members keyed by `String`. Swift's dictionary treats canonically
        /// equivalent keys as one, so an object holding two such keys (distinct
        /// keys to Go) has no dictionary view and is refused here.
        public func dictionary() throws -> [String: Data] {
            var result: [String: Data] = [:]
            for member in members {
                guard result.updateValue(member.value, forKey: member.key) == nil else { throw AccountProtocolError.malformedWire }
            }
            return result
        }
    }

    /// The object's members, keys compared exactly.
    public static func object(_ data: Data, maximumBytes: Int = 16 * 1024 * 1024) throws -> Object {
        guard !data.isEmpty, data.count <= maximumBytes, String(data: data, encoding: .utf8) != nil else { throw AccountProtocolError.malformedWire }
        var scanner = Scanner(bytes: Array(data))
        scanner.space()
        guard scanner.consume(0x7b) else { throw AccountProtocolError.malformedWire }
        var members: [(key: String, value: Data)] = []
        var index: [[UInt8]: Int] = [:]
        scanner.space()
        if !scanner.consume(0x7d) {
            while true {
                scanner.space()
                let key = try scanner.stringBytes()
                scanner.space()
                guard scanner.consume(0x3a) else { throw AccountProtocolError.malformedWire }
                scanner.space()
                let start = scanner.position
                try scanner.value(depth: 1)
                guard index[key] == nil else { throw AccountProtocolError.malformedWire }
                index[key] = members.count
                members.append((String(decoding: key, as: UTF8.self), Data(scanner.bytes[start ..< scanner.position])))
                scanner.space()
                if scanner.consume(0x7d) { break }
                guard scanner.consume(0x2c) else { throw AccountProtocolError.malformedWire }
            }
        }
        scanner.space()
        guard scanner.atEnd else { throw AccountProtocolError.malformedWire }
        return Object(members, index: index)
    }

    /// The object's members keyed by `String` (see `Object.dictionary()`).
    public static func members(_ data: Data, maximumBytes: Int = 16 * 1024 * 1024) throws -> [String: Data] {
        try object(data, maximumBytes: maximumBytes).dictionary()
    }

    /// The members of an object that must have exactly `fields`.
    public static func exact(_ data: Data, _ fields: [String], maximumBytes: Int = 16 * 1024 * 1024) throws -> [String: Data] {
        let values = try object(data, maximumBytes: maximumBytes)
        guard values.hasExactly(fields) else { throw AccountProtocolError.malformedWire }
        return try values.dictionary()
    }

    /// The elements of a JSON array, each as its exact bytes.
    public static func elements(_ data: Data, maximumCount: Int) throws -> [Data] {
        var scanner = Scanner(bytes: Array(data))
        scanner.space()
        guard scanner.consume(0x5b) else { throw AccountProtocolError.malformedWire }
        var result: [Data] = []
        scanner.space()
        if !scanner.consume(0x5d) {
            while true {
                scanner.space()
                let start = scanner.position
                try scanner.value(depth: 1)
                result.append(Data(scanner.bytes[start ..< scanner.position]))
                guard result.count <= maximumCount else { throw AccountProtocolError.oversized }
                scanner.space()
                if scanner.consume(0x5d) { break }
                guard scanner.consume(0x2c) else { throw AccountProtocolError.malformedWire }
            }
        }
        scanner.space()
        guard scanner.atEnd else { throw AccountProtocolError.malformedWire }
        return result
    }

    /// One JSON string value, unescaped by the scanner's own rules.
    public static func string(_ data: Data) throws -> String {
        guard String(data: data, encoding: .utf8) != nil else { throw AccountProtocolError.malformedWire }
        var scanner = Scanner(bytes: Array(data))
        scanner.space()
        let value = try scanner.stringBytes()
        scanner.space()
        guard scanner.atEnd else { throw AccountProtocolError.malformedWire }
        return String(decoding: value, as: UTF8.self)
    }

    public static func bool(_ data: Data) throws -> Bool {
        switch data {
        case Data("true".utf8): return true
        case Data("false".utf8): return false
        default: throw AccountProtocolError.malformedWire
        }
    }

    private struct Scanner {
        let bytes: [UInt8]
        var position = 0

        var atEnd: Bool { position == bytes.count }

        mutating func space() { while position < bytes.count, [9, 10, 13, 32].contains(bytes[position]) { position += 1 } }

        mutating func consume(_ byte: UInt8) -> Bool {
            guard position < bytes.count, bytes[position] == byte else { return false }
            position += 1
            return true
        }

        mutating func value(depth: Int) throws {
            guard depth < 64, position < bytes.count else { throw AccountProtocolError.malformedWire }
            switch bytes[position] {
            case 0x7b:
                position += 1
                // Keys compared by their exact UTF-8 bytes, not by String equality.
                var keys = Set<[UInt8]>()
                space()
                if consume(0x7d) { return }
                while true {
                    space()
                    guard keys.insert(try stringBytes()).inserted else { throw AccountProtocolError.malformedWire }
                    space()
                    guard consume(0x3a) else { throw AccountProtocolError.malformedWire }
                    space()
                    try value(depth: depth + 1)
                    space()
                    if consume(0x7d) { return }
                    guard consume(0x2c) else { throw AccountProtocolError.malformedWire }
                }
            case 0x5b:
                position += 1
                space()
                if consume(0x5d) { return }
                while true {
                    space()
                    try value(depth: depth + 1)
                    space()
                    if consume(0x5d) { return }
                    guard consume(0x2c) else { throw AccountProtocolError.malformedWire }
                }
            case 0x22:
                _ = try stringBytes()
            case 0x74: try literal("true")
            case 0x66: try literal("false")
            case 0x6e: try literal("null")
            case 0x2d, 0x30 ... 0x39: try number()
            default: throw AccountProtocolError.malformedWire
            }
        }

        /// Reads one string and returns its unescaped UTF-8 bytes. Refused: a raw
        /// control character, an escape other than RFC 8259's, and a `\u` escape of
        /// half a surrogate pair (a low one alone, or a high one not followed by a
        /// low one).
        mutating func stringBytes() throws -> [UInt8] {
            guard consume(0x22) else { throw AccountProtocolError.malformedWire }
            var result: [UInt8] = []
            while position < bytes.count {
                let byte = bytes[position]
                position += 1
                switch byte {
                case 0x22:
                    return result
                case 0x5c:
                    guard position < bytes.count else { throw AccountProtocolError.malformedWire }
                    let escape = bytes[position]
                    position += 1
                    switch escape {
                    case 0x22, 0x5c, 0x2f: result.append(escape)
                    case 0x62: result.append(0x08)
                    case 0x66: result.append(0x0c)
                    case 0x6e: result.append(0x0a)
                    case 0x72: result.append(0x0d)
                    case 0x74: result.append(0x09)
                    case 0x75:
                        var unit = try hex4()
                        if (0xdc00 ... 0xdfff).contains(unit) { throw AccountProtocolError.malformedWire }
                        if (0xd800 ... 0xdbff).contains(unit) {
                            guard consume(0x5c), consume(0x75) else { throw AccountProtocolError.malformedWire }
                            let low = try hex4()
                            guard (0xdc00 ... 0xdfff).contains(low) else { throw AccountProtocolError.malformedWire }
                            unit = 0x10000 + ((unit - 0xd800) << 10) + (low - 0xdc00)
                        }
                        guard let scalar = Unicode.Scalar(unit) else { throw AccountProtocolError.malformedWire }
                        UTF8.encode(scalar) { result.append($0) }
                    default:
                        throw AccountProtocolError.malformedWire
                    }
                default:
                    guard byte >= 0x20 else { throw AccountProtocolError.malformedWire }
                    result.append(byte)
                }
            }
            throw AccountProtocolError.malformedWire
        }

        mutating func hex4() throws -> UInt32 {
            guard position + 4 <= bytes.count else { throw AccountProtocolError.malformedWire }
            var value: UInt32 = 0
            for byte in bytes[position ..< position + 4] {
                let digit: UInt8
                switch byte {
                case 0x30 ... 0x39: digit = byte - 0x30
                case 0x41 ... 0x46: digit = byte - 0x41 + 10
                case 0x61 ... 0x66: digit = byte - 0x61 + 10
                default: throw AccountProtocolError.malformedWire
                }
                value = value << 4 | UInt32(digit)
            }
            position += 4
            return value
        }

        mutating func literal(_ text: String) throws {
            let value = Array(text.utf8)
            guard position + value.count <= bytes.count, Array(bytes[position ..< position + value.count]) == value else { throw AccountProtocolError.malformedWire }
            position += value.count
        }

        mutating func number() throws {
            _ = consume(0x2d)
            guard position < bytes.count else { throw AccountProtocolError.malformedWire }
            if bytes[position] == 0x30 { position += 1 } else {
                guard (0x31 ... 0x39).contains(bytes[position]) else { throw AccountProtocolError.malformedWire }
                while position < bytes.count, (0x30 ... 0x39).contains(bytes[position]) { position += 1 }
            }
            if consume(0x2e) {
                guard position < bytes.count, (0x30 ... 0x39).contains(bytes[position]) else { throw AccountProtocolError.malformedWire }
                while position < bytes.count, (0x30 ... 0x39).contains(bytes[position]) { position += 1 }
            }
            if position < bytes.count, bytes[position] == 0x65 || bytes[position] == 0x45 {
                position += 1
                _ = consume(0x2b) || consume(0x2d)
                guard position < bytes.count, (0x30 ... 0x39).contains(bytes[position]) else { throw AccountProtocolError.malformedWire }
                while position < bytes.count, (0x30 ... 0x39).contains(bytes[position]) { position += 1 }
            }
        }
    }
}

/// Whole-second UTC timestamps as Go's `time.RFC3339` writes them.
public enum NodeAccountTime {
    public static func string(_ date: Date) -> String {
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime]
        formatter.timeZone = TimeZone(secondsFromGMT: 0)
        return formatter.string(from: Date(timeIntervalSince1970: date.timeIntervalSince1970.rounded(.down)))
    }

    public static func parse(_ text: String) throws -> Date {
        guard let date = AccountWireCodec.parseTimestamp(text) else { throw AccountProtocolError.invalidTimestamp }
        return date
    }

    public static func truncated(_ date: Date) -> Date { Date(timeIntervalSince1970: date.timeIntervalSince1970.rounded(.down)) }
}

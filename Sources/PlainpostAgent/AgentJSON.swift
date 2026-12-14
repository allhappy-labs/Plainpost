import Foundation

/// A JSON value the agent passes between models and tools, printed compactly with sorted keys.
public enum AgentJSON: Sendable, Equatable, Codable, ExpressibleByStringLiteral, ExpressibleByIntegerLiteral,
    ExpressibleByBooleanLiteral, ExpressibleByArrayLiteral, ExpressibleByDictionaryLiteral, ExpressibleByFloatLiteral {
    case string(String)
    case number(Double)
    case bool(Bool)
    case null
    case array([AgentJSON])
    case object([String: AgentJSON])

    public init(stringLiteral value: String) { self = .string(value) }
    public init(integerLiteral value: Int) { self = .number(Double(value)) }
    public init(floatLiteral value: Double) { self = .number(value) }
    public init(booleanLiteral value: Bool) { self = .bool(value) }
    public init(arrayLiteral elements: AgentJSON...) { self = .array(elements) }
    public init(dictionaryLiteral elements: (String, AgentJSON)...) {
        self = .object(Dictionary(elements, uniquingKeysWith: { $1 }))
    }
    public init(_ value: String?) { self = value.map(AgentJSON.string) ?? .null }

    public static func parse(_ text: String) throws -> AgentJSON {
        try JSONDecoder().decode(AgentJSON.self, from: Data(text.utf8))
    }

    public init(from decoder: Decoder) throws {
        let container = try decoder.singleValueContainer()
        if container.decodeNil() { self = .null }
        else if let value = try? container.decode(Bool.self) { self = .bool(value) }
        else if let value = try? container.decode(Double.self) { self = .number(value) }
        else if let value = try? container.decode(String.self) { self = .string(value) }
        else if let value = try? container.decode([AgentJSON].self) { self = .array(value) }
        else { self = .object(try container.decode([String: AgentJSON].self)) }
    }

    public func encode(to encoder: Encoder) throws {
        var container = encoder.singleValueContainer()
        switch self {
        case let .string(value): try container.encode(value)
        case let .number(value):
            if value.rounded() == value, abs(value) < 1e15 { try container.encode(Int64(value)) } else { try container.encode(value) }
        case let .bool(value): try container.encode(value)
        case .null: try container.encodeNil()
        case let .array(value): try container.encode(value)
        case let .object(value): try container.encode(value)
        }
    }

    public var compactString: String {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys, .withoutEscapingSlashes]
        return (try? encoder.encode(self)).map { String(decoding: $0, as: UTF8.self) } ?? "null"
    }

    public subscript(key: String) -> AgentJSON? {
        if case let .object(value) = self { return value[key] }
        return nil
    }

    public var string: String? { if case let .string(value) = self { return value }; return nil }
    public var int: Int? { if case let .number(value) = self, value.rounded() == value { return Int(value) }; return nil }
    public var bool: Bool? { if case let .bool(value) = self { return value }; return nil }
    public var array: [AgentJSON]? { if case let .array(value) = self { return value }; return nil }
    public var object: [String: AgentJSON]? { if case let .object(value) = self { return value }; return nil }
}

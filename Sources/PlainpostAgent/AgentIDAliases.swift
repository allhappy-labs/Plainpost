import Foundation

/// Short stand-ins (`m1`, `m2`, …) for the long IDs tools return, so the model never has to
/// copy a 70-character message ID. Each ID gets the next alias the first time it is seen and
/// keeps it for the life of the chat; the model reads and writes aliases, tools see real IDs.
public struct AgentIDAliases: Sendable, Equatable, Codable {
    private var aliasByID: [String: String] = [:]
    private var idByAlias: [String: String] = [:]
    private var nextNumber = 1

    public init() {}

    /// IDs shorter than this are replaced only where they are a whole value, never inside text,
    /// so a short ID can't match part of an ordinary word or number.
    static let minimumEmbeddedLength = 12
    static let prefix = "m"

    public var isEmpty: Bool { aliasByID.isEmpty }

    public func alias(for id: String) -> String? { aliasByID[id] }

    /// The real ID a model-written value stands for: a known real ID as it is, an alias as its
    /// ID (case and surrounding spaces ignored), nil for anything else.
    public func id(for value: String) -> String? {
        if aliasByID[value] != nil { return value }
        if let id = idByAlias[value] { return id }
        return idByAlias[value.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()]
    }

    /// The newest aliases first, at most `limit`.
    public func recent(_ limit: Int) -> [String] {
        idByAlias.keys.sorted { Self.number($0) > Self.number($1) }.prefix(limit).map { $0 }
    }

    /// Gives each ID without an alias the next one, in the order given.
    public mutating func assign(_ ids: some Sequence<String>) {
        for id in ids where aliasByID[id] == nil && !id.isEmpty {
            var alias = Self.prefix + String(nextNumber)
            // Never hand out an alias that is itself a known real ID.
            while aliasByID[alias] != nil || idByAlias[alias] != nil {
                nextNumber += 1
                alias = Self.prefix + String(nextNumber)
            }
            insert(id: id, alias: alias)
        }
    }

    /// `earlier`'s aliases, which an earlier part of the chat already used, then this one's:
    /// kept where they don't clash, renumbered where they do.
    public func carryingOn(from earlier: AgentIDAliases) -> AgentIDAliases {
        var merged = earlier
        for (id, alias) in aliasByID.sorted(by: { Self.number($0.value) < Self.number($1.value) }) where merged.aliasByID[id] == nil {
            if merged.idByAlias[alias] == nil, merged.aliasByID[alias] == nil {
                merged.insert(id: id, alias: alias)
            } else {
                merged.assign([id])
            }
        }
        return merged
    }

    /// `json` as the model should see it: every known ID replaced by its alias.
    public func aliased(_ json: AgentJSON) -> AgentJSON {
        guard !aliasByID.isEmpty else { return json }
        let embedded = embeddedIDs
        func walk(_ value: AgentJSON) -> AgentJSON {
            switch value {
            case let .string(text): .string(aliased(text, embedded: embedded))
            case let .array(items): .array(items.map(walk))
            case let .object(fields): .object(fields.mapValues(walk))
            default: value
            }
        }
        return walk(json)
    }

    /// `text` with every known ID replaced by its alias.
    public func aliased(_ text: String) -> String {
        aliased(text, embedded: embeddedIDs)
    }

    /// Model-written arguments as tools take them: in each ID argument (named `id`, or ending
    /// in `_id` or `_ids`), a string, or each string of an array, that is an alias becomes its
    /// real ID. Other arguments (a title, a query, a body) stay as written.
    public func resolved(_ arguments: AgentJSON) -> AgentJSON {
        guard case let .object(fields) = arguments, !aliasByID.isEmpty else { return arguments }
        func resolve(_ value: AgentJSON) -> AgentJSON {
            if case let .string(text) = value, let id = id(for: text) { return .string(id) }
            return value
        }
        var resolved = fields
        for (key, value) in fields where Self.holdsIDs(key) {
            if case let .array(items) = value { resolved[key] = .array(items.map(resolve)) } else { resolved[key] = resolve(value) }
        }
        return .object(resolved)
    }

    static func holdsIDs(_ key: String) -> Bool { key == "id" || key.hasSuffix("_id") || key.hasSuffix("_ids") }

    /// `messages` as the model should see them: tool results and tool-call arguments with every
    /// known ID shown as its alias. Already-aliased history comes back unchanged.
    public func aliased(_ messages: [AgentMessage]) -> [AgentMessage] {
        guard !aliasByID.isEmpty else { return messages }
        return messages.map { message in
            switch message {
            case let .tool(callID, name, content):
                return .tool(callID: callID, name: name, content: aliasedJSONText(content))
            case let .assistant(text, toolCalls) where !toolCalls.isEmpty:
                return .assistant(text: text, toolCalls: toolCalls.map {
                    AgentToolCall(id: $0.id, name: $0.name, argumentsJSON: aliasedJSONText($0.argumentsJSON))
                })
            default:
                return message
            }
        }
    }

    /// JSON text with its IDs aliased, printed as before; text that isn't JSON has its IDs
    /// replaced in place.
    private func aliasedJSONText(_ text: String) -> String {
        guard let json = try? AgentJSON.parse(text) else { return aliased(text) }
        let aliasedJSON = aliased(json)
        return aliasedJSON == json ? text : aliasedJSON.compactString
    }

    // MARK: Private

    /// Long IDs, longest first so one ID inside another is never half-replaced.
    private var embeddedIDs: [String] {
        aliasByID.keys.filter { $0.count >= Self.minimumEmbeddedLength }.sorted { $0.count > $1.count }
    }

    private func aliased(_ text: String, embedded: [String]) -> String {
        if let alias = aliasByID[text] { return alias }
        guard let shortest = embedded.last?.count, text.count >= shortest else { return text }
        var result = text
        for id in embedded where result.contains(id) {
            result = result.replacingOccurrences(of: id, with: aliasByID[id] ?? id)
        }
        return result
    }

    private mutating func insert(id: String, alias: String) {
        aliasByID[id] = alias
        idByAlias[alias] = id
        nextNumber = max(nextNumber, Self.number(alias) + 1)
    }

    private static func number(_ alias: String) -> Int {
        Int(alias.dropFirst(prefix.count)) ?? 0
    }

    // MARK: Codable — saved as the ID-to-alias map alone.

    public init(from decoder: Decoder) throws {
        let saved = try decoder.singleValueContainer().decode([String: String].self)
        for (id, alias) in saved.sorted(by: { Self.number($0.value) < Self.number($1.value) }) where idByAlias[alias] == nil {
            insert(id: id, alias: alias)
        }
    }

    public func encode(to encoder: Encoder) throws {
        var container = encoder.singleValueContainer()
        try container.encode(aliasByID)
    }
}

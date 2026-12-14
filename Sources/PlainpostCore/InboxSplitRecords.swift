import Foundation

public enum UserRecordPayloadError: Error, Equatable, Sendable {
    /// Not this kind's form: an unknown `type`, a missing field, a bad timestamp.
    case invalid
    /// Over the Sync Node's 64 KB payload limit.
    case tooLarge
}

/// The canonical form every 1c record kind shares with `MailRuleRecordV1`: sorted keys,
/// unescaped slashes, whole-second UTC RFC 3339 timestamps, at most 64 KB.
enum UserRecordWire {
    static let maximumPayloadBytes = 64 * 1024

    static func encode<T: Encodable>(_ wire: T) throws -> Data {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys, .withoutEscapingSlashes]
        let data = try encoder.encode(wire)
        guard data.count <= maximumPayloadBytes else { throw UserRecordPayloadError.tooLarge }
        return data
    }

    static func decode<T: Decodable>(_ type: T.Type, from data: Data) throws -> T {
        guard data.count <= maximumPayloadBytes else { throw UserRecordPayloadError.tooLarge }
        guard let wire = try? JSONDecoder().decode(type, from: data) else { throw UserRecordPayloadError.invalid }
        return wire
    }

    static func timestamp(_ date: Date) -> String {
        MailRuleRecordV1.timestamp(from: date)
    }

    static func date(_ text: String) throws -> Date {
        guard let date = MailRuleRecordV1.date(fromTimestamp: text) else { throw UserRecordPayloadError.invalid }
        return date
    }
}

/// A split definition with its position (`inbox_split.v1`). The record ID is the split id.
public enum InboxSplitRecordV1 {
    public static let kind = "inbox_split.v1"

    struct Wire: Codable {
        struct Source: Codable {
            let type: String
            let categories: [String]?
            let labelID: String?
            let criteria: [Criterion]?
        }
        struct Criterion: Codable {
            let field: String
            let value: String
        }
        let kind: String
        let id: String
        let title: String
        let position: Double
        let alsoShowInImportant: Bool
        let source: Source
        let updatedAt: String
    }

    public static func encode(_ split: InboxSplit) throws -> Data {
        let source: Wire.Source = switch split.source {
        case .category(let categories):
            Wire.Source(type: "category", categories: categories.map(\.rawValue).sorted(), labelID: nil, criteria: nil)
        case .label(let id):
            Wire.Source(type: "label", categories: nil, labelID: id, criteria: nil)
        case .filter(let criteria):
            Wire.Source(
                type: "filter", categories: nil, labelID: nil,
                criteria: criteria.map { Wire.Criterion(field: $0.field.rawValue, value: $0.value) }
            )
        }
        return try UserRecordWire.encode(Wire(
            kind: kind, id: split.id.rawValue, title: split.title, position: split.position,
            alsoShowInImportant: split.alsoShowInImportant, source: source,
            updatedAt: UserRecordWire.timestamp(split.updatedAt)
        ))
    }

    /// Strict about the shape (kind, known source type, categories and fields, timestamp),
    /// lenient about a search query this version's parser can't read: that split is kept and
    /// matches nothing (Settings says "Filter can't be read").
    public static func decode(_ data: Data) throws -> InboxSplit {
        let wire = try UserRecordWire.decode(Wire.self, from: data)
        let title = wire.title.trimmingCharacters(in: .whitespacesAndNewlines)
        guard wire.kind == kind, !wire.id.isEmpty, wire.id != InboxSplitID.important.rawValue,
              !title.isEmpty, title.count <= InboxSplit.maximumTitleLength, wire.position.isFinite else {
            throw UserRecordPayloadError.invalid
        }
        let source: InboxSplitSource
        switch (wire.source.type, wire.source.categories, wire.source.labelID, wire.source.criteria) {
        case ("category", let raw?, nil, nil):
            let categories = raw.compactMap(SmartCategory.init(rawValue:))
            guard !categories.isEmpty, categories.count == raw.count else { throw UserRecordPayloadError.invalid }
            source = .category(Set(categories))
        case ("label", nil, let labelID?, nil) where !labelID.isEmpty:
            source = .label(id: labelID)
        case ("filter", nil, nil, let raw?):
            guard (1...InboxSplit.maximumCriteria).contains(raw.count) else { throw UserRecordPayloadError.invalid }
            source = .filter(try raw.map { criterion in
                guard let field = InboxSplitFilterField(rawValue: criterion.field) else { throw UserRecordPayloadError.invalid }
                let value = criterion.value.trimmingCharacters(in: .whitespacesAndNewlines)
                // Normalized as a local save does; a query this parser can't read is kept as sent.
                if let normalized = try? InboxSplit.validatedCriterion(InboxSplitFilterCriterion(field: field, value: value)) {
                    return normalized
                }
                guard field == .query, !value.isEmpty else { throw UserRecordPayloadError.invalid }
                return InboxSplitFilterCriterion(field: field, value: value)
            })
        default:
            throw UserRecordPayloadError.invalid
        }
        return InboxSplit(
            id: InboxSplitID(wire.id), title: title, source: source, position: wire.position,
            alsoShowInImportant: wire.alsoShowInImportant, updatedAt: try UserRecordWire.date(wire.updatedAt)
        )
    }
}

/// A sender pinned to Important or a split (`sender_split.v1`). The record ID is
/// `SenderSplitOverride.recordID`, a hash: record IDs can't hold an address.
public enum SenderSplitRecordV1 {
    public static let kind = "sender_split.v1"

    struct Wire: Codable {
        struct Target: Codable {
            let type: String
            let splitID: String?
        }
        let kind: String
        let address: String
        let target: Target
        let updatedAt: String
    }

    public static func encode(_ override: SenderSplitOverride) throws -> Data {
        let target: Wire.Target = switch override.target {
        case .important: Wire.Target(type: "important", splitID: nil)
        case .split(let id): Wire.Target(type: "split", splitID: id.rawValue)
        }
        return try UserRecordWire.encode(Wire(
            kind: kind, address: override.address, target: target,
            updatedAt: UserRecordWire.timestamp(override.updatedAt)
        ))
    }

    public static func decode(_ data: Data) throws -> SenderSplitOverride {
        let wire = try UserRecordWire.decode(Wire.self, from: data)
        guard wire.kind == kind, !wire.address.isEmpty, wire.address.contains("@"),
              EmailAddress.normalized(wire.address) == wire.address else {
            throw UserRecordPayloadError.invalid
        }
        let target: SenderSplitTarget
        switch (wire.target.type, wire.target.splitID) {
        case ("important", nil):
            target = .important
        case ("split", let id?) where !id.isEmpty && id != InboxSplitID.important.rawValue:
            target = .split(InboxSplitID(id))
        default:
            throw UserRecordPayloadError.invalid
        }
        return SenderSplitOverride(address: wire.address, target: target, updatedAt: try UserRecordWire.date(wire.updatedAt))
    }
}

/// A Smart Inbox label's definition (`mail_label.v1`). Assignments don't sync: each
/// device's AI assigns labels itself. The record ID is the label id.
public enum MailLabelRecordV1 {
    public static let kind = "mail_label.v1"

    struct Wire: Codable {
        struct Scope: Codable {
            let type: String
            let accountID: String?
        }
        let kind: String
        let id: String
        let title: String
        let description: String
        let smartInbox: Bool
        /// Absent reads as false.
        let autoDone: Bool?
        let scope: Scope
        let createdAt: String
        let updatedAt: String
    }

    public static func encode(_ label: MailLabelDefinition) throws -> Data {
        let scope: Wire.Scope = switch label.scope {
        case .allAccounts: Wire.Scope(type: "allAccounts", accountID: nil)
        case .account(let id): Wire.Scope(type: "account", accountID: id.rawValue)
        }
        return try UserRecordWire.encode(Wire(
            kind: kind, id: label.id, title: label.title, description: label.description,
            smartInbox: label.isSmartInboxEnabled, autoDone: label.autoDone, scope: scope,
            createdAt: UserRecordWire.timestamp(label.createdAt),
            updatedAt: UserRecordWire.timestamp(label.updatedAt)
        ))
    }

    /// A strict decode, then the same validation as a label saved here.
    public static func decode(_ data: Data) throws -> MailLabelDefinition {
        let wire = try UserRecordWire.decode(Wire.self, from: data)
        guard wire.kind == kind, !wire.id.isEmpty else { throw UserRecordPayloadError.invalid }
        let scope: MailLabelScope
        switch (wire.scope.type, wire.scope.accountID) {
        case ("allAccounts", nil): scope = .allAccounts
        case ("account", let id?) where !id.isEmpty: scope = .account(AccountID(id))
        default: throw UserRecordPayloadError.invalid
        }
        do {
            return try MailLabelDefinition.validated(
                id: wire.id, title: wire.title, description: wire.description,
                isSmartInboxEnabled: wire.smartInbox, autoDone: wire.autoDone ?? false, scope: scope,
                createdAt: try UserRecordWire.date(wire.createdAt),
                updatedAt: try UserRecordWire.date(wire.updatedAt)
            )
        } catch {
            throw UserRecordPayloadError.invalid
        }
    }
}

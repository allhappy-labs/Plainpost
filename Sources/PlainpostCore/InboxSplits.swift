import CryptoKit
import Foundation

/// A split tab's identity. `important` is the fixed first tab and `all` the whole Inbox right after it; neither
/// has a stored record.
public struct InboxSplitID: RawRepresentable, Hashable, Codable, Sendable {
    public let rawValue: String

    public init(rawValue: String) {
        self.rawValue = rawValue
    }

    public init(_ rawValue: String) {
        self.rawValue = rawValue
    }

    public static let important = InboxSplitID("important")
    /// Every Inbox conversation, whatever split it sorts into. It reads the plain Inbox (no triage) and can be
    /// turned off in Settings › Inbox; it is never a split's id or a sender's pin.
    public static let all = InboxSplitID("all")

    /// Important and All: built-in tabs, not renamable, movable, removable or a "Move to split" target.
    public var isBuiltIn: Bool { self == .important || self == .all }
}

public enum InboxSplitFilterField: String, Codable, CaseIterable, Sendable {
    case sender
    case domain
    case recipient
    case subjectContains
    case label
    case query
}

public struct InboxSplitFilterCriterion: Codable, Equatable, Sendable {
    public let field: InboxSplitFilterField
    public let value: String

    public init(field: InboxSplitFilterField, value: String) {
        self.field = field
        self.value = value
    }
}

/// What a split claims: a category set, a Smart Inbox label, or a filter whose
/// criteria must all match.
public enum InboxSplitSource: Codable, Equatable, Sendable {
    case category(Set<SmartCategory>)
    case label(id: String)
    case filter([InboxSplitFilterCriterion])

    private enum CodingKeys: String, CodingKey {
        case kind
        case categories
        case labelID
        case criteria
    }

    public init(from decoder: Decoder) throws {
        let container = try decoder.container(keyedBy: CodingKeys.self)
        switch try container.decode(String.self, forKey: .kind) {
        case "category":
            self = .category(Set(try container.decode([SmartCategory].self, forKey: .categories)))
        case "label":
            self = .label(id: try container.decode(String.self, forKey: .labelID))
        case "filter":
            self = .filter(try container.decode([InboxSplitFilterCriterion].self, forKey: .criteria))
        case let kind:
            throw DecodingError.dataCorruptedError(
                forKey: .kind, in: container, debugDescription: "Unknown split source \(kind)."
            )
        }
    }

    public func encode(to encoder: Encoder) throws {
        var container = encoder.container(keyedBy: CodingKeys.self)
        switch self {
        case .category(let categories):
            try container.encode("category", forKey: .kind)
            // Sorted, so the same split always encodes to the same bytes.
            try container.encode(categories.map(\.rawValue).sorted(), forKey: .categories)
        case .label(let id):
            try container.encode("label", forKey: .kind)
            try container.encode(id, forKey: .labelID)
        case .filter(let criteria):
            try container.encode("filter", forKey: .kind)
            try container.encode(criteria, forKey: .criteria)
        }
    }

    var categories: Set<SmartCategory>? {
        if case .category(let categories) = self { return categories }
        return nil
    }
}

public enum InboxSplitValidationError: Error, Equatable, Sendable {
    case missingTitle
    case titleTooLong
    case reservedID
    case emptyCategories
    case noCriteria
    case tooManyCriteria
    case invalidCriterion(InboxSplitFilterField)
}

public struct InboxSplit: Codable, Equatable, Identifiable, Sendable {
    public static let maximumTitleLength = 32
    public static let maximumCriteria = 8

    public let id: InboxSplitID
    public var title: String
    public var source: InboxSplitSource
    public var position: Double
    public var alsoShowInImportant: Bool
    public var updatedAt: Date

    public init(
        id: InboxSplitID,
        title: String,
        source: InboxSplitSource,
        position: Double,
        alsoShowInImportant: Bool,
        updatedAt: Date
    ) {
        self.id = id
        self.title = title
        self.source = source
        self.position = position
        self.alsoShowInImportant = alsoShowInImportant
        self.updatedAt = updatedAt
    }

    /// A filter criterion as a synced record stores it (`InboxSplitRecordV1`): addresses as
    /// `EmailAddress.normalized` and plausible, domains lowercased, other values trimmed and not
    /// empty. A `query:` value is kept as sent, trimmed: whether it parses is the core's to say (a
    /// query that doesn't parse matches nothing). A split saved here is validated by the core
    /// (`ValidateInboxSplit`, `SQLiteMailStore.validatedInboxSplit`).
    public static func validatedCriterion(_ criterion: InboxSplitFilterCriterion) throws -> InboxSplitFilterCriterion {
        let trimmed = criterion.value.trimmingCharacters(in: .whitespacesAndNewlines)
        let invalid = InboxSplitValidationError.invalidCriterion(criterion.field)
        let value: String
        switch criterion.field {
        case .sender, .recipient:
            value = EmailAddress.normalized(trimmed)
            guard isPlausibleAddress(value) else { throw invalid }
        case .domain:
            value = trimmed.lowercased()
            guard !value.contains("@"), isPlausibleDomain(value) else { throw invalid }
        case .subjectContains, .label, .query:
            value = trimmed
            guard !value.isEmpty else { throw invalid }
        }
        return InboxSplitFilterCriterion(field: criterion.field, value: value)
    }

    /// The sender criterion's rule, which sender overrides share: one "@", a local part
    /// without whitespace, and a dotted domain. `value` is `EmailAddress.normalized`.
    public static func isPlausibleAddress(_ value: String) -> Bool {
        let parts = value.split(separator: "@", omittingEmptySubsequences: false)
        return parts.count == 2 && !parts[0].isEmpty && !parts[0].contains(where: \.isWhitespace)
            && isPlausibleDomain(String(parts[1]))
    }

    private static func isPlausibleDomain(_ value: String) -> Bool {
        !value.isEmpty && value.contains(".") && !value.hasPrefix(".") && !value.hasSuffix(".")
            && !value.contains(where: \.isWhitespace)
    }
}

public enum SenderSplitTarget: Codable, Equatable, Sendable {
    case important
    case split(InboxSplitID)

    /// The tab this target names; `important` for Important.
    public var splitID: InboxSplitID {
        switch self {
        case .important: .important
        case .split(let id): id
        }
    }

    public init(splitID: InboxSplitID) {
        self = splitID == .important ? .important : .split(splitID)
    }

    // A single string: "important" or the split's id. Split ids can't be "important".
    public init(from decoder: Decoder) throws {
        self.init(splitID: InboxSplitID(try decoder.singleValueContainer().decode(String.self)))
    }

    public func encode(to encoder: Encoder) throws {
        var container = encoder.singleValueContainer()
        try container.encode(splitID.rawValue)
    }
}

/// A sender pinned to Important or to one split, in every account.
public struct SenderSplitOverride: Codable, Equatable, Sendable {
    /// `EmailAddress.normalized`.
    public let address: String
    public var target: SenderSplitTarget
    public var updatedAt: Date
    /// "s_" + lowercase hex SHA-256 of `address`: user record ids can't hold an address.
    public var recordID: String

    public init(address: String, target: SenderSplitTarget, updatedAt: Date) {
        let address = EmailAddress.normalized(address)
        self.address = address
        self.target = target
        self.updatedAt = updatedAt
        self.recordID = Self.recordID(address: address)
    }

    public static func recordID(address: String) -> String {
        let digest = SHA256.hash(data: Data(EmailAddress.normalized(address).utf8))
        return "s_" + digest.map { String(format: "%02x", $0) }.joined()
    }
}

/// One entry in the split library (Settings, `+`, onboarding).
public struct InboxSplitChoice: Equatable, Identifiable, Sendable {
    public let id: InboxSplitID
    public let title: String
    public let isDefault: Bool
    public let split: InboxSplit

    public init(id: InboxSplitID, title: String, isDefault: Bool, split: InboxSplit) {
        self.id = id
        self.title = title
        self.isDefault = isDefault
        self.split = split
    }
}

public enum InboxSplitCatalog {
    /// Tabs, Important included, above which the library warns. It never blocks.
    public static let softLimit = 7

    /// Seeded records carry the epoch, so any synced edit wins over them.
    private static let seededAt = Date(timeIntervalSince1970: 0)

    /// Notifications, Newsletters, Updates: today's bundles.
    public static let defaults: [InboxSplit] = [
        category("notifications", "Notifications", [.notification, .security, .system], position: 1),
        category("newsletters", "Newsletters", [.newsletter], position: 2),
        category("updates", "Updates", [.receipt, .finance, .travel, .support, .social, .unknown], position: 3)
    ]

    /// The defaults, then the finer categories the classifier tags.
    public static let categoryLibrary: [InboxSplit] = defaults + [
        category("receipts", "Receipts", [.receipt], position: 4),
        category("travel", "Travel", [.travel], position: 5),
        category("finance", "Finance", [.finance], position: 6),
        category("security", "Security", [.security], position: 7),
        category("social", "Social", [.social], position: 8)
    ]

    public static var defaultChoices: Set<InboxSplitID> {
        Set(defaults.map(\.id))
    }

    /// The finer categories only the AI classifier tags: the library past the defaults.
    public static var aiOnlyChoices: Set<InboxSplitID> {
        Set(categoryLibrary.map(\.id)).subtracting(defaultChoices)
    }

    /// Category splits, then a split per Smart Inbox label (as `label.<id>`, titled
    /// with the label's title at creation).
    public static func choices(labels: [MailLabelDefinition]) -> [InboxSplitChoice] {
        let categories = categoryLibrary.map {
            InboxSplitChoice(id: $0.id, title: $0.title, isDefault: defaultChoices.contains($0.id), split: $0)
        }
        // A built-in with a category's name would be two rows of the same name: the category stays.
        let categoryTitles = Set(categoryLibrary.map { $0.title.lowercased() })
        let builtInIDs = Set(MailLabelDefinition.builtIns.map(\.id))
        let labelChoices = labels.filter { label in
            label.isSmartInboxEnabled && !(builtInIDs.contains(label.id) && categoryTitles.contains(label.title.lowercased()))
        }.map { label in
            let split = labelSplit(label)
            return InboxSplitChoice(id: split.id, title: split.title, isDefault: false, split: split)
        }
        return categories + labelChoices
    }

    public static func labelSplitID(labelID: String) -> InboxSplitID {
        InboxSplitID("label.\(labelID)")
    }

    /// Where a new split goes so "first match in order" can still reach it: a label or
    /// filter split just before the first category split; a category split just before
    /// the first split whose categories overlap its own; anything else at the end.
    public static func position(inserting source: InboxSplitSource, into splits: [InboxSplit]) -> Double {
        let ordered = splits.sorted(by: tabOrder)
        let index: Int?
        if let categories = source.categories {
            index = ordered.firstIndex { !($0.source.categories ?? []).isDisjoint(with: categories) }
        } else {
            index = ordered.firstIndex { $0.source.categories != nil }
        }
        guard let index else { return (ordered.last?.position ?? 0) + 1 }
        // At the front, one before the first split, as `moveInboxSplit` places it.
        guard index > 0 else { return ordered[0].position - 1 }
        return (ordered[index - 1].position + ordered[index].position) / 2
    }

    /// The library choices applied to the current splits: choices not yet present are
    /// saved at their insertion positions (in library order), present library splits
    /// left unchecked are deleted. Splits the library doesn't offer (filters) are kept.
    public static func splits(
        applying choices: Set<InboxSplitID>,
        to current: [InboxSplit],
        labels: [MailLabelDefinition],
        now: Date
    ) -> (save: [InboxSplit], delete: [InboxSplitID]) {
        let library = self.choices(labels: labels)
        let libraryIDs = Set(library.map(\.id))
        let delete = current.sorted(by: tabOrder)
            .map(\.id)
            .filter { libraryIDs.contains($0) && !choices.contains($0) }
        var working = current.filter { !delete.contains($0.id) }
        var save: [InboxSplit] = []
        for choice in library where choices.contains(choice.id) && !working.contains(where: { $0.id == choice.id }) {
            var split = choice.split
            split.position = position(inserting: split.source, into: working)
            split.updatedAt = now
            working.append(split)
            save.append(split)
        }
        return (save, delete)
    }

    /// The tabs' order: position, then id, so equal positions order the same on every device.
    private static func tabOrder(_ lhs: InboxSplit, _ rhs: InboxSplit) -> Bool {
        lhs.position != rhs.position ? lhs.position < rhs.position : lhs.id.rawValue < rhs.id.rawValue
    }

    private static func category(
        _ id: String,
        _ title: String,
        _ categories: Set<SmartCategory>,
        position: Double
    ) -> InboxSplit {
        InboxSplit(
            id: InboxSplitID(id), title: title, source: .category(categories),
            position: position, alsoShowInImportant: false, updatedAt: seededAt
        )
    }

    private static func labelSplit(_ label: MailLabelDefinition) -> InboxSplit {
        // Labels allow longer titles than splits; the split keeps the first 32 characters.
        let title = String(label.title.trimmingCharacters(in: .whitespacesAndNewlines)
            .prefix(InboxSplit.maximumTitleLength))
            .trimmingCharacters(in: .whitespacesAndNewlines)
        return InboxSplit(
            id: labelSplitID(labelID: label.id), title: title, source: .label(id: label.id),
            position: 0, alsoShowInImportant: false, updatedAt: seededAt
        )
    }
}

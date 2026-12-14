import Foundation

/// A saved message to start from: recipients, a subject and a Markdown body. Name variables
/// (`TemplateVariable`) in the subject and body are filled in when the template is applied, so
/// a sent message never holds a marker.
public struct MailTemplate: Equatable, Codable, Identifiable, Sendable {
    /// The most a template's JSON payload may hold, so a synced record fits a Node user record.
    public static let maximumPayloadBytes = 64 * 1024

    public let id: String
    public var name: String
    public var to: String
    public var cc: String
    public var bcc: String
    public var subject: String
    public var bodyMarkdown: String
    public let createdAt: Date
    public var updatedAt: Date
    public var lastUsedAt: Date?

    public init(
        id: String = MailTemplate.newID(),
        name: String,
        to: String = "",
        cc: String = "",
        bcc: String = "",
        subject: String = "",
        bodyMarkdown: String = "",
        createdAt: Date,
        updatedAt: Date? = nil,
        lastUsedAt: Date? = nil
    ) {
        self.id = id
        self.name = name
        self.to = to
        self.cc = cc
        self.bcc = bcc
        self.subject = subject
        self.bodyMarkdown = bodyMarkdown
        self.createdAt = createdAt
        self.updatedAt = updatedAt ?? createdAt
        self.lastUsedAt = lastUsedAt
    }

    public static func newID() -> String { "tpl_\(UUID().uuidString.lowercased())" }

    private enum CodingKeys: String, CodingKey {
        case id, name, to, cc, bcc, subject, bodyMarkdown, createdAt, updatedAt, lastUsedAt
    }

    /// Fields added after the first release decode with defaults, so older payloads load.
    public init(from decoder: Decoder) throws {
        let container = try decoder.container(keyedBy: CodingKeys.self)
        id = try container.decode(String.self, forKey: .id)
        name = try container.decode(String.self, forKey: .name)
        to = try container.decodeIfPresent(String.self, forKey: .to) ?? ""
        cc = try container.decodeIfPresent(String.self, forKey: .cc) ?? ""
        bcc = try container.decodeIfPresent(String.self, forKey: .bcc) ?? ""
        subject = try container.decodeIfPresent(String.self, forKey: .subject) ?? ""
        bodyMarkdown = try container.decodeIfPresent(String.self, forKey: .bodyMarkdown) ?? ""
        createdAt = try container.decode(Date.self, forKey: .createdAt)
        updatedAt = try container.decodeIfPresent(Date.self, forKey: .updatedAt) ?? createdAt
        lastUsedAt = try container.decodeIfPresent(Date.self, forKey: .lastUsedAt)
    }
}

public enum MailTemplateValidationError: Error, Equatable, Sendable {
    case missingName
    case tooLarge
    case invalidPayload
}

public extension MailTemplate {
    /// The JSON a template is stored and synced as: dates in seconds since 1970, keys sorted.
    /// Slashes are written as is, as the Sync Node writes them: re-encoding as `\/` would make
    /// a link-heavy payload that fits 64 KB there count as larger here.
    func payload() throws -> Data {
        let encoder = JSONEncoder()
        encoder.dateEncodingStrategy = .secondsSince1970
        encoder.outputFormatting = [.sortedKeys, .withoutEscapingSlashes]
        return try encoder.encode(self)
    }

    /// A copy with a trimmed name, checked: a name is required and the payload must fit 64 KB.
    func validated() throws -> MailTemplate {
        var copy = self
        copy.name = name.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !copy.name.isEmpty else { throw MailTemplateValidationError.missingName }
        guard try copy.payload().count <= Self.maximumPayloadBytes else { throw MailTemplateValidationError.tooLarge }
        return copy
    }

    /// Strict decoding of a stored or synced payload: it must fit 64 KB, decode, carry
    /// `expectedID` when one is given, and pass `validated()`.
    static func decode(payload: Data, expectedID: String?) throws -> MailTemplate {
        guard payload.count <= maximumPayloadBytes else { throw MailTemplateValidationError.tooLarge }
        let decoder = JSONDecoder()
        decoder.dateDecodingStrategy = .secondsSince1970
        let template: MailTemplate
        do {
            template = try decoder.decode(MailTemplate.self, from: payload)
        } catch {
            throw MailTemplateValidationError.invalidPayload
        }
        if let expectedID, template.id != expectedID { throw MailTemplateValidationError.invalidPayload }
        return try template.validated()
    }

    /// Settings order: by name as Finder sorts it, then by id.
    static func alphabetical(_ templates: [MailTemplate]) -> [MailTemplate] {
        templates.sorted(by: nameOrder)
    }

    /// Insert Snippet and Quick Reply order: most recently used first; never-used templates
    /// follow, most recently edited first; then by name.
    static func recentFirst(_ templates: [MailTemplate]) -> [MailTemplate] {
        templates.sorted { lhs, rhs in
            switch (lhs.lastUsedAt, rhs.lastUsedAt) {
            case let (left?, right?) where left != right: return left > right
            case (.some, nil): return true
            case (nil, .some): return false
            default:
                if lhs.updatedAt != rhs.updatedAt { return lhs.updatedAt > rhs.updatedAt }
                return nameOrder(lhs, rhs)
            }
        }
    }

    private static func nameOrder(_ lhs: MailTemplate, _ rhs: MailTemplate) -> Bool {
        switch lhs.name.localizedStandardCompare(rhs.name) {
        case .orderedAscending: true
        case .orderedDescending: false
        case .orderedSame: lhs.id < rhs.id
        }
    }
}

/// Where templates are kept. Shaped so the agent's later `list_templates`/`apply_template`
/// tools (spec §4.5) can use it as is.
public protocol MailTemplateStore: AnyObject, Sendable {
    /// Every template, in no order. A stored row that doesn't decode is skipped.
    func mailTemplates() throws -> [MailTemplate]
    func mailTemplate(id: String) throws -> MailTemplate?
    /// Inserts or replaces by id, after `validated()`.
    func saveMailTemplate(_ template: MailTemplate) throws
    func deleteMailTemplate(id: String) throws
    /// Records that the template was applied at `date`. An unknown id is ignored.
    func markMailTemplateUsed(id: String, at date: Date) throws
}

/// Templates in memory, for previews and tests.
public final class InMemoryMailTemplateStore: MailTemplateStore, @unchecked Sendable {
    private let lock = NSLock()
    private var templatesByID: [String: MailTemplate]

    public init(templates: [MailTemplate] = []) {
        templatesByID = Dictionary(templates.map { ($0.id, $0) }, uniquingKeysWith: { _, last in last })
    }

    public func mailTemplates() throws -> [MailTemplate] {
        lock.withLock { Array(templatesByID.values) }
    }

    public func mailTemplate(id: String) throws -> MailTemplate? {
        lock.withLock { templatesByID[id] }
    }

    public func saveMailTemplate(_ template: MailTemplate) throws {
        let validated = try template.validated()
        lock.withLock { templatesByID[validated.id] = validated }
    }

    public func deleteMailTemplate(id: String) throws {
        lock.withLock { _ = templatesByID.removeValue(forKey: id) }
    }

    public func markMailTemplateUsed(id: String, at date: Date) throws {
        lock.withLock { templatesByID[id]?.lastUsedAt = date }
    }
}

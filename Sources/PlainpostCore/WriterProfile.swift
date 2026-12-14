import Foundation

public enum WriterProfileValidationError: Error, Equatable, Sendable {
    case tooLong
}

/// Who the user writes as: name, job title, company and a few words about the company. Every
/// AI reply and compose prompt carries it as one line next to the writing style. One per user,
/// synced through the Sync Node as the `writer_profile.v1` user record `default`.
public struct WriterProfile: Equatable, Codable, Sendable {
    public static let recordKind = "writer_profile.v1"
    public static let recordID = "default"
    public static let maximumFieldLength = 80
    public static let maximumDescriptionLength = 500

    public var name: String
    public var jobTitle: String
    public var company: String
    public var companyDescription: String
    public var updatedAt: Date

    public init(name: String = "", jobTitle: String = "", company: String = "", companyDescription: String = "", updatedAt: Date) {
        self.name = name
        self.jobTitle = jobTitle
        self.company = company
        self.companyDescription = companyDescription
        self.updatedAt = updatedAt
    }

    /// Every field trimmed; refused when a field is over its limit (80, the description 500).
    public func validated() throws -> WriterProfile {
        var copy = self
        copy.name = name.trimmingCharacters(in: .whitespacesAndNewlines)
        copy.jobTitle = jobTitle.trimmingCharacters(in: .whitespacesAndNewlines)
        copy.company = company.trimmingCharacters(in: .whitespacesAndNewlines)
        copy.companyDescription = companyDescription.trimmingCharacters(in: .whitespacesAndNewlines)
        for field in [copy.name, copy.jobTitle, copy.company] where field.count > Self.maximumFieldLength {
            throw WriterProfileValidationError.tooLong
        }
        if copy.companyDescription.count > Self.maximumDescriptionLength { throw WriterProfileValidationError.tooLong }
        return copy
    }

    /// Every field empty: nothing to say in a prompt.
    public var isEmpty: Bool { promptLine == nil }

    /// "You are writing as <name>, <job title> at <company>. About the company: <description>."
    /// Empty parts are left out; one line; nil when every field is empty.
    public var promptLine: String? {
        // One line: runs of spaces, tabs and newlines become one space.
        func clean(_ value: String) -> String { value.split(whereSeparator: \.isWhitespace).joined(separator: " ") }
        let name = clean(name), job = clean(jobTitle), company = clean(company), about = clean(companyDescription)
        var who = name
        if !job.isEmpty { who = who.isEmpty ? "the \(job)" : "\(who), \(job)" }
        if !company.isEmpty { who = who.isEmpty ? "someone at \(company)" : "\(who) at \(company)" }
        var sentences: [String] = []
        if !who.isEmpty { sentences.append("You are writing as \(who).") }
        if !about.isEmpty {
            let ended = about.last.map { ".!?".contains($0) } ?? false
            sentences.append("About the company: \(about)\(ended ? "" : ".")")
        }
        return sentences.isEmpty ? nil : sentences.joined(separator: " ")
    }
}

/// The `writer_profile.v1` payload, in the canonical form every user record kind shares.
public enum WriterProfileRecordV1 {
    public static let kind = WriterProfile.recordKind

    struct Wire: Codable {
        let kind: String
        let name: String
        let jobTitle: String
        let company: String
        let companyDescription: String
        let updatedAt: String
    }

    public static func encode(_ profile: WriterProfile) throws -> Data {
        try UserRecordWire.encode(Wire(
            kind: kind, name: profile.name, jobTitle: profile.jobTitle, company: profile.company,
            companyDescription: profile.companyDescription, updatedAt: UserRecordWire.timestamp(profile.updatedAt)
        ))
    }

    /// Strict about the kind and timestamp; the fields go through `validated()`.
    public static func decode(_ data: Data) throws -> WriterProfile {
        let wire = try UserRecordWire.decode(Wire.self, from: data)
        guard wire.kind == kind else { throw UserRecordPayloadError.invalid }
        let profile = WriterProfile(
            name: wire.name, jobTitle: wire.jobTitle, company: wire.company,
            companyDescription: wire.companyDescription, updatedAt: try UserRecordWire.date(wire.updatedAt)
        )
        guard let valid = try? profile.validated() else { throw UserRecordPayloadError.invalid }
        return valid
    }
}

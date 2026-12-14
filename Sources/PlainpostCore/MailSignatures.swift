import CryptoKit
import Foundation

public enum MailSignatureValidationError: Error, Equatable, Sendable {
    case missingName, nameTooLong, missingBody, bodyTooLong
}

/// A signature in the library every account can use: a name and a Markdown body. Synced through
/// the Sync Node as the `signature.v1` user record named by its id.
public struct MailSignature: Codable, Equatable, Sendable, Identifiable {
    public static let maximumNameLength = 40
    public static let maximumBodyLength = 4_000

    public let id: String
    public var name: String
    public var bodyMarkdown: String
    public var updatedAt: Date

    public static func newID() -> String { "sig_" + UUID().uuidString.lowercased() }

    /// Name and body trimmed, then checked against their limits.
    public static func validated(id: String, name: String, bodyMarkdown: String, updatedAt: Date) throws -> MailSignature {
        let name = name.trimmingCharacters(in: .whitespacesAndNewlines)
        let body = bodyMarkdown.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !name.isEmpty else { throw MailSignatureValidationError.missingName }
        guard name.count <= maximumNameLength else { throw MailSignatureValidationError.nameTooLong }
        guard !body.isEmpty else { throw MailSignatureValidationError.missingBody }
        guard body.count <= maximumBodyLength else { throw MailSignatureValidationError.bodyTooLong }
        return MailSignature(id: id, name: name, bodyMarkdown: body, updatedAt: updatedAt)
    }
}

/// Whether a draft is new mail or answers something: each has its own default.
public enum SignatureMode: Sendable {
    case newMail, replyOrForward
}

/// An account's default signatures. Either may be nil (None), or name a signature this device
/// doesn't have yet, which reads as None. Synced as the `signature_defaults.v1` user record
/// `recordID`.
public struct SignatureDefaults: Codable, Equatable, Sendable {
    /// `EmailAddress.normalized`.
    public let accountAddress: String
    public var newMailSignatureID: String?
    public var replySignatureID: String?
    public var updatedAt: Date

    public init(accountAddress: String, newMailSignatureID: String?, replySignatureID: String?, updatedAt: Date) {
        self.accountAddress = EmailAddress.normalized(accountAddress)
        self.newMailSignatureID = newMailSignatureID
        self.replySignatureID = replySignatureID
        self.updatedAt = updatedAt
    }

    /// "a_" + lowercase hex SHA-256 of the address: user record ids can't hold an address.
    public var recordID: String {
        "a_" + SHA256.hash(data: Data(accountAddress.utf8)).map { String(format: "%02x", $0) }.joined()
    }

    public func signatureID(for mode: SignatureMode) -> String? {
        switch mode {
        case .newMail: newMailSignatureID
        case .replyOrForward: replySignatureID
        }
    }
}

/// The `signature.v1` payload, in the canonical form every user record kind shares.
public enum MailSignatureRecordV1 {
    public static let kind = "signature.v1"

    struct Wire: Codable {
        let kind: String
        let id: String
        let name: String
        let bodyMarkdown: String
        let updatedAt: String
    }

    public static func encode(_ signature: MailSignature) throws -> Data {
        try UserRecordWire.encode(Wire(
            kind: kind, id: signature.id, name: signature.name, bodyMarkdown: signature.bodyMarkdown,
            updatedAt: UserRecordWire.timestamp(signature.updatedAt)
        ))
    }

    public static func decode(_ data: Data) throws -> MailSignature {
        let wire = try UserRecordWire.decode(Wire.self, from: data)
        guard wire.kind == kind, !wire.id.isEmpty,
              let signature = try? MailSignature.validated(
                  id: wire.id, name: wire.name, bodyMarkdown: wire.bodyMarkdown,
                  updatedAt: try UserRecordWire.date(wire.updatedAt)
              ) else { throw UserRecordPayloadError.invalid }
        return signature
    }
}

/// The `signature_defaults.v1` payload. None is written as `null`, so the record always has
/// both fields.
public enum SignatureDefaultsRecordV1 {
    public static let kind = "signature_defaults.v1"

    struct Wire: Codable {
        let kind: String
        let accountAddress: String
        let newMail: String?
        let reply: String?
        let updatedAt: String

        private enum CodingKeys: String, CodingKey {
            case kind, accountAddress, newMail, reply, updatedAt
        }

        init(kind: String, accountAddress: String, newMail: String?, reply: String?, updatedAt: String) {
            self.kind = kind
            self.accountAddress = accountAddress
            self.newMail = newMail
            self.reply = reply
            self.updatedAt = updatedAt
        }

        func encode(to encoder: Encoder) throws {
            var container = encoder.container(keyedBy: CodingKeys.self)
            try container.encode(kind, forKey: .kind)
            try container.encode(accountAddress, forKey: .accountAddress)
            try container.encode(newMail, forKey: .newMail)
            try container.encode(reply, forKey: .reply)
            try container.encode(updatedAt, forKey: .updatedAt)
        }
    }

    public static func encode(_ defaults: SignatureDefaults) throws -> Data {
        try UserRecordWire.encode(Wire(
            kind: kind, accountAddress: defaults.accountAddress, newMail: defaults.newMailSignatureID,
            reply: defaults.replySignatureID, updatedAt: UserRecordWire.timestamp(defaults.updatedAt)
        ))
    }

    public static func decode(_ data: Data) throws -> SignatureDefaults {
        let wire = try UserRecordWire.decode(Wire.self, from: data)
        guard wire.kind == kind, wire.accountAddress.contains("@"),
              EmailAddress.normalized(wire.accountAddress) == wire.accountAddress else {
            throw UserRecordPayloadError.invalid
        }
        return SignatureDefaults(
            accountAddress: wire.accountAddress, newMailSignatureID: wire.newMail, replySignatureID: wire.reply,
            updatedAt: try UserRecordWire.date(wire.updatedAt)
        )
    }
}

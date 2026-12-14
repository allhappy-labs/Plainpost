import Foundation
@testable import PlainpostCore
import PlainpostTestSupport
import XCTest

/// Reads Protocol/draft-render-v1: the outgoing message `DraftRenderer.render` builds, the Markdown profile
/// (`MarkdownEmailRenderer`) and the mailbox header forms (`MailboxHeaderFormat`). The Go twin is
/// Services/PlainpostGo/core/mail/compose/vector_test.go, which must match these bytes exactly.
final class DraftRenderVectorTests: XCTestCase {
    private static let family = "draft-render-v1"

    private struct AttachmentInput: Decodable {
        let id: String
        let filename: String
        let mimeType: String
        let data: String
    }

    private struct DraftInput: Decodable {
        let id: String
        let from: String
        let to: [String]
        let cc: [String]?
        let bcc: [String]?
        let subject: String
        let bodyPlain: String
        let bodyMarkdown: String?
        let inReplyTo: String?
        let references: [String]?
        let attachments: [AttachmentInput]?
        let recipientNames: [String: String]?
    }

    private struct RenderInput: Decodable {
        let draft: DraftInput
        let dateHeader: String?
        let now: String?
    }

    private struct MailboxInput: Decodable {
        let address: String
        let name: String?
    }

    func testVectorRender() throws {
        try run("render-v1.json") { vector in try Self.render(vector) }
    }

    private static func render(_ vector: ProtocolVectorCase) throws -> ProtocolJSON {
        let input = try vector.decodeInput(RenderInput.self)
        let d = input.draft
        var attachments: [DraftAttachment] = []
        for attachment in d.attachments ?? [] {
            guard let data = Data(base64Encoded: attachment.data) else {
                throw SwiftCapturedVectors.Unreadable(description: "[\(vector.id)] attachment data isn't base64")
            }
            attachments.append(DraftAttachment(id: attachment.id, filename: attachment.filename, mimeType: attachment.mimeType, data: data))
        }
        let to: [EmailAddress] = d.to.map { EmailAddress($0) }
        let cc: [EmailAddress] = (d.cc ?? []).map { EmailAddress($0) }
        let bcc: [EmailAddress] = (d.bcc ?? []).map { EmailAddress($0) }
        let draft = Draft(
            id: DraftID(d.id), accountID: AccountID("acc-1"), from: EmailAddress(d.from),
            to: to, cc: cc, bcc: bcc,
            subject: d.subject, bodyPlain: d.bodyPlain, bodyMarkdown: d.bodyMarkdown, createdBy: "user", aiGenerated: false,
            sourceThreadID: nil, inReplyTo: d.inReplyTo, references: d.references ?? [], attachments: attachments,
            recipientNames: d.recipientNames ?? [:]
        )
        let renderer: DraftRenderer
        if let header = input.dateHeader, input.now == nil {
            renderer = DraftRenderer(dateHeader: header)
        } else if let now = input.now, input.dateHeader == nil {
            let date = try SwiftCapturedVectors.date(now)
            renderer = DraftRenderer(now: { date })
        } else {
            throw SwiftCapturedVectors.Unreadable(description: "[\(vector.id)] needs exactly one of dateHeader and now")
        }
        do {
            let rendered = try renderer.render(draft)
            let envelope: [ProtocolJSON] = rendered.envelopeRecipients.map { ProtocolJSON.string($0.rawValue) }
            return .object([
                "headers": .string(rendered.headers),
                "body": .string(rendered.body),
                "envelopeRecipients": .array(envelope),
            ])
        } catch let PlainpostError.validationFailed(message) {
            return .object(["error": .string(message)])
        }
    }

    func testVectorMarkdown() throws {
        try run("markdown-v1.json") { vector in
            let markdown = try vector.decodeInput([String: String].self)["markdown"] ?? ""
            return .object([
                "canonical": .string(MarkdownEmailRenderer.canonicalize(markdown)),
                "plainText": .string(MarkdownEmailRenderer.plainText(from: markdown)),
                "html": .string(MarkdownEmailRenderer.html(from: markdown)),
            ])
        }
    }

    func testVectorMailbox() throws {
        try run("mailbox-v1.json") { vector in
            let input = try vector.decodeInput(MailboxInput.self)
            var result: [String: ProtocolJSON] = [
                "displayForm": .string(MailboxHeaderFormat.displayForm(address: input.address, name: input.name)),
                "headerMailbox": .string(MailboxHeaderFormat.headerMailbox(address: input.address, name: input.name)),
            ]
            if let name = input.name {
                let cleaned = MailboxHeaderFormat.cleanedName(name)
                result["cleanedName"] = .string(cleaned)
                result["quotedIfNeeded"] = .string(MailboxHeaderFormat.quotedIfNeeded(cleaned))
            }
            return .object(result)
        }
    }

    func testVectorParts() throws {
        try run("parts-v1.json") { vector in
            let value = try vector.decodeInput([String: String].self)["value"] ?? ""
            let parts = MailboxHeaderFormat.parts(of: value)
            var result: [String: ProtocolJSON] = ["address": .string(parts.address)]
            if let name = parts.name { result["name"] = .string(name) }
            return .object(result)
        }
    }

    func testVectorAddressList() throws {
        struct Input: Decodable {
            let header: String
            let mailboxes: [MailboxInput]
        }
        try run("address-list-v1.json") { vector in
            let input = try vector.decodeInput(Input.self)
            let lines = MailboxHeaderFormat.addressListLines(name: input.header, input.mailboxes.map { ($0.address, $0.name) })
            return .object(["lines": .array(lines.map { .string($0) })])
        }
    }

    private func run(_ file: String, _ body: @escaping (ProtocolVectorCase) throws -> ProtocolJSON) throws {
        let result = try ProtocolVectors.forEachCase(family: Self.family, file: file) { vector in
            try SwiftCapturedVectors.check(try body(vector), vector, family: Self.family, file: file)
        }
        XCTAssertGreaterThan(result.ran, 0)
        print("\(Self.family)/\(file): \(result.ran) case(s) run, \(result.skipped) pending skipped \(result.pendingIDs)")
    }
}

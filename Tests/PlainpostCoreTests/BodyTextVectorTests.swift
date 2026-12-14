import Foundation
@testable import PlainpostCore
import PlainpostTestSupport
import XCTest

/// Reads Protocol/body-text-v1: the message preview import stores (`MailPreviewNormalizer.normalized`), the text of an
/// HTML or plain-text body (`EmailBodyRenderer.render(_:).safeText`), and the body text search indexes
/// (`SQLiteMailSearchProjectionWriter.searchableBodyText`). The Go twin is
/// Services/PlainpostGo/core/mail/bodytext/vector_test.go.
final class BodyTextVectorTests: XCTestCase {
    private struct PreviewInput: Decodable {
        let text: String
        let limit: Int?
    }

    private struct PreviewExpect: Decodable, Equatable {
        let preview: String
    }

    private struct HTMLInput: Decodable {
        let html: String
    }

    private struct TextInput: Decodable {
        let text: String
    }

    private struct SearchableInput: Decodable {
        let bodyText: String
        let bodyHTML: String?
    }

    private struct TextExpect: Decodable, Equatable {
        let text: String
    }

    func testVectorBodyTextPreview() throws {
        try run("preview-v1.json") { vector in
            let input = try vector.decodeInput(PreviewInput.self)
            let preview = input.limit.map { MailPreviewNormalizer.normalized(input.text, limit: $0) }
                ?? MailPreviewNormalizer.normalized(input.text)
            try vector.expectEqual(PreviewExpect(preview: preview), try vector.decodeExpect(PreviewExpect.self), "preview")
        }
    }

    func testVectorBodyTextHTML() throws {
        try run("html-text-v1.json") { vector in
            let input = try vector.decodeInput(HTMLInput.self)
            let text = EmailBodyRenderer.render(.html(input.html)).safeText
            try vector.expectEqual(TextExpect(text: text), try vector.decodeExpect(TextExpect.self), "text")
        }
    }

    func testVectorBodyTextPlain() throws {
        try run("plain-text-v1.json") { vector in
            let input = try vector.decodeInput(TextInput.self)
            let text = EmailBodyRenderer.render(.plainText(input.text)).safeText
            try vector.expectEqual(TextExpect(text: text), try vector.decodeExpect(TextExpect.self), "text")
        }
    }

    func testVectorBodyTextSearchable() throws {
        try run("searchable-v1.json") { vector in
            let input = try vector.decodeInput(SearchableInput.self)
            let text = Self.searchableBodyText(bodyText: input.bodyText, bodyHTML: input.bodyHTML)
            try vector.expectEqual(TextExpect(text: text), try vector.decodeExpect(TextExpect.self), "text")
        }
    }

    /// `SQLiteMailSearchProjectionWriter.searchableBodyText(bodyText:bodyHTML:)` lives in PlainpostDB, which this
    /// target doesn't link; this is its rule line for line (without its render counter and autorelease pool). Keep
    /// the two in step.
    private static func searchableBodyText(bodyText: String, bodyHTML: String?) -> String {
        guard bodyText.isEmpty, let bodyHTML, !bodyHTML.isEmpty else { return bodyText }
        return EmailBodyRenderer.render(.html(bodyHTML)).safeText
    }

    private func run(_ file: String, _ body: (ProtocolVectorCase) throws -> Void) throws {
        let run = try ProtocolVectors.forEachCase(family: "body-text-v1", file: file, body)
        XCTAssertGreaterThan(run.ran, 0)
        print("body-text-v1/\(file): \(run.ran) case(s) run, \(run.skipped) pending skipped \(run.pendingIDs)")
    }
}

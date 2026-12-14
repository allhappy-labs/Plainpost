import Foundation
@testable import PlainpostCore
import XCTest

/// What `DraftRenderer` writes, the incoming decoder (`MIMEMessageDecoder`) reads back: the same body
/// text, attachment names and bytes, and a held draft another device saved decodes to the same draft.
/// The Go twin is Services/PlainpostGo/core/mail/compose/roundtrip_test.go (core/provider's decoder).
final class OutgoingMIMERoundTripTests: XCTestCase {
    private static let markdown = "Hi **Anna**,\n\nSee [the plan](https://example.test/*a*?x=1&y=2).\n\n> "
        + String(repeating: "quoted ", count: 200)

    private static var binary: Data { Data((0..<3_000).map { UInt8(($0 * 7) % 256) }) }

    private static let attachments = [
        DraftAttachment(id: "a1", filename: "Rechnung März 2026 – Kopie.pdf", mimeType: "application/pdf", data: Data("%PDF-1.4\n%%EOF\n".utf8)),
        DraftAttachment(
            id: "a2",
            filename: "Überweisungsbestätigung für die Jahresabrechnung der Wohnungseigentümergemeinschaft Köln-Süd 2026 (endgültig).pdf",
            mimeType: "application/pdf", data: binary
        ),
        DraftAttachment(id: "a3", filename: String(repeating: "ä", count: 125) + ".pdf", mimeType: "application/pdf", data: Data([0, 1, 2])),
        DraftAttachment(id: "a4", filename: "🎉 party.png", mimeType: "image/png", data: Data([0x89, 0x50, 0x4E, 0x47])),
        DraftAttachment(id: "a5", filename: #"Café "Zur Post".txt"#, mimeType: "text/plain", data: Data("hi".utf8)),
        DraftAttachment(id: "a6", filename: #"say "hi".txt"#, mimeType: "text/plain", data: Data("hi".utf8)),
        DraftAttachment(id: "a7", filename: "empty.txt", mimeType: "text/plain", data: Data()),
    ]

    private struct Case {
        let name: String
        let bodyPlain: String
        var bodyMarkdown: String?
        var html: String?
        var attachments: [DraftAttachment] = []
    }

    private static let cases: [Case] = [
        Case(name: "ascii", bodyPlain: "Hi Anna,\nSee you.\n"),
        Case(name: "unicode", bodyPlain: "Grüße aus Köln 🇩🇪 — до встречи \nzweite Zeile\t\n= gleich"),
        Case(name: "long-line", bodyPlain: String(repeating: "x", count: 1_200) + "\n" + String(repeating: "é", count: 700)),
        Case(name: "cr-only", bodyPlain: "one\rtwo\r\nthree"),
        Case(name: "markdown", bodyPlain: "Hi Anna,\n\nSee the plan <https://example.test/*a*?x=1&y=2>.", bodyMarkdown: markdown,
             html: #"<a href="https://example.test/*a*?x=1&amp;y=2">the plan</a>"#),
        Case(name: "attachments", bodyPlain: "Anbei für März.", attachments: attachments),
        Case(name: "markdown-attachments", bodyPlain: "See attached ü", bodyMarkdown: markdown, html: "the plan",
             attachments: [DraftAttachment(id: "a1", filename: "Plan März.pdf", mimeType: "application/pdf", data: binary)]),
    ]

    private func draft(_ testCase: Case) -> Draft {
        Draft(
            id: DraftID("draft-1"), accountID: AccountID("acc-1"), from: EmailAddress("me@example.test"),
            to: [EmailAddress("anna@example.test")], cc: [], bcc: [],
            subject: "Grüße", bodyPlain: testCase.bodyPlain, bodyMarkdown: testCase.bodyMarkdown, createdBy: "user", aiGenerated: false,
            sourceThreadID: nil, inReplyTo: nil, references: [], attachments: testCase.attachments
        )
    }

    /// `text` with LF line endings and no trailing ones (the safe text body drops those).
    private func lf(_ text: String) -> String {
        var value = text.replacingOccurrences(of: "\r\n", with: "\n").replacingOccurrences(of: "\r", with: "\n")
        while value.hasSuffix("\n") { value.removeLast() }
        return value
    }

    func testRenderedMessagesDecodeBack() throws {
        for testCase in Self.cases {
            let draft = draft(testCase)
            let rendered = try DraftRenderer(dateHeader: DraftRenderer.stableSaveDateHeader).render(draft)
            let raw = Data("\(rendered.headers)\r\n\r\n\(rendered.body)".utf8)
            assertSevenBitCRLF(raw, testCase.name)

            XCTAssertEqual(MIMEMessageDecoder.exactPlainText(from: raw).map(lf), lf(draft.bodyPlain), testCase.name)
            let projection = try MIMEMessageDecoder.providerProjection(from: raw)
            XCTAssertEqual(projection.subject, "Grüße", testCase.name)
            if let html = testCase.html {
                guard case let .complete(body) = projection.htmlBody else {
                    XCTFail("[\(testCase.name)] no HTML body: \(projection.htmlBody)")
                    continue
                }
                XCTAssertTrue(body.contains(html), "[\(testCase.name)] \(body)")
            }

            let decoded = try IncomingMessageAttachmentDecoder.decode(from: raw)
            XCTAssertEqual(decoded.map(\.filename), testCase.attachments.map(\.filename), testCase.name)
            XCTAssertEqual(decoded.map(\.mimeType), testCase.attachments.map { Optional($0.mimeType) }, testCase.name)
            XCTAssertEqual(decoded.map(\.data), testCase.attachments.map(\.data), testCase.name)
        }
    }

    /// Another device's held draft (no local copy): the decoder gives back the body as written (LF)
    /// and the attachments, names and bytes.
    func testAHeldDraftDecodesBackToTheSameDraft() throws {
        for testCase in Self.cases {
            let original = draft(testCase)
            let rendered = try DraftRenderer(dateHeader: DraftRenderer.stableSaveDateHeader).render(original)
            let held = NodeHeldDraft(draftID: original.id, revision: "1", rfc5322: Data("\(rendered.headers)\r\n\r\n\(rendered.body)".utf8),
                                     bcc: [], bodyMarkdown: original.bodyMarkdown)
            let decoded = try HeldDraftDecoder.draft(held, accountID: original.accountID, createdBy: "user", localCopy: nil, scheduledSendAt: nil)
            XCTAssertEqual(lf(decoded.bodyPlain), lf(original.bodyPlain), testCase.name)
            XCTAssertFalse(decoded.bodyPlain.contains("\r"), "[\(testCase.name)] the composer's text is LF")
            XCTAssertEqual(decoded.attachments.map(\.filename), original.attachments.map(\.filename), testCase.name)
            XCTAssertEqual(decoded.attachments.map(\.data), original.attachments.map(\.data), testCase.name)
        }
    }

    /// Every byte 7-bit, every line ended by CRLF and at most 998 bytes.
    private func assertSevenBitCRLF(_ raw: Data, _ name: String, file: StaticString = #filePath, line: UInt = #line) {
        let bytes = [UInt8](raw)
        for (index, byte) in bytes.enumerated() {
            if byte == 0 || byte > 127 { return XCTFail("[\(name)] byte \(index) is not 7-bit", file: file, line: line) }
            if byte == 10, index == 0 || bytes[index - 1] != 13 { return XCTFail("[\(name)] bare LF at \(index)", file: file, line: line) }
            if byte == 13, index + 1 >= bytes.count || bytes[index + 1] != 10 { return XCTFail("[\(name)] bare CR at \(index)", file: file, line: line) }
        }
        var length = 0
        for byte in bytes {
            if byte == 13 { continue }
            if byte == 10 { length = 0; continue }
            length += 1
            if length > 998 { return XCTFail("[\(name)] a line over 998 bytes", file: file, line: line) }
        }
    }
}

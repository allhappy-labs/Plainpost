import PlainpostCore
@testable import PlainpostUI
import XCTest

/// The one quiet line after the body: "Signature: Work ⌄ · Quoted text ⌄", which replaced the
/// signature row, "Show quoted message" and its "Include in reply" checkbox (Mac and iPad).
final class ComposeMetaLineTests: XCTestCase {
    private let work = try! MailSignature.validated(id: "sig_w", name: "Work", bodyMarkdown: "Anna Li\nAcme",
                                                    updatedAt: Date(timeIntervalSince1970: 0))
    private let home = try! MailSignature.validated(id: "sig_h", name: "Home", bodyMarkdown: "A.",
                                                    updatedAt: Date(timeIntervalSince1970: 0))

    private func reply(quote: String = "The original text") -> ComposerReplyContext {
        ComposerReplyContext(
            sourceThreadID: ThreadID("t1"), sourceMessageID: MessageID("m1"), rfcMessageID: "<m1@x>",
            references: [], recipient: "priya@x.example", subject: "Plans", senderName: "Priya Shah",
            dateLabel: "Oct 1", quotedBody: quote
        )
    }

    func testAChosenSignatureAndAQuoteShareOneLine() {
        let line = ComposeMetaLine(library: [work, home], signatureID: "sig_w", signatureIsInMessage: false,
                                   replyContext: reply(), includesQuotedHistory: true)
        XCTAssertEqual(line.signatureTitle, "Signature: Work")
        XCTAssertTrue(line.signatureIsMenu)
        XCTAssertEqual(line.signaturePreview, "Anna Li\nAcme")
        XCTAssertEqual(line.quoteTitle, "Quoted text")
        XCTAssertEqual(line.quoteToggleTitle, "Leave out of reply")
        XCTAssertEqual(line.quoteAccessibilityLabel, "Quoted message from Priya Shah")
        XCTAssertEqual(line.quoteAccessibilityValue, "Included in reply")
        XCTAssertFalse(line.isEmpty)
    }

    func testTheQuoteDisclosureControlsInclusion() {
        let line = ComposeMetaLine(library: nil, signatureID: nil, signatureIsInMessage: false,
                                   replyContext: reply(), includesQuotedHistory: false)
        XCTAssertNil(line.signatureTitle, "no library: no signature on the line")
        XCTAssertEqual(line.quoteTitle, "Quoted text left out")
        XCTAssertEqual(line.quoteToggleTitle, "Include in reply")
        XCTAssertEqual(line.quoteAccessibilityValue, "Left out of reply")
    }

    func testSignatureStates() {
        func title(_ library: [MailSignature], id: String?, inMessage: Bool = false) -> String? {
            ComposeMetaLine(library: library, signatureID: id, signatureIsInMessage: inMessage,
                            replyContext: nil, includesQuotedHistory: true).signatureTitle
        }
        XCTAssertEqual(title([], id: nil), "Add signature…")
        XCTAssertEqual(title([work], id: nil), "No signature")
        XCTAssertEqual(title([work], id: "gone"), "No signature", "a signature this device lacks is None")
        XCTAssertEqual(title([work], id: "sig_w", inMessage: true), "Signature in message")
        let add = ComposeMetaLine(library: [], signatureID: nil, signatureIsInMessage: false, replyContext: nil,
                                  includesQuotedHistory: true)
        XCTAssertFalse(add.signatureIsMenu)
        XCTAssertNil(add.signaturePreview)
    }

    func testANewMessageOrAReopenedReplyHasNoQuote() {
        XCTAssertNil(ComposeMetaLine(library: [work], signatureID: nil, signatureIsInMessage: false,
                                     replyContext: nil, includesQuotedHistory: true).quoteTitle)
        let reopened = ComposeMetaLine(library: nil, signatureID: nil, signatureIsInMessage: true,
                                       replyContext: reply(quote: ""), includesQuotedHistory: true)
        XCTAssertNil(reopened.quoteTitle, "its saved body already holds the quote")
        XCTAssertTrue(reopened.isEmpty)
    }

    @MainActor
    func testTheComposerFeedsTheLine() {
        let composer = ComposerViewModel.preview()
        composer.prepareReply(context: reply())
        XCTAssertEqual(ComposeMetaLine(composer: composer, showsSignature: false).quoteTitle, "Quoted text")
        composer.includesQuotedHistory = false
        XCTAssertEqual(ComposeMetaLine(composer: composer, showsSignature: false).quoteTitle, "Quoted text left out")
    }

    /// Right under the text while there's room; then held at the editor's foot.
    func testTheLineFollowsTheTextThenStays() {
        XCTAssertEqual(ComposeMetaLinePlacement.offset(textBottom: 26, height: 30, viewport: 220), 26)
        XCTAssertEqual(ComposeMetaLinePlacement.offset(textBottom: 400, height: 30, viewport: 220), 190)
        XCTAssertEqual(ComposeMetaLinePlacement.offset(textBottom: 40, height: 300, viewport: 220), 0)
    }

    func testFormattingIsHiddenUntilAskedFor() {
        XCTAssertFalse(ComposeFormattingPreference.defaultValue)
    }

    /// ⌘B, ⌘I and ⇧⌘7/8/9 format while the row is hidden; other keys pass.
    func testFormattingKeys() {
        XCTAssertEqual(MarkdownEditorShortcut.command(key: "b", command: true, shift: false), .bold)
        XCTAssertEqual(MarkdownEditorShortcut.command(key: "I", command: true, shift: false), .italic)
        XCTAssertEqual(MarkdownEditorShortcut.command(key: "7", command: true, shift: true), .numberedList)
        XCTAssertEqual(MarkdownEditorShortcut.command(key: "8", command: true, shift: true), .bulletList)
        XCTAssertEqual(MarkdownEditorShortcut.command(key: "9", command: true, shift: true), .quote)
        XCTAssertNil(MarkdownEditorShortcut.command(key: "b", command: true, shift: true), "⇧⌘B is Add Bcc")
        XCTAssertNil(MarkdownEditorShortcut.command(key: "b", command: false, shift: false))
        XCTAssertNil(MarkdownEditorShortcut.command(key: "b", command: true, shift: false, option: true))
        XCTAssertNil(MarkdownEditorShortcut.command(key: "k", command: true, shift: false), "⌘K is the palette")
        XCTAssertEqual(MarkdownEditorShortcut.help("Bold", .bold), "Bold (⌘B)")
        XCTAssertEqual(MarkdownEditorShortcut.help("Link", .link), "Link")
    }
}

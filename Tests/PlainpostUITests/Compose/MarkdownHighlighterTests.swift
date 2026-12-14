import XCTest
@testable import PlainpostUI

/// Styling only the edited paragraph must leave the text exactly as styling all of it would.
@MainActor
final class MarkdownHighlighterTests: XCTestCase {
    private let style = MarkdownHighlighter.Style.composer

    func testStylesBoldItalicCodeAndLinks() {
        let text = NSMutableAttributedString(string: "Hi **Ada**, *see* `x` [docs](https://example.com)")
        MarkdownHighlighter.highlightAll(text, style: style)
        XCTAssertEqual(font(in: text, at: 5), style.boldFont)
        XCTAssertEqual(font(in: text, at: 13), style.italicFont)
        XCTAssertEqual(font(in: text, at: 19), style.codeFont)
        XCTAssertEqual(text.attribute(.foregroundColor, at: 23, effectiveRange: nil) as? ComposePlatformColor, style.linkColor)
        XCTAssertEqual(font(in: text, at: 0), style.font)
    }

    func testNoStyleReachesAcrossALineBreak() {
        let text = NSMutableAttributedString(string: "**open\nclose**")
        MarkdownHighlighter.highlightAll(text, style: style)
        XCTAssertEqual(font(in: text, at: 3), style.font)
    }

    func testTypingInsideAParagraph() {
        assertEditMatchesFullPass("Hello **team**\n\nsecond *line*", replacing: NSRange(location: 9, length: 0), with: "big ")
    }

    func testClosingABoldAtTheEnd() {
        assertEditMatchesFullPass("Plain\n\n**almost", replacing: NSRange(location: 15, length: 0), with: "**")
    }

    func testPastingSeveralParagraphs() {
        assertEditMatchesFullPass(
            "Start here\nend",
            replacing: NSRange(location: 6, length: 4),
            with: "**one**\n\n*two* and `three`\n[four](https://example.com) tail"
        )
    }

    func testDeletingANewlineMergesParagraphs() {
        // "**bold" and "rest**" only make a bold once the newline between them goes.
        assertEditMatchesFullPass("Top\n**bold\nrest** after\nlast", replacing: NSRange(location: 10, length: 1), with: "")
    }

    func testDeletingAcrossParagraphs() {
        assertEditMatchesFullPass("*a*\n**b**\n`c`\nd", replacing: NSRange(location: 2, length: 9), with: "")
    }

    func testReplacingEverything() {
        assertEditMatchesFullPass("**old**", replacing: NSRange(location: 0, length: 7), with: "new *text*\nmore")
    }

    func testEditingAtTheVeryStartAndEnd() {
        assertEditMatchesFullPass("abc **d**", replacing: NSRange(location: 0, length: 0), with: "*x* ")
        assertEditMatchesFullPass("abc **d**", replacing: NSRange(location: 9, length: 0), with: "\n")
    }

    /// Styles `original`, makes the edit as a text view would (new characters take the
    /// attributes before them), re-styles only the edited paragraph, and compares with a full pass.
    private func assertEditMatchesFullPass(
        _ original: String, replacing range: NSRange, with replacement: String,
        file: StaticString = #filePath, line: UInt = #line
    ) {
        let edited = NSMutableAttributedString(string: original)
        MarkdownHighlighter.highlightAll(edited, style: style)
        edited.replaceCharacters(in: range, with: replacement)
        MarkdownHighlighter.highlightEdit(
            edited, editedRange: NSRange(location: range.location, length: (replacement as NSString).length), style: style
        )

        let full = NSMutableAttributedString(string: edited.string)
        MarkdownHighlighter.highlightAll(full, style: style)

        XCTAssertEqual(runs(edited), runs(full), "edited: \(edited.string.debugDescription)", file: file, line: line)
    }

    private func runs(_ text: NSAttributedString) -> [String] {
        var result: [String] = []
        text.enumerateAttributes(in: NSRange(location: 0, length: text.length)) { attributes, range, _ in
            let font = (attributes[.font] as? ComposePlatformFont)?.fontName ?? "-"
            let color = (attributes[.foregroundColor] as? ComposePlatformColor).map { "\($0)" } ?? "-"
            result.append("\(range.location),\(range.length) \(font) \(color)")
        }
        return result
    }

    private func font(in text: NSAttributedString, at location: Int) -> ComposePlatformFont? {
        text.attribute(.font, at: location, effectiveRange: nil) as? ComposePlatformFont
    }
}

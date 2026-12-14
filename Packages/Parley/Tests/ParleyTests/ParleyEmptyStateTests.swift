@testable import Parley
import SwiftUI
import XCTest

/// Suggestion chips: a comfortable height, primary-coloured text, and a wrapping row that
/// can be centred under an empty state.
@MainActor
final class ParleySuggestionChipTests: XCTestCase {
    private struct Bitmap {
        let width: Int, height: Int
        let data: [UInt8]
        /// Red, green, blue, alpha in 0...1, with (0, 0) at the top left.
        func pixel(_ x: Int, _ y: Int) -> (r: Double, g: Double, b: Double) {
            let i = (y * width + x) * 4
            return (Double(data[i]) / 255, Double(data[i + 1]) / 255, Double(data[i + 2]) / 255)
        }
    }

    private func bitmap(_ view: some View, width: CGFloat) throws -> Bitmap {
        let content = view.frame(width: width).background(Color.black).environment(\.colorScheme, .dark)
        let renderer = ImageRenderer(content: content)
        renderer.scale = 1
        let image = try XCTUnwrap(renderer.cgImage)
        var data = [UInt8](repeating: 0, count: image.width * image.height * 4)
        let context = try XCTUnwrap(CGContext(data: &data, width: image.width, height: image.height, bitsPerComponent: 8,
                                              bytesPerRow: image.width * 4, space: CGColorSpaceCreateDeviceRGB(),
                                              bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue))
        // Flip, so row 0 is the top row.
        context.translateBy(x: 0, y: CGFloat(image.height))
        context.scaleBy(x: 1, y: -1)
        context.draw(image, in: CGRect(x: 0, y: 0, width: image.width, height: image.height))
        return Bitmap(width: image.width, height: image.height, data: data)
    }

    private let one = [ParleySuggestion(id: "unread", title: "What's unread today?", systemImage: "envelope.badge")]

    func testAChipIsAtLeast36PointsTall() throws {
        XCTAssertGreaterThanOrEqual(try bitmap(ParleySuggestionChips(suggestions: one) { _ in }, width: 393).height, 36)
    }

    /// A chip's text is the primary colour, not the accent's link blue.
    func testAChipIsNotTinted() throws {
        let image = try bitmap(ParleySuggestionChips(suggestions: one) { _ in }, width: 393)
        var tinted = 0, bright = 0
        for y in 0..<image.height {
            for x in 0..<image.width {
                let pixel = image.pixel(x, y)
                if pixel.b > pixel.r + 0.25 { tinted += 1 }
                if pixel.r > 0.8, pixel.g > 0.8, pixel.b > 0.8 { bright += 1 }
            }
        }
        XCTAssertEqual(tinted, 0, "no accent-blue pixels")
        XCTAssertGreaterThan(bright, 20, "the title is drawn in the primary colour, white in dark mode")
    }

    /// A title longer than the row wraps onto a second line inside it, instead of running
    /// off both sides.
    func testALongTitleStaysInsideTheRowAndWraps() throws {
        let long = [ParleySuggestion(id: "long", title: "Summarize everything the venue sent about the deposit this week", systemImage: "sparkles")]
        /// The rows that have title text in them: near-white pixels.
        func textRows(_ image: Bitmap) -> Int {
            (0..<image.height).filter { y in
                (0..<image.width).contains { let p = image.pixel($0, y); return p.r > 0.8 && p.g > 0.8 && p.b > 0.8 }
            }.count
        }
        let short = try bitmap(ParleySuggestionChips(suggestions: one) { _ in }, width: 240)
        let image = try bitmap(ParleySuggestionChips(suggestions: long) { _ in }, width: 240)
        XCTAssertGreaterThan(textRows(image), textRows(short) + 8, "two lines of title")
        XCTAssertLessThan(image.height, short.height + 30, "and no more than two")
        // The capsule's rounded right end is inside the row: its corner pixel is background.
        let corner = image.pixel(239, 0)
        XCTAssertLessThan(corner.r + corner.g + corner.b, 0.05)
    }

    /// The columns a row of chips covers.
    private func extent(_ image: Bitmap) -> ClosedRange<Int>? {
        var columns: [Int] = []
        for x in 0..<image.width where (0..<image.height).contains(where: { let p = image.pixel(x, $0); return p.r + p.g + p.b > 0.05 }) {
            columns.append(x)
        }
        guard let first = columns.first, let last = columns.last else { return nil }
        return first...last
    }

    /// Suggestion rows are hairline-outlined rows: at least 32 pt tall, their glyph near the
    /// leading edge, a 1 pt outline at the row's trailing edge and no fill inside it at rest
    /// (r10 panel: faint-filled rows still read as grey slabs; r8: plain rows didn't look tappable).
    func testSuggestionRowsAreOutlinedAtRest() throws {
        let two = one + [ParleySuggestion(id: "reply", title: "Reply", systemImage: "arrowshape.turn.up.left")]
        let image = try bitmap(ParleySuggestionRows(suggestions: two) { _ in }, width: 320)
        XCTAssertGreaterThanOrEqual(image.height, 32 * 2 + 6)
        let columns = try XCTUnwrap(extent(image))
        XCTAssertLessThanOrEqual(columns.lowerBound, 14, "the glyph starts near the leading edge")
        func level(_ p: (r: Double, g: Double, b: Double)) -> Double { (p.r + p.g + p.b) / 3 }
        XCTAssertGreaterThan(level(image.pixel(319, 16)), 0.05, "an outline at the trailing edge")
        XCTAssertLessThan(level(image.pixel(319, 16)), 0.25, "a hairline, not a border")
        XCTAssertLessThan(level(image.pixel(300, 16)), 0.02, "no fill inside the row at rest")
        let gap = image.pixel(300, 32 + 3)
        XCTAssertLessThan(gap.r + gap.g + gap.b, 0.05, "the rows are separate")
    }

    func testChipsCanBeCentredOrLeading() throws {
        let leading = try XCTUnwrap(extent(try bitmap(ParleySuggestionChips(suggestions: one) { _ in }, width: 393)))
        XCTAssertLessThanOrEqual(leading.lowerBound, 1, "leading by default")
        let centred = try XCTUnwrap(extent(try bitmap(ParleySuggestionChips(suggestions: one, alignment: .center) { _ in }, width: 393)))
        XCTAssertGreaterThan(centred.lowerBound, 40)
        XCTAssertEqual(Double(centred.lowerBound), Double(392 - centred.upperBound), accuracy: 2, "the same margin on both sides")
    }

    /// Centred chips that fit side by side share one line; leading ones each take a line.
    func testCentredChipsThatFitShareALine() throws {
        let chips = [ParleySuggestion(id: "1", title: "Summarize"), ParleySuggestion(id: "2", title: "Draft reply")]
        let centred = try bitmap(ParleySuggestionChips(suggestions: chips, alignment: .center) { _ in }, width: 393)
        XCTAssertLessThan(centred.height, 36 * 2, "one line")
        let leading = try bitmap(ParleySuggestionChips(suggestions: chips) { _ in }, width: 393)
        XCTAssertGreaterThanOrEqual(leading.height, 36 * 2, "a line each")
    }

    /// Each wrapped line is centred on its own.
    func testEveryWrappedLineIsCentred() throws {
        let chips = [ParleySuggestion(id: "1", title: "What's unread today?"), ParleySuggestion(id: "2", title: "What needs a reply?"),
                     ParleySuggestion(id: "3", title: "Week")]
        let image = try bitmap(ParleySuggestionChips(suggestions: chips, alignment: .center) { _ in }, width: 320)
        XCTAssertGreaterThanOrEqual(image.height, 36 * 2 + 8, "two lines")
        func rowExtent(_ y: Int) -> ClosedRange<Int>? {
            let columns = (0..<image.width).filter { let p = image.pixel($0, y); return p.r + p.g + p.b > 0.05 }
            guard let first = columns.first, let last = columns.last else { return nil }
            return first...last
        }
        for y in [18, image.height - 18] {
            let row = try XCTUnwrap(rowExtent(y), "line at y \(y)")
            XCTAssertEqual(Double(row.lowerBound), Double(319 - row.upperBound), accuracy: 2, "line at y \(y) is centred")
        }
    }
}

#if os(macOS)
import AppKit

/// The empty state sits in the middle of the space between the header and the composer.
@MainActor
final class ParleyEmptyStateTests: XCTestCase {
    private final class Frames { var empty = CGRect.zero; var fitting: CGFloat = 0 }
    private var windows: [NSWindow] = []

    override func tearDown() async throws {
        windows.forEach { $0.close() }
        windows = []
    }

    /// Where the empty state's content lands in a chat of this height, from the chat's top.
    private func emptyFrame(height: CGFloat, suggestions: [ParleySuggestion] = []) async -> CGRect {
        await layOut(height: height, suggestions: suggestions).empty
    }

    private func layOut(height: CGFloat, suggestions: [ParleySuggestion] = []) async -> Frames {
        let frames = Frames()
        let chat = ParleyChatView(
            transcript: ParleyTranscript(), draft: .constant(""), placeholder: "Ask…", scope: nil, scopeMenu: [],
            suggestions: suggestions, isEnabled: true, actions: ParleyChatActions(), renderBlock: { _ in AnyView(EmptyView()) },
            header: { Color.clear.frame(height: 44) },
            empty: {
                Color.clear.frame(width: 200, height: 60)
                    .onGeometryChange(for: CGRect.self) { $0.frame(in: .named("chat")) } action: { frames.empty = $0 }
            }
        )
        .frame(width: 393, height: height)
        .coordinateSpace(.named("chat"))
        .onPreferenceChange(ParleyFittingHeightKey.self) { frames.fitting = $0 }
        let view = NSHostingView(rootView: chat)
        let window = NSWindow(contentRect: CGRect(x: 0, y: 0, width: 393, height: height), styleMask: [.borderless], backing: .buffered, defer: false)
        window.isReleasedWhenClosed = false
        window.contentView = view
        windows.append(window)
        for _ in 0..<10 {
            view.layoutSubtreeIfNeeded()
            try? await Task.sleep(for: .milliseconds(20))
        }
        return frames
    }

    func testTheEmptyStateIsVerticallyCentredBelowTheHeader() async {
        let short = await emptyFrame(height: 600)
        let tall = await emptyFrame(height: 800)
        XCTAssertGreaterThan(short.height, 0)
        // 200 pt more room: a centred state moves down by half of it, one at the bottom by all.
        XCTAssertEqual(tall.midY - short.midY, 100, accuracy: 2)
        XCTAssertGreaterThan(short.minY, 44 + 100, "well below the header")
        XCTAssertEqual(short.midX, 393 / 2, accuracy: 1)
    }

    /// With suggestions the state and its rows are one block centred in the panel on the Mac
    /// (r10 panel: anchored to the bottom it left ~600 pt of void above; decided final), so
    /// more room moves it down by half; the iPhone keeps it by the composer (thumb reach).
    func testWithSuggestionsTheEmptyStateAndRowsAreCentredOnTheMac() async {
        let chips = [ParleySuggestion(id: "1", title: "What's unread today?"), ParleySuggestion(id: "2", title: "What needs a reply?"),
                     ParleySuggestion(id: "3", title: "Summarize this week")]
        let short = await emptyFrame(height: 600, suggestions: chips)
        let tall = await emptyFrame(height: 800, suggestions: chips)
        XCTAssertEqual(tall.midY - short.midY, 100, accuracy: 2)
        let without = await emptyFrame(height: 600)
        XCTAssertLessThan(short.midY, without.midY, "higher than the state alone: the rows sit under it")
        XCTAssertGreaterThan(short.minY, 44 + 60, "well below the header")
    }

    /// The height the empty chat needs is its own, whatever room it is given: the header, the
    /// state with its padding and chips, and the composer.
    func testTheFittingHeightIsTheEmptyChatsOwnHeight() async {
        let chips = [ParleySuggestion(id: "1", title: "Summarize"), ParleySuggestion(id: "2", title: "Draft reply")]
        let roomy = await layOut(height: 800, suggestions: chips).fitting
        let tight = await layOut(height: 300, suggestions: chips).fitting
        XCTAssertGreaterThan(roomy, 44 + 60 + 36)
        XCTAssertLessThan(roomy, 500)
        XCTAssertEqual(roomy, tight, accuracy: 1)
    }

    /// With the keyboard up there may be less room than the state needs: it scrolls rather
    /// than drawing over the header or the chips.
    func testASqueezedEmptyStateStaysBelowTheHeader() async {
        let squeezed = await emptyFrame(height: 190)
        XCTAssertGreaterThanOrEqual(squeezed.minY, 44)
    }
}
#endif

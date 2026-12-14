@testable import Parley
import SwiftUI
import XCTest

@MainActor
final class ParleyRenderingTests: XCTestCase {
    /// Renders off-screen and returns the fitted size; a zero size means nothing laid out.
    func renderedSize<V: View>(_ view: V, width: CGFloat = 360) -> CGSize {
        let renderer = ImageRenderer(content: view.frame(width: width))
        renderer.proposedSize = ProposedViewSize(width: width, height: nil)
        guard let image = renderer.cgImage else { return .zero }
        return CGSize(width: image.width, height: image.height)
    }

    func testMessageViewsLayOut() {
        XCTAssertGreaterThan(renderedSize(ParleyUserBubble(text: "Hey")).height, 0)
        // A streaming reply parses off the render pass; ParleyAssistantTextStreamingTests covers it.
        XCTAssertGreaterThan(renderedSize(ParleyAssistantText(text: "**Hi** there", isStreaming: false)).height, 0)
        XCTAssertGreaterThan(renderedSize(ParleyScopeDivider(title: "All mail")).height, 0)
    }

    /// The scope chip stays on one line: a long title is cut with "…" instead of wrapping.
    func testALongScopeChipTitleStaysOnOneLine() {
        func composer(_ title: String) -> CGFloat {
            renderedSize(ParleyComposer(text: .constant(""), placeholder: "Ask about this conversation…",
                                        scope: ParleyScope(id: "c", title: title, systemImage: "envelope"), scopeMenu: [],
                                        isResponding: false, isEnabled: true, onSend: { _ in }, onStop: {}, onSelectScope: { _ in })).height
        }
        let short = composer("Invoice")
        XCTAssertGreaterThan(short, 0)
        XCTAssertEqual(composer("Оновлення у тестуванні Вдовенко Артур Олегович – перегляньте прогрес"), short)
    }

    func testToolRowLaysOutInEveryState() {
        let call = ParleyToolCall(id: "t", name: "search", title: "Searching", argumentsJSON: #"{"q":"slack"}"#,
                                  systemImage: "magnifyingglass", doneTitle: "Searched", failedTitle: "Couldn't search")
        for state in [ParleyToolState.running, .succeeded(summary: "6 results", detail: "→ 6"), .failed(message: "Offline"),
                      .cancelled(message: "Stopped")] {
            XCTAssertGreaterThan(renderedSize(ParleyToolRow(call: call, state: state)).height, 0)
        }
    }

    func testToolDetailsLayOut() {
        let call = ParleyToolCall(id: "t", name: "show", title: "Showing", argumentsJSON: #"{"message_ids":["m1","m2"],"title":"Orders"}"#)
        let short = renderedSize(ParleyToolDetails(call: call, state: .running)).height
        let withError = renderedSize(ParleyToolDetails(call: call, state: .failed(message: "These IDs did not come from an earlier tool result: m9"))).height
        XCTAssertGreaterThan(short, 0)
        XCTAssertGreaterThan(withError, short)
        XCTAssertGreaterThan(renderedSize(ParleyToolDetails(call: ParleyToolCall(id: "e", name: "x", title: "X", argumentsJSON: "{}"), state: .running)).height, 0)
    }

    /// A step with a details block shows it, in the details placement, when there is a renderer;
    /// without one its details read as before.
    func testToolDetailsShowTheStepsBlock() {
        var call = ParleyToolCall(id: "t", name: "read_message", title: "Reading", argumentsJSON: #"{"message_id":"m21"}"#)
        let plain = renderedSize(ParleyToolDetails(call: call, state: .running)).height
        call.detailBlock = ParleyBlock(id: "b", kind: "rows", payload: Data())
        XCTAssertEqual(renderedSize(ParleyToolDetails(call: call, state: .running)).height, plain)
        let placement = PlacementProbe()
        let renderer: (ParleyBlock) -> AnyView = { _ in AnyView(PlacementReader(probe: placement).frame(height: 120)) }
        XCTAssertGreaterThan(renderedSize(ParleyToolDetails(call: call, state: .running, renderBlock: renderer)).height, plain)
        XCTAssertEqual(placement.seen, .toolDetails)
    }

    func testALongConfirmationDetailScrollsInsideTheCard() {
        func card(lines: Int) -> CGFloat {
            let detail = (1...lines).map { "Sender \($0) — Subject \($0)" }.joined(separator: "\n")
            let confirmation = ParleyConfirmation(id: "c", title: "Delete \(lines) items?", detail: detail,
                                                  approveTitle: "Delete", cancelTitle: "Cancel", isDestructive: true)
            return renderedSize(ParleyConfirmationCard(confirmation: confirmation, state: .pending) { _ in }).height
        }
        // A short list takes only its own height; a long one stops at the limit and scrolls.
        XCTAssertGreaterThan(card(lines: 5), card(lines: 1))
        XCTAssertGreaterThan(card(lines: 40), card(lines: 5))
        XCTAssertEqual(card(lines: 40), card(lines: 80))
        XCTAssertLessThan(card(lines: 80), ParleyConfirmationCard.detailHeightLimit + 140)
    }

    func testCardsLayOut() {
        let confirmation = ParleyConfirmation(id: "c", title: "Delete 6 messages?", detail: "Moves to Trash",
                                              approveTitle: "Delete", cancelTitle: "Cancel", isDestructive: true)
        for state in [ParleyConfirmationState.pending, .approved, .cancelled] {
            XCTAssertGreaterThan(renderedSize(ParleyConfirmationCard(confirmation: confirmation, state: state) { _ in }).height, 0)
        }
        let undo = ParleyUndo(id: "u", label: "Archived 6", expiresAt: .distantFuture)
        XCTAssertGreaterThan(renderedSize(ParleyUndoBar(undo: undo, state: .available) {}).height, 0)
        let error = ParleyError(id: "e", title: "Bad key", detail: "401", actions: [ParleyAction(id: "s", title: "Open Settings")])
        XCTAssertGreaterThan(renderedSize(ParleyErrorCard(error: error) { _ in }).height, 0)
    }

    func testUndoBarLaysOutWhenUsedOrExpired() {
        let undo = ParleyUndo(id: "u", label: "Archived 6", expiresAt: .distantFuture)
        for state in [ParleyUndoState.used, .expired] {
            XCTAssertGreaterThan(renderedSize(ParleyUndoBar(undo: undo, state: state) {}).height, 0)
        }
    }

    /// Suggestions stack one per line, however wide the row; a title too long for it wraps.
    func testChipsStackOnePerLineAndWrapWhenNarrow() {
        let one = [ParleySuggestion(id: "1", title: "Suggestion number 1")]
        let chips = (1...4).map { ParleySuggestion(id: "\($0)", title: "Suggestion number \($0)", systemImage: nil, isPrimary: false) }
        let single = renderedSize(ParleySuggestionChips(suggestions: one) { _ in }, width: 2_000).height
        let wide = renderedSize(ParleySuggestionChips(suggestions: chips) { _ in }, width: 2_000).height
        XCTAssertEqual(wide, single * 4 + ParleyChipStyle.gap * 3, accuracy: 2, "one per line, even with room for all")
        let narrow = renderedSize(ParleySuggestionChips(suggestions: chips) { _ in }, width: 90).height
        XCTAssertGreaterThan(narrow, wide)
    }

    func testChatViewLaysOutEveryItemKindAndTheEmptyState() {
        var transcript = ParleyTranscript()
        transcript.apply(.userMessage(id: "u", text: "Summarize"))
        transcript.apply(.toolStarted(ParleyToolCall(id: "t", name: "read", title: "Reading thread", argumentsJSON: "{}")))
        transcript.apply(.toolFinished(id: "t", state: .succeeded(summary: "3 messages", detail: "")))
        transcript.apply(.textDelta(id: "a", text: "Two digests."))
        transcript.apply(.block(ParleyBlock(id: "b", kind: "custom", payload: Data())))
        transcript.apply(.turnFinished)
        let chat = ParleyChatView(
            transcript: transcript, draft: .constant(""), placeholder: "Ask…",
            scope: ParleyScope(id: "s", title: "This conversation", systemImage: "envelope"), scopeMenu: [],
            suggestions: [ParleySuggestion(id: "x", title: "Translate")], isEnabled: true, actions: ParleyChatActions(),
            renderBlock: { _ in AnyView(Text("Custom block")) },
            header: { EmptyView() }, empty: { Text("Empty") }
        )
        XCTAssertGreaterThan(renderedSize(chat.frame(height: 600)).height, 0)
        let empty = ParleyChatView(
            transcript: ParleyTranscript(), draft: .constant(""), placeholder: "Ask…", scope: nil, scopeMenu: [],
            suggestions: [], isEnabled: false, actions: ParleyChatActions(), renderBlock: { _ in AnyView(EmptyView()) },
            header: { EmptyView() }, empty: { Text("Empty") }
        )
        XCTAssertGreaterThan(renderedSize(empty.frame(height: 600)).height, 0)
    }

    func testGalleryRenders() {
        XCTAssertGreaterThan(renderedSize(ParleyGallery().frame(height: 2_400), width: 420).height, 0)
    }
}

/// The composer's Send and Stop buttons: a fixed circle whose icon stands out from its fill
/// in light and dark mode, enabled or not.
@MainActor
final class ParleyComposerButtonTests: XCTestCase {
    private struct Pixel { var r, g, b, a: Double
        var luminance: Double { 0.2126 * r + 0.7152 * g + 0.0722 * b }
    }

    private func pixels(_ view: some View, scheme: ColorScheme) throws -> (image: CGImage, at: (Int, Int) -> Pixel) {
        let renderer = ImageRenderer(content: view.environment(\.colorScheme, scheme).background(scheme == .dark ? Color.black : Color.white))
        renderer.scale = 2
        let image = try XCTUnwrap(renderer.cgImage)
        let width = image.width, height = image.height
        var data = [UInt8](repeating: 0, count: width * height * 4)
        let context = try XCTUnwrap(CGContext(data: &data, width: width, height: height, bitsPerComponent: 8, bytesPerRow: width * 4,
                                              space: CGColorSpaceCreateDeviceRGB(), bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue))
        context.draw(image, in: CGRect(x: 0, y: 0, width: width, height: height))
        return (image, { x, y in
            let i = ((height - 1 - y) * width + x) * 4   // CG's origin is bottom-left
            return Pixel(r: Double(data[i]) / 255, g: Double(data[i + 1]) / 255, b: Double(data[i + 2]) / 255, a: Double(data[i + 3]) / 255)
        })
    }

    /// The biggest luminance gap between the circle's fill (near its top edge) and its centre,
    /// where the icon is.
    private func iconContrast(_ kind: ParleyComposerButton.Kind, enabled: Bool, scheme: ColorScheme) throws -> Double {
        let (image, at) = try pixels(ParleyComposerButton(kind: kind, isEnabled: enabled) {}, scheme: scheme)
        let side = Int(ParleyComposerButton.size * 2)
        XCTAssertEqual(image.width, side, "a fixed-size button at 2x")
        XCTAssertEqual(image.height, side)
        let mid = side / 2
        let fill = at(mid, 8)
        let centre = (-2...2).flatMap { dx in (-2...2).map { dy in at(mid + dx, mid + dy) } }
        return centre.map { abs($0.luminance - fill.luminance) }.max() ?? 0
    }

    func testTheIconStandsOutFromItsFillInEveryStateAndScheme() throws {
        for scheme in [ColorScheme.light, .dark] {
            XCTAssertGreaterThan(try iconContrast(.send, enabled: true, scheme: scheme), 0.3, "Send \(scheme)")
            XCTAssertGreaterThan(try iconContrast(.send, enabled: false, scheme: scheme), 0.2, "disabled Send \(scheme)")
            XCTAssertGreaterThan(try iconContrast(.stop, enabled: true, scheme: scheme), 0.3, "Stop \(scheme)")
        }
    }

    /// The enabled Send and Stop fill with the accent colour (the environment's tint); disabled
    /// Send is a neutral grey circle (r6 panel: a 40% accent read as broken in light and as
    /// enabled navy in dark).
    func testEnabledButtonsFillWithTheAccentAndDisabledSendIsNeutralGrey() throws {
        let mid = Int(ParleyComposerButton.size)
        for scheme in [ColorScheme.light, .dark] {
            let send = try pixels(ParleyComposerButton(kind: .send, isEnabled: true) {}, scheme: scheme).at(mid, 8)
            let stop = try pixels(ParleyComposerButton(kind: .stop, isEnabled: true) {}, scheme: scheme).at(mid, 8)
            let disabled = try pixels(ParleyComposerButton(kind: .send, isEnabled: false) {}, scheme: scheme).at(mid, 8)
            XCTAssertGreaterThan(send.b, send.r + 0.3, "Send is accent-blue in \(scheme)")
            XCTAssertGreaterThan(stop.b, stop.r + 0.3, "Stop is accent-blue in \(scheme)")
            XCTAssertLessThan(abs(disabled.b - disabled.r), 0.03, "disabled Send is neutral grey in \(scheme)")
        }
    }
}

#if os(macOS)
import AppKit

/// A streaming reply renders as it grows, and still renders once it finishes.
@MainActor
final class ParleyAssistantTextStreamingTests: XCTestCase {
    private func height(_ host: NSHostingView<some View>, atLeast minimum: CGFloat) async -> CGFloat {
        for _ in 0..<200 {
            host.layoutSubtreeIfNeeded()
            if host.fittingSize.height >= minimum { break }
            try? await Task.sleep(for: .milliseconds(10))
        }
        return host.fittingSize.height
    }

    func testAStreamingReplyRendersAsItGrowsAndOnceFinished() async {
        let host = NSHostingView(rootView: ParleyAssistantText(text: "Hello", isStreaming: true).frame(width: 300))
        host.frame = CGRect(x: 0, y: 0, width: 300, height: 400)
        let oneLine = await height(host, atLeast: 1)
        XCTAssertGreaterThan(oneLine, 0, "the first chunk shows")

        let long = "Hello\n\n" + (1...6).map { "- Point number \($0)" }.joined(separator: "\n")
        host.rootView = ParleyAssistantText(text: long, isStreaming: true).frame(width: 300)
        let grown = await height(host, atLeast: oneLine * 3)
        XCTAssertGreaterThan(grown, oneLine * 3, "later chunks show as they arrive")

        host.rootView = ParleyAssistantText(text: long, isStreaming: false).frame(width: 300)
        let finished = await height(host, atLeast: oneLine * 3)
        XCTAssertGreaterThan(finished, oneLine * 3, "the finished reply still shows")
    }
}
#endif

/// Records the block placement a rendered block was given.
private final class PlacementProbe { var seen: ParleyBlockPlacement? }

private struct PlacementReader: View {
    let probe: PlacementProbe
    @Environment(\.parleyBlockPlacement) private var placement
    var body: some View {
        probe.seen = placement
        return Color.clear
    }
}

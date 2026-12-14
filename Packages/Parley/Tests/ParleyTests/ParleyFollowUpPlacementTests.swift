#if os(iOS)
@testable import Parley
import SwiftUI
import UIKit
import XCTest

/// Follow-up suggestions after an answer, on iPhone: they sit in the conversation, below the
/// answer's last line, and scroll with it. Pinned under the transcript instead, they covered
/// the answer's last line whenever the transcript wasn't scrolled to its very end.
///
/// Read from the drawn pixels: a chip is the only thing with a grey fill at the left edge, and
/// the answer is the dark text above it.
@MainActor
final class ParleyFollowUpPlacementTests: XCTestCase {
    private final class Chat: ObservableObject {
        @Published var transcript = ParleyTranscript()
        @Published var suggestions: [ParleySuggestion] = []
        @Published var draft = ""
    }

    private struct Host: View {
        @ObservedObject var chat: Chat
        var body: some View {
            ParleyChatView(
                transcript: chat.transcript, draft: $chat.draft, placeholder: "Ask…", scope: nil, scopeMenu: [],
                suggestions: chat.suggestions, isEnabled: true, actions: ParleyChatActions(),
                renderBlock: { _ in AnyView(EmptyView()) },
                header: { Text("Ask Mail").padding(8) }, empty: { Text("Empty") }
            )
            .background(Color.white)
            .environment(\.colorScheme, .light)
        }
    }

    private var window: UIWindow?

    override func tearDown() async throws {
        window?.isHidden = true
        window = nil
    }

    private func host(_ chat: Chat) -> UIView {
        let controller = UIHostingController(rootView: Host(chat: chat))
        let window = UIWindow(frame: CGRect(x: 0, y: 0, width: 402, height: 640))
        window.overrideUserInterfaceStyle = .light
        window.rootViewController = controller
        window.makeKeyAndVisible()
        self.window = window
        return controller.view
    }

    private func settle(_ view: UIView) async {
        for _ in 0..<20 {
            view.setNeedsLayout()
            view.layoutIfNeeded()
            try? await Task.sleep(for: .milliseconds(20))
        }
    }

    /// The transcript's scroll view (not the composer's text view).
    private func transcriptScroll(in view: UIView) -> UIScrollView? {
        if let scroll = view as? UIScrollView, !(view is UITextView) { return scroll }
        for subview in view.subviews { if let found = transcriptScroll(in: subview) { return found } }
        return nil
    }

    private struct Shot {
        let width: Int, height: Int
        let data: [UInt8]
        func pixel(_ x: Int, _ y: Int) -> (r: Double, g: Double, b: Double) {
            let i = (y * width + x) * 4
            return (Double(data[i]) / 255, Double(data[i + 1]) / 255, Double(data[i + 2]) / 255)
        }
        /// Rows in `range` with text in them: near-black pixels.
        func textRows(_ range: Range<Int>) -> [Int] {
            range.filter { y in (12..<width - 12).contains { x in let p = pixel(x, y); return p.r < 0.3 && p.g < 0.3 && p.b < 0.3 } }
        }
        /// Rows in `range` crossing a chip: the chip's grey fill between the row's leading edge and
        /// its icon, on a white margin. Nothing else is filled there; user bubbles keep to the
        /// trailing side, and the scroll edge's tint covers the margin too.
        func chipRows(_ range: Range<Int>) -> [Int] {
            range.filter { y in
                pixel(4, y).r > 0.98 && (18..<26).filter { x in
                    let p = pixel(x, y)
                    return (0.85...0.97).contains(p.r) && abs(p.r - p.g) < 0.03 && abs(p.r - p.b) < 0.03
                }.count >= 7
            }
        }
    }

    /// Draws the view at 1x, writing it to PARLEY_SHOTS_DIR when set.
    private func shoot(_ view: UIView, name: String) throws -> Shot {
        let format = UIGraphicsImageRendererFormat()
        format.scale = 1
        let image = UIGraphicsImageRenderer(bounds: view.bounds, format: format).image { context in
            view.layer.render(in: context.cgContext)
        }
        if let directory = ProcessInfo.processInfo.environment["PARLEY_SHOTS_DIR"] {
            try? FileManager.default.createDirectory(atPath: directory, withIntermediateDirectories: true)
            try? image.pngData()?.write(to: URL(fileURLWithPath: directory).appendingPathComponent("\(name).png"))
        }
        let cgImage = try XCTUnwrap(image.cgImage)
        var data = [UInt8](repeating: 0, count: cgImage.width * cgImage.height * 4)
        let context = try XCTUnwrap(CGContext(data: &data, width: cgImage.width, height: cgImage.height, bitsPerComponent: 8,
                                              bytesPerRow: cgImage.width * 4, space: CGColorSpaceCreateDeviceRGB(),
                                              bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue))
        // Bitmap memory runs top down: row 0 is the image's top row.
        context.draw(cgImage, in: CGRect(x: 0, y: 0, width: cgImage.width, height: cgImage.height))
        return Shot(width: cgImage.width, height: cgImage.height, data: data)
    }

    private static let answer = "That email is a routine notice from your bank about a change to its privacy terms. "
        + "Nothing in it needs an answer from you, so you can safely ignore or archive it."

    private let followUps = [
        ParleySuggestion(id: "followup:0", title: "Archive it", systemImage: "arrow.turn.down.right"),
        ParleySuggestion(id: "followup:1", title: "Flag it for later", systemImage: "arrow.turn.down.right"),
    ]

    /// Earlier turns, then a reply that streams with no chips; when it finishes the follow-ups
    /// arrive, as in Ask Mail.
    private func answerThenFollowUps(_ chat: Chat, view: UIView, earlierTurns: Int) async {
        for turn in 0..<earlierTurns {
            chat.transcript.apply(.userMessage(id: "u\(turn)", text: "Question \(turn)"))
            chat.transcript.apply(.textDelta(id: "a\(turn)", text: Self.answer + "\n\n" + Self.answer))
            chat.transcript.apply(.turnFinished)
        }
        chat.transcript.apply(.userMessage(id: "q", text: "What is this email about?"))
        await settle(view)
        for word in Self.answer.split(separator: " ") {
            chat.transcript.apply(.textDelta(id: "reply", text: word + " "))
        }
        await settle(view)
        chat.transcript.apply(.turnFinished)
        chat.suggestions = followUps
        await settle(view)
    }

    /// At the end of the chat the chips come after the answer's last line, with room between.
    private func assertChipsFollowTheAnswer(earlierTurns: Int, name: String, file: StaticString = #filePath,
                                            line: UInt = #line) async throws {
        let chat = Chat()
        let view = host(chat)
        await settle(view)
        await answerThenFollowUps(chat, view: view, earlierTurns: earlierTurns)
        let scroll = try XCTUnwrap(transcriptScroll(in: view), file: file, line: line)
        let top = Int(scroll.convert(scroll.bounds, to: view).minY)
        let shot = try shoot(view, name: name)
        let chipTop = try XCTUnwrap(shot.chipRows(top..<shot.height).first, "the chips show", file: file, line: line)
        let answerBottom = try XCTUnwrap(shot.textRows(top..<chipTop).last, "the answer shows above them",
                                         file: file, line: line)
        XCTAssertGreaterThan(chipTop - answerBottom, 20, "the chips start below the answer's last line, at \(answerBottom), not over it",
                             file: file, line: line)
    }

    func testFollowUpsComeAfterAShortAnswer() async throws {
        try await assertChipsFollowTheAnswer(earlierTurns: 0, name: "followups-short")
    }

    func testFollowUpsComeAfterTheAnswerInALongChat() async throws {
        try await assertChipsFollowTheAnswer(earlierTurns: 6, name: "followups-long")
    }

    /// The chips are part of the conversation: scrolled back, they move with the answer
    /// instead of staying put over whatever is now above the composer.
    func testFollowUpsScrollWithTheConversation() async throws {
        let chat = Chat()
        let view = host(chat)
        await settle(view)
        await answerThenFollowUps(chat, view: view, earlierTurns: 6)
        let scroll = try XCTUnwrap(transcriptScroll(in: view))
        let viewport = scroll.convert(scroll.bounds, to: view)
        let before = try shoot(view, name: "followups-scroll-before")
        let chipTop = try XCTUnwrap(before.chipRows(Int(viewport.minY)..<before.height).first, "the chips show")

        scroll.setContentOffset(CGPoint(x: 0, y: scroll.contentOffset.y - 200), animated: false)
        await settle(view)
        let after = try shoot(view, name: "followups-scroll-after")
        // Their old place now shows the conversation; the chips, if still in view, moved down with it.
        if let moved = after.chipRows(Int(viewport.minY)..<after.height).first {
            XCTAssertGreaterThanOrEqual(moved - chipTop, 190, "the chips moved with the transcript, from \(chipTop) to \(moved)")
        }
        XCTAssertFalse(after.textRows(chipTop..<chipTop + 30).isEmpty, "the conversation fills the chips' old place")
    }
}
#endif

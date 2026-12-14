@testable import Parley
import ParleyCore
import SwiftUI
import XCTest

@MainActor
final class ParleyCopyTests: XCTestCase {
    private func height(_ view: some View, width: CGFloat = 360) -> CGFloat {
        let renderer = ImageRenderer(content: view.frame(width: width))
        renderer.scale = 1
        renderer.proposedSize = ProposedViewSize(width: width, height: nil)
        return CGFloat(renderer.cgImage?.height ?? 0)
    }

    func testCopyHandsOverTheReplyText() {
        var copied: [String] = []
        ParleyCopyButton(text: "Found two.") { copied.append($0) }.performCopy()
        XCTAssertEqual(copied, ["Found two."])
    }

    func testTheCopyButtonIsATappableHeight() {
        XCTAssertGreaterThanOrEqual(height(ParleyCopyButton(text: "x") { _ in }), ParleyChipStyle.height)
    }

    /// The row an assistant text is drawn as, for the transcript built by `build`. The text itself
    /// is always laid out in full, so only Copy can change the height.
    private func rowHeight(_ build: (inout ParleyTranscript) -> Void, itemID: String = "a") -> CGFloat {
        var transcript = ParleyTranscript()
        build(&transcript)
        let text = transcript.items.compactMap { item -> String? in
            if case let .assistant(id, text, _) = item, id == itemID { text } else { nil }
        }.first ?? ""
        return height(ParleyAssistantRow(id: itemID, text: text, isStreaming: false,
                                         transcript: transcript, copy: { _ in }))
    }

    func testCopyIsLaidOutUnderTheLastFinishedReplyOnly() {
        let question: (inout ParleyTranscript) -> Void = { $0.apply(.userMessage(id: "u", text: "Find invoices")); $0.apply(.textDelta(id: "a", text: "Found two.")) }
        let responding = rowHeight(question)
        let finished = rowHeight { question(&$0); $0.apply(.turnFinished) }
        XCTAssertGreaterThanOrEqual(finished - responding, ParleyChipStyle.height, "Copy adds its button under the finished reply")
        let superseded = rowHeight { question(&$0); $0.apply(.turnFinished); $0.apply(.userMessage(id: "u2", text: "And?")) }
        XCTAssertEqual(superseded, responding, accuracy: 1, "an older reply has no Copy button")
    }

    /// The next turn only ran tools, so no reply is the last one and the earlier reply loses its Copy.
    func testAStepsOnlyTurnLeavesNoCopyButtonAnywhere() {
        let question: (inout ParleyTranscript) -> Void = { $0.apply(.userMessage(id: "u", text: "Find invoices")); $0.apply(.textDelta(id: "a", text: "Found two.")) }
        let responding = rowHeight(question)
        let afterSteps = rowHeight {
            question(&$0)
            $0.apply(.turnFinished)
            $0.apply(.userMessage(id: "u2", text: "Archive them"))
            $0.apply(.toolStarted(ParleyToolCall(id: "t", name: "archive", title: "Archiving", argumentsJSON: "{}")))
            $0.apply(.turnFinished)
        }
        XCTAssertEqual(afterSteps, responding, accuracy: 1)
    }
}

#if os(macOS)
import AppKit
@testable import Parley
import SwiftUI
import XCTest

/// The hosted chat view's transcript: it ends at its last item after a long reply streams and
/// finishes, and it leaves a reader who scrolled up where they are.
@MainActor
final class ParleyChatScrollTests: XCTestCase {
    private final class Chat: ObservableObject {
        @Published var transcript = ParleyTranscript()
        @Published var draft = ""
    }

    private struct Host: View {
        @ObservedObject var chat: Chat
        var body: some View {
            ParleyChatView(
                transcript: chat.transcript, draft: $chat.draft, placeholder: "Ask…", scope: nil, scopeMenu: [],
                suggestions: [], isEnabled: true, actions: ParleyChatActions(), renderBlock: { _ in AnyView(EmptyView()) },
                header: { Text("Chat").padding(8) }, empty: { Text("Empty") }
            )
            .frame(width: 393, height: 600)
        }
    }

    private var window: NSWindow?

    override func tearDown() async throws {
        window?.close()
        window = nil
    }

    private func host(_ chat: Chat) -> NSView {
        let view = NSHostingView(rootView: Host(chat: chat))
        let window = NSWindow(contentRect: CGRect(x: 0, y: 0, width: 393, height: 600), styleMask: [.borderless],
                              backing: .buffered, defer: false)
        window.isReleasedWhenClosed = false
        window.contentView = view
        self.window = window
        return view
    }

    private func settle(_ view: NSView) async {
        for _ in 0..<15 {
            view.layoutSubtreeIfNeeded()
            try? await Task.sleep(for: .milliseconds(20))
        }
    }

    private func scrollView(in view: NSView) -> NSScrollView? {
        if let scroll = view as? NSScrollView { return scroll }
        for subview in view.subviews { if let found = scrollView(in: subview) { return found } }
        return nil
    }

    /// Content below the visible part; negative means blank space below the last item.
    private func below(_ scroll: NSScrollView) -> CGFloat {
        (scroll.documentView?.frame.height ?? 0) - scroll.contentView.bounds.maxY
    }

    private static let paragraph = "The venue deposit is due on Friday, the caterer still needs a head count, and the band asked "
        + "whether the stage has power on both sides. None of them has an answer from you yet."

    private func longChat(turns: Int) -> ParleyTranscript {
        var transcript = ParleyTranscript()
        for turn in 0..<turns {
            transcript.apply(.userMessage(id: "u\(turn)", text: "Question \(turn)"))
            transcript.apply(.textDelta(id: "a\(turn)", text: (0..<4).map { "\($0 + 1). \(Self.paragraph)" }.joined(separator: "\n\n")))
            transcript.apply(.turnFinished)
        }
        return transcript
    }

    func testALongStreamedReplyEndsAtItsLastLineWithNoSpaceBelow() async throws {
        let chat = Chat()
        chat.transcript = longChat(turns: 12)
        let view = host(chat)
        await settle(view)
        let scroll = try XCTUnwrap(scrollView(in: view))
        XCTAssertGreaterThan(scroll.documentView?.frame.height ?? 0, 2_000, "long enough to scroll")
        XCTAssertEqual(below(scroll), 0, accuracy: 1, "opens at the bottom")

        chat.transcript.apply(.userMessage(id: "q", text: "And the rest?"))
        for step in 0..<12 {
            chat.transcript.apply(.textDelta(id: "long", text: "- Point \(step): \(Self.paragraph)\n"))
            await settle(view)
            XCTAssertEqual(below(scroll), 0, accuracy: 1, "follows the reply as it grows (step \(step))")
        }
        chat.transcript.apply(.turnFinished)
        await settle(view)
        XCTAssertEqual(below(scroll), 0, accuracy: 1, "the finished reply ends at the bottom")
    }

    func testAReaderWhoScrolledUpStaysThereWhileAReplyGrows() async throws {
        let chat = Chat()
        chat.transcript = longChat(turns: 12)
        let view = host(chat)
        await settle(view)
        let scroll = try XCTUnwrap(scrollView(in: view))
        scroll.contentView.scroll(to: CGPoint(x: 0, y: 300))
        scroll.reflectScrolledClipView(scroll.contentView)
        await settle(view)
        let offset = scroll.contentView.bounds.minY
        XCTAssertEqual(offset, 300, accuracy: 1)

        for step in 0..<6 {
            chat.transcript.apply(.textDelta(id: "long", text: "- Point \(step): \(Self.paragraph)\n"))
            await settle(view)
        }
        chat.transcript.apply(.turnFinished)
        await settle(view)
        XCTAssertEqual(scroll.contentView.bounds.minY, offset, accuracy: 1, "new content doesn't move the reader")

        // Sending pins the transcript to the bottom again.
        chat.transcript.apply(.userMessage(id: "again", text: "One more"))
        await settle(view)
        XCTAssertEqual(below(scroll), 0, accuracy: 1, "a sent message scrolls into view")
    }

    /// New chat after scrolling up in the old one: the new chat's first reply is followed.
    func testANewChatAfterScrollingUpFollowsItsFirstReply() async throws {
        let chat = Chat()
        chat.transcript = longChat(turns: 12)
        let view = host(chat)
        await settle(view)
        let old = try XCTUnwrap(scrollView(in: view))
        old.contentView.scroll(to: CGPoint(x: 0, y: 300))
        old.reflectScrolledClipView(old.contentView)
        await settle(view)

        chat.transcript = ParleyTranscript()
        await settle(view)
        chat.transcript.apply(.userMessage(id: "first", text: "A new question"))
        for step in 0..<10 {
            chat.transcript.apply(.textDelta(id: "reply", text: "- Point \(step): \(Self.paragraph)\n"))
            await settle(view)
        }
        let scroll = try XCTUnwrap(scrollView(in: view))
        XCTAssertGreaterThan(scroll.documentView?.frame.height ?? 0, 700, "long enough to scroll")
        XCTAssertEqual(below(scroll), 0, accuracy: 1, "the new chat follows its reply")
    }

    /// Another saved chat shown in place of this one opens at its end, wherever this one was.
    func testAnotherTranscriptOpensAtItsEnd() async throws {
        let chat = Chat()
        chat.transcript = longChat(turns: 12)
        let view = host(chat)
        await settle(view)
        let scroll = try XCTUnwrap(scrollView(in: view))
        scroll.contentView.scroll(to: CGPoint(x: 0, y: 300))
        scroll.reflectScrolledClipView(scroll.contentView)
        await settle(view)

        var other = ParleyTranscript()
        for turn in 0..<9 {
            other.apply(.userMessage(id: "other-u\(turn)", text: "Other \(turn)"))
            other.apply(.textDelta(id: "other-a\(turn)", text: Self.paragraph + "\n\n" + Self.paragraph))
            other.apply(.turnFinished)
        }
        chat.transcript = other
        await settle(view)
        let shown = try XCTUnwrap(scrollView(in: view))
        XCTAssertEqual(below(shown), 0, accuracy: 1)
    }

    /// A long chat stays cheap while a reply streams: 200 finished replies and the one being
    /// written all show, and each chunk makes no new streaming source, for any row.
    func testALongChatRendersAndAChunkMakesNoNewStreamingSources() async throws {
        var transcript = ParleyTranscript()
        for turn in 0..<200 {
            transcript.apply(.userMessage(id: "u\(turn)", text: "Question \(turn)"))
            transcript.apply(.textDelta(id: "a\(turn)", text: "Answer \(turn) with **some** markdown."))
            transcript.apply(.turnFinished)
        }
        transcript.apply(.userMessage(id: "last", text: "And now?"))
        transcript.apply(.textDelta(id: "streaming", text: "Starting"))
        let chat = Chat()
        chat.transcript = transcript
        let before = ParleyStreamingSources.made
        let view = host(chat)
        await settle(view)
        let scroll = try XCTUnwrap(scrollView(in: view))
        XCTAssertGreaterThan(scroll.documentView?.frame.height ?? 0, 200 * 40, "every row is laid out")
        XCTAssertEqual(below(scroll), 0, accuracy: 1)
        XCTAssertEqual(ParleyStreamingSources.made - before, 1, "one source, for the reply being written")

        for step in 0..<5 {
            chat.transcript.apply(.textDelta(id: "streaming", text: " and chunk \(step)"))
            await settle(view)
        }
        XCTAssertEqual(ParleyStreamingSources.made - before, 1, "chunks make no more")
        XCTAssertEqual(below(scroll), 0, accuracy: 1)
    }
}
#endif

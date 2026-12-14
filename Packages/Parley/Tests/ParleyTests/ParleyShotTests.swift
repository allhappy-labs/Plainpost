#if os(macOS)
import AppKit
@testable import Parley
import SwiftUI
import XCTest

/// Design snapshots: with `PARLEY_SHOTS_DIR` set, writes dark-mode PNGs of the chat at iPhone
/// width there, to look at. Without it the tests only check that the views draw.
@MainActor
final class ParleyShotTests: XCTestCase {
    private func shoot(_ name: String, size: CGSize, _ view: some View) async throws {
        let host = NSHostingView(rootView: view.frame(width: size.width, height: size.height).background(Color(white: 0.11)).environment(\.colorScheme, .dark))
        let window = NSWindow(contentRect: CGRect(origin: .zero, size: size), styleMask: [.borderless], backing: .buffered, defer: false)
        window.isReleasedWhenClosed = false
        window.appearance = NSAppearance(named: .darkAqua)
        window.contentView = host
        defer { window.close() }
        for _ in 0..<15 {
            host.layoutSubtreeIfNeeded()
            try? await Task.sleep(for: .milliseconds(20))
        }
        let bitmap = try XCTUnwrap(host.bitmapImageRepForCachingDisplay(in: host.bounds))
        host.cacheDisplay(in: host.bounds, to: bitmap)
        let png = try XCTUnwrap(bitmap.representation(using: .png, properties: [:]))
        XCTAssertGreaterThan(png.count, 1_000)
        guard let directory = ProcessInfo.processInfo.environment["PARLEY_SHOTS_DIR"] else { return }
        try FileManager.default.createDirectory(atPath: directory, withIntermediateDirectories: true)
        try png.write(to: URL(fileURLWithPath: directory).appendingPathComponent("\(name).png"))
    }

    private func chat(_ transcript: ParleyTranscript, suggestions: [ParleySuggestion], scope: ParleyScope? = nil,
                      emptyText: String = "Ask anything about your mail.") -> some View {
        ParleyChatView(
            transcript: transcript, draft: .constant(""), placeholder: "Ask or tell your mail…", scope: scope, scopeMenu: [],
            suggestions: suggestions, isEnabled: true, actions: ParleyChatActions(), renderBlock: { _ in AnyView(EmptyView()) },
            header: { HStack { Text("Ask Mail").font(.headline); Spacer() }.padding(.horizontal, 16).padding(.vertical, 14) },
            empty: {
                VStack(spacing: 10) {
                    Image(systemName: "sparkles").font(.title).foregroundStyle(.secondary)
                    Text(emptyText).foregroundStyle(.secondary).multilineTextAlignment(.center)
                }
            }
        )
    }

    private let mailChips = [
        ParleySuggestion(id: "unread", title: "What's unread today?", systemImage: "envelope.badge"),
        ParleySuggestion(id: "reply", title: "What needs a reply?", systemImage: "arrowshape.turn.up.left"),
        ParleySuggestion(id: "week", title: "Summarize this week", systemImage: "text.alignleft"),
    ]
    private let conversationChips = [
        ParleySuggestion(id: "summarize", title: "Summarize this conversation", systemImage: "sparkles", isPrimary: true),
        ParleySuggestion(id: "translate", title: "Translate to English", systemImage: "character.bubble"),
        ParleySuggestion(id: "draft", title: "Draft reply", systemImage: "square.and.pencil"),
        ParleySuggestion(id: "ask-want", title: "What do they want from me?", systemImage: "questionmark.bubble"),
    ]

    func testEmptyChatWithChips() async throws {
        // The sheet at its large detent with the keyboard up leaves about this much room.
        try await shoot("empty-keyboard-up", size: CGSize(width: 393, height: 470), chat(ParleyTranscript(), suggestions: mailChips))
        try await shoot("empty-full-height", size: CGSize(width: 393, height: 760), chat(ParleyTranscript(), suggestions: mailChips))
        try await shoot("empty-squeezed", size: CGSize(width: 393, height: 300), chat(ParleyTranscript(), suggestions: mailChips))
    }

    func testEmptyConversationChatWithAPrimarySuggestion() async throws {
        try await shoot("empty-conversation", size: CGSize(width: 393, height: 560),
                        chat(ParleyTranscript(), suggestions: conversationChips,
                             scope: ParleyScope(id: "s", title: "Venue deposit", systemImage: "envelope"),
                             emptyText: "Ask about this conversation."))
    }

    func testChatWithATranscriptAndChips() async throws {
        var transcript = ParleyTranscript()
        transcript.apply(.userMessage(id: "u", text: "What needs a reply?"))
        transcript.apply(.toolStarted(ParleyToolCall(id: "t", name: "search", title: "Searching mail", argumentsJSON: "{}",
                                                     systemImage: "magnifyingglass", doneTitle: "Searched mail")))
        transcript.apply(.toolFinished(id: "t", state: .succeeded(summary: "18 results", detail: "")))
        transcript.apply(.textDelta(id: "a", text: "Three need an answer:\n\n- **Anna** asked about the venue deposit on Friday\n- **Tom** wants a head count for the caterer\n- The band asked about power on stage"))
        transcript.apply(.turnFinished)
        try await shoot("transcript-with-chips", size: CGSize(width: 393, height: 560), chat(transcript, suggestions: mailChips))
    }

    /// The chips three times their size, to check their edges.
    func testChipsEnlarged() async throws {
        try await shoot("chips-enlarged", size: CGSize(width: 1_179, height: 330),
                        ParleySuggestionChips(suggestions: mailChips, alignment: .center) { _ in }
                            .frame(width: 393, height: 110).scaleEffect(3))
    }

    /// A title too long for the row, as at large accessibility text sizes.
    func testChipsWithALongTitle() async throws {
        let chips = [ParleySuggestion(id: "long", title: "Summarize everything the venue sent about the deposit this week", systemImage: "sparkles"),
                     ParleySuggestion(id: "short", title: "What needs a reply?", systemImage: "arrowshape.turn.up.left")]
        try await shoot("chips-long-title", size: CGSize(width: 720, height: 360),
                        ParleySuggestionChips(suggestions: chips, alignment: .center) { _ in }
                            .frame(width: 240, height: 120).scaleEffect(3))
    }

    func testGallery() async throws {
        try await shoot("gallery", size: CGSize(width: 393, height: 1_500), ParleyGallery())
    }

    /// The composer on its own, in the states a turn goes through: empty, with a draft, while
    /// the reply comes in, and empty again after it.
    func testComposerStates() async throws {
        func composer(_ text: String, responding: Bool) -> some View {
            VStack { Spacer(); ParleyComposer(text: .constant(text), placeholder: "Find, write, schedule, or ask anything…", scope: nil,
                                              scopeMenu: [], isResponding: responding, isEnabled: true,
                                              onSend: { _ in }, onStop: {}, onSelectScope: { _ in }).padding(16) }
        }
        try await shoot("composer-empty", size: CGSize(width: 380, height: 120), composer("", responding: false))
        try await shoot("composer-draft", size: CGSize(width: 380, height: 120), composer("what unread emails can you suggest", responding: false))
        try await shoot("composer-responding", size: CGSize(width: 380, height: 120), composer("", responding: true))
        try await shoot("composer-long", size: CGSize(width: 380, height: 160),
                        composer("what unread emails can you suggest to clean up? also check the newsletters from last month please", responding: false))
    }
}
#endif

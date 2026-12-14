#if os(macOS)
import AppKit
import SwiftUI
import XCTest
import PlainpostCore
import PlainpostDB
@testable import PlainpostUI
import PlainpostTestSupport

/// Design snapshots of the Mac composer, rendered off screen to PNG (no window comes forward):
/// the inline reply in a thread, a new message with From on its row, the send options, the ⌘K
/// palette, the attachment strip and the several-people banner, in light and dark. Runs only with `PLAINPOST_COMPOSE_SNAPSHOT_DIR` set to where the PNGs go.
@MainActor
final class ComposeMacSnapshotTests: XCTestCase {
    private var directory: URL!

    override func setUpWithError() throws {
        guard let path = ProcessInfo.processInfo.environment["PLAINPOST_COMPOSE_SNAPSHOT_DIR"], !path.isEmpty else {
            throw XCTSkip("Set PLAINPOST_COMPOSE_SNAPSHOT_DIR to render the Mac compose snapshots.")
        }
        directory = URL(fileURLWithPath: path, isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
    }

    func testInlineReplyInAThread() async throws {
        try await renderInlineReply(dark: false)
        try await renderInlineReply(dark: true)
    }

    private func renderInlineReply(dark: Bool) async throws {
        let thread = Self.thread()
        let composer = Self.replyAll(in: thread)
        let view = ThreadReaderWorkspace(
            thread: thread,
            openComposer: {},
            selectedMessageID: "m2",
            inlineComposer: InlineComposerSlot(anchorMessageID: "m2", content: AnyView(
                MacInlineComposer(composer: composer, aiMenu: Self.aiMenu(composer), suggestions: Self.suggestions(),
                                  close: {}, popOut: {}, discard: {})
            ))
        )
        try await render(view, size: CGSize(width: 980, height: 1_000),
                         to: "compose-style-mac-inline-reply-\(dark ? "dark" : "light").png", dark: dark)
    }

    /// An empty reply to one person: about three lines tall, the neutral Send, the quote control
    /// in the footer rather than under the placeholder.
    func testEmptyInlineReply() async throws {
        for dark in [false, true] {
            let thread = Self.thread()
            let composer = ComposerViewModel.preview()
            let source = thread.messages[1]
            composer.prepareReply(context: ComposerReplyContext(
                sourceThreadID: ThreadID("t1"), sourceMessageID: MessageID(source.id), rfcMessageID: "<m2@x>",
                references: [], recipient: "Maria Chen <maria@northwind.example>", subject: thread.subject,
                senderName: "Maria Chen", dateLabel: source.dateLabel, quotedBody: "Friday works."
            ))
            let view = ThreadReaderWorkspace(
                thread: thread, openComposer: {}, selectedMessageID: "m2",
                inlineComposer: InlineComposerSlot(anchorMessageID: "m2", content: AnyView(
                    MacInlineComposer(composer: composer, aiMenu: Self.aiMenu(composer), suggestions: Self.suggestions(),
                                      close: {}, popOut: {}, discard: {})
                ))
            )
            try await render(view, size: CGSize(width: 1_100, height: 760),
                             to: "compose-style-mac-empty-reply-\(dark ? "dark" : "light").png", dark: dark)
        }
    }

    /// An empty new message: the body's placeholder.
    func testEmptyNewMessage() async throws {
        for dark in [false, true] {
            let composer = ComposerViewModel.preview()
            composer.prepareNewMessage()
            let view = ComposeSurface(composer: composer, aiMenu: nil, suggestions: Self.suggestions(), style: .window, close: {})
            try await render(view, size: CGSize(width: 760, height: 480),
                             to: "compose-style-mac-empty-new-message-\(dark ? "dark" : "light").png", dark: dark)
        }
    }

    /// A Sync Node new message from two accounts: From on its own row, and the send options.
    func testNewMessageAndSendOptions() async throws {
        for dark in [false, true] {
            let composer = Self.nodeComposer()
            let window = ComposeSurface(composer: composer, aiMenu: Self.aiMenu(composer), suggestions: Self.suggestions(),
                                        style: .window, close: {})
            try await render(window, size: CGSize(width: 760, height: 560),
                             to: "compose-style-mac-new-message-\(dark ? "dark" : "light").png", dark: dark)
            let options = ComposeSendOptionsSheet(composer: composer, sendLater: { _ in }, pick: { _ in },
                                                  sendSeparately: {})
            try await render(options, size: CGSize(width: 340, height: 520),
                             to: "compose-style-mac-send-options-\(dark ? "dark" : "light").png", dark: dark)
        }
    }

    /// Below 520 pt the footer's words become icons.
    func testNarrowFooter() async throws {
        let composer = Self.nodeComposer()
        let view = ComposeSurface(composer: composer, aiMenu: Self.aiMenu(composer), suggestions: Self.suggestions(),
                                  style: .window, close: {})
        try await render(view, size: CGSize(width: 460, height: 480), to: "compose-style-mac-narrow-footer.png")
    }

    func testCommandPaletteOpen() async throws {
        let composer = Self.replyAll(in: Self.thread())
        let view = ComposeSurface(composer: composer, aiMenu: Self.aiMenu(composer), suggestions: Self.suggestions(),
                                  style: .inline, close: {}, popOut: {}, showsPaletteOnAppear: true)
        try await render(view, size: CGSize(width: 760, height: 620), to: "compose-style-mac-command-palette.png")
    }

    func testAttachmentStrip() async throws {
        let composer = ComposerViewModel.preview()
        composer.prepareNewMessage()
        composer.to = "Maria Chen <maria@northwind.example>"
        composer.subject = "Venue photos"
        composer.bodyMarkdown = "Here are the photos from the walkthrough, and the floor plan."
        composer.attachments = [
            DraftAttachment(id: "a1", filename: "terrace.png", mimeType: "image/png", data: Self.photo(.systemTeal)),
            DraftAttachment(id: "a2", filename: "hall.png", mimeType: "image/png", data: Self.photo(.systemOrange)),
            DraftAttachment(id: "a3", filename: "Floor plan.pdf", mimeType: "application/pdf", data: Data(count: 240_000)),
        ]
        let view = ComposeSurface(composer: composer, aiMenu: nil, suggestions: Self.suggestions(), style: .window, close: {})
        try await render(view, size: CGSize(width: 760, height: 560), to: "compose-style-mac-attachment-strip.png")
    }

    func testSeveralPeopleBanner() async throws {
        let composer = ComposerViewModel.preview()
        composer.prepareNewMessage()
        composer.to = "Maria Chen <maria@northwind.example>, Tom Ito <tom@contoso.example>"
        composer.cc = "Ann Lee <ann@fabrikam.example>"
        composer.subject = "Intro: offsite planning"
        composer.bodyMarkdown = "Hi all, connecting you three about the offsite."
        let view = ComposeSurface(composer: composer, aiMenu: nil, suggestions: Self.suggestions(), style: .window, close: {})
        try await render(view, size: CGSize(width: 760, height: 600), to: "compose-style-mac-several-people.png")
    }

    /// An inline reply with a signature and a quote: the one quiet line right after the text.
    func testReplyWithSignatureAndQuote() async throws {
        for dark in [false, true] {
            let composer = Self.replyAll(in: Self.thread())
            let library = try Self.signatureLibrary()
            composer.signatures = library
            composer.chooseSignature(library.signatures.first { $0.name == "Work" }?.id)
            composer.bodyMarkdown = "Friday it is.\n\nFloor plan attached, catering options to follow."
            let view = ComposeSurface(composer: composer, aiMenu: Self.aiMenu(composer), suggestions: Self.suggestions(),
                                      style: .inline, close: {}, popOut: {})
            try await render(view.padding(20), size: CGSize(width: 760, height: 420),
                             to: "compose-style-mac-reply-signature-\(dark ? "dark" : "light").png", dark: dark)
        }
    }

    /// "Aa" on: the formatting row above the body, the toggle in the accent.
    func testFormattingRowShown() async throws {
        UserDefaults.standard.set(true, forKey: ComposeFormattingPreference.key)
        defer { UserDefaults.standard.removeObject(forKey: ComposeFormattingPreference.key) }
        let composer = Self.nodeComposer()
        let view = ComposeSurface(composer: composer, aiMenu: Self.aiMenu(composer), suggestions: Self.suggestions(),
                                  style: .window, close: {})
        try await render(view, size: CGSize(width: 760, height: 480), to: "compose-style-mac-formatting-row.png", dark: true)
    }

    private static func signatureLibrary() throws -> SignaturesViewModel {
        let url = SQLiteTestFiles.databaseURL("compose-snapshot")
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let library = SignaturesViewModel(store: store, accounts: { [] }, hasNodeAccount: { false })
        try library.save(SignatureDraft(name: "Work", bodyMarkdown: "Sam Rivera\nRivera Studio · rivera.example"))
        try library.save(SignatureDraft(name: "Short", bodyMarkdown: "Sam"))
        return library
    }

    // MARK: Fixtures

    private static func message(_ id: String, from: String, name: String, body: String, date: String) -> ThreadMessageModel {
        ThreadMessageModel(
            id: id, sender: from, senderDisplayName: name, replyTo: nil, dateLabel: date, body: .plainText(body),
            sourceThreadID: ThreadID("t1"), rfcMessageID: "<\(id)@x>", inReplyTo: nil, references: [], attachments: [],
            to: ["me@plainpost.example", "tom@contoso.example"], cc: ["ann@fabrikam.example"]
        )
    }

    private static func thread() -> ThreadDetailModel {
        ThreadDetailModel(
            subject: "Offsite planning", participants: ["Maria Chen", "Tom Ito"], summaryStatus: "", actionItems: [],
            availableActions: [],
            messages: [
                message("m1", from: "tom@contoso.example", name: "Tom Ito",
                        body: "Shall we lock the venue this week? I can hold the terrace until Friday.", date: "Oct 22"),
                message("m2", from: "maria@northwind.example", name: "Maria Chen",
                        body: "Friday works. Can you send the floor plan and the catering options?", date: "Oct 23"),
            ]
        )
    }

    private static func replyAll(in thread: ThreadDetailModel) -> ComposerViewModel {
        let composer = ComposerViewModel.preview()
        let source = thread.messages[1]
        composer.prepareReplyAll(context: ComposerReplyContext(
            sourceThreadID: ThreadID("t1"), sourceMessageID: MessageID(source.id), rfcMessageID: "<m2@x>", references: [],
            recipient: "Maria Chen <maria@northwind.example>", subject: thread.subject, senderName: "Maria Chen",
            dateLabel: source.dateLabel, quotedBody: "Friday works.",
            cc: ["Tom Ito <tom@contoso.example>", "Ann Lee <ann@fabrikam.example>"]
        ))
        composer.bodyMarkdown = "Friday it is. Floor plan attached, catering options to follow."
        return composer
    }

    /// A new message from the Node of two accounts, with Send Later and reminders available.
    private static func nodeComposer() -> ComposerViewModel {
        let box = SchedulingDraftBox()
        let gate = PerAccountFeatureGate { _, _ in .available }
        let service = ScheduledSendService(scheduling: FakeNodeSchedulingClient(), uploader: FakeNodeDraftUploader(),
                                           heldDrafts: FakeNodeHeldDraftReader(), now: Date.init)
        let localDrafts = HeldLocalDrafts(
            draft: { box.drafts[$0] },
            held: { [] },
            save: { box.drafts[$0.id] = $0 },
            discard: { box.drafts[$0.id] = nil },
            snapshot: { ComposerRestoreSnapshot(savedDraft: $0, sourceMessageID: nil) }
        )
        let node = ComposerSchedulingFixtures.node.id
        let direct = ComposerSchedulingFixtures.direct.id
        let scheduledMail = ScheduledMailModel(service: service, gate: gate, accounts: { [node, direct] },
                                               localDrafts: localDrafts, sentMessageID: { _, _ in nil }, now: Date.init)
        let composer = ComposerSchedulingFixtures.twoAccountComposer(defaultAccount: node, box: box)
        composer.configureScheduling(gate: gate, scheduledMail: scheduledMail)
        composer.to = "Maria Chen <maria@northwind.example>, Tom Ito <tom@contoso.example>, ann@fabrikam.example, "
        composer.subject = "Offsite planning"
        composer.bodyMarkdown = "Friday works for the venue walkthrough. I'll bring the floor plan."
        return composer
    }

    private static func aiMenu(_ composer: ComposerViewModel) -> ComposeAIMenuModel {
        let menu = ComposeAIMenuModel(composer: composer, services: ComposeAIServices(
            status: { .available(runsLocally: false, providerName: "OpenRouter") },
            rewrite: { text, _ in text },
            translationLanguages: { [] }
        ))
        menu.refresh()
        return menu
    }

    private static func suggestions() -> RecipientSuggestionProvider {
        RecipientSuggestionProvider(contacts: nil, history: { .empty })
    }

    private static func photo(_ color: NSColor) -> Data {
        let image = NSImage(size: NSSize(width: 320, height: 220))
        image.lockFocus()
        color.setFill()
        NSRect(x: 0, y: 0, width: 320, height: 220).fill()
        NSColor.white.withAlphaComponent(0.6).setFill()
        NSBezierPath(ovalIn: NSRect(x: 200, y: 120, width: 70, height: 70)).fill()
        image.unlockFocus()
        let bitmap = NSBitmapImageRep(data: image.tiffRepresentation!)!
        return bitmap.representation(using: .png, properties: [:])!
    }

    // MARK: Rendering

    /// Renders `view` in a window placed off every screen, so nothing comes forward, then
    /// writes it to `name` in the snapshot directory.
    private func render<V: View>(_ view: V, size: CGSize, to name: String, dark: Bool = false) async throws {
        let hosting = NSHostingView(rootView: view
            .frame(width: size.width, height: size.height)
            .background(Color(nsColor: .windowBackgroundColor))
            .environment(\.colorScheme, dark ? .dark : .light)
            .environment(\.controlActiveState, .key))
        hosting.frame = NSRect(origin: .zero, size: size)
        let window = NSWindow(contentRect: NSRect(origin: NSPoint(x: -30_000, y: -30_000), size: size),
                              styleMask: [.borderless], backing: .buffered, defer: false)
        window.isReleasedWhenClosed = false
        window.appearance = NSAppearance(named: dark ? .darkAqua : .aqua)
        hosting.appearance = NSAppearance(named: dark ? .darkAqua : .aqua)
        window.backgroundColor = .windowBackgroundColor
        window.contentView = hosting
        window.orderFrontRegardless()
        defer { window.orderOut(nil) }
        for _ in 0..<60 {
            try await Task.sleep(for: .milliseconds(25))
            hosting.layoutSubtreeIfNeeded()
        }
        hosting.displayIfNeeded()
        let bitmap = try XCTUnwrap(hosting.bitmapImageRepForCachingDisplay(in: hosting.bounds))
        hosting.cacheDisplay(in: hosting.bounds, to: bitmap)
        let data = try XCTUnwrap(bitmap.representation(using: .png, properties: [:]))
        let url = directory.appendingPathComponent(name)
        try data.write(to: url)
        print("snapshot: \(url.path)")
    }
}
#endif

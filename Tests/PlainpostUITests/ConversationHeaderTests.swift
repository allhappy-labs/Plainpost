import XCTest
import PlainpostCore
import PlainpostAI
import PlainpostDB
import SwiftUI
import PlainpostTestSupport
@_spi(DesignPreview) @testable import PlainpostUI

final class ConversationHeaderTests: XCTestCase {
    /// The summary under the subject (Mac) and over the newest message (iPhone) shows whole: a
    /// long one wraps onto as many lines as it needs instead of ending in "…".
    @MainActor
    func testLongSummaryWrapsInFullOnBothApps() throws {
        XCTAssertNil(ThreadSummaryStatusLine.lineLimit)
        let url = SQLiteTestFiles.databaseURL("header")
        addTeardownBlock { try? FileManager.default.removeItem(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let summaries = ThreadSummaryModel(store: store, isEnabled: { true }) { _, _ in ("", "fake", "fake") }
        let long = "Plainpost was connected to the Microsoft account; if unauthorized, remove the app through "
            + "the account's app-management page and change the password, then review recent sign-in activity."
        summaries.showForPreview(.text(long))
        let width: CGFloat = 320
        let renderer = ImageRenderer(content: ThreadSummaryStatusLine(summaries: summaries, openSummary: {}).frame(width: width))
        renderer.proposedSize = ProposedViewSize(width: width, height: nil)
        renderer.scale = 1
        let image = try XCTUnwrap(renderer.cgImage)
        // One line is the status line's minimum height; the whole text takes at least three.
        XCTAssertGreaterThan(CGFloat(image.height), AIStatusLine<EmptyView>.minHeight * 2.5, "height \(image.height)")
    }

    #if os(macOS)
    @MainActor
    func testSummaryLineUnderSubject() async throws {
        var opened = 0
        let url = SQLiteTestFiles.databaseURL("header")
        addTeardownBlock { try? FileManager.default.removeItem(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let summaries = ThreadSummaryModel(store: store, isEnabled: { true }) { _, _ in ("", "fake", "fake") }
        summaries.showForPreview(.text("Anna asks for the deposit by Friday."))
        let header = ConversationHeader(
            subject: "Venue deposit", categoryBadge: nil, bar: [],
            summaries: summaries, openSummary: { opened += 1 },
            moreMenu: { EmptyView() }, perform: { _ in }
        )
        let host = AcceptanceHost(header, size: NSSize(width: 600, height: 120))
        defer { host.close() }
        let found = await host.waitFor(seconds: 4) { elements in
            elements.contains { HostedAX.identifier($0) == ThreadSummaryStatusLine.identifier }
        }
        XCTAssertTrue(found, host.axDump().joined(separator: "\n"))
        try await host.press(identifier: ThreadSummaryStatusLine.identifier)
        XCTAssertEqual(opened, 1)
    }

    /// While the summary is written the Mac shows the iPhone's shimmering "Summarizing…", not
    /// a grey bar.
    @MainActor
    func testSummaryLineShimmersSummarizingWhileWritten() async throws {
        let url = SQLiteTestFiles.databaseURL("header")
        addTeardownBlock { try? FileManager.default.removeItem(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let summaries = ThreadSummaryModel(store: store, isEnabled: { true }) { _, _ in ("", "fake", "fake") }
        summaries.showForPreview(.loading)
        let header = ConversationHeader(
            subject: "Venue deposit", categoryBadge: nil, bar: [],
            summaries: summaries, moreMenu: { EmptyView() }, perform: { _ in }
        )
        let host = AcceptanceHost(header, size: NSSize(width: 600, height: 120))
        defer { host.close() }
        let found = await host.waitFor(seconds: 4) { elements in
            elements.contains { HostedAX.identifier($0) == ThreadSummaryStatusLine.loadingIdentifier }
        }
        XCTAssertTrue(found, host.axDump().joined(separator: "\n"))
        XCTAssertTrue(host.axDump().joined().contains("Summarizing…"), host.axDump().joined(separator: "\n"))
    }

    /// The translation's line sits under the subject with the summary's, in the same style:
    /// "Translating 0 of 2…" shimmers while it runs, then "Translated from German · Show original".
    @MainActor
    func testTranslationLineUnderTheSubjectShowsProgressThenTheResult() async throws {
        let context = planContext(selected: "m2")
        let fingerprints = Dictionary(uniqueKeysWithValues: context.messages.map { (MessageID($0.id), $0.translationSourceFingerprint) })
        let translation = ThreadTranslationViewModel(handler: SlowTranslationHandler(fingerprints: fingerprints))
        let pane = ConversationAIPaneModel(
            assistant: ThreadAIAssistantViewModel(assistant: PaneAssistant()), translation: translation,
            askMail: AskMailViewModel(handler: ScopedAskMailHandler()), languageName: { _ in "German" }
        )
        pane.setConversation(context)
        let url = SQLiteTestFiles.databaseURL("header")
        addTeardownBlock { try? FileManager.default.removeItem(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let summaries = ThreadSummaryModel(store: store, isEnabled: { true }) { _, _ in ("", "fake", "fake") }
        summaries.showForPreview(.text("Maria asks to move the planning review to Thursday."))
        let header = ConversationHeader(
            subject: "Quarterly planning", categoryBadge: nil, bar: .macDefaults,
            summaries: summaries, conversationAI: pane,
            moreMenu: { EmptyView() }, perform: { _ in }
        )
        let host = AcceptanceHost(header, size: NSSize(width: 760, height: 130))
        defer { host.close() }
        let running = Task { await translation.translate(
            messages: context.messages, configuration: .init(targetLanguageID: "en", targetLanguageName: "English")
        ) }
        let translating = await host.waitFor(seconds: 4) { _ in
            host.allTexts().contains { $0.contains("Translating 0 of 2…") }
        }
        XCTAssertTrue(translating, host.axDump().joined(separator: "\n"))
        Self.shot(host, "mac-header-translating")
        await running.value
        let translated = await host.waitFor(seconds: 4) { elements in
            elements.contains { HostedAX.identifier($0) == "conversation.translation-pill.show-original" }
        }
        XCTAssertTrue(translated, host.axDump().joined(separator: "\n"))
        XCTAssertTrue(host.allTexts().contains { $0.contains("Translated from German") }, host.axDump().joined(separator: "\n"))
        try? await Task.sleep(for: .milliseconds(600))
        Self.shot(host, "mac-header-translated")
        try await host.press(identifier: "conversation.translation-pill.show-original")
        XCTAssertEqual(translation.displayMode, .original)
    }

    /// With PLAINPOST_TEST_SHOTS set, the window as a PNG there, for a look.
    @MainActor
    private static func shot(_ host: AcceptanceHost, _ name: String) {
        guard let folder = ProcessInfo.processInfo.environment["PLAINPOST_TEST_SHOTS"] else { return }
        let process = Process()
        process.executableURL = URL(fileURLWithPath: "/usr/sbin/screencapture")
        process.arguments = ["-x", "-o", "-l", "\(host.window.windowNumber)", "\(folder)/\(name).png"]
        try? process.run()
        try? process.waitForExit()
    }
    #endif

    #if os(macOS)
    /// With every action taken off the bar, ⋯ stays: Reply, the actions and Customize Actions
    /// are still a click away.
    @MainActor
    func testMoreStaysWhenTheBarIsEmpty() async throws {
        let header = ConversationHeader(
            subject: "Venue deposit", categoryBadge: nil, bar: [], moreMenu: { Text("Reply") }, perform: { _ in }
        )
        let host = AcceptanceHost(header, size: NSSize(width: 600, height: 120))
        defer { host.close() }
        let found = await host.waitFor(seconds: 4) { elements in
            elements.contains { HostedAX.identifier($0) == ConversationActionBar.moreIdentifier }
        }
        XCTAssertTrue(found, host.axDump().joined(separator: "\n"))
    }
    #endif

    func testStepperNamesItsKeysAndIsOffAtTheListsEnd() {
        let stepper = ConversationStepper(previous: nil, next: {})
        XCTAssertNil(stepper.action(.previous))
        XCTAssertNotNil(stepper.action(.next))
        XCTAssertEqual(ConversationStepper.Direction.previous.help, "Previous conversation (K)")
        XCTAssertEqual(ConversationStepper.Direction.next.help, "Next conversation (J)")
        XCTAssertEqual(ConversationStepper.Direction.allCases.map(\.systemImage), ["chevron.up", "chevron.down"])
    }

    #if os(macOS)
    /// The bar's capsules end the header row: triage (Done … Mark Unread), organise (Star … Move)
    /// with ⋯ ending it, then ↑ "3 / 12" ↓; each arrow opens its conversation. Done is the accent
    /// circle, the others the 28 pt tile.
    @MainActor
    func testHeaderGroupsTheBarIntoCapsulesAndArrowsOpenNeighbours() async throws {
        var opened: [String] = []
        var performed: [MailTriageAction] = []
        let header = ConversationHeader(
            subject: "Q4 roadmap review", categoryBadge: nil, bar: .macDefaults,
            back: {}, stepper: ConversationStepper(
                previous: { opened.append("previous") }, next: { opened.append("next") },
                position: ConversationPosition(messageID: "m3", in: (1...12).map { "m\($0)" })
            ),
            moreMenu: { EmptyView() }, perform: { performed.append($0) }
        )
        .environment(\.mailTitleBarInset, 32)
        let host = AcceptanceHost(header, size: NSSize(width: 1_000, height: 140))
        defer { host.close() }
        let found = await host.waitFor(seconds: 4) { elements in
            elements.contains { HostedAX.identifier($0) == "conversation.next" }
        }
        XCTAssertTrue(found, host.axDump().joined(separator: "\n"))
        func frame(_ action: MailTriageAction) throws -> CGRect {
            try host.frame(identifier: ConversationActionBar.accessibilityIdentifier(for: action))
        }
        let more = try host.frame(identifier: ConversationActionBar.moreIdentifier)
        let unread = try frame(.markUnread), star = try frame(.star), move = try frame(.move), label = try frame(.label)
        let previous = try host.frame(identifier: "conversation.previous")
        let capsuleGap = ConversationHeader<EmptyView, EmptyView>.groupSpacing + 4 // two capsules' 2 pt padding
        XCTAssertEqual(star.minX - unread.maxX, capsuleGap, accuracy: 1, "triage and organise are two capsules")
        XCTAssertEqual(move.minX - label.maxX, ConversationHeader<EmptyView, EmptyView>.actionSpacing, accuracy: 1)
        XCTAssertEqual(more.minX - move.maxX, ConversationHeader<EmptyView, EmptyView>.actionSpacing, accuracy: 1, "⋯ ends the last capsule")
        XCTAssertEqual(previous.minX - more.maxX, capsuleGap, accuracy: 1)
        XCTAssertEqual(try frame(.done).width, PlainpostTokens.Metrics.iconButton, accuracy: 1)
        XCTAssertTrue(host.axDump().joined().contains("Conversation 3 of 12"), host.axDump().joined(separator: "\n"))
        try await host.press(identifier: "conversation.previous")
        try await host.press(identifier: "conversation.next")
        try await host.press(identifier: ConversationActionBar.accessibilityIdentifier(for: .done))
        try await host.press(identifier: ConversationActionBar.accessibilityIdentifier(for: .trash))
        XCTAssertEqual(opened, ["previous", "next"])
        XCTAssertEqual(performed, [.done, .trash])
    }
    #endif

    @MainActor
    func testReaderToolbarKeepsOnlyBackAndGlobalActions() {
        #if os(macOS)
        XCTAssertEqual(PlainpostRootView.mailboxToolbarMessageActionIdentifiers, [])
        XCTAssertEqual(
            PlainpostRootView.mailboxToolbarGroupedItemIdentifiers(hasActionableMessage: true),
            [PlainpostRootView.mailboxToolbarGlobalActionIdentifiers]
        )
        XCTAssertFalse(
            PlainpostRootView.mailboxToolbarSpacingPlan(
                isReader: true, hasActionableMessage: true, hasMailboxCluster: true
            ).messageActionsToGlobal
        )
        #endif
    }

    /// "…" offers Move to Important and a Move to Split submenu with every split but the
    /// sender's current one, the same choices ⌘K lists.
    func testHeaderMenuOffersMoveToSplit() {
        let tabs = [
            InboxSplitTab(id: .important, title: "Important", unreadCount: 0),
            InboxSplitTab(id: InboxSplitID("notifications"), title: "Notifications", unreadCount: 0),
            InboxSplitTab(id: InboxSplitID("newsletters"), title: "Newsletters", unreadCount: 0),
        ]
        let open = SenderSplitMoves(tabs: tabs, current: nil)
        XCTAssertTrue(open.offersMoveToImportant)
        XCTAssertEqual(open.splits.map(\.title), ["Notifications", "Newsletters"])
        XCTAssertEqual(SenderSplitMoves.moveToImportantTitle, "Move to Important")
        XCTAssertEqual(SenderSplitMoves.moveToSplitTitle, "Move to Split")

        let pinned = SenderSplitMoves(tabs: tabs, current: .split(InboxSplitID("newsletters")))
        XCTAssertEqual(pinned.splits.map(\.title), ["Notifications"])
        XCTAssertFalse(SenderSplitMoves(tabs: tabs, current: .important).offersMoveToImportant)

        XCTAssertEqual(SenderSplitMoves.toast(address: "news@shop.com", target: nil, title: nil),
                       "news@shop.com: Automatic")
        XCTAssertEqual(SenderSplitMoves.toast(address: "news@shop.com", target: .important, title: nil),
                       "Always Important: news@shop.com")
        XCTAssertEqual(SenderSplitMoves.toast(address: "news@shop.com", target: .split(InboxSplitID("newsletters")),
                                              title: "Newsletters"),
                       "news@shop.com → Newsletters")
    }
}

#if os(macOS)
/// Translates each message after a moment, so the line's progress can be seen.
private struct SlowTranslationHandler: ThreadTranslationHandling {
    let providerID = "stub"
    let modelID = "stub-model"
    let fingerprints: [MessageID: String]

    func cachedTranslation(messageID _: MessageID, targetLanguageID _: String) throws -> MessageTranslationResult? { nil }

    func translate(messageID: MessageID, targetLanguageID: String, targetLanguageName _: String) async throws -> MessageTranslationResult {
        try await Task.sleep(for: .milliseconds(1_500))
        return MessageTranslationResult(
            messageID: messageID,
            renderedBody: RenderedEmailBody(kind: .plainText, safeText: "Translated", blockedRemoteImageURLs: []),
            sourceFingerprint: fingerprints[messageID] ?? "", providerID: providerID, modelID: modelID,
            targetLanguageID: targetLanguageID, wasCached: false
        )
    }
}
#endif

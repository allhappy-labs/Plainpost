import XCTest
import PlainpostCore
import SwiftUI
@_spi(DesignPreview) @testable import PlainpostUI

#if os(macOS)
import AppKit
#endif

/// The reader thread: the reply pill's copy and rule (shared by the Mac pill and the iPhone's),
/// every message in full in one card stack, and on the Mac the pill, where the reader lands, the
/// lazy stack and the header's grid against the cards.
final class ReaderThreadLayoutTests: XCTestCase {
    /// With a draft in the conversation, both apps' pills show it ("Draft" and its first written line) instead of
    /// "Reply to …"; the quoted original and a blank first line don't count as written.
    @MainActor
    func testReplyPillShowsTheConversationsDraft() {
        let none = ReplyPillModel.content(recipientName: "Info", replyGoesToAll: false, draft: nil)
        XCTAssertEqual(none, ReplyPillContent(draftLabel: nil, text: "Reply to Info…"))
        XCTAssertFalse(none.isDraft)

        let server = ThreadDraftModel(
            id: "d1", accountID: AccountID("acc"), to: ["info@gmuer.example"], cc: [], subject: "Re: Recalltermin",
            bodyText: "Guten Tag Frau Laski\n\nDer 09.12.26 passt mir gut.\n\nOn Tue, Info wrote:\n> Sehr geehrter Herr Oleh",
            inReplyTo: "<m1@x>", serverCopy: ServerDraftCopy(mailboxPath: "[Gmail]/Drafts", uid: 7), localDraftID: nil
        )
        let shown = ReplyPillModel.content(recipientName: "Info", replyGoesToAll: false, draft: .server(server))
        XCTAssertEqual(shown, ReplyPillContent(draftLabel: "Draft", text: "Guten Tag Frau Laski"))
        XCTAssertEqual(shown.accessibilityLabel, "Draft: Guten Tag Frau Laski")

        let empty = ThreadDraftModel(
            id: "d2", accountID: AccountID("acc"), to: ["info@gmuer.example"], cc: [], subject: "Re: Recalltermin",
            bodyText: "", inReplyTo: "<m1@x>", serverCopy: ServerDraftCopy(mailboxPath: "Drafts", uid: 8), localDraftID: nil
        )
        XCTAssertEqual(ReplyPillModel.content(recipientName: "Info", replyGoesToAll: false, draft: .server(empty)).text,
                       "To info@gmuer.example")
    }

    func testReplyPillNamesWhoTheReplyGoesTo() {
        XCTAssertEqual(ReplyPillModel.title(recipientName: "Priya Shah", replyGoesToAll: false), "Reply to Priya Shah…")
        XCTAssertEqual(ReplyPillModel.title(recipientName: "Priya Shah", replyGoesToAll: true), "Reply to all…")
        XCTAssertEqual(ReplyPillModel.title(recipientName: "  ", replyGoesToAll: false), "Reply…")
        XCTAssertEqual(ReplyPillModel.title(recipientName: nil, replyGoesToAll: false), "Reply…")

        let plain = ThreadMessageModel(id: "a", sender: "priya@northwind.example", senderDisplayName: "Priya Shah", body: .plainText("Hi"))
        XCTAssertEqual(ReplyPillModel.recipientName(for: plain), "Priya Shah")
        let viaList = ThreadMessageModel(
            id: "b", sender: "priya@northwind.example", senderDisplayName: "Priya Shah",
            replyTo: "team@northwind.example", body: .plainText("Hi")
        )
        XCTAssertEqual(ReplyPillModel.recipientName(for: viaList), "team@northwind.example", "a Reply-To elsewhere is who it goes to")
    }

    func testReplyPillShowsOnlyWhileNoReplyIsOpen() {
        XCTAssertTrue(ReplyPillModel.shows(hasInlineReply: false, canReply: true))
        XCTAssertFalse(ReplyPillModel.shows(hasInlineReply: true, canReply: true), "an open reply (or saved draft) keeps its card")
        XCTAssertFalse(ReplyPillModel.shows(hasInlineReply: false, canReply: false))
    }

    /// Folded rows' short dates: the time today, the day's name within the week, then the date.
    func testCompactDatesNameTheDayOnlyWhenNeeded() throws {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = try XCTUnwrap(TimeZone(identifier: "Europe/Zurich"))
        let locale = Locale(identifier: "en_GB")
        func date(_ day: Int, _ month: Int, _ year: Int, _ hour: Int, _ minute: Int) -> Date {
            calendar.date(from: DateComponents(year: year, month: month, day: day, hour: hour, minute: minute))!
        }
        let now = date(6, 11, 2026, 9, 30) // a Friday
        func compact(_ value: Date) -> String {
            MailTimestampFormatter.compactLabel(for: value, now: now, calendar: calendar, locale: locale)
        }
        func card(_ value: Date) -> String {
            MailTimestampFormatter.cardLabel(for: value, now: now, calendar: calendar, locale: locale)
        }
        XCTAssertEqual(compact(date(6, 11, 2026, 0, 52)), "00:52")
        XCTAssertEqual(compact(date(5, 11, 2026, 19, 52)), "Yesterday 19:52")
        XCTAssertEqual(compact(date(2, 11, 2026, 19, 52)), "Mon 19:52")
        XCTAssertEqual(compact(date(31, 10, 2026, 8, 5)), "Sat 08:05", "six days back is still this week")
        XCTAssertEqual(compact(date(30, 10, 2026, 8, 5)), "30 Oct")
        XCTAssertEqual(compact(date(4, 11, 2025, 8, 5)), "4 Nov 2025")
        XCTAssertEqual(compact(date(7, 11, 2026, 8, 5)), "7 Nov", "a future date names its day")
        XCTAssertEqual(MailTimestampFormatter.compactLabel(for: nil, now: now), "")

        XCTAssertEqual(card(date(6, 11, 2026, 0, 52)), "Today 00:52")
        XCTAssertEqual(card(date(5, 11, 2026, 19, 52)), "Yesterday 19:52")
        XCTAssertEqual(card(date(2, 11, 2026, 19, 52)), "Mon 19:52")
        XCTAssertEqual(card(date(4, 10, 2026, 19, 52)), "4 Oct 19:52")
        XCTAssertTrue(
            MailTimestampFormatter.fullLabel(for: date(6, 11, 2026, 0, 52), calendar: calendar, locale: locale)
                .contains("6 November 2026"),
            "the tooltip keeps the long form"
        )

        // A message without a send time keeps the label it came with.
        let unknown = ThreadMessageModel(id: "x", sender: "a@b.example", dateLabel: "Yesterday at 18:44", body: .plainText(""))
        XCTAssertEqual(unknown.threadDateLabel(now: now), "Yesterday at 18:44")
    }

    /// r5 panel: one thread showed "09:24" on a folded row over "Today 14:24" on the open message.
    /// Every message of a conversation, folded or open, Mac or iPhone, names its day the same way.
    func testAThreadUsesOneTimestampFormat() throws {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = try XCTUnwrap(TimeZone(identifier: "Europe/Zurich"))
        let locale = Locale(identifier: "en_GB")
        func date(_ day: Int, _ month: Int, _ hour: Int, _ minute: Int) -> Date {
            calendar.date(from: DateComponents(year: 2026, month: month, day: day, hour: hour, minute: minute))!
        }
        let now = date(6, 11, 15, 0) // a Friday
        func label(_ value: Date) -> String {
            MailTimestampFormatter.threadLabel(for: value, now: now, calendar: calendar, locale: locale)
        }
        XCTAssertEqual(label(date(6, 11, 9, 24)), "Today 09:24", "an earlier message today names its day too")
        XCTAssertEqual(label(date(6, 11, 14, 24)), "Today 14:24")
        XCTAssertEqual(label(date(5, 11, 23, 20)), "Yesterday 23:20")
        XCTAssertEqual(label(date(2, 11, 9, 24)), "Mon 09:24")
        XCTAssertEqual(label(date(4, 10, 19, 52)), "4 Oct 19:52")
        let message = ThreadMessageModel(
            id: "m", sender: "a@b.example", dateLabel: "", sentAt: date(6, 11, 9, 24), body: .plainText("")
        )
        XCTAssertEqual(message.threadDateLabel(now: now), MailTimestampFormatter.threadLabel(for: message.sentAt, now: now))
    }

    /// The header's second line: each sender once in the order they wrote, "you" for the owner,
    /// three names at most, then the message count.
    func testParticipantsLineNamesWhoWroteAndCountsMessages() {
        func message(_ address: String, _ name: String?) -> ThreadMessageModel {
            ThreadMessageModel(id: UUID().uuidString, sender: address, senderDisplayName: name, body: .plainText(""))
        }
        let own: Set<String> = ["Me@Rivera.example"]
        typealias Line = ConversationParticipantsLine
        XCTAssertNil(Line.text(messages: [], ownAddresses: own))
        XCTAssertEqual(Line.text(messages: [message("priya@northwind.example", "Priya Shah")], ownAddresses: own),
                       "Priya Shah · 1 message")
        XCTAssertEqual(Line.text(messages: [
            message("priya@northwind.example", "Priya Shah"),
            message("sam@rivera.example", "Sam Rivera"),
            message("PRIYA@northwind.example", "Priya"),
        ], ownAddresses: own), "Priya Shah, Sam Rivera · 3 messages", "one person once, by address")
        XCTAssertEqual(Line.text(messages: [
            message("priya@northwind.example", "Priya Shah"),
            message("me@rivera.example", "Marta Rivera"),
        ], ownAddresses: own), "Priya Shah, you · 2 messages")
        XCTAssertEqual(Line.text(messages: [
            message("me@rivera.example", "Marta Rivera"),
            message("priya@northwind.example", "Priya Shah"),
        ], ownAddresses: own), "You, Priya Shah · 2 messages")
        XCTAssertEqual(Line.text(messages: [
            message("a@x.example", "Ana Lee"), message("b@x.example", "Ben Ito"), message("c@x.example", "Cy Park"),
            message("d@x.example", "Dee Moss"), message("e@x.example", "Eli Roy"), message("a@x.example", "Ana Lee"),
        ], ownAddresses: own), "Ana Lee, Ben Ito, Cy Park +2 · 6 messages")
    }

    /// The whole thread is one card: every message, the inline reply right after the message it
    /// answers (last when that message isn't shown), then the reply pill.
    func testThreadStacksIntoOneCardWithTheReplyAfterItsMessage() {
        typealias Stack = ReaderCardStack
        XCTAssertEqual(
            Stack.sections(messageCount: 3, composerAnchorIndex: nil, hasComposer: false, showsReplyPill: true),
            [.message(0), .message(1), .message(2), .replyPill]
        )
        XCTAssertEqual(
            Stack.sections(messageCount: 3, composerAnchorIndex: 2, hasComposer: true, showsReplyPill: false),
            [.message(0), .message(1), .message(2), .composer]
        )
        XCTAssertEqual(
            Stack.sections(messageCount: 3, composerAnchorIndex: 1, hasComposer: true, showsReplyPill: false),
            [.message(0), .message(1), .composer, .message(2)],
            "a reply to an older message sits under it"
        )
        XCTAssertEqual(
            Stack.sections(messageCount: 3, composerAnchorIndex: nil, hasComposer: true, showsReplyPill: false).last,
            .composer, "a reply to a message not shown ends the card"
        )
        XCTAssertEqual(Stack.sections(messageCount: 2, composerAnchorIndex: nil, hasComposer: false, showsReplyPill: true)
            .map(\.id), ["message.0", "message.1", "reply-pill"], "a message keeps its offset's slot")
        XCTAssertEqual(ReaderStackSection.composer.id, InlineComposerSlot.scrollID, "an opening reply scrolls to its section")
        XCTAssertEqual(Stack.edges(at: 0, count: 1), .all)
        XCTAssertEqual(Stack.edges(at: 0, count: 3), ReaderStackEdges(top: true, bottom: false))
        XCTAssertEqual(Stack.edges(at: 1, count: 3), ReaderStackEdges(top: false, bottom: false))
        XCTAssertEqual(Stack.edges(at: 2, count: 3), ReaderStackEdges(top: false, bottom: true))
    }

    #if os(macOS)
    @MainActor
    func testThreadEndsWithAReplyPillThatOpensTheReply() async throws {
        var opened = 0
        let thread = Self.thread()
        let reader = ThreadReaderWorkspace(
            thread: thread, openComposer: {}, selectedMessageID: "m3",
            replyPill: ReplyPillSlot(title: "Reply to Priya Shah…", open: { opened += 1 })
        )
        let host = AcceptanceHost(reader, size: NSSize(width: 1_000, height: 800))
        defer { host.close() }
        let found = await host.waitFor(seconds: 4) { elements in
            elements.contains { HostedAX.identifier($0) == ReplyPillModel.accessibilityIdentifier }
        }
        XCTAssertTrue(found, host.axDump().joined(separator: "\n"))
        let pill = try host.frame(identifier: ReplyPillModel.accessibilityIdentifier)
        XCTAssertEqual(pill.height, MacReplyPill.height, accuracy: 1)
        try await host.press(identifier: ReplyPillModel.accessibilityIdentifier)
        XCTAssertEqual(opened, 1)
    }

    @MainActor
    func testAnOpenReplyKeepsItsCardInsteadOfThePill() async throws {
        let reader = ThreadReaderWorkspace(
            thread: Self.thread(), openComposer: {}, selectedMessageID: "m3",
            inlineComposer: InlineComposerSlot(anchorMessageID: "m3", content: AnyView(
                Text("Draft").accessibilityIdentifier("test.inline-reply")
            )),
            replyPill: ReplyPillSlot(title: "Reply to Priya Shah…", open: {})
        )
        let host = AcceptanceHost(reader, size: NSSize(width: 1_000, height: 800))
        defer { host.close() }
        let found = await host.waitFor(seconds: 4) { elements in
            elements.contains { HostedAX.identifier($0) == "test.inline-reply" }
        }
        XCTAssertTrue(found, host.axDump().joined(separator: "\n"))
        XCTAssertNil(host.element(identifier: ReplyPillModel.accessibilityIdentifier))
    }

    /// Every message shows in full, each its own section of the thread's one card, the reply
    /// pill closing it: no folded rows.
    @MainActor
    func testEveryMessageShowsInFullInOneCard() async throws {
        let reader = ThreadReaderWorkspace(
            thread: Self.thread(), openComposer: {}, selectedMessageID: "m1",
            replyPill: ReplyPillSlot(title: "Reply to Priya Shah…", open: {})
        )
        let host = AcceptanceHost(reader, size: NSSize(width: 1_000, height: 1_100))
        defer { host.close() }
        let found = await host.waitFor(seconds: 4) { elements in
            elements.contains { HostedAX.identifier($0) == ReplyPillModel.accessibilityIdentifier }
        }
        XCTAssertTrue(found, host.axDump().joined(separator: "\n"))
        XCTAssertEqual(host.views().filter { $0.identifier?.rawValue == "reader-message-panel" }.count, 5, "every message is open")
        for body in ["The Q4 roadmap draft is in the doc", "Search stays", "Final version goes out Friday"] {
            XCTAssertTrue(host.axDump().contains { $0.contains(body) }, "\(body) shows")
        }
        let stacks = host.views().filter { $0.identifier?.rawValue == "reader-card-stack" }
        XCTAssertEqual(stacks.count, 1, "one card for the whole thread")
        let stack = try XCTUnwrap(stacks.first)
        let stackFrame = host.window.convertToScreen(stack.convert(stack.bounds, to: nil))
        let pill = try host.frame(identifier: ReplyPillModel.accessibilityIdentifier)
        // AX frames are in screen points, y up: the card's bottom is its minY.
        XCTAssertEqual(pill.minY, stackFrame.minY, accuracy: 1, "the reply pill closes it")
        XCTAssertEqual(pill.minX, stackFrame.minX, accuracy: 1)
        XCTAssertEqual(pill.maxX, stackFrame.maxX, accuracy: 1)
    }

    /// The stack is lazy: a long thread builds only the messages around where it lands (the
    /// newest), so it neither renders nor reads the large body of every message at once.
    @MainActor
    func testALongThreadBuildsOnlyTheMessagesInView() async throws {
        let messages = (0..<60).map { index in
            Self.message("l\(index)", index.isMultiple(of: 2) ? "Priya Shah" : "Sam Rivera",
                         index.isMultiple(of: 2) ? "priya@northwind.example" : "sam@rivera.example",
                         "Yesterday at 18:44", (1...12).map { "Line \($0) of message \(index)." }.joined(separator: "\n"))
        }
        let thread = ThreadDetailModel(
            subject: "A long thread", participants: [], summaryStatus: "", actionItems: [], availableActions: [], messages: messages
        )
        let reader = ThreadReaderWorkspace(
            thread: thread, openComposer: {}, selectedMessageID: "l59",
            messageMenu: MessageMenuProvider(
                entries: { _ in MessageMenuModel.entries(for: MessageActionContext(otherRecipientCount: 0)) },
                perform: { _, _ in }
            )
        )
        let host = AcceptanceHost(reader, size: NSSize(width: 1_000, height: 800))
        defer { host.close() }
        let landed = await host.waitFor(seconds: 4) { elements in
            elements.contains { HostedAX.identifier($0) == "conversation.message.menu.l59" }
        }
        XCTAssertTrue(landed, "the reader lands on the newest: \(host.axDump().joined(separator: "\n"))")
        let built = host.views().filter { $0.identifier?.rawValue == "reader-message-panel" }.count
        XCTAssertGreaterThan(built, 0)
        XCTAssertLessThan(built, 20, "only the messages near the newest are built")
        XCTAssertNil(host.element(identifier: "conversation.message.menu.l0"), "the oldest isn't built")
    }

    /// The subject starts on the cards' text; Back's glyph starts and the last action's glyph
    /// ends on the cards' edges, on one row.
    @MainActor
    func testHeaderSitsOnTheCardsGrid() async throws {
        let view = VStack(spacing: 0) {
            ConversationHeader(
                subject: "Q4 roadmap review", categoryBadge: MailCategoryBadge(label: "People"),
                bar: .macDefaults, back: {},
                moreMenu: { EmptyView() }, perform: { _ in }
            )
            .environment(\.mailTitleBarInset, 32)
            // The oldest picked: the reader stays at the top.
            ThreadReaderWorkspace(thread: Self.thread(), openComposer: {}, selectedMessageID: "m1", showsSubjectHeader: false)
        }
        let host = AcceptanceHost(view, size: NSSize(width: 1_300, height: 800))
        defer { host.close() }
        let found = await host.waitFor(seconds: 4) { elements in
            elements.contains { HostedAX.identifier($0) == "mailbox.reader.subject" }
                && elements.contains { HostedAX.identifier($0) == "conversation.message.sender" }
        }
        XCTAssertTrue(found, host.axDump().joined(separator: "\n"))
        let card = try XCTUnwrap(host.views().first { $0.identifier?.rawValue == "reader-message-panel" })
        let cardFrame = host.window.convertToScreen(card.convert(card.bounds, to: nil))
        let subject = try host.frame(identifier: "mailbox.reader.subject")
        let more = try host.frame(identifier: ConversationActionBar.moreIdentifier)
        let back = try host.frame(identifier: "mailbox.reader.back-to-list")
        let stack = try XCTUnwrap(host.views().first { $0.identifier?.rawValue == "reader-card-stack" })
        let stackFrame = host.window.convertToScreen(stack.convert(stack.bounds, to: nil))
        XCTAssertEqual(subject.minX, cardFrame.minX + PlainpostTokens.Shell.readerCardPadding, accuracy: 1, "subject on the card text")
        // r6 panel: the glyphs, not their 28 pt tiles, sit on the card's edges.
        let inset = PlainpostTokens.Metrics.iconButton / 2 - PlainpostTokens.Metrics.iconGlyph / 2
        XCTAssertEqual(more.maxX + 2, cardFrame.maxX, accuracy: 1, "the last capsule (2 pt around ⋯) ends on the cards' edge")
        XCTAssertEqual(back.minX + inset, cardFrame.minX, accuracy: 1, "Back's glyph starts on the cards' edge")
        XCTAssertEqual(back.midY, more.midY, accuracy: 1, "Back and the actions share one row")
        XCTAssertEqual(stackFrame.minX, cardFrame.minX, accuracy: 1, "each message is card width")
        XCTAssertEqual(stackFrame.maxX, cardFrame.maxX, accuracy: 1)
    }

    /// Under the subject, 6 pt down, the participants line (with the tag after it); the first
    /// card 20 pt under that line.
    @MainActor
    func testHeaderNamesParticipantsAndSitsTightOnTheFirstCard() async throws {
        let thread = Self.thread()
        let view = VStack(spacing: 0) {
            ConversationHeader(
                subject: "Q4 roadmap review", categoryBadge: MailCategoryBadge(label: "People"),
                participants: ConversationParticipantsLine.text(messages: thread.messages, ownAddresses: []),
                bar: .macDefaults, back: {},
                moreMenu: { EmptyView() }, perform: { _ in }
            )
            .environment(\.mailTitleBarInset, 32)
            ThreadReaderWorkspace(thread: thread, openComposer: {}, selectedMessageID: "m1", showsSubjectHeader: false)
            Spacer(minLength: 0)
        }
        let host = AcceptanceHost(view, size: NSSize(width: 1_300, height: 800))
        defer { host.close() }
        let found = await host.waitFor(seconds: 4) { elements in
            elements.contains { HostedAX.identifier($0) == ConversationParticipantsLine.accessibilityIdentifier }
                && elements.contains { HostedAX.identifier($0) == "conversation.message.sender" }
        }
        XCTAssertTrue(found, host.axDump().joined(separator: "\n"))
        let subject = try host.frame(identifier: "mailbox.reader.subject")
        let line = try host.frame(identifier: ConversationParticipantsLine.accessibilityIdentifier)
        let stack = try XCTUnwrap(host.views().first { $0.identifier?.rawValue == "reader-card-stack" })
        let folded = host.window.convertToScreen(stack.convert(stack.bounds, to: nil))
        // AX frames are in screen points with y up, so a gap down the page is the upper
        // element's minY less the lower one's maxY.
        XCTAssertEqual(line.minX, subject.minX, accuracy: 1, "the line starts under the subject")
        XCTAssertEqual(subject.minY - line.maxY, 6, accuracy: 3, "6 pt under the subject")
        // The tag (18 pt) is a little taller than the 12 pt line it sits beside.
        XCTAssertEqual(line.minY - folded.maxY, 20, accuracy: 4, "the first card 20 pt down")
    }

    /// Off-screen renders for the design loop, light and dark. Runs only with
    /// `PLAINPOST_READER_SNAPSHOT_DIR` set to where the PNGs go.
    @MainActor
    func testRenderReaderSnapshots() async throws {
        guard let path = ProcessInfo.processInfo.environment["PLAINPOST_READER_SNAPSHOT_DIR"], !path.isEmpty else {
            throw XCTSkip("Set PLAINPOST_READER_SNAPSHOT_DIR to render the reader snapshots.")
        }
        let directory = URL(fileURLWithPath: path, isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        for dark in [false, true] {
            for (name, thread, selected) in [("short", Self.shortThread(), "s3"), ("long", Self.thread(), "m3")] {
                let view = VStack(spacing: 0) {
                    ConversationHeader(
                        subject: thread.subject, categoryBadge: MailCategoryBadge(label: "People"),
                        participants: ConversationParticipantsLine.text(messages: thread.messages, ownAddresses: []),
                        bar: .macDefaults, back: {},
                        moreMenu: { EmptyView() }, perform: { _ in }
                    )
                    .environment(\.mailTitleBarInset, 32)
                    ThreadReaderWorkspace(
                        thread: thread, openComposer: {}, selectedMessageID: selected, showsSubjectHeader: false,
                        replyPill: ReplyPillSlot(title: "Reply to Priya Shah…", open: {})
                    )
                }
                .background(PlainpostTokens.Palette.canvas)
                try await render(view, size: CGSize(width: 1_388, height: 860), dark: dark,
                                 to: directory.appendingPathComponent("reader-\(name)-\(dark ? "dark" : "light").png"))
            }
        }
    }

    @MainActor
    private func render<V: View>(_ view: V, size: CGSize, dark: Bool, to url: URL) async throws {
        let hosting = NSHostingView(rootView: view
            .frame(width: size.width, height: size.height)
            .environment(\.colorScheme, dark ? .dark : .light))
        hosting.frame = NSRect(origin: .zero, size: size)
        let window = NSWindow(contentRect: NSRect(origin: NSPoint(x: -30_000, y: -30_000), size: size),
                              styleMask: [.borderless], backing: .buffered, defer: false)
        window.isReleasedWhenClosed = false
        window.appearance = NSAppearance(named: dark ? .darkAqua : .aqua)
        hosting.appearance = NSAppearance(named: dark ? .darkAqua : .aqua)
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
        try XCTUnwrap(bitmap.representation(using: .png, properties: [:])).write(to: url)
        print("snapshot: \(url.path)")
    }
    #endif

    private static func message(_ id: String, _ name: String, _ address: String, _ date: String, _ body: String) -> ThreadMessageModel {
        ThreadMessageModel(id: id, sender: address, senderDisplayName: name, dateLabel: date, sentAt: sentAt(date),
                           body: .plainText(body), to: ["me@rivera.example"])
    }

    /// "Yesterday at 18:44" as a date, so the rows show the short forms they would.
    private static func sentAt(_ label: String) -> Date? {
        let parts = label.components(separatedBy: " at ")
        guard parts.count == 2 else { return nil }
        let time = parts[1].split(separator: ":").compactMap { Int($0) }
        let calendar = Calendar.current
        let day = calendar.startOfDay(for: Date()).addingTimeInterval(parts[0] == "Yesterday" ? -86_400 : 0)
        return calendar.date(bySettingHour: time[0], minute: time[1], second: 0, of: day)
    }

    /// Five read messages, the newest last.
    static func thread() -> ThreadDetailModel {
        ThreadDetailModel(
            subject: "Q4 roadmap review", participants: ["Priya Shah", "Sam Rivera"], summaryStatus: "", actionItems: [],
            availableActions: [],
            messages: [
                message("m1", "Priya Shah", "priya@northwind.example", "Yesterday at 18:44",
                        "Hi all, The Q4 roadmap draft is in the doc. Please leave comments by Thursday."),
                message("m2", "Sam Rivera", "sam@rivera.example", "Yesterday at 19:44",
                        "Left comments on the sync section. The offline work should move to Q1."),
                message("m4", "Jordan Lee", "jordan@northwind.example", "Yesterday at 21:02",
                        "+1 to moving offline to Q1. Can we keep search in Q4?"),
                message("m5", "Sam Rivera", "sam@rivera.example", "Yesterday at 22:10",
                        "Search stays. I'll update the doc tonight."),
                message("m3", "Priya Shah", "priya@northwind.example", "Yesterday at 23:44",
                        "Agreed, moved it. Final version goes out Friday."),
            ]
        )
    }

    /// The design capture's short thread: three messages.
    static func shortThread() -> ThreadDetailModel {
        ThreadDetailModel(
            subject: "Q4 roadmap review", participants: ["Priya Shah", "Sam Rivera"], summaryStatus: "", actionItems: [],
            availableActions: [],
            messages: [
                message("s1", "Priya Shah", "priya@northwind.example", "Yesterday at 18:44",
                        "Hi all, The Q4 roadmap draft is in the doc. Please leave comments by Thursday."),
                message("s2", "Sam Rivera", "sam@rivera.example", "Yesterday at 19:44",
                        "Left comments on the sync section. The offline work should move to Q1."),
                message("s3", "Priya Shah", "priya@northwind.example", "Today at 00:52",
                        "Agreed, moved it. Final version goes out Friday."),
            ]
        )
    }
}

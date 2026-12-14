import ParleyCore
import PlainpostAgent
import PlainpostCore
@testable import PlainpostUI
import SwiftUI
import XCTest

@MainActor
final class AgentChatViewTests: XCTestCase {
    func testMessagesBlockRowsOpenTheirMessage() {
        var opened: [String] = []
        let view = MailMessagesBlockView(
            block: MailMessagesBlock(title: "Needs a reply", rows: [.init(id: "m1", sender: "Anna", subject: "Venue", date: nil, unread: true)]),
            open: { opened.append($0) }
        )
        view.openRow("m1")
        XCTAssertEqual(opened, ["m1"])
    }

    /// A reply's sources start as one line; other message lists show their rows.
    func testOnlyAReplysSourcesStartCollapsed() {
        let row = MailMessagesBlock.Row(id: "m1", sender: "Anna", subject: "Venue", date: nil, unread: true)
        XCTAssertTrue(MailMessagesBlockView(block: MailMessagesBlock(title: "Sources", rows: [row], numbered: true), open: { _ in }).isCollapsible)
        XCTAssertFalse(MailMessagesBlockView(block: MailMessagesBlock(title: "Unread", rows: [row]), open: { _ in }).isCollapsible)
    }

    func testSessionAttachesTheRuntimeBackendOnce() {
        var made = 0
        let session = MailSession.make(makeAgentBackend: { _ in made += 1; return FakeMailAgentBackend() }, agentChatStore: .temporary(for: self))
        session.attachAgentChat()
        session.attachAgentChat()
        XCTAssertEqual(made, 1)
    }

    /// The empty chat's sparkle is a quiet secondary glyph, not the accent (r8 panel: it was
    /// the only saturated mark on the screen).
    func testEmptyStateSparkleIsSecondaryGrey() {
        XCTAssertEqual(AgentChatEmptyState.sparkleStyle, PlainpostTokens.Palette.secondaryText)
        XCTAssertNotEqual(AgentChatEmptyState.sparkleStyle, PlainpostTokens.Palette.accent)
        XCTAssertLessThanOrEqual(AgentChatEmptyState.sparkleSize, 18)
    }

    func testAgentChatViewRenders() {
        let model = AgentChatModel(title: "Ask Mail", makeModel: { .failure(.notConfigured(.openRouter)) }, store: .temporary(for: self))
        let renderer = ImageRenderer(content: AgentChatView(model: model, close: {}).frame(width: 380, height: 700))
        XCTAssertNotNil(renderer.cgImage)
    }

    /// New chat and Close are the same fixed-size circle, whatever their icon's own shape.
    func testHeaderButtonsAreTheSameFixedSize() throws {
        func size(_ button: AgentChatHeaderButton) throws -> CGSize {
            let renderer = ImageRenderer(content: button)
            renderer.scale = 1
            let image = try XCTUnwrap(renderer.cgImage)
            return CGSize(width: image.width, height: image.height)
        }
        let newChat = try size(AgentChatHeaderButton(systemImage: "square.and.pencil", label: "New chat") {})
        let close = try size(AgentChatHeaderButton(systemImage: "xmark", label: "Close") {})
        let side = AgentChatHeaderButton.size
        XCTAssertEqual(newChat, CGSize(width: side, height: side))
        XCTAssertEqual(close, CGSize(width: side, height: side))
    }

    /// Closing Ask Mail stops it as closing the conversation chat does: the iPhone sheet's
    /// dismiss, and the Mac inspector closing or showing the conversation chat instead.
    func testClosingAskMailStopsItInBothHosts() throws {
        func source(_ path: String) throws -> String {
            try String(contentsOfFile: #filePath.replacingOccurrences(of: "Tests/PlainpostUITests/Agent/AgentChatViewTests.swift",
                                                                     with: "Sources/PlainpostUI/" + path), encoding: .utf8)
        }
        let shell = try source("Mobile/MobileMailShell.swift")
        XCTAssertTrue(shell.contains("isPresented: $isAskMailPresented, onDismiss: { session.agentChat.stop(); session.agentChat.closeSource() }"))
        XCTAssertTrue(shell.contains("MobileAgentChatSheetContent("), "Ask Mail uses the shared chat-sheet host")
        let host = try source("Mobile/MobileAgentChatSheetContent.swift")
        XCTAssertTrue(host.contains("chat.presentsSourcesOverChat = true"), "iPhone opens sources over the chat")
        XCTAssertTrue(host.contains("await chat.refreshSourceRows()"), "each time the chat appears, moved rows say so")
        XCTAssertFalse(host.contains(".accessibilityIdentifier("),
                       "an identifier on a container hides the chat's and the reader's own from UI tests")
        let root = try source("PlainpostRootView.swift")
        XCTAssertTrue(root.contains("isAIInspectorPresented && inspectorSlot == .askMail"))
        XCTAssertTrue(root.contains("if !shows { session.agentChat.stop() }"))
    }

    /// Both iPhone chat sheets are the same host, so the reader, Show in Mailbox and Compose
    /// from the reader behave the same in each. The ✦ chat no longer closes itself to compose.
    func testBothIPhoneChatSheetsShareOneHost() throws {
        let screen = try String(contentsOfFile: #filePath.replacingOccurrences(
            of: "Tests/PlainpostUITests/Agent/AgentChatViewTests.swift",
            with: "Sources/PlainpostUI/Mobile/MobileConversationScreen.swift"), encoding: .utf8)
        XCTAssertTrue(screen.contains("MobileAgentChatSheetContent("))
        XCTAssertTrue(screen.contains("session.conversationChat.showSourceInMailbox"))
        XCTAssertFalse(screen.contains("routeAgentDrafts"), "drafts open Compose over the ✦ chat, as over Ask Mail")
        XCTAssertFalse(screen.contains("closeAIPaneThenCompose"))
    }

    #if os(macOS)
    /// The panel's width stays where the user can still read it, and room is left for the mail.
    func testAskMailPanelWidthStaysInRange() {
        XCTAssertEqual(AskMailPanelLayout.clamped(100), 300)
        XCTAssertEqual(AskMailPanelLayout.clamped(420), 420)
        XCTAssertEqual(AskMailPanelLayout.clamped(2_000), 560)
        XCTAssertTrue(AskMailPanelLayout.widthRange.contains(AskMailPanelLayout.defaultWidth))
    }
    #endif

    /// Ask Mail shows what the agent is doing, step by step.
    func testAskMailShowsToolSteps() {
        XCTAssertTrue(AgentChatView.showsToolSteps)
    }
}

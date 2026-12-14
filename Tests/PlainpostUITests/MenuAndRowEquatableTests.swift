import XCTest
import PlainpostCore
import SwiftUI
@testable import PlainpostUI

final class MenuAndRowEquatableTests: XCTestCase {
    func testMailRowContentEquatableTracksVisibleFields() {
        let base = MailRowContent(
            title: "Priya Shah",
            count: 2,
            date: "10:15",
            isUnread: true,
            isFlagged: false,
            reminder: nil,
            marker: MailRowContent.Marker(title: "Draft", identifier: "row.draft"),
            subject: "Venue deposit",
            preview: "Can we send the deposit by Friday?",
            note: MailRowContent.Note(text: "Waiting for Sync Node", systemImage: "clock", identifier: "row.note"),
            labelTitles: ["Work"],
            isWaitingForNode: false,
            accountLabel: "Work",
            icons: [MailRowContent.Icon(systemImage: "paperclip", label: "Attachment")],
            categoryLabel: "Important",
            signalLabels: ["High priority"]
        )
        var copy = base
        XCTAssertEqual(base, copy)

        copy.isUnread = false
        XCTAssertNotEqual(base, copy)

        copy = base
        copy.marker?.title = "Not Sent"
        XCTAssertNotEqual(base, copy)

        copy = base
        copy.note?.text = "Failed to send"
        XCTAssertNotEqual(base, copy)

        copy = base
        copy.labelTitles = ["Work", "Finance"]
        XCTAssertNotEqual(base, copy)
    }

    @MainActor
    func testMessageActionsMenuEquatableIgnoresClosureIdentity() {
        let entries = [
            MessageMenuEntry(
                id: "reply",
                title: "Reply",
                systemImage: "arrowshape.turn.up.left",
                group: .respond,
                action: .reply
            )
        ]
        var callsA = 0
        var callsB = 0
        let first = MessageActionsMenu(messageID: "msg-1", entries: entries, perform: { _ in callsA += 1 })
        let second = MessageActionsMenu(messageID: "msg-1", entries: entries, perform: { _ in callsB += 1 })
        let differentID = MessageActionsMenu(messageID: "msg-2", entries: entries, perform: { _ in callsB += 1 })

        XCTAssertEqual(first, second)
        XCTAssertNotEqual(first, differentID)
        XCTAssertEqual(callsA + callsB, 0)
    }

    func testComposeActionsMenuStateEquatable() {
        let base = ComposeActionsMenuState(
            offersRemindMe: true,
            hasFollowUp: false,
            enablesScheduleButtons: true,
            offersSendLater: true,
            offersSendAndDone: false,
            canSendSeparately: false,
            hasTemplates: true,
            isSnippetsOpen: false,
            isSendScheduled: false,
            hasFormat: true,
            hasPickPhotos: true,
            hasTakePhoto: true,
            isAttachDisabled: false,
            isWorking: false
        )
        var changed = base
        XCTAssertEqual(base, changed)

        changed.isSnippetsOpen = true
        XCTAssertNotEqual(base, changed)

        changed = base
        changed.isWorking = true
        XCTAssertNotEqual(base, changed)
    }

    #if os(macOS)
    @MainActor
    func testMacConversationMoreMenuContentEquatableIgnoresClosureIdentity() {
        let state = MacConversationMoreMenuState(
            messageID: "msg-1",
            canReply: true,
            offersReplyAll: false,
            showsDraftReplyWithAI: true,
            allowsDraftReplyWithAI: true,
            overflow: [],
            senderIsMuted: false,
            offersUnsubscribe: true,
            senderSplitMoves: SenderSplitMoves(tabs: [], current: nil)
        )
        let a = MacConversationMoreMenuContent(
            state: state,
            reply: { _ in },
            replyAll: { _ in },
            forward: { _ in },
            newEvent: { _ in },
            draftReplyWithAI: { _ in },
            performAction: { _, _ in },
            toggleMuteSender: { _ in },
            beginUnsubscribe: { _ in },
            moveSenderToSplit: { _, _ in },
            customizeActions: {}
        )
        let b = MacConversationMoreMenuContent(
            state: state,
            reply: { _ in },
            replyAll: { _ in },
            forward: { _ in },
            newEvent: { _ in },
            draftReplyWithAI: { _ in },
            performAction: { _, _ in },
            toggleMuteSender: { _ in },
            beginUnsubscribe: { _ in },
            moveSenderToSplit: { _, _ in },
            customizeActions: {}
        )
        let differentState = MacConversationMoreMenuState(
            messageID: "msg-1",
            canReply: false,
            offersReplyAll: false,
            showsDraftReplyWithAI: true,
            allowsDraftReplyWithAI: true,
            overflow: [],
            senderIsMuted: false,
            offersUnsubscribe: true,
            senderSplitMoves: SenderSplitMoves(tabs: [], current: nil)
        )
        let c = MacConversationMoreMenuContent(
            state: differentState,
            reply: { _ in },
            replyAll: { _ in },
            forward: { _ in },
            newEvent: { _ in },
            draftReplyWithAI: { _ in },
            performAction: { _, _ in },
            toggleMuteSender: { _ in },
            beginUnsubscribe: { _ in },
            moveSenderToSplit: { _, _ in },
            customizeActions: {}
        )

        XCTAssertEqual(a, b)
        XCTAssertNotEqual(a, c)
    }
    #endif
}

import PlainpostCore
@testable import PlainpostUI
import XCTest

/// A conversation as a mail row, shared by the iPhone's row, the Mac's SwiftUI row and its
/// painter: one Draft or Auto Draft choice, and one VoiceOver value for both apps.
@MainActor
final class MailRowContentConversationTests: XCTestCase {
    private func row(unread: Bool = true, reminder: Bool = false) throws -> MessageRowModel {
        var message = MailboxListMessage(
            id: MessageID("m1"), threadID: ThreadID("t1"), from: EmailAddress("maria@x.example"),
            subject: "Plan", preview: "See you Friday", smartCategory: .personal, isSeen: !unread
        )
        if reminder { message.returnedReminderAt = Date(timeIntervalSince1970: 1_000) }
        return try XCTUnwrap(MessageRowModel.threadedRows(from: [message]).first)
    }

    /// Draft wins over Auto Draft; neither when the conversation has no draft. The painter draws
    /// only a row without either.
    func testTheDraftMarkerChoice() throws {
        let row = try row()
        XCTAssertEqual(MailRowContent.draftMarker(for: row, replyDraftKeys: ["t1"], autoDraftKeys: ["t1"])?.title, "Draft")
        XCTAssertEqual(MailRowContent.draftMarker(for: row, replyDraftKeys: ["t1"], autoDraftKeys: [])?.identifier, "mailbox.row.draft")
        let auto = MailRowContent.draftMarker(for: row, replyDraftKeys: [], autoDraftKeys: ["t1"])
        XCTAssertEqual(auto?.title, "Auto Draft")
        XCTAssertEqual(auto?.identifier, "mailbox.row.autoDraft")
        XCTAssertNil(MailRowContent.draftMarker(for: row, replyDraftKeys: [], autoDraftKeys: []))
        XCTAssertEqual(MailRowContent.conversation(row, replyDraftKeys: [], autoDraftKeys: ["t1"]).marker?.title, "Auto Draft")
        #if os(macOS)
        XCTAssertTrue(MacMailRowNativePainter.canDraw(row, widthClass: .wide, ticking: false, replyDraftKeys: [], autoDraftKeys: []))
        XCTAssertFalse(MacMailRowNativePainter.canDraw(row, widthClass: .wide, ticking: false, replyDraftKeys: [], autoDraftKeys: ["t1"]))
        #endif
    }

    /// One value on both apps: read state, Starred, Reminder, the marker, the category, the
    /// labels, the date and the preview, in that order; Selected only for the Mac's focused row.
    func testOneVoiceOverValueForBothApps() throws {
        let row = try row(reminder: true).replacing(isFlagged: true).replacing(labelTitles: ["Work"])
        let content = MailRowContent.conversation(row, replyDraftKeys: ["t1"], autoDraftKeys: [])
        XCTAssertEqual(content.title, "Maria", "the sender, never the raw address")
        XCTAssertEqual(
            content.accessibilityValue,
            ["Unread", "Starred", "Reminder", "Draft", row.categoryLabel, "Work", row.dateLabel, "See you Friday"]
                .filter { !$0.isEmpty }.joined(separator: ", ")
        )
        XCTAssertTrue(content.accessibilityValue(selected: true).contains("Draft, Selected"))
        let read = MailRowContent.conversation(try self.row(unread: false), replyDraftKeys: [], autoDraftKeys: [])
        XCTAssertTrue(read.accessibilityValue.hasPrefix("Read"))
        XCTAssertFalse(read.accessibilityValue.contains("Starred"))
        XCTAssertFalse(read.accessibilityValue.contains("Draft"))
        // The Mac's list reads the same value.
        #if os(macOS)
        let presentation = MessageRowPersistentAccessibilityPresentation.resolve(
            row: row, senderIdentity: MailSenderIdentity(sender: row.sender, displayName: row.senderDisplayName), selected: false,
            replyDraftKeys: ["t1"], autoDraftKeys: []
        )
        XCTAssertEqual(presentation.value, content.accessibilityValue)
        #endif
    }
}

import XCTest
import SwiftUI
#if os(macOS)
import AppKit
#endif
@testable import PlainpostUI
import PlainpostMailClassifier

final class MailboxListLayoutTests: XCTestCase {
    func testWidthClassChangesAtExactlyNineHundredPoints() {
        XCTAssertEqual(MailboxListWidthClass.resolve(availableWidth: 899), .narrow)
        XCTAssertEqual(MailboxListWidthClass.resolve(availableWidth: 900), .wide)
    }

    #if os(macOS)
    func testApprovedLedgerMetricsAreStable() {
        #if os(macOS)
        // The Mac's wide row: a 6pt read dot in a 12pt gutter, no avatar, a fixed 128pt sender
        // column and 16pt to the subject, 38pt rows.
        XCTAssertEqual(MailboxListMetrics.wide.rowMinimumHeight, 38)
        XCTAssertEqual(MailboxListMetrics.wide.senderColumnWidth, 128)
        XCTAssertEqual(MailboxListMetrics.wide.senderMinimumWidth, 128, "the sender column never shrinks: subjects align")
        XCTAssertEqual(MailboxListMetrics.senderSubjectGap, 16)
        // Every subject starts on one x: the dot's gutter, the sender column, the gap.
        XCTAssertEqual(MailboxListMetrics.wide.contentColumnOrigin, 12 + 4 + 128 + 16)
        // Every preview ends on one x: a fixed chip slot 8pt before the star and time.
        XCTAssertEqual(MailboxListMetrics.chipSlotWidth, 168)
        XCTAssertEqual(MailboxListMetrics.chipSlotGap, 8)
        #endif
        XCTAssertTrue(MailboxListMetrics.showsReadDot)
        XCTAssertEqual(MailboxListMetrics.unreadDotDiameter, 6)
        XCTAssertEqual(MailboxListMetrics.unreadGutterWidth, 12)
        XCTAssertEqual(MailboxListMetrics.narrow.rowMinimumHeight, 54)
        XCTAssertNil(MailboxListMetrics.narrow.senderColumnWidth)
        XCTAssertNil(MailboxListMetrics.narrow.senderMinimumWidth)
        XCTAssertEqual(MailboxListMetrics.horizontalPadding, 12)
        XCTAssertEqual(MailboxListMetrics.contentSpacing, 10)
        XCTAssertEqual(MailboxListMetrics.narrowLineSpacing, 4)
        XCTAssertEqual(MailboxListMetrics.subjectPreviewSpacing, 11, "10–12 pt between subject and preview")
        XCTAssertEqual(MailboxListMetrics.trailingTextGap, 16, "the preview runs to 16 pt before the trailing cluster")
        XCTAssertEqual(MailboxListMetrics.quickActionSpacing, 4)
    }
    #endif

    #if os(macOS)
    /// Read state shows in the type: unread sender and subject in full primary, read ones
    /// clearly dimmer (the sender a step under the subject), the preview under both.
    func testReadAndUnreadRowsDifferByColourAndWeight() throws {
        func alpha(_ color: Color, dark: Bool) throws -> CGFloat {
            let appearance = try XCTUnwrap(NSAppearance(named: dark ? .darkAqua : .aqua))
            var value: CGFloat = 0
            appearance.performAsCurrentDrawingAppearance {
                value = (NSColor(color).usingColorSpace(.sRGB) ?? .clear).alphaComponent
            }
            return value
        }
        for dark in [true, false] {
            let unread = try alpha(MailboxRowStyle.senderColor(unread: true), dark: dark)
            let readSender = try alpha(MailboxRowStyle.senderColor(unread: false), dark: dark)
            let readSubject = try alpha(MailboxRowStyle.subjectColor(unread: false), dark: dark)
            let preview = try alpha(MailboxRowStyle.previewColor(unread: true), dark: dark)
            XCTAssertEqual(try alpha(MailboxRowStyle.subjectColor(unread: true), dark: dark), unread)
            XCTAssertGreaterThanOrEqual(unread, 0.90, "unread at 90–100%")
            XCTAssertEqual(readSender, dark ? 0.64 : 0.55, accuracy: 0.02, "read sender ~62–70% white, ~55% black")
            XCTAssertEqual(readSubject, dark ? 0.67 : 0.58, accuracy: 0.02)
            XCTAssertLessThan(readSender / unread, 0.70, "read is obviously dimmer than unread")
            XCTAssertLessThan(preview, readSender - 0.12, "the preview stays a clear third step")
            XCTAssertEqual(try alpha(MailboxRowStyle.previewColor(unread: false), dark: dark), preview)
        }
        XCTAssertEqual(MailboxRowStyle.senderWeight(unread: true), .semibold)
        XCTAssertEqual(MailboxRowStyle.senderWeight(unread: false), .regular)
        XCTAssertEqual(MailboxRowStyle.subjectWeight(unread: true), .regular)
        XCTAssertEqual(MailboxRowStyle.subjectWeight(unread: false), .regular)
    }
    #endif

    #if os(macOS)
    func testLedgerRowsUseFixedApprovedHeightsForNativeListSizing() {
        XCTAssertEqual(MailboxListMetrics.wide.fixedRowHeight, 38)
        XCTAssertEqual(MailboxListMetrics.narrow.fixedRowHeight, 54)
    }

    /// A wide window's rows stop at 1080 pt, so the time sits near the text; narrower lists
    /// use their full width.
    func testWideRowsStopAtTheMaximumRowWidth() {
        XCTAssertEqual(MailboxListMetrics.rowWidthCapInset(rowsWidth: 1_370), 290)
        XCTAssertEqual(MailboxListMetrics.rowWidthCapInset(rowsWidth: 1_370.6), 290, "whole points")
        XCTAssertEqual(MailboxListMetrics.rowWidthCapInset(rowsWidth: 1_080), 0)
        XCTAssertEqual(MailboxListMetrics.rowWidthCapInset(rowsWidth: 1_030), 0)
        XCTAssertEqual(MailboxListMetrics.rowWidthCapInset(rowsWidth: .greatestFiniteMagnitude), 0, "before the list is measured")
        // The drawer open beside the list: the rows run on to 16 pt from the window's edge.
        XCTAssertEqual(MailboxListMetrics.rowWidthCapInset(rowsWidth: 1_208, uncapped: true), 7)
        XCTAssertEqual(MailboxListMetrics.rowWidthCapInset(rowsWidth: 900, uncapped: true), 7)
    }

    /// Every date header after the first has the same air above it, and less below, so it
    /// belongs to the rows under it.
    func testDateHeadersHaveEvenSpacing() {
        XCTAssertLessThanOrEqual(MailListDateHeaderMetrics.spaceAbove, 16)
        XCTAssertLessThan(MailListDateHeaderMetrics.spaceBelow, MailListDateHeaderMetrics.spaceAbove)
        XCTAssertLessThanOrEqual(abs(MailListDateHeaderMetrics.spaceAbove - MailListDateHeaderMetrics.firstSpaceAbove), 2)
    }
    #endif

    func testTheActionsReplaceTheStateLanesInTheSameSlot() {
        let metadata = MailboxRowTrailingSlotPresentation.resolve(showsQuickActions: false)
        let quickActions = MailboxRowTrailingSlotPresentation.resolve(showsQuickActions: true)

        XCTAssertEqual(metadata.content, .metadata)
        XCTAssertEqual(quickActions.content, .quickActions)
        XCTAssertTrue(metadata.showsStateLanes)
        XCTAssertFalse(quickActions.showsStateLanes, "the actions take the star's, reminder's and time's place")
        XCTAssertEqual(MailboxListMetrics.quickActionCount, 3)
        XCTAssertEqual(MailboxRowHoverActions.all, [.done, .snooze, .star])
        // The slot is the same width either way, so the row's text never moves.
        XCTAssertEqual(MailboxListMetrics.trailingActionSlotWidth, MailboxRowStyle.stateLanesWidth)
        XCTAssertEqual(MailboxListMetrics.trailingActionSlotWidth, 72)
    }

    func testSelectionAloneShowsTheRestingStateNotTheActions() {
        XCTAssertFalse(MailMessageListRow.resolveShowsQuickActions(hovered: false, hasQuickActionFocus: false))
        XCTAssertTrue(MailMessageListRow.resolveShowsQuickActions(hovered: true, hasQuickActionFocus: false))
        XCTAssertTrue(MailMessageListRow.resolveShowsQuickActions(hovered: false, hasQuickActionFocus: true),
                      "keyboard focus in the actions keeps them")
    }

    func testWideSenderKeepsReferenceAlignmentButContractsBeforeSubjectPreview() {
        XCTAssertLessThan(
            MailboxRowLayoutPriority.sender,
            MailboxRowLayoutPriority.subjectAndPreview
        )
        XCTAssertLessThan(
            MailboxRowLayoutPriority.subjectAndPreview,
            MailboxRowLayoutPriority.trailingMetadata
        )
    }

    private func headerRow(id: String, isUnread: Bool) -> MessageRowModel {
        MessageRowModel(
            id: id,
            sender: "sender@example.com",
            subject: id,
            preview: id,
            category: .personal,
            categoryLabel: "Personal",
            isUnread: isUnread,
            isPinned: false,
            dateLabel: "",
            actions: MessageRowActionModel.defaultActions(isUnread: isUnread)
        )
    }

    func testMailboxHeaderPresentationCountsTheListedConversations() {
        let rows = [
            headerRow(id: "read", isUnread: false),
            headerRow(id: "unread", isUnread: true),
        ]

        XCTAssertEqual(
            MailboxHeaderPresentation.make(title: "Smart Inbox", availableRows: rows),
            MailboxHeaderPresentation(
                title: "Smart Inbox",
                conversationCountLabel: "2 conversations",
                conversationCount: 2
            )
        )
    }

    func testKeyboardSelectionMovesWithoutWrapping() {
        let ids = ["a", "b", "c"]
        XCTAssertEqual(
            MailboxRowKeyboardNavigation.nextID(
                current: "b",
                direction: .down,
                orderedIDs: ids
            ),
            "c"
        )
        XCTAssertEqual(
            MailboxRowKeyboardNavigation.nextID(
                current: "a",
                direction: .up,
                orderedIDs: ids
            ),
            "a"
        )
        XCTAssertEqual(
            MailboxRowKeyboardNavigation.nextID(
                current: nil,
                direction: .down,
                orderedIDs: ids
            ),
            "a"
        )
    }

    func testScrollItemsCaptureOrdinaryAndUnreadCardSections() {
        XCTAssertEqual(
            MailboxScrollItemFactory.flat(messageIDs: ["a", "b"]),
            [
                .init(id: "message-a", sectionID: .mailbox),
                .init(id: "message-b", sectionID: .mailbox),
            ]
        )
    }

}

import XCTest
@testable import PlainpostCore
@testable import PlainpostUI

@MainActor
final class RemindersModelTests: XCTestCase {
    private let account = AccountID("acc")
    private let base = Date(timeIntervalSince1970: 1_792_400_000)

    private func reminder(_ id: String, hours: Double, mode: ReminderMode) -> SnoozedRow {
        SnoozedRow(jobID: id, accountID: account, messageID: MessageID("m-\(id)"), subject: id, sender: "Ada",
                   wakeAt: base.addingTimeInterval(hours * 3600), mode: mode)
    }

    private func followUp(_ id: String, hours: Double, due: Bool) -> FollowUpRow {
        FollowUpRow(jobID: id, accountID: account, followUpID: id, draftID: DraftID(id), recipients: "Anna", subject: id,
                    to: ["anna@example.test"], alerts: true, dueAt: base.addingTimeInterval(hours * 3600), isDue: due)
    }

    private func ids(_ items: [RemindersModel.Item]) -> [String] { items.map(\.id) }

    // MARK: J and K

    private func keyed() -> RemindersModel {
        let subject = RemindersModel(snoozed: nil, scheduled: nil, hasNodeAccount: { true })
        subject.rowsForKeys = { [self] in
            RemindersModel.sections(
                reminders: [reminder("back", hours: 1, mode: .standard), reminder("wait", hours: 2, mode: .ifNoReply)],
                dueFollowUps: [followUp("due", hours: -1, due: true)], pendingFollowUps: []
            )
        }
        return subject
    }

    func testJKWalkTheRowsAcrossSectionsAndStopAtTheEnds() {
        let subject = keyed()
        XCTAssertNil(subject.focusedItemID)
        subject.moveFocus(down: true)
        XCTAssertEqual(subject.focusedItemID, "back", "starts at the first")
        subject.moveFocus(down: true)
        XCTAssertEqual(subject.focusedItemID, "wait", "into Waiting for reply")
        subject.moveFocus(down: true)
        XCTAssertEqual(subject.focusedItemID, "due")
        subject.moveFocus(down: true)
        XCTAssertEqual(subject.focusedItemID, "due", "stops at the end")
        subject.moveFocus(down: false)
        XCTAssertEqual(subject.focusedItemID, "wait")
        subject.moveFocus(down: false)
        subject.moveFocus(down: false)
        XCTAssertEqual(subject.focusedItemID, "back", "stops at the top")
    }

    func testAFocusedRowThatLeftStartsAgainAtTheFirst() {
        let subject = keyed()
        subject.moveFocus(down: true)
        subject.rowsForKeys = { [self] in
            RemindersModel.sections(reminders: [reminder("other", hours: 1, mode: .standard)], dueFollowUps: [], pendingFollowUps: [])
        }
        XCTAssertNil(subject.focusedItem, "it left")
        subject.moveFocus(down: false)
        XCTAssertEqual(subject.focusedItem?.id, "other")
    }

    func testComingBackHoldsStandardAndRegardless() throws {
        let sections = RemindersModel.sections(
            reminders: [reminder("late", hours: 5, mode: .regardless), reminder("soon", hours: 1, mode: .standard), reminder("wait", hours: 2, mode: .ifNoReply)],
            dueFollowUps: [], pendingFollowUps: []
        )
        XCTAssertEqual(sections.map(\.0), [.comingBack, .waitingForReply])
        XCTAssertEqual(ids(sections[0].1), ["soon", "late"])
        XCTAssertEqual(RemindersModel.Section.comingBack.title, "Coming back")
        XCTAssertEqual(RemindersModel.Section.waitingForReply.title, "Waiting for reply")
    }

    func testWaitingForReplyHoldsIfNoReplyThenFollowUpsDueFirst() throws {
        let sections = RemindersModel.sections(
            reminders: [reminder("r2", hours: 9, mode: .ifNoReply), reminder("r1", hours: 3, mode: .ifNoReply)],
            dueFollowUps: [followUp("due", hours: -2, due: true)],
            pendingFollowUps: [followUp("p2", hours: 8, due: false), followUp("p1", hours: 4, due: false)]
        )
        XCTAssertEqual(sections.map(\.0), [.waitingForReply], "nothing is coming back, so that section isn't listed")
        XCTAssertEqual(ids(sections[0].1), ["r1", "r2", "due", "p1", "p2"])
    }

    func testCountsLiveRemindersAndDueFollowUps() {
        XCTAssertEqual(RemindersModel.count(
            reminders: [reminder("a", hours: 1, mode: .standard), reminder("b", hours: 1, mode: .ifNoReply)],
            dueFollowUps: [followUp("due", hours: -1, due: true)]
        ), 3, "a follow-up still waiting for its time isn't counted")
    }

    func testShowsNeedsSyncWithoutNodeAccount() {
        var hasNode = false
        let model = RemindersModel(snoozed: nil, scheduled: nil, hasNodeAccount: { hasNode })
        XCTAssertTrue(model.showsNeedsSync)
        hasNode = true
        XCTAssertFalse(model.showsNeedsSync)
        XCTAssertTrue(model.sections.isEmpty)
        XCTAssertEqual(model.count, 0)
    }

    /// Change Time reopens the picker on that conversation, as "Comes back …".
    func testChangeTimeAsksThePickerForTheRowsConversation() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let model = SnoozedMailModel(
            scheduling: scheduling, gate: FakeSyncNodeFeatureGate([.snooze: .available]), accounts: { [account] in [account] },
            target: { id, account in SnoozeTarget(messageID: id, accountID: account, subject: "Plans", sender: "Ada") }
        )
        let row = reminder("r", hours: 1, mode: .regardless)
        model.requestChangeTime(row, anchors: [.row("reminder.r")])
        XCTAssertEqual(model.requestedTargets.map(\.messageID), [row.messageID])
        XCTAssertEqual(model.requestedAnchors, [.row("reminder.r")])
    }

    /// As a mailbox's date groups: an empty section isn't listed; no list at all is the empty state.
    func testAnEmptySectionIsNotListed() {
        let sections = RemindersModel.sections(reminders: [reminder("other", hours: 1, mode: .standard)], dueFollowUps: [], pendingFollowUps: [])
        XCTAssertEqual(sections.map(\.0), [.comingBack])
        XCTAssertTrue(RemindersModel.sections(reminders: [], dueFollowUps: [], pendingFollowUps: []).isEmpty)
    }

    /// A conversation opened from Reminders: the drawer stays on Reminders, Back goes there, and
    /// going anywhere else forgets it.
    func testReminderOriginKeepsTheDrawerAndBackGoesThere() {
        let session = MailSession.make(accountForMessage: { _ in nil })
        session.mailbox.selectedDestination = .reminders
        session.openFromReminders(MessageID("m1"))
        XCTAssertEqual(session.mailbox.selectedDestination, .allInboxes, "the reader lives in the mail area")
        XCTAssertEqual(session.mailbox.readerOrigin, .reminders)
        session.mailbox.returnToList()
        XCTAssertEqual(session.mailbox.selectedDestination, .reminders)
        XCTAssertNil(session.mailbox.readerOrigin)

        session.openFromReminders(MessageID("m1"))
        session.mailbox.selectedDestination = .drafts
        XCTAssertNil(session.mailbox.readerOrigin)
    }

    // MARK: One list body

    /// A follow-up's actions read the same on both apps: Remind Again and Dismiss once due,
    /// Change Time and Remove Reminder while it waits; the empty hint names the shell's way in.
    func testFollowUpActionTitlesAndEmptyHintAreShared() {
        XCTAssertEqual(followUp("a", hours: -1, due: true).remindAgainTitle, "Remind Again")
        XCTAssertEqual(followUp("a", hours: -1, due: true).removeTitle, "Dismiss")
        XCTAssertEqual(followUp("b", hours: 2, due: false).remindAgainTitle, "Change Time")
        XCTAssertEqual(followUp("b", hours: 2, due: false).removeTitle, "Remove Reminder")
        #if os(iOS)
        XCTAssertEqual(RemindersCopy.emptyHint, "Swipe right on a conversation to bring it back later.")
        #else
        XCTAssertEqual(RemindersCopy.emptyHint, "Hit H on a conversation to bring it back later.")
        #endif
    }

    /// The sources hold one Reminders list and one Agent Approvals list: each app's screen hands
    /// in only its row.
    func testBothAppsUseTheSharedListBodies() throws {
        let root = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent()
            .deletingLastPathComponent().deletingLastPathComponent().appendingPathComponent("Sources/PlainpostUI")
        func source(_ path: String) throws -> String { try String(contentsOf: root.appendingPathComponent(path), encoding: .utf8) }
        for path in ["Mobile/MobileRemindersScreen.swift", "Scheduling/RemindersMailboxView.swift"] {
            let text = try source(path)
            XCTAssertTrue(text.contains("RemindersListBody(model: model, open: open"), path)
            XCTAssertTrue(text.contains("RemindersNeedsSyncView("), path)
            XCTAssertFalse(text.contains("\"reminders.empty\""), path)
            XCTAssertFalse(text.contains("\"Remind Again\""), path)
        }
        for path in ["Mobile/MobileApprovalsScreens.swift", "PlainpostNativeViews.swift"] {
            let text = try source(path)
            XCTAssertTrue(text.contains("ApprovalsListBody("), path)
            XCTAssertFalse(text.contains("ApprovalsCopy.emptyMessage"), path)
        }
    }
}


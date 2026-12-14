import PlainpostCore
import SwiftUI
@_spi(DesignPreview) @testable import PlainpostUI
import XCTest

/// The mail list pieces the iPhone and the Mac share: a row's label chips, the special lists'
/// rows, the drawer's entries (Not Sent), the selection bar's plan, and a label change's Undo.
@MainActor
final class MailListParityTests: XCTestCase {
    // MARK: Label chips

    func testChipsShowTwoLabelsAndCountTheRest() {
        let chips = MailRowLabelChips(["Work", "Receipts", "Travel", "Family"])
        XCTAssertEqual(chips.shown, ["Work", "Receipts"])
        XCTAssertEqual(chips.overflowText, "+2")
        XCTAssertEqual(chips.all.count, 4, "accessibility sizes show every one")
        XCTAssertNil(MailRowLabelChips(["Work", "Receipts"]).overflowText)
        XCTAssertTrue(MailRowLabelChips([]).isEmpty)
    }

    /// The Mac's fixed chip slot shows the first that fits: two chips and "+N", one and "+N",
    /// then "+N" alone.
    func testChipsFallBackToFewerChipsAndALargerCount() {
        let chips = MailRowLabelChips(["Work", "Receipts", "Travel"])
        XCTAssertEqual(chips.fallbacks.map(\.shown), [["Work", "Receipts"], ["Work"], []])
        XCTAssertEqual(chips.fallbacks.map(\.overflowText), ["+1", "+2", "+3"])
        let one = MailRowLabelChips(["Work"])
        XCTAssertEqual(one.fallbacks.map(\.shown), [["Work"], []])
        XCTAssertEqual(one.fallbacks.map(\.overflowText), [nil, "+1"])
        XCTAssertEqual(MailRowLabelChips([]).fallbacks.count, 1)
    }

    func testAChipKeepsItsHueAndALongTitleIsCut() {
        XCTAssertEqual(MailRowLabelChips.tintIndex("Work"), MailRowLabelChips.tintIndex("work"), "case doesn't change the hue")
        // The drawer's dot and the row's chip share one hue (`MailLabelTint`).
        XCTAssertEqual(MailRowLabelChips.tint("Work"), MailLabelTint.color(for: "Work"))
        XCTAssertEqual(MailRowLabelChips.chipTitle("Work"), "Work")
        let long = MailRowLabelChips.chipTitle("Quarterly planning and budget reviews")
        XCTAssertEqual(long.count, MailRowLabelChips.titleLimit)
        XCTAssertTrue(long.hasSuffix("…"))
    }

    /// Both apps' rows read the thread's labels from the shared row model, Pinned left out.
    func testRowsCarryTheThreadsLabelsWithoutPinned() {
        let row = MessageRowModel(
            id: "m", sender: "ada@example.com", subject: "Plans", preview: "", category: .personal, categoryLabel: "Personal",
            isUnread: false, isPinned: false, dateLabel: "", actions: []
        ).replacing(labelTitles: ["Work", "Pinned", "work", "Travel"])
        XCTAssertEqual(row.labelTitles, ["Work", "Travel"])
    }

    // MARK: Special lists' rows

    private func draft(to: [String], names: [String: String] = [:]) -> Draft {
        Draft(
            id: DraftID("drf_row"), accountID: AccountID("acc"), from: EmailAddress("me@example.com"),
            to: to.map { EmailAddress($0) }, cc: [], bcc: [], subject: "Plans", bodyPlain: "See you Friday.\n> quoted",
            createdBy: "local-user", aiGenerated: false, sourceThreadID: nil, recipientNames: names
        )
    }

    /// A Drafts row names its recipients, never raw addresses.
    func testADraftRowNamesItsRecipients() {
        let content = MailRowContent.draft(draft(to: ["ada@example.com"], names: ["ada@example.com": "Ada Lovelace"]), problem: nil)
        XCTAssertEqual(content.title, "Ada Lovelace")
        XCTAssertEqual(content.marker?.title, "Draft")
        XCTAssertEqual(content.subject, "Plans")
        XCTAssertEqual(content.preview, "See you Friday.")
        XCTAssertNil(content.accountLabel)
        XCTAssertEqual(MailRowContent.draft(draft(to: []), problem: nil, accountLabel: "work@example.com").accountLabel, "work@example.com")
        XCTAssertEqual(MailRowContent.draft(draft(to: []), problem: nil).title, "No Recipients")
    }

    func testANotSentDraftSaysWhy() throws {
        let content = MailRowContent.draft(draft(to: ["ada@example.com"]), problem: .notSent(reason: "The server said no"))
        let note = try XCTUnwrap(content.note)
        XCTAssertTrue(note.text.hasPrefix(DraftSendProblem.notSent(reason: "The server said no").title))
        XCTAssertEqual(note.identifier, "draft.send-problem")
    }

    func testScheduledAndRemindersRowsReadLikeMail() {
        let scheduled = ScheduledSendRow(
            jobID: "job", accountID: AccountID("acc"), draftID: DraftID("drf"), recipients: "Ada Lovelace <ada@example.com>",
            subject: "", dueAt: Date(timeIntervalSince1970: 1_792_400_000), isSending: false, canEdit: true, isConfirmed: false
        )
        let row = MailRowContent.scheduled(scheduled, time: "Tomorrow 8:00")
        XCTAssertEqual(row.marker?.title, "Scheduled")
        XCTAssertEqual(row.subject, "(No subject)")
        XCTAssertEqual(row.date, "Tomorrow 8:00")
        XCTAssertNotNil(row.note, "a copy the Node hasn't confirmed says so")
        XCTAssertEqual(row.title, "Ada Lovelace")
    }

    /// Scheduled and follow-up rows name their recipients as drafts do (`MailSenderDisplay`): the
    /// name where there is one, the bare address otherwise, never the raw `Name <address>` form.
    func testScheduledAndFollowUpTitlesNameTheRecipients() {
        let scheduled = ScheduledSendRow(
            jobID: "job", accountID: AccountID("acc"), draftID: DraftID("drf"),
            recipients: "Ada Lovelace <ada@example.com>, grace.hopper@example.com",
            subject: "Plans", dueAt: Date(timeIntervalSince1970: 1_792_400_000), isSending: false, canEdit: true, isConfirmed: true
        )
        let names = MailRowContent.scheduled(scheduled, time: "8:00").title
        XCTAssertEqual(names, "Ada Lovelace, " + MailSenderDisplay.name(displayName: nil, address: "grace.hopper@example.com"))
        XCTAssertFalse(names.contains("<"), "no raw header form: \(names)")

        let followUp = FollowUpRow(jobID: "f", accountID: AccountID("acc"), followUpID: "f", draftID: DraftID("f"),
                                   recipients: "\"Berg, Anna\" <anna.berg@example.test>, li@example.test", subject: "", to: ["anna.berg@example.test"],
                                   alerts: true, dueAt: Date(timeIntervalSince1970: 1_792_400_000), isDue: true)
        let row = MailRowContent.followUp(followUp, time: "Today", isUnopenable: false)
        XCTAssertEqual(row.title, "Berg, Anna, li@example.test")
        XCTAssertEqual(row.marker?.title, "No Reply")
        XCTAssertEqual(row.date, "Today")
        XCTAssertEqual(MailRowContent.recipientNames(""), "No Recipients")
    }

    /// Approvals keep their lock and paperclip, and a failed send reads in red.
    func testApprovalRowsCarryTheirIconsAndAFailedStatus() throws {
        let pending = ApprovalQueueItemModel(id: "a", agentName: "Helper", subject: "Quote", recipientSummary: "ada@example.com",
                                             riskFlags: ["external_recipient"], hasAttachments: true, requiresAuthentication: true,
                                             status: "pending")
        let row = MailRowContent.approval(pending)
        XCTAssertEqual(row.icons.map(\.systemImage), ["lock.shield", "paperclip"])
        XCTAssertEqual(row.date, "", "no time for a request made before expiry existed")
        XCTAssertEqual(row.note?.text, "External recipient")
        XCTAssertEqual(row.preview, "Requested by Helper")

        let failed = ApprovalQueueItemModel(id: "b", agentName: "Helper", subject: "", recipientSummary: "", riskFlags: [],
                                            hasAttachments: false, status: "failed")
        let failedRow = MailRowContent.approval(failed)
        let note = try XCTUnwrap(failedRow.note)
        XCTAssertEqual(note.text, "Failed")
        XCTAssertEqual(note.tint, .red)
        XCTAssertEqual(note.identifier, "approval.failed")
        XCTAssertTrue(failedRow.icons.isEmpty)
        XCTAssertEqual(failedRow.title, "No Recipients")
        XCTAssertEqual(failedRow.subject, "(No subject)")
    }

    // MARK: Drawer entries

    func testBothDrawersListTheSameEntriesAndNotSentOnlyWhileADraftDidntGo() {
        XCTAssertFalse(MailDrawerEntry.entries(notSentCount: 0, showsScheduled: true).contains(.notSent))
        let entries = MailDrawerEntry.entries(notSentCount: 2, showsScheduled: false)
        XCTAssertEqual(entries, [.inbox, .starred, .drafts, .notSent, .sent, .done, .reminders, .muted, .spam, .trash])
        XCTAssertTrue(MailDrawerEntry.notSent.isAlert)
        XCTAssertEqual(MailDrawerEntry.notSent.title, "Not Sent")
        let phone = MobileDrawerModel(.init(notSentCount: 2)).mailboxes
        XCTAssertEqual(phone.first { $0.id == "notSent" }?.count, 2)
    }

    private var oneAccount: [MailboxAccountSection] {
        let account = Account(id: AccountID("a1"), displayName: "Home", email: EmailAddress("a1@example.com"),
                              imapHost: "imap.example.com", smtpHost: "smtp.example.com")
        return MailboxDirectoryModel.sections(
            accounts: [account],
            mailboxes: [("INBOX", "\\Inbox"), ("Drafts", "\\Drafts"), ("Sent", "\\Sent")].map { path, use in
                Mailbox(id: MailboxID("a1-\(path)"), accountID: account.id, name: path, path: path, specialUse: use)
            },
            unreadCounts: [:]
        )
    }

    func testTheMacDrawerShowsNotSentInRedAfterDrafts() throws {
        for scope in [MailAccountScope.all, .account(AccountID("a1"))] {
            let sections = MailDrawerModel.sections(
                scope: scope, accounts: oneAccount, unreadCounts: SidebarUnreadCounts(total: 0),
                showsSmartInbox: false, showsNodeMailboxes: false, notSentCount: 3
            )
            let rows = try XCTUnwrap(sections.first { $0.id == "mailboxes" }?.rows)
            let index = try XCTUnwrap(rows.firstIndex { $0.item == .notSent })
            XCTAssertEqual(rows[index - 1].title, "Drafts")
            XCTAssertEqual(rows[index].count, 3)
            XCTAssertTrue(rows[index].isAlert)
            XCTAssertEqual(rows[index].title, "Not Sent")
            XCTAssertEqual(MailDrawerModel.scope(scope, showing: .notSent, in: sections), scope, "Not Sent keeps the scope")
        }
        let none = MailDrawerModel.sections(
            scope: .all, accounts: oneAccount, unreadCounts: SidebarUnreadCounts(total: 0),
            showsSmartInbox: false, showsNodeMailboxes: false
        )
        XCTAssertFalse(none.flatMap(\.rows).contains { $0.item == .notSent })
        XCTAssertEqual(MailDrawerModel.scope(.account(AccountID("a1")), showing: .notSent, in: none), .account(AccountID("a1")))
    }

    // MARK: Selection bar

    private func selectionRow(_ id: String, account: String = "a", role: MailboxFolder.Role? = nil, starred: Bool = false) -> MailSelectionPlan.Row {
        MailSelectionPlan.Row(id: id, accountID: AccountID(account), context: MailActionContext(
            isUnread: false, isFlagged: starred, allowsMutations: true, offersPermanentDelete: true,
            folderRole: role, primaryRemoval: .archive
        ))
    }

    /// The Mac's bar takes its buttons from the iPhone's plan: Not done in the Done view.
    func testTheMacBarOffersNotDoneInTheDoneView() {
        let done = MailSelectionPlan(listRole: .archive, rows: [selectionRow("d1", role: .archive)])
        let bar = MailSelectionBarModel(count: 1, allStarred: false, actions: done.actions)
        XCTAssertEqual(bar.actions, [.notDone, .remindMe, .star, .label, .move, .trash])
        XCTAssertEqual(done.notDoneIDs, ["d1"])
        XCTAssertEqual(MailSelectionAction.notDone.keys, "⇧E")
        XCTAssertEqual(MailSelectionAction.notDone.identifier, "mail.selection.notDone")
        let twoAccounts = MailSelectionPlan(listRole: nil, rows: [selectionRow("a1"), selectionRow("b1", account: "b")])
        XCTAssertEqual(twoAccounts.actions, [.done, .remindMe, .star, .trash], "labels and folders are per account")
        XCTAssertFalse(MailSelectionPlan(listRole: .trash, rows: [selectionRow("t1", role: .trash)]).actions.contains(.trash))
    }

    /// Star reads Unstar on both apps' bars once every chosen conversation is starred.
    func testStarReadsUnstarOnBothBarsWhenAllAreStarred() {
        let starred = MailSelectionPlan(listRole: nil, rows: [selectionRow("a", starred: true), selectionRow("b", starred: true)])
        XCTAssertTrue(starred.allStarred)
        XCTAssertEqual(starred.title(for: .star), "Unstar")
        XCTAssertEqual(starred.systemImage(for: .star), "star.slash")
        XCTAssertEqual(starred.starAction, .unflag)
        XCTAssertEqual(MailSelectionBarModel(count: 2, plan: starred).title(for: .star), "Unstar")

        let mixed = MailSelectionPlan(listRole: nil, rows: [selectionRow("a", starred: true), selectionRow("b")])
        XCTAssertEqual(mixed.title(for: .star), "Star")
        XCTAssertEqual(mixed.starAction, .flag)
        XCTAssertEqual(MailSelectionBarModel(count: 2, plan: mixed).title(for: .star), "Star")
        XCTAssertFalse(MailSelectionPlan(listRole: nil, rows: []).allStarred, "nothing chosen reads Star")
        XCTAssertEqual(starred.title(for: .done), MailSelectionAction.done.title)
    }

    // MARK: Label Undo

    /// A label tap over several conversations (the iPhone's sheet, the Mac's palette over a
    /// selection, a Mac row menu) writes only where the label isn't already that way, returns
    /// only what took, once it has, and its Undo puts back only those.
    func testALabelToggleChangesAndUndoesOnlyWhatTook() async throws {
        XCTAssertEqual(MailLabelChange(labelID: "work", title: "Work", selected: true, changed: ["b"]).toastTitle, "Labeled Work")
        XCTAssertEqual(MailLabelChange(labelID: "work", title: "Work", selected: false, changed: ["a"]).toastTitle, "Removed Work")

        let store = LabelStore(owned: ["a"], failing: ["c"])
        let labels = MessageLabelActions(loadItems: { id in try await store.items(id.rawValue) }, mutate: { labelID, id, selected in
            try await store.set(labelID, on: id.rawValue, selected)
        })
        labels.transitionMailboxSurface(to: "smartInbox")
        let ids = ["a", "b", "c"]
        let loading = Task { await labels.runAppearanceTasks(messageIDs: ids) }
        defer { loading.cancel() }
        for _ in 0..<400 where !MailLabelBatch.isReady(ids.map(labels.menuContent(for:))) || ids.contains(where: {
            labels.menuItems(for: $0).isEmpty
        }) {
            try await Task.sleep(for: .milliseconds(5))
        }
        XCTAssertTrue(labels.isEffectivelySelected("work", on: "a"), "every conversation's labels load at once")
        XCTAssertFalse(labels.isEffectivelySelected("work", on: "b"))

        let toggled = await labels.toggle(labelID: "work", title: "Work", on: true, messageIDs: ids)
        let change = try XCTUnwrap(toggled)
        XCTAssertEqual(change.changed, ["b"], "a had it; c's write failed")
        XCTAssertTrue(change.selected)
        let writes = await store.writes
        XCTAssertEqual(Set(writes), ["work:b:true", "work:c:true"], "no write for a, which had it")
        let ownedNow = await store.owned
        XCTAssertTrue(ownedNow.contains("b"), "the change is in before it's returned, so Undo is recorded after it")
        let none = await labels.toggle(labelID: "work", title: "Work", on: true, messageIDs: ["a", "b"])
        XCTAssertNil(none, "nothing to change, nothing to undo")

        // A host kind on the session's ledger (A6): its toast, and Z when it is the newest entry.
        let ledger = UndoLedger(transport: nil)
        labels.undoLedger = ledger
        let id = try XCTUnwrap(MailLabelUndo.offer(change, labels: labels))
        XCTAssertEqual(ledger.toast?.model.title, "Labeled Work")
        XCTAssertEqual(ledger.toast?.id, id)
        XCTAssertEqual(ledger.newestOpen()?.hostKind, .labels)
        XCTAssertTrue(ledger.undoNewest())
        XCTAssertNil(ledger.toast)
        for _ in 0..<400 where await store.writes.count < 3 { try await Task.sleep(for: .milliseconds(5)) }
        let undone = await store.writes.dropFirst(2)
        XCTAssertEqual(Array(undone), ["work:b:false"], "Undo puts back only b")
        for _ in 0..<400 where ledger.entries.first?.state != .undone { await Task.yield() }
        XCTAssertEqual(ledger.entries.first?.state, .undone)
        XCTAssertFalse(ledger.canUndo)
    }

    /// The Mac's label palette leaves its last change's Undo when it closes, as the iPhone's sheet does.
    func testTheMacPaletteOffersUndoWhenItCloses() {
        let ledger = UndoLedger(transport: nil)
        let labels = MessageLabelActions.preview()
        labels.undoLedger = ledger
        let palette = MessageLabelCommandCenterViewModel()
        palette.open(context: .init(messageID: "m1", sender: "Ada", subject: "Plans"))
        palette.record(MailLabelChange(labelID: "work", title: "Work", selected: true, changed: ["m1"]), labels: labels)
        XCTAssertNil(ledger.toast, "not while the palette is open")
        palette.close()
        XCTAssertEqual(ledger.toast?.model.title, "Labeled Work")
        ledger.dismissToast()
        palette.open(context: .init(messageID: "m1", sender: "Ada", subject: "Plans"))
        palette.close()
        XCTAssertNil(ledger.toast, "a palette that changed nothing leaves nothing")
        XCTAssertEqual(ledger.entries.count, 1)
    }
}

/// One label ("work") per conversation, owned by the user where `owned` says; writes to
/// `failing` throw.
private actor LabelStore {
    private(set) var owned: Set<String>
    private(set) var writes: [String] = []
    private let failing: Set<String>

    init(owned: Set<String>, failing: Set<String>) {
        self.owned = owned
        self.failing = failing
    }

    struct Refused: Error {}

    func items(_ id: String) throws -> [MessageLabelMenuItem] {
        [MessageLabelMenuItem(
            label: try .validated(id: "work", title: "Work", description: "", isSmartInboxEnabled: false, scope: .allAccounts),
            sources: owned.contains(id) ? [.user] : [], isExcluded: false, ruleNames: [:]
        )]
    }

    func set(_ labelID: String, on id: String, _ selected: Bool) throws {
        writes.append("\(labelID):\(id):\(selected)")
        guard !failing.contains(id) else { throw Refused() }
        if selected { owned.insert(id) } else { owned.remove(id) }
    }
}

import Foundation
import PlainpostCore
import PlainpostTestSupport
@testable import PlainpostDB
@testable import PlainpostUI
import XCTest

/// Settings › Inbox › Splits: Important fixed first, each split's source line, removal,
/// reordering, "Also show in Important", and a filter that can't be read.
@MainActor
final class InboxSettingsPageTests: XCTestCase {
    private let account = AccountID("acc")
    private let notifications = InboxSplitID("notifications")
    private let newsletters = InboxSplitID("newsletters")
    private let updates = InboxSplitID("updates")

    private func makeStore() throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("inbox-settings")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.cacheAccounts([Account(
            id: account, displayName: "Me", email: EmailAddress("me@example.com"),
            imapHost: "imap.example.com", smtpHost: "smtp.example.com"
        )])
        return store
    }

    private func loaded(_ store: SQLiteMailStore) async -> InboxSplitsModel {
        let suite = "inbox-settings-page-\(UUID().uuidString)"
        addTeardownBlock { UserDefaults().removePersistentDomain(forName: suite) }
        let model = InboxSplitsModel(store: store, defaults: UserDefaults(suiteName: suite)!)
        await model.load(accountFilter: .all)
        return model
    }

    private func filter(_ id: String, _ title: String, _ criteria: [InboxSplitFilterCriterion], position: Double = 0) -> InboxSplit {
        InboxSplit(id: InboxSplitID(id), title: title, source: .filter(criteria), position: position,
                   alsoShowInImportant: false, updatedAt: Date())
    }

    func testImportantIsFirstAndFixed() async throws {
        let model = await loaded(try makeStore())
        let rows = InboxSettingsSplitRow.rows(splits: model.splits, labels: [])
        XCTAssertEqual(rows.first?.id, .important)
        XCTAssertEqual(rows.first?.title, "Important")
        XCTAssertEqual(rows.first?.detail, "Always first")
        XCTAssertEqual(rows.first?.isFixed, true)
        XCTAssertEqual(rows.dropFirst().map(\.isFixed), [false, false, false])
        XCTAssertEqual(rows.map(\.id), [.important, notifications, newsletters, updates])
    }

    func testSourceLines() throws {
        let label = try MailLabelDefinition.validated(
            id: "work", title: "Work", description: "Work mail", isSmartInboxEnabled: true, scope: .allAccounts
        )
        let splits = [
            InboxSplitCatalog.defaults[1],
            InboxSplit(id: InboxSplitID("label.work"), title: "Work things", source: .label(id: "work"), position: 4,
                       alsoShowInImportant: true, updatedAt: Date()),
            filter("filter.anna", "Anna", [.init(field: .sender, value: "anna@x.com")], position: 5),
            filter("filter.acme", "Acme", [.init(field: .domain, value: "acme.com")], position: 6),
            filter("filter.many", "Many", [
                .init(field: .sender, value: "a@x.com"), .init(field: .subjectContains, value: "hi"),
                .init(field: .label, value: "work"),
            ], position: 7),
        ]
        let rows = InboxSettingsSplitRow.rows(splits: splits, labels: [label])
        XCTAssertEqual(rows.map(\.detail), [
            "Always first",
            "Category: Newsletters",
            "Label: Work",
            "Filter: from anna@x.com",
            "Filter: from anyone at acme.com",
            "Filter: 3 conditions",
        ])
        XCTAssertEqual(rows.map(\.isEditable), [false, false, false, true, true, true], "only filters open the editor")
        XCTAssertEqual(rows[2].alsoShowInImportant, true)
        XCTAssertEqual(InboxSettingsSplitRow.rows(splits: [splits[1]], labels: [])[1].detail, "Label: Work things",
                       "a label not on this device shows the split's title")
    }

    /// All's row: fixed (no Also show in Important, Edit, Remove or drag), and its switch shows
    /// or hides the tab.
    func testAllRowIsFixedAndItsSwitchShowsOrHidesTheTab() async throws {
        let row = InboxSettingsSplitRow.all
        XCTAssertEqual(row.id, .all)
        XCTAssertEqual(row.title, "All")
        XCTAssertEqual(row.detail, "Your whole Inbox")
        XCTAssertTrue(row.isFixed)
        XCTAssertFalse(row.isEditable)
        XCTAssertNil(row.removal)
        XCTAssertFalse(InboxSettingsSplitRow.rows(splits: [], labels: []).contains { $0.id == .all },
                       "the split rows are Important and the stored splits; All has its own row")
        let model = await loaded(try makeStore())
        model.setShowsAllTab(false)
        XCTAssertEqual(model.tabs.map(\.id), [.important, notifications, newsletters, updates])
        model.setShowsAllTab(true)
        XCTAssertEqual(model.tabs.map(\.id), [.important, .all, notifications, newsletters, updates])
    }

    func testRemoveDeletesAndMailFallsBack() async throws {
        let store = try makeStore()
        _ = try store.commitIncomingMessage(
            MessageSummary(id: MessageID("alert"), threadID: ThreadID("thr_alert"), from: EmailAddress("noreply@x.com"),
                           subject: "Alert", preview: "", smartCategory: .notification, labels: [], isSeen: false,
                           mailboxPath: "INBOX", isDeleted: false, body: "", sentAt: Date(timeIntervalSince1970: 1)),
            metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
            accountID: account, mailboxPath: "INBOX", uidValidity: 1, uid: 1, notificationEligible: false
        )
        let model = await loaded(store)
        XCTAssertEqual(model.tabs.map(\.unreadCount), [0, 1, 1, 0, 0])

        try InboxSettingsActions.remove(notifications, in: model)
        await model.settled()

        XCTAssertEqual(model.tabs.map(\.id), [.important, .all, newsletters, updates])
        XCTAssertEqual(model.tabs.first?.unreadCount, 1, "the notification lists under Important")
        let important = try store.inboxSplitListMessages(accountFilter: .all, limit: 10, query: "", split: .important)
        XCTAssertEqual(important.map(\.id), [MessageID("alert")])
    }

    func testMoveReorders() async throws {
        let model = await loaded(try makeStore())
        // Updates dragged above Notifications: onMove's destination counts the rows before the move.
        try InboxSettingsActions.move(splits: model.splits, from: IndexSet(integer: 2), to: 0, in: model)
        await model.settled()
        XCTAssertEqual(model.splits.map(\.id), [updates, notifications, newsletters])
        // Updates dragged below Newsletters.
        try InboxSettingsActions.move(splits: model.splits, from: IndexSet(integer: 0), to: 3, in: model)
        await model.settled()
        XCTAssertEqual(model.splits.map(\.id), [notifications, newsletters, updates])
    }

    func testAlsoShowToggleSaves() async throws {
        let store = try makeStore()
        let model = await loaded(store)
        let split = try XCTUnwrap(model.splits.first { $0.id == newsletters })

        try InboxSettingsActions.setAlsoShowInImportant(true, for: split, in: model)
        await model.settled()

        let saved = try XCTUnwrap(try store.inboxSplits().first { $0.id == newsletters })
        XCTAssertTrue(saved.alsoShowInImportant)
        XCTAssertEqual(saved.position, split.position)
        XCTAssertGreaterThan(saved.updatedAt, split.updatedAt, "a newer write, so it wins on other devices")
        XCTAssertEqual(InboxSettingsSplitRow.rows(splits: model.splits, labels: [])[2].alsoShowInImportant, true)
    }

    func testNotificationPolicyPerAccountDefaultsToImportantAndSaves() async throws {
        let store = try makeStore()
        let model = await loaded(store)
        XCTAssertEqual(model.notificationPolicies, [
            InboxNotificationPolicyRow(accountID: account, title: "Me", address: "me@example.com", policy: .important)
        ])
        XCTAssertEqual(InboxNotificationPolicyRow.title(displayName: "", address: "me@example.com"), "me@example.com",
                       "an account without a name goes by its address")
        XCTAssertNil(InboxNotificationPolicyRow(accountID: account, title: "me@example.com", address: "me@example.com",
                                                policy: .important).subtitle, "the address isn't repeated")
        XCTAssertEqual(InboxNotificationPolicyRow.choices.map(\.title), ["Important", "All mail", "None"])

        try model.setNotificationPolicy(.none, accountID: account)
        await model.settled()

        XCTAssertEqual(try store.inboxNotificationPolicy(accountID: account), .none)
        XCTAssertEqual(model.notificationPolicies.map(\.policy), [.none])
    }

    /// A stored query the core's grammar can't read (`ParseSearchQuery`, through the model's load) is marked.
    func testUnreadableFilterIsMarked() async throws {
        let store = try makeStore()
        for split in try store.inboxSplits() { try store.deleteInboxSplit(id: split.id) }
        try store.saveInboxSplit(filter("filter.bad", "Bad", [.init(field: .query, value: "from:")]))
        try store.saveInboxSplit(filter("filter.good", "Good", [.init(field: .query, value: "from:anna")], position: 1))
        let model = await loaded(store)
        XCTAssertEqual(model.unreadableQueries, ["from:"])
        let rows = InboxSettingsSplitRow.rows(splits: model.splits, labels: [], unreadableQueries: model.unreadableQueries)
        XCTAssertEqual(rows[1].problem, "Filter can't be read")
        XCTAssertNil(rows[2].problem)
        XCTAssertEqual(InboxSettingsSplitRow.footer,
                       "Mail goes to the first split that matches, in this order. Mail no split takes stays in Important. All shows your whole Inbox.")
    }

    /// A Label condition whose label is gone reads "Label removed", and the split matches
    /// nothing until it's edited.
    func testRemovedLabelInAFilterIsMarked() {
        let rows = InboxSettingsSplitRow.rows(splits: [
            filter("filter.gone", "Gone", [.init(field: .label, value: "label_deleted")]),
        ], labels: [])
        XCTAssertEqual(rows[1].detail, "Filter: Label removed")
        XCTAssertEqual(rows[1].problem, "Filter can't be read")
    }

    /// Removing a filter or label split asks first (a filter's conditions are lost); a
    /// category split goes at once, since the library adds it back.
    func testRemovingAFilterOrLabelSplitAsksFirst() throws {
        let label = try MailLabelDefinition.validated(
            id: "work", title: "Work", description: "Work mail", isSmartInboxEnabled: true, scope: .allAccounts
        )
        let rows = InboxSettingsSplitRow.rows(splits: [
            InboxSplitCatalog.defaults[0],
            InboxSplit(id: InboxSplitID("label.work"), title: "Work", source: .label(id: "work"), position: 4,
                       alsoShowInImportant: false, updatedAt: Date()),
            filter("filter.anna", "Anna", [.init(field: .sender, value: "anna@x.com")], position: 5),
        ], labels: [label])
        XCTAssertNil(rows[0].removal, "Important can't be removed")
        XCTAssertEqual(rows[1].removal, .immediate)
        XCTAssertEqual(rows[2].removal, .confirm(title: "Remove Work?", message: "The label stays. You can add the split again from Add Split."))
        XCTAssertEqual(rows[3].removal, .confirm(title: "Remove Anna?", message: "Its filter will be deleted."))
    }

    func testInboxSectionOrder() {
        XCTAssertEqual(PlainpostSettingsSection.inbox.title, "Inbox")
        XCTAssertEqual(PlainpostSettingsSection.inbox.systemImage, "tray")
        let sections = PlainpostSettingsGroup.mail.sections
        XCTAssertEqual(sections.firstIndex(of: .inbox).map { $0 + 1 }, sections.firstIndex(of: .ai))
        XCTAssertEqual(sections.prefix(2), [.general, .inbox])
        #if os(macOS)
        XCTAssertEqual(PlainpostRootView.splitSettingsDestination, .section(.inbox))
        #endif
    }

    #if os(macOS)
    /// The page and the split sheet render their controls with the ids the plan names.
    func testPageAndSheetRenderTheirControls() async throws {
        let model = await loaded(try makeStore())
        let library = SplitLibraryModel(splits: model)
        let page = AcceptanceHost(InboxSettingsPage(splits: model, library: library), size: NSSize(width: 720, height: 1000))
        defer { page.close() }
        // "Also Show in Important" is in each split's ⋯ (the same on both apps).
        let pageIDs = ["settings.inbox.split.important", "settings.inbox.split.notifications",
                       "settings.inbox.split.notifications.options",
                       "settings.inbox.addSplit", "settings.inbox.notifications.acc"]
        let pageFound = await page.waitFor(seconds: 4) { elements in
            pageIDs.allSatisfy { id in elements.contains { HostedAX.identifier($0) == id } }
        }
        XCTAssertTrue(pageFound, page.axDump().joined(separator: "\n"))

        let sheet = AcceptanceHost(SplitLibrarySheet(library: library, route: .library, close: {}), size: NSSize(width: 480, height: 900))
        defer { sheet.close() }
        let sheetFound = await sheet.waitFor(seconds: 4) { elements in
            ["splitLibrary.category.receipts", "splitLibrary.newLabel", "splitLibrary.filter"].allSatisfy { id in
                elements.contains { HostedAX.identifier($0) == id }
            }
        }
        XCTAssertTrue(sheetFound, sheet.axDump().joined(separator: "\n"))

        let draft = library.draftFilter(prefillSender: "anna@x.com")
        let editor = AcceptanceHost(SplitLibrarySheet(library: library, route: .filter(draft), close: {}), size: NSSize(width: 480, height: 600))
        defer { editor.close() }
        let editorFound = await editor.waitFor(seconds: 4) { elements in
            ["splitEditor.title", "splitEditor.criterion.0", "splitEditor.addCriterion", "splitEditor.alsoImportant", "splitEditor.save"]
                .allSatisfy { id in elements.contains { HostedAX.identifier($0) == id } }
        }
        XCTAssertTrue(editorFound, editor.axDump().joined(separator: "\n"))
        XCTAssertEqual(editor.texts(identifier: "splitEditor.heading"), ["New Split"], editor.axDump().joined(separator: "\n"))
        XCTAssertEqual(sheet.texts(identifier: "splitLibrary.heading"), ["New Split"], sheet.axDump().joined(separator: "\n"))
        // The Name field shows its placeholder alone, not a "Name" label beside it.
        XCTAssertFalse(editor.allTexts().contains("Name:"))
    }

    /// The Mac's new-mail alert rows live on Inbox now that Notifications is gone (spec §6.2):
    /// the permission row, Show preview, Sounds, Send approvals and Sync failures.
    func testInboxHasMacAlerts() async throws {
        let model = await loaded(try makeStore())
        let page = AcceptanceHost(InboxSettingsPage(splits: model, library: SplitLibraryModel(splits: model)),
                                  size: NSSize(width: 720, height: 1400))
        defer { page.close() }
        let ids = ["settings.inbox.alerts.permission", "settings.inbox.alerts.preview", "settings.inbox.alerts.sounds",
                   "settings.inbox.alerts.approvals", "settings.inbox.alerts.syncFailures"]
        let found = await page.waitFor(seconds: 4) { elements in
            ids.allSatisfy { id in elements.contains { HostedAX.identifier($0) == id } }
        }
        XCTAssertTrue(found, page.axDump().joined(separator: "\n"))
        XCTAssertTrue(page.allTexts().contains("Alerts"), page.allTexts().description)
    }

    /// The editor is titled for what it does: a new split, or editing one.
    func testFilterEditorHeading() {
        let new = SplitFilterDraft(id: nil, title: "", criteria: [], alsoShowInImportant: false)
        let existing = SplitFilterDraft(id: InboxSplitID("clients"), title: "Clients", criteria: [], alsoShowInImportant: false)
        XCTAssertEqual(SplitFilterEditor.heading(for: new), "New Split")
        XCTAssertEqual(SplitFilterEditor.heading(for: existing), "Edit Split")
    }
    #endif
}

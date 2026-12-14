import Foundation
import PlainpostCore
import PlainpostTestSupport
@testable import PlainpostDB
@testable import PlainpostUI
import XCTest

/// The split library (`+`, Settings › Inbox › Add Split…): categories not yet added, Smart
/// Inbox labels not yet split, a new described label, and filter splits with inline errors.
@MainActor
final class SplitLibraryModelTests: XCTestCase {
    private func makeStore() throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("split-library")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.removeBuiltInLabels()
        return store
    }

    private func makeLibrary(_ store: SQLiteMailStore) async -> (SplitLibraryModel, InboxSplitsModel) {
        let splits = InboxSplitsModel(store: store)
        await splits.load(accountFilter: .all)
        return (SplitLibraryModel(splits: splits), splits)
    }

    private func smartLabel(_ store: SQLiteMailStore, id: String, title: String) throws -> MailLabelDefinition {
        let label = try MailLabelDefinition.validated(
            id: id, title: title, description: "Mail about \(title)", isSmartInboxEnabled: true, scope: .allAccounts
        )
        try store.saveMailLabel(label)
        return label
    }

    func testAddCategoryUsesCatalogIDAndInsertionOrder() async throws {
        let store = try makeStore()
        let (library, splits) = await makeLibrary(store)
        let receipts = try XCTUnwrap(library.categoryChoices.first { $0.id == InboxSplitID("receipts") })

        try library.add(receipts)
        await splits.settled()

        XCTAssertEqual(splits.splits.map(\.id.rawValue), ["notifications", "newsletters", "receipts", "updates"],
                       "Receipts goes just before Updates, the first split sharing its category")
        let stored = try XCTUnwrap(try store.inboxSplits().first { $0.id == InboxSplitID("receipts") })
        XCTAssertEqual(stored.source, .category([.receipt]))
        XCTAssertEqual(stored.position, 2.5)
    }

    func testAddedCategoriesLeaveTheList() async throws {
        let store = try makeStore()
        let (library, splits) = await makeLibrary(store)
        XCTAssertEqual(library.categoryChoices.map(\.id.rawValue), ["receipts", "travel", "finance", "security", "social"],
                       "the default splits are already there")

        try library.add(try XCTUnwrap(library.categoryChoices.first { $0.id == InboxSplitID("travel") }))
        await splits.settled()
        XCTAssertEqual(library.categoryChoices.map(\.id.rawValue), ["receipts", "finance", "security", "social"])

        try splits.delete(InboxSplitID("newsletters"))
        await splits.settled()
        XCTAssertEqual(library.categoryChoices.first?.id, InboxSplitID("newsletters"), "a removed default can be added again")
    }

    func testNewLabelCreatesSmartLabelAndSplit() async throws {
        let store = try makeStore()
        _ = try smartLabel(store, id: "work", title: "Work")
        let (library, splits) = await makeLibrary(store)
        XCTAssertEqual(library.labelChoices.map(\.id), [InboxSplitID("label.work")])

        try await library.addNewLabel(title: "Kids' school", description: "Mail from the school and other parents")
        await splits.settled()

        let label = try XCTUnwrap(try store.mailLabels(effectiveFor: nil).first { $0.title == "Kids' school" })
        XCTAssertTrue(label.isSmartInboxEnabled)
        XCTAssertEqual(label.scope, .allAccounts)
        XCTAssertEqual(label.description, "Mail from the school and other parents")
        let split = try XCTUnwrap(splits.splits.first { $0.source == .label(id: label.id) })
        XCTAssertEqual(split.id, InboxSplitCatalog.labelSplitID(labelID: label.id))
        XCTAssertEqual(split.title, "Kids' school")
        XCTAssertEqual(splits.splits.first?.id, split.id, "a label split goes before the first category split")
        XCTAssertEqual(library.labelChoices.map(\.id), [InboxSplitID("label.work")], "the new label is a split already")
        let pending = try store.userRecordPendingChanges(kind: MailLabelRecordV1.kind)
        XCTAssertTrue(pending.map(\.recordID).contains(label.id), "the label definition syncs")

        do {
            try await library.addNewLabel(title: "Empty", description: "  ")
            XCTFail("a Smart Inbox label needs a description")
        } catch {
            XCTAssertEqual(SplitLibraryModel.message(for: error), "Describe what mail belongs here.")
        }
    }

    func testPrefilledSenderDraft() async throws {
        let (library, _) = await makeLibrary(try makeStore())
        let draft = library.draftFilter(prefillSender: "Anna <Anna@Example.com>")
        XCTAssertNil(draft.id)
        XCTAssertEqual(draft.criteria, [InboxSplitFilterCriterion(field: .sender, value: "anna@example.com")])
        XCTAssertFalse(draft.alsoShowInImportant)
        XCTAssertEqual(library.draftFilter(prefillSender: nil).criteria, [InboxSplitFilterCriterion(field: .sender, value: "")],
                       "a blank draft starts with one Sender row")
    }

    func testInvalidDraftShowsFieldError() async throws {
        let store = try makeStore()
        let (library, _) = await makeLibrary(store)
        var draft = library.draftFilter(prefillSender: nil)
        draft.criteria = [
            InboxSplitFilterCriterion(field: .sender, value: "not an address"),
            InboxSplitFilterCriterion(field: .domain, value: "example.com"),
            InboxSplitFilterCriterion(field: .query, value: "from:"),
        ]

        XCTAssertThrowsError(try library.save(draft)) { error in
            let fields = error as? SplitFilterDraftError
            XCTAssertEqual(fields?.title, "Enter a name.")
            XCTAssertEqual(fields?.criteria[draft.rows[0].id], "Enter an email address, like anna@example.com.")
            XCTAssertNil(fields?.criteria[draft.rows[1].id])
            XCTAssertEqual(fields?.criteria[draft.rows[2].id], "Search can't read this. It uses the same syntax as Search.")
        }
        draft.criteria = []
        draft.title = "Anna"
        XCTAssertThrowsError(try library.save(draft)) { error in
            XCTAssertEqual((error as? SplitFilterDraftError)?.general, "Add a condition.")
        }
        XCTAssertEqual(try store.inboxSplits().count, 3, "nothing was saved")
    }

    /// An error stays with its condition row when a row above it is removed.
    func testFieldErrorsFollowTheirRowWhenARowIsRemoved() async throws {
        let (library, _) = await makeLibrary(try makeStore())
        var draft = library.draftFilter(prefillSender: "anna@example.com")
        draft.title = "Anna"
        draft.appendCriterion(InboxSplitFilterCriterion(field: .sender, value: "not an address"))
        var errors: SplitFilterDraftError?
        XCTAssertThrowsError(try library.save(draft)) { errors = $0 as? SplitFilterDraftError }
        let bad = draft.rows[1].id
        XCTAssertNil(errors?.criteria[draft.rows[0].id])
        XCTAssertNotNil(errors?.criteria[bad])

        draft.removeRow(draft.rows[0].id)
        XCTAssertEqual(draft.rows.map(\.id), [bad])
        XCTAssertNotNil(errors?.criteria[draft.rows[0].id], "the error is still under the row it is about")
        XCTAssertNotEqual(library.draftFilter(prefillSender: nil).rows.first?.id, library.draftFilter(prefillSender: nil).rows.first?.id,
                          "each row has its own id")
    }

    /// An edit wins against the stored record even when that record came from a device whose
    /// clock runs ahead.
    func testEditIsNewerThanAFastClockRecord() async throws {
        let store = try makeStore()
        let (library, splits) = await makeLibrary(store)
        let ahead = Date().addingTimeInterval(3_600)
        try store.saveInboxSplit(InboxSplit(
            id: InboxSplitID("filter.anna"), title: "Anna", source: .filter([.init(field: .sender, value: "anna@x.com")]),
            position: 0.5, alsoShowInImportant: false, updatedAt: ahead
        ))
        await splits.load(accountFilter: .all)
        var edit = try XCTUnwrap(library.draft(editing: try XCTUnwrap(splits.splits.first { $0.id.rawValue == "filter.anna" })))
        edit.title = "Anna B"
        try library.save(edit)
        let saved = try XCTUnwrap(try store.inboxSplits().first { $0.id.rawValue == "filter.anna" })
        XCTAssertEqual(saved.title, "Anna B")
        XCTAssertGreaterThan(saved.updatedAt, ahead)
    }

    /// A new label reports its write (so it syncs at once), and the labels the library offers
    /// are the model's cached read, refreshed on reload, not a store read per render.
    func testLabelsAreCachedAndANewLabelReportsTheWrite() async throws {
        let store = try makeStore()
        var writes = 0
        let splits = InboxSplitsModel(store: store, didWrite: { writes += 1 })
        await splits.load(accountFilter: .all)
        let library = SplitLibraryModel(splits: splits)
        XCTAssertEqual(library.allLabels, [])

        _ = try smartLabel(store, id: "travel-plans", title: "Travel plans")
        XCTAssertEqual(library.allLabels, [], "read from the cache, not the store")
        await splits.load(accountFilter: .all)
        XCTAssertEqual(library.allLabels.map(\.id), ["travel-plans"], "a reload refreshes it")

        _ = try splits.createSmartLabel(title: "Receipts 2", description: "Receipts")
        XCTAssertEqual(writes, 1, "creating a label is a write")
        await splits.settled()
        XCTAssertEqual(Set(library.allLabels.map(\.title)), ["Travel plans", "Receipts 2"])
    }

    func testSoftLimitNoteAtSevenTabs() async throws {
        let store = try makeStore()
        let (library, splits) = await makeLibrary(store)
        XCTAssertFalse(library.showsSoftLimitNote, "4 tabs")
        for id in ["receipts", "travel"] {
            try library.add(try XCTUnwrap(library.categoryChoices.first { $0.id.rawValue == id }))
        }
        await splits.settled()
        XCTAssertFalse(library.showsSoftLimitNote, "6 tabs")
        try library.add(try XCTUnwrap(library.categoryChoices.first))
        await splits.settled()
        XCTAssertEqual(splits.splits.count + 1, 7, "Important and the splits; All doesn't count")
        XCTAssertTrue(library.showsSoftLimitNote, "7 tabs, Important counted")
        XCTAssertEqual(SplitLibraryModel.softLimitNote, "More than 7 splits make the Inbox harder to scan.")
    }

    func testEditingFilterKeepsIDAndPosition() async throws {
        let store = try makeStore()
        let (library, splits) = await makeLibrary(store)
        var draft = library.draftFilter(prefillSender: "anna@example.com")
        draft.title = "Anna"
        try library.save(draft)
        await splits.settled()
        let saved = try XCTUnwrap(splits.splits.first { $0.title == "Anna" })
        XCTAssertEqual(splits.splits.first?.id, saved.id, "a filter split goes before the first category split")
        XCTAssertTrue(saved.id.rawValue.hasPrefix("filter."))

        var edit = try XCTUnwrap(library.draft(editing: saved))
        XCTAssertEqual(edit.id, saved.id)
        edit.title = "Anna B"
        edit.criteria.append(InboxSplitFilterCriterion(field: .subjectContains, value: "invoice"))
        edit.alsoShowInImportant = true
        try library.save(edit)
        await splits.settled()

        let edited = try XCTUnwrap(try store.inboxSplits().first { $0.id == saved.id })
        XCTAssertEqual(edited.title, "Anna B")
        XCTAssertEqual(edited.position, saved.position)
        XCTAssertTrue(edited.alsoShowInImportant)
        XCTAssertEqual(edited.source, .filter([
            InboxSplitFilterCriterion(field: .sender, value: "anna@example.com"),
            InboxSplitFilterCriterion(field: .subjectContains, value: "invoice"),
        ]))
        XCTAssertEqual(try store.inboxSplits().count, 4, "editing doesn't add a split")
        XCTAssertNil(library.draft(editing: try XCTUnwrap(splits.splits.first { $0.id.rawValue == "updates" })),
                     "only filter splits open the editor")
    }
}

import Foundation
import PlainpostCore
import PlainpostTestSupport
@testable import PlainpostDB
@testable import PlainpostUI
import XCTest
import GRDB

/// Choose your splits over the split library: defaults ticked, AI-only rows off with AI off,
/// Continue applies the ticks to the store, Skip changes nothing.
@MainActor
final class OnboardingSplitsPageTests: XCTestCase {
    private func makeStore() throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("onboarding-splits")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.removeBuiltInLabels()
        return store
    }

    private func makeModel(store: SQLiteMailStore, aiIsOff: Bool = false) async -> OnboardingSplitsModel {
        let model = OnboardingSplitsModel(splits: InboxSplitsModel(store: store), aiIsOff: aiIsOff)
        await model.load()
        return model
    }

    /// A relaunch on this step: the page opens before the session connects the store. It waits,
    /// and Continue can't apply an unread (empty) list and remove every split.
    func testOpensBeforeTheStoreConnects() async throws {
        let store = try makeStore()
        let splits = InboxSplitsModel()
        let model = OnboardingSplitsModel(splits: splits, aiIsOff: false)
        await model.load()
        XCTAssertFalse(model.isLoaded)
        let waiting = Task { await model.loadWhenConnected() }
        await Task.yield()
        XCTAssertFalse(model.isLoaded)
        splits.connect(store: store) {}
        await waiting.value
        XCTAssertTrue(model.isLoaded)
        XCTAssertEqual(model.ticked, InboxSplitCatalog.defaultChoices)
    }

    /// The read failed: Continue stays off (it would remove every split), and Try Again reads.
    func testAFailedReadKeepsContinueOff() async throws {
        let store = try makeStore()
        // The splits are the core's (P6-u3): its table goes away for a moment, through the test store's seeding attach.
        _ = try store.inboxSplits()
        try await store.databasePool.write { try $0.execute(sql: "ALTER TABLE core.core_inbox_splits RENAME TO core_inbox_splits_gone") }
        let model = OnboardingSplitsModel(splits: InboxSplitsModel(store: store), aiIsOff: false)
        await model.load()
        XCTAssertFalse(model.isLoaded)

        try await store.databasePool.write { try $0.execute(sql: "ALTER TABLE core.core_inbox_splits_gone RENAME TO core_inbox_splits") }
        await model.load()
        XCTAssertTrue(model.isLoaded)
        XCTAssertEqual(model.ticked, InboxSplitCatalog.defaultChoices)
    }

    func testDefaultsTickedNoCounts() async throws {
        let store = try makeStore()
        try store.saveMailLabel(try MailLabelDefinition.validated(
            id: "work", title: "Work", description: "My job", isSmartInboxEnabled: true, scope: .allAccounts
        ))
        let model = await makeModel(store: store)
        XCTAssertEqual(model.ticked, InboxSplitCatalog.defaultChoices)
        XCTAssertEqual(
            model.choices.map(\.id.rawValue),
            ["notifications", "newsletters", "updates", "receipts", "travel", "finance", "security", "social", "label.work"],
            "categories first, then Smart Inbox labels"
        )
        // Rows are titles only: no counts or previews.
        XCTAssertEqual(model.choices.map(\.title).first, "Notifications")
        XCTAssertTrue(OnboardingCopy.Splits.allStrings.allSatisfy { !$0.contains(where: \.isNumber) })
    }

    func testAIOnlyCategoriesDisabledWhenOff() async throws {
        let store = try makeStore()
        try store.saveMailLabel(try MailLabelDefinition.validated(
            id: "work", title: "Work", description: "My job", isSmartInboxEnabled: true, scope: .allAccounts
        ))
        let off = await makeModel(store: store, aiIsOff: true)
        for id in ["receipts", "travel", "finance", "security", "social", "label.work"] {
            XCTAssertFalse(off.isEnabled(InboxSplitID(id)), id)
        }
        for id in ["notifications", "newsletters", "updates"] {
            XCTAssertTrue(off.isEnabled(InboxSplitID(id)), id)
        }
        off.toggle(InboxSplitID("receipts"))
        XCTAssertFalse(off.ticked.contains(InboxSplitID("receipts")), "a disabled row doesn't change")

        let on = await makeModel(store: store)
        XCTAssertTrue(on.isEnabled(InboxSplitID("receipts")))
        on.toggle(InboxSplitID("receipts"))
        XCTAssertTrue(on.ticked.contains(InboxSplitID("receipts")))
        on.toggle(InboxSplitID("receipts"))
        XCTAssertFalse(on.ticked.contains(InboxSplitID("receipts")))
    }

    func testConfirmAppliesChoices() async throws {
        let store = try makeStore()
        let model = await makeModel(store: store)
        model.toggle(InboxSplitID("receipts"))
        model.toggle(InboxSplitID("newsletters"))
        try model.confirm()
        let ids = Set(try store.inboxSplits().map(\.id.rawValue))
        XCTAssertTrue(ids.contains("receipts"))
        XCTAssertFalse(ids.contains("newsletters"))
        XCTAssertTrue(ids.contains("notifications"))
    }

    func testSkipLeavesSplitsUntouched() async throws {
        let store = try makeStore()
        let before = try store.inboxSplits()
        let model = await makeModel(store: store)
        model.toggle(InboxSplitID("receipts"))
        model.toggle(InboxSplitID("updates"))
        // Skip only advances: nothing is applied.
        XCTAssertEqual(try store.inboxSplits(), before)
        XCTAssertEqual(try store.userRecordPendingChanges(kind: InboxSplitRecordV1.kind), [])
    }
    func testAIOnlyChoicesComeFromTheCatalog() {
        XCTAssertEqual(
            InboxSplitCatalog.aiOnlyChoices,
            Set(InboxSplitCatalog.categoryLibrary.map(\.id)).subtracting(InboxSplitCatalog.defaultChoices)
        )
        XCTAssertEqual(InboxSplitCatalog.aiOnlyChoices.map(\.rawValue).sorted(), ["finance", "receipts", "security", "social", "travel"])
    }

    func testDisabledRowsAllSayNeedsAI() async throws {
        let store = try makeStore()
        try store.saveMailLabel(try MailLabelDefinition.validated(
            id: "work", title: "Work", description: "My job", isSmartInboxEnabled: true, scope: .allAccounts
        ))
        let off = await makeModel(store: store, aiIsOff: true)
        XCTAssertEqual(off.disabledNote(InboxSplitID("receipts")), "Needs AI")
        XCTAssertEqual(off.disabledNote(InboxSplitID("label.work")), "Needs AI")
        XCTAssertNil(off.disabledNote(InboxSplitID("updates")))
        let on = await makeModel(store: store)
        XCTAssertNil(on.disabledNote(InboxSplitID("receipts")))
    }

    func testContinueWaitsForTheSplitsToLoad() async throws {
        let store = try makeStore()
        let model = OnboardingSplitsModel(splits: InboxSplitsModel(store: store), aiIsOff: false)
        XCTAssertFalse(model.isLoaded, "Continue is disabled until the splits are read")
        model.ticked = []
        try model.confirm()
        XCTAssertEqual(Set(try store.inboxSplits().map(\.id)), InboxSplitCatalog.defaultChoices, "nothing applied before the read")
        await model.load()
        XCTAssertTrue(model.isLoaded)
    }
}

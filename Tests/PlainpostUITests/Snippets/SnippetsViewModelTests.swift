import XCTest
import PlainpostCore
@testable import PlainpostUI

@MainActor
final class SnippetsViewModelTests: XCTestCase {
    private let epoch = Date(timeIntervalSince1970: 1_000)

    private func makeModel(_ templates: [MailTemplate] = [], now: Date? = nil) -> (SnippetsViewModel, InMemoryMailTemplateStore) {
        let store = InMemoryMailTemplateStore(templates: templates)
        let clock = now ?? epoch
        return (SnippetsViewModel(store: store, now: { clock }), store)
    }

    func testSavingANewTemplateListsItAlphabeticallyAndClosesTheEditor() throws {
        let (model, store) = makeModel([MailTemplate(id: "tpl_z", name: "Zebra", createdAt: epoch)])
        model.beginNew()
        var draft = try XCTUnwrap(model.editor)
        draft.name = "Apple"
        draft.bodyMarkdown = "Hi {{recipient.first_name}},"

        XCTAssertTrue(model.save(draft))

        XCTAssertNil(model.editor)
        XCTAssertEqual(model.alphabetical.map(\.name), ["Apple", "Zebra"])
        let saved = try XCTUnwrap(try store.mailTemplates().first { $0.name == "Apple" })
        XCTAssertEqual(saved.createdAt, epoch)
        XCTAssertTrue(saved.id.hasPrefix("tpl_"))
    }

    func testEditingKeepsCreatedAndLastUsed() throws {
        let original = MailTemplate(id: "tpl_a", name: "A", createdAt: epoch, lastUsedAt: epoch.addingTimeInterval(5))
        let (model, store) = makeModel([original], now: epoch.addingTimeInterval(100))
        model.beginEditing(original)
        var draft = try XCTUnwrap(model.editor)
        draft.subject = "New subject"

        XCTAssertTrue(model.save(draft))

        let saved = try XCTUnwrap(try store.mailTemplate(id: "tpl_a"))
        XCTAssertEqual(saved.subject, "New subject")
        XCTAssertEqual(saved.createdAt, epoch)
        XCTAssertEqual(saved.lastUsedAt, epoch.addingTimeInterval(5))
        XCTAssertEqual(saved.updatedAt, epoch.addingTimeInterval(100))
    }

    func testANamelessOrOversizedTemplateStaysOpenWithTheReason() {
        let (model, _) = makeModel()
        model.beginNew()
        XCTAssertFalse(model.save(SnippetDraft(name: "  ")))
        XCTAssertEqual(model.editorMessage, SnippetsViewModel.missingNameMessage)
        XCTAssertNotNil(model.editor)

        XCTAssertFalse(model.save(SnippetDraft(name: "Big", bodyMarkdown: String(repeating: "a", count: 70_000))))
        XCTAssertEqual(model.editorMessage, SnippetsViewModel.tooLargeMessage)
        XCTAssertEqual(model.templates, [])
    }

    func testDeletingRemovesTheTemplateAndClosesItsEditor() {
        let template = MailTemplate(id: "tpl_a", name: "A", createdAt: epoch)
        let (model, _) = makeModel([template])
        model.beginEditing(template)
        model.delete(id: "tpl_a")
        XCTAssertNil(model.editor)
        XCTAssertEqual(model.templates, [])
    }

    func testMarkingUsedMovesATemplateToTheFrontOfRecentFirst() {
        let (model, _) = makeModel([
            MailTemplate(id: "tpl_a", name: "Alpha", createdAt: epoch),
            MailTemplate(id: "tpl_b", name: "Beta", createdAt: epoch),
        ], now: epoch.addingTimeInterval(60))
        model.markUsed(id: "tpl_b")
        XCTAssertEqual(model.recentFirst.map(\.id), ["tpl_b", "tpl_a"])
        XCTAssertEqual(model.alphabetical.map(\.id), ["tpl_a", "tpl_b"])
        XCTAssertEqual(model.template(id: "tpl_b")?.lastUsedAt, epoch.addingTimeInterval(60))
    }

    func testAVariableIsInsertedAtTheCursorReplacingASelection() {
        let marker = TemplateVariable.recipientFirstName.marker
        let atEnd = SnippetMarkerInsertion.insert(marker, into: "Hi ", replacing: nil)
        XCTAssertEqual(atEnd.text, "Hi {{recipient.first_name}}")
        XCTAssertEqual(atEnd.cursor, atEnd.text.endIndex)

        let text = "Hi NAME,"
        let start = text.index(text.startIndex, offsetBy: 3)
        let end = text.index(start, offsetBy: 4)
        let replaced = SnippetMarkerInsertion.insert(marker, into: text, replacing: start..<end)
        XCTAssertEqual(replaced.text, "Hi {{recipient.first_name}},")
        XCTAssertEqual(replaced.text[replaced.cursor...], ",")
    }

    @MainActor
    private final class StaticGate: SyncNodeFeatureGating {
        let byAccount: [AccountID: SyncNodeFeatureAvailability]
        init(_ byAccount: [AccountID: SyncNodeFeatureAvailability]) { self.byAccount = byAccount }
        func availability(of feature: SyncNodeFeature, for accountID: AccountID) -> SyncNodeFeatureAvailability {
            feature == .templates ? byAccount[accountID] ?? .hidden : .hidden
        }
    }

    func testSyncAvailabilityIsAvailableWhenAnyAccountSyncsTemplates() {
        let direct = AccountID("acc_direct"), node = AccountID("acc_node")
        XCTAssertEqual(SnippetsViewModel.syncAvailability(accounts: [direct, node], gate: StaticGate([node: .available])), .available)
        XCTAssertEqual(
            SnippetsViewModel.syncAvailability(accounts: [direct, node], gate: StaticGate([node: .unavailable(reason: "Your own server can't be reached.")])),
            .unavailable(reason: "Your own server can't be reached.")
        )
        XCTAssertEqual(SnippetsViewModel.syncAvailability(accounts: [direct], gate: StaticGate([:])), .hidden)
    }

    func testSettingsSaysWhereTemplatesSync() {
        let (model, _) = makeModel()
        XCTAssertNil(model.syncFooter)
        model.syncAvailability = { .available }
        XCTAssertEqual(model.syncFooter, "Snippets sync to your other devices through your own server.")
        model.syncAvailability = { .unavailable(reason: "Your own server can't be reached.") }
        XCTAssertEqual(model.syncFooter, "Snippets aren't syncing right now. Your own server can't be reached.")
        model.syncAvailability = { .unavailable(reason: SyncNodeFeatureAvailability.unreachableReason) }
        XCTAssertEqual(model.syncFooter, "Snippets aren't syncing right now. Your own server isn't reachable.")
    }

    func testSummariesAreMostRecentlyUsedFirst() {
        let (model, _) = makeModel([
            MailTemplate(id: "tpl_a", name: "Alpha", createdAt: epoch),
            MailTemplate(id: "tpl_b", name: "Beta", createdAt: epoch, lastUsedAt: epoch.addingTimeInterval(9)),
        ])
        XCTAssertEqual(model.summaries, [MailTemplateSummary(id: "tpl_b", name: "Beta"), MailTemplateSummary(id: "tpl_a", name: "Alpha")])
    }
}

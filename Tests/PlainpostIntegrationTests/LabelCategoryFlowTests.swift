import XCTest
@testable import PlainpostCore
@testable import PlainpostDB
import PlainpostTestSupport

final class LabelCategoryFlowTests: XCTestCase {
    /// Labels and recategorization on a cached message (the core syncs it; seeded here) audit each action.
    func testLabelsAndRecategorizationApplyToCachedMessageAndAuditActions() async throws {
        let store = InMemoryMailStore(
            accounts: [PlainpostFixtures.personalAccount],
            mailboxes: [PlainpostFixtures.inboxMailbox],
            messages: [PlainpostFixtures.aliceMessage]
        )

        let actor = PlainpostFixtures.codexActor
        let syncedMessageID = try XCTUnwrap(store.messages.first?.id)
        let labeled = try store.addLabel("Needs Reply", to: syncedMessageID, actor: actor)
        XCTAssertEqual(labeled.labels, ["Needs Reply"])

        let recategorized = try store.recategorize(syncedMessageID, as: .support, actor: actor)
        XCTAssertEqual(recategorized.smartCategory, .support)
        XCTAssertEqual(recategorized.labels, ["Needs Reply"])

        let removed = try store.removeLabel("Needs Reply", from: syncedMessageID, actor: actor)
        XCTAssertEqual(removed.labels, [])
        XCTAssertEqual(store.messages.first?.smartCategory, .support)
        XCTAssertEqual(
            store.auditEntries.map(\.action),
            ["label.add", "category.change", "label.remove"]
        )
    }
}

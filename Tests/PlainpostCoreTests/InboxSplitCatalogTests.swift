import XCTest
@testable import PlainpostCore

final class InboxSplitCatalogTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_800_000_000)

    func testDefaultChoicesAreTheThreeDefaults() {
        XCTAssertEqual(InboxSplitCatalog.defaultChoices, Set(["notifications", "newsletters", "updates"].map { InboxSplitID($0) }))
        XCTAssertEqual(InboxSplitCatalog.defaults.map(\.position), [1, 2, 3])
        XCTAssertEqual(InboxSplitCatalog.defaults.map(\.title), ["Notifications", "Newsletters", "Updates"])
        XCTAssertEqual(
            InboxSplitCatalog.defaults.map(\.source),
            [.category([.notification, .security, .system]), .category([.newsletter]),
             .category([.receipt, .finance, .travel, .support, .social, .unknown])]
        )
    }

    func testChoicesListCategoriesThenSmartLabels() {
        let labels = [
            label(id: "trips", title: "Trips", smart: true),
            label(id: "plain", title: "Plain", smart: false),
            label(id: "kids", title: "School", smart: true)
        ]
        let choices = InboxSplitCatalog.choices(labels: labels)
        XCTAssertEqual(choices.map(\.id.rawValue), [
            "notifications", "newsletters", "updates", "receipts", "travel", "finance", "security", "social",
            "label.trips", "label.kids"
        ])
        XCTAssertEqual(choices.filter(\.isDefault).map(\.id.rawValue), ["notifications", "newsletters", "updates"])
        XCTAssertEqual(choices.last?.title, "School")
        XCTAssertEqual(choices.last?.split.source, .label(id: "kids"))
    }

    func testNewCategorySplitInsertsBeforeOverlappingSplit() {
        let position = InboxSplitCatalog.position(inserting: .category([.receipt]), into: InboxSplitCatalog.defaults)
        XCTAssertGreaterThan(position, 2)
        XCTAssertLessThan(position, 3)

        let appended = InboxSplitCatalog.position(
            inserting: .category([.receipt]),
            into: InboxSplitCatalog.defaults.filter { $0.id.rawValue != "updates" }
        )
        XCTAssertGreaterThan(appended, 2)
        XCTAssertEqual(InboxSplitCatalog.position(inserting: .category([.receipt]), into: []), 1)
    }

    func testNewFilterSplitInsertsBeforeFirstCategorySplit() throws {
        let filter = InboxSplitSource.filter([InboxSplitFilterCriterion(field: .domain, value: "example.com")])
        let first = InboxSplitCatalog.position(inserting: filter, into: InboxSplitCatalog.defaults)
        // At the front, one before the first split, as moveInboxSplit places it.
        XCTAssertEqual(first, 0)

        let existing = InboxSplit(
            id: InboxSplitID("f1"), title: "Example", source: filter,
            position: first, alsoShowInImportant: false, updatedAt: now
        )
        let second = InboxSplitCatalog.position(
            inserting: .label(id: "trips"), into: InboxSplitCatalog.defaults + [existing]
        )
        XCTAssertGreaterThan(second, first)
        XCTAssertLessThan(second, 1)
    }

    func testApplyingChoicesSavesMissingAndDeletesUnchecked() throws {
        let labels = [label(id: "trips", title: "Trips", smart: true)]
        let filter = InboxSplit(
            id: InboxSplitID("f1"), title: "Example",
            source: .filter([InboxSplitFilterCriterion(field: .domain, value: "example.com")]),
            position: 0.5, alsoShowInImportant: false, updatedAt: now
        )
        let current = InboxSplitCatalog.defaults + [filter]
        let result = InboxSplitCatalog.splits(
            applying: Set(["notifications", "updates", "receipts", "travel", "label.trips", "nonsense"].map { InboxSplitID($0) }),
            to: current,
            labels: labels,
            now: now
        )
        XCTAssertEqual(result.delete, [InboxSplitID("newsletters")])
        XCTAssertEqual(result.save.map(\.id.rawValue), ["receipts", "travel", "label.trips"])
        XCTAssertTrue(result.save.allSatisfy { $0.updatedAt == now })

        let tabs = (current.filter { !result.delete.contains($0.id) } + result.save)
            .sorted { $0.position != $1.position ? $0.position < $1.position : $0.id.rawValue < $1.id.rawValue }
        XCTAssertEqual(tabs.map(\.id.rawValue), ["f1", "label.trips", "notifications", "receipts", "travel", "updates"])
    }

    /// The record codec's criterion normalisation (`InboxSplitRecordV1`); saving validates through the core
    /// (split-validation-v1, `CoreSmartInboxRulesVectorTests`). A query is kept as sent, trimmed.
    func testRecordCriterionNormalisation() throws {
        XCTAssertEqual(try InboxSplit.validatedCriterion(.init(field: .sender, value: " Boss <Boss@Example.COM> ")).value, "boss@example.com")
        XCTAssertEqual(try InboxSplit.validatedCriterion(.init(field: .domain, value: " Example.COM ")).value, "example.com")
        XCTAssertEqual(try InboxSplit.validatedCriterion(.init(field: .query, value: " from:( ")).value, "from:(")
        XCTAssertThrowsError(try InboxSplit.validatedCriterion(.init(field: .sender, value: "not an address")))
        XCTAssertThrowsError(try InboxSplit.validatedCriterion(.init(field: .domain, value: "@example.com")))
        XCTAssertThrowsError(try InboxSplit.validatedCriterion(.init(field: .query, value: "  ")))
    }

    func testOverrideRecordIDIsHashOfNormalizedAddress() throws {
        let a = SenderSplitOverride(address: "Anna@X.com", target: .important, updatedAt: now)
        let b = SenderSplitOverride(address: "anna@x.com", target: .split(InboxSplitID("updates")), updatedAt: now)
        XCTAssertEqual(a.address, "anna@x.com")
        XCTAssertEqual(a.recordID, b.recordID)
        XCTAssertTrue(a.recordID.hasPrefix("s_"))
        let pattern = try NSRegularExpression(pattern: "^[A-Za-z0-9._-]{1,128}$")
        XCTAssertNotNil(pattern.firstMatch(in: a.recordID, range: NSRange(a.recordID.startIndex..., in: a.recordID)))
    }

    func testSplitRoundTripsThroughJSON() throws {
        let split = InboxSplit(
            id: InboxSplitID("f1"), title: "Example",
            source: .filter([InboxSplitFilterCriterion(field: .domain, value: "example.com")]),
            position: 0.5, alsoShowInImportant: true, updatedAt: now
        )
        for value in InboxSplitCatalog.categoryLibrary + [split] {
            XCTAssertEqual(try JSONDecoder().decode(InboxSplit.self, from: JSONEncoder().encode(value)), value)
        }
        let override = SenderSplitOverride(address: "a@b.com", target: .split(InboxSplitID("updates")), updatedAt: now)
        XCTAssertEqual(try JSONDecoder().decode(SenderSplitOverride.self, from: JSONEncoder().encode(override)), override)
    }

    private func label(id: String, title: String, smart: Bool) -> MailLabelDefinition {
        MailLabelDefinition(
            id: id, title: title, description: smart ? "About \(title)" : "",
            isSmartInboxEnabled: smart, scope: .allAccounts, createdAt: now, updatedAt: now
        )
    }
}

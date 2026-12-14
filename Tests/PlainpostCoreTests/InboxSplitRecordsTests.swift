import Foundation
@testable import PlainpostCore
import XCTest

final class InboxSplitRecordsTests: XCTestCase {
    private let at = Date(timeIntervalSince1970: 1_800_000_000.75)

    // MARK: - inbox_split.v1

    func testCategorySplitEncodesCanonicallyAndRoundTrips() throws {
        let split = InboxSplit(
            id: InboxSplitID("newsletters"), title: "Newsletters", source: .category([.newsletter, .finance]),
            position: 2, alsoShowInImportant: false, updatedAt: at
        )
        let data = try InboxSplitRecordV1.encode(split)
        XCTAssertEqual(String(decoding: data, as: UTF8.self), """
            {"alsoShowInImportant":false,"id":"newsletters","kind":"inbox_split.v1","position":2,\
            "source":{"categories":["finance","newsletter"],"type":"category"},"title":"Newsletters",\
            "updatedAt":"2027-01-15T08:00:00Z"}
            """)
        try assertByteExactRoundTrip(data)
        XCTAssertEqual(try InboxSplitRecordV1.decode(data).updatedAt, Date(timeIntervalSince1970: 1_800_000_000))
    }

    func testLabelAndFilterSplitsRoundTripByteExact() throws {
        let label = InboxSplit(
            id: InboxSplitID("label.trips"), title: "Trips", source: .label(id: "trips"),
            position: 0.5, alsoShowInImportant: true, updatedAt: at
        )
        let filter = InboxSplit(
            id: InboxSplitID("f_1"), title: "Anna", source: .filter([
                InboxSplitFilterCriterion(field: .sender, value: "anna@x.com"),
                InboxSplitFilterCriterion(field: .subjectContains, value: "a/b"),
                InboxSplitFilterCriterion(field: .query, value: "from:anna has:attachment"),
            ]),
            position: -1.25, alsoShowInImportant: false, updatedAt: at
        )
        for split in [label, filter] {
            let data = try InboxSplitRecordV1.encode(split)
            try assertByteExactRoundTrip(data)
            var expected = split
            expected.updatedAt = Date(timeIntervalSince1970: 1_800_000_000)
            XCTAssertEqual(try InboxSplitRecordV1.decode(data), expected)
        }
        XCTAssertTrue(String(decoding: try InboxSplitRecordV1.encode(filter), as: UTF8.self).contains("\"a/b\""))
    }

    func testUnparsableQueryStillDecodes() throws {
        let data = Data("""
            {"alsoShowInImportant":false,"id":"f_2","kind":"inbox_split.v1","position":1,\
            "source":{"criteria":[{"field":"query","value":"newer:syntax(("}],"type":"filter"},"title":"Odd",\
            "updatedAt":"2027-01-15T08:00:00Z"}
            """.utf8)
        XCTAssertEqual(try InboxSplitRecordV1.decode(data).source, .filter([.init(field: .query, value: "newer:syntax((")]))
    }

    func testRemoteFilterCriteriaAreNormalized() throws {
        let data = Data("""
            {"alsoShowInImportant":false,"id":"f_3","kind":"inbox_split.v1","position":1,\
            "source":{"criteria":[{"field":"sender","value":" Anna@X.com "},{"field":"domain","value":"Shop.Example"},\
            {"field":"subjectContains","value":"  sale "}],"type":"filter"},"title":"Odd","updatedAt":"2027-01-15T08:00:00Z"}
            """.utf8)
        XCTAssertEqual(try InboxSplitRecordV1.decode(data).source, .filter([
            .init(field: .sender, value: "anna@x.com"), .init(field: .domain, value: "shop.example"),
            .init(field: .subjectContains, value: "sale"),
        ]))
        let bad = Data("""
            {"alsoShowInImportant":false,"id":"f_4","kind":"inbox_split.v1","position":1,\
            "source":{"criteria":[{"field":"sender","value":"not an address"}],"type":"filter"},"title":"Odd",\
            "updatedAt":"2027-01-15T08:00:00Z"}
            """.utf8)
        XCTAssertThrowsError(try InboxSplitRecordV1.decode(bad))
    }

    func testUnknownSplitShapesThrow() {
        let base = #"{"alsoShowInImportant":false,"id":"x","kind":"inbox_split.v1","position":1,"title":"X","updatedAt":"2027-01-15T08:00:00Z","source":"#
        for source in [
            #"{"type":"smart","categories":["newsletter"]}"#,
            #"{"type":"category","categories":["newsletter","unheard_of"]}"#,
            #"{"type":"category","categories":[]}"#,
            #"{"type":"filter","criteria":[{"field":"mood","value":"x"}]}"#,
            #"{"type":"filter","criteria":[]}"#,
            #"{"type":"label"}"#,
        ] {
            XCTAssertThrowsError(try InboxSplitRecordV1.decode(Data((base + source + "}").utf8)), source)
        }
        XCTAssertThrowsError(try InboxSplitRecordV1.decode(Data(
            #"{"alsoShowInImportant":false,"id":"important","kind":"inbox_split.v1","position":1,"title":"X","updatedAt":"2027-01-15T08:00:00Z","source":{"type":"label","labelID":"a"}}"#.utf8
        )))
        XCTAssertThrowsError(try InboxSplitRecordV1.decode(Data(
            #"{"alsoShowInImportant":false,"id":"x","kind":"inbox_split.v1","position":1,"title":"X","updatedAt":"2027-01-15T08:00:00+01:00","source":{"type":"label","labelID":"a"}}"#.utf8
        )), "only canonical UTC timestamps")
    }

    func testOversizedRecordsAreRejected() {
        let huge = InboxSplit(
            id: InboxSplitID("f_big"), title: "Big",
            source: .filter(Array(repeating: InboxSplitFilterCriterion(field: .subjectContains, value: String(repeating: "x", count: 9_000)), count: 8)),
            position: 1, alsoShowInImportant: false, updatedAt: at
        )
        XCTAssertThrowsError(try InboxSplitRecordV1.encode(huge)) { XCTAssertEqual($0 as? UserRecordPayloadError, .tooLarge) }
        XCTAssertThrowsError(try InboxSplitRecordV1.decode(Data(repeating: 0x20, count: 64 * 1024 + 1))) {
            XCTAssertEqual($0 as? UserRecordPayloadError, .tooLarge)
        }
    }

    // MARK: - sender_split.v1

    func testSenderOverridesRoundTripByteExact() throws {
        let important = SenderSplitOverride(address: "Anna@X.com", target: .important, updatedAt: at)
        let pinned = SenderSplitOverride(address: "bob@y.org", target: .split(InboxSplitID("newsletters")), updatedAt: at)
        XCTAssertEqual(String(decoding: try SenderSplitRecordV1.encode(important), as: UTF8.self), """
            {"address":"anna@x.com","kind":"sender_split.v1","target":{"type":"important"},"updatedAt":"2027-01-15T08:00:00Z"}
            """)
        XCTAssertEqual(String(decoding: try SenderSplitRecordV1.encode(pinned), as: UTF8.self), """
            {"address":"bob@y.org","kind":"sender_split.v1","target":{"splitID":"newsletters","type":"split"},"updatedAt":"2027-01-15T08:00:00Z"}
            """)
        for override in [important, pinned] {
            let data = try SenderSplitRecordV1.encode(override)
            XCTAssertEqual(try SenderSplitRecordV1.encode(SenderSplitRecordV1.decode(data)), data)
            XCTAssertEqual(try SenderSplitRecordV1.decode(data).recordID, override.recordID)
        }
    }

    func testUnknownSenderTargetsThrow() {
        for target in [#"{"type":"other"}"#, #"{"type":"split"}"#, #"{"type":"split","splitID":"important"}"#, #"{"type":"important","splitID":"x"}"#] {
            let json = #"{"address":"a@x.com","kind":"sender_split.v1","target":"# + target + #","updatedAt":"2027-01-15T08:00:00Z"}"#
            XCTAssertThrowsError(try SenderSplitRecordV1.decode(Data(json.utf8)), target)
        }
        XCTAssertThrowsError(try SenderSplitRecordV1.decode(Data(
            #"{"address":"A@x.com","kind":"sender_split.v1","target":{"type":"important"},"updatedAt":"2027-01-15T08:00:00Z"}"#.utf8
        )), "addresses travel normalized")
    }

    // MARK: - mail_label.v1

    func testLabelsRoundTripByteExact() throws {
        let everywhere = try MailLabelDefinition.validated(
            id: "6f1c", title: "Work", description: "Mail about my job", isSmartInboxEnabled: true,
            scope: .allAccounts, createdAt: at, updatedAt: at
        )
        let scoped = try MailLabelDefinition.validated(
            id: "7a2d", title: "Bills", description: "", isSmartInboxEnabled: false,
            scope: .account(AccountID("acc_me_x_com")), createdAt: at, updatedAt: at
        )
        XCTAssertEqual(String(decoding: try MailLabelRecordV1.encode(everywhere), as: UTF8.self), """
            {"autoDone":false,"createdAt":"2027-01-15T08:00:00Z","description":"Mail about my job","id":"6f1c","kind":"mail_label.v1",\
            "scope":{"type":"allAccounts"},"smartInbox":true,"title":"Work","updatedAt":"2027-01-15T08:00:00Z"}
            """)
        for label in [everywhere, scoped] {
            let data = try MailLabelRecordV1.encode(label)
            XCTAssertEqual(try MailLabelRecordV1.encode(MailLabelRecordV1.decode(data)), data)
            XCTAssertEqual(try MailLabelRecordV1.decode(data).scope, label.scope)
        }
    }

    func testUnknownLabelShapesThrow() {
        let base = #"{"createdAt":"2027-01-15T08:00:00Z","description":"d","id":"l","kind":"mail_label.v1","smartInbox":true,"title":"T","updatedAt":"2027-01-15T08:00:00Z","scope":"#
        for scope in [#"{"type":"team"}"#, #"{"type":"account"}"#, #"{"type":"allAccounts","accountID":"a"}"#] {
            XCTAssertThrowsError(try MailLabelRecordV1.decode(Data((base + scope + "}").utf8)), scope)
        }
        XCTAssertThrowsError(try MailLabelRecordV1.decode(Data(
            #"{"createdAt":"2027-01-15T08:00:00Z","description":"","id":"l","kind":"mail_label.v1","smartInbox":true,"title":"T","updatedAt":"2027-01-15T08:00:00Z","scope":{"type":"allAccounts"}}"#.utf8
        )), "a Smart Inbox label needs a description")
    }

    private func assertByteExactRoundTrip(_ data: Data, file: StaticString = #filePath, line: UInt = #line) throws {
        XCTAssertEqual(try InboxSplitRecordV1.encode(InboxSplitRecordV1.decode(data)), data, file: file, line: line)
    }

    /// Social is a category and a built-in label: one row, the category.
    func testTheSocialLabelDoesNotDoubleTheSocialCategory() {
        let choices = InboxSplitCatalog.choices(labels: MailLabelDefinition.builtIns)
        XCTAssertEqual(choices.filter { $0.title == "Social" }.map(\.id.rawValue), ["social"])
        XCTAssertTrue(choices.contains { $0.id.rawValue == "label.builtin.news" })
        // A label the user made is theirs to choose, whatever its name.
        let mine = MailLabelDefinition(
            id: "mine", title: "Social", description: "d", isSmartInboxEnabled: true, scope: .allAccounts,
            createdAt: Date(timeIntervalSince1970: 0), updatedAt: Date(timeIntervalSince1970: 0)
        )
        XCTAssertTrue(InboxSplitCatalog.choices(labels: [mine]).contains { $0.id.rawValue == "label.mine" })
    }
}

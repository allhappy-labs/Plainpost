import XCTest
@testable import PlainpostCore

final class DraftScheduleFieldsTests: XCTestCase {
    private func draft() -> Draft {
        Draft(
            id: DraftID("drf_a"), accountID: AccountID("acc_node"), from: EmailAddress("me@example.test"),
            to: [EmailAddress("Ada <ada@example.test>")], cc: [], bcc: [], subject: "Plans",
            bodyPlain: "Hi", createdBy: "local-user", aiGenerated: false, sourceThreadID: nil
        )
    }

    func testALegacyDraftDecodesWithNoSchedule() throws {
        let legacy = try JSONEncoder().encode(draft())
        let object = try XCTUnwrap(JSONSerialization.jsonObject(with: legacy) as? [String: Any])
        XCTAssertNil(object["scheduledSendAt"])
        XCTAssertNil(object["followUpAt"])
        XCTAssertNil(object["followUpAlerts"])
        let decoded = try JSONDecoder().decode(Draft.self, from: legacy)
        XCTAssertNil(decoded.scheduledSendAt)
        XCTAssertNil(decoded.followUpAt)
        XCTAssertNil(decoded.followUpAlerts)
    }

    func testScheduleFieldsRoundTrip() throws {
        let sendAt = Date(timeIntervalSince1970: 1_792_000_000)
        let scheduled = draft().scheduling(sendAt: sendAt, followUpAt: sendAt.addingTimeInterval(86_400), followUpAlerts: false)
        let decoded = try JSONDecoder().decode(Draft.self, from: JSONEncoder().encode(scheduled))
        XCTAssertEqual(decoded, scheduled)
        XCTAssertEqual(decoded.scheduledSendAt, sendAt)
        XCTAssertEqual(decoded.followUpAlerts, false)
    }

    func testScheduleFieldsDoNotChangeTheContentHash() {
        let plain = draft()
        let scheduled = plain.scheduling(sendAt: Date(), followUpAt: Date(), followUpAlerts: true)
        XCTAssertEqual(plain.contentHash, scheduled.contentHash, "an approved send hash must survive scheduling")
    }

    func testEditsAndServerRecordsKeepTheSchedule() {
        let sendAt = Date(timeIntervalSince1970: 1_792_000_000)
        let scheduled = draft().scheduling(sendAt: sendAt, followUpAt: nil, followUpAlerts: nil)
        XCTAssertEqual(scheduled.applying(DraftPatch(subject: "New")).scheduledSendAt, sendAt)
        XCTAssertEqual(scheduled.recordingServerDraft(uid: 4, mailboxID: "Drafts").scheduledSendAt, sendAt)
        XCTAssertNil(scheduled.scheduling(sendAt: nil, followUpAt: nil, followUpAlerts: nil).scheduledSendAt)
    }
}

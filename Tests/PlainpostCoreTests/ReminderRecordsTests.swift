import XCTest
@testable import PlainpostCore

final class ReminderRecordsTests: XCTestCase {
    private let returnBytes = #"{"jobID":"job-1","kind":"reminder_return.v1","mailboxID":"mbx","returnedAt":"2026-10-30T15:00:00Z","rfcMessageIDs":["<a@x.test>","<b/c@x.test>"],"sender":"Ada","subject":"Plans","threadID":"t1"}"#
    private let seenBytes = #"{"jobID":"job-1","kind":"reminder_seen.v1","seenAt":"2026-10-30T16:00:00Z"}"#
    private let returnedAt = Date(timeIntervalSince1970: 1_793_372_400)

    func testReturnRoundTripsByteExact() throws {
        let value = try ReminderReturnRecordV1.decode(Data(returnBytes.utf8))
        XCTAssertEqual(value, ReminderReturn(
            jobID: "job-1", mailboxID: "mbx", threadID: "t1", rfcMessageIDs: ["<a@x.test>", "<b/c@x.test>"],
            subject: "Plans", sender: "Ada", returnedAt: returnedAt
        ))
        XCTAssertEqual(String(decoding: try ReminderReturnRecordV1.encode(value), as: UTF8.self), returnBytes)
    }

    func testSeenRoundTripsByteExact() throws {
        let seen = try ReminderSeenRecordV1.decode(Data(seenBytes.utf8))
        XCTAssertEqual(seen.jobID, "job-1")
        XCTAssertEqual(seen.seenAt, returnedAt.addingTimeInterval(3_600))
        XCTAssertEqual(String(decoding: try ReminderSeenRecordV1.encode(jobID: "job-1", seenAt: seen.seenAt), as: UTF8.self), seenBytes)
    }

    func testAnotherKindOrABadFieldThrows() {
        XCTAssertThrowsError(try ReminderReturnRecordV1.decode(Data(seenBytes.utf8)))
        XCTAssertThrowsError(try ReminderSeenRecordV1.decode(Data(returnBytes.utf8)))
        let renamed = returnBytes.replacingOccurrences(of: "reminder_return.v1", with: "reminder_return.v2")
        XCTAssertThrowsError(try ReminderReturnRecordV1.decode(Data(renamed.utf8)))
        let badDate = seenBytes.replacingOccurrences(of: "2026-10-30T16:00:00Z", with: "soon")
        XCTAssertThrowsError(try ReminderSeenRecordV1.decode(Data(badDate.utf8)))
        let empty = returnBytes.replacingOccurrences(of: #"["<a@x.test>","<b/c@x.test>"]"#, with: "[]")
        XCTAssertThrowsError(try ReminderReturnRecordV1.decode(Data(empty.utf8)), "a return that names no message places nothing")
    }
}

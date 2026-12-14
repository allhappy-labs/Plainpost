import Foundation
import PlainpostCore
import PlainpostTestSupport
import XCTest

/// Reads Protocol/snooze-v1: the snooze_return payload (payload-v1.json) through the production codec, and the
/// Node's reminder_return.v1 record (return-record-v1.json) through the production decoder. The Go twin is
/// Services/PlainpostGo/internal/node/snooze/vector_test.go; decision-v1.json is read by Go only (the Node alone
/// decides a snooze).
final class SnoozeVectorTests: XCTestCase {
    private struct Payload: Decodable {
        let messageID: String
        let subject: String
        let sender: String
        let manual: Bool
        let mode: String
        let conversationKey: String?

        var snoozePayload: SnoozePayload? {
            guard let mode = ReminderMode(rawValue: mode) else { return nil }
            return SnoozePayload(messageID: messageID, subject: subject, sender: sender, manual: manual, mode: mode,
                                 conversationKey: conversationKey)
        }
    }

    private struct PayloadInput: Decodable {
        let op: String
        let payload: Payload?
        let json: String?
    }

    private struct EncodeExpect: Decodable {
        let json: String
    }

    private struct DecodeExpect: Decodable {
        let payload: Payload?
    }

    private struct Unsupported: Error, CustomStringConvertible {
        let description: String
    }

    func testVectorSnoozePayload() throws {
        let run = try ProtocolVectors.forEachCase(family: "snooze-v1", file: "payload-v1.json") { vector in
            let input = try vector.decodeInput(PayloadInput.self)
            switch input.op {
            case "encode":
                guard let fields = input.payload?.snoozePayload else { throw Unsupported(description: "encode needs a payload with a known mode") }
                let expect = try vector.decodeExpect(EncodeExpect.self)
                let bytes = try ScheduledMailPayloadCodec.encode(fields)
                try vector.expectEqual(String(decoding: bytes, as: UTF8.self), expect.json, "canonical bytes")
                try vector.expectEqual(ScheduledMailPayloadCodec.decode(SnoozePayload.self, from: bytes), fields, "round trip")
            case "decode":
                guard let json = input.json else { throw Unsupported(description: "decode needs json") }
                let expect = try vector.decodeExpect(DecodeExpect.self)
                let wanted: SnoozePayload?
                if let payload = expect.payload {
                    guard let fields = payload.snoozePayload else { throw Unsupported(description: "unknown mode \(payload.mode)") }
                    wanted = fields
                } else {
                    wanted = nil
                }
                try vector.expectEqual(ScheduledMailPayloadCodec.decode(SnoozePayload.self, from: Data(json.utf8)), wanted, "decoded")
            default:
                throw Unsupported(description: "unknown op \(input.op)")
            }
        }
        XCTAssertEqual(run, ProtocolVectorRun(ran: 39, skipped: 0, pendingIDs: []))
    }

    private struct Record: Decodable {
        let jobID: String
        let mailboxID: String
        let threadID: String
        let rfcMessageIDs: [String]
        let subject: String
        let sender: String
        let returnedAt: String
    }

    private struct RecordExpect: Decodable {
        let json: String
        let record: Record
    }

    func testVectorSnoozeReturnRecord() throws {
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime]
        let run = try ProtocolVectors.forEachCase(family: "snooze-v1", file: "return-record-v1.json") { vector in
            // The input is the Node's (the snooze it builds the record from); a device reads only the bytes.
            let expect = try vector.decodeExpect(RecordExpect.self)
            let record = expect.record
            guard let returnedAt = formatter.date(from: record.returnedAt) else {
                throw Unsupported(description: "returnedAt \(record.returnedAt)")
            }
            let decoded = try ReminderReturnRecordV1.decode(Data(expect.json.utf8))
            try vector.expectEqual(decoded, ReminderReturn(
                jobID: record.jobID, mailboxID: record.mailboxID, threadID: record.threadID, rfcMessageIDs: record.rfcMessageIDs,
                subject: record.subject, sender: record.sender, returnedAt: returnedAt
            ), "record")
        }
        XCTAssertEqual(run, ProtocolVectorRun(ran: 9, skipped: 0, pendingIDs: []))
    }
}

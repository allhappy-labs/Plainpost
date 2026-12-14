import Foundation
import PlainpostCore
import PlainpostTestSupport
import XCTest

/// Reads Protocol/scheduled-mail-v1/fixtures/payload-v1.json, the Swift twin of `TestVectorScheduledMailPayload` in
/// Services/PlainpostGo/internal/node/scheduledmail/payload_vector_test.go: the mail job kinds, the scheduled_send,
/// follow_up and bulk_mail payloads the app writes and reads, and the payload bounds. A decode case the Node refuses
/// isn't checked here (such a job is never listed), nor a bulk_mail decode (the app only writes that payload), nor a
/// bulk_mail payload that names messages or the split of one: since #46 the core writes those (a selection's bulk
/// intent, `core/policy/schedule`), and the app writes only Get Me To Zero's sweep.
/// decision-v1.json and bulk-decision-v1.json are the Node's own decisions and have Go readers only.
final class ScheduledMailVectorTests: XCTestCase {
    private struct Input: Decodable {
        let op: String
        let kind: String?
        let fields: ProtocolJSON?
        let json: String?
        let sizeBytes: Int?
        let action: String?
        let count: Int?
        let pad: Int?
    }

    private struct Expect: Decodable {
        let known: Bool?
        let json: String?
        let fields: ProtocolJSON?
        let nodeAccepts: Bool?
        let withinCap: Bool?
        let partCounts: [Int]?
        let maxPartBytes: Int?
    }

    private struct SendFields: Decodable {
        let draftID: String
        let to: [String]
        let subject: String
        let undoSend: Bool
        let draftDigest: String?
        let draftRevision: String?

        func payload() throws -> ScheduledSendPayload {
            let pin: NodeDraftPin?
            switch (draftRevision, draftDigest) {
            case let (revision?, digest?): pin = NodeDraftPin(revision: revision, digest: digest)
            case (nil, nil): pin = nil
            default: throw Unsupported(description: "the app pins a digest and a revision together")
            }
            return ScheduledSendPayload(draftID: draftID, to: to, subject: subject, undoSend: undoSend, pin: pin)
        }
    }

    private struct FollowUpFields: Decodable {
        let followUpID: String
        let draftID: String
        let alerts: Bool
        let sent: Bool
        let to: [String]
        let subject: String
        let due: Bool

        var payload: FollowUpPayload {
            FollowUpPayload(followUpID: followUpID, draftID: draftID, alerts: alerts, sent: sent, to: to, subject: subject, due: due)
        }
    }

    private struct BulkFields: Decodable {
        struct Sweep: Decodable { let cutoff: String; let keepUnread: Bool; let keepStarred: Bool }
        let action: String
        let destinationPath: String?
        let sweep: Sweep?
        let messageIDs: [String]?

        /// The sweep the app writes; nil for a payload only the core writes (message IDs).
        func payload() throws -> NodeBulkMailPayload? {
            guard let sweep else { return nil }
            guard NodeBulkMailPayload.Action(rawValue: action) == .archive else { throw Unsupported(description: "a sweep of \(action)") }
            guard let cutoff = ScheduledMailVectorTests.date(sweep.cutoff) else { throw Unsupported(description: "cutoff \(sweep.cutoff)") }
            return NodeBulkMailPayload(sweep: .init(cutoff: cutoff, keepUnread: sweep.keepUnread, keepStarred: sweep.keepStarred))
        }
    }

    private struct Unsupported: Error, CustomStringConvertible {
        let description: String
    }

    static func date(_ text: String) -> Date? {
        let fractional = ISO8601DateFormatter()
        fractional.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        let whole = ISO8601DateFormatter()
        whole.formatOptions = [.withInternetDateTime]
        return fractional.date(from: text) ?? whole.date(from: text)
    }

    private func required<T>(_ value: T?, _ what: String) throws -> T {
        guard let value else { throw Unsupported(description: "missing \(what)") }
        return value
    }

    /// Checks that `json` decodes, the way the app reads a listed job, to `fields` of `kind`.
    private func checkDecode(_ vector: ProtocolVectorCase, kind: String, json: String, fields: ProtocolJSON) throws {
        let data = Data(json.utf8)
        switch kind {
        case NodeScheduledJobKind.scheduledSend.rawValue:
            let decoded = try required(ScheduledMailPayloadCodec.decode(ScheduledSendPayload.self, from: data), "a decodable scheduled_send payload")
            try vector.expectEqual(decoded, try fields.decode(SendFields.self).payload(), "decoded payload")
        case NodeScheduledJobKind.followUp.rawValue:
            let decoded = try required(ScheduledMailPayloadCodec.decode(FollowUpPayload.self, from: data), "a decodable follow_up payload")
            try vector.expectEqual(decoded, try fields.decode(FollowUpFields.self).payload, "decoded payload")
        default:
            throw Unsupported(description: "the app doesn't read \(kind) payloads")
        }
    }

    func testVectorScheduledMailPayload() throws {
        var notRead: [String] = []
        let run = try ProtocolVectors.forEachCase(family: "scheduled-mail-v1", file: "payload-v1.json") { vector in
            let input = try vector.decodeInput(Input.self)
            let expect = try vector.decodeExpect(Expect.self)
            switch input.op {
            case "kind":
                try vector.expectEqual(NodeScheduledJobKind(rawValue: try required(input.kind, "kind")) != nil, try required(expect.known, "known"), "known")
            case "encode":
                let kind = try required(input.kind, "kind"), fields = try required(input.fields, "fields")
                let encoded: Data
                switch kind {
                case NodeScheduledJobKind.scheduledSend.rawValue: encoded = try ScheduledMailPayloadCodec.encode(try fields.decode(SendFields.self).payload())
                case NodeScheduledJobKind.followUp.rawValue: encoded = try ScheduledMailPayloadCodec.encode(fields.decode(FollowUpFields.self).payload)
                case NodeScheduledJobKind.bulkMail.rawValue:
                    guard let payload = try fields.decode(BulkFields.self).payload() else {
                        notRead.append(vector.id)
                        return
                    }
                    encoded = try payload.encoded()
                default: throw Unsupported(description: "kind \(kind)")
                }
                let json = try required(expect.json, "json")
                try vector.expectEqual(String(decoding: encoded, as: UTF8.self), json, "payload bytes")
                try vector.expectEqual(encoded.count <= ScheduledMailPayloadCodec.maximumPayloadBytes, true, "within the payload cap")
                if kind != NodeScheduledJobKind.bulkMail.rawValue {
                    try checkDecode(vector, kind: kind, json: json, fields: try required(expect.fields, "fields"))
                }
            case "decode":
                let kind = try required(input.kind, "kind")
                guard try required(expect.nodeAccepts, "nodeAccepts"), kind != NodeScheduledJobKind.bulkMail.rawValue else {
                    notRead.append(vector.id)
                    return
                }
                try checkDecode(vector, kind: kind, json: try required(input.json, "json"), fields: try required(expect.fields, "fields"))
            case "park":
                // The Node writes the parked payload; the app lists the due reminder from it.
                try checkDecode(vector, kind: NodeScheduledJobKind.followUp.rawValue, json: try required(expect.json, "json"), fields: try required(expect.fields, "fields"))
            case "size":
                // No kind: the 16384 every kind keeps; a kind: its own cap (bulk_mail's is larger, #46).
                let cap = try input.kind.map { try ScheduledMailPayloadCodec.maximumPayloadBytes(for: required(NodeScheduledJobKind(rawValue: $0), "a job kind")) }
                    ?? ScheduledMailPayloadCodec.maximumPayloadBytes
                try vector.expectEqual(try required(input.sizeBytes, "sizeBytes") <= cap, try required(expect.withinCap, "withinCap"), "within cap")
            case "split":
                // The app split a selection's IDs into jobs before #46; the core's bulk intent names them now.
                notRead.append(vector.id)
            default:
                throw Unsupported(description: "unknown op \(input.op)")
            }
        }
        XCTAssertEqual(run, ProtocolVectorRun(ran: 54, skipped: 0, pendingIDs: []))
        // The cases left to the Go reader: the decodes of what the Node refuses and every bulk_mail decode (21), and
        // the core's bulk_mail payloads that name messages (5 encodes, 2 splits).
        XCTAssertEqual(notRead.count, 28, "\(notRead)")
    }
}

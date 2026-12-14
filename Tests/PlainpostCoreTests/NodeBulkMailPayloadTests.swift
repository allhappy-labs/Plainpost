import Foundation
import Testing
@testable import PlainpostCore

@Suite struct NodeBulkMailPayloadTests {
    @Test func sweepEncodesSettingsWithSortedSnakeCaseKeys() throws {
        let payload = NodeBulkMailPayload(
            sweep: .init(cutoff: Date(timeIntervalSince1970: 1_793_700_000.7), keepUnread: false, keepStarred: true)
        )
        let json = String(decoding: try payload.encoded(), as: UTF8.self)
        #expect(json == #"{"action":"archive","sweep":{"cutoff":"2026-11-03T10:00:00Z","keep_starred":true,"keep_unread":false}}"#)
    }

    @Test func onlyTheBulkMailKindTakesTheLargerCap() {
        #expect(ScheduledMailPayloadCodec.maximumPayloadBytes(for: .bulkMail) == 163_840)
        for kind in [NodeScheduledJobKind.scheduledSend, .followUp, .snoozeReturn] {
            #expect(ScheduledMailPayloadCodec.maximumPayloadBytes(for: kind) == ScheduledMailPayloadCodec.maximumPayloadBytes)
        }
    }

    @Test func bulkMailIsAJobKind() {
        #expect(NodeScheduledJobKind(rawValue: "bulk_mail") == .bulkMail)
    }
}

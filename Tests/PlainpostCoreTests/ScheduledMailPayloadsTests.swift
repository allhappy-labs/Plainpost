import XCTest
@testable import PlainpostCore

final class ScheduledMailPayloadsTests: XCTestCase {
    func testScheduledSendPayloadUsesTheNodeKeys() throws {
        let draft = Draft(
            id: DraftID("drf_a"), accountID: AccountID("acc"), from: EmailAddress("me@x.test"),
            to: [EmailAddress("Ada Lovelace <ada@x.test>")], cc: [EmailAddress("grace@x.test")], bcc: [EmailAddress("hidden@x.test")],
            subject: "Plans", bodyPlain: "", createdBy: "local-user", aiGenerated: false, sourceThreadID: nil
        )
        let data = try ScheduledMailPayloadCodec.encode(ScheduledSendPayload(draft: draft))
        XCTAssertEqual(String(decoding: data, as: UTF8.self),
                       #"{"draft_id":"drf_a","subject":"Plans","to":["Ada Lovelace <ada@x.test>","grace@x.test"]}"#,
                       "Bcc never leaves the device in display data")
        XCTAssertEqual(ScheduledMailPayloadCodec.decode(ScheduledSendPayload.self, from: data)?.draftID, "drf_a")
    }

    /// An Undo Send job says so; a Send Later payload (above) keeps its exact bytes.
    func testUndoSendPayloadCarriesItsFlag() throws {
        let data = try ScheduledMailPayloadCodec.encode(ScheduledSendPayload(draftID: "drf_a", to: ["ada@x.test"], subject: "Plans",
                                                                             undoSend: true))
        XCTAssertEqual(String(decoding: data, as: UTF8.self),
                       #"{"draft_id":"drf_a","subject":"Plans","to":["ada@x.test"],"undo_send":true}"#)
        XCTAssertEqual(ScheduledMailPayloadCodec.decode(ScheduledSendPayload.self, from: data)?.undoSend, true)
        let sendLater = Data(#"{"draft_id":"drf_a","subject":"Plans","to":[]}"#.utf8)
        XCTAssertEqual(ScheduledMailPayloadCodec.decode(ScheduledSendPayload.self, from: sendLater)?.undoSend, false)
    }

    func testFollowUpPayloadRoundTripsAndIgnoresUnknownNodeKeys() throws {
        let payload = FollowUpPayload(followUpID: "f1", draftID: "drf_a", alerts: true, sent: false, to: ["ada@x.test"], subject: "Plans")
        let data = try ScheduledMailPayloadCodec.encode(payload)
        XCTAssertEqual(String(decoding: data, as: UTF8.self),
                       #"{"alerts":true,"draft_id":"drf_a","due":false,"follow_up_id":"f1","sent":false,"subject":"Plans","to":["ada@x.test"]}"#)
        let fromNode = Data(#"{"alerts":true,"draft_id":"drf_a","follow_up_id":"f1","sent":true,"due":true}"#.utf8)
        XCTAssertEqual(ScheduledMailPayloadCodec.decode(FollowUpPayload.self, from: fromNode)?.due, true)
        let older = Data(#"{"alerts":true,"draft_id":"drf_a","follow_up_id":"f1","sent":true,"to":[],"subject":""}"#.utf8)
        XCTAssertEqual(ScheduledMailPayloadCodec.decode(FollowUpPayload.self, from: older)?.due, false)
        var object = try XCTUnwrap(JSONSerialization.jsonObject(with: data) as? [String: Any])
        object["node"] = ["state": "due"]
        let extended = try JSONSerialization.data(withJSONObject: object)
        XCTAssertEqual(ScheduledMailPayloadCodec.decode(FollowUpPayload.self, from: extended), payload)
        XCTAssertNil(ScheduledMailPayloadCodec.decode(FollowUpPayload.self, from: Data("{}".utf8)))
    }

    func testRecipientLabel() {
        XCTAssertEqual(ScheduledMailRecipients.label([]), "No recipients")
        XCTAssertEqual(ScheduledMailRecipients.label(["Ada Lovelace <ada@x.test>"]), "Ada Lovelace")
        XCTAssertEqual(ScheduledMailRecipients.label(["\"Ada\" <ada@x.test>", "grace@x.test"]), "Ada, grace@x.test")
        XCTAssertEqual(ScheduledMailRecipients.label(["a@x.test", "b@x.test", "c@x.test", "d@x.test"]), "a@x.test, b@x.test and 2 more")
    }
}

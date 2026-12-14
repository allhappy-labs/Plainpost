import XCTest
@testable import PlainpostCore

final class SnoozeTests: XCTestCase {
    func testPayloadEncodesMode() throws {
        let cases: [(ReminderMode, String)] = [(.standard, "standard"), (.ifNoReply, "if_no_reply"), (.regardless, "regardless")]
        for (mode, wire) in cases {
            let payload = SnoozePayload(messageID: "m2", subject: "Plans", sender: "Ada", manual: false, mode: mode)
            let data = try ScheduledMailPayloadCodec.encode(payload)
            XCTAssertEqual(String(decoding: data, as: UTF8.self),
                           #"{"manual":false,"message_id":"m2","mode":"\#(wire)","sender":"Ada","subject":"Plans"}"#)
            XCTAssertEqual(ScheduledMailPayloadCodec.decode(SnoozePayload.self, from: data), payload)
        }
    }

    func testPayloadModeDefaultsToStandardWhenBuilt() {
        XCTAssertEqual(SnoozePayload(messageID: "m2", subject: "", sender: "", manual: false).mode, .standard)
    }

    func testPayloadWithoutModeDecodesAsStandardLikeTheNode() {
        // The Node runs a mode-less payload as standard (Protocol/snooze-v1 decode-missing-mode-is-standard).
        let data = Data(#"{"manual":false,"message_id":"m2","sender":"Ada","subject":"Plans"}"#.utf8)
        XCTAssertEqual(ScheduledMailPayloadCodec.decode(SnoozePayload.self, from: data),
                       SnoozePayload(messageID: "m2", subject: "Plans", sender: "Ada", manual: false, mode: .standard))
    }

    func testOnlyTheSnoozedFolderIsRecognised() {
        for (path, delimiter) in [("Plainpost/Snoozed", "/"), ("Plainpost.Snoozed", "."), ("INBOX.Plainpost.Snoozed", "."),
                                  ("INBOX/Plainpost/Snoozed", "/")] as [(String, Character)] {
            XCTAssertTrue(SnoozeFolder.isSnoozeFolder(path, delimiter: delimiter), path)
        }
        for path in ["Plainpost", "Snoozed", "Work/Snoozed", "Plainpost/Snoozed/Old", "Plainpost/Later", "INBOX", "Plainpost.Snoozed"] {
            XCTAssertFalse(SnoozeFolder.isSnoozeFolder(path, delimiter: "/"), path)
        }
    }

    func testTheServersOwnINBOXSpellingIsRecognised() {
        // The Node keeps the server's spelling of INBOX.
        XCTAssertTrue(SnoozeFolder.isSnoozeFolder("Inbox.Plainpost.Snoozed", delimiter: "."))
        XCTAssertTrue(SnoozeFolder.isSnoozeFolder("inbox/Plainpost/Snoozed", delimiter: "/"))
        XCTAssertTrue(SnoozeFolder.isSnoozeFolder("InBoX/Plainpost/Snoozed", delimiter: "/"))
        for path in ["INBOX.Plainpost/Snoozed", "INBOX/Plainpost.Snoozed", "INBOXPlainpost/Snoozed", "INBOX.Plainpost",
                     "INBOX.Snoozed", "plainpost/snoozed", "Work/Plainpost/Snoozed", "XINBOX/Plainpost/Snoozed", ""] {
            XCTAssertFalse(SnoozeFolder.isSnoozeFolder(path, delimiter: "/"), path)
            XCTAssertFalse(SnoozeFolder.isSnoozeFolder(path, delimiter: "."), path)
        }
    }

    func testAUsersOwnLookalikeFolderStaysVisible() {
        for path in ["Plainpost_Snoozed", "Plainpost:Snoozed", "Plainpost-Snoozed", "Plainpost Snoozed", "INBOX:Plainpost:Snoozed",
                     "INBOX.Plainpost-Snoozed"] {
            XCTAssertFalse(SnoozeFolder.isSnoozeFolder(path, delimiter: "/"), path)
            XCTAssertFalse(SnoozeFolder.isSnoozeFolder(path, delimiter: "."), path)
        }
    }

    func testTheDelimiterIsOnlyTheOneTheAccountsOtherFoldersShow() {
        XCTAssertEqual(SnoozeFolder.delimiter(seenIn: ["INBOX", "[Gmail]/All Mail", "Plainpost/Snoozed"]), "/")
        XCTAssertEqual(SnoozeFolder.delimiter(seenIn: ["INBOX", "INBOX.Sent", "INBOX.Plainpost", "INBOX.Plainpost.Snoozed"]), ".")
        XCTAssertNil(SnoozeFolder.delimiter(seenIn: ["INBOX", "Sent", "Plainpost/Snoozed", "Plainpost"]),
                     "the Node's own folder and parent prove nothing")
        XCTAssertNil(SnoozeFolder.delimiter(seenIn: ["INBOX", "Projects/2026", "v1.2 notes"]), "both seen: can't tell")
        XCTAssertNil(SnoozeFolder.delimiter(seenIn: ["INBOX", "Plainpost-Snoozed"]))
    }
}

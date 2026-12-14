import Foundation
import XCTest
@testable import PlainpostServiceIPC

/// Hosted Plainpost Sync (P1-6 Task 5): the commands for search settings, the data export,
/// the erase authorization, cancelling a scheduled erase and leaving an erased hosted Node
/// go out as version 4, so an older service refuses them; the export fits the reply bound.
final class PlainpostNodeTrustCommandTests: XCTestCase {
    static let mailboxID = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"

    static let hostedCommands: [PlainpostNodeTrustCommand] = [
        .searchSettings,
        .updateSearchSettings(PlainpostNodeSearchSettingsUpdate(bodyIndex: true, overrides: [
            .init(logicalMailboxID: mailboxID, override: "off", bodyIndex: false, rebuilding: false),
        ])),
        .dataExport, .eraseAuthorization, .leaveErasedHostedNode, .cancelEraseSchedule,
    ]

    func testHostedCommandsGoOutAsVersionFourAndAnOlderServiceRefusesThem() throws {
        XCTAssertEqual(PlainpostNodeTrustCommand.hostedVersion, 4)
        for command in Self.hostedCommands {
            XCTAssertEqual(command.wireVersion, PlainpostNodeTrustCommand.hostedVersion, command.description)
            let wire = try command.encoded()
            let text = String(decoding: wire, as: UTF8.self)
            XCTAssertTrue(text.contains("\"version\":4"), text)
            XCTAssertEqual(try PlainpostNodeTrustCommand.decode(wire), command)
            for lower in [1, 3] {
                let relabelled = Data(text.replacingOccurrences(of: "\"version\":4", with: "\"version\":\(lower)").utf8)
                XCTAssertThrowsError(try PlainpostNodeTrustCommand.decode(relabelled)) { error in
                    XCTAssertEqual(error as? PlainpostServiceClientError, .operationFailed)
                }
            }
        }
        // The older commands keep their versions.
        XCTAssertEqual(PlainpostNodeTrustCommand.state.wireVersion, 1)
        XCTAssertEqual(PlainpostNodeTrustCommand.linkChallenge.wireVersion, 3)
        // No mail account ID in a description.
        XCTAssertEqual(Self.hostedCommands.map(\.description), ["searchSettings", "updateSearchSettings", "dataExport", "eraseAuthorization", "leaveErasedHostedNode", "cancelEraseSchedule"])
    }

    func testTheHostedRepliesRoundTrip() throws {
        let settings = PlainpostNodeSearchSettings(bodyIndex: true, accounts: [
            .init(logicalMailboxID: Self.mailboxID, override: "inherit", bodyIndex: true, rebuilding: true),
        ])
        let outcomes: [PlainpostNodeTrustReply.Outcome] = [
            .searchSettings(settings), .dataExport(Data("{\"kind\":\"node-account.data-export.v1\"}".utf8)),
            .eraseAuthorization(Data("{\"kind\":\"node-account.erase-authorization.v1\"}".utf8)),
            .eraseScheduleCancelled(true), .eraseScheduleCancelled(false),
        ]
        for outcome in outcomes {
            let reply = PlainpostNodeTrustReply(state: .none, outcome: outcome)
            XCTAssertEqual(try PlainpostNodeTrustReply.decode(reply.encoded()), reply)
        }
    }

    /// A device's last-seen day crosses XPC in the state; an older service's state, which has
    /// none, reads as unknown (no hint), and an older app reading a newer state sets it aside.
    func testADevicesLastSeenDayCrossesXPCAndAnOlderServiceLeavesItUnknown() throws {
        var state = PlainpostNodeAccountState(membership: .member, hasSession: true, devices: [
            .init(id: "11111111-1111-4111-8111-111111111111", platform: "ios", label: "Olha's iPhone", isThisDevice: false, lastSeenDay: "2026-10-20"),
            .init(id: "33333333-3333-4333-8333-333333333333", platform: "macos", label: nil, isThisDevice: true),
        ])
        let reply = PlainpostNodeTrustReply(state: state, outcome: .none)
        XCTAssertEqual(try PlainpostNodeTrustReply.decode(reply.encoded()), reply)

        // What an older service sends: the same state with no lastSeenDay anywhere.
        var envelope = try XCTUnwrap(JSONSerialization.jsonObject(with: reply.encoded()) as? [String: Any])
        var wireReply = try XCTUnwrap(envelope["reply"] as? [String: Any])
        var wireState = try XCTUnwrap(wireReply["state"] as? [String: Any])
        wireState["devices"] = try XCTUnwrap(wireState["devices"] as? [[String: Any]]).map { $0.filter { $0.key != "lastSeenDay" } }
        wireReply["state"] = wireState
        envelope["reply"] = wireReply
        let older = try JSONSerialization.data(withJSONObject: envelope)
        XCTAssertFalse(String(decoding: older, as: UTF8.self).contains("lastSeenDay"))
        state.devices[0] = .init(id: "11111111-1111-4111-8111-111111111111", platform: "ios", label: "Olha's iPhone", isThisDevice: false)
        XCTAssertEqual(try PlainpostNodeTrustReply.decode(older).state, state)
    }

    func testTheExportAndTheEraseAuthorizationNeverShowInAMirrorOrDump() {
        let secret = "SECRET-RECORD-BYTES"
        for outcome: PlainpostNodeTrustReply.Outcome in [.dataExport(Data(secret.utf8)), .eraseAuthorization(Data(secret.utf8))] {
            let reply = PlainpostNodeTrustReply(state: .none, outcome: outcome)
            var dumped = ""
            dump(reply, to: &dumped)
            var texts = [dumped, String(describing: reply), String(reflecting: reply), String(describing: outcome)]
            texts += Mirror(reflecting: outcome).children.map { String(describing: $0.value) }
            for text in texts {
                XCTAssertFalse(text.contains(secret), text)
                // The bytes, not just as text: dump of `Data` lists each byte.
                XCTAssertFalse(text.contains("83"), text)
                XCTAssertTrue(text.contains("redacted"), text)
            }
            XCTAssertEqual(Mirror(reflecting: outcome).displayStyle, .enum)
            XCTAssertEqual(Mirror(reflecting: outcome).children.count, 1)
        }
        // The join code's link (its secret) doesn't either.
        let code = PlainpostNodeTrustReply.Outcome.code(.init(url: "plainpost-join:v1?SECRET-CODE", expiresAt: Date(timeIntervalSince1970: 0)))
        var dumpedCode = ""
        dump(PlainpostNodeTrustReply(state: .none, outcome: code), to: &dumpedCode)
        for text in [dumpedCode, String(describing: code), String(reflecting: code)] {
            XCTAssertFalse(text.contains("SECRET-CODE"), text)
            XCTAssertTrue(text.contains("redacted"), text)
        }
        // Other outcomes still show what they are.
        XCTAssertTrue(String(describing: PlainpostNodeTrustReply.Outcome.eraseScheduleCancelled(true)).contains("true"))
    }

    func testAnExportLargerThanTheReplyBoundStillDecodes() throws {
        XCTAssertEqual(PlainpostNodeTrustReply.maximumReplySize, 12 * 1_048_576)
        // P1-2 caps the export at 7 MiB; base64 inside the reply stays under 12 MiB.
        let export = Data(repeating: 0x7b, count: 7 * 1_048_576)
        let reply = PlainpostNodeTrustReply(state: .none, outcome: .dataExport(export))
        let wire = try reply.encoded()
        XCTAssertGreaterThan(wire.count, PlainpostNodeTrustCommand.maximumEncodedSize)
        XCTAssertLessThanOrEqual(wire.count, PlainpostNodeTrustReply.maximumReplySize)
        XCTAssertEqual(try PlainpostNodeTrustReply.decode(wire), reply)
        // Over the bound neither side takes it.
        let tooLarge = PlainpostNodeTrustReply(state: .none, outcome: .dataExport(Data(repeating: 0x7b, count: 10 * 1_048_576)))
        XCTAssertThrowsError(try tooLarge.encoded())
        XCTAssertThrowsError(try PlainpostNodeTrustReply.decode(Data(repeating: 0x20, count: PlainpostNodeTrustReply.maximumReplySize + 1)))
    }
}

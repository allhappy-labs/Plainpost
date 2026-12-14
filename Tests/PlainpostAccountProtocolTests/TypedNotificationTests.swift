import CryptoKit
import Foundation
@testable import PlainpostAccountProtocol
import XCTest

final class TypedNotificationTests: XCTestCase {
    private func vectors() throws -> [[String: Any]] {
        let root = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        let data = try Data(contentsOf: root.appendingPathComponent("Protocol/node-notification-v1/fixtures/content-v3.json"))
        return try XCTUnwrap((try JSONSerialization.jsonObject(with: data) as? [String: Any])?["vectors"] as? [[String: Any]])
    }

    private func hex(_ value: String) -> Data {
        var data = Data(); var index = value.startIndex
        while index < value.endIndex { let next = value.index(index, offsetBy: 2); data.append(UInt8(value[index..<next], radix: 16)!); index = next }
        return data
    }

    func testGoContentVectorsDecodeWithTheirKind() throws {
        for vector in try vectors() {
            let content = try RichNotificationEnvelope.parseContentForTesting(hex(try XCTUnwrap(vector["plaintextHex"] as? String)))
            XCTAssertEqual(content.kind.rawValue, UInt8(try XCTUnwrap(vector["kind"] as? Int)))
            XCTAssertEqual(content.sender, vector["sender"] as? String)
            let hints = RichNotificationEnvelope.Hints(
                accountAddress: (vector["accountAddress"] as? String).flatMap { $0.isEmpty ? nil : $0 },
                fromAddress: (vector["fromAddress"] as? String).flatMap { $0.isEmpty ? nil : $0 },
                listUnsubscribe: vector["listUnsubscribe"] as? Bool ?? false
            )
            XCTAssertEqual(content.hints, hints, vector["name"] as? String ?? "")
        }
    }

    func testServiceNoticeHasText() {
        XCTAssertEqual(PlainpostNotificationKind.serviceNotice.rawValue, 6)
        XCTAssertEqual(PlainpostNotificationKind.serviceNotice.wireName, "service_notice")
        XCTAssertEqual(PlainpostNotificationKind.serviceNotice.genericText, "Plainpost Sync will erase your data soon. Open Plainpost to keep it.")
    }

    func testHintedVectorIsNewMail() throws {
        let vector = try XCTUnwrap(try vectors().first { $0["name"] as? String == "new_mail_with_hints" })
        let content = try RichNotificationEnvelope.parseContentForTesting(hex(try XCTUnwrap(vector["plaintextHex"] as? String)))
        XCTAssertEqual(content.kind, .newMail)
        XCTAssertEqual(content.hints.fromAddress, "news@list.example.test")
        XCTAssertEqual(content.hints.accountAddress, "me@example.test")
        XCTAssertTrue(content.hints.listUnsubscribe)
        XCTAssertEqual(content.subject, "Lunch?")
    }

    func testMalformedHintBlocksAreRefused() throws {
        let hinted = hex(try XCTUnwrap(try vectors().first { $0["name"] as? String == "new_mail_unknown_flag_bit_is_ignored" }?["plaintextHex"] as? String))
        XCTAssertNoThrow(try RichNotificationEnvelope.parseContentForTesting(hinted))
        // Everything up to the block's uint16 length: `02 A4 ... expires`, then `00 03 03 01 80`.
        let prefix = hinted.dropLast(5)
        func parse(_ block: [UInt8]) throws -> RichNotificationEnvelope.Content {
            var value = Data(prefix); value.append(contentsOf: block)
            return try RichNotificationEnvelope.parseContentForTesting(value)
        }
        XCTAssertEqual(try parse([0, 0]).hints, RichNotificationEnvelope.Hints(), "an empty block is valid")
        XCTAssertEqual(try parse([0, 5, 0x7F, 3, 9, 9, 9]).hints, RichNotificationEnvelope.Hints(), "an unknown tag is skipped")
        XCTAssertEqual(try parse([0, 3, 3, 1, 0x81]).hints.listUnsubscribe, true, "an unknown flag bit is ignored")
        for (name, block) in [
            ("no block length", []), ("half a block length", [0]),
            ("declared past the end", [0, 6, 1, 3, 97, 64, 98]), ("declared short of the end", [0, 4, 1, 3, 97, 64, 98]),
            ("entry past the block", [0, 2, 1, 9]), ("lone tag", [0, 1, 1]),
            ("duplicate tag", [0, 6, 3, 1, 1, 3, 1, 1]), ("empty address", [0, 2, 1, 0]), ("empty flags", [0, 2, 3, 0]),
            ("NUL in address", [0, 5, 2, 3, 97, 0, 98]), ("invalid UTF-8", [0, 5, 2, 3, 97, 0xFF, 98])
        ] as [(String, [UInt8])] {
            XCTAssertThrowsError(try parse(block), name)
        }
    }

    func testPaddingFillsTheFixedSizeAndIsSkipped() throws {
        for name in ["new_mail_with_hints", "new_mail_flags_only", "new_mail_minimum_padding"] {
            let vector = try XCTUnwrap(try vectors().first { $0["name"] as? String == name })
            let plaintext = hex(try XCTUnwrap(vector["plaintextHex"] as? String))
            XCTAssertEqual(plaintext.count, 1024, name)
            XCTAssertNoThrow(try RichNotificationEnvelope.parseContentForTesting(plaintext), name)
        }
    }

    func testExtensionRendersAPaddedHintedEnvelope() throws {
        let hints = RichNotificationEnvelope.Hints(accountAddress: "me@example.test", fromAddress: "news@example.test", listUnsubscribe: true)
        let fixture = try TypedEnvelopeFixture.make(kind: .newMail, hints: hints)
        let rendered = try NotificationServicePresentation.render(userInfo: fixture.userInfo, context: fixture.context(policy: .rich), now: fixture.now)
        XCTAssertNotEqual(rendered, .fallback)
        XCTAssertFalse(rendered.isQuiet)
        XCTAssertEqual(rendered.title, "No reply from Ada yet")
    }

    func testA2AndA3CarryNoHints() throws {
        for vector in try vectors() where !(vector["name"] as? String ?? "").hasPrefix("new_mail_") {
            XCTAssertEqual(try RichNotificationEnvelope.parseContentForTesting(hex(try XCTUnwrap(vector["plaintextHex"] as? String))).hints, RichNotificationEnvelope.Hints())
        }
    }

    func testSealedHintsOpenThroughTheEnvelope() throws {
        let hints = RichNotificationEnvelope.Hints(accountAddress: "me@example.test", fromAddress: "news@example.test", listUnsubscribe: true)
        let fixture = try TypedEnvelopeFixture.make(kind: .newMail, hints: hints)
        let wire = try AccountWireCodec.decodeBase64URL(try XCTUnwrap(fixture.userInfo["plainpost.envelope"] as? String))
        XCTAssertNil(wire.range(of: Data("example.test".utf8)), "hints stay inside the ciphertext")
        XCTAssertEqual(wire.count, 380 + 2 + 1024 + 16 + 64, "every hinted envelope is one size")
        let opened = try RichNotificationEnvelope.open(wire, recipientAgreementPrivateKey: fixture.recipientKey.rawRepresentation, authority: fixture.authority, now: fixture.now)
        XCTAssertEqual(opened.content.hints, hints)
        XCTAssertThrowsError(try TypedEnvelopeFixture.make(kind: .followUpDue, hints: hints), "typed events carry no hints")
        XCTAssertThrowsError(try TypedEnvelopeFixture.make(kind: .newMail, hints: .init(accountAddress: String(repeating: "a", count: 255))), "past the bound")
    }

    func testUnknownKindFallsBack() throws {
        var plaintext = hex(try XCTUnwrap(try vectors().first { ($0["kind"] as? Int) == 1 }?["plaintextHex"] as? String))
        plaintext[2] = 9
        XCTAssertThrowsError(try RichNotificationEnvelope.parseContentForTesting(plaintext))
        plaintext[2] = 0
        XCTAssertThrowsError(try RichNotificationEnvelope.parseContentForTesting(plaintext), "0xA3 never carries new mail")
    }

    func testOldFormatStillRendersAsMail() throws {
        let content = try RichNotificationEnvelope.parseContentForTesting(hex(try XCTUnwrap(try vectors().first { ($0["kind"] as? Int) == 0 }?["plaintextHex"] as? String)))
        XCTAssertEqual(content.kind, .newMail)
    }

    func testSealedTypedEnvelopeRendersPerKindAndHonoursPreferences() throws {
        let fixture = try TypedEnvelopeFixture.make(kind: .followUpDue)
        var context = fixture.context(policy: .rich)
        let rich = try NotificationServicePresentation.render(userInfo: fixture.userInfo, context: context, now: fixture.now)
        XCTAssertEqual(rich.title, "No reply from Ada yet")
        XCTAssertEqual(rich.categoryIdentifier, "PLAINPOST_FOLLOW_UP")
        let generic = try NotificationServicePresentation.render(userInfo: try TypedEnvelopeFixture.make(kind: .followUpDue).userInfo, context: fixture.context(policy: .generic), now: fixture.now)
        XCTAssertEqual(generic.body, "A follow-up reminder is due.")
        context = try TypedEnvelopeFixture.make(kind: .followUpDue).context(policy: .rich)
        context.disabledKinds = [.followUpDue]
        let muted = try NotificationServicePresentation.render(userInfo: try TypedEnvelopeFixture.make(kind: .followUpDue).userInfo, context: context, now: fixture.now)
        XCTAssertTrue(muted.isQuiet, "a kind turned off arrives quietly")
        XCTAssertEqual(muted.title, "No reply from Ada yet", "with its real text, never the generic one")
    }

    func testKindPreferencesRoundTripThroughJSON() throws {
        let preferences = NotificationKindPreferences(disabled: [.snoozeReturned])
        XCTAssertEqual(try JSONDecoder().decode(NotificationKindPreferences.self, from: JSONEncoder().encode(preferences)), preferences)
    }

    func testReminderKindIsNeverFiltered() throws {
        let silencing = NotificationMailFilterRecord(policyByAddress: ["me@example.test": .none], claimingCategories: [], pinnedImportant: [], pinnedElsewhere: [])
        let reminder = try TypedEnvelopeFixture.make(kind: .snoozeReturned)
        var context = reminder.context(policy: .rich)
        context.mailFilter = silencing
        let rendered = try NotificationServicePresentation.render(userInfo: reminder.userInfo, context: context, now: reminder.now)
        XCTAssertNotEqual(rendered, .fallback)
        XCTAssertFalse(rendered.isQuiet, "a reminder coming back always alerts")

        let hints = RichNotificationEnvelope.Hints(accountAddress: "me@example.test", fromAddress: "grace.hopper@example.test")
        let mail = try TypedEnvelopeFixture.make(kind: .newMail, hints: hints)
        var mailContext = mail.context(policy: .rich)
        mailContext.mailFilter = silencing
        let quiet = try NotificationServicePresentation.render(userInfo: mail.userInfo, context: mailContext, now: mail.now)
        XCTAssertTrue(quiet.isQuiet, "the same account's new mail is silent under None")
        XCTAssertNil(quiet.senderAddress, "quiet mail is no communication notification (no photo, no donation)")
        XCTAssertNil(quiet.senderName)
        XCTAssertNotEqual(quiet.body, NotificationPresentation.fallback.body, "filtered mail keeps its real text, not the generic one")
        XCTAssertFalse(quiet.body.isEmpty)
    }

    /// The sender a new-mail alert shows with its photo (issue #5): its From address from the
    /// sealed hints, its name as the title shows it. Only when the preview names the sender.
    func testNewMailNamesItsSenderForTheAvatarOnlyWhenThePreviewShowsTheSender() throws {
        let hints = RichNotificationEnvelope.Hints(accountAddress: "me@example.test", fromAddress: "Grace.Hopper@Example.test")
        for policy in [NotificationPreviewPolicy.rich, .senderAndSubject] {
            let mail = try TypedEnvelopeFixture.make(kind: .newMail, sender: "Grace Hopper <grace.hopper@example.test>", hints: hints)
            let rendered = try NotificationServicePresentation.render(userInfo: mail.userInfo, context: mail.context(policy: policy), now: mail.now)
            XCTAssertEqual(rendered.senderAddress, "Grace.Hopper@Example.test", "\(policy)")
            XCTAssertEqual(rendered.senderName, "Grace Hopper")
            XCTAssertEqual(rendered.senderName, rendered.title)
        }
        let generic = try TypedEnvelopeFixture.make(kind: .newMail, sender: "Grace Hopper <grace.hopper@example.test>", hints: hints)
        let hidden = try NotificationServicePresentation.render(userInfo: generic.userInfo, context: generic.context(policy: .generic), now: generic.now)
        XCTAssertNil(hidden.senderAddress, "a generic preview shows no sender, so no photo")
        XCTAssertNil(hidden.senderName)
    }

    func testWithoutAFromHintTheSendersOwnAddressIsUsedAndOtherKindsNameNoSender() throws {
        let mail = try TypedEnvelopeFixture.make(kind: .newMail, sender: "Grace Hopper <grace@example.test>")
        let rendered = try NotificationServicePresentation.render(userInfo: mail.userInfo, context: mail.context(policy: .rich), now: mail.now)
        XCTAssertEqual(rendered.senderAddress, "grace@example.test")
        let nameOnly = try TypedEnvelopeFixture.make(kind: .newMail, sender: "Grace Hopper")
        XCTAssertNil(try NotificationServicePresentation.render(userInfo: nameOnly.userInfo, context: nameOnly.context(policy: .rich), now: nameOnly.now).senderAddress, "no address: no photo")
        let reminder = try TypedEnvelopeFixture.make(kind: .followUpDue)
        XCTAssertNil(try NotificationServicePresentation.render(userInfo: reminder.userInfo, context: reminder.context(policy: .rich), now: reminder.now).senderAddress, "a reminder is not from a sender")
    }
}

/// Seals one typed envelope with the same deterministic keys as `NotificationServicePresentationTests`.
private struct TypedEnvelopeFixture {
    let userInfo: [AnyHashable: Any]
    let now = Date(timeIntervalSince1970: 1_787_227_320)
    let authority: RichNotificationEnvelope.Authority
    let recipientKey: P256.KeyAgreement.PrivateKey

    static func make(kind: PlainpostNotificationKind, sender: String = "No reply from Ada yet", hints: RichNotificationEnvelope.Hints = .init()) throws -> Self {
        let producerKey = try P256.Signing.PrivateKey(rawRepresentation: Data(repeating: 0, count: 31) + Data([3]))
        let recipientKey = try P256.KeyAgreement.PrivateKey(rawRepresentation: Data(repeating: 0, count: 31) + Data([2]))
        let recipient = try AccountDeviceID("20000000-0000-4000-8000-000000000002")
        let producer = try AccountDeviceID("30000000-0000-4000-8000-000000000003")
        let wire = try RichNotificationEnvelope.seal(
            recipientRoutingHandle: Data(repeating: 8, count: 32), recipientAgreementPublicKey: recipientKey.publicKey.x963Representation,
            recipientDeviceID: recipient, producerDeviceID: producer, logicalMailboxID: Data(repeating: 4, count: 32),
            trustEpoch: 1, trustRevision: 1, producerAssignmentGeneration: 1, trustHead: Data(repeating: 1, count: 32), policyVersion: 1,
            messageDigest: Data(repeating: 5, count: 32), replayID: Data((0..<32).map { _ in UInt8.random(in: 1...255) }), collapseDigest: Data(repeating: 6, count: 32),
            mailboxToken: "mailbox", threadToken: "thread", messageToken: "message", sender: sender, subject: "Lunch?", preview: "", badge: 2,
            kind: kind, hints: hints, now: Date(timeIntervalSince1970: 1_787_227_320),
            producerSigningPublicKey: producerKey.publicKey.x963Representation,
            sign: { try producerKey.signature(for: $0).rawRepresentation })
        let authority = try RichNotificationEnvelope.Authority(recipientDeviceID: recipient, producerDeviceID: producer, producerSigningPublicKey: producerKey.publicKey.x963Representation)
        return Self(userInfo: ["plainpost.envelope": AccountWireCodec.encodeBase64URL(wire)], authority: authority, recipientKey: recipientKey)
    }

    func context(policy: NotificationPreviewPolicy) -> NotificationServicePresentation.Context {
        NotificationServicePresentation.Context(recipientAgreementPrivateKey: recipientKey.rawRepresentation, authority: authority, trustEpoch: 1, trustRevision: 1, trustHead: Data(repeating: 1, count: 32), policy: policy, replay: InMemoryNotificationReplayStore())
    }
}

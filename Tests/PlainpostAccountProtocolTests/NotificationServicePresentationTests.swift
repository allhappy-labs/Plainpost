import CryptoKit
import Foundation
import XCTest
@testable import PlainpostAccountProtocol

final class NotificationServicePresentationTests: XCTestCase {
    func testNotificationCompletionGateDeliversOnlyOnceAndClearsHandler() {
        var delivered: [Int] = []
        let gate = NotificationCompletionGate<Int> { delivered.append($0) }

        XCTAssertTrue(gate.finish(1))
        XCTAssertFalse(gate.finish(2))
        XCTAssertEqual(delivered, [1])
    }

    func testReplayEntryExpiresAfterTwentyFourHours() {
        let clock = ReplayTestClock(Date(timeIntervalSince1970: 1_800_000_000))
        let replay = InMemoryNotificationReplayStore(capacity: 2, clock: { clock.now })
        let replayID = Data(repeating: 0x61, count: 32)

        XCTAssertTrue(replay.claim(replayID))
        XCTAssertFalse(replay.claim(replayID))
        clock.now.addTimeInterval(24 * 60 * 60 + 1)
        XCTAssertTrue(replay.claim(replayID), "expired replay identifiers must not remain accepted forever")
    }

    #if canImport(Security)
    func testKeychainReplayPurgesEntriesOlderThanTwentyFourHours() {
        let clock = ReplayTestClock(Date(timeIntervalSince1970: 1_800_000_000))
        let replayID = Data(repeating: 0x62, count: 32)
        let backing = TimedReplayBacking(records: [replayID: clock.now.addingTimeInterval(-InMemoryNotificationReplayStore.lifetime - 1)])
        let replay = NotificationReplayKeychainStore(backing: backing, clock: { clock.now })

        XCTAssertTrue(replay.claim(replayID), "expired keychain replay identifiers must be reclaimed")
        XCTAssertTrue(backing.contains(replayID))
    }
    #endif

    func testMalformedEnvelopeLeavesGenericFallbackAndNeverLeaksCiphertext() throws {
        let original = NotificationServicePresentation.fallback
        let result = try NotificationServicePresentation.render(
            userInfo: ["plainpost.envelope": AccountWireCodec.encodeBase64URL(Data("not-an-envelope".utf8))],
            context: .testFixture(policy: .rich),
            now: Date(timeIntervalSince1970: 1_700_000_000)
        )

        XCTAssertEqual(result, original)
        XCTAssertFalse(result.body.contains("not-an-envelope"))
        XCTAssertNil(result.deepLinkToken)
    }

    func testReplayIsRejectedWithoutChangingFallback() throws {
        let (wire, base) = try fixtureContext(policy: .generic)
        let now = Date(timeIntervalSince1970: 1_787_227_320)
        let first = try NotificationServicePresentation.render(userInfo: envelopeInfo(wire), context: base, now: now)
        let second = try NotificationServicePresentation.render(userInfo: envelopeInfo(wire), context: base, now: now)
        XCTAssertNotEqual(first, .fallback)
        XCTAssertEqual(second, .fallback)
    }

    func testPoliciesProduceBoundedPrivacySafePresentationAndOpaqueGrouping() throws {
        let (wire, richContext) = try fixtureContext(policy: .rich)
        let now = Date(timeIntervalSince1970: 1_787_227_320)
        let rich = try NotificationServicePresentation.render(userInfo: envelopeInfo(wire), context: richContext, now: now)
        XCTAssertEqual(rich.title, "sender")
        XCTAssertNil(rich.subtitle)
        XCTAssertEqual(rich.body, "subject — preview")
        XCTAssertEqual(rich.badge, 1)
        XCTAssertTrue(rich.threadIdentifier?.hasPrefix("plainpost-mail-") == true)
        XCTAssertEqual(rich.categoryIdentifier, "PLAINPOST_MAIL")
        XCTAssertEqual(rich.deepLinkToken, "message")

        let (_, senderSubjectContext) = try fixtureContext(policy: .senderAndSubject)
        let senderSubject = try NotificationServicePresentation.render(userInfo: envelopeInfo(wire), context: senderSubjectContext, now: now)
        XCTAssertEqual(senderSubject.title, "sender")
        XCTAssertNil(senderSubject.subtitle)
        XCTAssertEqual(senderSubject.body, "subject")

        let (_, genericContext) = try fixtureContext(policy: .generic)
        let generic = try NotificationServicePresentation.render(userInfo: envelopeInfo(wire), context: genericContext, now: now)
        XCTAssertNil(generic.title)
        XCTAssertNil(generic.subtitle)
        XCTAssertEqual(generic.body, "New mail is available.")

        let (_, offContext) = try fixtureContext(policy: .off)
        XCTAssertEqual(try NotificationServicePresentation.render(userInfo: envelopeInfo(wire), context: offContext, now: now), .fallback)
    }

    /// A pushed new-mail alert reads like the app's own: the sender's display
    /// name as title, and "Subject — preview" as body.
    func testNewMailAlertMatchesTheAppsLocalAlert() {
        XCTAssertEqual(NotificationServicePresentation.newMailSender("Oleh Vdovenko <oleg.vdovenko@example.com>"), "Oleh Vdovenko")
        XCTAssertEqual(NotificationServicePresentation.newMailSender("\"Vdovenko, Oleh\" <o@example.com>"), "Vdovenko, Oleh")
        XCTAssertEqual(NotificationServicePresentation.newMailSender("<o@example.com>"), "o@example.com")
        XCTAssertEqual(NotificationServicePresentation.newMailSender("o@example.com"), "o@example.com")
        XCTAssertEqual(NotificationServicePresentation.newMailBody(subject: "test", preview: "hello Best regards"), "test — hello Best regards")
        XCTAssertEqual(NotificationServicePresentation.newMailBody(subject: " ", preview: "hello"), "(No subject) — hello")
        XCTAssertEqual(NotificationServicePresentation.newMailBody(subject: "test", preview: ""), "test")
    }

    func testOnlyOffPolicySuppressesGenericFallbackAlert() {
        XCTAssertTrue(NotificationServicePresentation.shouldSuppressFallback(policy: .off))
        XCTAssertFalse(NotificationServicePresentation.shouldSuppressFallback(policy: .rich))
        XCTAssertFalse(NotificationServicePresentation.shouldSuppressFallback(policy: .senderAndSubject))
        XCTAssertFalse(NotificationServicePresentation.shouldSuppressFallback(policy: .generic))
    }

    func testGroupingUsesMailboxAndConversationNotMessageIdentity() {
        let first = NotificationServicePresentation.groupIdentifier(mailboxToken: "mailbox", threadToken: "thread")
        let secondMessage = NotificationServicePresentation.groupIdentifier(mailboxToken: "mailbox", threadToken: "thread")
        let otherConversation = NotificationServicePresentation.groupIdentifier(mailboxToken: "mailbox", threadToken: "other-thread")
        XCTAssertEqual(first, secondMessage)
        XCTAssertNotEqual(first, otherConversation)
    }

    func testTrustRotationAndExpiryKeepGenericFallback() throws {
        let (wire, context) = try fixtureContext(policy: .rich)
        let now = Date(timeIntervalSince1970: 1_787_227_320)
        let rotated = NotificationServicePresentation.Context(recipientAgreementPrivateKey: context.recipientAgreementPrivateKey, authority: context.authority, trustEpoch: context.trustEpoch + 1, trustRevision: context.trustRevision, trustHead: context.trustHead, policy: context.policy, replay: InMemoryNotificationReplayStore())
        XCTAssertEqual(try NotificationServicePresentation.render(userInfo: envelopeInfo(wire), context: rotated, now: now), .fallback)
        XCTAssertEqual(try NotificationServicePresentation.render(userInfo: envelopeInfo(wire), context: context, now: now.addingTimeInterval(901)), .fallback)
    }

    /// Batch 7: a Node-account iPhone's one context opens any mailbox of its Node, and
    /// nothing another producer signed (the envelope's producer must be the context's) or
    /// at another head.
    func testTheNodeAccountContextOpensAnyMailboxOfItsNodeOnly() throws {
        let (wire, context) = try fixtureContext(policy: .rich)
        let now = Date(timeIntervalSince1970: 1_787_227_320)
        let selected = try NotificationServicePresentation.render(userInfo: envelopeInfo(wire), context: context, now: now)
        XCTAssertEqual(selected.title, "sender")
        XCTAssertEqual(try NotificationServicePresentation.render(userInfo: envelopeInfo(wire), context: context, now: now), .fallback, "the same envelope again is a replay")
        // Another producer's key or ID, or another head: the generic fallback.
        let otherProducer = try RichNotificationEnvelope.Authority(recipientDeviceID: AccountDeviceID("20000000-0000-4000-8000-000000000002"), nodeID: AccountDeviceID("30000000-0000-4000-8000-000000000009"), nodeSigningPublicKey: P256.Signing.PrivateKey().publicKey.x963Representation)
        let foreign = NotificationServicePresentation.Context(recipientAgreementPrivateKey: context.recipientAgreementPrivateKey, authority: otherProducer, trustEpoch: context.trustEpoch, trustRevision: context.trustRevision, trustHead: context.trustHead, policy: .rich, replay: InMemoryNotificationReplayStore())
        XCTAssertEqual(try NotificationServicePresentation.render(userInfo: envelopeInfo(wire), context: foreign, now: now), .fallback)
        let staleHead = NotificationServicePresentation.Context(recipientAgreementPrivateKey: context.recipientAgreementPrivateKey, authority: context.authority, trustEpoch: context.trustEpoch, trustRevision: context.trustRevision + 1, trustHead: context.trustHead, policy: .rich, replay: InMemoryNotificationReplayStore())
        XCTAssertEqual(try NotificationServicePresentation.render(userInfo: envelopeInfo(wire), context: staleHead, now: now), .fallback)
        // The record shape of that context.
        XCTAssertNoThrow(try NotificationMailboxContextRecord(logicalMailboxID: NotificationMailboxContextRecord.anyMailbox, recipientAgreementPrivateKey: Data(repeating: 2, count: 32), recipientDeviceID: "20000000-0000-4000-8000-000000000002", producerDeviceID: "30000000-0000-4000-8000-000000000003", producerSigningPublicKey: P256.Signing.PrivateKey(rawRepresentation: Data(repeating: 0, count: 31) + Data([3])).publicKey.x963Representation, assignmentGeneration: 1, trustEpoch: 1, trustRevision: 1, trustHead: Data(repeating: 1, count: 32), policy: .rich))
    }

    /// Every fallback names its reason; the presentation stays the generic one.
    func testEachFallbackNamesItsReason() throws {
        let now = Date(timeIntervalSince1970: 1_787_227_320)
        let (wire, context) = try fixtureContext(policy: .rich)
        func reason(_ info: [AnyHashable: Any], _ context: NotificationServicePresentation.Context, at time: Date = now) -> NotificationFallbackReason? {
            let outcome = NotificationServicePresentation.evaluate(userInfo: info, context: context, now: time)
            if outcome.fallbackReason != nil { XCTAssertEqual(outcome.presentation, .fallback) }
            return outcome.fallbackReason
        }
        func with(_ context: NotificationServicePresentation.Context, authority: RichNotificationEnvelope.Authority? = nil, epoch: UInt64? = nil, revision: UInt64? = nil, head: Data? = nil, policy: NotificationPreviewPolicy? = nil, key: Data? = nil) -> NotificationServicePresentation.Context {
            NotificationServicePresentation.Context(recipientAgreementPrivateKey: key ?? context.recipientAgreementPrivateKey, authority: authority ?? context.authority, trustEpoch: epoch ?? context.trustEpoch, trustRevision: revision ?? context.trustRevision, trustHead: head ?? context.trustHead, policy: policy ?? context.policy, replay: InMemoryNotificationReplayStore())
        }
        let nodeKey = try P256.Signing.PrivateKey(rawRepresentation: Data(repeating: 0, count: 31) + Data([3])).publicKey.x963Representation

        XCTAssertEqual(reason(envelopeInfo(wire), with(context, policy: .off)), .policyOff)
        XCTAssertEqual(reason([:], with(context)), .noEnvelopeField)
        XCTAssertEqual(reason(["plainpost.envelope": "not base64url!"], with(context)), .envelopeUndecodable)
        XCTAssertEqual(reason(["plainpost.envelope": AccountWireCodec.encodeBase64URL(Data(repeating: 1, count: 4097))], with(context)), .envelopeTooLarge)
        XCTAssertEqual(reason(["plainpost.envelope": AccountWireCodec.encodeBase64URL(Data("not-an-envelope".utf8))], with(context)), .envelopeMalformed)
        let otherRecipient = try RichNotificationEnvelope.Authority(recipientDeviceID: AccountDeviceID("20000000-0000-4000-8000-000000000009"), nodeID: AccountDeviceID("30000000-0000-4000-8000-000000000003"), nodeSigningPublicKey: nodeKey)
        XCTAssertEqual(reason(envelopeInfo(wire), with(context, authority: otherRecipient)), .envelopeForAnotherDevice)
        let otherProducer = try RichNotificationEnvelope.Authority(recipientDeviceID: AccountDeviceID("20000000-0000-4000-8000-000000000002"), nodeID: AccountDeviceID("30000000-0000-4000-8000-000000000009"), nodeSigningPublicKey: nodeKey)
        XCTAssertEqual(reason(envelopeInfo(wire), with(context, authority: otherProducer)), .envelopeFromAnotherProducer)
        XCTAssertEqual(reason(envelopeInfo(wire), with(context), at: now.addingTimeInterval(901)), .envelopeExpired)
        let rotatedKey = try RichNotificationEnvelope.Authority(recipientDeviceID: AccountDeviceID("20000000-0000-4000-8000-000000000002"), nodeID: AccountDeviceID("30000000-0000-4000-8000-000000000003"), nodeSigningPublicKey: P256.Signing.PrivateKey().publicKey.x963Representation)
        XCTAssertEqual(reason(envelopeInfo(wire), with(context, authority: rotatedKey)), .openOrSignatureFailed)
        XCTAssertEqual(reason(envelopeInfo(wire), with(context, key: Data(repeating: 0, count: 31) + Data([7]))), .openOrSignatureFailed)
        XCTAssertEqual(reason(envelopeInfo(wire), with(context, epoch: context.trustEpoch + 1)), .trustEpochMismatch)
        XCTAssertEqual(reason(envelopeInfo(wire), with(context, revision: context.trustRevision + 1)), .trustRevisionMismatch)
        XCTAssertEqual(reason(envelopeInfo(wire), with(context, head: Data(repeating: 9, count: 32))), .trustHeadMismatch)

        let once = with(context)
        XCTAssertNil(reason(envelopeInfo(wire), once))
        XCTAssertEqual(reason(envelopeInfo(wire), once), .replayAlreadyClaimed)
        // `render` keeps returning exactly what `evaluate` presents.
        XCTAssertEqual(try NotificationServicePresentation.render(userInfo: envelopeInfo(wire), context: once, now: now), .fallback)
    }

    /// The labels the extension logs publicly are fixed, distinct, and content-free.
    func testFallbackReasonLabelsAreDistinctFixedStrings() {
        let labels = NotificationFallbackReason.allCases.map(\.rawValue)
        XCTAssertEqual(Set(labels).count, labels.count)
        for label in labels { XCTAssertTrue(label.allSatisfy { $0.isLowercase || $0 == "-" }, label) }
    }

    func testSavedContextNamesWhyItCannotBeUsed() throws {
        func reason(_ data: Data?) -> NotificationFallbackReason? {
            if case let .failure(reason) = NotificationServicePresentation.context(fromStored: data, replay: InMemoryNotificationReplayStore(), disabled: [], mailFilter: .none) { return reason }
            return nil
        }
        XCTAssertEqual(reason(nil), .noContextSaved)
        XCTAssertEqual(reason(Data("{".utf8)), .contextUndecodable)
        let key = try P256.Signing.PrivateKey(rawRepresentation: Data(repeating: 0, count: 31) + Data([3])).publicKey.x963Representation
        func record(_ mailbox: Data) throws -> Data {
            try JSONEncoder().encode(NotificationMailboxContextRecord(logicalMailboxID: mailbox, recipientAgreementPrivateKey: Data(repeating: 2, count: 32), recipientDeviceID: "20000000-0000-4000-8000-000000000002", producerDeviceID: "30000000-0000-4000-8000-000000000003", producerSigningPublicKey: key, assignmentGeneration: 1, trustEpoch: 1, trustRevision: 1, trustHead: Data(repeating: 1, count: 32), policy: .rich))
        }
        XCTAssertEqual(reason(try record(Data(repeating: 7, count: 32))), .contextNotNodeAccount)
        XCTAssertNil(reason(try record(NotificationMailboxContextRecord.anyMailbox)))
        let disabled: Set<PlainpostNotificationKind> = [.newMail]
        let loaded = try NotificationServicePresentation.context(fromStored: record(NotificationMailboxContextRecord.anyMailbox), replay: InMemoryNotificationReplayStore(), disabled: disabled, mailFilter: .none).get()
        XCTAssertEqual(loaded.disabledKinds, disabled)
        XCTAssertEqual(loaded.policy, .rich)
        XCTAssertFalse(loaded.mailFilterUnreadable)

        // Issue #3 M2: a saved filter that didn't read alerts every new mail, as none does, but says so.
        let unreadable = try NotificationServicePresentation.context(fromStored: record(NotificationMailboxContextRecord.anyMailbox), replay: InMemoryNotificationReplayStore(), disabled: [], mailFilter: .unreadable).get()
        XCTAssertNil(unreadable.mailFilter)
        XCTAssertTrue(unreadable.mailFilterUnreadable)
    }

    /// #76: an iPhone in several memberships saves one context per Node that pushes to it; the extension opens a push
    /// with the one for the Node and device its envelope names, and keeps the generic alert when none is.
    func testSeveralSavedContextsPickTheOneForThePushsNode() throws {
        let (wire, fixture) = try fixtureContext(policy: .rich)
        let now = Date(timeIntervalSince1970: 1_787_227_320)
        let fixtureKey = try P256.Signing.PrivateKey(rawRepresentation: Data(repeating: 0, count: 31) + Data([3])).publicKey.x963Representation
        func record(producer: String, recipient: String = "20000000-0000-4000-8000-000000000002", key: Data, accountID: String) throws -> NotificationMailboxContextRecord {
            try NotificationMailboxContextRecord(
                logicalMailboxID: NotificationMailboxContextRecord.anyMailbox, recipientAgreementPrivateKey: fixture.recipientAgreementPrivateKey,
                recipientDeviceID: recipient, producerDeviceID: producer, producerSigningPublicKey: key, assignmentGeneration: 1,
                trustEpoch: fixture.trustEpoch, trustRevision: fixture.trustRevision, trustHead: fixture.trustHead, policy: .rich,
                accountID: PlainpostAccountID(accountID))
        }
        let team = try record(producer: "30000000-0000-4000-8000-000000000009", key: P256.Signing.PrivateKey().publicKey.x963Representation, accountID: "6f0c1a2b-3c4d-4e5f-8a9b-0c1d2e3f4a5b")
        let personal = try record(producer: "30000000-0000-4000-8000-000000000003", key: fixtureKey, accountID: "5e0c1a2b-3c4d-4e5f-8a9b-0c1d2e3f4a5b")
        let stored = try NotificationMailboxContextRecord.encodeNodeContexts([team, personal])
        XCTAssertEqual(try NotificationMailboxContextRecord.decodeNodeContexts(stored), [team, personal])

        let picked = try NotificationServicePresentation.context(fromStored: stored, userInfo: envelopeInfo(wire), replay: InMemoryNotificationReplayStore(), disabled: [], mailFilter: .none).get()
        XCTAssertEqual(picked.authority.producerDeviceID.rawValue, "30000000-0000-4000-8000-000000000003", "the envelope's Node, not the first saved")
        // Its Node's badge can stand for its part of the app's count (NotificationBadgeLedger)...
        XCTAssertEqual(picked.badgeNodeID, "30000000-0000-4000-8000-000000000003")
        // ...unless this iPhone holds another membership of that Node: its push badges one membership's mail.
        let secondMembership = try record(producer: "30000000-0000-4000-8000-000000000003", recipient: "20000000-0000-4000-8000-000000000007", key: fixtureKey, accountID: "7e0c1a2b-3c4d-4e5f-8a9b-0c1d2e3f4a5b")
        let shared = try NotificationServicePresentation.context(fromStored: try NotificationMailboxContextRecord.encodeNodeContexts([personal, secondMembership]), userInfo: envelopeInfo(wire), replay: InMemoryNotificationReplayStore(), disabled: [], mailFilter: .none).get()
        XCTAssertNil(shared.badgeNodeID)
        XCTAssertEqual(try NotificationServicePresentation.render(userInfo: envelopeInfo(wire), context: picked, now: now).title, "sender")

        // No context for that Node (or for this device under it): the generic alert, named.
        let otherDevice = try record(producer: "30000000-0000-4000-8000-000000000003", recipient: "20000000-0000-4000-8000-000000000007", key: fixtureKey, accountID: "5e0c1a2b-3c4d-4e5f-8a9b-0c1d2e3f4a5b")
        for list in [[team, team], [team, otherDevice]] {
            let result = NotificationServicePresentation.context(fromStored: try NotificationMailboxContextRecord.encodeNodeContexts(list), userInfo: envelopeInfo(wire), replay: InMemoryNotificationReplayStore(), disabled: [], mailFilter: .none)
            guard case .failure(let reason) = result else { return XCTFail("opened with another Node's context") }
            XCTAssertEqual(reason, .noContextForNode)
        }
        // One record an earlier build saved still reads.
        let single = try JSONEncoder().encode(personal)
        XCTAssertEqual(try NotificationMailboxContextRecord.decodeNodeContexts(single), [personal])
        XCTAssertEqual(NotificationServicePresentation.envelopeRoute(in: envelopeInfo(wire))?.producerDeviceID.rawValue, "30000000-0000-4000-8000-000000000003")
    }

    /// Issue #3 M2: the saved filter's read tells none saved from one that can't be read, so an unreadable one is
    /// logged rather than taken for "no filter".
    func testTheSavedMailFilterReadTellsNoneFromUnreadable() throws {
        struct Refused: Error {}
        let record = NotificationMailFilterRecord(accounts: ["a@example.com": .init(policy: .none, claimingCategories: [], pinnedImportant: [], pinnedElsewhere: [])])
        XCTAssertEqual(NotificationMailFilterLoad.read { nil }, .none)
        XCTAssertEqual(NotificationMailFilterLoad.read { try JSONEncoder().encode(record) }, .record(record))
        XCTAssertEqual(NotificationMailFilterLoad.read { throw Refused() }, .unreadable, "the keychain refused")
        XCTAssertEqual(NotificationMailFilterLoad.read { Data("{".utf8) }, .unreadable, "a record that doesn't decode")
        XCTAssertNil(NotificationMailFilterLoad.unreadable.record, "every new mail alerts")
    }

    func testConcurrentKeychainStyleReplayClaimsAcceptExactlyOne() {
        let backing = AtomicReplayBacking()
        let replay = NotificationReplayKeychainStore(backing: backing)
        let replayID = Data(repeating: 0x5A, count: 32)
        let lock = NSLock()
        var accepted = 0
        DispatchQueue.concurrentPerform(iterations: 32) { _ in
            if replay.claim(replayID) {
                lock.lock(); accepted += 1; lock.unlock()
            }
        }
        XCTAssertEqual(accepted, 1)
    }

    func testReplayCapNeverEvictsTheNewlyClaimedIdentifier() {
        let backing = AtomicReplayBacking()
        let replay = NotificationReplayKeychainStore(backing: backing)
        for index in 0..<128 {
            backing.seed(Data(String(format: "old-%03d", index).utf8))
        }
        let newlyClaimed = Data(repeating: 0, count: 32)

        XCTAssertTrue(replay.claim(newlyClaimed))
        XCTAssertTrue(backing.contains(newlyClaimed), "replay cap evicted the newly claimed identifier")
    }

    #if canImport(Security)
    func testNotificationPurgeCoversRegistrationAttestationRoutingAndReplayState() {
        let required = Set([
            "attestKeyID", "pendingAttestation", "routingHandle", "recipientDeviceID",
            "nodeDeviceID", "nodeSigningPublicKey", "registrationState",
        ])
        XCTAssertTrue(required.isSubset(of: Set(NotificationSharedKeychainStore.managedAccounts)))
    }

    func testKeychainReplayAccountsRemainDistinctConcurrently() {
        let replayIDs = (0..<8).map { Data(repeating: UInt8($0 + 1), count: 32) }
        let accounts = LockedStringSet()
        DispatchQueue.concurrentPerform(iterations: replayIDs.count) { index in
            accounts.insert(NotificationReplayKeychainStore.accountName(for: replayIDs[index]))
        }

        XCTAssertEqual(accounts.values.count, replayIDs.count)
        XCTAssertFalse(accounts.values.contains("replay.(AccountWireCodec.encodeBase64URL(replayIDs[0]))"))
    }
    #endif

    private func envelopeInfo(_ wire: Data) -> [AnyHashable: Any] {
        ["plainpost.envelope": AccountWireCodec.encodeBase64URL(wire)]
    }

    private func fixtureContext(policy: NotificationPreviewPolicy) throws -> (Data, NotificationServicePresentation.Context) {
        let root = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        let document = try Data(contentsOf: root.appendingPathComponent("Protocol/node-notification-v1/fixtures/envelope-v1.json"))
        let object = try XCTUnwrap(JSONSerialization.jsonObject(with: document) as? [String: Any])
        let wire = try XCTUnwrap(Data(base64Encoded: try XCTUnwrap(object["wire_base64"] as? String)))
        let authority = try RichNotificationEnvelope.Authority(
            recipientDeviceID: try AccountDeviceID("20000000-0000-4000-8000-000000000002"),
            nodeID: try AccountDeviceID("30000000-0000-4000-8000-000000000003"),
            nodeSigningPublicKey: try P256.Signing.PrivateKey(rawRepresentation: Data(repeating: 0, count: 31) + Data([3])).publicKey.x963Representation
        )
        let privateKey = Data(repeating: 0, count: 31) + Data([2])
        let opened = try RichNotificationEnvelope.open(wire, recipientAgreementPrivateKey: privateKey, authority: authority, now: Date(timeIntervalSince1970: 1_787_227_320))
        return (wire, NotificationServicePresentation.Context(recipientAgreementPrivateKey: privateKey, authority: authority, trustEpoch: opened.header.trustEpoch, trustRevision: opened.header.trustRevision, trustHead: opened.header.trustHead, policy: policy, replay: InMemoryNotificationReplayStore()))
    }
}

private final class ReplayTestClock: @unchecked Sendable {
    var now: Date
    init(_ now: Date) { self.now = now }
}

private final class AtomicReplayBacking: NotificationReplayAtomicStoring, @unchecked Sendable {
    private let lock = NSLock()
    private var values: Set<Data> = []

    func addIfAbsent(_ replayID: Data) throws -> Bool {
        lock.lock(); defer { lock.unlock() }
        guard values.insert(replayID).inserted else { return false }
        return true
    }

    func prune(maximum: Int, preserving replayID: Data) throws {
        lock.lock(); defer { lock.unlock() }
        while values.count > maximum {
            let oldest = values
                .filter { $0 != replayID }
                .sorted { $0.lexicographicallyPrecedes($1) }
                .first!
            values.remove(oldest)
        }
    }

    func purgeExpired(before: Date) throws {}

    func seed(_ value: Data) { lock.lock(); values.insert(value); lock.unlock() }
    func contains(_ value: Data) -> Bool { lock.lock(); defer { lock.unlock() }; return values.contains(value) }
}

#if canImport(Security)
private final class TimedReplayBacking: NotificationReplayAtomicStoring, @unchecked Sendable {
    private let lock = NSLock()
    private var records: [Data: Date]

    init(records: [Data: Date]) { self.records = records }

    func addIfAbsent(_ replayID: Data) throws -> Bool {
        lock.lock(); defer { lock.unlock() }
        guard records[replayID] == nil else { return false }
        records[replayID] = Date()
        return true
    }

    func prune(maximum: Int, preserving replayID: Data) throws {}

    func purgeExpired(before date: Date) throws {
        lock.lock(); defer { lock.unlock() }
        let cutoff = date.addingTimeInterval(-InMemoryNotificationReplayStore.lifetime)
        records = records.filter { $0.value > cutoff }
    }

    func contains(_ replayID: Data) -> Bool {
        lock.lock(); defer { lock.unlock() }
        return records[replayID] != nil
    }
}
#endif

private final class LockedStringSet: @unchecked Sendable {
    private let lock = NSLock()
    private var storage: Set<String> = []
    func insert(_ value: String) { lock.lock(); storage.insert(value); lock.unlock() }
    var values: Set<String> { lock.lock(); defer { lock.unlock() }; return storage }
}

import XCTest
@testable import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime
@testable import PlainpostNodeTransport

final class SyncNodeEndpointStoreTests: XCTestCase {
    func testSessionSequenceAdvancesExactlyOnceAndSurvivesRestart() throws {
        let backing = InMemoryAccountSecretStore()
        let store = try SyncNodeEndpointStore(secretStore: backing, service: "test.sync-node")
        let reference = try SyncNodeEndpointReference(accountID: PlainpostAccountID("11111111-1111-4111-8111-111111111111"), nodeID: AccountDeviceID("22222222-2222-4222-8222-222222222222"), trustEpoch: try AccountTrustEpoch(wire: "1"), endpointCiphertext: Data(repeating: 4, count: 48))
        try store.save(reference: reference, session: try SyncNodeStoredSession.joined().withNextSequence(1), clientID: testClientID)
        XCTAssertEqual(try store.consumeNextSequence(for: reference), 1)
        XCTAssertEqual(try store.consumeNextSequence(for: reference), 2)
        let restarted = try SyncNodeEndpointStore(secretStore: backing, service: "test.sync-node")
        XCTAssertEqual(try restarted.consumeNextSequence(for: reference), 3)
    }

    func testSequenceDoesNotWrapAndForeignReferenceCannotReadStoredSession() throws {
        let backing = InMemoryAccountSecretStore()
        let store = try SyncNodeEndpointStore(secretStore: backing, service: "test.sync-node")
        let reference = try SyncNodeEndpointReference(accountID: PlainpostAccountID("11111111-1111-4111-8111-111111111111"), nodeID: AccountDeviceID("22222222-2222-4222-8222-222222222222"), trustEpoch: try AccountTrustEpoch(wire: "1"), endpointCiphertext: Data(repeating: 4, count: 48))
        try store.save(reference: reference, session: try SyncNodeStoredSession.joined().withNextSequence(UInt64.max), clientID: testClientID)
        XCTAssertEqual(try store.consumeNextSequence(for: reference), UInt64.max)
        XCTAssertThrowsError(try store.consumeNextSequence(for: reference))
        let foreign = try SyncNodeEndpointReference(accountID: PlainpostAccountID("33333333-3333-4333-8333-333333333333"), nodeID: reference.nodeID, trustEpoch: reference.trustEpoch, endpointCiphertext: reference.endpointCiphertext)
        XCTAssertThrowsError(try store.load(for: foreign))
    }

    func testRepeatedSaveCannotMoveConsumedSequenceBackward() throws {
        let backing = InMemoryAccountSecretStore()
        let store = try SyncNodeEndpointStore(secretStore: backing, service: "test.sync-node")
        let reference = try SyncNodeEndpointReference(accountID: PlainpostAccountID("11111111-1111-4111-8111-111111111111"), nodeID: AccountDeviceID("22222222-2222-4222-8222-222222222222"), trustEpoch: try AccountTrustEpoch(wire: "1"), endpointCiphertext: Data(repeating: 4, count: 48))
        let session = try SyncNodeStoredSession.joined().withNextSequence(1)
        try store.save(reference: reference, session: session, clientID: testClientID)
        XCTAssertEqual(try store.consumeNextSequence(for: reference), 1)
        XCTAssertEqual(try store.consumeNextSequence(for: reference), 2)
        try store.save(reference: reference, session: session, clientID: testClientID)
        XCTAssertEqual(try store.consumeNextSequence(for: reference), 3)
    }

    // The Node reports its last accepted sequence when it refuses one; a
    // client that fell behind (a restored record, an ID that came back)
    // continues after it. Only forward, and never over a pending request.
    func testFastForwardMovesTheNextSequencePastTheNodeOnlyForward() throws {
        let backing = InMemoryAccountSecretStore()
        let store = try SyncNodeEndpointStore(secretStore: backing, service: "test.sync-node")
        let reference = try SyncNodeEndpointReference(accountID: PlainpostAccountID("11111111-1111-4111-8111-111111111111"), nodeID: AccountDeviceID("22222222-2222-4222-8222-222222222222"), trustEpoch: try AccountTrustEpoch(wire: "1"), endpointCiphertext: Data(repeating: 4, count: 48))
        let clientID = try AccountDeviceID("33333333-3333-4333-8333-333333333333")
        try store.save(reference: reference, session: try SyncNodeStoredSession.joined().withNextSequence(100), clientID: clientID)

        XCTAssertTrue(try store.fastForward(for: reference, pastNodeSequence: 152))
        XCTAssertEqual(try store.load(for: reference).nextSequence, 153)
        XCTAssertFalse(try store.fastForward(for: reference, pastNodeSequence: 152))
        XCTAssertFalse(try store.fastForward(for: reference, pastNodeSequence: 99))
        XCTAssertEqual(try store.load(for: reference).nextSequence, 153)
        XCTAssertFalse(try store.fastForward(for: reference, pastNodeSequence: UInt64.max))
        XCTAssertEqual(try store.load(for: reference).nextSequence, 153)

        _ = try store.reservePending(for: reference, sequence: 153, issuedAt: "2026-10-19T10:00:00Z", requestTranscriptDigest: Data(repeating: 9, count: 32), method: "GET", path: "/v1/status", body: Data())
        XCTAssertFalse(try store.fastForward(for: reference, pastNodeSequence: 400))
        XCTAssertEqual(try store.loadPending(for: reference)?.sequence, 153)
        XCTAssertEqual(try store.load(for: reference).nextSequence, 153)
        try store.rollbackPending(for: reference, sequence: 153, requestTranscriptDigest: Data(repeating: 9, count: 32))

        // A record bound to this device stays bound to it.
        try store.bindClient(clientID, for: reference)
        XCTAssertEqual(try store.load(for: reference).nextSequence, 153)
        let restarted = try SyncNodeEndpointStore(secretStore: backing, service: "test.sync-node")
        XCTAssertEqual(try restarted.consumeNextSequence(for: reference), 153)
    }

    // Catches a regression where an ambiguous retry can replace its signed
    // timestamp after restart, producing a different transcript at the same
    // sequence. The retained field is public metadata only; payload and
    // signature stay out of the durable reservation.
    func testPendingRequestRetainsOnlyCanonicalWholeSecondIssuedAt() throws {
        let digest = Data(repeating: 7, count: 32)
        let pending = try SyncNodePendingRequest(
            sequence: 9,
            issuedAt: "2026-08-16T09:10:11Z",
            requestTranscriptDigest: digest
        )

        XCTAssertEqual(pending.sequence, 9)
        XCTAssertEqual(pending.issuedAt, "2026-08-16T09:10:11Z")
        XCTAssertEqual(pending.requestTranscriptDigest, digest)
        XCTAssertThrowsError(try SyncNodePendingRequest(sequence: 9, issuedAt: "2026-08-16T09:10:11.000Z", requestTranscriptDigest: digest))
    }

    func testDurablePendingReservationContainsNoRequestBodyHeaderOrSignature() throws {
        let backing = InMemoryAccountSecretStore()
        let service = "test.sync-node.pending-privacy"
        let store = try SyncNodeEndpointStore(secretStore: backing, service: service)
        let reference = try SyncNodeEndpointReference(accountID: PlainpostAccountID("11111111-1111-4111-8111-111111111111"), nodeID: AccountDeviceID("22222222-2222-4222-8222-222222222222"), trustEpoch: try AccountTrustEpoch(wire: "1"), endpointCiphertext: Data(repeating: 4, count: 48))
        try store.save(reference: reference, session: try SyncNodeStoredSession.joined().withNextSequence(7), clientID: testClientID)
        _ = try store.reservePending(for: reference, sequence: 7, issuedAt: "2026-08-16T09:10:11Z", requestTranscriptDigest: Data(repeating: 9, count: 32))

        let key = AccountSecretKey(service: service, account: "v1.\(reference.accountID.rawValue).\(reference.nodeID.rawValue).\(reference.trustEpoch.wireValue)")
        let record = try XCTUnwrap(backing.records[key])
        let state = try XCTUnwrap(try JSONSerialization.jsonObject(with: record.value) as? [String: Any])
        let pending = try XCTUnwrap(state["pending"] as? [String: Any])
        XCTAssertEqual(Set(pending.keys), ["sequence", "issuedAt", "requestTranscriptDigest"])
    }

    func testDurableReservationRejectsProviderBodyInsteadOfPersistingCredentials() throws {
        let backing = InMemoryAccountSecretStore()
        let service = "test.sync-node.provider-privacy"
        let store = try SyncNodeEndpointStore(secretStore: backing, service: service)
        let reference = try SyncNodeEndpointReference(accountID: PlainpostAccountID("11111111-1111-4111-8111-111111111111"), nodeID: AccountDeviceID("22222222-2222-4222-8222-222222222222"), trustEpoch: try AccountTrustEpoch(wire: "1"), endpointCiphertext: Data(repeating: 4, count: 48))
        try store.save(reference: reference, session: try SyncNodeStoredSession.joined().withNextSequence(7), clientID: testClientID)

        let providerBody = Data("code=oauth-secret&code_verifier=pkce-secret".utf8)
        _ = try store.reservePending(for: reference, sequence: 7, issuedAt: "2026-08-16T09:10:11Z", requestTranscriptDigest: Data(repeating: 9, count: 32), method: "POST", path: "/v1/providers/google", body: providerBody)
        XCTAssertEqual(try store.loadPending(for: reference)?.body, providerBody, "the live request may finish, but this is process-local only")
        let restarted = try SyncNodeEndpointStore(secretStore: backing, service: service)
        XCTAssertNil(try restarted.loadPending(for: reference)?.body, "an ambiguous provider request fails closed after restart")

        let key = AccountSecretKey(service: service, account: "v1.\(reference.accountID.rawValue).\(reference.nodeID.rawValue).\(reference.trustEpoch.wireValue)")
        XCTAssertFalse(try XCTUnwrap(backing.records[key]).value.contains(providerBody))
    }

    // The mirror's long-poll is nearly always in flight, so a restart often
    // finds it pending. Its body holds only a cursor, a limit and a wait, and it
    // survives the restart so the replay is exact; nothing else does.
    func testPendingMailDeltaReadKeepsItsBodyAcrossRestartAndNothingElseDoes() throws {
        let backing = InMemoryAccountSecretStore()
        let service = "test.sync-node.delta-replay"
        let store = try SyncNodeEndpointStore(secretStore: backing, service: service)
        let reference = try SyncNodeEndpointReference(accountID: PlainpostAccountID("11111111-1111-4111-8111-111111111111"), nodeID: AccountDeviceID("22222222-2222-4222-8222-222222222222"), trustEpoch: try AccountTrustEpoch(wire: "1"), endpointCiphertext: Data(repeating: 4, count: 48))
        try store.save(reference: reference, session: try SyncNodeStoredSession.joined().withNextSequence(7), clientID: testClientID)
        let poll = try NodeSyncMailModeCodec.encodeMailDeltaRequest(NodeSyncDeltaRequest(after: "c1", limit: 1), waitMilliseconds: 25_000)

        _ = try store.reservePending(for: reference, sequence: 7, issuedAt: "2026-08-16T09:10:11Z", requestTranscriptDigest: Data(repeating: 9, count: 32), method: "POST", path: "/v1/mail/deltas", body: poll)
        let restarted = try SyncNodeEndpointStore(secretStore: backing, service: service)
        XCTAssertEqual(try restarted.loadPending(for: reference)?.body, poll)
        let again = try restarted.reservePending(for: reference, sequence: 7, issuedAt: "2026-08-16T09:10:11Z", requestTranscriptDigest: Data(repeating: 9, count: 32), method: "POST", path: "/v1/mail/deltas", body: poll)
        XCTAssertFalse(again.newlyReserved)
        XCTAssertEqual(again.reservation.body, poll, "the same request after restart re-attaches instead of failing")
        try restarted.commitPending(for: reference, sequence: 7, retainMutation: false)

        // A body on another route, or one that isn't a delta read, stays process-local.
        let notADeltaRead = Data(#"{"secret":"x"}"#.utf8)
        _ = try restarted.reservePending(for: reference, sequence: 8, issuedAt: "2026-08-16T09:10:12Z", requestTranscriptDigest: Data(repeating: 8, count: 32), method: "POST", path: "/v1/mail/deltas", body: notADeltaRead)
        XCTAssertNil(try SyncNodeEndpointStore(secretStore: backing, service: service).loadPending(for: reference)?.body)
        let key = AccountSecretKey(service: service, account: "v1.\(reference.accountID.rawValue).\(reference.nodeID.rawValue).\(reference.trustEpoch.wireValue)")
        XCTAssertFalse(try XCTUnwrap(backing.records[key]).value.contains(notADeltaRead))
    }

    func testMutationReservationRejectsMalformedCanonicalPayload() throws {
        let backing = InMemoryAccountSecretStore()
        let store = try SyncNodeEndpointStore(secretStore: backing, service: "test.sync-node.canonical-replay")
        let reference = try SyncNodeEndpointReference(accountID: PlainpostAccountID("11111111-1111-4111-8111-111111111111"), nodeID: AccountDeviceID("22222222-2222-4222-8222-222222222222"), trustEpoch: try AccountTrustEpoch(wire: "1"), endpointCiphertext: Data(repeating: 4, count: 48))
        try store.save(reference: reference, session: try SyncNodeStoredSession.joined().withNextSequence(7), clientID: testClientID)

        XCTAssertThrowsError(try store.reservePending(for: reference, sequence: 7, issuedAt: "2026-08-16T09:10:11Z", requestTranscriptDigest: Data(repeating: 9, count: 32), method: "POST", path: "/v1/mutations", body: Data("not-a-mutation-request".utf8)))
    }

    // macOS keeps the default Keychain group: no record names a group.
    func testDefaultStoreKeepsTheDefaultKeychainGroup() throws {
        let backing = InMemoryAccountSecretStore()
        let store = try SyncNodeEndpointStore(secretStore: backing, service: "test.sync-node.default-group")
        XCTAssertNil(store.accessGroup)
        let reference = try groupTestReference()
        try store.save(reference: reference, session: try groupTestSession(nextSequence: 1), clientID: testClientID)
        try store.saveEndpoint(URL(string: "https://node.tail1234.ts.net:8443")!, for: reference, identity: try groupTestIdentity())
        XCTAssertEqual(backing.records.count, 2)
        XCTAssertTrue(backing.records.keys.allSatisfy { $0.accessGroup == nil })
    }

    // iOS stores the Node session in the app's own group, never in the
    // notifications group the Notification Service extension shares.
    func testIOSStoreSavesRecordsOnlyInTheAppGroup() throws {
        let backing = InMemoryAccountSecretStore()
        let store = try SyncNodeEndpointStore(secretStore: backing, service: "test.sync-node.ios-new", accessGroup: PlainpostIOSAppKeychain.accessGroup)
        let reference = try groupTestReference()
        try store.save(reference: reference, session: try groupTestSession(nextSequence: 1), clientID: testClientID)
        try store.saveEndpoint(URL(string: "https://node.tail1234.ts.net:8443")!, for: reference, identity: try groupTestIdentity())
        XCTAssertEqual(backing.records.count, 2)
        XCTAssertTrue(backing.records.keys.allSatisfy { $0.accessGroup == PlainpostIOSAppKeychain.accessGroup })
    }

    // The Mac app and the service share the Node session records through the
    // AccountShared group: every query the store makes names that group, so
    // neither process falls back to its own default group.
    func testMacStoreNamesTheAccountSharedGroupOnEveryKeychainQuery() throws {
        let backing = KeyRecordingSecretStore()
        let store = try SyncNodeEndpointStore(secretStore: backing, service: "test.sync-node.account-shared", accessGroup: PlainpostAccountSharedKeychain.accessGroup)
        let reference = try groupTestReference(), identity = try groupTestIdentity()
        try store.save(reference: reference, session: try groupTestSession(nextSequence: 1), clientID: testClientID)
        XCTAssertEqual(try store.loadReference(accountID: reference.accountID, nodeID: reference.nodeID, trustEpoch: reference.trustEpoch).reference, reference)
        try store.saveEndpoint(URL(string: "https://node.tail1234.ts.net:8443")!, for: reference, identity: identity)
        _ = try store.loadEndpoint(for: reference, identity: identity)
        let reservation = try store.reservePending(for: reference, sequence: 1, issuedAt: "2026-08-16T09:10:11Z", requestTranscriptDigest: Data(repeating: 9, count: 32), method: "GET", path: "/v1/status")
        _ = try store.loadPending(for: reference)
        try store.commitPending(for: reference, sequence: reservation.reservation.sequence, retainMutation: false)
        _ = try store.consumeNextSequence(for: reference)
        try store.remove(for: reference)
        XCTAssertGreaterThan(backing.keys.count, 10)
        XCTAssertEqual(Set(backing.keys.map(\.accessGroup)), [PlainpostAccountSharedKeychain.accessGroup])
    }

    func testNotificationsGroupConstantNamesTheNotificationServiceGroup() {
        XCTAssertEqual(PlainpostIOSAppKeychain.notificationsAccessGroup, "9XN7WN8JN2.com.marynavdovenko.Plainpost.notifications")
        XCTAssertNotEqual(PlainpostIOSAppKeychain.notificationsAccessGroup, PlainpostIOSAppKeychain.accessGroup)
    }
}

private func groupTestReference() throws -> SyncNodeEndpointReference {
    try SyncNodeEndpointReference(accountID: PlainpostAccountID("11111111-1111-4111-8111-111111111111"), nodeID: AccountDeviceID("22222222-2222-4222-8222-222222222222"), trustEpoch: try AccountTrustEpoch(wire: "1"), endpointCiphertext: Data(repeating: 4, count: 48))
}

private func groupTestSession(nextSequence: UInt64) throws -> SyncNodeStoredSession {
    try SyncNodeStoredSession.joined().withNextSequence(nextSequence)
}

private func groupTestIdentity() throws -> AccountDeviceIdentity {
    try AccountDeviceIdentity(signingPrivateKey: Data(repeating: 0, count: 31) + Data([7]), agreementPrivateKey: Data(repeating: 0, count: 31) + Data([8]))
}

/// Records the key of every Keychain operation.
private final class KeyRecordingSecretStore: AccountSecretStoring, @unchecked Sendable {
    private let backing = InMemoryAccountSecretStore()
    private let lock = NSLock()
    private var recorded: [AccountSecretKey] = []
    var keys: [AccountSecretKey] { lock.withLock { recorded } }
    private func record(_ key: AccountSecretKey) { lock.withLock { recorded.append(key) } }
    func load(_ key: AccountSecretKey) throws -> AccountSecretRecord? { record(key); return try backing.load(key) }
    func replace(_ value: Data, key: AccountSecretKey, attributes: AccountSecretAttributes) throws { record(key); try backing.replace(value, key: key, attributes: attributes) }
    func compareAndSwap(expected: Data?, replacement: Data, key: AccountSecretKey, attributes: AccountSecretAttributes) throws -> Bool {
        record(key); return try backing.compareAndSwap(expected: expected, replacement: replacement, key: key, attributes: attributes)
    }
    func delete(_ key: AccountSecretKey) throws { record(key); try backing.delete(key) }
}

private let testClientID = try! AccountDeviceID("33333333-3333-4333-8333-333333333333")

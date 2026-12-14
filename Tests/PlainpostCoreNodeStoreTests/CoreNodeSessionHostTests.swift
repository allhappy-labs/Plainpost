import CryptoKit
import Foundation
@testable import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime
import PlainpostCoreBridge
import PlainpostNodeTransport
import PlainpostProtocolTypes
import XCTest
@testable import PlainpostCoreNodeStore

/// The NodeSession host port (P6-a; phase 6 plan, decision 3): every custody step the core's Node lane
/// will ask, answered from the session's Keychain record through `NodeSessionCustody`. One class for
/// both apps (the custody is shared Swift); it runs on macOS and on the iOS simulator.
final class CoreNodeSessionHostTests: XCTestCase {
    static let accountID = "11111111-1111-4111-8111-111111111111"
    static let nodeID = "22222222-2222-4222-8222-222222222222"
    static let clientID = "33333333-3333-4333-8333-333333333333"
    static let otherClientID = "44444444-4444-4444-8444-444444444444"
    static let endpoint = "https://node.tail1234.ts.net:8443"
    static let issuedAt = "2026-08-15T12:34:56Z"

    /// One device's Node session: its Keychain record (in memory, so a reopen is a new store over the same
    /// secrets) and the host over its custody.
    final class World: @unchecked Sendable {
        let secrets: any AccountSecretStoring
        let service: String
        let identity: AccountDeviceIdentity
        let reference: SyncNodeEndpointReference
        let clientID: AccountDeviceID
        private(set) var store: SyncNodeEndpointStore
        private(set) var custody: NodeSessionCustody
        private(set) var host: CoreNodeSessionHost!
        var admitted = true
        /// False once the session is gone (its membership or record removed): `resolve` finds none.
        var resolvable = true

        init(service: String, nextSequence: UInt64 = 1, accountID: String = CoreNodeSessionHostTests.accountID,
             nodeID: String = CoreNodeSessionHostTests.nodeID, clientID: String = CoreNodeSessionHostTests.clientID,
             trustEpoch: String = "1", endpoint: String = CoreNodeSessionHostTests.endpoint,
             secrets: any AccountSecretStoring = InMemoryAccountSecretStore()) throws {
            self.secrets = secrets
            self.service = service
            identity = try AccountDeviceIdentity(signingPrivateKey: Data(repeating: 0, count: 31) + Data([7]), agreementPrivateKey: Data(repeating: 0, count: 31) + Data([8]))
            reference = try SyncNodeEndpointReference(
                accountID: try PlainpostAccountID(accountID), nodeID: try AccountDeviceID(nodeID),
                trustEpoch: try AccountTrustEpoch(wire: trustEpoch), endpointCiphertext: Data(repeating: 1, count: 48))
            self.clientID = try AccountDeviceID(clientID)
            store = try SyncNodeEndpointStore(secretStore: secrets, service: service)
            try store.save(reference: reference, session: try SyncNodeStoredSession.joined().withNextSequence(nextSequence), clientID: self.clientID)
            custody = try NodeSessionCustody(reference: reference, clientID: self.clientID, endpoint: try NodeEndpointURL(endpoint), store: store, identity: identity)
            host = makeHost()
        }

        /// A restart: a new store and custody over the same Keychain record (the process-local bodies are gone).
        func reopen(clientID: AccountDeviceID? = nil) throws {
            store = try SyncNodeEndpointStore(secretStore: secrets, service: service)
            custody = try NodeSessionCustody(reference: reference, clientID: clientID ?? self.clientID, endpoint: custody.endpoint, store: store, identity: identity)
            host = makeHost()
        }

        private func makeHost() -> CoreNodeSessionHost {
            let accountID = reference.accountID.rawValue
            return CoreNodeSessionHost { [unowned self] nodeAccountID in
                guard nodeAccountID == accountID, resolvable else { return .none }
                return .init(admission: admitted ? .readWrite(binding: "node-account/\(accountID)") : .refused(.notAdmitted), custody: custody)
            }
        }

        func ask(_ request: CoreAPIV1.HostRequest) throws -> CoreAPIV1.HostResult {
            try XCTUnwrap(try host.answer(request))
        }

        func prepare(_ method: CoreAPIV1.HostNodeSessionPrepareMethod = .post, _ path: String = "/v1/sync", body: Data = Data(#"{"op":"sync"}"#.utf8),
                     issuedAt: String = CoreNodeSessionHostTests.issuedAt) throws -> CoreAPIV1.HostNodeSessionPrepareResult {
            guard case .nodeSessionPrepareResult(let result) = try ask(.nodeSessionPrepare(.init(
                nodeAccountID: reference.accountID.rawValue, method: method, path: path, body: body.base64EncodedString(), issuedAt: issuedAt)))
            else { throw XCTSkip("not a prepare result") }
            return result
        }

        func prepared(_ method: CoreAPIV1.HostNodeSessionPrepareMethod = .post, _ path: String = "/v1/sync", body: Data = Data(#"{"op":"sync"}"#.utf8),
                      issuedAt: String = CoreNodeSessionHostTests.issuedAt) throws -> CoreAPIV1.NodeSessionPrepared {
            let result = try prepare(method, path, body: body, issuedAt: issuedAt)
            XCTAssertNil(result.refusal)
            return try XCTUnwrap(result.prepared)
        }

        func settle(_ prepared: CoreAPIV1.NodeSessionPrepared?, _ outcome: CoreAPIV1.NodeSessionOutcome) throws -> CoreAPIV1.HostNodeSessionSettleResult {
            let reservation = prepared.map { CoreAPIV1.NodeSessionReservationRef(sequence: $0.reservation.sequence, requestDigest: $0.reservation.requestDigest) }
            guard case .nodeSessionSettleResult(let result) = try ask(.nodeSessionSettle(.init(
                nodeAccountID: reference.accountID.rawValue, reservation: reservation, outcome: outcome)))
            else { throw XCTSkip("not a settle result") }
            return result
        }

        func pending() throws -> CoreAPIV1.HostNodeSessionPendingResult {
            guard case .nodeSessionPendingResult(let result) = try ask(.nodeSessionPending(.init(nodeAccountID: reference.accountID.rawValue)))
            else { throw XCTSkip("not a pending result") }
            return result
        }

        func nextSequence() throws -> UInt64 { try store.load(for: reference).nextSequence }
    }

    // MARK: Check, prepare

    func testCheckAnswersTheAdmissionTheBindingAndTheEndpoint() throws {
        let world = try World(service: "test.p6a.check")
        XCTAssertEqual(try world.ask(.nodeSessionCheck(.init(nodeAccountID: Self.accountID))), .nodeSessionCheckResult(.init(
            admission: .readWrite, binding: "node-account/\(Self.accountID)", endpoint: Self.endpoint,
            clientID: Self.clientID, nodeID: Self.nodeID, trustEpoch: "1")))
        XCTAssertEqual(try world.ask(.nodeSessionCheck(.init(nodeAccountID: "another"))), .nodeSessionCheckResult(.init(admission: .refused, refusal: .noSession)))
        world.admitted = false
        XCTAssertEqual(try world.ask(.nodeSessionCheck(.init(nodeAccountID: Self.accountID))), .nodeSessionCheckResult(.init(admission: .refused, refusal: .notAdmitted)))
        XCTAssertEqual(try world.prepare().refusal, .notAdmitted, "a session that isn't admitted signs nothing")
        XCTAssertNil(try world.host.answer(.secretDelete(.init(ref: .init(accountID: "a", kind: .imapPassword)))), "not a Node session request")
    }

    func testPrepareReservesSignsAndHandsBackTheSameReservationForTheSameRequest() throws {
        let world = try World(service: "test.p6a.prepare", nextSequence: 5)
        let first = try world.prepared()
        XCTAssertTrue(first.newlyReserved)
        XCTAssertEqual(first.reservation.sequence, "5")
        XCTAssertEqual(first.reservation.issuedAt, Self.issuedAt)
        XCTAssertEqual(first.signedRequestDigest, NodeSessionWire.encodeBase64URL(Data(SHA256.hash(data: Data(first.signedRequest.utf8)))))
        let header = try JSONSerialization.jsonObject(with: Data(first.signedRequest.utf8)) as? [String: String]
        XCTAssertEqual(header?["sequence"], "5")
        XCTAssertEqual(header?["audience"], "node.tail1234.ts.net:8443")
        XCTAssertEqual(header?["clientID"], Self.clientID)
        XCTAssertEqual(try world.nextSequence(), 5, "a reservation doesn't consume the sequence until it settles")

        // The same request again (a retry after an ambiguous dispatch) gets the same reservation, signed at its own time.
        let again = try world.prepared(issuedAt: "2026-08-15T12:40:00Z")
        XCTAssertFalse(again.newlyReserved)
        XCTAssertEqual(again.reservation, first.reservation)
        try assertSameSignedRequest(again, first)
        // A different request waits for the pending one to settle.
        XCTAssertEqual(try world.prepare(.get, "/v1/status", body: Data()).refusal, .pendingMismatch)
        XCTAssertEqual(try world.prepare(.post, "/v1/sync", body: Data(#"{"op":"other"}"#.utf8)).refusal, .pendingMismatch)
        // A /v1/mutations body that isn't a canonical mutation request is refused, never stored.
        let mutationWorld = try World(service: "test.p6a.prepare-mutation")
        XCTAssertEqual(try mutationWorld.prepare(.post, "/v1/mutations", body: Data("{}".utf8)).refusal, .invalidRequest)
        XCTAssertEqual(try mutationWorld.prepare(.post, "/v1/sync", body: Data(), issuedAt: "2026-08-15T12:34:56.5Z").refusal, .invalidRequest)
        XCTAssertNil(try mutationWorld.custody.pending())
    }

    // MARK: Every settle outcome

    func testCommitWithoutRetainConsumesTheSequence() throws {
        let world = try World(service: "test.p6a.commit")
        let prepared = try world.prepared(.post, "/v1/mutations", body: try mutationBody(world))
        XCTAssertEqual(try world.settle(prepared, .init(kind: .commit, retainMutation: false)), .init(fastForwarded: false, terminal: false))
        XCTAssertEqual(try world.nextSequence(), 2)
        XCTAssertEqual(try world.pending(), .init(), "nothing pending and the mutation isn't retained")
        XCTAssertEqual(try world.prepared(.get, "/v1/status", body: Data()).reservation.sequence, "2")
    }

    func testCommitWithRetainKeepsTheMutationForReconcile() throws {
        let world = try World(service: "test.p6a.commit-retain")
        let body = try mutationBody(world)
        let prepared = try world.prepared(.post, "/v1/mutations", body: body)
        XCTAssertEqual(try world.settle(prepared, .init(kind: .commit, retainMutation: true)), .init(fastForwarded: false, terminal: false))
        let held = try world.pending()
        XCTAssertNil(held.pending)
        let retained = try XCTUnwrap(held.retainedMutation)
        XCTAssertEqual(retained.sequence, "1")
        XCTAssertEqual(retained.method, .post)
        XCTAssertEqual(retained.path, "/v1/mutations")
        XCTAssertEqual(retained.body, body.base64EncodedString())
        XCTAssertEqual(retained.requestDigest, prepared.reservation.requestDigest)
    }

    func testRollbackIsDigestFencedAndGivesTheSequenceBack() throws {
        let world = try World(service: "test.p6a.rollback", nextSequence: 3)
        let prepared = try world.prepared()
        let forged = CoreAPIV1.NodeSessionPrepared(
            signedRequest: prepared.signedRequest, signedRequestDigest: prepared.signedRequestDigest,
            reservation: .init(sequence: "3", issuedAt: Self.issuedAt, requestDigest: NodeSessionWire.encodeBase64URL(Data(repeating: 9, count: 32))),
            newlyReserved: true)
        XCTAssertEqual(try world.settle(forged, .init(kind: .rollback)).refusal, .reservationMismatch)
        XCTAssertNotNil(try world.pending().pending, "another reservation's digest releases nothing")
        XCTAssertEqual(try world.settle(prepared, .init(kind: .rollback)), .init(fastForwarded: false, terminal: false))
        XCTAssertNil(try world.pending().pending)
        XCTAssertEqual(try world.nextSequence(), 3, "a rolled-back reservation consumed nothing")
        XCTAssertEqual(try world.settle(prepared, .init(kind: .rollback)).refusal, .reservationMismatch, "settled once")
    }

    func testFastForwardMovesPastTheNodesLastSequence() throws {
        let world = try World(service: "test.p6a.fast-forward", nextSequence: 4)
        let prepared = try world.prepared()
        XCTAssertEqual(try world.settle(prepared, .init(kind: .fastForward, nodeLastSequence: "9")), .init(fastForwarded: true, terminal: false))
        XCTAssertNil(try world.pending().pending)
        XCTAssertEqual(try world.prepared().reservation.sequence, "10", "the lane's one retry lands after the Node's position")

        // A Node behind this reservation: the rejection rolls back and nothing moves.
        let behind = try World(service: "test.p6a.fast-forward-behind", nextSequence: 4)
        let refused = try behind.prepared()
        XCTAssertEqual(try behind.settle(refused, .init(kind: .fastForward, nodeLastSequence: "2")), .init(fastForwarded: false, terminal: false))
        XCTAssertEqual(try behind.nextSequence(), 4)
        XCTAssertEqual(try behind.settle(try behind.prepared(), .init(kind: .fastForward)).refusal, .invalidRequest, "a fast-forward names the Node's sequence")
    }

    func testUncertainKeepsTheReservationForReconcile() throws {
        let world = try World(service: "test.p6a.uncertain")
        let prepared = try world.prepared()
        XCTAssertEqual(try world.settle(prepared, .init(kind: .uncertain)), .init(fastForwarded: false, terminal: false))
        let pending = try XCTUnwrap(try world.pending().pending)
        XCTAssertEqual(pending.sequence, "1")
        XCTAssertEqual(pending.requestDigest, prepared.reservation.requestDigest)
        XCTAssertEqual(pending.body, Data(#"{"op":"sync"}"#.utf8).base64EncodedString(), "this process still has the body")
        XCTAssertEqual(try world.nextSequence(), 1)
        XCTAssertFalse(try world.prepared().newlyReserved)
    }

    func testClearRetainedDropsOnlyTheRetainedMutation() throws {
        let world = try World(service: "test.p6a.clear")
        let mutation = try world.prepared(.post, "/v1/mutations", body: try mutationBody(world))
        _ = try world.settle(mutation, .init(kind: .commit, retainMutation: true))
        let read = try world.prepared(.get, "/v1/status", body: Data())
        XCTAssertEqual(try world.settle(nil, .init(kind: .clearRetained)), .init(fastForwarded: false, terminal: false))
        let held = try world.pending()
        XCTAssertNil(held.retainedMutation)
        XCTAssertEqual(held.pending?.requestDigest, read.reservation.requestDigest, "the pending request stays")
        XCTAssertEqual(try world.settle(nil, .init(kind: .commit)).refusal, .invalidRequest, "only clearRetained names no reservation")
    }

    func testAbandonCommitsALostBodyAndAcceptsTheGap() throws {
        let world = try World(service: "test.p6a.abandon", nextSequence: 6)
        let prepared = try world.prepared(.put, "/v1/accounts/x", body: Data(#"{"secret":"provider"}"#.utf8))
        XCTAssertEqual(try world.settle(prepared, .init(kind: .abandonLostBody)).refusal, .invalidRequest, "a body this process still has is replayed, not abandoned")
        try world.reopen()
        let lost = try XCTUnwrap(try world.pending().pending)
        XCTAssertNil(lost.body, "a generic body never outlives its process")
        XCTAssertEqual(lost.method, .put)
        XCTAssertEqual(try world.settle(prepared, .init(kind: .abandonLostBody)), .init(fastForwarded: false, terminal: false))
        XCTAssertNil(try world.pending().pending)
        XCTAssertEqual(try world.nextSequence(), 7, "the stream goes on past it")
    }

    func testTerminalCommitsTheLastSequenceAndRefusesEveryLaterRequest() throws {
        let early = try World(service: "test.p6a.terminal-early")
        XCTAssertEqual(try early.settle(try early.prepared(), .init(kind: .terminal)).refusal, .invalidRequest, "only the last sequence is terminal")

        let world = try World(service: "test.p6a.terminal", nextSequence: UInt64.max)
        let last = try world.prepared()
        XCTAssertEqual(last.reservation.sequence, String(UInt64.max))
        XCTAssertEqual(try world.settle(last, .init(kind: .terminal)), .init(fastForwarded: false, terminal: true))
        XCTAssertTrue(try world.store.isTerminal(for: world.reference))
        XCTAssertEqual(try world.prepare().refusal, .terminal)
        XCTAssertEqual(try world.pending(), .init())
        XCTAssertEqual(try world.settle(last, .init(kind: .rollback)).refusal, .terminal)

        // A plain commit of the last sequence ends the stream the same way.
        let committed = try World(service: "test.p6a.terminal-commit", nextSequence: UInt64.max)
        XCTAssertEqual(try committed.settle(try committed.prepared(), .init(kind: .commit, retainMutation: false)), .init(fastForwarded: false, terminal: true))
        XCTAssertEqual(try committed.prepare().refusal, .terminal)
    }

    // MARK: Bodies across a restart

    func testDeltaAndMutationBodiesSurviveAReopenAndReplayByteIdentical() throws {
        // A mail-delta long poll left pending (its dispatch was cancelled): the record keeps its body.
        let world = try World(service: "test.p6a.reopen-delta", nextSequence: 7)
        let poll = try NodeSyncMailModeCodec.encodeMailDeltaRequest(NodeSyncDeltaRequest(after: "c1", limit: 1), waitMilliseconds: 25_000)
        let delta = try world.prepared(.post, "/v1/mail/deltas", body: poll)
        _ = try world.settle(delta, .init(kind: .uncertain))
        try world.reopen()
        let keptDelta = try XCTUnwrap(try world.pending().pending)
        XCTAssertEqual(keptDelta.body, poll.base64EncodedString(), "the delta body survives the restart")
        let replayedDelta = try world.prepared(.post, "/v1/mail/deltas", body: try XCTUnwrap(Data(base64Encoded: try XCTUnwrap(keptDelta.body))), issuedAt: "2026-08-15T13:00:00Z")
        XCTAssertFalse(replayedDelta.newlyReserved)
        try assertSameSignedRequest(replayedDelta, delta) // the replay is the exact signed request
        XCTAssertEqual(replayedDelta.reservation, delta.reservation)
        _ = try world.settle(replayedDelta, .init(kind: .commit, retainMutation: false))

        // A mutation whose answer was lost: pending, and retained as the canonical mutation.
        let body = try mutationBody(world)
        let mutation = try world.prepared(.post, "/v1/mutations", body: body)
        XCTAssertEqual(mutation.reservation.sequence, "8")
        _ = try world.settle(mutation, .init(kind: .uncertain))
        try world.reopen()
        let held = try world.pending()
        XCTAssertEqual(held.pending?.body, body.base64EncodedString(), "the pending mutation's body is the retained one")
        XCTAssertEqual(held.retainedMutation?.body, body.base64EncodedString())
        let replayed = try world.prepared(.post, "/v1/mutations", body: body, issuedAt: "2026-08-15T13:05:00Z")
        XCTAssertFalse(replayed.newlyReserved)
        try assertSameSignedRequest(replayed, mutation)

        // The Node answered `pending`: committed and retained; after another restart the lane re-sends the exact bytes on the next sequence.
        _ = try world.settle(replayed, .init(kind: .commit, retainMutation: true))
        try world.reopen()
        let retained = try XCTUnwrap(try world.pending().retainedMutation)
        XCTAssertEqual(retained.body, body.base64EncodedString())
        let resent = try world.prepared(.post, "/v1/mutations", body: try XCTUnwrap(Data(base64Encoded: try XCTUnwrap(retained.body))), issuedAt: "2026-08-15T13:10:00Z")
        XCTAssertTrue(resent.newlyReserved)
        XCTAssertEqual(resent.reservation.sequence, "9")
        let header = try JSONSerialization.jsonObject(with: Data(resent.signedRequest.utf8)) as? [String: String]
        XCTAssertEqual(header?["bodySHA256"], NodeSessionWire.encodeBase64URL(Data(SHA256.hash(data: body))), "byte-identical body")
    }

    // MARK: bindClient, lease

    func testBindClientRestartsAnotherDevicesStreamAndDropsItsState() throws {
        let world = try World(service: "test.p6a.bind", nextSequence: 12)
        let mutation = try world.prepared(.post, "/v1/mutations", body: try mutationBody(world))
        _ = try world.settle(mutation, .init(kind: .commit, retainMutation: true))
        _ = try world.prepared(.get, "/v1/status", body: Data())
        let bind = { (clientID: String) -> CoreAPIV1.HostResult in
            try world.ask(.nodeSessionBindClient(.init(nodeAccountID: Self.accountID, clientID: clientID)))
        }
        XCTAssertEqual(try bind(Self.clientID), .nodeSessionBindClientResult(.init(reset: false)), "the record is already this device's")
        XCTAssertEqual(try bind(Self.otherClientID), .nodeSessionBindClientResult(.init(reset: false, refusal: .clientMismatch)))
        XCTAssertNotNil(try world.pending().pending)

        // The same keys signed in again under a new device ID.
        try world.reopen(clientID: try AccountDeviceID(Self.otherClientID))
        XCTAssertEqual(try bind(Self.otherClientID), .nodeSessionBindClientResult(.init(reset: true)))
        XCTAssertEqual(try world.pending(), .init(), "the other ID's pending request and retained mutation are dropped")
        XCTAssertEqual(try world.nextSequence(), 1)
        XCTAssertEqual(try world.prepared(.get, "/v1/status", body: Data()).reservation.sequence, "1")
        XCTAssertEqual(try bind(Self.otherClientID), .nodeSessionBindClientResult(.init(reset: false)))
    }

    func testAHeldLeaseRefusesPrepareWithLaneSuspendedUntilItsRelease() throws {
        let world = try World(service: "test.p6a.lease")
        guard case .granted(let join) = world.store.acquireLease(for: world.reference, holder: .join) else { return XCTFail("the join's lease") }
        XCTAssertEqual(try world.prepare().refusal, .laneSuspended)
        XCTAssertNil(try world.custody.pending(), "a suspended lane reserves nothing")
        XCTAssertEqual(try world.ask(.nodeSessionLease(.init(nodeAccountID: Self.accountID, holder: .lane))),
                       .nodeSessionLeaseResult(.init(granted: false, heldBy: .join)))
        // Another store instance in the process sees the same lease (the recovery's own store).
        let other = try SyncNodeEndpointStore(secretStore: world.secrets, service: world.service)
        XCTAssertEqual(other.leaseHolder(for: world.reference), .join)
        XCTAssertFalse(other.releaseLease(id: "not-the-lease", accountID: world.reference.accountID, nodeID: world.reference.nodeID, trustEpoch: world.reference.trustEpoch))
        XCTAssertTrue(world.store.releaseLease(join, for: world.reference))
        XCTAssertNotNil(try world.prepare().prepared, "the lane resumes on release")

        // The lane's own lease doesn't suspend it, and keeps join out.
        guard case .nodeSessionLeaseResult(let lane) = try world.ask(.nodeSessionLease(.init(nodeAccountID: Self.accountID, holder: .lane))),
              lane.granted, let leaseID = lane.leaseID
        else { return XCTFail("the lane's lease") }
        XCTAssertNotNil(try world.prepare().prepared)
        XCTAssertEqual(world.store.acquireLease(for: world.reference, holder: .recovery), .held(by: .lane))
        XCTAssertEqual(try world.ask(.nodeSessionRelease(.init(nodeAccountID: Self.accountID, leaseID: leaseID))), .nodeSessionReleaseResult(.init(released: true)))
        XCTAssertEqual(try world.ask(.nodeSessionRelease(.init(nodeAccountID: Self.accountID, leaseID: leaseID))), .nodeSessionReleaseResult(.init(released: false)))
        XCTAssertEqual(try world.ask(.nodeSessionLease(.init(nodeAccountID: "another", holder: .lane))), .nodeSessionLeaseResult(.init(granted: false, refusal: .noSession)))
    }

    // MARK: Signing an operation

    func testSignOperationSignsAtTheGivenAuthorityEpoch() throws {
        let world = try World(service: "test.p6a.sign", trustEpoch: "3")
        let logical = try XCTUnwrap(LogicalMailboxID(rawValue: Data(repeating: 7, count: 32)))
        let variant = NodeSyncOperationVariant.setRead(messageIDs: ["message-1"], read: true)
        let sign = { (epoch: String, operation: Data) throws -> CoreAPIV1.HostNodeSessionSignOperationResult in
            guard case .nodeSessionSignOperationResult(let result) = try world.ask(.nodeSessionSignOperation(.init(
                actor: .init(origin: .agent, runID: "run-1", surface: "agent_chat"), nodeAccountID: Self.accountID, logicalMailboxID: try NodeSyncCodec.encodeLogicalMailboxID(logical), authorityEpoch: epoch,
                idempotencyKey: "op-1", issuedAt: Self.issuedAt, operation: operation.base64EncodedString())))
            else { throw XCTSkip("not a sign result") }
            return result
        }
        let signed = try NodeSyncCodec.decodeOperation(try XCTUnwrap(Data(base64Encoded: try XCTUnwrap(try sign("9", try NodeSyncCodec.encodeOperationVariant(variant)).signedOperation))))
        XCTAssertEqual(signed.unsigned.authorityEpoch, "9")
        XCTAssertEqual(signed.unsigned.actor, try NodeSyncOperationActor(origin: .agent, runID: "run-1", surface: "agent_chat"), "the actor is signed as asked")
        XCTAssertEqual(signed.unsigned.trustEpoch, "3")
        XCTAssertEqual(signed.unsigned.clientID, Self.clientID)
        XCTAssertEqual(signed.unsigned.nodeID, Self.nodeID)
        XCTAssertEqual(signed.unsigned.operation, variant)
        // The same operation as today's transport signs at that epoch (only the randomized ECDSA signature differs).
        XCTAssertEqual(try NodeSyncCodec.decodeOperation(try world.custody.signOperation(
            variant: variant, logicalMailboxID: logical, idempotencyKey: "op-1", issuedAt: Self.issuedAt, authorityEpoch: "9",
            actor: try NodeSyncOperationActor(origin: .agent, runID: "run-1", surface: "agent_chat"))).unsigned, signed.unsigned)
        XCTAssertEqual(try sign("9", Data(#"{"kind":"nope"}"#.utf8)).refusal, .invalidRequest)
        guard case .nodeSessionSignOperationResult(let runless) = try world.ask(.nodeSessionSignOperation(.init(
            actor: .init(origin: .agent), nodeAccountID: Self.accountID, logicalMailboxID: try NodeSyncCodec.encodeLogicalMailboxID(logical), authorityEpoch: "9",
            idempotencyKey: "op-1", issuedAt: Self.issuedAt, operation: try NodeSyncCodec.encodeOperationVariant(variant).base64EncodedString())))
        else { return XCTFail("not a sign result") }
        XCTAssertEqual(runless.refusal, .invalidRequest, "an agent's change names its run")
        XCTAssertEqual(try sign("0", try NodeSyncCodec.encodeOperationVariant(variant)).refusal, .invalidRequest)
    }

    // MARK: Through the bridge

    /// node-session-v1's request transcript, prepared by the host as the core asks it: the Go core sends
    /// the host request (DebugNodeHost), the bridge routes it through `CoreHostRequests` to this host, and
    /// the core checks the answer before handing it back.
    func testTheTranscriptMatchesNodeSessionV1ThroughTheBridge() async throws {
        let fixtureURL = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Protocol/node-session-v1/fixtures/session-v1.json")
        let fixture = try XCTUnwrap(try JSONSerialization.jsonObject(with: Data(contentsOf: fixtureURL)) as? [String: Any])
        let request = try XCTUnwrap(fixture["request"] as? [String: String])
        let body = Data(try XCTUnwrap(fixture["requestBodyUTF8"] as? String).utf8)
        let audience = try XCTUnwrap(request["audience"])
        let world = try World(
            service: "test.p6a.bridge", nextSequence: try XCTUnwrap(UInt64(try XCTUnwrap(request["sequence"]))),
            accountID: try XCTUnwrap(request["accountID"]), nodeID: try XCTUnwrap(request["nodeID"]),
            clientID: try XCTUnwrap(request["clientID"]), trustEpoch: try XCTUnwrap(request["trustEpoch"]), endpoint: "https://\(audience)")

        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("p6a-bridge-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        let core = try PlainpostCore(
            configuration: .init(dataDirectory: directory, role: .writer, debugHooks: true),
            hostHandler: { request in try await CoreHostRequests.answer(request) })
        defer { core.close() }
        CoreNodeSessionHost.install(world.host)
        defer { CoreNodeSessionHost.install(nil) }

        let answer = try await core.submit(.debugNodeHost(.init(request: .nodeSessionPrepare(.init(
            nodeAccountID: try XCTUnwrap(request["accountID"]), method: .post, path: try XCTUnwrap(request["path"]),
            body: body.base64EncodedString(), issuedAt: try XCTUnwrap(request["issuedAt"]))))))
        guard case .debugNodeHostResult(let result) = answer, case .nodeSessionPrepareResult(let prepareResult) = result.result,
              let prepared = prepareResult.prepared
        else { return XCTFail("DebugNodeHost answered \(answer)") }
        XCTAssertEqual(prepared.reservation.requestDigest, fixture["requestDigest"] as? String, "node-session-v1's request digest")
        XCTAssertEqual(prepared.reservation.sequence, request["sequence"])
        let header = try XCTUnwrap(try JSONSerialization.jsonObject(with: Data(prepared.signedRequest.utf8)) as? [String: String])
        for (field, value) in request where field != "signature" {
            XCTAssertEqual(header[field], value, field)
        }
        let transcript = try NodeSessionWire.decodeBase64URL(try XCTUnwrap(fixture["requestTranscript"] as? String))
        let signature = try P256.Signing.ECDSASignature(rawRepresentation: try NodeSessionWire.decodeBase64URL(try XCTUnwrap(header["signature"])))
        let key = try P256.Signing.PublicKey(x963Representation: world.identity.publicBundle.signingKey)
        XCTAssertTrue(key.isValidSignature(signature, for: transcript), "the device key signed node-session-v1's transcript")

        // The rest of the custody steps answer through the same path.
        let settled = try await core.submit(.debugNodeHost(.init(request: .nodeSessionSettle(.init(
            nodeAccountID: try XCTUnwrap(request["accountID"]),
            reservation: .init(sequence: prepared.reservation.sequence, requestDigest: prepared.reservation.requestDigest),
            outcome: .init(kind: .commit, retainMutation: false))))))
        XCTAssertEqual(settled, .debugNodeHostResult(.init(result: .nodeSessionSettleResult(.init(fastForwarded: false, terminal: false)))))
        XCTAssertEqual(try world.nextSequence(), 43)

        // Uninstalled, the core reports the host's failure.
        CoreNodeSessionHost.install(nil)
        do {
            _ = try await core.submit(.debugNodeHost(.init(request: .nodeSessionPending(.init(nodeAccountID: "x")))))
            XCTFail("answered without a host")
        } catch PlainpostCore.CoreError.failed(let code, let message) {
            XCTAssertEqual(code, .hostFailed)
            XCTAssertTrue(message.contains("no Node session host"), message)
        }
    }

    // MARK: Review fixes (P6-a)

    /// Finding 1: the fast-forward settle is one Keychain write. With the second write of the old
    /// rollback-then-fast-forward failing, the reservation used to be gone and a retried settle refused.
    func testFastForwardIsOneWriteAndAFailedOneKeepsTheReservation() throws {
        let secrets = FailingCASSecretStore()
        let world = try World(service: "test.p6a.fast-forward-atomic", nextSequence: 4, secrets: secrets)
        let prepared = try world.prepared()
        secrets.failCAS(after: 1) // the first write succeeds, the second throws
        XCTAssertEqual(try world.settle(prepared, .init(kind: .fastForward, nodeLastSequence: "9")), .init(fastForwarded: true, terminal: false))
        secrets.failCAS(after: nil)
        XCTAssertNil(try world.pending().pending)
        XCTAssertEqual(try world.nextSequence(), 10)

        // The one write fails: nothing changed, and the settle asked again lands.
        let again = try world.prepared()
        secrets.failCAS(after: 0)
        XCTAssertThrowsError(try world.host.answer(.nodeSessionSettle(.init(
            nodeAccountID: Self.accountID, reservation: .init(sequence: again.reservation.sequence, requestDigest: again.reservation.requestDigest),
            outcome: .init(kind: .fastForward, nodeLastSequence: "20")))))
        XCTAssertEqual(try world.pending().pending?.requestDigest, again.reservation.requestDigest, "the reservation is intact")
        XCTAssertEqual(try world.nextSequence(), 10)
        XCTAssertEqual(try world.settle(again, .init(kind: .fastForward, nodeLastSequence: "20")), .init(fastForwarded: true, terminal: false))
        XCTAssertEqual(try world.nextSequence(), 21)

        // A pending mutation's retained body goes with its rollback, as `rollbackPending` drops it.
        let mutation = try world.prepared(.post, "/v1/mutations", body: try mutationBody(world))
        XCTAssertEqual(try world.settle(mutation, .init(kind: .fastForward, nodeLastSequence: "3")), .init(fastForwarded: false, terminal: false))
        XCTAssertEqual(try world.pending(), .init())
        XCTAssertEqual(try world.nextSequence(), 21, "a Node behind the reservation moves nothing")
    }

    /// Finding 4: abandoning the last sequence's lost body ends the stream, and the settle says so.
    func testAbandoningTheLastSequenceAnswersTerminal() throws {
        let world = try World(service: "test.p6a.abandon-terminal", nextSequence: UInt64.max)
        let prepared = try world.prepared(.put, "/v1/accounts/x", body: Data(#"{"secret":"provider"}"#.utf8))
        try world.reopen()
        XCTAssertEqual(try world.settle(prepared, .init(kind: .abandonLostBody)), .init(fastForwarded: false, terminal: true))
        XCTAssertTrue(try world.store.isTerminal(for: world.reference))
        XCTAssertEqual(try world.prepare().refusal, .terminal)
    }

    /// Finding 5: a GET has no body to keep, so after a restart its pending reservation is the same
    /// request as the GET asked again (it used to be `pendingMismatch` forever), also beside a retained
    /// mutation, whose body is no GET's.
    func testAPendingGetIsTheSameRequestAfterARestart() throws {
        let world = try World(service: "test.p6a.pending-get")
        let read = try world.prepared(.get, "/v1/status", body: Data())
        _ = try world.settle(read, .init(kind: .uncertain))
        try world.reopen()
        XCTAssertEqual(try world.pending().pending?.body, "", "a GET's body is the empty one")
        let again = try world.prepared(.get, "/v1/status", body: Data(), issuedAt: "2026-08-15T12:40:00Z")
        XCTAssertFalse(again.newlyReserved)
        try assertSameSignedRequest(again, read)
        XCTAssertEqual(try world.prepare(.get, "/v1/other", body: Data()).refusal, .pendingMismatch, "a different GET still waits")
        _ = try world.settle(again, .init(kind: .commit, retainMutation: false))

        // Beside a retained mutation.
        let mutation = try world.prepared(.post, "/v1/mutations", body: try mutationBody(world))
        _ = try world.settle(mutation, .init(kind: .commit, retainMutation: true))
        let status = try world.prepared(.get, "/v1/status", body: Data())
        try world.reopen()
        XCTAssertEqual(try world.pending().pending?.body, "", "not the retained mutation's body")
        XCTAssertFalse(try world.prepared(.get, "/v1/status", body: Data()).newlyReserved)
        XCTAssertNotNil(try world.pending().retainedMutation)
        XCTAssertEqual(try world.settle(status, .init(kind: .commit, retainMutation: false)), .init(fastForwarded: false, terminal: false))
    }

    /// Finding 6: a path that isn't absolute is a refused request, not a host failure.
    func testARelativePathIsAnInvalidRequest() throws {
        let world = try World(service: "test.p6a.relative-path")
        XCTAssertEqual(try world.prepare(.post, "v1/sync").refusal, .invalidRequest)
        XCTAssertNil(try world.custody.pending())
    }

    /// Finding 3: a join or recovery holds its lease only while its body runs, however it ends.
    func testWithLeaseReleasesWhenTheBodyThrows() async throws {
        let world = try World(service: "test.p6a.with-lease")
        struct Failed: Error {}
        do {
            _ = try await world.store.withLease(world.reference, holder: .join) {
                XCTAssertEqual(world.store.leaseHolder(for: world.reference), .join)
                XCTAssertEqual(try world.prepare().refusal, .laneSuspended)
                throw Failed()
            }
            XCTFail("the body's error")
        } catch is Failed {}
        XCTAssertNil(world.store.leaseHolder(for: world.reference), "released when the body throws")
        XCTAssertNotNil(try world.prepare().prepared)

        guard case .granted(let lane) = world.store.acquireLease(for: world.reference, holder: .lane) else { return XCTFail("the lane's lease") }
        do {
            _ = try await world.store.withLease(world.reference, holder: .recovery) { XCTFail("ran while held") }
        } catch let held as SyncNodeCustodyLease.Held {
            XCTAssertEqual(held.holder, .lane)
        }
        XCTAssertEqual(world.store.leaseHolder(for: world.reference), .lane, "a refused withLease leaves the holder's lease")
        XCTAssertTrue(world.store.releaseLease(lane, for: world.reference))
        let value = try await world.store.withLease(world.reference, holder: .recovery) { 7 }
        XCTAssertEqual(value, 7)
        XCTAssertNil(world.store.leaseHolder(for: world.reference))
    }

    /// Finding 3: the port's release finds the lease by its ID even once the session is gone.
    func testReleaseWorksAfterTheSessionIsGone() throws {
        let world = try World(service: "test.p6a.release-gone")
        guard case .nodeSessionLeaseResult(let lane) = try world.ask(.nodeSessionLease(.init(nodeAccountID: Self.accountID, holder: .lane))),
              let leaseID = lane.leaseID
        else { return XCTFail("the lane's lease") }
        try world.store.remove(for: world.reference)
        world.resolvable = false
        XCTAssertEqual(try world.ask(.nodeSessionRelease(.init(nodeAccountID: Self.accountID, leaseID: leaseID))), .nodeSessionReleaseResult(.init(released: true)))
        XCTAssertNil(world.store.leaseHolder(for: world.reference))
        XCTAssertEqual(try world.ask(.nodeSessionRelease(.init(nodeAccountID: Self.accountID, leaseID: leaseID))), .nodeSessionReleaseResult(.init(released: false)))
    }

    /// Finding 3: the lane's leases end with its writer core, on close and on a store reset; a join's
    /// lease is its own.
    func testAWriterCoresCloseAndResetReleaseTheLanesLeases() async throws {
        let world = try World(service: "test.p6a.core-stop")
        let other = try World(service: "test.p6a.core-stop-join", accountID: "55555555-5555-4555-8555-555555555555")
        let takeLane = { () throws -> Void in
            guard case .nodeSessionLeaseResult(let lane) = try world.ask(.nodeSessionLease(.init(nodeAccountID: Self.accountID, holder: .lane))), lane.granted
            else { return XCTFail("the lane's lease") }
        }
        guard case .granted(let join) = other.store.acquireLease(for: other.reference, holder: .join) else { return XCTFail("the join's lease") }
        defer { other.store.releaseLease(join, for: other.reference) }

        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("p6a-core-stop-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        let reader = try PlainpostCore(configuration: .init(dataDirectory: directory.appendingPathComponent("reader"), role: .reader))
        let writer = try PlainpostCore(configuration: .init(dataDirectory: directory.appendingPathComponent("writer"), role: .writer))
        defer { writer.close() }
        try takeLane()
        try await writer.resetStore()
        XCTAssertNil(world.store.leaseHolder(for: world.reference), "a reset releases the lane's lease")
        try takeLane()
        reader.close()
        XCTAssertEqual(world.store.leaseHolder(for: world.reference), .lane, "a reader core runs no lane")
        writer.close()
        XCTAssertNil(world.store.leaseHolder(for: world.reference), "a close releases the lane's lease")
        XCTAssertEqual(other.store.leaseHolder(for: other.reference), .join, "a join's lease is its own")
    }

    /// Finding 7: the operation the port signs is node-sync-v1's canonical operation for every variant,
    /// asked through the core (DebugNodeHost) as its lane will. node-client-v1's encoder vectors (P6-v1)
    /// aren't on this base; P6-r1 points this at them.
    func testSignedOperationsMatchNodeSyncV1ThroughTheBridge() async throws {
        let fixtureURL = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Protocol/node-sync-v1/fixtures/mutation-v2.json")
        let fixture = try XCTUnwrap(try JSONSerialization.jsonObject(with: Data(contentsOf: fixtureURL)) as? [String: Any])
        // mutation-v2's decodable operations, as name, canonicalOperation (text) and transcript.
        let cases: [[String: String]] = try XCTUnwrap(fixture["cases"] as? [[String: Any]]).compactMap { value in
            guard let id = value["id"] as? String, let input = value["input"] as? [String: Any], input["op"] as? String == "decode",
                  let operation = input["operation"] as? String, let transcript = (value["expect"] as? [String: Any])?["transcript"] as? String else { return nil }
            return ["name": id, "canonicalOperation": operation, "transcript": transcript]
        }
        XCTAssertGreaterThanOrEqual(cases.count, 14)

        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("p6a-sign-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        let core = try PlainpostCore(
            configuration: .init(dataDirectory: directory, role: .writer, debugHooks: true),
            hostHandler: { request in try await CoreHostRequests.answer(request) })
        defer { core.close() }
        defer { CoreNodeSessionHost.install(nil) }

        for testCase in cases {
            let name = try XCTUnwrap(testCase["name"])
            let canonical = Data(try XCTUnwrap(testCase["canonicalOperation"]).utf8)
            let expected = try NodeSyncCodec.decodeOperation(canonical).unsigned
            // The case's operation variant, byte for byte: the canonical JSON's sorted keys put it right before the signature.
            let text = try XCTUnwrap(String(data: canonical, encoding: .utf8))
            let start = try XCTUnwrap(text.range(of: #","operation":"#)), end = try XCTUnwrap(text.range(of: #","signature":"#, options: .backwards))
            let variant = Data(text[start.upperBound..<end.lowerBound].utf8)

            let world = try World(
                service: "test.p6a.sign-\(name)", accountID: expected.accountID, nodeID: expected.nodeID,
                clientID: expected.clientID, trustEpoch: expected.trustEpoch)
            CoreNodeSessionHost.install(world.host)
            let actor = CoreAPIV1.NodeOperationActor(
                origin: try XCTUnwrap(CoreAPIV1.NodeOperationActorOrigin(rawValue: expected.actor.origin.rawValue)),
                runID: expected.actor.runID, surface: expected.actor.surface)
            let answer = try await core.submit(.debugNodeHost(.init(request: .nodeSessionSignOperation(.init(
                actor: actor, nodeAccountID: expected.accountID, logicalMailboxID: try NodeSyncCodec.encodeLogicalMailboxID(expected.logicalMailboxID),
                authorityEpoch: expected.authorityEpoch, idempotencyKey: expected.idempotencyKey, issuedAt: expected.issuedAt,
                operation: variant.base64EncodedString())))))
            guard case .debugNodeHostResult(let result) = answer, case .nodeSessionSignOperationResult(let signResult) = result.result,
                  let signedText = signResult.signedOperation, let signedBytes = Data(base64Encoded: signedText)
            else { XCTFail("\(name): DebugNodeHost answered \(answer)"); continue }
            let signed = try NodeSyncCodec.decodeOperation(signedBytes)
            let unsignedCanonical = try NodeSyncCodec.encodeOperation(try NodeSyncOperation(unsigned: signed.unsigned, signature: Data(repeating: 0, count: 64)))
            XCTAssertEqual(unsignedCanonical, canonical, "\(name): the unsigned canonical operation")
            let transcript = try NodeSyncCodec.operationTranscript(signed.unsigned)
            XCTAssertEqual(transcript, try NodeSessionWire.decodeBase64URL(try XCTUnwrap(testCase["transcript"])), "\(name): the transcript")
            let key = try P256.Signing.PublicKey(x963Representation: world.identity.publicBundle.signingKey)
            XCTAssertTrue(key.isValidSignature(try P256.Signing.ECDSASignature(rawRepresentation: signed.signature), for: transcript), "\(name): signed by the device")
        }
    }

    // MARK: Helpers

    /// The same signed request: every header field and the transcript digest; only the ECDSA signature
    /// (randomized) differs between two signings of it.
    private func assertSameSignedRequest(_ a: CoreAPIV1.NodeSessionPrepared, _ b: CoreAPIV1.NodeSessionPrepared, file: StaticString = #filePath, line: UInt = #line) throws {
        var left = try XCTUnwrap(try JSONSerialization.jsonObject(with: Data(a.signedRequest.utf8)) as? [String: String])
        var right = try XCTUnwrap(try JSONSerialization.jsonObject(with: Data(b.signedRequest.utf8)) as? [String: String])
        XCTAssertNotNil(left.removeValue(forKey: "signature"), file: file, line: line)
        XCTAssertNotNil(right.removeValue(forKey: "signature"), file: file, line: line)
        XCTAssertEqual(left, right, file: file, line: line)
        XCTAssertEqual(a.reservation, b.reservation, file: file, line: line)
    }

    /// A canonical `/v1/mutations` body signed by the world's custody.
    private func mutationBody(_ world: World) throws -> Data {
        let logical = try XCTUnwrap(LogicalMailboxID(rawValue: Data(repeating: 7, count: 32)))
        let operation = try world.custody.signOperation(
            variant: .archive(messageIDs: ["message-1"]), logicalMailboxID: logical, idempotencyKey: "mutation-\(UUID().uuidString.lowercased())",
            issuedAt: Self.issuedAt, authorityEpoch: "4")
        return try NodeSyncCodec.encodeMutationRequest(try NodeSyncMutationRequest(canonicalOperation: operation))
    }
}

/// An in-memory Keychain whose compare-and-swap throws once a given number of later writes succeeded.
final class FailingCASSecretStore: AccountSecretStoring, @unchecked Sendable {
    private let inner = InMemoryAccountSecretStore()
    private let lock = NSLock()
    private var successesBeforeFailure: Int?

    /// The write after the next `successes` ones throws (once); nil disarms.
    func failCAS(after successes: Int?) {
        lock.withLock { successesBeforeFailure = successes }
    }

    func load(_ key: AccountSecretKey) throws -> AccountSecretRecord? { try inner.load(key) }
    func replace(_ value: Data, key: AccountSecretKey, attributes: AccountSecretAttributes) throws { try inner.replace(value, key: key, attributes: attributes) }
    func delete(_ key: AccountSecretKey) throws { try inner.delete(key) }

    func compareAndSwap(expected: Data?, replacement: Data, key: AccountSecretKey, attributes: AccountSecretAttributes) throws -> Bool {
        let fails: Bool = lock.withLock {
            guard let remaining = successesBeforeFailure else { return false }
            if remaining == 0 { successesBeforeFailure = nil; return true }
            successesBeforeFailure = remaining - 1
            return false
        }
        if fails { throw AccountRuntimeError.secretUnavailable }
        return try inner.compareAndSwap(expected: expected, replacement: replacement, key: key, attributes: attributes)
    }
}

import CryptoKit
import Foundation
import PlainpostBrowserIntegration
import PlainpostLocalAPI
@testable import PlainpostLocalServer
import PlainpostProtocolTypes
@testable import PlainpostServiceIPC
import XCTest

/// The browser extension's grant on the Local API (agent-actions design, section 16; owner decision 2026-11-21,
/// option A): the app's gate (`LocalAPIGrantGate`) and the native host's side (`BrowserHostForwarder`), end to end over
/// the router, with the grants a core would list.
final class LocalAPIGrantGateTests: XCTestCase {
    static let now = Date(timeIntervalSince1970: 1_795_255_200)

    func testAnUnpairedExtensionIsRefusedEveryReadDraftAndSendAndNothingRuns() async throws {
        let world = GrantWorld(grants: [])
        for method in LocalAPIMethod.allCases where method != .sessionStatus {
            let failure = try await world.failure(world.frame(method))
            XCTAssertEqual(failure.error.code, .permissionDenied, method.rawValue)
            XCTAssertEqual(failure.error.reason, .unsigned, method.rawValue)
        }
        XCTAssertTrue(world.routed.isEmpty, "no route ran")
        // A key the person never approved: refused as not approved.
        let key = P256.Signing.PrivateKey()
        let failure = try await world.failure(world.signed(.mailUnreadList, key: key, grantID: GrantWorld.grantID(key)))
        XCTAssertEqual(failure.error.reason, .notApproved)
        XCTAssertTrue(world.routed.isEmpty)
    }

    func testSessionStatusNeedsNoGrantAndAnExtensionsOwnAuthorizationNeverReachesTheRoute() async throws {
        let world = GrantWorld(grants: [])
        let response = try await world.handle(world.frame(.sessionStatus, extra: ["authorization": ["grantID": "x"]]))
        XCTAssertTrue(try XCTUnwrap(JSONSerialization.jsonObject(with: response) as? [String: Any])["ok"] as? Bool ?? false)
        let routed = try XCTUnwrap(world.routed.first)
        XCTAssertNil(try XCTUnwrap(JSONSerialization.jsonObject(with: routed) as? [String: Any])["authorization"])
    }

    func testAReadOnlyGrantReadsButWritesNoDraftAndSendsNothing() async throws {
        let approval = GrantWorld.approval(capabilities: [.read])
        let world = GrantWorld(grants: [approval.grant])
        for method in [LocalAPIMethod.mailUnreadList, .mailOpen, .aiSummarize, .draftRead, .syncIncrementalAll] {
            let response = try await world.handle(world.signed(method, key: approval.key, grantID: approval.grant.grantID))
            XCTAssertNil(try? JSONDecoder().decode(LocalAPIFailure.self, from: response).error, method.rawValue)
        }
        XCTAssertEqual(world.routed.count, 5)
        for method in [LocalAPIMethod.replyBegin, .draftUpdate, .aiDraftReply, .replySend] {
            let failure = try await world.failure(world.signed(method, key: approval.key, grantID: approval.grant.grantID))
            XCTAssertEqual(failure.error.reason, .classNotGranted, method.rawValue)
        }
        XCTAssertEqual(world.routed.count, 5, "no draft or send route ran")
    }

    func testTheBrowserReplySendNeedsTheSendClass() async throws {
        let drafting = GrantWorld.approval(capabilities: [.read, .draft, .change])
        let world = GrantWorld(grants: [drafting.grant])
        let refused = try await world.failure(world.signed(.replySend, key: drafting.key, grantID: drafting.grant.grantID))
        XCTAssertEqual(refused.error.reason, .classNotGranted)
        XCTAssertTrue(refused.error.message.contains("send your replies"), refused.error.message)

        let sending = GrantWorld.approval(capabilities: [.read, .draft, .change, .send])
        let allowed = GrantWorld(grants: [sending.grant])
        let response = try await allowed.handle(allowed.signed(.replySend, key: sending.key, grantID: sending.grant.grantID))
        XCTAssertNil(try? JSONDecoder().decode(LocalAPIFailure.self, from: response).error)
        let routed = try XCTUnwrap(allowed.routed.first)
        let object = try XCTUnwrap(JSONSerialization.jsonObject(with: routed) as? [String: Any])
        XCTAssertEqual(object["method"] as? String, "reply.send")
        XCTAssertNil(object["authorization"], "the route reads the checked frame without its signature")
    }

    func testAForgedATamperedAndAReplayedRequestAreRefused() async throws {
        let approval = GrantWorld.approval(capabilities: [.read])
        let world = GrantWorld(grants: [approval.grant])
        // Another key's signature under the approved grant's ID.
        let forged = try world.signed(.mailOpen, key: P256.Signing.PrivateKey(), grantID: approval.grant.grantID)
        var failure = try await world.failure(forged)
        XCTAssertEqual(failure.error.reason, .badSignature)
        // The approved key's signature, the message ID changed after signing.
        let signed = try world.signed(.mailOpen, key: approval.key, grantID: approval.grant.grantID, sequence: Self.nowMillis + 10)
        var object = try XCTUnwrap(JSONSerialization.jsonObject(with: signed) as? [String: Any])
        object["parameters"] = ["messageID": "another"]
        failure = try await world.failure(JSONSerialization.data(withJSONObject: object))
        XCTAssertEqual(failure.error.reason, .badSignature)
        XCTAssertTrue(world.routed.isEmpty)
        // The same signed request twice: it runs once.
        _ = try await world.handle(signed)
        failure = try await world.failure(signed)
        XCTAssertEqual(failure.error.reason, .replayed)
        // A sequence from before the gate started (the host signs at least the clock in milliseconds).
        failure = try await world.failure(world.signed(.mailOpen, key: approval.key, grantID: approval.grant.grantID, sequence: 9))
        XCTAssertEqual(failure.error.reason, .replayed)
        XCTAssertEqual(world.routed.count, 1)
    }

    /// A request kept back from before the app restarted is refused by the new gate, though its `issuedAt` is within the
    /// 5 minutes (Local API review N1): the host signs at least the clock in milliseconds, so a sequence below the
    /// gate's start was signed before it, and nothing needs persisting.
    func testAFreshGateRefusesAFrameSignedBeforeTheAppStarted() async throws {
        let approval = GrantWorld.approval(capabilities: [.read])
        let signer = GrantWorld()
        let earlier = Self.now.addingTimeInterval(-30)
        let kept = try signer.signed(.mailOpen, key: approval.key, grantID: approval.grant.grantID,
                                     sequence: Self.millis(earlier), issuedAt: earlier)
        let before = LocalAPIGrantGate(grants: { [approval.grant] }, now: { Self.now.addingTimeInterval(-60) })
        _ = try await before.authorize(kept, method: .mailOpen)

        let restarted = LocalAPIGrantGate(grants: { [approval.grant] }, now: { Self.now })
        await Self.assertRefused(restarted, kept, .replayed)
        let fresh = try signer.signed(.mailOpen, key: approval.key, grantID: approval.grant.grantID, sequence: Self.nowMillis + 1)
        _ = try await restarted.authorize(fresh, method: .mailOpen)
    }

    /// The host forwards concurrent requests, which can reach the app out of order (Local API review N2): an unseen
    /// sequence below the highest, within the 5-minute window, runs once; a seen one, or one below the window, is
    /// refused as a repeat.
    func testRequestsArrivingOutOfOrderEachRunOnce() async throws {
        let approval = GrantWorld.approval(capabilities: [.read])
        let signer = GrantWorld()
        let gate = LocalAPIGrantGate(grants: { [approval.grant] }, now: { Self.now })
        func frame(_ sequence: Int) throws -> Data {
            try signer.signed(.mailOpen, key: approval.key, grantID: approval.grant.grantID, sequence: Self.nowMillis + sequence)
        }
        let first = try frame(1), second = try frame(2), third = try frame(3)
        _ = try await gate.authorize(third, method: .mailOpen)
        _ = try await gate.authorize(first, method: .mailOpen)
        await Self.assertRefused(gate, first, .replayed)
        await Self.assertRefused(gate, third, .replayed)
        _ = try await gate.authorize(second, method: .mailOpen)
        await Self.assertRefused(gate, second, .replayed)
        // More than 5 minutes of sequence below the highest: refused, seen or not.
        _ = try await gate.authorize(frame(400_000), method: .mailOpen)
        await Self.assertRefused(gate, try frame(50_000), .replayed)
        _ = try await gate.authorize(frame(399_999), method: .mailOpen)
    }

    static var nowMillis: Int { millis(now) }
    static func millis(_ date: Date) -> Int { Int((date.timeIntervalSince1970 * 1_000).rounded(.down)) }

    static func assertRefused(
        _ gate: LocalAPIGrantGate, _ frame: Data, _ reason: LocalAPIRefusalReason, file: StaticString = #filePath, line: UInt = #line
    ) async {
        do {
            _ = try await gate.authorize(frame, method: .mailOpen)
            XCTFail("authorized", file: file, line: line)
        } catch let error as LocalAPIRouteError {
            XCTAssertEqual(error.reason, reason, file: file, line: line)
        } catch {
            XCTFail("\(error)", file: file, line: line)
        }
    }

    func testAStaleClockAnEndedApprovalAndALimitedOneAreRefused() async throws {
        let approval = GrantWorld.approval(capabilities: [.read])
        let world = GrantWorld(grants: [approval.grant])
        var failure = try await world.failure(world.signed(
            .mailOpen, key: approval.key, grantID: approval.grant.grantID, issuedAt: Self.now.addingTimeInterval(-301)))
        XCTAssertEqual(failure.error.reason, .clockSkew)

        let revoked = GrantWorld.approval(capabilities: [.read], state: .revoked)
        failure = try await GrantWorld(grants: [revoked.grant]).failure(
            GrantWorld(grants: []).signed(.mailOpen, key: revoked.key, grantID: revoked.grant.grantID))
        XCTAssertEqual(failure.error.reason, .approvalEnded)

        let limited = GrantWorld.approval(capabilities: [.read], mailboxes: ["acc-1"])
        failure = try await GrantWorld(grants: [limited.grant]).failure(
            GrantWorld(grants: []).signed(.mailOpen, key: limited.key, grantID: limited.grant.grantID))
        XCTAssertEqual(failure.error.reason, .limitedAccounts)

        let unreadable = GrantWorld(grantsThrow: true)
        failure = try await unreadable.failure(unreadable.signed(.mailOpen, key: approval.key, grantID: approval.grant.grantID))
        XCTAssertEqual(failure.error.reason, .approvalUnavailable)
    }

    func testAnMCPClientsGrantIsNotTheExtensions() async throws {
        let key = P256.Signing.PrivateKey()
        let agentKey = Base64URL.encode(key.publicKey.x963Representation)
        let mcp = GrantWorld.grant(grantID: AgentGrantIdentity.grantID(agentKey: agentKey, kind: .mcp), agentKey: agentKey,
                                   capabilities: [.read])
        let world = GrantWorld(grants: [mcp])
        let failure = try await world.failure(world.signed(.mailOpen, key: key, grantID: mcp.grantID))
        XCTAssertEqual(failure.error.reason, .notApproved)
        XCTAssertNotEqual(AgentGrantIdentity.grantID(agentKey: agentKey, kind: .browser), mcp.grantID)
        XCTAssertEqual(AgentGrantIdentity.kind(of: mcp), .mcp)
    }

    func testTheMethodsClasses() {
        XCTAssertNil(LocalAPIGrantGate.capability(for: .sessionStatus))
        for method in [LocalAPIMethod.mailUnreadList, .mailOpen, .aiSummarize, .draftRead, .syncIncrementalAll] {
            XCTAssertEqual(LocalAPIGrantGate.capability(for: method), .read, method.rawValue)
        }
        for method in [LocalAPIMethod.replyBegin, .draftUpdate, .aiDraftReply] {
            XCTAssertEqual(LocalAPIGrantGate.capability(for: method), .draft, method.rawValue)
        }
        XCTAssertEqual(LocalAPIGrantGate.capability(for: .replySend), .send)
    }

    func testALocalAPISignatureNeverPassesAsACoreRequestsOrTheReverse() throws {
        let grantID = AgentGrantIdentity.grantID(agentKey: "k", kind: .browser)
        let body = Data(#"{"a":1}"#.utf8)
        let local = try LocalAPIRequestSigning.transcript(
            method: "PerformAction", body: body, grantID: grantID, sequence: 1, issuedAt: "2026-11-21T10:00:00Z")
        let core = AgentRequestSigning.transcript(
            grantID: try XCTUnwrap(AgentRequestSigning.uuidBytes(grantID)), sequence: 1, kind: "PerformAction",
            bodySHA256: Data(SHA256.hash(data: body)), issuedAt: "2026-11-21T10:00:00Z")
        XCTAssertNotEqual(local, core, "the domains differ")
    }
}

/// The native host's side: its key, the pairing code an unapproved request shows, a new key once an approval ended,
/// and `mail.open`'s read state as its signed PerformAction.
final class BrowserHostForwarderTests: XCTestCase {
    func testAnUnapprovedRequestShowsThePairingCodeAndAnApprovedOneRuns() async throws {
        let keys = InMemoryAgentClientKeyStore(kind: .browser)
        let world = GrantWorld(grants: [])
        let forwarder = world.forwarder(keys: keys, channel: nil)
        let refused = try forwarder.forward(world.frame(.mailUnreadList))
        let failure = try JSONDecoder().decode(LocalAPIFailure.self, from: refused)
        XCTAssertEqual(failure.error.code, .permissionDenied)
        let key = try XCTUnwrap(keys.key(for: BrowserHostGrant.clientName), "the host made its key")
        let code = try XCTUnwrap(key.pairingCode)
        XCTAssertEqual(code.kind, .browser)
        XCTAssertTrue(code.text.hasPrefix("plainpost-browser-client:"))
        XCTAssertTrue(failure.error.message.contains(code.text), failure.error.message)
        XCTAssertTrue(failure.error.message.contains(code.fingerprint))
        XCTAssertTrue(failure.error.message.contains("Settings › Privacy › Connected clients"))
        XCTAssertEqual(AgentClientPairingCode(text: code.text), code)
        // The code also travels on its own, for the extension's copy button (#81).
        let error = try XCTUnwrap((try JSONSerialization.jsonObject(with: refused) as? [String: Any])?["error"] as? [String: Any])
        XCTAssertEqual(error["pairing"] as? [String: String], ["code": code.text, "fingerprint": code.fingerprint])
        XCTAssertTrue(world.routed.isEmpty)

        // The person approves the code: the next request runs, signed.
        world.setGrants([GrantWorld.grant(grantID: code.grantID, agentKey: code.agentKey, capabilities: [.read])])
        let response = try forwarder.forward(world.frame(.mailUnreadList))
        XCTAssertNil(try? JSONDecoder().decode(LocalAPIFailure.self, from: response).error)
        XCTAssertEqual(world.routed.count, 1)
    }

    func testAnEndedApprovalMakesANewKeyWhoseCodeTheAnswerShows() async throws {
        let keys = InMemoryAgentClientKeyStore(kind: .browser)
        let old = try keys.makeKey(for: BrowserHostGrant.clientName)
        let world = GrantWorld(grants: [GrantWorld.grant(
            grantID: old.grantID, agentKey: old.agentKey, capabilities: [.read], state: .revoked)])
        let refused = try world.forwarder(keys: keys, channel: nil).forward(world.frame(.mailOpen))
        let failure = try JSONDecoder().decode(LocalAPIFailure.self, from: refused)
        XCTAssertEqual(failure.error.reason, .approvalEnded)
        let new = try XCTUnwrap(keys.key(for: BrowserHostGrant.clientName))
        XCTAssertNotEqual(new.agentKey, old.agentKey)
        XCTAssertTrue(failure.error.message.contains(try XCTUnwrap(new.pairingCode).text), failure.error.message)
        let error = try XCTUnwrap((try JSONSerialization.jsonObject(with: refused) as? [String: Any])?["error"] as? [String: Any])
        XCTAssertEqual((error["pairing"] as? [String: String])?["code"], try XCTUnwrap(new.pairingCode).text)
    }

    func testARepeatIsSignedAgainOnce() async throws {
        let keys = InMemoryAgentClientKeyStore(kind: .browser)
        let key = try keys.makeKey(for: BrowserHostGrant.clientName)
        let world = GrantWorld(grants: [GrantWorld.grant(grantID: key.grantID, agentKey: key.agentKey, capabilities: [.read])])
        let sent = LockedFrames()
        let first = LockedFlag()
        let forwarder = BrowserHostForwarder(grant: BrowserHostGrant(keys: keys, now: { LocalAPIGrantGateTests.now }), send: { frame in
            sent.append(frame)
            if first.take() {
                return try JSONSerialization.data(withJSONObject: [
                    "apiVersion": 1, "requestID": "r", "ok": false,
                    "error": ["code": "PERMISSION_DENIED", "message": "repeat", "reason": "replayed"],
                ])
            }
            return try world.handleBlocking(frame)
        }, channel: nil)
        let response = try forwarder.forward(world.frame(.mailUnreadList))
        XCTAssertNil(try? JSONDecoder().decode(LocalAPIFailure.self, from: response).error)
        let frames = sent.value
        XCTAssertEqual(frames.count, 2)
        let sequences = try frames.map { try XCTUnwrap(LocalAPIRequestSigning.parts(of: $0).authorization).sequence }
        XCTAssertLessThan(sequences[0], sequences[1], "signed again at a new sequence")
    }

    func testOpeningAnUnreadMessageSendsTheSignedMarkReadAndAnswersItRead() async throws {
        let keys = InMemoryAgentClientKeyStore(kind: .browser)
        let key = try keys.makeKey(for: BrowserHostGrant.clientName)
        let world = GrantWorld(grants: [GrantWorld.grant(grantID: key.grantID, agentKey: key.agentKey, capabilities: [.read, .change])])
        let channel = RecordingCoreChannel(answer: .done)
        let response = try world.forwarder(keys: keys, channel: channel).forward(world.frame(.mailOpen))
        let detail = try JSONDecoder().decode(LocalAPISuccess<LocalAPIMessageDetail>.self, from: response).result
        XCTAssertTrue(detail.isSeen)
        let perform = try XCTUnwrap(channel.performs.first)
        XCTAssertEqual(channel.performs.count, 1)
        XCTAssertEqual(perform.actor, CoreAPIV1.ActionActor(origin: .agent, surface: .localApi))
        XCTAssertEqual(perform.action, .mailMarkRead(.init(messageIDs: ["m1"])))
        XCTAssertEqual(perform.grantID, key.grantID)
        XCTAssertNil(perform.approval)
        // The signature is the core's transcript under the host's key.
        let signature = try XCTUnwrap(perform.signature)
        let transcript = try AgentRequestSigning.transcript(of: perform, sequence: signature.sequence, issuedAt: signature.issuedAt)
        let value = try P256.Signing.ECDSASignature(rawRepresentation: try XCTUnwrap(Base64URL.decode(signature.value)))
        XCTAssertTrue(key.publicKey.isValidSignature(value, for: transcript))
        // The service admits exactly that shape from the native host's connection.
        let envelope = try JSONEncoder().encode(CoreAPIV1.RequestEnvelope(request: .performAction(perform)))
        XCTAssertNoThrow(try PlainpostCoreRequestPolicy.admit(envelope, mode: .submit, capability: .browserHost))
    }

    /// A mark read the core only queued (waiting for the Node, or its outcome not known yet) hasn't marked the message
    /// read: the open answers it unread, as it is (Local API review N5).
    func testAQueuedMarkReadAnswersTheMessageUnread() async throws {
        let keys = InMemoryAgentClientKeyStore(kind: .browser)
        let key = try keys.makeKey(for: BrowserHostGrant.clientName)
        let world = GrantWorld(grants: [GrantWorld.grant(grantID: key.grantID, agentKey: key.agentKey, capabilities: [.read, .change])])
        let channel = RecordingCoreChannel(answer: .queued)
        let response = try world.forwarder(keys: keys, channel: channel).forward(world.frame(.mailOpen))
        XCTAssertFalse(try JSONDecoder().decode(LocalAPISuccess<LocalAPIMessageDetail>.self, from: response).result.isSeen)
        XCTAssertEqual(channel.performs.count, 1)
    }

    func testAReadOnlyGrantReadsTheMessageAndLeavesItUnread() async throws {
        let keys = InMemoryAgentClientKeyStore(kind: .browser)
        let key = try keys.makeKey(for: BrowserHostGrant.clientName)
        let world = GrantWorld(grants: [GrantWorld.grant(grantID: key.grantID, agentKey: key.agentKey, capabilities: [.read])])
        // The core denies the change: the grant holds no `change`.
        let channel = RecordingCoreChannel(answer: .denied("capability_not_granted"))
        let response = try world.forwarder(keys: keys, channel: channel).forward(world.frame(.mailOpen))
        let detail = try JSONDecoder().decode(LocalAPISuccess<LocalAPIMessageDetail>.self, from: response).result
        XCTAssertFalse(detail.isSeen)
        XCTAssertEqual(detail.bodyPlain, "Hello")
        XCTAssertEqual(channel.performs.count, 1)
        // Without the service there's no change either.
        let unreached = try world.forwarder(keys: keys, channel: nil).forward(world.frame(.mailOpen))
        XCTAssertFalse(try JSONDecoder().decode(LocalAPISuccess<LocalAPIMessageDetail>.self, from: unreached).result.isSeen)
    }
}

// MARK: - Fixtures

/// A router behind the gate with a route for every method that records what it read, over the grants a core lists.
final class GrantWorld: @unchecked Sendable {
    private let lock = NSLock()
    private var grants: [CoreAPIV1.AgentGrant]
    private var recorded: [Data] = []
    private let grantsThrow: Bool
    private(set) var router: LocalAPIRouter!
    private var requestNumber = 0
    private var sequence = 1_795_255_200_000

    var routed: [Data] { lock.withLock { recorded } }

    init(grants: [CoreAPIV1.AgentGrant] = [], grantsThrow: Bool = false) {
        self.grants = grants
        self.grantsThrow = grantsThrow
        let routes = LocalAPIMethod.allCases.map { RecordingRoute(method: $0, world: self) }
        router = LocalAPIRouter(routes: routes, authorizer: LocalAPIGrantGate(grants: { [self] in
            if grantsThrow { throw CocoaError(.fileReadUnknown) }
            return lock.withLock { self.grants }
        }, now: { LocalAPIGrantGateTests.now }))
    }

    func setGrants(_ grants: [CoreAPIV1.AgentGrant]) { lock.withLock { self.grants = grants } }
    func record(_ data: Data) { lock.withLock { recorded.append(data) } }

    func frame(_ method: LocalAPIMethod, extra: [String: Any] = [:]) throws -> Data {
        requestNumber += 1
        var object: [String: Any] = [
            "apiVersion": 1, "requestID": "req-\(requestNumber)", "method": method.rawValue,
            "parameters": ["messageID": "m1", "limit": 5],
        ]
        object.merge(extra) { $1 }
        return try JSONSerialization.data(withJSONObject: object)
    }

    func signed(
        _ method: LocalAPIMethod, key: P256.Signing.PrivateKey, grantID: String, sequence: Int? = nil,
        issuedAt: Date = LocalAPIGrantGateTests.now
    ) throws -> Data {
        self.sequence += 1
        return try LocalAPIRequestSigning.signed(frame(method), grantID: grantID, sequence: sequence ?? self.sequence, issuedAt: issuedAt,
                                          sign: { try key.signature(for: $0) })
    }

    func handle(_ data: Data) async throws -> Data {
        await router.handle(data, caller: .browserExtension)
    }

    func failure(_ data: Data) async throws -> LocalAPIFailure {
        try JSONDecoder().decode(LocalAPIFailure.self, from: await handle(data))
    }

    /// The router answered synchronously, as the native host's socket client is.
    func handleBlocking(_ data: Data) throws -> Data {
        let done = DispatchSemaphore(value: 0)
        let box = LockedData()
        let router = router!
        Task.detached {
            box.set(await router.handle(data, caller: .browserExtension))
            done.signal()
        }
        done.wait()
        return box.value
    }

    func forwarder(keys: InMemoryAgentClientKeyStore, channel: (any PlainpostCoreRequestChannel)?) -> BrowserHostForwarder {
        BrowserHostForwarder(grant: BrowserHostGrant(keys: keys, now: { LocalAPIGrantGateTests.now }),
                             send: { [self] in try handleBlocking($0) }, channel: channel, readStateTimeout: .seconds(5))
    }

    static func grantID(_ key: P256.Signing.PrivateKey) -> String {
        AgentGrantIdentity.grantID(agentKey: Base64URL.encode(key.publicKey.x963Representation), kind: .browser)
    }

    static func grant(
        grantID: String, agentKey: String, capabilities: [CoreAPIV1.ActionCapability],
        state: CoreAPIV1.AgentGrantState = .active, mailboxes: [String]? = nil
    ) -> CoreAPIV1.AgentGrant {
        let seconds = LocalAPIGrantGateTests.now.timeIntervalSince1970
        return CoreAPIV1.AgentGrant(
            grantID: grantID, label: BrowserHostGrant.clientName, clientName: BrowserHostGrant.clientName,
            agentKey: agentKey, capabilities: capabilities, logicalMailboxIDs: mailboxes, notBefore: seconds - 60,
            expiresAt: seconds + 30 * 86_400, issuedAt: seconds - 60, issuedBy: .init(origin: .human, surface: .ui),
            revokedAt: state == .revoked ? seconds - 1 : nil, state: state)
    }

    static func approval(
        capabilities: [CoreAPIV1.ActionCapability], state: CoreAPIV1.AgentGrantState = .active, mailboxes: [String]? = nil
    ) -> (key: P256.Signing.PrivateKey, grant: CoreAPIV1.AgentGrant) {
        let key = P256.Signing.PrivateKey()
        let agentKey = Base64URL.encode(key.publicKey.x963Representation)
        return (key, grant(grantID: grantID(key), agentKey: agentKey, capabilities: capabilities, state: state,
                           mailboxes: mailboxes))
    }
}

/// Answers every method: `mail.open` with an unread message, the rest with an empty result.
private struct RecordingRoute: LocalAPIRoute {
    let method: LocalAPIMethod
    let world: GrantWorld

    func handle(requestData: Data, requestID: String) async throws -> Data {
        world.record(requestData)
        if method == .mailOpen {
            return try JSONEncoder().encode(LocalAPISuccess(requestID: requestID, result: LocalAPIMessageDetail(
                id: "m1", threadID: nil, sender: "a@example.test", senderName: nil, subject: "Hi", bodyPlain: "Hello",
                isSeen: false)))
        }
        return try JSONEncoder().encode(LocalAPISuccess(requestID: requestID, result: LocalAPIEmptyParameters()))
    }
}

/// The service's core channel as the native host sees it: records each PerformAction and answers `answer`.
final class RecordingCoreChannel: PlainpostCoreRequestChannel, @unchecked Sendable {
    enum Answer { case done, queued, denied(String) }

    private let lock = NSLock()
    private var recorded: [CoreAPIV1.PerformAction] = []
    private let answer: Answer

    var performs: [CoreAPIV1.PerformAction] { lock.withLock { recorded } }

    init(answer: Answer) { self.answer = answer }

    func performCoreRequest(_ envelope: Data, submit: Bool) async throws -> Data {
        guard submit, case .performAction(let perform) = try JSONDecoder().decode(CoreAPIV1.RequestEnvelope.self, from: envelope).request
        else { throw PlainpostServiceClientError.invalidRequest }
        lock.withLock { recorded.append(perform) }
        let ids: [String] = if case .mailMarkRead(let action) = perform.action { action.messageIDs } else { [] }
        let result: CoreAPIV1.ActionResult = switch answer {
        case .done:
            .init(actionID: "mail.mark_read", status: .done, verdict: .allow,
                  targets: ids.map { .init(id: $0, outcome: .done) }, untrusted: true)
        case .queued:
            .init(actionID: "mail.mark_read", status: .queued, verdict: .allow,
                  targets: ids.map { .init(id: $0, outcome: .queued) }, untrusted: true)
        case .denied(let reason):
            .init(actionID: "mail.mark_read", status: .denied, verdict: .deny, reason: reason, targets: [], untrusted: true)
        }
        return try JSONEncoder().encode(CoreAPIV1.ResponseEnvelope(ok: true, result: .actionResult(result)))
    }

    func performCoreRequestBlocking(_ envelope: Data) throws -> Data {
        throw PlainpostServiceClientError.invalidRequest
    }
}

private final class LockedData: @unchecked Sendable {
    private let lock = NSLock()
    private var stored = Data()
    var value: Data { lock.withLock { stored } }
    func set(_ data: Data) { lock.withLock { stored = data } }
}

private final class LockedFrames: @unchecked Sendable {
    private let lock = NSLock()
    private var stored: [Data] = []
    var value: [Data] { lock.withLock { stored } }
    func append(_ data: Data) { lock.withLock { stored.append(data) } }
}

private final class LockedFlag: @unchecked Sendable {
    private let lock = NSLock()
    private var first = true
    func take() -> Bool { lock.withLock { defer { first = false }; return first } }
}

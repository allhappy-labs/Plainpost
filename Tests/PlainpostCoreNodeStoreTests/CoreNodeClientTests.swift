import Foundation
import PlainpostCore
import PlainpostCoreBridge
@testable import PlainpostCoreNodeStore
import PlainpostNodeTransport
import PlainpostProtocolTypes
import PlainpostServiceIPC
import XCTest

/// The shared Node client facade (P6-h0, decision 18): the entry points set the caller, the lane's failures read as
/// the session errors the callers know, and a real core answers the lifecycle (one implementation for both apps; the
/// Go side's facade tests over `nodetest` are core/ffi's submit_node_client_test.go).
final class CoreNodeClientTests: XCTestCase {
    private var directories: [URL] = []

    override func tearDown() {
        for directory in directories { try? FileManager.default.removeItem(at: directory) }
        directories = []
    }

    // MARK: Entry points

    func testTheAppEntryPointAsksAsTheAppAndTheHostAsTheService() async throws {
        let transport = RecordingTransport(answer: .proxy(status: 200, body: Data("{}".utf8)))
        let client = CoreNodeClient(transport: transport, nodeAccountID: "node-account")
        let response = try await client.app.proxy(method: "GET", path: "/v1/status")
        XCTAssertEqual(response.status, 200)
        XCTAssertEqual(response.headers["X-Node"], "yes")
        _ = try await client.host.proxy(method: "POST", path: "/v1/trust/actions", body: Data("{}".utf8), captureDigest: true)
        let proxies = transport.requests.compactMap { request -> CoreAPIV1.NodeProxyRequest? in
            if case .nodeProxyRequest(let proxy) = request { return proxy }
            return nil
        }
        XCTAssertEqual(proxies.map(\.caller), [.app, .service])
        XCTAssertEqual(proxies.map(\.nodeAccountID), ["node-account", "node-account"])
        XCTAssertNil(proxies[0].captureDigest)
        XCTAssertEqual(proxies[1].captureDigest, true)
        XCTAssertEqual(Data(base64Encoded: proxies[1].body), Data("{}".utf8))
    }

    func testTheAppSenderReadsTheLanesFailuresAsSessionErrors() async throws {
        for (failure, expected) in [
            (CoreAPIV1.NodeFailure.nodeUnreachable, NodeSessionError.nodeUnreachable),
            (.transportFailureAfterDispatch, .transportFailureAfterDispatch),
            (.authenticationRejected, .authenticationRejected),
            (.applicationResultUncertain, .applicationResultUncertain),
        ] {
            let sender = CoreNodeClient(transport: RecordingTransport(answer: .failure(failure)), nodeAccountID: "n").app.sender
            do {
                _ = try await sender.send(method: "GET", path: "/v1/status", body: Data(), maximumResponseBytes: 1 << 20)
                XCTFail("\(failure) answered")
            } catch let error as NodeSessionError {
                XCTAssertEqual(error, expected)
            }
        }
        // A route the app may not use is the lane's refusal, not a session error the caller would retry.
        let refused = CoreNodeClient(transport: RecordingTransport(answer: .failure(.pathNotAllowed)), nodeAccountID: "n").app.sender
        do {
            _ = try await refused.send(method: "POST", path: "/v1/mutations", body: Data(), maximumResponseBytes: 1 << 20)
            XCTFail("a refused route answered")
        } catch let error as CoreNodeClientError {
            guard case .node(.pathNotAllowed, _) = error else { return XCTFail("\(error)") }
        }
        // Over the cap the answer is refused as the old senders refused it.
        let big = CoreNodeClient(transport: RecordingTransport(answer: .proxy(status: 200, body: Data(count: 64))), nodeAccountID: "n")
        do {
            _ = try await big.app.sender.send(method: "GET", path: "/v1/status", body: Data(), maximumResponseBytes: 8)
            XCTFail("an answer over the cap was taken")
        } catch let error as NodeSessionError {
            XCTAssertEqual(error, .invalidValue)
        }
    }

    /// P6-h1: the app's scheduled-job pseudo-route (the broker's `/v1/app/scheduled-jobs/operations`) is the core's
    /// `SubmitScheduledJobOperation` with the same bytes, and its answer reads as the broker relayed it.
    func testTheAppsScheduledJobOperationIsTheCoresSubmit() async throws {
        let answer = Data(#"{"idempotencyKey":"k1","kind":"node-sync.mutation-result.v1","state":"applied"}"#.utf8)
        let transport = RecordingTransport(answer: .scheduledJob(status: 200, body: answer))
        let sender = CoreNodeClient(transport: transport, nodeAccountID: "node-account").app.sender
        let body = Data(#"{"kind":"plainpost.app.scheduled-job-operation.v1"}"#.utf8)
        let response = try await sender.send(method: "POST", path: "/v1/app/scheduled-jobs/operations", body: body, maximumResponseBytes: 64 << 10)
        XCTAssertEqual(response.statusCode, 200)
        XCTAssertEqual(response.body, answer)
        guard case .submitScheduledJobOperation(let submitted) = transport.requests.first else {
            return XCTFail("\(transport.requests)")
        }
        XCTAssertEqual(submitted.nodeAccountID, "node-account")
        XCTAssertEqual(Data(base64Encoded: submitted.body), body)
        XCTAssertEqual(transport.requests.count, 1, "no proxy request")
    }

    /// #76: one start names every live membership, each with its Node and the shell's config.
    func testTheHostStartsEveryMembershipWithTheShellsConfig() async throws {
        let transport = RecordingTransport(answer: .started)
        let client = CoreNodeClient(transport: transport, nodeAccountID: "node-account")
        let phone = try await client.host.start([
            CoreNodeClientMembership(nodeAccountID: "node-account", nodeID: "node-a", config: .iPhone(membership: "")),
        ])
        let mac = try await client.host.start([
            CoreNodeClientMembership(nodeAccountID: "member-1", nodeID: "node-a", config: .mac(membership: "member-1")),
            CoreNodeClientMembership(nodeAccountID: "member-2", nodeID: "node-b", config: .mac(membership: "member-2")),
        ])
        XCTAssertEqual(phone, CoreNodeClientsStarted(started: ["node-account"], stopped: []))
        XCTAssertTrue(mac.changed)
        let configs = transport.requests.compactMap { request -> [CoreAPIV1.NodeClientConfig]? in
            if case .nodeClientStart(let start) = request { return start.configs }
            return nil
        }
        XCTAssertEqual(configs, [
            [.init(nodeAccountID: "node-account", nodeID: "node-a", membership: nil, policy: .device, foregroundOnly: true, mirrorWindow: true,
                   approvedDelivery: false)],
            [.init(nodeAccountID: "member-1", nodeID: "node-a", membership: "member-1", policy: .production, foregroundOnly: false,
                   mirrorWindow: false, approvedDelivery: true),
             .init(nodeAccountID: "member-2", nodeID: "node-b", membership: "member-2", policy: .production, foregroundOnly: false,
                   mirrorWindow: false, approvedDelivery: true)],
        ])
    }

    /// The personal release rule (owner decision 2026-11-21): a release names the Nodes this device erased, so the core
    /// drops their unsent conversation-object writes; any other released Node's stay (no `erasedNodeIDs` on the wire).
    func testAReleaseNamesOnlyTheNodesThisDeviceErased() async throws {
        let transport = RecordingTransport(answer: .released)
        let host = CoreNodeClient(transport: transport, nodeAccountID: "node-account").host
        let erased: Set<String> = ["node-a"]
        for nodeID in ["NODE-A", "node-b", nil] {
            _ = try await host.releaseNodeAccounts(nodeID: nodeID, erasedNodeIDs: CoreNodeFormerRelease.erasedNodeIDs(releasing: nodeID, erased: erased))
        }
        XCTAssertEqual(transport.requests, [
            .releaseNodeAccounts(.init(nodeID: "NODE-A", erasedNodeIDs: ["node-a"])),
            .releaseNodeAccounts(.init(nodeID: "node-b")),
            .releaseNodeAccounts(.init(erasedNodeIDs: ["node-a"])),
        ])
    }

    /// Over XPC the transport sends each request in the mode the service admits it in.
    func testTheServiceTransportUsesTheAdmittedMode() async throws {
        let channel = RecordingChannel()
        let client = CoreNodeClient(transport: ServiceCoreNodeTransport(channel: channel), nodeAccountID: "node-account")
        _ = try? await client.app.wakeMirror(urgent: true)
        _ = try? await client.app.proxy(method: "GET", path: "/v1/status")
        XCTAssertEqual(channel.modes, [false, true])
    }

    /// Over XPC the service admits only the app's calls: the facade's lifecycle and mail intents throw a typed refusal
    /// before anything is sent (P6-h2 decides their route on the Mac).
    func testTheXPCFacadeRefusesWhatTheServiceNeverAdmits() async throws {
        let channel = RecordingChannel()
        let facade = CoreNodeClientFacade(
            client: CoreNodeClient(transport: ServiceCoreNodeTransport(channel: channel), nodeAccountID: "node-account"),
            config: .mac(membership: nil), memberships: { [] })
        let calls: [(String, () async throws -> Void)] = [
            ("NodeClientStart", { try await facade.startClient() }),
            ("NodeClientStop", { try await facade.stopClient() }),
            ("PerformMailIntent", { _ = try await facade.perform(.archive, messageID: MessageID("m"), folder: nil) }),
            ("SaveNodeDraft", { _ = try await facade.saveDraft(DraftID("d"), sendLater: nil) }),
            ("SendMailIntent", { _ = try await facade.send(DraftID("d")) }),
            ("NodeMirrorPassBefore", { _ = try await facade.client.host.mirrorPass(before: Date()) }),
            ("NodeProxyRequest", { _ = try await facade.client.host.proxy(method: "GET", path: "/v1/status") }),
        ]
        for (kind, call) in calls {
            do {
                try await call()
                XCTFail("\(kind) went over XPC")
            } catch let error as CoreNodeClientError {
                if kind == "NodeProxyRequest" {
                    // A caller-`service` proxy is admitted as the app's (the service stamps it), so it is sent.
                    XCTAssertNotEqual(error, .notAdmittedOverService(kind))
                } else {
                    XCTAssertEqual(error, .notAdmittedOverService(kind))
                }
            } catch {
                XCTAssertEqual(kind, "NodeProxyRequest", "\(kind): \(error)")
            }
        }
        XCTAssertEqual(channel.modes, [true], "only the proxy is sent")
    }

    /// The duplicate-key spoof against a real writer core: Go keeps the last `caller`, so the app's raw bytes would ask
    /// as the service; the service's forwarded envelope asks as the app and the lane refuses a non-`appRoutes` path.
    func testADuplicateCallerKeyIsRefusedAsTheAppByARealCore() async throws {
        let core = try PlainpostCore(configuration: .init(dataDirectory: try directory(), role: .writer))
        let honest = String(decoding: try JSONEncoder().encode(CoreAPIV1.RequestEnvelope(request: .nodeProxyRequest(.init(
            nodeAccountID: "node-account", caller: .app, method: .post, path: "/v1/mutations", body: "")))), as: UTF8.self)
        let duplicate = Data(honest.replacingOccurrences(of: #""caller":"app""#, with: #""caller":"app","caller":"service""#).utf8)
        XCTAssertNotEqual(Data(honest.utf8), duplicate)
        // Swift reads the first key: the policy sees the app.
        guard case .nodeProxyRequest(let decoded) = try PlainpostCoreRequestPolicy.admit(duplicate, mode: .submit) else {
            return XCTFail("not a proxy")
        }
        XCTAssertEqual(decoded.caller, .app)
        // The raw bytes reach Go as the service: past the app's route check.
        let raw = try await core.submitRaw(duplicate)
        XCTAssertNotEqual(raw.error?.nodeFailure, .pathNotAllowed, "Go read the last caller")
        // What the service forwards is the app's, and refused.
        let forwarded = try PlainpostCoreRequestPolicy.forwardedEnvelope(duplicate, mode: .submit, nodeAttachmentsDirectory: nil)
        let answer = try await core.submitRaw(forwarded)
        XCTAssertFalse(answer.ok)
        XCTAssertEqual(answer.error?.nodeFailure, .pathNotAllowed)
    }

    // MARK: A real core

    func testAWriterCoreAnswersTheLifecycleWithNoClientRunning() async throws {
        let core = try PlainpostCore(configuration: .init(dataDirectory: try directory(), role: .writer))
        let facade = CoreNodeClientFacade(client: CoreNodeClient(transport: InProcessCoreNodeTransport(core: core), nodeAccountID: "node-account"),
                                          config: .iPhone(membership: nil), memberships: { [] })
        let woken = try await facade.wakeMirror(urgent: true)
        XCTAssertFalse(woken)
        let passes = try await facade.mirrorPasses()
        XCTAssertNil(passes)
        let stopped = try await facade.client.host.stop()
        XCTAssertFalse(stopped)
        try await facade.client.host.setVaultOpen(true, lockdown: false)
        let passed = try await facade.client.host.mirrorPass(before: Date().addingTimeInterval(1))
        XCTAssertFalse(passed)
        let unreachable = await facade.mirrorReportsUnreachable()
        XCTAssertNil(unreachable, "no NodeClientState yet")
    }

    func testAReaderCoreRefusesTheClient() async throws {
        let directory = try directory()
        let writer = try PlainpostCore(configuration: .init(dataDirectory: directory, role: .writer))
        _ = writer
        let reader = try PlainpostCore(configuration: .init(dataDirectory: directory, role: .reader))
        let client = CoreNodeClient(transport: InProcessCoreNodeTransport(core: reader), nodeAccountID: "node-account")
        do {
            _ = try await client.app.wakeMirror()
            XCTFail("a reader core woke a mirror")
        } catch let PlainpostCore.CoreError.failed(code, _) {
            XCTAssertEqual(code, .forbidden)
        }
    }

    func testTheFacadeFollowsTheCoresEvents() async throws {
        let facade = CoreNodeClientFacade(client: CoreNodeClient(transport: RecordingTransport(answer: .started), nodeAccountID: "n"),
                                          config: .mac(membership: nil), memberships: { [] })
        let committed = expectation(description: "the post-sync work")
        let accounts = AccountsBox()
        await facade.setMirrorCommitted { ids in
            accounts.set(ids)
            committed.fulfill()
        }
        facade.observe(.nodeClientState(.init(nodeAccountID: "member-1", nodeID: "40000000-0000-4000-8000-000000000917", running: true, status: .connected, mirrorUnreachable: true)))
        let unreachable = await facade.mirrorReportsUnreachable()
        XCTAssertEqual(unreachable, true)
        facade.observe(.nodeMirrorCommitted(.init(nodeID: "node", accountIDs: ["a", "b"])))
        await fulfillment(of: [committed], timeout: 5)
        XCTAssertEqual(accounts.value, [AccountID("a"), AccountID("b")])
    }

    func testASendLaterSavesPinIsTheRevisionAndDigestTheCoreFiled() {
        let saved = CoreNodeClientFacade.dispatch(.init(operationID: "op", route: .node, state: .confirmed, outcome: .confirmed,
                                                        savedRevision: "4", savedDigest: "digest-4"))
        XCTAssertEqual(saved.savedPin, NodeDraftPin(revision: "4", digest: "digest-4"))
        // No digest (an older answer, or not a save): no pin rather than half of one.
        let unpinned = CoreNodeClientFacade.dispatch(.init(operationID: "op", route: .node, state: .confirmed, outcome: .confirmed,
                                                           savedRevision: "4"))
        XCTAssertNil(unpinned.savedPin)
    }

    // MARK: Helpers

    private func directory() throws -> URL {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("core-node-client-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        directories.append(directory)
        return directory
    }
}

private final class AccountsBox: @unchecked Sendable {
    private let lock = NSLock()
    private var ids: [AccountID] = []
    var value: [AccountID] { lock.withLock { ids } }
    func set(_ value: [AccountID]) { lock.withLock { ids = value } }
}

/// A core transport that records each request and answers one scripted way.
private final class RecordingTransport: CoreNodeClientTransport, @unchecked Sendable {
    enum Answer {
        case proxy(status: Int, body: Data)
        case failure(CoreAPIV1.NodeFailure)
        case started
        case scheduledJob(status: Int, body: Data)
        case released
    }

    private let lock = NSLock()
    private var recorded: [CoreAPIV1.Request] = []
    let answer: Answer

    init(answer: Answer) {
        self.answer = answer
    }

    var requests: [CoreAPIV1.Request] { lock.withLock { recorded } }

    func submitResponse(_ request: CoreAPIV1.Request) async throws -> CoreAPIV1.ResponseEnvelope {
        lock.withLock { recorded.append(request) }
        switch answer {
        case .proxy(let status, let body):
            return .init(ok: true, result: .nodeProxyRequestResult(.init(
                status: status, headers: [.init(name: "X-Node", value: "yes")], body: body.base64EncodedString(),
                signedRequestDigest: nil)))
        case .failure(let failure):
            return .init(ok: false, error: .init(code: .nodeFailure, message: "lane", nodeFailure: failure))
        case .started:
            var configs: [CoreAPIV1.NodeClientConfig] = []
            if case .nodeClientStart(let start) = request { configs = start.configs }
            return .init(ok: true, result: .nodeClientStartResult(.init(started: configs.map(\.nodeAccountID), stopped: [])))
        case .scheduledJob(let status, let body):
            return .init(ok: true, result: .scheduledJobOperationResult(.init(status: status, body: body.base64EncodedString())))
        case .released:
            return .init(ok: true, result: .releaseNodeAccountsResult(.init(released: [], failed: [])))
        }
    }
}

/// The app's XPC core channel, recording the mode of each request.
private final class RecordingChannel: PlainpostCoreRequestChannel, @unchecked Sendable {
    private let lock = NSLock()
    private var submits: [Bool] = []
    var modes: [Bool] { lock.withLock { submits } }

    func performCoreRequest(_ envelope: Data, submit: Bool) async throws -> Data {
        lock.withLock { submits.append(submit) }
        return Data(#"{"ok":false,"error":{"code":"internal","message":"test"}}"#.utf8)
    }

    func performCoreRequestBlocking(_ envelope: Data) throws -> Data {
        Data(#"{"ok":false,"error":{"code":"internal","message":"test"}}"#.utf8)
    }
}

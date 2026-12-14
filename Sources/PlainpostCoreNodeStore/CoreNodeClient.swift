import Foundation
import PlainpostCore
import PlainpostCoreBridge
import PlainpostNodeTransport
import PlainpostProtocolTypes
import PlainpostServiceIPC

/// The one Swift facade over the core's Node clients (phase 6 plan, decision 18; P6-h0), used by both shells. The
/// core runs one client per live membership (#76): a `CoreNodeClient` names one membership's Node account for its
/// traffic, and `Host.start` hands the core every live membership at once.
///
/// It speaks to a writer core through a `CoreNodeClientTransport`: in process (`PlainpostCore`, the iPhone's core and
/// the Mac service's) or over the Mac's XPC core channel (`PlainpostCoreRequestChannel`, the Mac app to its service).
/// Two entry points set who is asking, never the caller of a request:
///
/// - `app`: the app's own Node traffic (`NodeProxyRequest` with caller `app`, checked against the lane's `appRoutes`),
///   attachment fetches and mirror wakes. Over XPC the service stamps `app` again on whatever arrives
///   (`PlainpostCoreRequestPolicy.forwardedEnvelope`), so the payload's caller is never the app's to choose.
/// - `host`: the lifecycle (`NodeClientStart`/`Stop`, the vault, a push wake's pass) and host-internal signed traffic
///   (trust actions, join helpers: caller `service`). Only an in-process core takes these; the Mac app has no
///   admission for them.
public struct CoreNodeClient: Sendable {
    public let transport: any CoreNodeClientTransport
    /// Custody's Node account (`NodeSessionCheck`'s key) the proxied traffic signs as.
    public let nodeAccountID: String

    public init(transport: any CoreNodeClientTransport, nodeAccountID: String) {
        self.transport = transport
        self.nodeAccountID = nodeAccountID
    }

    /// The app's entry point: caller `app`.
    public var app: App { App(client: self) }
    /// The host's entry point: lifecycle and caller `service`.
    public var host: Host { Host(client: self) }

    /// The app's view of the Node session: every request is a `NodeProxyRequest` with caller `app`.
    public struct App: Sendable {
        let client: CoreNodeClient

        public func proxy(method: String, path: String, body: Data = Data()) async throws -> CoreNodeProxyResponse {
            try await client.proxy(method: method, path: path, body: body, caller: .app, captureDigest: false)
        }

        /// Streams a `/v1/mail/attachments/` answer to `destination` (the app's container); the status and bytes.
        public func fetchAttachment(path: String, to destination: URL) async throws -> (status: Int, bytes: Int) {
            let result = try await client.submit(.nodeAttachmentFetch(.init(
                nodeAccountID: client.nodeAccountID, path: path, destination: destination.path
            )))
            guard case .nodeAttachmentFetchResult(let fetched) = result else { throw CoreNodeClientError.unexpectedResult }
            return (Int(fetched.status), Int(fetched.bytes))
        }

        /// Asks the running mirror loop for a pass now; false while the client is stopped.
        @discardableResult
        public func wakeMirror(urgent: Bool = false) async throws -> Bool {
            let result = try await client.submit(.nodeMirrorWake(.init(urgent: urgent)))
            guard case .nodeMirrorWakeResult(let woken) = result else { throw CoreNodeClientError.unexpectedResult }
            return woken.running
        }

        /// The mirror loop's passes (`NodeMirrorPasses`).
        public func mirrorPasses() async throws -> CoreNodeMirrorPasses {
            let result = try await client.submit(.nodeMirrorPasses(.init()))
            guard case .nodeMirrorPassesResult(let passes) = result else { throw CoreNodeClientError.unexpectedResult }
            return CoreNodeMirrorPasses(
                running: passes.running, inFlight: passes.inFlight, finished: Int(passes.finished),
                lastSucceededAt: passes.lastSucceededAt.map { Date(timeIntervalSince1970: $0) }
            )
        }

        /// One page of a search's Node phase (`NodeSearch`, P6-n2), as the request names it: without `nodeAccountID`
        /// (what `CoreNodeSearchPhase` sends, #76) the core asks each account's own Node and merges the pages; one
        /// naming a Node account searches only that Node. The answer is the response envelope, refusals included, so
        /// the search phase can tell a cancelled page (`closed`, `store_unavailable` after a reset) from a failed one.
        /// Cancelling the calling task cancels the page: in an in-process core through `CancelSubmit`; over XPC the
        /// client's wait ends with `CancellationError` and its cancel reaches the service's page (P6-u4,
        /// `cancelCoreRequest`).
        public func search(_ request: CoreAPIV1.NodeSearch) async throws -> CoreAPIV1.ResponseEnvelope {
            try await client.transport.submitResponse(.nodeSearch(request))
        }

        /// The Sync Node page's reads of `nodeID`'s Node (`NodeOverview`, #76): its status, capabilities and catalog on
        /// the lane of the client the core runs for that Node, whichever membership this client names.
        public func overview(nodeID: String) async throws -> CoreAPIV1.NodeOverviewResult {
            guard case .nodeOverviewResult(let result) = try await client.submit(.nodeOverview(.init(nodeID: nodeID))) else {
                throw CoreNodeClientError.unexpectedResult
            }
            return result
        }

        /// One user-record sync pass with this client's Node (`UserRecordSync`, P6-u4): every kind, the core's and
        /// Swift's, through the lane; `force` runs it now (a local edit, the app coming forward). Over XPC the service
        /// stamps its own Node account.
        @discardableResult
        public func syncUserRecords(force: Bool) async throws -> CoreAPIV1.UserRecordSyncResult {
            guard case .userRecordSyncResult(let result) = try await client.submit(.userRecordSync(.init(
                nodeAccountID: client.nodeAccountID, force: force
            ))) else { throw CoreNodeClientError.unexpectedResult }
            return result
        }

        /// `NodeSessionRequestSending` over this entry point (the runtime's `nodeAppSender`).
        public var sender: CoreNodeAppSender { CoreNodeAppSender(app: self) }
    }

    /// The host's entry point: the client's lifecycle and host-internal traffic (caller `service`).
    public struct Host: Sendable {
        let client: CoreNodeClient

        /// The membership's Node account this entry point signs as.
        public var nodeAccountID: String { client.nodeAccountID }

        /// Runs one client per live membership (`NodeClientStart{configs}`, #76): the whole set, so a membership left
        /// out stops and is forgotten; an empty list stops every client. Answers which clients (re)started and which
        /// stopped; a membership already running unchanged is in neither.
        @discardableResult
        public func start(_ memberships: [CoreNodeClientMembership]) async throws -> CoreNodeClientsStarted {
            let result = try await client.submit(.nodeClientStart(.init(configs: memberships.map { $0.wire() })))
            guard case .nodeClientStartResult(let started) = result else { throw CoreNodeClientError.unexpectedResult }
            return CoreNodeClientsStarted(started: started.started, stopped: started.stopped)
        }

        /// Stops every client (each keeps its config for a `RunFor` window); false when none was running.
        @discardableResult
        public func stop() async throws -> Bool {
            let result = try await client.submit(.nodeClientStop(.init()))
            guard case .nodeClientStopResult(let stopped) = result else { throw CoreNodeClientError.unexpectedResult }
            return stopped.stopped
        }

        /// Decision 4's mayDispatch: the Mac's vault and lockdown; the iPhone sends `(true, false)` once.
        public func setVaultOpen(_ open: Bool, lockdown: Bool) async throws {
            _ = try await client.submit(.nodeClientSetVaultOpen(.init(vaultOpen: open, lockdown: lockdown)))
        }

        /// A push wake's pass: true when a mirror pass that started after the ask succeeded before `deadline`, on this
        /// membership's client (`onlyThisMembership`: a push its Node sent) or on every client.
        public func mirrorPass(before deadline: Date, onlyThisMembership: Bool = false) async throws -> Bool {
            let result = try await client.submit(.nodeMirrorPassBefore(.init(
                deadline: max(0, deadline.timeIntervalSince1970), nodeAccountID: onlyThisMembership ? client.nodeAccountID : nil)))
            guard case .nodeMirrorPassBeforeResult(let pass) = result else { throw CoreNodeClientError.unexpectedResult }
            return pass.passed
        }

        /// Releases one Node's accounts on this device (`ReleaseNodeAccounts`, #76): a membership ended. Without a Node,
        /// every account of a Node no running client's trust names (no membership is live). The core keeps the
        /// data-loss guard: an account not signed in here that another live Node lists stays, in `failed`.
        /// `erasedNodeIDs` names the released Nodes this device erased: their unsent conversation-object writes go.
        public func releaseNodeAccounts(nodeID: String?, erasedNodeIDs: [String] = []) async throws -> CoreAPIV1.ReleaseNodeAccountsResult {
            let request = CoreAPIV1.ReleaseNodeAccounts(nodeID: nodeID, erasedNodeIDs: erasedNodeIDs.isEmpty ? nil : erasedNodeIDs)
            guard case .releaseNodeAccountsResult(let result) = try await client.submit(.releaseNodeAccounts(request))
            else { throw CoreNodeClientError.unexpectedResult }
            return result
        }

        /// The lane's session changed (a join or recovery released custody): every lane is admitted again.
        public func invalidate() async throws {
            _ = try await client.submit(.nodeClientInvalidate(.init(nodeAccountID: client.nodeAccountID)))
        }

        /// Host-internal signed traffic (caller `service`): trust pages capture the signed-request digest.
        public func proxy(method: String, path: String, body: Data = Data(), captureDigest: Bool = false) async throws -> CoreNodeProxyResponse {
            try await client.proxy(method: method, path: path, body: body, caller: .service, captureDigest: captureDigest)
        }
    }

    // MARK: Transport

    func submit(_ request: CoreAPIV1.Request) async throws -> CoreAPIV1.Result {
        let response = try await transport.submitResponse(request)
        if response.ok, let result = response.result { return result }
        if let error = response.error {
            if let failure = error.nodeFailure { throw CoreNodeClientError.node(failure, message: error.message) }
            throw PlainpostCore.CoreError.failed(code: error.code, message: error.message)
        }
        throw PlainpostCore.CoreError.undecodable("a response with neither a result nor an error")
    }

    func proxy(
        method: String, path: String, body: Data, caller: CoreAPIV1.NodeProxyRequestCaller, captureDigest: Bool
    ) async throws -> CoreNodeProxyResponse {
        guard let wireMethod = CoreAPIV1.NodeProxyRequestMethod(rawValue: method) else {
            throw NodeSessionError.invalidValue
        }
        let request = CoreAPIV1.NodeProxyRequest(
            nodeAccountID: nodeAccountID, caller: caller, method: wireMethod, path: path,
            body: body.base64EncodedString(), captureDigest: captureDigest ? true : nil
        )
        let result = try await submit(.nodeProxyRequest(request))
        guard case .nodeProxyRequestResult(let answer) = result, let bytes = Data(base64Encoded: answer.body) else {
            throw CoreNodeClientError.unexpectedResult
        }
        var headers: [String: String] = [:]
        for header in answer.headers { headers[header.name] = header.value }
        return CoreNodeProxyResponse(status: Int(answer.status), headers: headers, body: bytes, signedRequestDigest: answer.signedRequestDigest)
    }
}

/// One Node answer through the core's lane (`NodeProxyRequestResult`).
public struct CoreNodeProxyResponse: Equatable, Sendable {
    public let status: Int
    public let headers: [String: String]
    public let body: Data
    /// base64url SHA-256 of the signed request header, when the request asked for it (`captureDigest`).
    public let signedRequestDigest: String?
}

/// The mirror loop's passes (`NodeMirrorPassesResult`).
public struct CoreNodeMirrorPasses: Equatable, Sendable {
    public let running: Bool
    public let inFlight: Bool
    public let finished: Int
    public let lastSucceededAt: Date?
}

/// One live membership's client in `NodeClientStart` (#76): its Node account (custody's key, the client's key in the
/// core), its Node (the accounts whose source names it are this client's) and the shell's config.
public struct CoreNodeClientMembership: Equatable, Sendable {
    public let nodeAccountID: String
    /// The membership's Node ID (`NodeAccountMembership.nodeID`), compared without case by the core.
    public let nodeID: String
    public let config: CoreNodeClientConfig

    public init(nodeAccountID: String, nodeID: String, config: CoreNodeClientConfig) {
        self.nodeAccountID = nodeAccountID
        self.nodeID = nodeID
        self.config = config
    }

    func wire() -> CoreAPIV1.NodeClientConfig { config.wire(nodeAccountID: nodeAccountID, nodeID: nodeID) }
}

/// `NodeClientStart`'s answer: the Node accounts whose client (re)started, and the ones stopped and forgotten.
public struct CoreNodeClientsStarted: Equatable, Sendable {
    public let started: [String]
    public let stopped: [String]

    public init(started: [String], stopped: [String]) {
        self.started = started
        self.stopped = stopped
    }

    /// Something changed.
    public var changed: Bool { !started.isEmpty || !stopped.isEmpty }
}

/// The shell's differences (decision 4), without the Node account and Node the membership names.
public struct CoreNodeClientConfig: Equatable, Sendable {
    public enum Policy: String, Sendable {
        /// The Mac: hysteresis both ways.
        case production
        /// The iPhone: a fallback that isn't a flap ends at the Node's first answer.
        case device
    }

    public var membership: String?
    /// The membership's trust audience (#76; `NodeClientConfig.audience`): a team membership's Node never receives a
    /// user record that belongs to no Node-backed account, and its release takes its records off this device. Nil:
    /// personal, as the core reads an absent audience.
    public var audience: CoreAPIV1.NodeClientConfigAudience?
    public var policy: Policy
    public var foregroundOnly: Bool
    public var mirrorWindow: Bool
    public var approvedDelivery: Bool

    public init(
        membership: String?, audience: CoreAPIV1.NodeClientConfigAudience? = nil, policy: Policy, foregroundOnly: Bool,
        mirrorWindow: Bool, approvedDelivery: Bool
    ) {
        self.membership = membership
        self.audience = audience
        self.policy = policy
        self.foregroundOnly = foregroundOnly
        self.mirrorWindow = mirrorWindow
        self.approvedDelivery = approvedDelivery
    }

    /// The Mac service's: production policy, whole histories, approved delivery, always running.
    public static func mac(membership: String?, audience: CoreAPIV1.NodeClientConfigAudience? = nil) -> CoreNodeClientConfig {
        CoreNodeClientConfig(membership: membership, audience: audience, policy: .production, foregroundOnly: false, mirrorWindow: false, approvedDelivery: true)
    }

    /// The iPhone's: device policy, the recent-mail window, foreground only, no approved delivery.
    public static func iPhone(membership: String?, audience: CoreAPIV1.NodeClientConfigAudience? = nil) -> CoreNodeClientConfig {
        CoreNodeClientConfig(membership: membership, audience: audience, policy: .device, foregroundOnly: true, mirrorWindow: true, approvedDelivery: false)
    }

    func wire(nodeAccountID: String, nodeID: String) -> CoreAPIV1.NodeClientConfig {
        CoreAPIV1.NodeClientConfig(
            nodeAccountID: nodeAccountID, nodeID: nodeID, membership: membership.flatMap { $0.isEmpty ? nil : $0 }, audience: audience,
            policy: policy == .production ? .production : .device,
            foregroundOnly: foregroundOnly, mirrorWindow: mirrorWindow, approvedDelivery: approvedDelivery
        )
    }
}

public enum CoreNodeClientError: Error, Equatable, Sendable {
    /// The core answered a request with another result kind.
    case unexpectedResult
    /// The lane's failure (`node_failure`), with its kind.
    case node(CoreAPIV1.NodeFailure, message: String)
    /// Over the Mac's XPC core channel: a request the service never admits from the app (the client's lifecycle,
    /// `PerformMailIntent`, `SaveNodeDraft`, `SendMailIntent`, a push wake's pass), with its wire kind. Refused before
    /// anything is sent; the service runs these on its own core (P6-h2).
    case notAdmittedOverService(String)

    /// The Swift session error the callers of `NodeSessionRequestSending` read (`PlainpostNodeSessionFailure`'s).
    public var sessionError: NodeSessionError? {
        guard case .node(let failure, _) = self else { return nil }
        switch failure {
        case .nodeUnreachable: return .nodeUnreachable
        case .transportFailure: return .transportFailure
        case .transportFailureAfterDispatch: return .transportFailureAfterDispatch
        case .applicationResultUncertain: return .applicationResultUncertain
        case .authenticationRejected: return .authenticationRejected
        case .invalidValue, .untrustedResponse: return .invalidValue
        case .pathNotAllowed, .notAdmitted, .unavailable, .unknown: return nil
        }
    }
}

/// The app's Node sender over the facade (replacing `ServiceBrokeredNodeSender` and `BrokerAppSender` once the hosts
/// switch, P6-h1/h2): a refusal the session errors don't name (path not allowed, not admitted, unavailable) stays a
/// `CoreNodeClientError`.
public struct CoreNodeAppSender: NodeSessionRequestSending {
    /// Stands in for the Node URL, which stays inside the core.
    static let responseURL = URL(string: "plainpost-core-lane:/")!

    let app: CoreNodeClient.App

    /// The broker's app pseudo-route for a scheduled-job operation (`NodeSyncPlatformCodec.appScheduledJobOperationPath`).
    static let scheduledJobOperationPath = "/v1/app/scheduled-jobs/operations"

    public func send(method: String, path: String, body: Data, maximumResponseBytes: Int) async throws -> NodeHTTPResponse {
        // P6-h1 (P6-r2's decision 4): the app's scheduled-job operation is the core's `SubmitScheduledJobOperation`
        // with the same bytes; the core signs it and keeps the 120 s retry window.
        if method == "POST", path == Self.scheduledJobOperationPath {
            return try await scheduledJobOperation(body, maximumResponseBytes: maximumResponseBytes)
        }
        let response: CoreNodeProxyResponse
        do {
            response = try await app.proxy(method: method, path: path, body: body)
        } catch let error as CoreNodeClientError {
            throw error.sessionError ?? error
        }
        guard response.body.count <= maximumResponseBytes else { throw NodeSessionError.invalidValue }
        return NodeHTTPResponse(statusCode: response.status, url: Self.responseURL, headers: response.headers, body: response.body)
    }

    private func scheduledJobOperation(_ body: Data, maximumResponseBytes: Int) async throws -> NodeHTTPResponse {
        let result: CoreAPIV1.Result
        do {
            result = try await app.client.submit(.submitScheduledJobOperation(.init(
                nodeAccountID: app.client.nodeAccountID, body: body.base64EncodedString())))
        } catch let error as CoreNodeClientError {
            throw error.sessionError ?? error
        }
        guard case .scheduledJobOperationResult(let answer) = result, let bytes = Data(base64Encoded: answer.body) else {
            throw CoreNodeClientError.unexpectedResult
        }
        guard bytes.count <= maximumResponseBytes else { throw NodeSessionError.invalidValue }
        return NodeHTTPResponse(statusCode: answer.status, url: Self.responseURL,
                                headers: ["content-type": "application/json"], body: bytes)
    }
}

/// How the facade reaches a writer core: in process or over the Mac's XPC core channel. The answer is the response
/// envelope, so the lane's `nodeFailure` survives (`PlainpostCoreClient` keeps only the code).
public protocol CoreNodeClientTransport: Sendable {
    func submitResponse(_ request: CoreAPIV1.Request) async throws -> CoreAPIV1.ResponseEnvelope
}

/// The in-process writer core (the iPhone app's, the Mac service's).
public struct InProcessCoreNodeTransport: CoreNodeClientTransport {
    public let core: PlainpostCore

    public init(core: PlainpostCore) {
        self.core = core
    }

    public func submitResponse(_ request: CoreAPIV1.Request) async throws -> CoreAPIV1.ResponseEnvelope {
        try await core.submitRaw(JSONEncoder().encode(CoreAPIV1.RequestEnvelope.attributed(request)))
    }
}

/// The Mac app's: its service's writer core over XPC. The service admits only the app's Node requests
/// (`NodeProxyRequest`, `NodeAttachmentFetch` into the Node attachments directory, `NodeMirrorWake`,
/// `NodeMirrorPasses`) and stamps caller `app`. Anything else (`host`'s lifecycle and caller-`service` proxy, the
/// facade's `startClient`/`stopClient`/`perform`/`saveDraft`/`send`) throws `CoreNodeClientError.notAdmittedOverService`
/// without a round trip.
public struct ServiceCoreNodeTransport: CoreNodeClientTransport {
    public let channel: any PlainpostCoreRequestChannel

    public init(channel: any PlainpostCoreRequestChannel) {
        self.channel = channel
    }

    public func submitResponse(_ request: CoreAPIV1.Request) async throws -> CoreAPIV1.ResponseEnvelope {
        guard let mode = PlainpostCoreRequestPolicy.mode(of: request) else {
            throw CoreNodeClientError.notAdmittedOverService(PlainpostCoreRequestPolicy.kind(of: request))
        }
        let envelope = try JSONEncoder().encode(CoreAPIV1.RequestEnvelope.attributed(request))
        let raw = try await channel.performCoreRequest(envelope, submit: mode == .submit)
        do {
            return try JSONDecoder().decode(CoreAPIV1.ResponseEnvelope.self, from: raw)
        } catch {
            throw PlainpostCore.CoreError.undecodable(String(describing: error))
        }
    }
}

/// `NodeClientFacade` (PlainpostCore) over `CoreNodeClient`: the one implementation both shells hand the shared
/// code (P6-h0). `client` is the membership whose Node the app's own traffic names (the active one); `startClient`
/// starts every live membership's client (`memberships`, #76), and the mirror's unreachable signal is any running
/// client's. In process, `observe(_:)` feeds it the core's events (`CoreMailEngine.observeEvents`): the
/// `NodeClientState` it reports reachability from and the `NodeMirrorCommitted` the post-sync work runs on. Over
/// XPC it has no events: `mirrorReportsUnreachable` is nil (so `accountStates` reads every account as reachable) and
/// the committed handler never runs (the service's own runtime does that work).
///
/// Over XPC (`ServiceCoreNodeTransport`) only the app's calls work: `wakeMirror`, `mirrorPasses`. `startClient`,
/// `stopClient`, `perform`, `saveDraft` and `send` throw `CoreNodeClientError.notAdmittedOverService`: the Mac app's
/// mail intents keep their service operations until P6-h2 decides their route.
public final class CoreNodeClientFacade: NodeClientFacade, @unchecked Sendable {
    public let client: CoreNodeClient
    public let config: CoreNodeClientConfig
    /// Every live membership's client, read at each `startClient`.
    public let memberships: @Sendable () -> [CoreNodeClientMembership]
    private let lock = NSLock()
    /// Each client's mirror's unreachable signal, by Node account; a stopped client's goes.
    private var unreachable: [String: Bool] = [:]
    private var committed: (@Sendable ([AccountID]) async -> Void)?

    public init(client: CoreNodeClient, config: CoreNodeClientConfig, memberships: @escaping @Sendable () -> [CoreNodeClientMembership]) {
        self.client = client
        self.config = config
        self.memberships = memberships
    }

    /// Feeds one core event (`CoreMailEngine.observeEvents { facade.observe($0) }`).
    public func observe(_ event: CoreAPIV1.CoreEvent) {
        switch event {
        case .nodeClientState(let state):
            lock.withLock { unreachable[state.nodeAccountID] = state.running ? state.mirrorUnreachable : nil }
        case .nodeMirrorCommitted(let commit):
            guard let handler = lock.withLock({ committed }) else { return }
            let accounts = commit.accountIDs.map { AccountID($0) }
            // The post-sync work never holds up the core's event delivery.
            Task.detached(priority: .utility) { await handler(accounts) }
        default:
            break
        }
    }

    public func startClient() async throws { try await client.host.start(memberships()) }

    public func stopClient() async throws { try await client.host.stop() }

    @discardableResult
    public func wakeMirror(urgent: Bool) async throws -> Bool { try await client.app.wakeMirror(urgent: urgent) }

    public func mirrorPasses() async throws -> DeviceNodeMirrorPasses? {
        let passes = try await client.app.mirrorPasses()
        guard passes.running else { return nil }
        return DeviceNodeMirrorPasses(inFlight: passes.inFlight, finished: passes.finished, lastSucceededAt: passes.lastSucceededAt)
    }

    public func mirrorReportsUnreachable() async -> Bool? {
        lock.withLock { unreachable.isEmpty ? nil : unreachable.values.contains(true) }
    }

    public func perform(_ kind: MailIntentKind, messageID: MessageID, folder: String?) async throws -> NodeClientDispatch {
        guard let intent = CoreAPIV1.PerformMailIntentIntent(rawValue: kind.rawValue) else {
            throw CoreNodeClientError.unexpectedResult
        }
        return try await dispatch(.performMailIntent(.init(messageID: messageID.rawValue, intent: intent, folder: folder)))
    }

    public func saveDraft(_ draftID: DraftID, sendLater: NodeClientSendLaterSave?) async throws -> NodeClientDispatch {
        let later = sendLater.map { CoreAPIV1.NodeDraftSendLater(baseRevision: $0.baseRevision, carriesMarkdown: true) }
        return try await dispatch(.saveNodeDraft(.init(draftID: draftID.rawValue, sendLater: later)))
    }

    public func send(_ draftID: DraftID) async throws -> NodeClientDispatch {
        try await dispatch(.sendMailIntent(.init(draftID: draftID.rawValue)))
    }

    public func setMirrorCommitted(_ handler: (@Sendable ([AccountID]) async -> Void)?) async {
        lock.withLock { committed = handler }
    }

    private func dispatch(_ request: CoreAPIV1.Request) async throws -> NodeClientDispatch {
        guard case .mailIntentDispatch(let dispatch) = try await client.submit(request) else {
            throw CoreNodeClientError.unexpectedResult
        }
        return Self.dispatch(dispatch)
    }

    static func dispatch(_ dispatch: CoreAPIV1.MailIntentDispatch) -> NodeClientDispatch {
        let outcome: DeviceNodeMailOutcome = switch dispatch.outcome {
        case .confirmed: .confirmed
        case .waitingForNode: .waitingForNode
        case .uncertain: .uncertain
        case .failed: .failed(dispatch.failure ?? "This change can't be sent.")
        // Client-runtime A2/A4 outcomes a Node-backed change of these callers doesn't reach yet (A5 gives them their
        // own cases): nothing took effect; waitingForApproval is reserved for agent-actions slice 5.
        case .cancelled, .withdrawn: .failed(dispatch.failure ?? "This change was withdrawn.")
        case .waitingForApproval: .waitingForNode
        }
        return NodeClientDispatch(outcome: outcome, direct: dispatch.route == .direct, admitted: dispatch.state == .admitted,
                                  savedRevision: dispatch.savedRevision, savedDigest: dispatch.savedDigest,
                                  draftConflict: dispatch.draftConflict.map(PlainpostCore.revisionConflict))
    }
}

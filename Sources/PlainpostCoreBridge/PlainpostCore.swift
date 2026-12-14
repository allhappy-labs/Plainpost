import Foundation
import os
import PlainpostAccounts
import PlainpostCore
import PlainpostCoreC
import PlainpostProtocolTypes
import Synchronization

/// An event from the core (`Protocol/core-api-v1`, `eventEnvelope`).
public typealias CoreEvent = CoreAPIV1.EventEnvelope

/// The core's answer behind a failed mail action, for both apps' copy and log. The code is
/// content-free; the core's message (which may name an address or folder) never goes in.
extension PlainpostCore.CoreError: MailActionFailureDescribing {
    public var mailActionFailureKind: MailActionFailureKind? {
        guard case let .failed(code, _) = self else { return nil }
        switch code {
        case .nodeUnavailable: return .nodeUnreachable
        case .nodeFailure: return .nodeFailed
        case .providerFailure: return .serverFailed
        case .hostTimeout: return .timedOut
        case .credentialUnavailable: return .signInNeeded
        case .storeUnavailable: return .storageUnavailable
        case .replyTooLarge: return .tooLargeToLoad
        default: return nil
        }
    }

    public var mailActionDiagnosticCode: String {
        switch self {
        case .openFailed(let code): "openFailed(\(code))"
        case .failed(let code, _): "failed(\(code.rawValue))"
        case .undecodable: "undecodable"
        case .closed: "closed"
        }
    }
}

/// The Go mail core, opened in-process through its C ABI (Spec A, A2: `pp_core_*`).
///
/// - `call` answers a bounded read synchronously (it never does network I/O or waits on the
///   host), so it's `nonisolated` and safe from any thread.
/// - `submit` runs a request in the core and returns when its `CallResult` event arrives.
/// - `events` carries every event the core emits, decoded. The C callbacks only copy the bytes
///   and yield them: they never block, decode or touch the main actor. It's an `AsyncStream`, so
///   it has **one consumer**: iterate it from one task (a second iterator splits the events
///   between them). A slow consumer loses nothing that matters (FFI-2, `CoreEventBuffer`): while
///   they wait, MailboxChanged events coalesce per account and mailbox (the highest seq) and
///   SyncState events per account and mailbox (the latest); every other kind is kept in order,
///   except LogEvents and CallResults past the newest 256 waiting (already in the unified log, and
///   with their submitter), each counted in `diagnostics.droppedEventCount`. CallResults and
///   CoreFaults are routed before the buffer, so a submit's answer and a fault never wait for the
///   consumer.
/// - Host requests run one at a time on the core's host executor, each with a timeout. A handler
///   that outlives its timeout is cancelled (cooperatively: it should check for cancellation), the
///   core gets `host_timeout` at once, and the next host request waits until that handler has
///   returned, so host handlers never overlap.
/// - A `CoreFault` (a panic the core recovered) is logged and kept in `CoreDiagnostics`.
public actor PlainpostCore {
    public struct Configuration: Sendable {
        public var dataDirectory: URL
        public var role: CoreAPIV1.CoreRole
        public var memoryLimitBytes: Int?
        /// How long the core waits for a host reply before it gives up (`Config.hostTimeoutMs`).
        public var coreHostTimeout: Duration?
        /// How long a host request handler may run before the bridge answers `host_timeout`.
        public var hostRequestTimeout: Duration
        /// Enables the Debug* requests (tests). Honoured in DEBUG builds only: a Release bridge never
        /// sets it (`debugHooksAllowed`), so its core refuses every Debug* request.
        public var debugHooks: Bool
        /// Lets `sendSMTP` trust a test server's certificate (`Config.allowTestAnchors`). Honoured in
        /// DEBUG builds only: a Release bridge never sets it, so its core refuses test anchors.
        public var allowTestAnchors: Bool
        /// A writer's IDLE watch on each registered account's INBOX (`Config.syncIdle`; only accounts with real-time monitoring on): the Mac service sets it,
        /// the iPhone doesn't.
        public var syncIdle: Bool
        /// How long after its arrival an Inbox message still raises `NewMail` (`Config.newMailWindowSeconds`;
        /// nil is the core's 15 minutes).
        public var newMailWindow: Duration?
        /// Reset Mail Storage at open (`Config.resetStore`, a writer's): the core holds its store aside
        /// (never deleting it) and starts a new, empty one; `StoreReset` follows, and `carryOverHeld()`
        /// brings drafts and the outbox over. For a writer whose open failed with `openStoreUnusable`.
        public var resetStore: Bool
        /// Names this opener's crash and fault files (`Config.crashFileTag`), for a third party that opens an app's
        /// directory (the Mac's `plainpost` CLI, "cli"): it then never collects, truncates or rotates the app's
        /// (`CoreDiagnosticFiles`). 1–16 lowercase letters and digits; nil for the apps' own cores.
        public var crashFileTag: String?
        /// The largest reply the core answers a call or a submit with (`Config.maxReplyBytes`, clamped to
        /// 1…256 MiB; nil is the core's 256 MiB): a larger one fails as `replyTooLarge`. Tests set it low.
        public var maxReplyBytes: Int?
        /// The build's OAuth clients the core refreshes tokens with (`Config.oauthClients`, core-account-registry
        /// CR-5/CR-6): a writer loads its accounts at open, so they come with the open, not with each account.
        /// `PlainpostCore.oauthClients(from:)` is both apps' table.
        public var oauthClients: CoreAPIV1.OAuthClients?
        /// Who this opener's mutations are for when a request names no actor (`Config.channelActor`, TF-14 #24): the
        /// channel. The apps' cores are the person's (`appPerson`; the Mac service's core channel stamps each client's
        /// own actor on what it forwards, `PlainpostCoreRequestPolicy.forwardedEnvelope`), the Mac's plainpost CLI's
        /// the person at a terminal (`cliPerson`). nil: a mutation without an actor is refused (invalid_request).
        public var channelActor: CoreAPIV1.ActionActor?

        /// The person in the app (human on ui): the iPhone app's and the Mac service's channel.
        public static let appPerson = CoreAPIV1.ActionActor(origin: .human, surface: .ui)
        /// The person at a terminal (human on cli): the plainpost CLI's channel.
        public static let cliPerson = CoreAPIV1.ActionActor(origin: .human, surface: .cli)
        /// The app's Central, a canonical https origin (`Config.centralOrigin`, #87): a writer given one keeps the
        /// account bootstrap manifest current from `<origin>/.well-known/plainpost/account-bootstrap-keys`
        /// (`bootstrapManifestStatus()`). Only `CentralServerConfigurationResolver.coreOrigin()`'s value: another
        /// form fails the open. Nil holds the bundled manifest only (tests, fixtures, a build with no server).
        public var centralOrigin: String?
        /// The device jobs this core keeps alive (`Config.deviceJobs`): nil is the platform's row
        /// (`PlainpostDevicePlatform.current`: the Mac's Send Later and follow-ups, none on the iPhone). Every core an
        /// app opens passes the same value, so the Mac app's reader answers availability as the service's writer routes.
        /// Tests set it to compare platforms.
        public var deviceJobs: [CoreAPIV1.DeviceJobKind]?

        public init(
            dataDirectory: URL,
            role: CoreAPIV1.CoreRole,
            memoryLimitBytes: Int? = nil,
            coreHostTimeout: Duration? = nil,
            hostRequestTimeout: Duration = .seconds(5),
            debugHooks: Bool = false,
            allowTestAnchors: Bool = false,
            syncIdle: Bool = false,
            newMailWindow: Duration? = nil,
            resetStore: Bool = false,
            crashFileTag: String? = nil,
            maxReplyBytes: Int? = nil,
            oauthClients: CoreAPIV1.OAuthClients? = nil,
            channelActor: CoreAPIV1.ActionActor? = Configuration.appPerson,
            centralOrigin: String? = nil,
            deviceJobs: [CoreAPIV1.DeviceJobKind]? = nil
        ) {
            self.dataDirectory = dataDirectory
            self.role = role
            self.memoryLimitBytes = memoryLimitBytes
            self.coreHostTimeout = coreHostTimeout
            self.hostRequestTimeout = hostRequestTimeout
            self.debugHooks = debugHooks
            self.allowTestAnchors = allowTestAnchors
            self.syncIdle = syncIdle
            self.newMailWindow = newMailWindow
            self.resetStore = resetStore
            self.crashFileTag = crashFileTag
            self.maxReplyBytes = maxReplyBytes
            self.oauthClients = oauthClients
            self.channelActor = channelActor
            self.centralOrigin = centralOrigin
            self.deviceJobs = deviceJobs
        }
    }

    /// The build's OAuth clients as `Config.oauthClients`, one table for both apps: the Mac's Google Desktop client
    /// (with its secret) and Mac Microsoft client, read from `bundle` or, for the service, its containing app; the
    /// iPhone's public clients. Nil when the build has neither (a test build). Google's is for accounts registered
    /// before the cutover only: Gmail mail signs in with an app password (#50).
    public static func oauthClients(from bundle: Bundle) -> CoreAPIV1.OAuthClients? {
        #if os(macOS)
        let google = GoogleOAuthDesktopClient.resolve(from: bundle).map {
            CoreAPIV1.OAuthClient(clientID: $0.clientID, clientSecret: $0.clientSecret)
        }
        let microsoft = MicrosoftOAuthPublicClient.resolveMac(from: bundle).map { CoreAPIV1.OAuthClient(clientID: $0.clientID) }
        #else
        let google = GoogleOAuthPublicClient.resolve(from: bundle).map { CoreAPIV1.OAuthClient(clientID: $0.clientID) }
        let microsoft = MicrosoftOAuthPublicClient.resolve(from: bundle).map { CoreAPIV1.OAuthClient(clientID: $0.clientID) }
        #endif
        guard google != nil || microsoft != nil else { return nil }
        return CoreAPIV1.OAuthClients(google: google, microsoft: microsoft)
    }

    /// Answers one host request. It runs on the host executor, one request at a time.
    public typealias HostHandler = @Sendable (CoreAPIV1.HostRequest) async throws -> CoreAPIV1.HostResult

    public enum LifecycleState: Int32, Sendable {
        case foreground = 0, background = 1, suspending = 2, terminating = 3
    }

    public enum CoreError: Error, Equatable, Sendable, LocalizedError, MailStorageDamageCarrying {
        /// pp_core_open failed: -1 invalid config, -2 API version mismatch, -3 unusable data
        /// directory, -4 a writer's store can't be used (`openStoreUnusable`), -99 a panic (the core tore down
        /// what it had started).
        case openFailed(Int64)
        /// The core answered an error.
        case failed(code: CoreAPIV1.CoreErrorCode, message: String)
        /// The core's answer wasn't a core-api-v1 response.
        case undecodable(String)
        case closed

        public var errorDescription: String? {
            switch self {
            case .openFailed(let code): "The Plainpost core didn't open (pp_core_open \(code))."
            case .failed(let code, let message): "The Plainpost core answered \(code.rawValue): \(message)"
            case .undecodable(let detail): "The Plainpost core's answer couldn't be read: \(detail)"
            case .closed: "The Plainpost core is closed."
            }
        }

        /// The core answered `store_corrupt` (STO-5).
        public var isMailStorageDamage: Bool {
            if case .failed(.storeCorrupt, _) = self { return true }
            return false
        }
    }

    /// pp_core_open's code for a writer whose store can't be used: another writer holds it, it is
    /// busy, or it couldn't be moved aside or created. Reopening with `Configuration.resetStore`
    /// is the "Reset Mail Storage" way out.
    public static let openStoreUnusable: Int64 = -4

    /// The core-api-v1 version this bridge speaks.
    public static let apiVersion = CoreAPIV1.configApiVersionMaximum

    public nonisolated let events: AsyncStream<CoreEvent>
    public nonisolated let configuration: Configuration
    /// The Go traceback of the core's last fatal error, found at open (Spec A9), if any.
    public nonisolated let previousCrashReport: String?
    public nonisolated let diagnostics: CoreDiagnostics

    nonisolated let handle: CoreHandle
    private nonisolated let session: CoreSession
    private var nextCallID: UInt64 = 0

    public init(configuration: Configuration, hostHandler: HostHandler? = nil) throws {
        self.configuration = configuration
        let directory = configuration.dataDirectory
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        let diagnostics = CoreDiagnostics(
            dataDirectory: directory, role: configuration.role, crashFileTag: configuration.crashFileTag)
        self.diagnostics = diagnostics
        previousCrashReport = diagnostics.collectPreviousCrash()

        let (rawEvents, rawEventSink) = AsyncStream<Data>.makeStream(bufferingPolicy: .unbounded)
        let (hostCalls, hostCallSink) = AsyncStream<HostCall>.makeStream(bufferingPolicy: .unbounded)
        let eventBuffer = CoreEventBuffer(onDrop: { diagnostics.noteDroppedEvent() })
        self.events = eventBuffer.stream()
        let context = CallbackContext(events: rawEventSink, hostCalls: hostCallSink)

        let config = CoreAPIV1.Config(
            apiVersion: Self.apiVersion,
            role: configuration.role,
            dataDir: directory.path,
            platform: Self.platform,
            // What the core tells a Sync Node of this app in the version handshake.
            appVersion: Self.appVersion,
            memoryLimitBytes: configuration.memoryLimitBytes.map { max(CoreAPIV1.configMemoryLimitBytesMinimum, $0) },
            hostTimeoutMs: configuration.coreHostTimeout.map(Self.hostTimeoutMilliseconds),
            debugHooks: Self.debugHooksAllowed(configuration) ? true : nil,
            allowTestAnchors: Self.testAnchorsAllowed(configuration) ? true : nil,
            syncIdle: configuration.syncIdle ? true : nil,
            newMailWindowSeconds: configuration.newMailWindow.map {
                min(CoreAPIV1.configNewMailWindowSecondsMaximum, max(CoreAPIV1.configNewMailWindowSecondsMinimum, Int($0.components.seconds)))
            },
            resetStore: configuration.resetStore && configuration.role == .writer ? true : nil,
            crashFileTag: configuration.crashFileTag,
            maxReplyBytes: configuration.maxReplyBytes.map {
                min(CoreAPIV1.configMaxReplyBytesMaximum, max(CoreAPIV1.configMaxReplyBytesMinimum, $0))
            },
            oauthClients: configuration.oauthClients,
            channelActor: configuration.channelActor,
            deviceJobs: Self.deviceJobs(configuration),
            centralOrigin: configuration.centralOrigin
        )
        let configBytes = try JSONEncoder().encode(config)
        let unmanaged = Unmanaged.passRetained(context)
        let opened = configBytes.withPPBytes { bytes in
            pp_core_open(bytes, coreEventCallback, coreHostCallback, unmanaged.toOpaque())
        }
        guard opened > 0 else {
            // After -1…-4 nothing in the core can reach the context. After a panic (-99) the core tore down what it
            // had started, but a teardown step that failed may leave a goroutine that calls back: the context (two
            // stream continuations) is kept alive for the process rather than freed under it (FFI-4).
            if Self.openFailureReleasesContext(opened) { unmanaged.release() }
            rawEventSink.finish()
            hostCallSink.finish()
            eventBuffer.finish()
            throw CoreError.openFailed(opened)
        }
        let isWriter = configuration.role == .writer
        let handle = CoreHandle(raw: opened, context: unmanaged) {
            rawEventSink.finish()
            hostCallSink.finish()
            // The writer core's work ends with it (P6-a: the Node lane's custody leases are released).
            if isWriter { CoreHostRequests.writerCoreStopped() }
        }
        self.handle = handle
        let session = CoreSession()
        self.session = session

        // Decodes and routes events off the callback thread: a CallResult resumes its submit, a
        // CoreFault goes to the log and diagnostics; every event is then published.
        Task.detached(priority: .utility) {
            await Self.route(rawEvents, session: session, diagnostics: diagnostics, into: eventBuffer)
        }

        // The host executor: one request at a time, each bounded by hostRequestTimeout. A handler
        // past its timeout is answered for at once and cancelled; the next request waits for it. In DEBUG,
        // a family that answers concurrently (the fixture Node's wire) is answered beside it.
        let timeout = configuration.hostRequestTimeout
        Task.detached(priority: .utility) {
            for await call in hostCalls {
                #if DEBUG
                if Self.answersConcurrently(call.request) {
                    Task.detached(priority: .utility) {
                        let (response, _) = await Self.answer(call.request, handler: hostHandler, timeout: timeout)
                        handle.hostReply(token: call.token, response: Self.encoded(response))
                    }
                    continue
                }
                #endif
                let (response, handler) = await Self.answer(call.request, handler: hostHandler, timeout: timeout)
                handle.hostReply(token: call.token, response: Self.encoded(response))
                await handler?.value
            }
        }
    }

    deinit {
        handle.close()
    }

    /// The router (FFI-2): every raw event the core emitted, decoded once. A CallResult resumes its submit; a
    /// CoreFault is logged and kept; a LogEvent goes to the unified log; every decoded event then waits in
    /// `buffer` for `events`' consumer (a raw submit's CallResult, answered with its bytes, isn't published).
    static func route(
        _ rawEvents: AsyncStream<Data>, session: CoreSession, diagnostics: CoreDiagnostics, into buffer: CoreEventBuffer
    ) async {
        for await data in rawEvents {
            // A raw submit's CallResult (`submitRawEvent`) goes to its submitter as the bytes, undecoded and
            // not republished: its caller decodes it (search's page; P5-S2c).
            if let callID = Self.leadingCallResultID(in: data), session.resolveRaw(callID: callID, with: data) {
                // STO-5: a damaged store, whatever the request; its caller decodes the rest.
                MailStorageDamageMonitor.shared.inspect(data)
                continue
            }
            let envelope: CoreEvent
            do {
                envelope = try JSONDecoder().decode(CoreEvent.self, from: data)
            } catch {
                // Never the bytes: a CallResult can carry OAuth tokens, a send's reply, an address.
                CoreDiagnostics.logger.error("Dropped a core event this bridge can't read: \(Self.undecodableEventSummary(data), privacy: .public)")
                // A CallResult this bridge can't read still ends its submit, with the error.
                if let callID = Self.callResultID(in: data) {
                    session.resolve(callID: callID, failing: CoreError.undecodable(String(describing: error)))
                }
                continue
            }
            switch envelope.event {
            case .callResult(let result):
                // STO-5: a damaged store, whatever the request (the damaged-storage prompt follows it).
                if result.response.error?.code == .storeCorrupt { MailStorageDamageMonitor.shared.report() }
                session.resolve(callID: UInt64(result.callID), with: result.response, event: data)
            case .coreFault(let fault):
                diagnostics.record(fault)
            case .log(let log):
                CoreDiagnostics.log(log)
            case .accountState:
                // Published below; the account's owner reacts (sign in again, vault locked).
                break
            case .syncState, .mailboxChanged, .newMail, .storeReset:
                // Published below; the sync's consumers (P4-e1, P4-f) react.
                break
            case .calendarChanged:
                // Published below; the calendar's consumers (P7-b1's CoreCalendarService) react.
                break
            case .accountsChanged:
                // Published below; the registry's readers (CR-6) and the Node client's facade (P6-h0) re-read the
                // accounts and end direct work.
                break
            case .jobLate, .jobFailed, .jobDue, .jobDone:
                // Published below; the local job runner's (P6-j) consumers (P6-j2's Undo Send, P6-d1s's local
                // reminders, CR-6's approval decisions) react.
                break
            case .nodeClientState, .nodeMirrorCommitted:
                // Published below; the Node client's facade (P6-h0, CoreNodeClientFacade.observe) reads them.
                break
            case .nodeTrustSignal:
                // Published below; the host's trust monitor (the Mac service's ServiceNodeClient) reads it.
                break
            case .mailIntentEnded:
                // Published below; the undo ledger (client-runtime A5) shows a change's notice once a pass ended it.
                break
            case .sendAndDoneEnded, .remindersChanged:
                // Published below; the views hear them as `CoreChangeSignal`s (Send & Done's window, the Reminders
                // refresher; parity-core design).
                break
            }
            buffer.append(envelope)
        }
        session.failAll()
        buffer.finish()
    }

    /// Whether the callback context may be freed after pp_core_open failed with `code`: not after a panic.
    static func openFailureReleasesContext(_ code: Int64) -> Bool {
        (-4 ... -1).contains(code)
    }

    /// A bounded read, answered synchronously.
    public nonisolated func call(_ request: CoreAPIV1.Request, traceID: String? = nil) throws -> CoreAPIV1.Result {
        let envelope = try JSONEncoder().encode(CoreAPIV1.RequestEnvelope.attributed(request, traceID: traceID))
        return try Self.result(of: callRaw(envelope))
    }

    /// The raw ABI round trip: request bytes in, response bytes out (contract vectors). An answer that the store is
    /// damaged (`store_corrupt`, STO-5) is reported to `MailStorageDamageMonitor.shared` on its way out.
    public nonisolated func callRaw(_ request: Data) throws -> Data {
        guard let raw = handle.call(request) else { throw CoreError.closed }
        MailStorageDamageMonitor.shared.inspect(raw)
        return raw
    }

    /// Runs a request in the core and returns its result, from the `CallResult` event.
    public func submit(_ request: CoreAPIV1.Request, traceID: String? = nil) async throws -> CoreAPIV1.Result {
        let envelope = try JSONEncoder().encode(CoreAPIV1.RequestEnvelope.attributed(request, traceID: traceID))
        let response = try await submitRaw(envelope)
        return try Self.result(of: response)
    }

    /// Submits raw request bytes and returns the CallResult's responseEnvelope (contract vectors).
    /// Cancelling the calling task ends the wait with `CancellationError` at once and asks the core
    /// to stop the request (`CancelSubmit`: a network request ends early, with a `cancelled`
    /// failure); its late CallResult is dropped.
    public func submitRaw(_ request: Data) async throws -> CoreAPIV1.ResponseEnvelope {
        try await submit(request) { .typed($0) }
    }

    /// `submitRaw` answered by the CallResult event's JSON as the core sent it (`{"seq":…,"event":{"kind":
    /// "CallResult","callID":…,"response":{…}}}`), undecoded, for a caller with its own decoder of the response
    /// (search's page, P5-S2c); cancellation is the same. The event isn't republished on `events`.
    public func submitRawEvent(_ request: Data) async throws -> Data {
        try await submit(request) { .raw($0) }
    }

    private func submit<Answer: Sendable>(
        _ request: Data, pending: @escaping (CheckedContinuation<Answer, any Error>) -> CoreSession.Pending
    ) async throws -> Answer {
        nextCallID += 1
        let callID = nextCallID
        let handle = handle
        let session = session
        let cancellation = SubmitCancellation()
        return try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { continuation in
                guard session.register(callID: callID, pending: pending(continuation)) else { return }
                if !handle.submit(callID: callID, request: request) {
                    session.resolve(callID: callID, failing: CoreError.closed)
                    return
                }
                // The core registered the request before pp_core_submit returned, so a cancel
                // that came in meanwhile reaches it now.
                if !cancellation.markSubmitted() { handle.cancelSubmit(callID: callID) }
            }
        } onCancel: {
            session.cancel(callID: callID)
            if cancellation.requestCancel() { handle.cancelSubmit(callID: callID) }
        }
    }

    /// Tells the core the app's state. It returns at once (the core's GC on background runs on a
    /// Go goroutine, and `.suspending`/`.terminating` only ask the sync passes, IDLE and the mail
    /// job runner to stop), so it's safe from the main thread. A host that must know they have
    /// stopped before the process suspends (the iPhone's background-task expiry handler) awaits
    /// `checkpoint(wait:)` instead of blocking here. The user's sends and actions go on either way.
    public nonisolated func lifecycle(_ state: LifecycleState) {
        handle.lifecycle(state.rawValue)
    }

    /// Closes the core: pending submits fail, the event stream finishes. Idempotent.
    public nonisolated func close() {
        handle.close()
    }

    static func result(of raw: Data) throws -> CoreAPIV1.Result {
        let response: CoreAPIV1.ResponseEnvelope
        do {
            response = try JSONDecoder().decode(CoreAPIV1.ResponseEnvelope.self, from: raw)
        } catch {
            throw CoreError.undecodable(String(describing: error))
        }
        return try result(of: response)
    }

    static func result(of response: CoreAPIV1.ResponseEnvelope) throws -> CoreAPIV1.Result {
        if response.ok, let result = response.result { return result }
        if let error = response.error {
            // A revision conflict (#37) carries the revision found: the composer offers keep mine / keep both.
            if error.code == .draftConflict, let conflict = error.draftConflict {
                throw Self.revisionConflict(conflict)
            }
            throw CoreError.failed(code: error.code, message: error.message)
        }
        throw CoreError.undecodable("a response with neither a result nor an error")
    }

    /// A core-api revision conflict as the composer's error.
    public nonisolated static func revisionConflict(_ conflict: CoreAPIV1.DraftRevisionConflict) -> DraftRevisionConflict {
        // The two enums share their raw values (local, server, node).
        let location = DraftRevisionConflict.Location(rawValue: conflict.location.rawValue) ?? .server
        return DraftRevisionConflict(location: location, current: Int64(conflict.current))
    }

    /// A host response's bytes for `hostReply`.
    private static func encoded(_ response: CoreAPIV1.HostResponse) -> Data {
        (try? JSONEncoder().encode(response)) ?? Data(#"{"ok":false,"error":{"code":"internal","message":"encoding the host response failed"}}"#.utf8)
    }

    #if DEBUG
    /// Whether `raw` is a request of a DEBUG family that answers beside the executor's queue. No decode until a
    /// family opted in.
    static func answersConcurrently(_ raw: Data) -> Bool {
        guard CoreHostRequests.hasConcurrentFamilies,
              let request = try? JSONDecoder().decode(CoreAPIV1.HostRequest.self, from: raw) else { return false }
        return CoreHostRequests.answersConcurrently(request)
    }
    #endif

    /// The host's answer, and the handler's task, which the host executor waits for before the
    /// next request (it may still be running after a timeout).
    private static func answer(
        _ raw: Data, handler: HostHandler?, timeout: Duration
    ) async -> (CoreAPIV1.HostResponse, Task<Void, Never>?) {
        guard let handler else {
            return (.init(ok: false, error: .init(code: .hostFailed, message: "this host answers no host requests")), nil)
        }
        let request: CoreAPIV1.HostRequest
        do {
            request = try JSONDecoder().decode(CoreAPIV1.HostRequest.self, from: raw)
        } catch {
            return (.init(ok: false, error: .init(code: .hostFailed, message: "unreadable host request: \(error)")), nil)
        }
        let (outcome, task) = await HostDeadline.run(timeout: timeout) { try await handler(request) }
        switch outcome {
        case .success(let result): return (.init(ok: true, result: result), task)
        case .timedOut:
            return (.init(ok: false, error: .init(code: .hostTimeout, message: "the host request took over \(timeout)")), task)
        case .failure(let error):
            return (.init(ok: false, error: .init(code: .hostFailed, message: String(describing: error))), task)
        }
    }

    /// `Config.hostTimeoutMs` within the schema's bounds (1 ms … 10 minutes).
    static func hostTimeoutMilliseconds(_ timeout: Duration) -> Int {
        let milliseconds = (timeout / .milliseconds(1)).rounded()
        guard milliseconds.isFinite else { return CoreAPIV1.configHostTimeoutMsMaximum }
        return Int(min(max(milliseconds, Double(CoreAPIV1.configHostTimeoutMsMinimum)), Double(CoreAPIV1.configHostTimeoutMsMaximum)))
    }

    /// The callID of an event that names itself a CallResult, read without the generated decoder.
    /// What the log may say about an event the bridge couldn't decode: its kind (one of core-api-v1's event kinds,
    /// else "unknown") and its length. Never any of its bytes.
    static func undecodableEventSummary(_ data: Data) -> String {
        let kinds: Set<String> = ["CallResult", "CoreFault", "LogEvent", "AccountState"]
        var kind = "unknown"
        if let object = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
           let event = object["event"] as? [String: Any], let value = event["kind"] as? String, kinds.contains(value) {
            kind = value
        }
        return "\(kind), \(data.count) bytes"
    }

    /// The call id of a CallResult event as the core writes it (`{"seq":<n>,"event":{"kind":"CallResult",
    /// "callID":<n>,`), read off its first bytes; nil for any other event or shape (that one is decoded whole).
    static func leadingCallResultID(in data: Data) -> UInt64? {
        data.withUnsafeBytes { (bytes: UnsafeRawBufferPointer) -> UInt64? in
            var index = 0
            func expect(_ literal: StaticString) -> Bool {
                let count = literal.utf8CodeUnitCount
                guard bytes.count - index >= count,
                      memcmp(bytes.baseAddress! + index, literal.utf8Start, count) == 0 else { return false }
                index += count
                return true
            }
            func number() -> UInt64? {
                var value: UInt64 = 0
                let start = index
                while index < bytes.count, bytes[index] >= 0x30, bytes[index] <= 0x39, index - start < 19 {
                    value = value * 10 + UInt64(bytes[index] - 0x30)
                    index += 1
                }
                return index > start ? value : nil
            }
            guard expect(#"{"seq":"#), number() != nil, expect(#","event":{"kind":"CallResult","callID":"#),
                  let callID = number(), expect(",") else { return nil }
            return callID
        }
    }

    static func callResultID(in data: Data) -> UInt64? {
        guard let object = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
              let event = object["event"] as? [String: Any], event["kind"] as? String == "CallResult",
              let callID = event["callID"] as? NSNumber, callID.int64Value >= 0 else { return nil }
        return callID.uint64Value
    }

    private static var platform: CoreAPIV1.CorePlatform {
        #if os(iOS)
        .ios
        #else
        .macos
        #endif
    }

    /// `Config.deviceJobs`: the configuration's, else the platform's row; nil (omitted) when there are none.
    static func deviceJobs(_ configuration: Configuration) -> [CoreAPIV1.DeviceJobKind]? {
        let kinds = configuration.deviceJobs ?? PlainpostDevicePlatform.current.deviceJobs
        return kinds.isEmpty ? nil : kinds
    }

    /// The app's release for the core's version handshake with a Sync Node (`Config.appVersion`): the
    /// bundle's short version when it fits the schema's pattern, else nil (the core then says "0").
    private static var appVersion: String? {
        guard let version = Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String,
              (1...32).contains(version.unicodeScalars.count),
              version.unicodeScalars.allSatisfy({ CharacterSet.alphanumerics.contains($0) && $0.isASCII || ".+_-".unicodeScalars.contains($0) }) else { return nil }
        return version
    }
}

// MARK: - The handle and the C callbacks

struct HostCall: Sendable {
    let request: Data
    let token: UInt64
}

/// What the C callbacks reach through their `ctx` pointer: the two raw streams.
final class CallbackContext: Sendable {
    let events: AsyncStream<Data>.Continuation
    let hostCalls: AsyncStream<HostCall>.Continuation

    init(events: AsyncStream<Data>.Continuation, hostCalls: AsyncStream<HostCall>.Continuation) {
        self.events = events
        self.hostCalls = hostCalls
    }
}

/// Called on a Go-owned thread: copy the bytes, yield them, return.
private let coreEventCallback: pp_event_fn = { context, event in
    guard let context, let pointer = event.ptr, event.len > 0 else { return }
    CallbackStats.note()
    let bytes = Data(bytes: pointer, count: Int(event.len))
    Unmanaged<CallbackContext>.fromOpaque(context).takeUnretainedValue().events.yield(bytes)
}

private let coreHostCallback: pp_host_fn = { context, request, token in
    guard let context else { return }
    CallbackStats.note()
    let bytes = request.ptr.map { Data(bytes: $0, count: Int(request.len)) } ?? Data()
    Unmanaged<CallbackContext>.fromOpaque(context).takeUnretainedValue().hostCalls.yield(HostCall(request: bytes, token: token))
}

/// Owns one `pp_core_*` handle. Every ABI call enters and leaves a guard, and `close` waits
/// for the ones in flight before `pp_core_close`, so the callback context outlives every call
/// that could reach it. After `pp_core_close` returns the core makes no more callbacks.
final class CoreHandle: @unchecked Sendable {
    let raw: Int64
    private let context: Unmanaged<CallbackContext>
    private let finish: @Sendable () -> Void
    private let state = NSCondition()
    private var closed = false
    private var active = 0

    init(raw: Int64, context: Unmanaged<CallbackContext>, finish: @escaping @Sendable () -> Void) {
        self.raw = raw
        self.context = context
        self.finish = finish
    }

    private func enter() -> Bool {
        state.lock()
        defer { state.unlock() }
        guard !closed else { return false }
        active += 1
        return true
    }

    private func leave() {
        state.lock()
        active -= 1
        if active == 0 { state.broadcast() }
        state.unlock()
    }

    /// pp_core_call's reply, handed over without a copy: the `Data` owns the core's buffer and frees it
    /// (pp_core_free) when it goes, so a reply up to the core's bound (256 MiB) is held once, not twice
    /// (issue #7: a 501 MB reply once took the iPhone's process down).
    func call(_ request: Data) -> Data? {
        guard enter() else { return nil }
        defer { leave() }
        let result = request.withPPBytes { pp_core_call(raw, $0) }
        guard let pointer = result.ptr, result.len > 0 else {
            pp_core_free(result)
            return Data()
        }
        return Data(bytesNoCopy: pointer, count: Int(result.len), deallocator: .custom { bytes, count in
            pp_core_free(pp_bytes(ptr: bytes.assumingMemoryBound(to: UInt8.self), len: Int64(count)))
        })
    }

    func submit(callID: UInt64, request: Data) -> Bool {
        guard enter() else { return false }
        defer { leave() }
        request.withPPBytes { pp_core_submit(raw, callID, $0) }
        return true
    }

    func hostReply(token: UInt64, response: Data) {
        guard enter() else { return }
        defer { leave() }
        response.withPPBytes { pp_core_host_reply(raw, token, $0) }
    }

    /// Asks the core to stop submit callID (`CancelSubmit`, a bounded call). Best effort: a
    /// finished or unknown callID is a no-op in the core.
    func cancelSubmit(callID: UInt64) {
        let request = CoreAPIV1.RequestEnvelope(request: .cancelSubmit(.init(callID: Int(clamping: callID))))
        guard let bytes = try? JSONEncoder().encode(request) else { return }
        _ = call(bytes)
    }

    func lifecycle(_ state: Int32) {
        guard enter() else { return }
        defer { leave() }
        pp_core_lifecycle(raw, state)
    }

    func close() {
        state.lock()
        if closed {
            state.unlock()
            return
        }
        closed = true
        while active > 0 { state.wait() }
        state.unlock()
        pp_core_close(raw)
        finish()
        context.release()
    }

    deinit { close() }
}

/// Orders a submit's cancellation against its `pp_core_submit`: whichever comes second sends the
/// core its `CancelSubmit`, so a cancel is never sent before the core knows the callID, nor lost.
final class SubmitCancellation: Sendable {
    private let state = Atomic<Int>(0) // 0 pending, 1 submitted, 2 cancel requested before submit

    /// After pp_core_submit returned; false when a cancel came first (the caller sends it now).
    func markSubmitted() -> Bool {
        state.compareExchange(expected: 0, desired: 1, ordering: .acquiringAndReleasing).exchanged
    }

    /// On cancellation; true when the submit already went out (the caller sends the cancel).
    func requestCancel() -> Bool {
        !state.compareExchange(expected: 0, desired: 2, ordering: .acquiringAndReleasing).exchanged
    }
}

/// The submits waiting for their CallResult.
final class CoreSession: Sendable {
    /// A submit waiting for its CallResult: the decoded response (`submitRaw`), or the event's bytes
    /// (`submitRawEvent`).
    enum Pending: Sendable {
        case typed(CheckedContinuation<CoreAPIV1.ResponseEnvelope, any Error>)
        case raw(CheckedContinuation<Data, any Error>)

        func resume(throwing error: any Error) {
            switch self {
            case .typed(let continuation): continuation.resume(throwing: error)
            case .raw(let continuation): continuation.resume(throwing: error)
            }
        }
    }

    private let pending = Mutex<[UInt64: Pending]>([:])
    private let finished = Mutex(false)

    private let cancelled = Mutex<Set<UInt64>>([])

    /// Registers a submit's continuation; false (and it's resumed with the error) when the core
    /// closed or the submit was cancelled before it registered.
    @discardableResult
    func register(callID: UInt64, pending submit: Pending) -> Bool {
        let refusal: (any Error)? = finished.withLock { done in
            if done { return PlainpostCore.CoreError.closed }
            if cancelled.withLock({ $0.remove(callID) }) != nil { return CancellationError() }
            pending.withLock { $0[callID] = submit }
            return nil
        }
        if let refusal {
            submit.resume(throwing: refusal)
            return false
        }
        return true
    }

    /// A cancelled submit: its continuation ends with CancellationError now, or at register.
    func cancel(callID: UInt64) {
        let waiting = finished.withLock { _ in
            let waiting = pending.withLock { $0.removeValue(forKey: callID) }
            if waiting == nil { cancelled.withLock { _ = $0.insert(callID) } }
            return waiting
        }
        waiting?.resume(throwing: CancellationError())
    }

    /// Resumes a raw submit with its CallResult event's bytes; false when `callID` isn't one waiting raw.
    func resolveRaw(callID: UInt64, with event: Data) -> Bool {
        let waiting: CheckedContinuation<Data, any Error>? = pending.withLock { pending in
            guard case .raw(let continuation) = pending[callID] else { return nil }
            pending[callID] = nil
            return continuation
        }
        waiting?.resume(returning: event)
        return waiting != nil
    }

    /// A decoded CallResult: a typed submit gets the response, a raw one the event's bytes.
    func resolve(callID: UInt64, with response: CoreAPIV1.ResponseEnvelope, event: Data) {
        switch pending.withLock({ $0.removeValue(forKey: callID) }) {
        case .typed(let continuation): continuation.resume(returning: response)
        case .raw(let continuation): continuation.resume(returning: event)
        case nil: break
        }
    }

    func resolve(callID: UInt64, failing error: any Error) {
        pending.withLock { $0.removeValue(forKey: callID) }?.resume(throwing: error)
    }

    func failAll() {
        finished.withLock { $0 = true }
        let waiting = pending.withLock { pending in
            defer { pending = [:] }
            return Array(pending.values)
        }
        for submit in waiting { submit.resume(throwing: PlainpostCore.CoreError.closed) }
    }
}

/// Runs a host handler with a deadline without waiting for a handler that ignores
/// cancellation: the first of the two to finish answers, and a late result is dropped. The
/// handler's task comes back too: after a timeout it has been cancelled (cooperatively) and may
/// still be running, and the host executor waits for it before the next request, so handlers
/// never overlap.
enum HostDeadline {
    enum Outcome<T: Sendable>: Sendable {
        case success(T)
        case failure(any Error)
        case timedOut
    }

    static func run<T: Sendable>(
        timeout: Duration, _ work: @escaping @Sendable () async throws -> T
    ) async -> (Outcome<T>, Task<Void, Never>) {
        // Both tasks exist before either can finish, so the timeout always reaches the worker.
        let (outcomes, sink) = AsyncStream<Outcome<T>>.makeStream(bufferingPolicy: .bufferingOldest(1))
        let worker = Task.detached {
            do { sink.yield(.success(try await work())) } catch { sink.yield(.failure(error)) }
        }
        let timer = Task.detached {
            try? await Task.sleep(for: timeout)
            if !Task.isCancelled { sink.yield(.timedOut) }
        }
        var iterator = outcomes.makeAsyncIterator()
        let first = await iterator.next() ?? .timedOut
        sink.finish()
        timer.cancel()
        if case .timedOut = first { worker.cancel() }
        return (first, worker)
    }
}

extension Data {
    /// The bytes as a `pp_bytes` the core copies during the call.
    func withPPBytes<R>(_ body: (pp_bytes) -> R) -> R {
        withUnsafeBytes { raw in
            let base = UnsafeMutablePointer(mutating: raw.bindMemory(to: UInt8.self).baseAddress)
            return body(pp_bytes(ptr: base, len: Int64(raw.count)))
        }
    }
}

extension PlainpostCore {
    /// pp_core_open with raw config bytes, closed again at once: the open vectors' probe.
    static func probeOpen(config: Data) -> Int64 {
        let handle = config.withPPBytes { pp_core_open($0, nil, nil, nil) }
        if handle > 0 { pp_core_close(handle) }
        return handle
    }
}

/// How the C callbacks were called (tests check they run off the main thread).
enum CallbackStats {
    static let calls = Atomic<Int>(0)
    static let onMainThread = Atomic<Int>(0)

    static func note() {
        calls.add(1, ordering: .relaxed)
        if Thread.isMainThread { onMainThread.add(1, ordering: .relaxed) }
    }
}

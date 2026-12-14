import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostNodeTransport
import PlainpostProtocolTypes

/// The shared Sync Node mail port both shells hand the runtime (phase 6 plan, decision 18; P6-h0). Today it is the
/// device's `DeviceNodeMailBridging`; with the factory flag on it is `CoreNodeClientBridge` over the core's Node
/// client, so the UI's Node calls (start, stop, wake, Sync now, a change, a draft, a send, the account rows) run the
/// same code on the iPhone and the Mac.
public typealias NodeClientBridging = DeviceNodeMailBridging

/// What a shell hands the shared code for the core's Node client: the facade (`CoreNodeClientFacade`,
/// PlainpostCoreNodeStore, in process or over XPC), the app's Node sender (`CoreNodeClient.app.sender`) and a search's
/// Node page (`CoreNodeClient.app.search`, P6-n2; nil: no Node phase).
public struct NodeClientHandle: Sendable {
    public let facade: any NodeClientFacade
    public let appSender: any NodeSessionRequestSending
    public let nodeSearch: CoreNodeSearchPage?
    /// One user-record sync pass with the client's Node (`UserRecordSync` as its Node account, P6-u4); `force` runs it
    /// now. Nil: the runtime runs none of its own (the client's tick still does).
    public let userRecordSync: (@Sendable (_ force: Bool) async throws -> Void)?
    /// The app's sender to one Node (#76: the membership whose Node it is), for traffic about an account that Node
    /// serves (scheduling, held drafts); nil, or nil for a Node no live membership names: `appSender`.
    public let appSenderForNode: (@Sendable (_ nodeID: String) -> (any NodeSessionRequestSending)?)?
    /// The Sync Node page's reads of one membership's Node (#76; `NodeOverview` on the writer core, routed by the core
    /// to that Node's own client): the iPhone in process, the Mac over the core channel. Nil: the page reads the
    /// active membership's Node only.
    public let nodeOverview: (@Sendable (_ nodeID: String) async throws -> CoreAPIV1.NodeOverviewResult)?

    public init(
        facade: any NodeClientFacade, appSender: any NodeSessionRequestSending, nodeSearch: CoreNodeSearchPage? = nil,
        userRecordSync: (@Sendable (_ force: Bool) async throws -> Void)? = nil,
        appSenderForNode: (@Sendable (_ nodeID: String) -> (any NodeSessionRequestSending)?)? = nil,
        nodeOverview: (@Sendable (_ nodeID: String) async throws -> CoreAPIV1.NodeOverviewResult)? = nil
    ) {
        self.facade = facade
        self.appSender = appSender
        self.nodeSearch = nodeSearch
        self.userRecordSync = userRecordSync
        self.appSenderForNode = appSenderForNode
        self.nodeOverview = nodeOverview
    }
}

/// Picks the old Swift bridges or the core's Node client (P6-h0). On for the iPhone (P6-h1); off on the Mac until
/// P6-h2 turns it on and deletes the old side: `PLAINPOST_CORE_NODE_CLIENT=1` in the environment, or the
/// `PlainpostCoreNodeClient` user default, turns it on for a run (DEBUG checks only).
public enum NodeClientBridgeFactory {
    public static let environmentKey = "PLAINPOST_CORE_NODE_CLIENT"
    public static let defaultsKey = "PlainpostCoreNodeClient"

    /// Whether the shells use the core's Node client. Always on the iPhone (P6-h1: its Swift Node path is gone).
    public static var usesCoreNodeClient: Bool {
        if let override = Override.value { return override }
        #if os(iOS)
        return true
        #elseif DEBUG
        if ProcessInfo.processInfo.environment[environmentKey] == "1" { return true }
        return UserDefaults.standard.bool(forKey: defaultsKey)
        #else
        return false
        #endif
    }

    /// The device's Node mail: the core's client when the flag is on and the shell has one, else the old bridge.
    public static func bridge(
        core: NodeClientHandle?, store: SQLiteMailStore, legacy: () -> any DeviceNodeMailBridging
    ) -> any DeviceNodeMailBridging {
        if usesCoreNodeClient, let core { return CoreNodeClientBridge(facade: core.facade, store: store) }
        return legacy()
    }

    /// The Mac app's view of its service's mirror: the service's account command (`PlainpostServiceNodeMirror`), which
    /// the service answers from its in-process client (P6-h2): the passes, and each account's reachability from the
    /// client's `NodeClientState` events and its unlisted state from the switcher. The facade over XPC has no events, so
    /// it would read every account as reachable; the handle is kept for the calls it can make (wake, passes).
    public static func serviceMirror(
        core: NodeClientHandle?, store: SQLiteMailStore, legacy: () -> any DeviceNodeMirrorObserving
    ) -> any DeviceNodeMirrorObserving {
        legacy()
    }

    /// The app's Node sender: the core's (`NodeProxyRequest`, caller `app`) when the flag is on, else `legacy`.
    public static func appSender(
        core: NodeClientHandle?, legacy: () -> any NodeSessionRequestSending
    ) -> any NodeSessionRequestSending {
        if usesCoreNodeClient, let core { return core.appSender }
        return legacy()
    }

    /// The app's sender to one Node (#76), when the core's client runs and a live membership names that Node.
    public static func appSenderForNode(core: NodeClientHandle?) -> (@Sendable (_ nodeID: String) -> (any NodeSessionRequestSending)?)? {
        guard let core, let route = core.appSenderForNode else { return nil }
        return route
    }

    /// The Mac app's handle on its service's Node client over XPC (`ServiceCoreNodeTransport`): the Mac shell
    /// installs it (P6-h2); nil keeps the old XPC routes whatever the flag says.
    public static var serviceNodeClient: NodeClientHandle? {
        get { ServiceHandle.lock.withLock { ServiceHandle.value } }
        set { ServiceHandle.lock.withLock { ServiceHandle.value = newValue } }
    }

    private enum ServiceHandle {
        static let lock = NSLock()
        nonisolated(unsafe) static var value: NodeClientHandle?
    }

    /// Tests set the flag for their own duration.
    enum Override {
        nonisolated(unsafe) static var value: Bool?
    }
}

/// `DeviceNodeMailBridging` over the core's Node client (P6-h0): the old bridge's calls as core requests. The mirror,
/// the router, the supervisor and the switcher run in the core; this adapts their answers to the shared code.
public actor CoreNodeClientBridge: DeviceNodeMailBridging {
    private let facade: any NodeClientFacade
    private let store: SQLiteMailStore
    /// A notification tap asked for a pass before the client started: it is the first one after the start.
    private var urgentMirrorPending = false

    public init(facade: any NodeClientFacade, store: SQLiteMailStore) {
        self.facade = facade
        self.store = store
    }

    public func start() async {
        do {
            try await facade.startClient()
        } catch {
            return
        }
        if urgentMirrorPending {
            urgentMirrorPending = false
            _ = try? await facade.wakeMirror(urgent: true)
        }
    }

    public func stop() async {
        try? await facade.stopClient()
    }

    /// Mirrors now; the client's supervisor sends the changes waiting for the Node on its own cycle.
    public func wake() async {
        _ = try? await facade.wakeMirror(urgent: false)
    }

    /// A notification tap waits on this pass: it goes ahead of the other lane requests, and one asked for before
    /// the client starts is its first.
    public func wakeMirror() async {
        let running = (try? await facade.wakeMirror(urgent: true)) ?? false
        if !running { urgentMirrorPending = true }
    }

    public var mirrorPasses: DeviceNodeMirrorPasses {
        get async { (try? await facade.mirrorPasses()) ?? DeviceNodeMirrorPasses(inFlight: false, finished: 0) }
    }

    /// Unknown (nil) when the client couldn't be asked or isn't running (stopped in the background, not started
    /// yet): never zero passes. The core's mirror keeps its count across a stop and a start, so a stopped client read
    /// as zero would make the next live reading look like passes that ended since.
    public var observedMirrorPasses: DeviceNodeMirrorPasses? {
        get async { try? await facade.mirrorPasses() }
    }

    public func setAfterMirroring(_ work: (@Sendable ([AccountID]) async -> Void)?) async {
        await facade.setMirrorCommitted(work)
    }

    public func accountStates() async -> [AccountID: DeviceNodeAccountState] {
        let reachable = await facade.mirrorReportsUnreachable() != true
        let unlisted = await facade.unlistedAccounts()
        let unavailable = await facade.unavailableAccounts()
        return DeviceNodeAccountStates.states(
            sources: (try? store.mailSources()) ?? [], reachable: reachable, unlisted: unlisted, unavailable: unavailable
        )
    }

    public func perform(_ kind: MailIntentKind, messageID: MessageID, folder: String?) async throws -> DeviceNodeMailOutcome {
        let dispatch = try await facade.perform(kind, messageID: messageID, folder: folder)
        // The Node applied it: mirror the change now rather than at the next tick.
        if dispatch.outcome == .confirmed, !dispatch.direct { _ = try? await facade.wakeMirror(urgent: false) }
        return dispatch.outcome
    }

    /// A draft save. One the Node (or a fallback save's provider Drafts) refused by its revision throws the
    /// conflict (#37), so the composer offers keep mine / keep both instead of a plain failure.
    public func saveDraft(_ draft: Draft) async throws -> DeviceNodeMailOutcome {
        let dispatch = try await facade.saveDraft(draft.id, sendLater: nil)
        if let conflict = dispatch.draftConflict { throw conflict }
        return dispatch.outcome
    }

    public func saveDraft(_ draft: Draft, baseRevision: String?) async throws -> DeviceNodeMailOutcome {
        try await saveDraftForSchedule(draft, baseRevision: baseRevision).outcome
    }

    /// A Send Later save. A confirmed Node save answers the revision it filed and the content digest it put on the
    /// Node (`MailIntentDispatch.savedDigest`, P6-h2): the pin the scheduled send names, so it sends exactly what the
    /// user saved.
    public func saveDraftForSchedule(_ draft: Draft, baseRevision: String?) async throws -> (outcome: DeviceNodeMailOutcome, pin: NodeDraftPin?) {
        let dispatch = try await facade.saveDraft(draft.id, sendLater: NodeClientSendLaterSave(baseRevision: baseRevision))
        // A fallback save reached the provider, not the Node: nothing there can be scheduled.
        if dispatch.outcome == .confirmed, dispatch.direct { return (.waitingForNode, nil) }
        // Taken but still saving is not "unreachable".
        if dispatch.outcome == .waitingForNode, dispatch.admitted {
            return (.failed(Self.sendLaterStillSavingMessage), nil)
        }
        return (dispatch.outcome, dispatch.outcome == .confirmed ? dispatch.savedPin : nil)
    }

    public func send(_ draft: Draft) async throws -> DeviceNodeMailOutcome {
        try await facade.send(draft.id).outcome
    }

    /// Complete history is the account's sync preference, which the core's mirror window reads on each pass: the
    /// caller saved it; the mirror passes now.
    public func downloadCompleteHistory(for accountID: AccountID) async throws {
        _ = try? await facade.wakeMirror(urgent: false)
    }

    static var sendLaterStillSavingMessage: String { MailIntentRouterRefusal.sendLaterStillSavingMessage }
}

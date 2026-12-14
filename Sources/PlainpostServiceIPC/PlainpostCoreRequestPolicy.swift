import Foundation
import PlainpostProtocolTypes

/// The core channel's admission rule (Spec A5, P4-f2; client-runtime O4, #38): which core-api-v1 requests the app
/// may send to the service's writer core over XPC (`performCoreRequest`), and how big their bytes may be. Checked by
/// the service before anything reaches the core, and by the app's client before it sends.
///
/// The list is generated: each admitted request's `$def` in `Protocol/core-api-v1/core-api.schema.json` carries
/// `"x-plainpost-admission": {"app": "call" | "submit"}`, and codegen turns them into `CoreAPIV1.appAdmission`
/// (kind → mode), the app's connection's. The CLI's connection is admitted only the kinds that also say `"cli"`
/// (`CoreAPIV1.cliAdmission`, security review S1): what the CLI sends, its drafts and send requests into the moved
/// tables (P4-f2), the person's own mail commands and an MCP client's signed PerformAction. The browser extension's
/// native host is admitted only the kinds that say `"browser_host"` (`CoreAPIV1.browserHostAdmission`): its signed
/// PerformAction, the Local API's read state on open (agent-actions design, section 16). Every other client nothing.
/// A request whose kind isn't in
/// its connection's table is refused, and so is one sent in the other mode. What a kind
/// alone can't say is checked here on the payload (`refines`): a mailbox action only store first, account removal
/// never with its secrets, host writes only with ops (and Node bulk hiding's ops only), a Direct invitation read's
/// ingest only from the app. Reads (the app has its own reader core), sync, provider and account requests, the change
/// log and every Debug* request carry no annotation. The agent grants, an approved send's delivery, a denial, an
/// account's removal and every other step only the person takes are the app's alone; a PerformAction from the CLI
/// only as the person at the terminal or an MCP client's signed request, and from the native host only as the browser
/// extension's signed request (`admitsPerform`).
public enum PlainpostCoreRequestPolicy {
    /// The largest request envelope: a draft's attachments (10 × 2.8 MB of base64) plus its text.
    public static let maximumRequestSize = 32 * 1024 * 1024
    /// The largest response envelope the app reads back.
    public static let maximumResponseSize = 32 * 1024 * 1024

    public enum Mode: Sendable, Equatable {
        case call
        case submit
    }

    public enum Refusal: Error, Equatable, Sendable {
        case tooLarge
        case undecodable
        /// The request's kind (core-api-v1 `kind`), or the op's, isn't one the app may send.
        case notAdmitted(String)
        /// Admitted, but in the other mode.
        case wrongMode(String)
        /// A `NodeAttachmentFetch` whose destination isn't a file in the Node attachments directory
        /// (`nodeAttachmentsDirectory(besideDatabase:)`): the core renames the download onto it, overwriting.
        case destinationNotAllowed
    }

    /// The one directory the app's Node attachment downloads land in (P6-h0): `NodeAttachments` in the data directory
    /// the app and the service share (beside `Plainpost.sqlite`). The service refuses a `NodeAttachmentFetch` whose
    /// destination resolves anywhere else.
    public static let nodeAttachmentsDirectoryName = "NodeAttachments"

    public static func nodeAttachmentsDirectory(besideDatabase databaseURL: URL) -> URL {
        databaseURL.deletingLastPathComponent().appendingPathComponent(nodeAttachmentsDirectoryName, isDirectory: true)
    }

    /// The decoded request when `envelope` may be sent in `mode`; else the refusal.
    @discardableResult
    public static func admit(
        _ envelope: Data, mode: Mode, capability: PlainpostClientCapability = .app
    ) throws -> CoreAPIV1.Request {
        guard !envelope.isEmpty, envelope.count <= maximumRequestSize else { throw Refusal.tooLarge }
        let request: CoreAPIV1.Request
        do {
            request = try JSONDecoder().decode(CoreAPIV1.RequestEnvelope.self, from: envelope).request
        } catch {
            throw Refusal.undecodable
        }
        // The caller is the validated connection's capability, never a field supplied by the request.
        // A reader's invitation forward is only the app's; CLI store writes keep their existing admission.
        // The kind from the bytes, not by encoding the request again (a draft's request is up to 32 MB).
        let kind = (try? JSONDecoder().decode(KindProbe.self, from: envelope).request.kind) ?? kind(of: request)
        if case .calendarIngest = request, capability != .app { throw Refusal.notAdmitted(kind) }
        // A PerformAction is the app's (a person or Ask Mail), the CLI's person's, or an MCP client's signed request
        // through the CLI (agent-actions slices 7-8): `refines` checks its actor and grant against the connection
        // (`admitsPerform`).
        // Issuing, listing and revoking agent grants is the app's alone (not in `cliAdmission`): `mode(of:kind:
        // capability:)` finds no mode for them from anyone else, so no agent issues or revokes its own grant.
        // Undo runs as whoever pressed it (agent-actions design 3.1): the app's person or Ask Mail. The CLI has no
        // Undo (its commands are one-shot PerformActions), so no other client may send one.
        if case .undo = request, capability != .app { throw Refusal.notAdmitted(kind) }
        // A new Google Calendar grant (SPEC-H 8.1) is the app's sign-in alone: no other client installs one.
        if case .calendarConfigure(let configure) = request, case .googleGrant = configure.command, capability != .app {
            throw Refusal.notAdmitted(kind)
        }
        guard let admitted = Self.mode(of: request, kind: kind, capability: capability) else {
            throw Refusal.notAdmitted(kind)
        }
        guard admitted == mode else { throw Refusal.wrongMode(kind) }
        return request
    }

    /// The mode a request is admitted in from the app, or nil when the app may not send it: its kind's generated
    /// mode (`CoreAPIV1.appAdmission`), when its payload passes `refines`.
    public static func mode(of request: CoreAPIV1.Request) -> Mode? {
        mode(of: request, kind: kind(of: request), capability: .app)
    }

    private static func mode(of request: CoreAPIV1.Request, kind: String, capability: PlainpostClientCapability) -> Mode? {
        guard let admitted = admittedMode(kind: kind, capability: capability), refines(request, from: capability) else {
            return nil
        }
        return admitted
    }

    /// The mode `kind` is admitted in from `capability`'s connection, before its payload's checks: the app's table for
    /// the app, the CLI's (what the CLI sends) for the CLI, nothing for anyone else.
    static func admittedMode(kind: String, capability: PlainpostClientCapability) -> Mode? {
        let table: [String: CoreAPIV1.AdmissionMode] = switch capability {
        case .app: CoreAPIV1.appAdmission
        case .cli: CoreAPIV1.cliAdmission
        case .browserHost: CoreAPIV1.browserHostAdmission
        case .agent: [:]
        }
        return table[kind].map(Self.mode)
    }

    private static func mode(_ admitted: CoreAPIV1.AdmissionMode) -> Mode {
        switch admitted {
        case .call: .call
        case .submit: .submit
        }
    }

    /// The payload checks a kind's annotation can't make, for a request from `capability`.
    static func refines(_ request: CoreAPIV1.Request, from capability: PlainpostClientCapability = .app) -> Bool {
        switch request {
        case .mailboxAction(let action):
            // Only the store-first route (client-runtime A5): journaled with its undo window, as the service's own
            // intents are. A provider-first action (and every erase, D8) stays a service operation, which checks the
            // vault and the account's source first.
            return action.operationID != nil && action.action != .deletePermanently
        case .performAction(let perform):
            return admitsPerform(perform, from: capability)
        case .undo(let undo):
            return admitsAppActor(undo.actor)
        case .removeAccount, .registerAccount:
            // CR-6: the app changes the registry only through `AddAccount`, `UpdateAccount` and `DeleteAccount`.
            return false
        // The hosts' remaining store writes (P6-f; `JournalIntent`, `ApplyMirrorBatch` and `QueuedChange` are
        // DEBUG-only kinds and never admitted): account setup's cache, sync preferences and deletion's purge (every
        // `AccountStoreWrite` op), Node bulk hiding (not the seen intent, which the app's read state records through
        // its service operations), and a Node-taken rule run's Junk moves.
        case .accountStoreWrite(let write):
            return !write.ops.isEmpty
        case .hostMirrorWrite(let write):
            return !write.ops.isEmpty && write.ops.allSatisfy(admits)
        case .hostQueuedWrite(let write):
            return !write.ops.isEmpty
        default:
            return true
        }
    }

    /// The envelope the service hands its core for an app request (P6-h0): admitted in `mode`, then re-encoded from
    /// what the service decoded, never the app's bytes. The core's decoder and Swift's may read the same bytes
    /// differently (a duplicate key: Go keeps the last), so only the request the policy checked reaches the core. A
    /// `NodeProxyRequest` is always the app's (decision 3: the caller is set by the channel, never by the request), so
    /// its caller is stamped `app` whatever the payload said; a `NodeAttachmentFetch` must write into
    /// `nodeAttachmentsDirectory` (nil refuses every fetch). They, a `NodeSearch` that names one (#76: one naming none is
    /// routed by the core to each account's Node) and a `UserRecordSync` (P6-u4) name the service's Node account (`nodeAccountID`, P6-h2:
    /// the app can't name another custody record; nil leaves the payload's, which custody refuses unless it is the
    /// membership's). One that names a live membership of this Mac (`liveNodeAccountIDs`, #76: the Node that serves the
    /// account the request is about) keeps it. The trace ID is kept.
    public static func forwardedEnvelope(
        _ envelope: Data, mode: Mode, nodeAttachmentsDirectory: URL?, nodeAccountID: String? = nil,
        liveNodeAccountIDs: Set<String> = [], capability: PlainpostClientCapability = .app
    ) throws -> Data {
        /// The payload's Node account when it is a live membership's, else the service's.
        func stamp(_ named: String) -> String? { liveNodeAccountIDs.contains(named) ? named : nodeAccountID }
        let request = try admit(envelope, mode: mode, capability: capability)
        let traceID: String?
        let claimed: CoreAPIV1.ActionActor?
        do {
            let decoded = try JSONDecoder().decode(CoreAPIV1.RequestEnvelope.self, from: envelope)
            traceID = decoded.traceID
            claimed = decoded.actor
        } catch {
            throw Refusal.undecodable
        }
        let actor = try channelActor(claimed: claimed, capability: capability, request: request)
        let forwarded: CoreAPIV1.Request
        switch request {
        case .nodeProxyRequest(var proxy):
            proxy.caller = .app
            if let stamped = stamp(proxy.nodeAccountID) { proxy.nodeAccountID = stamped }
            forwarded = .nodeProxyRequest(proxy)
        case .nodeAttachmentFetch(var fetch):
            guard let nodeAttachmentsDirectory,
                  admitsAttachmentDestination(fetch.destination, in: nodeAttachmentsDirectory) else {
                throw Refusal.destinationNotAllowed
            }
            if let stamped = stamp(fetch.nodeAccountID) { fetch.nodeAccountID = stamped }
            forwarded = .nodeAttachmentFetch(fetch)
        case .nodeSearch(var search):
            // #76: a search naming no Node account asks each account's own Node (the core routes it); one naming an
            // account is stamped like the others.
            if let named = search.nodeAccountID, let stamped = stamp(named) { search.nodeAccountID = stamped }
            forwarded = .nodeSearch(search)
        case .userRecordSync(var sync):
            if let stamped = stamp(sync.nodeAccountID) { sync.nodeAccountID = stamped }
            forwarded = .userRecordSync(sync)
        default:
            forwarded = request
        }
        return try JSONEncoder().encode(CoreAPIV1.RequestEnvelope(request: forwarded, traceID: traceID, actor: actor))
    }

    /// Who a forwarded request is for (TF-14, #24): the channel decides, never the bytes alone. The app may name its
    /// own actors (`admitsAppEnvelopeActor`: its person in the UI or at a key, Ask Mail in its run, a rule it runs) or
    /// none (the service core's channel: the person in the app); an actor it may not claim is refused. The CLI is the
    /// person at a terminal, except for an MCP client's signed PerformAction (agent-actions slice 7): that is the
    /// outside agent the connection carries (`stampedAgentActor`, `agent` on `mcp`), which the core reads from the
    /// request and records under the grant it verifies. The browser extension's native host is the extension
    /// (`browserExtensionActor`, `agent` on `local_api`): its only admission is its signed PerformAction, whose actor
    /// the core reads from the request and records with the grant it verifies as the run. The background agent's
    /// connection is admitted nothing (`admittedMode`).
    static func channelActor(
        claimed: CoreAPIV1.ActionActor?, capability: PlainpostClientCapability, request: CoreAPIV1.Request
    ) throws -> CoreAPIV1.ActionActor? {
        switch capability {
        case .app:
            guard let claimed else { return nil }
            guard admitsAppEnvelopeActor(claimed) else { throw Refusal.notAdmitted(kind(of: request)) }
            return claimed
        case .cli:
            // The CLI's own mail commands (slice 8) are the person's PerformActions; only a signed one is an MCP client's.
            if case .performAction(let perform) = request, perform.actor != cliPersonActor,
               let agent = stampedAgentActor(for: capability) { return agent }
            return cliPersonActor
        case .agent:
            throw Refusal.notAdmitted(kind(of: request))
        case .browserHost:
            return browserExtensionActor
        }
    }

    /// The actors the Mac app may name on a request's envelope: `admitsAppActor`'s (its person, Ask Mail), Ask Mail
    /// only with its run, and a rule the app runs (Auto Done, the Smart Inbox: `CoreRequestActor.rule`).
    static func admitsAppEnvelopeActor(_ actor: CoreAPIV1.ActionActor) -> Bool {
        if actor.origin == .rule { return actor.surface == .rule && actor.runID == nil }
        guard admitsAppActor(actor) else { return false }
        return actor.origin == .agent ? actor.runID != nil : actor.runID == nil
    }

    /// Whether `destination` names a file inside `directory`: an absolute path with no `.`/`..` components whose
    /// existing parent, symlinks resolved, is `directory` (resolved too) or below it, compared component by component
    /// (`NodeAttachments-evil` is not inside `NodeAttachments`). The core needs the parent to exist (it writes a
    /// temporary file there, then renames it onto `destination`).
    static func admitsAttachmentDestination(_ destination: String, in directory: URL) -> Bool {
        guard destination.hasPrefix("/"), !destination.contains("\0") else { return false }
        let raw = destination.split(separator: "/", omittingEmptySubsequences: false).dropFirst()
        guard let name = raw.last, !name.isEmpty,
              raw.allSatisfy({ !$0.isEmpty && $0 != "." && $0 != ".." }) else { return false }
        let file = URL(fileURLWithPath: destination, isDirectory: false)
        var isDirectory: ObjCBool = false
        let parent = file.deletingLastPathComponent()
        guard FileManager.default.fileExists(atPath: parent.path, isDirectory: &isDirectory), isDirectory.boolValue else {
            return false
        }
        let root = directory.standardizedFileURL.resolvingSymlinksInPath().pathComponents
        let resolved = parent.standardizedFileURL.resolvingSymlinksInPath().pathComponents
        guard root.count > 1, resolved.count >= root.count else { return false }
        return Array(resolved.prefix(root.count)) == root
    }

    /// Whether `perform` may come from `capability` (agent-actions slices 7-8; design sections 8, 13 and 14):
    /// - the app: as a person or Ask Mail (`admitsAppActor`), unsigned and naming no grant;
    /// - the CLI, one of two:
    ///   - the person at the terminal (`human` on `cli`, the CLI's own commands): unsigned, naming no grant, with no
    ///     approval (the CLI never answers a card) and no run. The person running `plainpost` in their own account
    ///     is trusted as the person using the app on this Mac is (design section 13's threat model: a grant bounds an
    ///     MCP client, never another program of the same user, which can run these commands anyway);
    ///   - an MCP client, the actor the service stamps for its connection (`stampedAgentActor`: origin `agent`,
    ///     surface `mcp`, no `grantID` of its own), naming its `grantID` and carrying its `signature`, with no
    ///     approval (an outside agent never answers a card). The core checks the signature against the grant.
    ///   Any other actor from the CLI (Ask Mail, the app's person, an agent without a signature) is refused.
    /// - the browser extension's native host: only the browser extension, the actor the service stamps for its
    ///   connection (origin `agent`, surface `local_api`, no run and no `grantID` of its own), naming its `grantID` and
    ///   carrying its `signature`, with no approval, and only `mail.mark_read` (agent-actions design, section 16: the Local
    ///   API grant; its read state on open is all it changes). The person using the extension never speaks as the
    ///   person here: a grant bounds what it may do.
    /// - anyone else: never.
    static func admitsPerform(_ perform: CoreAPIV1.PerformAction, from capability: PlainpostClientCapability) -> Bool {
        guard perform.grant == nil else { return false }
        switch capability {
        case .app:
            return admitsAppActor(perform.actor) && perform.grantID == nil && perform.signature == nil
        case .cli:
            guard perform.approval == nil, perform.actor.grantID == nil else { return false }
            if perform.actor == cliPersonActor {
                return perform.grantID == nil && perform.signature == nil
            }
            guard let stamped = stampedAgentActor(for: capability) else { return false }
            return perform.actor.origin == stamped.origin && perform.actor.surface == stamped.surface
                && perform.grantID != nil && perform.signature != nil
        case .browserHost:
            // Only the read state on open (Local API review S1): Settings offers the browser grant's change class as
            // "marks a message read when you open it", so a change-class grant never lets the host trash, move or label.
            guard perform.approval == nil, case .mailMarkRead = perform.action,
                  let stamped = stampedAgentActor(for: capability) else { return false }
            return perform.actor == stamped && perform.grantID != nil && perform.signature != nil
        case .agent:
            return false
        }
    }

    /// The grant a signed PerformAction in `envelope` names and the kind of client its actor must be to sign under it
    /// (Local API review N4): an agent on `mcp` under an MCP client's grant, the browser extension on `local_api` under
    /// a browser grant (nil for any other surface, which no grant matches). The core binds no grant to a surface, so
    /// the service checks it (`signedGrantMatches`) before forwarding. Nil for a request that names no grant.
    public static func signedGrant(in envelope: Data) -> (grantID: String, kind: AgentClientKind?)? {
        guard case .performAction(let perform)? = try? JSONDecoder().decode(CoreAPIV1.RequestEnvelope.self, from: envelope).request,
              let grantID = perform.grantID else { return nil }
        let kind: AgentClientKind? = switch perform.actor.surface {
        case .mcp?: .mcp
        case .localApi?: .browser
        default: nil
        }
        return (grantID, kind)
    }

    /// The service's read of the core's grants for `signedGrantMatches`.
    public static func agentGrantsRead() throws -> Data {
        try JSONEncoder().encode(CoreAPIV1.RequestEnvelope(request: .agentGrants(.init())))
    }

    /// `signedGrantMatches` over the core's answer to `agentGrantsRead`; nil when it isn't a list of grants.
    public static func signedGrantMatches(_ grantID: String, kind: AgentClientKind?, grantsResponse: Data) -> Bool? {
        guard let response = try? JSONDecoder().decode(CoreAPIV1.ResponseEnvelope.self, from: grantsResponse),
              response.ok, case .agentGrantsResult(let result)? = response.result else { return nil }
        return signedGrantMatches(grantID, kind: kind, in: result.grants)
    }

    /// Whether the grant `grantID` among `grants` was issued to a `kind` client. A grant the core doesn't list passes
    /// (the core refuses it as `unknown_grant`); a nil kind never does.
    public static func signedGrantMatches(_ grantID: String, kind: AgentClientKind?, in grants: [CoreAPIV1.AgentGrant]) -> Bool {
        guard let kind else { return false }
        guard let grant = grants.first(where: { $0.grantID == grantID }) else { return true }
        return AgentGrantIdentity.kind(of: grant) == kind
    }

    /// The person at the terminal, the actor of the CLI's own mail commands (agent-actions design 3.4: actor kind
    /// `human`, surface `cli`). No run ID and no grant: the CLI's commands are one-shot actions of the person.
    public static let cliPersonActor = CoreAPIV1.ActionActor(origin: .human, surface: .cli)

    /// The outside agent a connection speaks for, which the service stamps on its PerformActions: the CLI's
    /// connection carries MCP clients (origin `agent`, surface `mcp`), the native host's the browser extension (origin
    /// `agent`, surface `local_api`); no other connection carries one. The signature covers the actor, so the service
    /// checks the request's actor against this one rather than rewriting it (a rewrite would break the signature): a
    /// request that names any other is refused here.
    public static func stampedAgentActor(for capability: PlainpostClientCapability) -> CoreAPIV1.ActionActor? {
        switch capability {
        case .cli: CoreAPIV1.ActionActor(origin: .agent, surface: .mcp)
        case .browserHost: browserExtensionActor
        case .app, .agent: nil
        }
    }

    /// The browser extension, the actor of the native host's signed requests (agent-actions design, section 16).
    public static let browserExtensionActor = CoreAPIV1.ActionActor(origin: .agent, surface: .localApi)

    /// The actors the Mac app acts as: a person in its UI or at a key (`human` on `ui` or `shortcut`), or Ask Mail
    /// (`agent` on `agent_chat`). Never an outside agent, a rule (the service runs those) or an origin this build
    /// doesn't know.
    static func admitsAppActor(_ actor: CoreAPIV1.ActionActor) -> Bool {
        switch (actor.origin, actor.surface) {
        case (.human, .ui?), (.human, .shortcut?), (.agent, .agentChat?): true
        default: false
        }
    }

    /// Node bulk hiding (`NodeBulkMailCoordinator` in the app: Get Me To Zero's sweep on a Sync Node account without a
    /// store-first route, and jobs left from before #46).
    static func admits(_ op: CoreAPIV1.HostMirrorOp) -> Bool {
        switch op {
        case .hideForNodeBulkJob, .markNodeBulkJobScheduled, .releaseNodeBulkJob: true
        default: false
        }
    }

    /// An envelope's request kind, read without the rest of the request.
    private struct KindProbe: Decodable {
        struct Request: Decodable { let kind: String }
        let request: Request
    }

    /// The request's wire `kind`, for a refusal's text.
    public static func kind(of request: CoreAPIV1.Request) -> String {
        guard let data = try? JSONEncoder().encode(request),
              let object = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
              let kind = object["kind"] as? String else { return "unknown" }
        return kind
    }
}

/// The app's end of the core channel: a core-api-v1 request envelope to the service's writer core, its response
/// envelope back (`PlainpostServiceClient`; a fake in tests). A core refusal comes back as a response; the
/// channel throws `PlainpostServiceClientError` only for the channel itself (unauthorized, refused by the policy,
/// the service unavailable or timed out).
public protocol PlainpostCoreRequestChannel: Sendable {
    /// `call` (`submit: false`) or `submit`, awaited.
    func performCoreRequest(_ envelope: Data, submit: Bool) async throws -> Data
    /// `call`, waited for on the calling thread (synchronous store writes).
    func performCoreRequestBlocking(_ envelope: Data) throws -> Data
}
